package engine

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// r41SequentialCompound reports if a compound select is UNION ALL with no ORDER BY (select.c:2989).
func r41SequentialCompound(stmt *SelectStmt) bool {
	if len(stmt.OrderBy) != 0 {
		return false
	}
	for _, a := range stmt.Compound {
		if a.Op != "UNION ALL" {
			return false
		}
	}
	return true
}

// r41FlattenProjection flattens a simple derived table that projects columns from
// a single ordinary table (flattenSubquery, select.c:4290). Moves the table into the
// parent FROM and substitutes references, letting the parent's WHERE/ORDER BY drive
// the plan (select.c:3797). Declines on naming conflicts or subqueries.
func (p *ReadOnlyPager) r41FlattenProjection(stmt *SelectStmt) *SelectStmt {
	defer func(was bool) { p.r41Counting = was }(p.r41Counting)
	p.r41Counting = stmt.mergedArm
	mark := len(p.r41Counted)
	out := p.r41Flatten(spliceMatchGroups(p.windowKeyBody(p.windowNarrowBody(p.windowWhereIntoBody(p.windowFlattenScan(p.windowFlattenJoin(p.windowPassThrough(inlineNamedWindows(stmt)))))))), true)
	p.r41Counted = p.r41Counted[:mark]
	return out
}

// windowPassThrough takes the one FROM item of a window query out of each
// "SELECT * FROM (subquery)" wrapped around it. C flattens such a body into
// the sub-select sqlite3WindowRewrite builds, which then reads the subquery
// itself: the rows and columns are the same, and what the window operands
// read of a REAL generated column's integer value (windowInnerReads) is asked
// of the FROM clause C codes. The order of the rows the window's keys leave
// tied, and the rows a LIMIT C moves counts, then follow C's plan of that
// FROM clause.
func (p *ReadOnlyPager) windowPassThrough(stmt *SelectStmt) *SelectStmt {
	if p == nil || len(stmt.From) != 1 || len(stmt.Compound) != 0 || !cHasWindow(stmt) ||
		p.fullColumnNames || p.shortColumnNamesOff {
		return stmt
	}
	out := stmt
	for range 8 {
		it := out.From[0]
		body := it.Subquery
		if body == nil || it.On != nil || len(it.Using) != 0 || it.Natural || it.IndexedBy != "" || it.NotIndexed ||
			it.GroupLen != 0 || it.GroupAlias != "" || it.HasGroupAlias || it.GroupRebuildID != 0 ||
			it.NestFromWrapDepth != 0 || len(it.NestedGroupSpan) != 0 || it.NestedNonLeading ||
			it.NestedGroupID != 0 || it.UpdateTarget || (it.Join != JoinCross && it.Join != JoinInner) {
			break
		}
		if len(body.Compound) != 0 || len(body.CTEs) != 0 || len(body.From) != 1 || body.Where != nil ||
			len(body.GroupBy) != 0 || body.Having != nil || len(body.OrderBy) != 0 || body.Distinct ||
			body.Limit != nil || body.LimitParam != nil || body.Offset != nil || body.OffsetParam != nil ||
			body.ValuesArms != 0 || cHasWindow(body) ||
			len(body.Columns) != 1 || !body.Columns[0].Star || body.Columns[0].StarQualifier != "" {
			break
		}
		in := body.From[0]
		if in.Subquery == nil || in.On != nil || len(in.Using) != 0 || in.Natural || in.GroupLen != 0 ||
			len(in.NestedGroupSpan) != 0 || in.NestedNonLeading || in.NestedGroupID != 0 ||
			(in.Join != JoinCross && in.Join != JoinInner) {
			break
		}
		parent := *out
		parent.Columns, parent.Windows, parent.OrderBy = nil, nil, nil
		parent.Distinct = false
		parent.Limit, parent.LimitParam, parent.Offset, parent.OffsetParam = nil, nil, nil, nil
		parent.winSubSelect = true
		if flat, certain := p.cFlattensBody(&parent, parent.From, 0, body, nil); !flat || !certain {
			break
		}
		cp := *out
		it.Subquery = in.Subquery
		cp.From = []FromItem{it}
		out = &cp
	}
	return out
}

// windowFlatBody is the one FROM item of window query stmt where it is a
// subquery reading one item, with no compound, DISTINCT, aggregate or window,
// that this engine runs on its own and C flattens into the sub-select
// sqlite3WindowRewrite builds, ordered by inner's keys: its body, the body's
// result columns, and the name the statement reads them under.
func (p *ReadOnlyPager) windowFlatBody(stmt *SelectStmt) (body *SelectStmt, inner *WindowSpec, cols []columnInfo, display string, ok bool) {
	if p == nil || len(stmt.From) != 1 || len(stmt.Compound) != 0 || !cHasWindow(stmt) || len(stmt.Windows) != 0 ||
		len(stmt.GroupBy) != 0 || stmt.Having != nil || selectIsAggregateQuery(stmt) ||
		p.fullColumnNames || p.shortColumnNamesOff {
		return nil, nil, nil, "", false
	}
	it := stmt.From[0]
	body = it.Subquery
	if body == nil || len(body.Compound) != 0 || len(body.CTEs) != 0 || len(body.From) != 1 || body.Distinct ||
		len(body.GroupBy) != 0 || body.Having != nil || len(body.Windows) != 0 || body.ValuesArms != 0 ||
		cSelectIsAggregate(body) || cHasWindow(body) {
		return nil, nil, nil, "", false
	}
	for _, sc := range body.Columns {
		if sc.Star || exprContainsSubquery(sc.Expr) {
			return nil, nil, nil, "", false
		}
	}
	inner, known := windowInnermostSpec(stmt, nil)
	if !known {
		return nil, nil, nil, "", false
	}
	if flat, certain := p.cFlattens(windowSubSelectShape(stmt, inner), stmt.From, 0); !flat || !certain {
		return nil, nil, nil, "", false
	}
	cols, ok = p.plainDerivedCols(body)
	if !ok {
		cols, ok = p.derivedSchemaColsOnly(body)
	}
	if !ok || len(cols) != len(body.Columns) {
		return nil, nil, nil, "", false
	}
	display = it.Alias
	if display == "" {
		display = it.Table
	}
	return body, inner, cols, display, true
}

// windowWhereIntoBody moves the WHERE of a window query into windowFlatBody's
// body, written over the body's table as flattenSubquery writes it: C takes
// the body into the sub-select sqlite3WindowRewrite moved the WHERE to, and
// plans its table under that WHERE, so the body run on its own walks the
// table as C's sub-select does only with the WHERE in it. Where the body
// stays a subquery (windowFlattenScanItem), its rows would otherwise come in
// the order of a plan made without the WHERE.
func (p *ReadOnlyPager) windowWhereIntoBody(stmt *SelectStmt) *SelectStmt {
	if stmt.Where == nil || exprContainsSubquery(stmt.Where) || stmt.From[0].Subquery == nil {
		return stmt
	}
	body, _, _, _, ok := p.windowFlatBody(stmt)
	if !ok || body.From[0].Subquery != nil || body.From[0].TableFunc {
		return stmt
	}
	asked := SelectStmt{Columns: []SelectColumn{{Star: true}}, From: stmt.From, Where: stmt.Where}
	defer func(was bool) { p.r41Counting = was }(p.r41Counting)
	p.r41Counting = false
	flat := p.r41Flatten(&asked, true)
	if in := body.From[0]; flat == &asked || len(flat.From) != 1 || flat.From[0].Subquery != nil ||
		!equalFoldName(flat.From[0].Table, in.Table) || !equalFoldName(flat.From[0].Schema, in.Schema) {
		return stmt
	}
	tbl, ok := p.r37cOrdinaryBase(body.From[0])
	if !ok || tbl == nil {
		return stmt
	}
	// The flattener names the table as the statement named the subquery; in
	// the body, the one table it reads, a name needs no qualifier. A WHERE
	// naming anything else stays.
	was := flat.From[0].Alias
	if was == "" {
		was = flat.From[0].Table
	}
	where := nfMapExpr(flat.Where, func(ce ColumnExpr) Expr {
		if ce.Schema != "" || ce.Qualifier != "" && !equalFoldName(ce.Qualifier, was) ||
			!isRowidName(r33sFoldIdent(ce.Name)) && !slices.ContainsFunc(tbl.cols, func(c columnInfo) bool { return equalFoldName(c.Name, ce.Name) }) {
			ok = false
		}
		ce.Qualifier = ""
		return ce
	}, func(s *SelectStmt) *SelectStmt { return s })
	if !ok {
		return stmt
	}
	nb := *body
	nb.Where = where
	out := windowWithBody(stmt, &nb)
	out.Where = nil
	return out
}

// windowNarrowBody makes NULL each result column of windowFlatBody's body
// that the statement never names. C plans the flattened table reading only
// the columns the sub-select names (recomputeColumnsUsed, select.c:4700), so
// an index covering those columns and no other may be the walk that delivers
// the rows the body's ORDER BY leaves tied, or that its LIMIT counts. A
// column the body's own ORDER BY, WHERE, GROUP BY or HAVING may read by its
// alias stays. The column is not marked blanked: the plan is made without
// it, as C's is.
func (p *ReadOnlyPager) windowNarrowBody(stmt *SelectStmt) *SelectStmt {
	body, _, cols, display, ok := p.windowFlatBody(stmt)
	if !ok {
		return stmt
	}
	refs := newColumnRefSet()
	for _, sc := range stmt.Columns {
		if sc.Star {
			refs.star(sc.StarQualifier)
		}
	}
	refs.walk(reflect.ValueOf(stmt), map[uintptr]bool{reflect.ValueOf(body).Pointer(): true}, map[uintptr]bool{})
	var cs []SelectColumn
	for j, sc := range body.Columns {
		if refs.used(display, cols[j].Name) || orderByNamesColumn(body, cols[j].Name, j) ||
			sc.HasAlias && armNamesAlias(body, sc.Alias) {
			continue
		}
		if lit, isLit := sc.Expr.(LiteralExpr); isLit && lit.Val.Typ == Null {
			continue
		}
		if cs == nil {
			cs = slices.Clone(body.Columns)
		}
		cs[j].Expr = LiteralExpr{Val: Value{Typ: Null}}
		cs[j].Text = "NULL"
		if !sc.HasAlias {
			cs[j].Alias, cs[j].HasAlias = cols[j].Name, true
		}
	}
	if cs == nil {
		return stmt
	}
	nb := *body
	nb.Columns = cs
	return windowWithBody(stmt, &nb)
}

// windowKeyBody gives windowFlatBody's body, where it has no ORDER BY or
// LIMIT, the keys of the innermost window as its ORDER BY, each naming its
// result column by position. C's sub-select is ordered by those keys
// (window.c:1011) and reads the body's table with the columns the statement
// names, which windowNarrowBody left the body: the body ordered so is
// planned as C plans the sub-select, and its rows reach the window in C's
// order, the ties included. The window's own sort leaves them so. Only a
// body reading one table, with no expression where a MEM_IntReal may come to
// one (windowBareBody), and only keys that name a column of the item, under
// no WHERE, are taken.
func (p *ReadOnlyPager) windowKeyBody(stmt *SelectStmt) *SelectStmt {
	if stmt.Where != nil {
		return stmt
	}
	body, inner, cols, display, ok := p.windowFlatBody(stmt)
	if !ok || inner == nil || len(inner.PartitionBy)+len(inner.OrderBy) == 0 || len(body.OrderBy) != 0 ||
		body.Limit != nil || body.LimitParam != nil || body.Offset != nil || body.OffsetParam != nil {
		return stmt
	}
	if tbl, ok := p.r37cOrdinaryBase(body.From[0]); !ok || tbl == nil || p.mayHoldIntReal() && !p.windowBareBody(stmt.From[0], 0) {
		return stmt
	}
	ordinal := func(e Expr) (Expr, bool) {
		ce, isCol := e.(ColumnExpr)
		if !isCol || ce.Schema != "" || ce.Qualifier != "" && !equalFoldName(ce.Qualifier, display) {
			return nil, false
		}
		at := -1
		for j, col := range cols {
			if equalFoldName(col.Name, ce.Name) {
				if at >= 0 {
					return nil, false
				}
				at = j
			}
		}
		if at < 0 {
			return nil, false
		}
		return LiteralExpr{Val: Value{Typ: Int, I: int64(at + 1)}}, true
	}
	var order []OrderTerm
	for _, e := range inner.PartitionBy {
		o, ok := ordinal(e)
		if !ok {
			return stmt
		}
		order = append(order, OrderTerm{Expr: o})
	}
	for _, ot := range inner.OrderBy {
		o, ok := ordinal(ot.Expr)
		if !ok {
			return stmt
		}
		order = append(order, OrderTerm{Expr: o, Desc: ot.Desc, Nulls: ot.Nulls})
	}
	nb := *body
	nb.OrderBy = order
	return windowWithBody(stmt, &nb)
}

// windowWithBody is stmt with the subquery of its one FROM item replaced.
func windowWithBody(stmt *SelectStmt, body *SelectStmt) *SelectStmt {
	cp := *stmt
	cp.From = []FromItem{stmt.From[0]}
	cp.From[0].Subquery = body
	return &cp
}

// windowFlattenJoin takes the one FROM item of a window query, a subquery
// joining tables, into the query as C does: flattenSubquery looks at the
// windows of the select it flattens into (restriction (25)), and that select
// is the sub-select sqlite3WindowRewrite moved the FROM clause to, which has
// none. where.c then plans the join under the window's keys, reading the
// columns the statement names, which is the plan windowFollowJoinPlan
// follows; left a subquery, the join would run by a plan of its own.
func (p *ReadOnlyPager) windowFlattenJoin(stmt *SelectStmt) *SelectStmt {
	if p != nil && len(stmt.From) > 1 {
		return p.windowFlattenItems(stmt)
	}
	if p == nil || len(stmt.From) != 1 || len(stmt.Compound) != 0 || !cHasWindow(stmt) || len(stmt.Windows) != 0 ||
		len(stmt.GroupBy) != 0 || stmt.Having != nil || selectIsAggregateQuery(stmt) ||
		p.fullColumnNames || p.shortColumnNamesOff || !p.r41ParentOKOpt(stmt, true) {
		return stmt
	}
	body, _, _, ok := p.cSubqueryBody(stmt.From[0])
	if !ok || body == nil || len(body.From) < 2 || len(body.OrderBy) != 0 || len(body.CTEs) != 0 ||
		!r41FlattenPlainJoin(stmt, body) {
		return stmt
	}
	defer func(was bool) { p.r41WinParent = was }(p.r41WinParent)
	p.r41WinParent = true
	mark := len(p.r41Counted)
	out, ok := p.r41FlattenMultiItem(stmt, 0, true)
	if !ok {
		p.r41Uncount(mark)
		return stmt
	}
	return out
}

// windowFlattenScan is windowFlattenJoin for each subquery, view or CTE
// reading one table. where.c plans that table under the window's keys,
// reading the columns the statement names: by rowid, through a WITHOUT ROWID
// table's PRIMARY KEY, or through an index that orders or covers them, which
// is the loop windowFollowScanPlan or windowFollowJoinPlan follows; left a
// subquery, it would be read in the order of a plan of its own, and the rows
// the keys leave tied would differ, as would the ones a LIMIT moved to the
// sub-select counts. A body with an ORDER BY or a LIMIT is left alone: the
// sub-select takes those, not this statement.
func (p *ReadOnlyPager) windowFlattenScan(stmt *SelectStmt) *SelectStmt {
	if p == nil || len(stmt.Compound) != 0 || !cHasWindow(stmt) || len(stmt.Windows) != 0 ||
		len(stmt.GroupBy) != 0 || stmt.Having != nil || selectIsAggregateQuery(stmt) ||
		p.fullColumnNames || p.shortColumnNamesOff || !p.r41ParentOKOpt(stmt, true) {
		return stmt
	}
	plain := func(body *SelectStmt) bool {
		return body != nil && len(body.From) == 1 && len(body.Compound) == 0 && len(body.CTEs) == 0 &&
			len(body.OrderBy) == 0 && body.Limit == nil && body.LimitParam == nil && body.Offset == nil && body.OffsetParam == nil &&
			!body.Distinct && !cSelectIsAggregate(body) && !cHasWindow(body)
	}
	intReal := -1
	for i := 0; i < len(stmt.From); i++ {
		body, _, _, ok := p.cSubqueryBody(stmt.From[i])
		if !ok || !plain(body) {
			continue
		}
		if intReal < 0 {
			intReal = 0
			if p.mayHoldIntReal() {
				intReal = 1
			}
		}
		// As windowFlattenItems: an expression is not copied out of a body
		// where it may come to a MEM_IntReal.
		if intReal == 1 && !p.windowBareBody(stmt.From[i], 0) {
			continue
		}
		mark := len(p.r41Counted)
		if out, ok := p.windowFlattenScanItem(stmt, i, body, plain); ok {
			stmt = out
		} else {
			p.r41Uncount(mark)
		}
	}
	return stmt
}

// windowFlattenScanItem takes item i of stmt, whose body is plain, into
// stmt where it reads one table. A body of a rowid table that computes an
// expression is left alone where some index holds an expression. A subquery of a subquery is
// taken into that one first, which leaves the statement C ends with; a view or
// CTE on either side is taken from the top, one level at a time.
func (p *ReadOnlyPager) windowFlattenScanItem(stmt *SelectStmt, i int, body *SelectStmt, plain func(*SelectStmt) bool) (*SelectStmt, bool) {
	if _, _, _, nested := p.cSubqueryBody(body.From[0]); stmt.From[i].Subquery != nil && nested {
		if in := p.r41Flatten(body, true); in != body && plain(in) {
			cp := *stmt
			cp.From = append([]FromItem(nil), stmt.From...)
			cp.From[i].Subquery = in
			stmt, body = &cp, in
		}
	}
	// A body over a view or CTE, or a view or CTE over a subquery: C
	// flattens the item into the sub-select, which then holds the item under
	// it in its place, and flattens that in turn (the loop restarts at the
	// first item, select.c:7716).
	for depth := 0; ; depth++ {
		inner, _, _, nested := p.cSubqueryBody(body.From[0])
		if !nested {
			break
		}
		if depth >= 8 {
			return nil, false
		}
		asked := windowAskedSubSelect(stmt)
		if flat, certain := p.cFlattens(asked, stmt.From, i); !flat || !certain {
			return nil, false
		}
		if !plain(inner) {
			// An ordered or limited body under a pass-through: C takes the
			// pass-through, and the sub-select's restrictions then decide
			// on the body as on one written in its place.
			out, ok := p.r41PassThroughUnder(stmt, asked, i, true)
			if !ok || len(out.From) != len(stmt.From) {
				return nil, false
			}
			if under, _, _, still := p.cSubqueryBody(out.From[i]); !still || under == nil ||
				len(under.OrderBy) != len(inner.OrderBy) || under.Limit != inner.Limit {
				return nil, false
			}
			return out, true
		}
		out, ok := p.windowTakeItem(stmt, i)
		if !ok || len(out.From) != len(stmt.From) {
			return nil, false
		}
		stmt = out
		if body, _, _, ok = p.cSubqueryBody(stmt.From[i]); !ok {
			// The flattener took the item under it too.
			if !windowScanBodyCovered(p, inner) {
				return nil, false
			}
			return stmt, true
		}
		if !plain(body) {
			return nil, false
		}
	}
	if !windowScanBodyCovered(p, body) {
		return nil, false
	}
	asked := windowAskedSubSelect(stmt)
	if flat, certain := p.cFlattens(asked, asked.From, i); !flat || !certain {
		return nil, false
	}
	return p.windowTakeItem(stmt, i)
}

// windowScanBodyCovered is whether body reads an ordinary table and, where
// that is a rowid table and some index holds an expression, names columns
// only: the sub-select names an expression of the body whole, which an index
// on that expression covers; taken into the statement it names the
// expression's columns.
func windowScanBodyCovered(p *ReadOnlyPager, body *SelectStmt) bool {
	tbl, ok := p.r37cOrdinaryBase(body.From[0])
	if !ok || tbl == nil {
		return false
	}
	if !tbl.withoutRowid && !noExprIndexAnywhere(p) {
		for _, sc := range body.Columns {
			if _, isCol := sc.Expr.(ColumnExpr); !isCol && !sc.Star {
				return false
			}
		}
	}
	return true
}

// windowAskedSubSelect is the sub-select of a window query as flattenSubquery
// asks its restrictions of it.
func windowAskedSubSelect(stmt *SelectStmt) *SelectStmt {
	asked := *stmt
	asked.Columns, asked.OrderBy = nil, nil
	asked.Distinct = false
	asked.Limit, asked.LimitParam, asked.Offset, asked.OffsetParam = nil, nil, nil, nil
	asked.winSubSelect = true
	return &asked
}

// windowTakeItem flattens item i of a window query into it.
func (p *ReadOnlyPager) windowTakeItem(stmt *SelectStmt, i int) (*SelectStmt, bool) {
	defer func(was bool) { p.r41WinParent = was }(p.r41WinParent)
	p.r41WinParent = true
	out, ok := p.r41FlattenItem(stmt, i, true)
	if !ok || len(out.Compound) != 0 || len(out.OrderBy) != len(stmt.OrderBy) || out.Limit != stmt.Limit {
		// The body's ORDER BY or LIMIT is the sub-select's, not this
		// statement's.
		return nil, false
	}
	return out, true
}

// windowFlattenItems is windowFlattenJoin for a window query over several
// FROM items: each subquery, view or CTE among them that C flattens into the
// sub-select is taken into the query, after the LEFT JOINs the WHERE reduces
// became inner joins (tag-select-0220), so the join where.c plans is the one
// planned here. The statement is left as written unless every such item is
// taken: C's FROM clause would hold tables this one does not.
func (p *ReadOnlyPager) windowFlattenItems(stmt *SelectStmt) *SelectStmt {
	if len(stmt.Compound) != 0 || !cHasWindow(stmt) || len(stmt.Windows) != 0 || len(stmt.GroupBy) != 0 ||
		stmt.Having != nil || selectIsAggregateQuery(stmt) || p.fullColumnNames || p.shortColumnNamesOff ||
		!p.r41HoldsSubquery(stmt) {
		return stmt
	}
	if u, named := p.r41UsingAsOnAnon(stmt); u != stmt {
		out := p.windowFlattenItems(u)
		if out == u || slices.ContainsFunc(out.From, func(it FromItem) bool { return it.Subquery != nil && named[r33sFoldIdent(it.Alias)] }) {
			return stmt
		}
		if len(named) != 0 {
			cp := *out
			cp.From = slices.Clone(out.From)
			for i, it := range cp.From {
				if named[r33sFoldIdent(it.Alias)] && it.Alias == it.Table {
					cp.From[i].Alias = ""
				}
			}
			out = &cp
		}
		return out
	}
	// Reducing the joins resolves every item's columns; it is asked only
	// where some body could be taken once every LEFT JOIN is reduced.
	hopeful := *stmt
	hopeful.Columns, hopeful.OrderBy = nil, nil
	hopeful.Distinct, hopeful.winSubSelect = false, true
	hopeful.Limit, hopeful.LimitParam, hopeful.Offset, hopeful.OffsetParam = nil, nil, nil, nil
	hopeful.From = append([]FromItem(nil), stmt.From...)
	for i := range hopeful.From {
		if hopeful.From[i].Join == JoinLeft {
			hopeful.From[i].Join = JoinInner
		}
	}
	if !slices.ContainsFunc(hopeful.From, func(it FromItem) bool {
		body, _, _, ok := p.cSubqueryBody(it)
		return ok && body != nil && len(body.OrderBy) == 0 && len(body.Compound) == 0
	}) {
		return stmt
	}
	any := false
	for i := range hopeful.From {
		if flat, certain := p.cFlattens(&hopeful, hopeful.From, i); flat || !certain {
			any = true
			break
		}
	}
	if !any {
		return stmt
	}
	cur := *p.r41ReducedJoins(stmt)
	// A LEFT JOIN the WHERE leaves in place is no bar: its right operand is
	// flattened as r41FlattenItem takes it (isOuterJoin, select.c:4371).
	asInner := cur
	asInner.From = slices.Clone(cur.From)
	for i := range asInner.From {
		if asInner.From[i].Join == JoinLeft {
			asInner.From[i].Join = JoinInner
		}
	}
	if !p.r41ParentOKOpt(&asInner, true) {
		return stmt
	}
	cur.winSubSelect = true
	defer func(was bool) { p.r41WinParent = was }(p.r41WinParent)
	p.r41WinParent = true
	defer func(was bool) { p.r41Written = was }(p.r41Written)
	p.r41Written = true
	mark := len(p.r41Counted)
	intReal := p.mayHoldIntReal()
	out, took := &cur, false
	for range 4 * len(stmt.From) {
		asked := *out
		asked.Columns, asked.OrderBy = nil, nil
		asked.Distinct = false
		asked.Limit, asked.LimitParam, asked.Offset, asked.OffsetParam = nil, nil, nil, nil
		at := -1
		for i := range out.From {
			// Whether an ordered or compound body is flattened turns on the
			// window's keys, which order the sub-select: left in place, and
			// the sub-select's plan is asked about it once they are known
			// (windowFollowSubqueryPlan).
			if body, _, _, ok := p.cSubqueryBody(out.From[i]); !ok || body == nil || len(body.OrderBy) != 0 || len(body.Compound) != 0 {
				continue
			}
			flat, certain := p.cFlattens(&asked, asked.From, i)
			if !certain {
				p.r41Uncount(mark)
				return stmt
			}
			if flat {
				at = i
				break
			}
		}
		if at < 0 {
			if !took {
				break
			}
			cp := *out
			cp.winSubSelect = stmt.winSubSelect
			return &cp
		}
		// A pass-through copies no expression: its subquery stays one.
		f, ok := p.r41PassThroughUnder(out, &asked, at, true)
		if !ok && intReal && !p.windowBareBody(out.From[at], 0) {
			break
		}
		if !ok {
			f, ok = p.r41FlattenItem(out, at, true)
		}
		if !ok {
			f, ok = p.r41FlattenMultiItem(out, at, true)
		}
		if !ok || len(f.Compound) != 0 || len(f.OrderBy) != len(stmt.OrderBy) || f.Limit != stmt.Limit {
			break
		}
		out, took = f, true
	}
	p.r41Uncount(mark)
	return stmt
}

// r41CountView counts a view the flattener expands, as resolving it would
// (C's nTabRef++, select.c:6036): its body takes the reference's place, so
// the compile no longer meets the name. Past maxViewReferences it reports
// false, and the reference is left for the compile to reject.
func (p *ReadOnlyPager) r41CountView(name string) bool {
	if !p.r41Counting {
		return true
	}
	if p.countViewReference(name) != nil {
		p.viewRefCount[r33sFoldIdent(name)]--
		return false
	}
	p.r41Counted = append(p.r41Counted, r33sFoldIdent(name))
	return true
}

// r41Uncount gives back the counts taken since mark.
func (p *ReadOnlyPager) r41Uncount(mark int) {
	for _, k := range p.r41Counted[mark:] {
		p.viewRefCount[k]--
	}
	p.r41Counted = p.r41Counted[:mark]
}

// spliceMatchGroups splices in flat a parenthesized join group holding an fts
// MATCH in its own ON clause, where C flattens the group. An aliased or
// non-leading group is an SF_NestedFrom subquery "SELECT * FROM <group>" to
// C (parse.y), and flattenSubquery takes it into an inner join like any
// subquery: restriction (3a) bars only an outer join's right operand, and
// (27a) a first member that is a RIGHT JOIN's left operand. Once
// nested_from_bind.go has bound every name in the statement to a member by a
// synthetic alias (nfBound), the group's scope has done its work, and the
// spliced FROM clause is the one C plans; the group's own ON becomes its first
// member's, an inner join's ON, which is a WHERE term to C. Only a group
// holding a MATCH is taken: there the group's own cursor cannot read the fts
// table's rowid, so the MATCH is otherwise refused.
func spliceMatchGroups(stmt *SelectStmt) *SelectStmt {
	if stmt == nil || !stmt.nfBound || len(stmt.Windows) != 0 || selectHasWindow(stmt) {
		return stmt
	}
	out := stmt
	for i := 0; i < len(out.From); i++ {
		gl := out.From[i].GroupLen
		if gl <= 1 {
			continue
		}
		if i+gl > len(out.From) {
			return out
		}
		if !matchGroupSplicable(out.From[i : i+gl]) {
			if s, ok := matchGroupAsSubquery(out, i, gl); ok {
				out = s
				continue
			}
			i += gl - 1
			continue
		}
		cp := *out
		cp.From = append([]FromItem(nil), out.From...)
		for k := i; k < i+gl; k++ {
			m := &cp.From[k]
			m.GroupLen, m.GroupAlias, m.HasGroupAlias, m.GroupRebuildID = 0, "", false, 0
			m.NestFromWrapDepth, m.NestedNonLeading, m.NestedGroupID = 0, false, 0
		}
		out = &cp
		i += gl - 1
	}
	return out
}

// matchGroupAsSubquery is the group at stmt.From[i:i+gl] as C runs it when it
// does not flatten it, the right operand of an outer join (restriction (3a)):
// the subquery "SELECT ... FROM <group>" under a synthetic alias, every
// reference to a member outside the group now one of its result columns. The
// members' synthetic aliases are unique in the statement (nfBound), so a
// reference is rewritten wherever it is, subqueries included. false for any
// other group, or a reference this does not rewrite.
func matchGroupAsSubquery(stmt *SelectStmt, i, gl int) (*SelectStmt, bool) {
	g := stmt.From[i : i+gl]
	if g[0].Join != JoinLeft || len(g[0].Using) != 0 || g[0].Natural {
		return nil, false
	}
	inner := append([]FromItem(nil), g...)
	inner[0].Join, inner[0].On, inner[0].CrossKeyword = JoinInner, nil, false
	if !matchGroupSplicable(inner) {
		return nil, false
	}
	for k := range inner {
		m := &inner[k]
		m.GroupLen, m.GroupAlias, m.HasGroupAlias, m.GroupRebuildID = 0, "", false, 0
		m.NestFromWrapDepth, m.NestedNonLeading, m.NestedGroupID = 0, false, 0
	}
	synth := map[string]bool{}
	for _, m := range g {
		if !isNFSynthAlias(m.Alias) {
			return nil, false
		}
		synth[m.Alias] = true
	}
	alias := ""
	for n := 1; ; n++ {
		alias = fmt.Sprintf("%sgroup%d", nfMarker, n)
		taken := false
		for _, it := range stmt.From {
			if it.Alias == alias {
				taken = true
			}
		}
		if !taken {
			break
		}
	}
	body := &SelectStmt{nfBound: true}
	cols := map[string]string{}
	ref := func(ce ColumnExpr) (Expr, bool) {
		if !synth[ce.Qualifier] {
			return ce, true
		}
		if ce.Schema != "" || ce.coalesceOf != nil || ce.nfSelf != nil {
			return nil, false
		}
		key := ce.Qualifier + "\x00" + strings.ToLower(ce.Name)
		name, ok := cols[key]
		if !ok {
			name = fmt.Sprintf("%sc%d", nfMarker, len(cols)+1)
			cols[key] = name
			body.Columns = append(body.Columns, SelectColumn{Expr: ColumnExpr{Qualifier: ce.Qualifier, Name: ce.Name},
				Alias: name, HasAlias: true, Text: name, RawText: name})
		}
		return ColumnExpr{Qualifier: alias, Name: name}, true
	}
	var rwSel func(s *SelectStmt) (*SelectStmt, bool)
	rw := func(e Expr) (Expr, bool) { return r41RewriteS(e, ref, rwSel) }
	rwSel = func(s *SelectStmt) (*SelectStmt, bool) {
		if s == nil {
			return nil, true
		}
		if len(s.CTEs) != 0 || len(s.Windows) != 0 {
			return nil, false
		}
		out := *s
		ok := true
		one := func(e Expr) Expr {
			if !ok || e == nil {
				return e
			}
			n, eok := rw(e)
			ok = ok && eok
			return n
		}
		out.Columns = make([]SelectColumn, len(s.Columns))
		for k, c := range s.Columns {
			if c.Star {
				if c.StarQualifier != "" && synth[c.StarQualifier] {
					return nil, false
				}
			} else {
				c.Expr = one(c.Expr)
				if c.blanked != nil {
					c.blanked = one(c.blanked)
				}
			}
			out.Columns[k] = c
		}
		out.From = append([]FromItem(nil), s.From...)
		for k := range out.From {
			out.From[k].On = one(out.From[k].On)
			if out.From[k].TableFuncArgs != nil {
				args := make([]Expr, len(out.From[k].TableFuncArgs))
				for j, a := range out.From[k].TableFuncArgs {
					args[j] = one(a)
				}
				out.From[k].TableFuncArgs = args
			}
			if out.From[k].Subquery != nil && ok {
				q, qok := rwSel(out.From[k].Subquery)
				ok = ok && qok
				out.From[k].Subquery = q
			}
		}
		out.Where, out.Having = one(s.Where), one(s.Having)
		if s.GroupBy != nil {
			out.GroupBy = make([]Expr, len(s.GroupBy))
			for k, e := range s.GroupBy {
				out.GroupBy[k] = one(e)
			}
		}
		if s.OrderBy != nil {
			out.OrderBy = make([]OrderTerm, len(s.OrderBy))
			for k, ot := range s.OrderBy {
				ot.Expr = one(ot.Expr)
				out.OrderBy[k] = ot
			}
		}
		out.LimitParam, out.OffsetParam = one(s.LimitParam), one(s.OffsetParam)
		if s.Compound != nil {
			out.Compound = make([]CompoundArm, len(s.Compound))
			for k, a := range s.Compound {
				if ok {
					q, qok := rwSel(a.Stmt)
					ok = ok && qok
					a.Stmt = q
				}
				out.Compound[k] = a
			}
		}
		return &out, ok
	}
	// The statement without the group's members, which the subquery keeps.
	outer := *stmt
	outer.From = append(append(append([]FromItem(nil), stmt.From[:i]...),
		FromItem{Alias: alias, Join: g[0].Join, On: g[0].On}), stmt.From[i+gl:]...)
	rewritten, ok := rwSel(&outer)
	if !ok || len(stmt.CTEs) != 0 {
		return nil, false
	}
	if len(body.Columns) == 0 {
		body.Columns = []SelectColumn{{Expr: LiteralExpr{Val: Value{Typ: Int, I: 1}}, Alias: nfMarker + "c0", HasAlias: true}}
	}
	body.From = inner
	rewritten.From[i].Subquery = body
	return rewritten, true
}

// matchGroupSplicable reports a group spliceMatchGroups takes: joined by an
// inner join, its members ordinary items with no group of their own and no
// RIGHT or FULL join, and some member's ON holding a MATCH.
func matchGroupSplicable(g []FromItem) bool {
	if (g[0].Join != JoinInner && g[0].Join != JoinCross) || len(g[0].Using) != 0 || g[0].Natural {
		return false
	}
	match := false
	for k, m := range g {
		if m.NestedGroupSpan != nil || (k > 0 && m.GroupLen != 0) || m.Join == JoinRight || m.Join == JoinFull {
			return false
		}
		if k == 0 || m.On == nil {
			continue
		}
		if !r41Walk(m.On, func(e Expr) {
			if _, ok := e.(MatchExpr); ok {
				match = true
			}
		}) {
			return false
		}
	}
	return match
}

// r41Flatten repeats the single-item flatten until nothing more merges, which
// is flattenSubquery's own loop: sqlite3Select restarts its FROM walk after
// every success (select.c:7882, "i = -1"). expand is whether a FROM item naming
// a view or a CTE may be expanded into its body; only the outermost call may,
// because only it is in the scope those names resolve in.
func (p *ReadOnlyPager) r41Flatten(stmt *SelectStmt, expand bool) *SelectStmt {
	if p == nil || stmt == nil || len(stmt.From) == 0 || p.fullColumnNames || p.shortColumnNamesOff {
		return stmt
	}
	if u := p.r41UsingAsOn(stmt); u != stmt {
		if out := p.r41Flatten(u, expand); out != u {
			return out
		}
		return stmt
	}
	if len(stmt.From) > 1 && !cSelectIsAggregate(stmt) &&
		slices.ContainsFunc(stmt.Columns, func(c SelectColumn) bool { return c.Star && c.StarQualifier == "" }) {
		// "*" over several items is each item's columns in turn, which the
		// flattener spells; a body C flattens and this keeps apart is planned,
		// and under reverse_unordered_selects walked, apart from C's loops. An
		// aggregate's row order reaches its answer only through the anchor row,
		// which the unflattened plan proves C's in shapes the flattened one is
		// not yet proven for: an indexed table beside a derived one.
		cp := *stmt
		if planStarsByItem(&cp) {
			if out := p.r41Flatten(&cp, expand); out != &cp {
				return out
			}
		}
	}
	ok, left := p.r41ParentOKLeft(stmt)
	if !ok {
		return stmt
	}
	holds := left && p.r41HoldsSubquery(stmt)
	if holds {
		// tag-select-0220 comes first (select.c:7742): a LEFT JOIN whose NULL
		// row the WHERE rejects is flattened as the inner join it becomes.
		if r := p.r41ReducedJoins(stmt); r != stmt {
			if out := p.r41Flatten(r, expand); out != r {
				return out
			}
			return stmt
		}
	}
	if expand {
		defer func(was bool) { p.r41Written = was }(p.r41Written)
		p.r41Written = true
	}
	out := stmt
	// A pass-through leaves its subquery to be looked at again, as many
	// times as bodies are nested.
	passes := 0
	for n := 0; n < len(stmt.From); n++ {
		merged := false
		for i := range out.From {
			if f, ok := p.r41PassThrough(out, i, expand); ok && passes < 16 {
				out, merged = f, true
				passes++
				n--
				break
			}
			if left && !holds && out.From[i].Join != JoinLeft {
				// Tables alone beside the LEFT JOIN: nothing to flatten.
				continue
			}
			mark := len(p.r41Counted)
			if f, ok := p.r41FlattenItem(out, i, expand); ok {
				out, merged = f, true
				break
			}
			p.r41Uncount(mark)
			if f, ok := p.r41FlattenMultiItem(out, i, expand); ok {
				out, merged = f, true
				break
			}
		}
		if !merged || len(out.Compound) != 0 {
			break
		}
	}
	return out
}

// r41PassThrough flattens FROM item i of stmt where its body does nothing but
// hand out columns of its one subquery or view: C's flattener leaves that
// subquery where the body stood (flattenSubquery, select.c:4549-4590), an item
// of stmt like any other, so it is coded, placed and read as stmt's own. Where
// the body renames, reorders or drops columns, the subquery's result list is
// rewritten to the body's, which reads the same rows: a column C no longer
// reads is one it computes as NULL (tag-select-0440).
func (p *ReadOnlyPager) r41PassThrough(stmt *SelectStmt, i int, expand bool) (*SelectStmt, bool) {
	return p.r41PassThroughUnder(stmt, stmt, i, expand)
}

// r41PassThroughUnder is r41PassThrough where C flattens into parent, the
// sub-select a window query's FROM clause moves into, rather than stmt.
// expand takes a CTE reference too, as the subquery its body is.
func (p *ReadOnlyPager) r41PassThroughUnder(stmt, parent *SelectStmt, i int, expand bool) (*SelectStmt, bool) {
	it := stmt.From[i]
	if it.Subquery == nil && expand && len(stmt.Compound) == 0 {
		ex, ok := p.r38cExpandCTERef(it)
		if !ok || len(ex.Subquery.From) != 1 || ex.Subquery.From[0].Subquery == nil {
			return nil, false
		}
		if flat, certain := p.cFlattens(parent, stmt.From, i); !flat || !certain {
			return nil, false
		}
		defer func(was bool) { p.r41Written = was }(p.r41Written)
		p.r41Written = false
		cp := *stmt
		cp.From = append([]FromItem(nil), stmt.From...)
		cp.From[i] = ex
		if parent == stmt {
			parent = &cp
		}
		stmt, it = &cp, ex
	}
	body := it.Subquery
	if body == nil || len(stmt.Compound) != 0 || len(body.From) != 1 {
		return nil, false
	}
	if flat, certain := p.cFlattens(parent, stmt.From, i); !flat || !certain {
		return nil, false
	}
	if cDeletesOrderBy(parent, body) {
		cp := *body
		cp.OrderBy = nil
		body = &cp
	}
	if expand && p.r41Written {
		if ref, ok := p.r41CTEPassThrough(stmt, i, body); ok {
			cp := *stmt
			cp.From = append([]FromItem(nil), stmt.From...)
			cp.From[i] = ref
			return &cp, true
		}
	}
	if in, ok := cPassThroughItem(body); ok && !slices.ContainsFunc(body.Columns, func(c SelectColumn) bool {
		return c.HasAlias && !equalFoldName(c.Alias, c.Expr.(ColumnExpr).Name)
	}) {
		cp := *stmt
		cp.From = append([]FromItem(nil), stmt.From...)
		cp.From[i].Subquery = in.Subquery
		return &cp, true
	}
	if body.From[0].Subquery == nil && p.r41Written && len(body.CTEs) == 0 {
		// A view or CTE the body reads is the subquery C expanded it to
		// (sqlite3SelectExpand, resolveFromTermToCte).
		mark := len(p.r41Counted)
		var ex FromItem
		var expanded bool
		if _, isCTE := p.lookupCTE(body.From[0].Table); isCTE && body.From[0].Schema == "" {
			ex, expanded = p.r38cExpandCTERef(body.From[0])
		} else if ex, expanded = p.r37cExpandViewRef(body.From[0]); expanded {
			expanded = p.r41CountView(body.From[0].Table)
		}
		if expanded {
			cp := *body
			cp.From = []FromItem{ex}
			if in, ok := r41ComposedPassThrough(p, &cp); ok {
				out := *stmt
				out.From = append([]FromItem(nil), stmt.From...)
				out.From[i].Subquery = in
				return &out, true
			}
		}
		p.r41Uncount(mark)
		return nil, false
	}
	in, ok := r41ComposedPassThrough(p, body)
	if !ok {
		return nil, false
	}
	cp := *stmt
	cp.From = append([]FromItem(nil), stmt.From...)
	cp.From[i].Subquery = in
	return &cp, true
}

// r41CTEPassThrough is FROM item i of stmt, whose subquery body is
// "SELECT * FROM <cte>", as the reference to that CTE it leaves in stmt once
// flattened (flattenSubquery moves the body's FROM item up, select.c:4593):
// the same reference, counted once (CteUse.nUse), which stmt's FROM loop then
// takes as its own item, under stmt's result list. Refused where the item's
// name could come to mean something else in stmt.
func (p *ReadOnlyPager) r41CTEPassThrough(stmt *SelectStmt, i int, body *SelectStmt) (FromItem, bool) {
	if len(body.Compound) != 0 || len(body.CTEs) != 0 || len(body.From) != 1 || body.Where != nil ||
		len(body.GroupBy) != 0 || body.Having != nil || len(body.OrderBy) != 0 || body.Distinct ||
		body.Limit != nil || body.LimitParam != nil || body.Offset != nil || body.OffsetParam != nil ||
		body.ValuesArms != 0 || len(body.Windows) != 0 || body.FromNestedParenJoin || len(body.Columns) != 1 {
		return FromItem{}, false
	}
	in := body.From[0]
	if in.Subquery != nil || in.TableFunc || in.Schema != "" || in.IndexedBy != "" || in.NotIndexed ||
		in.On != nil || len(in.Using) != 0 || in.Natural || in.GroupLen != 0 || len(in.NestedGroupSpan) != 0 {
		return FromItem{}, false
	}
	b, ok := p.lookupCTE(in.Table)
	if !ok || b.core == nil || b.recursive != nil || b.selfRef != nil {
		return FromItem{}, false
	}
	inName := in.Alias
	if inName == "" {
		inName = in.Table
	}
	if c := body.Columns[0]; !c.Star || c.StarQualifier != "" && !equalFoldName(c.StarQualifier, inName) {
		return FromItem{}, false
	}
	_, names, ok := p.r41ItemNamesWith(in, true)
	if !ok {
		return FromItem{}, false
	}
	seen := map[string]bool{}
	for _, n := range names {
		if f := r33sFoldIdent(n); seen[f] {
			return FromItem{}, false
		} else {
			seen[f] = true
		}
	}
	it := stmt.From[i]
	ref := it
	ref.Subquery, ref.Table, ref.Alias = nil, in.Table, it.Alias
	if it.Alias == "" {
		// The subquery had no name; the reference takes the CTE's, which
		// nothing else in stmt may already mean.
		ref.Alias = in.Alias
		for j, o := range stmt.From {
			if j == i {
				continue
			}
			name, _, ok := p.r41ItemNamesWith(o, true)
			if !ok || equalFoldName(name, inName) {
				return FromItem{}, false
			}
		}
		if !r41WalkStmt(stmt, func(c ColumnExpr) bool { return !equalFoldName(c.Qualifier, inName) },
			func(q string) bool { return !equalFoldName(q, inName) }) {
			return FromItem{}, false
		}
	}
	return ref, true
}

// r41ComposedPassThrough is the one subquery of body, a select of nothing
// but that subquery's columns, with its result list rewritten to body's:
// each column under the name body gives it. Refused wherever a name of the
// subquery could come to mean something else under the new list: an ordinal,
// a name that is no column of its FROM clause, a compound, a DISTINCT, an
// aggregate or a window.
func r41ComposedPassThrough(p *ReadOnlyPager, body *SelectStmt) (*SelectStmt, bool) {
	if len(body.Compound) != 0 || len(body.CTEs) != 0 || len(body.From) != 1 || body.Where != nil ||
		len(body.GroupBy) != 0 || body.Having != nil || len(body.OrderBy) != 0 || body.Distinct ||
		body.Limit != nil || body.LimitParam != nil || body.Offset != nil || body.OffsetParam != nil ||
		body.ValuesArms != 0 || cHasWindow(body) || cSelectIsAggregate(body) {
		return nil, false
	}
	it := body.From[0]
	in := it.Subquery
	if in == nil || it.On != nil || len(it.Using) != 0 || it.Natural || it.GroupLen != 0 || len(it.NestedGroupSpan) != 0 ||
		len(in.Compound) != 0 || in.Distinct || in.ValuesArms != 0 || len(in.GroupBy) != 0 || in.Having != nil ||
		cHasWindow(in) || cSelectIsAggregate(in) || len(in.From) == 0 {
		return nil, false
	}
	names, ok := cResultNames(in)
	if !ok {
		return nil, false
	}
	inName := it.Alias
	if inName == "" {
		inName = it.Table
	}
	cols := make([]SelectColumn, len(body.Columns))
	for k, c := range body.Columns {
		ce, isCol := c.Expr.(ColumnExpr)
		if c.Star || !isCol || ce.Schema != "" || ce.Qualifier != "" && !equalFoldName(ce.Qualifier, inName) {
			return nil, false
		}
		j := slices.IndexFunc(names, func(n string) bool { return equalFoldName(n, ce.Name) })
		if j < 0 {
			return nil, false
		}
		name := ce.Name
		if c.HasAlias {
			name = c.Alias
		}
		cols[k] = in.Columns[j]
		cols[k].HasAlias, cols[k].Alias = true, name
	}
	// Every name the subquery's clauses spell must be a column of its FROM
	// clause, which neither list's aliases then stand in for (lookupName).
	from := map[string]bool{}
	for _, o := range in.From {
		_, fc, ok := p.r41ItemNames(o)
		if !ok {
			return nil, false
		}
		for _, n := range fc {
			from[r33sFoldIdent(n)] = true
		}
	}
	fromOnly := func(e Expr) bool {
		ok := true
		return r41Walk(e, func(x Expr) {
			if ce, isCol := x.(ColumnExpr); isCol && ce.Qualifier == "" && !from[r33sFoldIdent(ce.Name)] {
				ok = false
			}
		}) && ok
	}
	order := make([]OrderTerm, len(in.OrderBy))
	for k, ot := range in.OrderBy {
		bare := stripOrderCollate(ot.Expr)
		if _, isLit := bare.(LiteralExpr); isLit {
			return nil, false
		}
		// A term that is a result column's alias, or a name the new list
		// gives another column, is matched to a result column before the
		// FROM clause is asked (resolveOrderGroupBy).
		// That column must be the one the FROM clause has under the name.
		if ce, isCol := bare.(ColumnExpr); isCol && ce.Qualifier == "" {
			other := func(c SelectColumn) bool {
				src, same := c.Expr.(ColumnExpr)
				return c.HasAlias && equalFoldName(c.Alias, ce.Name) && !(same && src.Qualifier == "" && equalFoldName(src.Name, ce.Name))
			}
			if slices.ContainsFunc(in.Columns, other) || slices.ContainsFunc(cols, other) {
				return nil, false
			}
		}
		if !fromOnly(ot.Expr) {
			return nil, false
		}
		order[k] = ot
	}
	for _, o := range in.From {
		if o.On != nil && !fromOnly(o.On) {
			return nil, false
		}
	}
	if in.Where != nil && !fromOnly(in.Where) {
		return nil, false
	}
	for _, c := range cols {
		if !fromOnly(c.Expr) {
			return nil, false
		}
	}
	cp := *in
	cp.Columns, cp.OrderBy = cols, order
	return &cp, true
}

// r41HoldsSubquery is whether a FROM item of stmt is a subquery, or names a
// view or a CTE.
func (p *ReadOnlyPager) r41HoldsSubquery(stmt *SelectStmt) bool {
	for _, it := range stmt.From {
		if it.Subquery != nil {
			return true
		}
		if it.TableFunc || len(it.TableFuncArgs) != 0 {
			continue
		}
		it.On = nil
		if _, base := p.r37cOrdinaryBase(it); !base {
			return true
		}
	}
	return false
}

// r41UsingQualified is stmt with each unqualified name of a USING column in
// its result, WHERE, GROUP BY, HAVING and ORDER BY qualified by the leftmost
// item that has the column, the one an INNER or LEFT join reads (lookupName).
// It refuses where a later item has the column outside its own USING, which
// C reports as ambiguous, under a RIGHT or FULL JOIN, where a result alias
// shares the name, and where the statement holds a subquery or a named window.
func (p *ReadOnlyPager) r41UsingQualified(stmt *SelectStmt, names []string, cols []map[string]bool, usingOf [][]string,
	using map[string]bool, rightJoin bool) (*SelectStmt, bool) {
	if rightJoin || len(stmt.Windows) != 0 {
		return nil, false
	}
	for _, c := range stmt.Columns {
		if c.HasAlias && using[r33sFoldIdent(c.Alias)] {
			return nil, false
		}
	}
	qual := map[string]string{}
	for n := range using {
		first := -1
		for k := range names {
			if !cols[k][n] {
				continue
			}
			if first < 0 {
				first = k
				continue
			}
			if !slices.ContainsFunc(usingOf[k], func(u string) bool { return r33sFoldIdent(u) == n }) {
				return nil, false
			}
		}
		if first < 0 {
			return nil, false
		}
		qual[n] = names[first]
	}
	fn := func(ce ColumnExpr) (Expr, bool) {
		if q, ok := qual[r33sFoldIdent(ce.Name)]; ok && ce.Qualifier == "" && ce.Schema == "" {
			ce.Qualifier = q
		}
		return ce, true
	}
	rw := func(e Expr) (Expr, bool) {
		if e == nil {
			return nil, true
		}
		return r41RewriteW(e, fn, nil, true)
	}
	out := *stmt
	var ok bool
	out.Columns = slices.Clone(stmt.Columns)
	for i, c := range out.Columns {
		if !c.Star {
			if out.Columns[i].Expr, ok = rw(c.Expr); !ok {
				return nil, false
			}
		}
	}
	if out.Where, ok = rw(stmt.Where); !ok {
		return nil, false
	}
	if out.Having, ok = rw(stmt.Having); !ok {
		return nil, false
	}
	out.GroupBy = slices.Clone(stmt.GroupBy)
	for i, e := range out.GroupBy {
		if out.GroupBy[i], ok = rw(e); !ok {
			return nil, false
		}
	}
	out.OrderBy = slices.Clone(stmt.OrderBy)
	for i, ot := range out.OrderBy {
		if out.OrderBy[i].Expr, ok = rw(ot.Expr); !ok {
			return nil, false
		}
	}
	return &out, true
}

// r41UsingAsOn spells each INNER or LEFT join's USING as the ON it stands
// for, "l.c = r.c" with l the leftmost earlier item that has c
// (sqlite3ProcessJoin), so that the flattener takes a statement C flattens,
// and plans it as C does; a NATURAL join's USING is the right item's columns
// an earlier item also has, in its own order. "*" is spelled without each
// item's own USING columns (selectExpander), an unqualified name of one as
// the leftmost item's (r41UsingQualified). Under a RIGHT or FULL JOIN, which
// reads such a column through coalesce(), only a column one earlier item has.
func (p *ReadOnlyPager) r41UsingAsOn(stmt *SelectStmt) *SelectStmt {
	return p.r41UsingAsOnNamed(stmt, nil)
}

// r41UsingAsOnAnon is r41UsingAsOn that also takes a subquery written without
// a name, which C names "(subquery-N)", for a caller that flattens it away.
// Such a subquery of one table is given that table's name, where the
// statement names it nowhere else, and a name no SQL can write where it
// does; named holds the names given.
func (p *ReadOnlyPager) r41UsingAsOnAnon(stmt *SelectStmt) (*SelectStmt, map[string]bool) {
	named := map[string]bool{}
	return p.r41UsingAsOnNamed(stmt, named), named
}

// r41AnonName is the name r41UsingAsOnAnon gives item i of stmt, a subquery
// written without one, or "".
func r41AnonName(stmt *SelectStmt, i int) string {
	body := stmt.From[i].Subquery
	if body == nil || len(body.From) != 1 || len(body.Compound) != 0 {
		return ""
	}
	in := body.From[0]
	if in.Subquery != nil || in.TableFunc || len(in.TableFuncArgs) != 0 || in.Table == "" {
		return ""
	}
	name := in.Alias
	if name == "" {
		name = in.Table
	}
	rest := *stmt
	rest.From = slices.Clone(stmt.From)
	rest.From[i].Subquery = nil
	other := func(q string) bool { return !equalFoldName(q, name) }
	if !r41WalkStmt(&rest, func(ce ColumnExpr) bool { return other(ce.Qualifier) }, other) {
		// The statement names the table elsewhere: a name no SQL can
		// write stands for the subquery instead.
		return "\x00sub" + strconv.Itoa(i)
	}
	return name
}

// r41UsingAsOnNamed is r41UsingAsOn, and r41UsingAsOnAnon where named is set.
func (p *ReadOnlyPager) r41UsingAsOnNamed(stmt *SelectStmt, named map[string]bool) *SelectStmt {
	if len(stmt.Compound) != 0 || !slices.ContainsFunc(stmt.From, func(it FromItem) bool { return len(it.Using) != 0 || it.Natural }) {
		return stmt
	}
	star := slices.ContainsFunc(stmt.Columns, func(c SelectColumn) bool { return c.Star && c.StarQualifier == "" })
	// A RIGHT or FULL JOIN reads a USING column through coalesce() of every
	// earlier item that has it (sqlite3ProcessJoin), others the leftmost.
	rightJoin := slices.ContainsFunc(stmt.From, func(it FromItem) bool { return it.Join == JoinRight || it.Join == JoinFull })
	if star && rightJoin {
		return stmt
	}
	names := make([]string, len(stmt.From))
	cols := make([]map[string]bool, len(stmt.From))
	colsOf := make([][]string, len(stmt.From))
	usingOf := make([][]string, len(stmt.From))
	using := map[string]bool{}
	seen := map[string]bool{}
	for i, it := range stmt.From {
		bare := it
		bare.Using, bare.Natural = nil, false
		name, cs, ok := p.r41ItemNames(bare)
		if named != nil && ok && name == "" && it.Subquery != nil {
			if name = r41AnonName(stmt, i); name != "" {
				named[r33sFoldIdent(name)] = true
			}
		}
		if !ok || name == "" || seen[r33sFoldIdent(name)] || it.Schema != "" {
			return stmt
		}
		seen[r33sFoldIdent(name)] = true
		names[i], cols[i], colsOf[i], usingOf[i] = name, map[string]bool{}, cs, it.Using
		if it.Natural {
			if len(it.Using) != 0 || it.On != nil || it.TableFunc || len(it.TableFuncArgs) != 0 {
				return stmt
			}
			for _, c := range cs {
				if slices.ContainsFunc(cols[:i], func(m map[string]bool) bool { return m[r33sFoldIdent(c)] }) {
					usingOf[i] = append(usingOf[i], c)
				}
			}
		}
		for _, c := range cs {
			if cols[i][r33sFoldIdent(c)] {
				return stmt
			}
			cols[i][r33sFoldIdent(c)] = true
		}
		for _, c := range usingOf[i] {
			using[r33sFoldIdent(c)] = true
		}
	}
	own := *stmt
	own.CTEs = nil
	own.From = append([]FromItem(nil), stmt.From...)
	for i := range own.From {
		own.From[i].Subquery = nil
	}
	bare := func(ce ColumnExpr) bool { return ce.Qualifier != "" || !using[r33sFoldIdent(ce.Name)] }
	out := *stmt
	if !r41WalkStmt(&own, bare, func(string) bool { return true }) {
		q, ok := p.r41UsingQualified(stmt, names, cols, usingOf, using, rightJoin)
		if !ok {
			return stmt
		}
		out = *q
		own.Columns, own.Where, own.GroupBy, own.Having, own.OrderBy = q.Columns, q.Where, q.GroupBy, q.Having, q.OrderBy
		if !r41WalkStmt(&own, bare, func(string) bool { return true }) {
			return stmt
		}
	}
	out.From = append([]FromItem(nil), stmt.From...)
	for i, it := range stmt.From {
		if it.Alias == "" && it.Subquery != nil {
			out.From[i].Alias = names[i]
		}
		if len(it.Using) == 0 && !it.Natural {
			continue
		}
		if it.Join != JoinInner && it.Join != JoinCross && it.Join != JoinLeft || it.On != nil {
			return stmt
		}
		var on Expr
		for _, c := range usingOf[i] {
			lc, left := r33sFoldIdent(c), -1
			for k := 0; k < i; k++ {
				if cols[k][lc] {
					if left >= 0 && rightJoin {
						return stmt
					}
					if left < 0 {
						left = k
					}
				}
			}
			if left < 0 || !cols[i][lc] {
				return stmt
			}
			var eq Expr = BinaryExpr{Op: "=", L: ColumnExpr{Qualifier: names[left], Name: c}, R: ColumnExpr{Qualifier: names[i], Name: c}}
			if on != nil {
				eq = BinaryExpr{Op: "AND", L: on, R: eq}
			}
			on = eq
		}
		out.From[i].On, out.From[i].Using, out.From[i].Natural = on, nil, false
	}
	if star {
		// "*" leaves out each item's own USING columns (selectExpander).
		var stars []SelectColumn
		for i := range stmt.From {
			if len(usingOf[i]) == 0 {
				stars = append(stars, SelectColumn{Star: true, StarQualifier: names[i]})
				continue
			}
			for _, c := range colsOf[i] {
				if !slices.ContainsFunc(usingOf[i], func(u string) bool { return equalFoldName(u, c) }) {
					stars = append(stars, SelectColumn{Expr: ColumnExpr{Qualifier: names[i], Name: c}, Text: c})
				}
			}
		}
		named := out.Columns
		out.Columns = nil
		for _, c := range named {
			if c.Star && c.StarQualifier == "" {
				out.Columns = append(out.Columns, stars...)
				continue
			}
			out.Columns = append(out.Columns, c)
		}
	}
	return &out
}

// r41ParentOKLeft is r41ParentOK, except that a LEFT JOIN is let through
// (left reports one): a subquery that is the right operand of a LEFT JOIN is
// flattened by C too (flattenSubquery's isOuterJoin, select.c:4371).
func (p *ReadOnlyPager) r41ParentOKLeft(stmt *SelectStmt) (ok, left bool) {
	if !slices.ContainsFunc(stmt.From, func(it FromItem) bool { return it.Join == JoinLeft }) {
		return p.r41ParentOK(stmt), false
	}
	cp := *stmt
	cp.From = append([]FromItem(nil), stmt.From...)
	for k := range cp.From {
		if cp.From[k].Join == JoinLeft {
			left = true
			cp.From[k].Join = JoinInner
		}
	}
	return p.r41ParentOK(&cp), left
}

// r41ParentOK is every restriction on the PARENT statement that does not
// depend on which FROM item is being flattened.
func (p *ReadOnlyPager) r41ParentOK(stmt *SelectStmt) bool {
	return p.r41ParentOKOpt(stmt, false)
}

// r41ParentOKOpt is r41ParentOK; win lets a window query through, whose
// sub-select is the parent (windowFlattenJoin).
func (p *ReadOnlyPager) r41ParentOKOpt(stmt *SelectStmt, win bool) bool {
	// FromParenthesized is not one: it only scopes errIfDuplicateOutputNames
	// (query.go) to a parenthesized FROM, and every derived table sets it.
	if len(stmt.Compound) != 0 || len(stmt.Windows) != 0 || stmt.ValuesArms != 0 ||
		stmt.FromNestedParenJoin {
		return false
	}
	for _, it := range stmt.From {
		if it.Join != JoinCross && it.Join != JoinInner {
			return false
		}
		// A table-valued function sits beside the flattened subquery as any
		// table does (its arguments are substituted like an ON clause,
		// substSelect's pFuncArg arm); only one whose columns r41ItemNames
		// reads.
		if (it.TableFunc || len(it.TableFuncArgs) != 0) && r41TVFColumns(it) == nil {
			return false
		}
		if len(it.Using) != 0 || it.Natural ||
			it.GroupLen != 0 || it.GroupAlias != "" || it.HasGroupAlias || it.GroupRebuildID != 0 ||
			it.NestFromWrapDepth != 0 || len(it.NestedGroupSpan) != 0 || it.NestedNonLeading ||
			it.NestedGroupID != 0 || it.UpdateTarget && !stmt.upfromTable {
			return false
		}
	}
	for _, c := range stmt.Columns { // (25)
		if !win && !c.Star && exprHasWindow(c.Expr) {
			return false
		}
	}
	for _, ot := range stmt.OrderBy { // (25)
		if !win && exprHasWindow(ot.Expr) {
			return false
		}
	}
	return !p.r41ParentNamesRowid(stmt)
}

// r41ParentNamesRowid is whether stmt may name a rowid whose binding
// flattening could change. A subquery of the FROM clause or a CTE names its
// own tables' (a body that does is taken by r41Arm), a rowid qualified by
// the name of a table of the FROM clause is that table's, and one a subquery
// of an expression binds in its own FROM clause stays there.
func (p *ReadOnlyPager) r41ParentNamesRowid(stmt *SelectStmt) bool {
	cp := *stmt
	cp.From, cp.CTEs = slices.Clone(stmt.From), nil
	for k := range cp.From {
		cp.From[k].Subquery = nil
	}
	if !r37cMayReferenceRowid(&cp) {
		return false
	}
	table := func(q string) bool {
		return slices.ContainsFunc(stmt.From, func(it FromItem) bool {
			if it.Subquery != nil {
				return it.Alias != "" && equalFoldName(it.Alias, q)
			}
			name := it.Alias
			if name == "" {
				name = it.Table
			}
			return !it.TableFunc && it.Table != "" && equalFoldName(name, q)
		})
	}
	// A subquery's column of that name, which the flattener copies in.
	subCol := func(n string) bool {
		return slices.ContainsFunc(stmt.From, func(it FromItem) bool {
			if it.Subquery == nil {
				return false
			}
			_, cols, ok := p.r41ItemNames(it)
			return ok && slices.ContainsFunc(cols, func(c string) bool { return r33sFoldIdent(c) == n })
		})
	}
	return !p.r41RowidsBoundInside(&cp, stmt.CTEs, func(c ColumnExpr) bool {
		if c.Schema != "" {
			return false
		}
		if c.Qualifier == "" {
			return subCol(r33sFoldIdent(c.Name))
		}
		return table(c.Qualifier)
	})
}

// r41RowidsBoundInside is whether every rowid name in s is one top accepts,
// for a name of s itself, or one the FROM clause of a subquery inside s
// binds before the name could reach s (r41RowidScope).
func (p *ReadOnlyPager) r41RowidsBoundInside(s *SelectStmt, ctes []CTEDef, top func(ColumnExpr) bool) bool {
	type scope struct {
		bound         map[string]bool
		known, opaque bool
	}
	var stack []scope
	enter := func(q *SelectStmt, fromItem bool) func() {
		sc := scope{opaque: fromItem}
		if len(stack) != 0 {
			sc.bound, sc.known = p.r41RowidScope(q, ctes)
		}
		stack = append(stack, sc)
		return func() { stack = stack[:len(stack)-1] }
	}
	col := func(c ColumnExpr) bool {
		n := r33sFoldIdent(c.Name)
		if !isRowidName(n) {
			return true
		}
		k := len(stack) - 1
		for k > 0 {
			sc := stack[k]
			if !sc.known || c.Schema != "" {
				return false
			}
			key := n
			if c.Qualifier != "" {
				key = r33sFoldIdent(c.Qualifier) + "." + n
			}
			if sc.bound[key] {
				return true
			}
			// A FROM-clause subquery does not see its own select's FROM.
			if k--; sc.opaque {
				k--
			}
		}
		return k == 0 && top(c)
	}
	return r41WalkStmtE(s, col, func(string) bool { return true }, enter, false)
}

// r41RowidScope is which rowid names the FROM clause of s binds (lookupName,
// resolve.c): an item's column of that name, or the rowid of an ordinary
// table, which has one where a subquery, view or CTE has none
// (TF_NoVisibleRowid). A name is keyed folded, and as "qualifier.name" for the
// item it names. known is false where an item's names are not read, or a name
// could be a CTE of ctes or of s.
func (p *ReadOnlyPager) r41RowidScope(s *SelectStmt, ctes []CTEDef) (bound map[string]bool, known bool) {
	if p == nil || len(s.CTEs) != 0 {
		return nil, false
	}
	bound = map[string]bool{}
	for _, it := range s.From {
		if it.GroupLen != 0 || len(it.NestedGroupSpan) != 0 || it.GroupAlias != "" ||
			it.Subquery == nil && slices.ContainsFunc(ctes, func(c CTEDef) bool { return equalFoldName(c.Name, it.Table) }) {
			return nil, false
		}
		name, cols, ok := p.r41ItemNames(it)
		if !ok || name == "" {
			return nil, false
		}
		hasRowid := false
		if it.Subquery == nil && !it.TableFunc && len(it.TableFuncArgs) == 0 {
			b := it
			b.On = nil
			tbl, base := p.r37cOrdinaryBase(b)
			hasRowid = base && tbl != nil && !tbl.withoutRowid
		}
		for _, n := range []string{"rowid", "oid", "_rowid_"} {
			named := slices.ContainsFunc(cols, func(c string) bool { return r33sFoldIdent(c) == n })
			if named && !hasRowid && it.Subquery == nil {
				// A view's or CTE's names are not read off its body here.
				return nil, false
			}
			if hasRowid || named {
				bound[n] = true
				bound[r33sFoldIdent(name)+"."+n] = true
			}
		}
	}
	return bound, true
}

// r41DerivedCol is one result column of a projection body: the name the
// derived table exposes it under and the base-table column it reads.
type r41DerivedCol struct {
	name string
	base string
	// expr, when non-nil, is a result column that is not a bare column,
	// rewritten onto the base table's name in the parent: substExpr copies it
	// into every reference (select.c:3797). One that may hand back a subtype
	// is copied only from a body calling random() or randomblob(), where each
	// copy being evaluated on its own is what C answers (r41MaySubtype).
	expr Expr
	// colRef marks an expr that is a bare column of a body item: its copy
	// keeps the column's own collation and affinity (substExpr adds no
	// COLLATE when pNat==pColl), so it is not an expression column.
	colRef bool
}

// r41Flat is one flatten in progress.
type r41Flat struct {
	dName   string // the derived table's scope name, "" when unaliased
	alias   string // the scope name the base table gets in the parent
	cols    []r41DerivedCol
	byName  map[string]int    // folded derived name -> index into cols
	base    map[string]string // folded base column name -> declared name
	others  map[string]bool   // folded column names another FROM item exposes
	scopes  map[string]bool   // folded scope names of the other FROM items
	aliases map[string]bool   // folded explicit aliases of the parent's result columns

	// otherOf is the one other FROM item exposing a column name, by its own
	// name; "" where more than one does, or it has no name to itself. Only
	// in a database that can hold a REAL generated column's integer value.
	otherOf map[string]string

	// aliasExpr is each explicit parent alias's result expression, already
	// substituted (nil for one that holds an aggregate or window function), and
	// aliasOn says the clause being rewritten can see it -- see parentRef.
	aliasExpr map[string]Expr
	aliasOn   bool

	// outerRowid, when not "", flattens the right operand of a LEFT JOIN:
	// an expression column's copy reads NULL on the NULL row (TK_IF_NULL_ROW),
	// tested through this name of the base table's rowid.
	outerRowid string

	// p reads the names a subquery's own FROM clause binds (subqueryUntouched).
	p *ReadOnlyPager

	// winSubs lets substSub reach into a subquery's window functions: set
	// for an aggregate parent, whose columns such a subquery reads where
	// they are. A window query nested in any other parent lifts them into
	// its buffer, which the subquery is left unflattened for (cFlatLift).
	winSubs bool
}

func (p *ReadOnlyPager) r41FlattenItem(stmt *SelectStmt, i int, expand bool) (*SelectStmt, bool) {
	it := stmt.From[i]
	if it.Subquery == nil {
		if !expand {
			return nil, false
		}
		ex, ok := p.r38cExpandCTERef(it)
		if !ok {
			ex, ok = p.r37cExpandViewRef(it)
			if ok && !p.r41CountView(it.Table) {
				return nil, false
			}
		}
		if !ok {
			return nil, false
		}
		it = ex
		defer func(was bool) { p.r41Written = was }(p.r41Written)
		p.r41Written = false
	}
	if it.IndexedBy != "" || it.NotIndexed {
		return nil, false
	}
	body := it.Subquery
	// tag-select-0230 (select.c:7811-7848): a body's ORDER BY that cannot
	// accomplish anything -- the parent has an ORDER BY of its own, or the body
	// is one item of a join -- is DELETED before flattening is even tried,
	// unless a LIMIT needs it or the parent aggregates with something other
	// than count()/min()/max() (SF_OrderByReqd, resolve.c:1366-1371 and 1982).
	if len(body.OrderBy) != 0 && (len(stmt.OrderBy) != 0 || len(stmt.From) > 1 || stmt.flatOrderless) &&
		body.Limit == nil && body.LimitParam == nil && !r41OrderAgg(stmt) && !stmt.winSubSelect && !stmt.hasUpdateTarget() {
		if _, left := p.r41ParentOKLeft(stmt); left && !orderByResolves(body) {
			// C resolves the ORDER BY before deleting it: a body that does
			// not compile with it is left to raise what its terms raise
			// (omitOrderBy).
			if _, err := compileSubProgram(p, body, nil); err != nil {
				return nil, false
			}
		}
		cp := *body
		cp.OrderBy = nil
		body = &cp
	}
	if it.Join == JoinLeft {
		// isOuterJoin (select.c:4371-4381): a body of one table, a parent
		// that is not DISTINCT. A parent WHERE may first turn the join into an
		// inner one (OUTER JOIN STRENGTH REDUCTION, tag-select-0220), and C
		// then flattens it as an inner join; flattening it as an outer one
		// here gives the same rows: the WHERE that would have reduced it
		// rejects every NULL row, and the compiler reduces the flattened join
		// itself (wherePlanReduceOuterJoins). An expression column's copy
		// reads its value on every row that is not a NULL row either way.
		// A window query's DISTINCT is not its sub-select's (window.c:1068).
		if len(body.Compound) != 0 || stmt.Distinct && !stmt.winSubSelect ||
			len(it.Using) != 0 || it.Natural {
			return nil, false
		}
	}
	if len(body.Compound) != 0 {
		return p.r41FlattenCompound(stmt, i, it, body)
	}
	if len(body.OrderBy) != 0 {
		// A surviving body ORDER BY moves onto the parent (select.c:4640-4658),
		// which restrictions (11) and (16) guard, and it keeps the body from
		// being flattened at all when the parent's result set is "complex"
		// (select.c:7869-7876: SF_ComplexResult, a function or subquery anywhere
		// in the result list, select.c:6342).
		if len(stmt.OrderBy) != 0 || selectIsAggregateQuery(stmt) || i != 0 && !(p.r41PlanOnly && stmt.winSubSelect) && !stmt.hasUpdateTarget() ||
			!stmt.winSubSelect && !stmt.hasUpdateTarget() && r41ComplexResult(stmt) {
			return nil, false
		}
	}
	// A body's LIMIT moves onto the parent (select.c:4695) where restrictions
	// (8), (9), (13), (14), (15), (19) and (21) allow it.
	limit := body.Limit
	if limit != nil || body.LimitParam != nil {
		if body.LimitParam != nil || body.Offset != nil || body.OffsetParam != nil ||
			p.r41LimitHeld != 0 || !r38cOuterAllowsLimitTransfer(stmt) {
			return nil, false
		}
		cp := *body
		cp.Limit = nil
		body = &cp
	}
	// A written subquery reading a view: C flattens the view into it, then
	// it into the parent. The view's name resolves in this statement's scope
	// only where the subquery was written here (r41Written).
	if p.r41Written && len(body.CTEs) == 0 && len(body.From) == 1 && body.From[0].Subquery == nil {
		if ex, ok := p.r37cExpandViewRef(body.From[0]); ok && p.r41CountView(body.From[0].Table) {
			// The view is the parent's own item once the subquery is
			// flattened, and loses its ORDER BY there (tag-select-0230).
			if vb := ex.Subquery; vb != nil && len(vb.OrderBy) != 0 && len(vb.Compound) == 0 && !cSelectIsAggregate(vb) &&
				(len(stmt.OrderBy) != 0 || len(stmt.From) > 1 || stmt.flatOrderless) &&
				vb.Limit == nil && vb.LimitParam == nil && !r41OrderAgg(stmt) && !stmt.winSubSelect && !stmt.hasUpdateTarget() {
				vcp := *vb
				vcp.OrderBy = nil
				ex.Subquery = &vcp
			}
			cp := *body
			cp.From = []FromItem{ex}
			body = &cp
		}
	}
	a, ok := p.r41Arm(stmt, i, it, body, nil)
	if !ok {
		return nil, false
	}
	if limit != nil {
		out, ok := a.parent(stmt, i, it)
		if !ok {
			return nil, false
		}
		cp := *out
		cp.Limit, cp.limitUnfixed = limit, body.limitUnfixed
		return &cp, true
	}
	if it.Join == JoinLeft {
		if a.baseTbl == nil || a.b.TableFunc {
			return nil, false
		}
		// TK_IF_NULL_ROW (substExpr, select.c:3830) is spelled as a CASE on
		// the base table's rowid, which only the NULL row has NULL; under a
		// name no column of the table shadows. A WITHOUT ROWID table's first
		// PRIMARY KEY column serves instead: it is NOT NULL there.
		if a.baseTbl.withoutRowid {
			if len(a.baseTbl.pkColIdx) == 0 {
				return nil, false
			}
			a.f.outerRowid = a.baseTbl.cols[a.baseTbl.pkColIdx[0]].Name
		}
		for _, name := range []string{"rowid", "_rowid_", "oid"} {
			if a.f.outerRowid != "" {
				break
			}
			if _, shadowed := a.f.base[name]; !shadowed {
				a.f.outerRowid = name
				break
			}
		}
		if a.f.outerRowid == "" {
			return nil, false
		}
	}
	return a.parent(stmt, i, it)
}

// r41SeriesBase is r37cOrdinaryBase for a generate_series call, which C's
// flattenSubquery takes like any table (its restriction (3b) on a virtual
// table is omitted), so "(SELECT value FROM generate_series(1,9))" reads the
// series itself. Its arguments must read no column: a derived table cannot
// see the FROM items beside it, and flattened, the call would.
func (p *ReadOnlyPager) r41SeriesBase(b FromItem) (*resolvedTable, bool) {
	if !b.TableFunc || !equalFoldName(b.Table, "generate_series") || b.Schema != "" ||
		b.On != nil || len(b.Using) != 0 || b.Natural || b.GroupLen != 0 || b.GroupAlias != "" || b.HasGroupAlias {
		return nil, false
	}
	if _, isCTE := p.lookupCTE(b.Table); isCTE {
		return nil, false
	}
	for _, a := range b.TableFuncArgs {
		if !exprRefsOnly(a, func(ColumnExpr) bool { return false }) {
			return nil, false
		}
	}
	cols, err := p.vtabScopeColumns(b)
	if err != nil {
		return nil, false
	}
	return &resolvedTable{cols: cols, ipkIndex: -1}, true
}

// r41ArmFlat is one projection body analysed for flattening: its derived
// columns, its base table, and its WHERE and ORDER BY rewritten onto the name
// the base table takes in the parent.
type r41ArmFlat struct {
	f     *r41Flat
	b     FromItem
	where Expr
	order []OrderTerm
	// p and baseTbl are the pager and b's table, for collOf.
	p       *ReadOnlyPager
	baseTbl *resolvedTable
	// multi, when non-nil, is a body of several FROM items
	// (r41FlattenMultiItem), spliced in where the subquery was instead of b.
	multi []FromItem
}

// r41FiringRowRef reports that ce reads the row firing the trigger whose body
// is flattened: a NEW or OLD column or rowid, which binds there wherever the
// flattener moves it, as no FROM item of the parent takes its qualifier.
func (p *ReadOnlyPager) r41FiringRowRef(ce ColumnExpr) bool {
	t := p.r41Trig
	if _, ok := t.pseudoRowSide(ce.Qualifier); !ok || ce.Schema != "" {
		return false
	}
	if _, ok := buildColIndex(t.cols)[r33sFoldIdent(ce.Name)]; ok {
		return true
	}
	return isRowidAliasName(ce.Name) && !t.noRowid
}

// r41OrderedLevels counts the ORDER BY clauses down body's chain of
// one-subquery FROM clauses, body's own included.
func r41OrderedLevels(body *SelectStmt) int {
	n := 0
	for ; body != nil; body = body.From[0].Subquery {
		if len(body.OrderBy) != 0 {
			n++
		}
		if len(body.From) != 1 {
			break
		}
	}
	return n
}

// r41Arm analyses body, the subquery of stmt's FROM item i (it), as a
// projection of one ordinary table. names, when non-nil, are the derived
// column names -- a compound's come from its leftmost arm alone.
func (p *ReadOnlyPager) r41Arm(stmt *SelectStmt, i int, it FromItem, body *SelectStmt, names []string) (*r41ArmFlat, bool) {
	view := i < len(stmt.From) && stmt.From[i].Subquery == nil && stmt.From[i].Table != ""
	if view {
		_, isCTE := p.lookupCTE(stmt.From[i].Table)
		view = !isCTE || stmt.From[i].Schema != ""
	}
	nested := len(body.From) == 1 && body.From[0].Subquery != nil
	// A body that reads a subquery of its own flattens that one first -- the
	// same end state C reaches by flattening outermost-first and restarting.
	if nested {
		ordered := len(body.OrderBy) != 0
		if stmt.hasUpdateTarget() && r41OrderedLevels(body) > 1 {
			// C flattens the outermost body first and, under SF_OrderByReqd,
			// deletes no ORDER BY, so restriction (11) leaves the second
			// ordered level a subquery sorted on its own: the parent's sort
			// keeps its order among ties. Flattened from the inside, that
			// order is deleted.
			return nil, false
		}
		body = p.r41Flatten(body, false)
		if !ordered && len(body.OrderBy) != 0 {
			// The ORDER BY came up from that subquery, which C meets as an
			// item of stmt: deleted there (tag-select-0230), or keeping the
			// subquery out of stmt as r41FlattenItem keeps a body.
			if (len(stmt.OrderBy) != 0 || len(stmt.From) > 1 || stmt.flatOrderless) && !r41OrderAgg(stmt) && !stmt.winSubSelect && !stmt.hasUpdateTarget() {
				cp := *body
				cp.OrderBy = nil
				body = &cp
			} else if len(stmt.OrderBy) != 0 || selectIsAggregateQuery(stmt) || !stmt.hasUpdateTarget() && (i != 0 || !stmt.winSubSelect && r41ComplexResult(stmt)) {
				return nil, false
			}
		}
	}
	if body.Distinct || len(body.GroupBy) != 0 || body.Having != nil || len(body.Compound) != 0 ||
		body.Limit != nil || body.LimitParam != nil ||
		body.Offset != nil || body.OffsetParam != nil || len(body.Windows) != 0 ||
		len(body.CTEs) != 0 || body.ValuesArms != 0 ||
		body.FromNestedParenJoin || len(body.From) != 1 || p.r41BodyRowidRefused(body) {
		return nil, false
	}
	b := body.From[0]
	tbl, ok := p.r37cOrdinaryBase(b)
	if !ok && names == nil {
		tbl, ok = p.r41SeriesBase(b)
	}
	if !ok {
		return nil, false
	}
	f := &r41Flat{
		p:       p,
		dName:   it.Alias,
		byName:  map[string]int{},
		base:    map[string]string{},
		others:  map[string]bool{},
		scopes:  map[string]bool{},
		aliases: map[string]bool{},
		winSubs: cSelectIsAggregate(stmt),
	}
	for _, c := range tbl.cols {
		// A table's hidden column is one the derived table hides and the base
		// shows. Only a table-valued function's are taken, where a hidden
		// name stays in base, so a parent reference to it declines
		// (parentRef) rather than newly binding.
		if c.Hidden && !b.TableFunc {
			return nil, false
		}
		f.base[r33sFoldIdent(c.Name)] = c.Name
	}
	if p.mayHoldIntReal() {
		f.otherOf = map[string]string{}
	}
	for j, o := range stmt.From {
		if j == i {
			continue
		}
		name, cols, ok := p.r41ItemNamesWith(o, true)
		if !ok {
			return nil, false
		}
		named := name != "" && !f.scopes[r33sFoldIdent(name)] && o.Schema == "" && len(o.Using) == 0 && !o.Natural
		if name != "" {
			if dup := r33sFoldIdent(name); f.scopes[dup] {
				for c, q := range f.otherOf {
					if r33sFoldIdent(q) == dup {
						f.otherOf[c] = ""
					}
				}
			}
			f.scopes[r33sFoldIdent(name)] = true
		}
		for _, c := range cols {
			l := r33sFoldIdent(c)
			if f.otherOf != nil {
				if _, seen := f.otherOf[l]; seen || f.others[l] || !named {
					f.otherOf[l] = ""
				} else {
					f.otherOf[l] = name
				}
			}
			f.others[l] = true
		}
	}
	if f.dName != "" && !f.scopes[r33sFoldIdent(f.dName)] {
		f.alias = f.dName
	} else {
		// A name another FROM item also has ("FROM t, t") is one no reference
		// may qualify by, as it would be ambiguous; with none, the body takes
		// a name of its own.
		if f.dName != "" && !r41WalkStmt(stmt, func(c ColumnExpr) bool { return !equalFoldName(c.Qualifier, f.dName) },
			func(q string) bool { return !equalFoldName(q, f.dName) }) {
			return nil, false
		}
		for n := 1; ; n++ {
			f.alias = fmt.Sprintf("sqlite_flat_%d", n)
			if !f.scopes[r33sFoldIdent(f.alias)] {
				break
			}
		}
	}
	for _, c := range stmt.Columns {
		if !c.Star && c.HasAlias {
			f.aliases[r33sFoldIdent(c.Alias)] = true
		}
	}

	// The body, rewritten onto the base table's new scope name.
	bName := b.Alias
	if bName == "" {
		bName = b.Table
	}
	outerOK := false
	inBody := func(ce ColumnExpr) (Expr, bool) {
		if ce.Schema != "" || ce.UsingRepr || ce.UsingPinned {
			return nil, false
		}
		if ce.Qualifier != "" && !equalFoldName(ce.Qualifier, bName) {
			// Correlated to an enclosing query. C binds it before it
			// flattens; in the WHERE of a body taken under a window it keeps
			// binding outward where nothing of stmt takes its qualifier,
			// and the window's sub-select is planned as C plans it, under
			// the nQueryLoop its query started with.
			if f.scopes[r33sFoldIdent(ce.Qualifier)] || equalFoldName(ce.Qualifier, f.alias) || !outerOK && !p.r41FiringRowRef(ce) {
				return nil, false
			}
			return ce, true
		}
		decl, ok := f.base[r33sFoldIdent(ce.Name)]
		if !ok {
			// The rowid of the base table, which the parent reads as its own.
			if !isRowidName(r33sFoldIdent(ce.Name)) || tbl.withoutRowid || b.TableFunc {
				return nil, false
			}
			return ColumnExpr{Qualifier: f.alias, Name: ce.Name}, true
		}
		return ColumnExpr{Qualifier: f.alias, Name: decl}, true
	}
	nondet := selectCallsNondeterministicFunc(body)
	for _, c := range body.Columns {
		if c.Star {
			if c.StarQualifier != "" && !equalFoldName(c.StarQualifier, bName) {
				return nil, false
			}
			for _, tc := range tbl.cols {
				if tc.Hidden {
					continue
				}
				f.cols = append(f.cols, r41DerivedCol{name: tc.Name, base: tc.Name})
			}
			continue
		}
		ce, isCol := c.Expr.(ColumnExpr)
		if isCol && ce.Qualifier != "" && !equalFoldName(ce.Qualifier, bName) {
			// Not a base column: a firing-row read, copied like an expression.
			isCol = false
		}
		if !isCol {
			if names != nil && !p.mayHoldIntReal() || containsAggregate(c.Expr) || exprHasWindow(c.Expr) ||
				!nondet && r41MaySubtype(c.Expr) {
				return nil, false
			}
			// sqlite3ColumnsFromExprList names an unaliased item that peels to
			// a column ("g COLLATE nocase") by that column, not by its text.
			if _, peeled := skipCollateAndLikely(c.Expr).(ColumnExpr); peeled && !c.HasAlias {
				return nil, false
			}
			// A subquery is copied into the parent with the rest of the
			// expression (substSelect), renamed onto the base table's new
			// name like one of the WHERE. Only a plan is made of it: run, the
			// body keeps its own.
			var subRW func(*SelectStmt) (*SelectStmt, bool)
			if p.r41PlanOnly {
				subRW = f.bodySub(bName)
			}
			rw, ok := r41RewriteS(c.Expr, inBody, subRW)
			if !ok {
				return nil, false
			}
			dc := r41DerivedCol{name: c.Text, expr: rw}
			if c.HasAlias {
				dc.name = c.Alias
			}
			f.cols = append(f.cols, dc)
			continue
		}
		_, isBase := f.base[r33sFoldIdent(ce.Name)]
		unaliasedRowid := !isBase && !c.HasAlias
		if unaliasedRowid && (nested || c.cName == "") {
			return nil, false
		}
		e, ok := inBody(ce)
		if !ok {
			return nil, false
		}
		dc := r41DerivedCol{base: e.(ColumnExpr).Name}
		dc.name = dc.base
		switch {
		case c.HasAlias:
			dc.name = c.Alias
		case unaliasedRowid && view:
			// A view's columns are named once it is resolved, a rowid after
			// the INTEGER PRIMARY KEY, if any (sqlite3ColumnsFromExprList); a
			// subquery's before, by the token.
			dc.name = "rowid"
			if tbl.ipkIndex >= 0 && tbl.ipkIndex < len(tbl.cols) {
				dc.name = tbl.cols[tbl.ipkIndex].Name
			}
		case c.cName != "":
			dc.name = c.cName // named before resolution (nameValuesColumnsPreResolve)
		}
		f.cols = append(f.cols, dc)
	}
	if names != nil {
		if len(names) != len(f.cols) {
			return nil, false
		}
		for k := range f.cols {
			f.cols[k].name = names[k]
		}
	}
	// The derived table's names are sqlite3ColumnsFromExprList's (select.c:2287).
	dnames := make([]string, len(f.cols))
	for k := range f.cols {
		dnames[k] = f.cols[k].name
	}
	for k, n := range trueFalseColumnNames(dnames) {
		f.cols[k].name = n
	}
	for k, dc := range f.cols {
		l := r33sFoldIdent(dc.name)
		if _, dup := f.byName[l]; dup {
			return nil, false // named "x:1" on the derived side; no alias spells that
		}
		f.byName[l] = k
	}
	var bodyOrder []OrderTerm
	for _, ot := range body.OrderBy {
		// Resolved in the BODY's scope first, the way resolveOrderGroupBy did it
		// there (resolve.c:1815-1836): an alias of a body result column, then
		// an ordinal, then an expression over the base table.
		e := ot.Expr
		if ce, isCol := e.(ColumnExpr); isCol && ce.Qualifier == "" && ce.Schema == "" {
			if k, aliased := r41BodyAlias(body, ce.Name); aliased {
				if ot.Expr = f.colExpr(k); r41ReadsAsOrdinal(ot.Expr) {
					return nil, false
				}
				bodyOrder = append(bodyOrder, ot)
				continue
			}
		}
		if lit, isLit := e.(LiteralExpr); isLit {
			if lit.Val.Typ != Int || lit.Val.I < 1 || lit.Val.I > int64(len(f.cols)) {
				return nil, false
			}
			if ot.Expr = f.colExpr(int(lit.Val.I - 1)); r41ReadsAsOrdinal(ot.Expr) {
				return nil, false
			}
			bodyOrder = append(bodyOrder, ot)
			continue
		}
		if _, isColl := e.(CollateExpr); isColl {
			peeled := skipCollateAndLikely(e)
			if _, isLit := peeled.(LiteralExpr); isLit {
				return nil, false
			}
			if ce, isCol := peeled.(ColumnExpr); isCol && ce.Qualifier == "" {
				if _, aliased := r41BodyAlias(body, ce.Name); aliased {
					return nil, false
				}
			}
		}
		if containsAggregate(e) {
			return nil, false
		}
		rw, ok := r41Rewrite(e, inBody)
		if !ok {
			return nil, false
		}
		ot.Expr = rw
		bodyOrder = append(bodyOrder, ot)
	}
	var bodyWhere Expr
	if body.Where != nil {
		if containsAggregate(body.Where) {
			return nil, false
		}
		// A name no column of the table has and a result column's alias
		// gives is a copy of that result expression (lookupName under
		// NC_UEList, resolve.c), made before the flattener sees the WHERE.
		inWhere := func(ce ColumnExpr) (Expr, bool) {
			if e, ok := inBody(ce); ok || ce.Qualifier != "" || ce.Schema != "" || ce.UsingRepr || ce.UsingPinned ||
				isRowidName(r33sFoldIdent(ce.Name)) {
				return e, ok
			}
			j := slices.IndexFunc(body.Columns, func(sc SelectColumn) bool {
				return !sc.Star && sc.HasAlias && equalFoldName(sc.Alias, ce.Name)
			})
			if j < 0 {
				return nil, false
			}
			e := body.Columns[j].Expr
			if containsAggregate(e) || exprHasWindow(e) || exprContainsSubquery(e) {
				return nil, false
			}
			return r41Rewrite(e, inBody)
		}
		outerOK = p.r41WinParent
		w, ok := r41RewriteS(body.Where, inWhere, f.bodySub(bName))
		outerOK = false
		if !ok {
			return nil, false
		}
		bodyWhere = w
	}
	return &r41ArmFlat{f: f, b: b, where: bodyWhere, order: bodyOrder, p: p, baseTbl: tbl}, true
}

// r41BodyRowidRefused is whether body may name a rowid anywhere but in its
// result columns and WHERE, where r41Arm reads it as the base table's, or in
// a subquery there whose own FROM clause binds it.
func (p *ReadOnlyPager) r41BodyRowidRefused(body *SelectStmt) bool {
	cp := *body
	cp.Columns, cp.Where = nil, nil
	if r37cMayReferenceRowid(&cp) {
		return true
	}
	return !p.r41RowidsBoundInside(&SelectStmt{Columns: body.Columns, Where: body.Where}, nil, func(ColumnExpr) bool { return true })
}

// columnColl is sqlite3ExprCollSeq of a column of stmt that is no reference
// to an expression column: "" for one with no sequence. FROM item i is the
// subquery being flattened; a column of its base table, or of another
// ordinary table of stmt, is looked up, and anything else is not known.
func (a *r41ArmFlat) columnColl(stmt *SelectStmt, i int) func(ColumnExpr) (string, bool) {
	seq := func(c columnInfo) string {
		if c.NoCollation {
			return ""
		}
		if c.Collation == "" {
			return "BINARY"
		}
		return c.Collation
	}
	return func(ce ColumnExpr) (string, bool) {
		if ce.Schema != "" || ce.UsingRepr || ce.UsingPinned {
			return "", false
		}
		// A bare derived column: the base table's own column after the flatten.
		if k, ok := a.f.derivedCol(ce); ok {
			if a.f.cols[k].expr != nil {
				return a.copyCollation(a.f.cols[k].expr)
			}
			if a.baseTbl == nil {
				return "", false
			}
			for _, c := range a.baseTbl.cols {
				if equalFoldName(c.Name, a.f.cols[k].base) {
					return seq(c), true
				}
			}
			return "", false
		}
		match, found := columnInfo{}, 0
		for j, o := range stmt.From {
			if j == i {
				continue
			}
			b := o
			b.On = nil
			tbl, ok := a.p.r37cOrdinaryBase(b)
			name := o.Alias
			if name == "" {
				name = o.Table
			}
			if ce.Qualifier != "" && !equalFoldName(ce.Qualifier, name) {
				continue
			}
			if !ok {
				return "", false
			}
			for _, c := range tbl.cols {
				if equalFoldName(c.Name, ce.Name) {
					match = c
					found++
				}
			}
		}
		if found != 1 {
			return "", false
		}
		return seq(match), true
	}
}

// keyCopy is a window key that is a reference to an expression column alone,
// as substExpr leaves it: the copy under an explicit COLLATE of the sequence
// sqlite3ExprCollSeq gives the expression in the body (select.c:3858-3866),
// which is all a key's sort and peer tests read of it. false for any other
// reference, and where that sequence is not known.
func (a *r41ArmFlat) keyCopy(ce ColumnExpr) (Expr, bool) {
	f := a.f
	k, ok := f.derivedCol(ce)
	if !ok || f.cols[k].expr == nil || ce.Schema != "" || ce.UsingRepr || ce.UsingPinned {
		return nil, false
	}
	n, ok := f.parentRef(ce)
	if !ok {
		return nil, false
	}
	if _, isCol := n.(ColumnExpr); isCol {
		return nil, false
	}
	coll, ok := a.copyCollation(f.cols[k].expr)
	if !ok {
		return nil, false
	}
	return CollateExpr{X: n, Name: coll}, true
}

// copyCollation is sqlite3ExprCollSeq of an expression column's copy: through
// CAST and unary plus to a COLLATE or a column of the base table, BINARY for
// anything else with no COLLATE in it.
func (a *r41ArmFlat) copyCollation(e Expr) (string, bool) {
	for {
		switch x := e.(type) {
		case CastExpr:
			e = x.X
			continue
		case UnaryExpr:
			if x.Op == "+" {
				e = x.X
				continue
			}
		case CollateExpr:
			return x.Name, true
		case ColumnExpr:
			if a.baseTbl == nil || x.Schema != "" || x.Qualifier != "" && !equalFoldName(x.Qualifier, a.f.alias) {
				return "", false
			}
			for _, c := range a.baseTbl.cols {
				if equalFoldName(c.Name, x.Name) {
					if c.NoCollation || c.Collation == "" {
						return "BINARY", true
					}
					return c.Collation, true
				}
			}
			return "", false
		}
		break
	}
	if exprHasCollate(e) {
		return "", false
	}
	return "BINARY", true
}

// parent is stmt with FROM item i (it) replaced by the arm's base table and
// every reference to the derived table substituted -- substSelect over the
// parent (select.c:4672-4682).
func (a *r41ArmFlat) parent(stmt *SelectStmt, i int, it FromItem) (*SelectStmt, bool) {
	f, b, bodyWhere, bodyOrder := a.f, a.b, a.where, a.order
	if f.hasExprCol() {
		// Item i's ON is it.On, which the flattened item takes.
		withOn := *stmt
		withOn.From = slices.Clone(stmt.From)
		withOn.From[i].On = it.On
		colls := r41OperandColls{copy: a.copyCollation, column: a.columnColl(stmt, i)}
		decline, wrap := f.exprColCompared(&withOn, colls)
		if decline {
			return nil, false
		}
		if wrap {
			ws, ok := f.wrapComparedLeft(&withOn, colls)
			if !ok {
				return nil, false
			}
			stmt, it.On = ws, ws.From[i].On
		}
	}
	f.aliasExpr, f.aliasOn = map[string]Expr{}, false
	sub := func(ce ColumnExpr) (Expr, bool) { return f.parentRef(ce) }
	rewrite := func(e Expr) (Expr, bool) {
		return r41RewriteWK(e, sub, a.keyCopy, f.substSub, a.p != nil && a.p.r41WinParent)
	}
	out := *stmt
	out.Columns = nil
	for _, c := range stmt.Columns {
		if c.Star {
			if c.StarQualifier == "" {
				if len(stmt.From) != 1 {
					return nil, false
				}
				out.Columns = append(out.Columns, f.starColumns()...)
				continue
			}
			if f.dName != "" && equalFoldName(c.StarQualifier, f.dName) {
				out.Columns = append(out.Columns, f.starColumns()...)
				continue
			}
			if !f.scopes[r33sFoldIdent(c.StarQualifier)] {
				return nil, false
			}
			out.Columns = append(out.Columns, c)
			continue
		}
		e, ok := rewrite(c.Expr)
		if !ok {
			return nil, false
		}
		if c.HasAlias {
			// lookupName's alias arm takes the FIRST result column so named
			// (resolve.c:664-667, the ENAME_NAME loop over pEList).
			if l := r33sFoldIdent(c.Alias); !r41Has(f.aliasExpr, l) {
				if containsAggregate(e) || exprHasWindow(e) {
					f.aliasExpr[l] = nil
				} else {
					f.aliasExpr[l] = e
				}
			}
		}
		if ce, isCol := c.Expr.(ColumnExpr); isCol && !c.HasAlias {
			if k, ok := f.derivedCol(ce); ok {
				// generateColumnNames reports the derived column's own name.
				c.Alias, c.HasAlias = f.cols[k].name, true
			}
		}
		c.Expr = e
		if c.blanked != nil {
			if c.blanked, ok = rewrite(c.blanked); !ok {
				return nil, false
			}
		}
		out.Columns = append(out.Columns, c)
	}
	out.From = append([]FromItem(nil), stmt.From...)
	for j := range out.From {
		if len(out.From[j].TableFuncArgs) != 0 {
			args := make([]Expr, len(out.From[j].TableFuncArgs))
			for k, a := range out.From[j].TableFuncArgs {
				na, ok := rewrite(a)
				if !ok {
					return nil, false
				}
				args[k] = na
			}
			out.From[j].TableFuncArgs = args
		}
		if out.From[j].On == nil {
			continue
		}
		on, ok := rewrite(out.From[j].On)
		if !ok {
			return nil, false
		}
		out.From[j].On = on
	}
	var itOn Expr
	if it.On != nil {
		on, ok := rewrite(it.On)
		if !ok {
			return nil, false
		}
		itOn = on
	}
	if f.outerRowid != "" && bodyWhere != nil {
		// The body's WHERE joins the ON clause of the outer join it now sits
		// in (select.c:4618, sqlite3SetJoinExpr with EP_OuterON).
		if itOn == nil {
			itOn = bodyWhere
		} else {
			itOn = BinaryExpr{Op: "AND", L: bodyWhere, R: itOn}
		}
		bodyWhere = nil
	}
	out.From[i] = FromItem{
		Table:        b.Table,
		Schema:       b.Schema,
		Alias:        f.alias,
		Join:         it.Join,
		CrossKeyword: it.CrossKeyword,
		On:           itOn,
		IndexedBy:    b.IndexedBy,
		NotIndexed:   b.NotIndexed,
		flattened:    true,
		// A table-valued function's call (r41SeriesBase): its arguments read
		// no column, so they mean the same in the parent.
		TableFunc:     b.TableFunc,
		TableFuncArgs: b.TableFuncArgs,
	}
	// WHERE, GROUP BY, HAVING and ORDER BY are resolved with the result list
	// in view (NC_UEList, resolve.c:1996-2007), so a name there that no FROM
	// item has may be a result ALIAS.
	f.aliasOn = true
	w := stmt.Where
	if w != nil {
		rw, ok := rewrite(w)
		if !ok {
			return nil, false
		}
		w = rw
	}
	switch {
	case bodyWhere == nil:
		out.Where = w
	case w == nil:
		out.Where = bodyWhere
	default:
		out.Where = BinaryExpr{Op: "AND", L: bodyWhere, R: w}
	}
	if len(stmt.GroupBy) != 0 {
		out.GroupBy = make([]Expr, len(stmt.GroupBy))
		for k, g := range stmt.GroupBy {
			rg, ok := rewrite(g)
			if !ok {
				return nil, false
			}
			out.GroupBy[k] = rg
		}
	}
	if stmt.Having != nil {
		h, ok := rewrite(stmt.Having)
		if !ok {
			return nil, false
		}
		out.Having = h
	}
	if len(stmt.OrderBy) != 0 {
		out.OrderBy = make([]OrderTerm, len(stmt.OrderBy))
		for k, ot := range stmt.OrderBy {
			// resolveOrderGroupBy tries an ORDER BY term as a result-column
			// ALIAS before anything else (resolve.c:1815-1824, resolveAsName on
			// the COLLATE/likely-peeled term), so such a term is not a column
			// reference at all and is left exactly as written.
			if ce, isCol := skipCollateAndLikely(ot.Expr).(ColumnExpr); isCol && ce.Qualifier == "" && ce.Schema == "" &&
				f.aliases[r33sFoldIdent(ce.Name)] {
				out.OrderBy[k] = ot
				continue
			}
			e, ok := rewrite(ot.Expr)
			if !ok {
				return nil, false
			}
			ot.Expr = e
			out.OrderBy[k] = ot
		}
	}
	if bodyOrder != nil {
		out.OrderBy = bodyOrder
	}
	if r41NamesAColumn(stmt.LimitParam) || r41NamesAColumn(stmt.OffsetParam) {
		return nil, false
	}
	if a.multi != nil {
		first := out.From[i]
		spliced := append([]FromItem(nil), a.multi...)
		spliced[0].Join, spliced[0].CrossKeyword = first.Join, first.CrossKeyword
		switch {
		case first.On == nil:
		case spliced[0].On == nil:
			spliced[0].On = first.On
		default:
			spliced[0].On = BinaryExpr{Op: "AND", L: spliced[0].On, R: first.On}
		}
		from := append([]FromItem(nil), out.From[:i]...)
		from = append(from, spliced...)
		out.From = append(from, out.From[i+1:]...)
	}
	return &out, true
}

// r41BodyAlias reports which of body's result columns carries the explicit
// alias name -- resolveAsName's match (resolve.c:1490-1510), which only an AS name
// makes.
func r41BodyAlias(body *SelectStmt, name string) (int, bool) {
	k := 0
	for _, c := range body.Columns {
		if c.Star {
			return 0, false // positions past a "*" are the table's, not counted here
		}
		if c.HasAlias && equalFoldName(c.Alias, name) {
			return k, true
		}
		k++
	}
	return 0, false
}

// r41OrderAgg is SF_OrderByReqd on the parent: it aggregates, and some
// aggregate it calls is not count(), min() or max() -- the three built-ins
// that carry SQLITE_FUNC_ANYORDER (func.c:3314-3370), which resolve.c:1366-1371
// turns into NC_OrderAgg for every OTHER aggregate. Every clause is scanned,
// not just the result set C scans at resolve.c:1982: an aggregate spelled only
// in HAVING or ORDER BY answers true, which keeps the body's ORDER BY and so
// keeps the statement off the flattener rather than guessing.
func r41OrderAgg(stmt *SelectStmt) bool {
	found := false
	visit := func(fc FuncExpr) bool {
		if isAggregateCall(fc) {
			switch r33sFoldIdent(fc.Name) {
			case "count", "min", "max":
			default:
				found = true
			}
		}
		return !found
	}
	for _, c := range stmt.Columns {
		if !c.Star {
			walkExprShallow(c.Expr, visit)
		}
	}
	walkExprShallow(stmt.Having, visit)
	for _, ot := range stmt.OrderBy {
		walkExprShallow(ot.Expr, visit)
	}
	return found
}

// r41ComplexResult is SF_ComplexResult (select.c:6342): some result
// expression carries EP_HasFunc or EP_Subquery. LIKE, GLOB and MATCH are
// function calls to the parser (sqlite3ExprFunction), so they count; so does
// any node r41Walk does not know.
func r41ComplexResult(stmt *SelectStmt) bool {
	if stmt.plainResult {
		return false
	}
	for _, c := range stmt.Columns {
		if c.Star {
			continue
		}
		complex := false
		known := r41Walk(c.Expr, func(e Expr) {
			switch e.(type) {
			case FuncExpr, LikeExpr, GlobExpr, MatchExpr:
				complex = true
			}
		})
		if complex || !known {
			return true
		}
	}
	return false
}

// r41Walk visits every node of e, and reports false if e holds a node it does
// not descend into (a subquery, RAISE(), or a kind it does not know).
func r41Walk(e Expr, visit func(Expr)) bool {
	return r41WalkQ(e, visit, nil)
}

// r41WalkQ is r41Walk that steps over, as known, a subquery subOK accepts.
func r41WalkQ(e Expr, visit func(Expr), subOK func(*SelectStmt) bool) bool {
	known := true
	var walk func(Expr)
	walk = func(e Expr) {
		if e == nil || !known {
			return
		}
		visit(e)
		switch x := e.(type) {
		case LiteralExpr, ParamExpr, ColumnExpr:
		case UnaryExpr:
			walk(x.X)
		case BinaryExpr:
			walk(x.L)
			walk(x.R)
		case IsNullExpr:
			walk(x.X)
		case InExpr:
			if x.Sub != nil && (subOK == nil || !subOK(x.Sub)) {
				known = false
				return
			}
			walk(x.X)
			for _, a := range x.List {
				walk(a)
			}
		case SubqueryExpr:
			if subOK == nil || !subOK(x.Stmt) {
				known = false
			}
		case ExistsExpr:
			if subOK == nil || !subOK(x.Stmt) {
				known = false
			}
		case BetweenExpr:
			walk(x.X)
			walk(x.Lo)
			walk(x.Hi)
		case LikeExpr:
			walk(x.X)
			walk(x.Pattern)
			walk(x.Escape)
		case GlobExpr:
			walk(x.X)
			walk(x.Pattern)
		case MatchExpr:
			walk(x.X)
			walk(x.Pattern)
		case CollateExpr:
			walk(x.X)
		case CastExpr:
			walk(x.X)
		case FuncExpr:
			for _, a := range x.walkArgs() {
				walk(a)
			}
			walk(x.Filter)
		case CaseExpr:
			walk(x.Base)
			for _, w := range x.Whens {
				walk(w.When)
				walk(w.Then)
			}
			walk(x.Else)
		case RowExpr:
			for _, a := range x.Elems {
				walk(a)
			}
		default:
			known = false
		}
	}
	walk(e)
	return known
}

// starColumns is a "*" (or "<derived>.*") over the derived table, spelled out:
// each derived column under its own name.
func (f *r41Flat) starColumns() []SelectColumn {
	out := make([]SelectColumn, len(f.cols))
	for k, dc := range f.cols {
		out[k] = SelectColumn{
			Expr:  f.colExpr(k),
			Alias: dc.name, HasAlias: true, Text: dc.name, RawText: dc.name,
		}
	}
	return out
}

// r41ReadsAsOrdinal reports whether e, moved into the parent's ORDER BY, would
// read there as a column ordinal rather than the constant it is.
func r41ReadsAsOrdinal(e Expr) bool {
	_, ok := orderByOrdinal(e)
	return ok
}

// colExpr is what a reference to derived column k becomes in the parent.
func (f *r41Flat) colExpr(k int) Expr {
	if f.cols[k].expr != nil {
		if f.outerRowid != "" {
			return CaseExpr{nullRow: true, Whens: []WhenClause{{
				When: IsNullExpr{X: ColumnExpr{Qualifier: f.alias, Name: f.outerRowid}, Not: true},
				Then: f.cols[k].expr,
			}}}
		}
		return f.cols[k].expr
	}
	return ColumnExpr{Qualifier: f.alias, Name: f.cols[k].base}
}

// derivedCol reports which derived column ce names, if it names one.
func (f *r41Flat) derivedCol(ce ColumnExpr) (int, bool) {
	if ce.Qualifier != "" && (f.dName == "" || !equalFoldName(ce.Qualifier, f.dName)) {
		return 0, false
	}
	k, ok := f.byName[r33sFoldIdent(ce.Name)]
	return k, ok
}

// parentRef is substExpr's TK_COLUMN arm for one parent reference, refusing
// every reference whose binding the rewrite could change (see
// r41FlattenProjection).
func (f *r41Flat) parentRef(ce ColumnExpr) (Expr, bool) {
	if ce.UsingRepr || ce.UsingPinned {
		return nil, false
	}
	l := r33sFoldIdent(ce.Name)
	if ce.Qualifier != "" {
		if f.dName == "" && equalFoldName(ce.Qualifier, f.alias) {
			return nil, false // the invented name would newly resolve
		}
		if f.dName == "" || !equalFoldName(ce.Qualifier, f.dName) {
			return ce, true // another FROM item, or an enclosing query
		}
		if ce.Schema != "" {
			return nil, false
		}
		k, ok := f.byName[l]
		if !ok {
			return nil, false
		}
		return f.colExpr(k), true
	}
	if ce.Schema != "" {
		return nil, false
	}
	_, isBase := f.base[l]
	if k, ok := f.byName[l]; ok {
		if f.others[l] {
			return nil, false // ambiguous in C; leave the error to the original
		}
		return f.colExpr(k), true
	}
	if f.others[l] {
		if isBase {
			// It would turn ambiguous, so it is given the name of the one
			// item it reads; a result alias of that name is read first by
			// an ORDER BY, which this cannot tell from here.
			if q := f.otherOf[l]; q != "" && !f.aliases[l] {
				ce.Qualifier = q
				return ce, true
			}
			return nil, false
		}
		return ce, true
	}
	// No FROM item has the name, so lookupName tries the result ALIASES next
	// (resolve.c:658-690, "if( cnt==0 && (pNC->ncFlags & NC_UEList)!=0 && zTab==0 )"),
	// and resolveAlias puts a COPY of the aliased expression in its place.
	// Copied here too, because after the rewrite the base table may have a
	// column of that name which would win instead.
	if f.aliasOn {
		if ae, ok := f.aliasExpr[l]; ok {
			if ae == nil {
				return nil, false // "misuse of aliased aggregate" and kin
			}
			return ae, true
		}
	}
	if isBase {
		return nil, false
	}
	return ce, true
}

// subqueryUntouched reports whether substSub takes s.
func (f *r41Flat) subqueryUntouched(s *SelectStmt) bool {
	_, ok := f.substSub(s)
	return ok
}

// r41Scope is the names one SELECT's FROM clause binds, for substSub.
type r41Scope struct {
	quals, cols map[string]bool
	rowid       map[string]bool // r41RowidScope
	known       bool            // every name the scope binds is in quals/cols
	opaque      bool            // a FROM-clause subquery: the scopes outside it are not its own
}

// substSub is substSelect's reach into a subquery of the parent
// (select.c:3914): s with every reference to the derived table replaced by
// its copy, as substExpr replaces one in the parent. false when a name in s
// could bind otherwise than read here -- to a column the flattened base
// table newly exposes, through a scope whose names are not all known, or to
// a result alias of the parent -- or when a copy lands where its implicit
// collating sequence would decide (copyColl), which is spelled only in the
// parent's own clauses.
//
// A name the subquery's own FROM clause binds is its own whatever it spells:
// SQLite resolves the innermost scope first (lookupName, resolve.c). The
// scopes are read only where every item's names are known (r41ItemNames) and
// the subquery defines no CTE of its own; a FROM-clause subquery sees no
// sibling of its own select, so a name it does not bind itself is not
// followed further out.
func (f *r41Flat) substSub(s *SelectStmt) (*SelectStmt, bool) { return f.substSubIn(s, "") }

// bodySub is substSub for a subquery of the BODY, which moves into the parent
// with the body's WHERE: every reference that reaches the body's base table,
// named bName there, is renamed onto the name the base takes in the parent.
// false for any other reference no scope of s binds -- it read an enclosing
// query, past the body, and in the parent the parent's own FROM items come
// first -- and for one through a scope whose names are not all known.
func (f *r41Flat) bodySub(bName string) func(*SelectStmt) (*SelectStmt, bool) {
	return func(s *SelectStmt) (*SelectStmt, bool) { return f.substSubIn(s, bName) }
}

// substSubIn is substSub, or bodySub for a base named bName.
func (f *r41Flat) substSubIn(s *SelectStmt, bName string) (*SelectStmt, bool) {
	inBody := bName != ""
	var stack []r41Scope
	// bound is 1 when a scope of s binds ce, 0 when none does, -1 when that
	// is not known.
	bound := func(ce ColumnExpr) int {
		for k := len(stack) - 1; k >= 0; k-- {
			sc := stack[k]
			if !sc.known || ce.Schema != "" {
				return -1
			}
			if n := r33sFoldIdent(ce.Name); isRowidName(n) {
				if ce.Qualifier != "" {
					n = r33sFoldIdent(ce.Qualifier) + "." + n
				}
				if sc.rowid[n] {
					return 1
				}
			} else if ce.Qualifier != "" {
				if sc.quals[r33sFoldIdent(ce.Qualifier)] {
					return 1
				}
			} else if sc.cols[r33sFoldIdent(ce.Name)] {
				return 1
			}
			if sc.opaque {
				return -1
			}
		}
		return 0
	}
	aliasShadowed := func() bool {
		for _, sc := range stack {
			if sc.quals[r33sFoldIdent(f.alias)] {
				return true
			}
		}
		return false
	}
	col := func(ce ColumnExpr) (Expr, bool) {
		if ce.UsingRepr || ce.UsingPinned {
			return nil, false
		}
		if inBody {
			switch bound(ce) {
			case 1:
				return ce, true
			case -1:
				return nil, false
			}
			if ce.Qualifier != "" && !equalFoldName(ce.Qualifier, bName) {
				return nil, false
			}
			decl, isBase := f.base[r33sFoldIdent(ce.Name)]
			if !isBase || aliasShadowed() {
				return nil, false
			}
			return ColumnExpr{Qualifier: f.alias, Name: decl}, true
		}
		l := r33sFoldIdent(ce.Name)
		_, isBase := f.base[l]
		k, isDerived := f.byName[l]
		qualDerived := ce.Qualifier != "" && f.dName != "" && equalFoldName(ce.Qualifier, f.dName)
		qualAlias := ce.Qualifier != "" && equalFoldName(ce.Qualifier, f.alias)
		mentions := qualDerived || qualAlias || (ce.Qualifier == "" && (isBase || isDerived || f.aliases[l]))
		switch bound(ce) {
		case 1:
			return ce, true
		case -1:
			return ce, !mentions
		}
		if !mentions {
			return ce, true
		}
		if qualAlias && !qualDerived {
			return nil, false // the invented name would newly resolve
		}
		if !isDerived || (ce.Qualifier == "" && f.others[l]) {
			return nil, false
		}
		if aliasShadowed() {
			return nil, false // the copy's own references would bind inside
		}
		return f.colExpr(k), true
	}
	// inner names the sequences of operands inside s, whose columns are not
	// looked up: a copy's column is one of the base table, which has a
	// sequence, named here by the column alone.
	inner := r41OperandColls{
		copy: func(e Expr) (string, bool) {
			switch x := r41SkipCastPlus(e).(type) {
			case CollateExpr:
				return x.Name, true
			case ColumnExpr:
				return "\x00" + r33sFoldIdent(x.Name), true
			}
			if exprHasCollate(e) {
				return "", false
			}
			return "BINARY", true
		},
		column: func(ColumnExpr) (string, bool) { return "", false },
	}
	var walk func(s *SelectStmt, fromItem bool) (*SelectStmt, bool)
	expr := func(e Expr) (Expr, bool) {
		if e == nil {
			return nil, true
		}
		ok := true
		// A renamed base column collates as it did; only a copy can move a
		// sequence (copyColl).
		if !inBody && (!r41WalkQ(e, func(n Expr) {
			if c, d := f.copyColl(n, inner); c != "" || d {
				ok = false
			}
		}, func(*SelectStmt) bool { return true }) || !ok) {
			return e, false
		}
		return r41RewriteW(e, col, func(q *SelectStmt) (*SelectStmt, bool) { return walk(q, false) }, f.winSubs)
	}
	walk = func(s *SelectStmt, fromItem bool) (*SelectStmt, bool) {
		if s == nil {
			return nil, true
		}
		if len(s.CTEs) != 0 || len(s.Windows) != 0 {
			return s, false
		}
		sc := r41Scope{quals: map[string]bool{}, cols: map[string]bool{}, known: f.p != nil, opaque: fromItem}
		for _, it := range s.From {
			if !sc.known {
				break
			}
			if it.TableFunc && !inBody || it.GroupLen != 0 || len(it.NestedGroupSpan) != 0 || it.GroupAlias != "" {
				sc.known = false
				break
			}
			name, cols, ok := f.p.r41ItemNames(it)
			if !ok || name == "" {
				sc.known = false
				break
			}
			sc.quals[r33sFoldIdent(name)] = true
			for _, c := range cols {
				sc.cols[r33sFoldIdent(c)] = true
			}
		}
		if sc.known {
			sc.rowid, sc.known = f.p.r41RowidScope(s, nil)
		}
		stack = append(stack, sc)
		defer func() { stack = stack[:len(stack)-1] }()
		out := *s
		ok := true
		one := func(e Expr) Expr {
			if !ok {
				return e
			}
			n, eok := expr(e)
			if !eok {
				ok = false
			}
			return n
		}
		out.Columns = make([]SelectColumn, len(s.Columns))
		for k, c := range s.Columns {
			if c.Star {
				if c.StarQualifier != "" && !sc.quals[r33sFoldIdent(c.StarQualifier)] &&
					((f.dName != "" && equalFoldName(c.StarQualifier, f.dName)) || equalFoldName(c.StarQualifier, f.alias) ||
						inBody && equalFoldName(c.StarQualifier, bName)) {
					return s, false
				}
			} else {
				c.Expr = one(c.Expr)
				if c.blanked != nil {
					c.blanked = one(c.blanked)
				}
			}
			out.Columns[k] = c
		}
		out.From = append([]FromItem(nil), s.From...)
		for k := range out.From {
			out.From[k].On = one(out.From[k].On)
			if len(out.From[k].TableFuncArgs) != 0 {
				args := make([]Expr, len(out.From[k].TableFuncArgs))
				for j, a := range out.From[k].TableFuncArgs {
					args[j] = one(a)
				}
				out.From[k].TableFuncArgs = args
			}
			if out.From[k].Subquery != nil && ok {
				q, qok := walk(out.From[k].Subquery, true)
				if !qok {
					ok = false
				}
				out.From[k].Subquery = q
			}
		}
		out.Where = one(s.Where)
		if s.GroupBy != nil {
			out.GroupBy = make([]Expr, len(s.GroupBy))
			for k, g := range s.GroupBy {
				out.GroupBy[k] = one(g)
			}
		}
		out.Having = one(s.Having)
		if s.OrderBy != nil {
			out.OrderBy = make([]OrderTerm, len(s.OrderBy))
			for k, ot := range s.OrderBy {
				ot.Expr = one(ot.Expr)
				out.OrderBy[k] = ot
			}
		}
		out.LimitParam, out.OffsetParam = one(s.LimitParam), one(s.OffsetParam)
		if s.Compound != nil {
			out.Compound = make([]CompoundArm, len(s.Compound))
			for k, a := range s.Compound {
				if ok {
					// An arm is a select of its own beside this one, not
					// inside it.
					stack = stack[:len(stack)-1]
					q, qok := walk(a.Stmt, fromItem)
					stack = append(stack, sc)
					if !qok {
						ok = false
					}
					a.Stmt = q
				}
				out.Compound[k] = a
			}
		}
		if !ok {
			return s, false
		}
		return &out, true
	}
	return walk(s, false)
}

func r41Has(m map[string]Expr, k string) bool {
	_, ok := m[k]
	return ok
}

// r41NamesAColumn reports whether e names any column at all.
func r41NamesAColumn(e Expr) bool {
	if e == nil {
		return false
	}
	found := false
	_, ok := r41Rewrite(e, func(ce ColumnExpr) (Expr, bool) {
		found = true
		return ce, true
	})
	return found || !ok
}

// r41Rewrite returns e with every column reference replaced by fn's answer, or
// false when fn refuses one or e holds a node the rewrite does not reach into:
// a subquery of any kind, a window function and RAISE().
func r41Rewrite(e Expr, fn func(ColumnExpr) (Expr, bool)) (Expr, bool) {
	return r41RewriteQ(e, fn, nil)
}

// r41RewriteQ is r41Rewrite that lets a subquery through, unchanged, whenever
// subOK accepts it.
func r41RewriteQ(e Expr, fn func(ColumnExpr) (Expr, bool), subOK func(*SelectStmt) bool) (Expr, bool) {
	var subRW func(*SelectStmt) (*SelectStmt, bool)
	if subOK != nil {
		subRW = func(s *SelectStmt) (*SelectStmt, bool) { return s, subOK(s) }
	}
	return r41RewriteS(e, fn, subRW)
}

// r41RewriteS is r41Rewrite that puts subRW's answer in place of every
// subquery, or fails when subRW is nil or refuses one.
func r41RewriteS(e Expr, fn func(ColumnExpr) (Expr, bool), subRW func(*SelectStmt) (*SelectStmt, bool)) (Expr, bool) {
	return r41RewriteW(e, fn, subRW, false)
}

// r41RewriteW is r41RewriteS that, with winOK, reaches into a window
// function: its arguments and FILTER like any call's, its PARTITION BY and
// ORDER BY only where a reference in them is replaced by a column, and its
// frame offsets where none is, since any other copy there would bring a
// collating sequence of its own.
func r41RewriteW(e Expr, fn func(ColumnExpr) (Expr, bool), subRW func(*SelectStmt) (*SelectStmt, bool), winOK bool) (Expr, bool) {
	return r41RewriteWK(e, fn, nil, subRW, winOK)
}

// r41RewriteWK is r41RewriteW where keyCopy, when given, may replace a
// PARTITION BY or ORDER BY term that is a reference alone by a copy that is
// not a column, carrying the reference's collating sequence explicitly.
func r41RewriteWK(e Expr, fn, keyCopy func(ColumnExpr) (Expr, bool), subRW func(*SelectStmt) (*SelectStmt, bool), winOK bool) (Expr, bool) {
	var ok = true
	kept := func(e Expr) {
		if _, kok := r41RewriteS(e, func(ce ColumnExpr) (Expr, bool) {
			n, cok := fn(ce)
			same, isCol := n.(ColumnExpr)
			return n, cok && isCol && same == ce
		}, nil); e != nil && !kok {
			ok = false
		}
	}
	// A PARTITION BY or ORDER BY term: a reference replaced by a column
	// keeps that column's collating sequence.
	key := func(e Expr) Expr {
		if ce, isCol := e.(ColumnExpr); isCol && keyCopy != nil {
			if n, kok := keyCopy(ce); kok {
				return n
			}
		}
		n, kok := r41RewriteS(e, func(ce ColumnExpr) (Expr, bool) {
			n, cok := fn(ce)
			_, isCol := n.(ColumnExpr)
			return n, cok && isCol
		}, nil)
		if e != nil && !kok {
			ok = false
			return e
		}
		return n
	}
	sub := func(s *SelectStmt) *SelectStmt {
		if subRW == nil {
			ok = false
			return s
		}
		n, sok := subRW(s)
		if !sok {
			ok = false
			return s
		}
		return n
	}
	var rw func(Expr) Expr
	list := func(es []Expr) []Expr {
		if es == nil {
			return nil
		}
		out := make([]Expr, len(es))
		for k, x := range es {
			out[k] = rw(x)
		}
		return out
	}
	rw = func(e Expr) Expr {
		if !ok || e == nil {
			return e
		}
		switch x := e.(type) {
		case LiteralExpr, ParamExpr:
			return e
		case ColumnExpr:
			n, cok := fn(x)
			if !cok {
				ok = false
				return e
			}
			return n
		case UnaryExpr:
			x.X = rw(x.X)
			return x
		case BinaryExpr:
			x.L, x.R = rw(x.L), rw(x.R)
			return x
		case IsNullExpr:
			x.X = rw(x.X)
			return x
		case InExpr:
			if x.Sub != nil {
				x.Sub = sub(x.Sub)
			}
			x.X, x.List = rw(x.X), list(x.List)
			return x
		case SubqueryExpr:
			x.Stmt = sub(x.Stmt)
			return x
		case ExistsExpr:
			x.Stmt = sub(x.Stmt)
			return x
		case BetweenExpr:
			x.X, x.Lo, x.Hi = rw(x.X), rw(x.Lo), rw(x.Hi)
			return x
		case LikeExpr:
			x.X, x.Pattern, x.Escape = rw(x.X), rw(x.Pattern), rw(x.Escape)
			return x
		case GlobExpr:
			x.X, x.Pattern = rw(x.X), rw(x.Pattern)
			return x
		case MatchExpr:
			x.X, x.Pattern = rw(x.X), rw(x.Pattern)
			return x
		case CollateExpr:
			x.X = rw(x.X)
			return x
		case CastExpr:
			x.X = rw(x.X)
			return x
		case FuncExpr:
			if x.Over != nil {
				if !winOK {
					ok = false
					return e
				}
				over := *x.Over
				over.PartitionBy = make([]Expr, len(x.Over.PartitionBy))
				for k, pe := range x.Over.PartitionBy {
					over.PartitionBy[k] = key(pe)
				}
				over.OrderBy = append([]OrderTerm(nil), x.Over.OrderBy...)
				for k := range over.OrderBy {
					over.OrderBy[k].Expr = key(over.OrderBy[k].Expr)
				}
				x.Over = &over
				if fr := x.Over.Frame; fr != nil {
					kept(fr.Start.Offset)
					kept(fr.End.Offset)
				}
			}
			x.Args, x.Filter = list(x.Args), rw(x.Filter)
			if len(x.OrderBy) != 0 {
				ob := make([]OrderTerm, len(x.OrderBy))
				for k, t := range x.OrderBy {
					t.Expr = rw(t.Expr)
					ob[k] = t
				}
				x.OrderBy = ob
			}
			return x
		case CaseExpr:
			x.Base, x.Else = rw(x.Base), rw(x.Else)
			if len(x.Whens) != 0 {
				ws := make([]WhenClause, len(x.Whens))
				for k, wc := range x.Whens {
					ws[k] = WhenClause{When: rw(wc.When), Then: rw(wc.Then)}
				}
				x.Whens = ws
			}
			return x
		case RowExpr:
			x.Elems = list(x.Elems)
			return x
		default:
			ok = false
			return e
		}
	}
	out := rw(e)
	return out, ok
}

// r41FlattenCompound is the "compound-subquery flattening" (select.c:4470-4538):
// a UNION ALL body turns the parent itself into a UNION ALL of one copy per arm,
// each copy flattening its own arm and carrying the arm's WHERE, with the
// parent's LIMIT/OFFSET left on the whole compound. The arms come out in the
// body's own order.
//
// Restriction (17) is checked in full -- (17a) UNION ALL only, (17b) no
// DISTINCT or aggregate arm, (17c) every arm has a FROM clause, (17d) the parent
// is neither aggregate nor DISTINCT, (17e) no window function, (17f) not an
// outer join's right operand, (17g) no RIGHT/FULL join in an arm, (17h) the
// arms agree on every column's affinity -- and so are (20), (23) and (15).
// (18) is narrowed to "the parent has no ORDER BY at all": with one, SQLite
// runs the compound through multiSelectByMerge, which sorts each arm
// separately and merges, and this package's compound codegen concatenates and
// sorts instead -- a different tie order (see r38cFlattenCompoundArms).
func (p *ReadOnlyPager) r41FlattenCompound(stmt *SelectStmt, i int, it FromItem, body *SelectStmt) (*SelectStmt, bool) {
	if selectIsAggregateQuery(stmt) || stmt.Distinct || stmt.Having != nil || len(stmt.OrderBy) != 0 { // (17d), (18)
		return nil, false
	}
	if len(body.OrderBy) != 0 || body.Limit != nil || body.LimitParam != nil || // (20), (15)
		body.Offset != nil || body.OffsetParam != nil || body.ValuesArms != 0 ||
		len(body.Windows) != 0 {
		return nil, false
	}
	if len(p.cteExpansion) != 0 { // (23), as r37cCompoundFlattenable reads it
		return nil, false
	}
	// A WITH on the body moves up with its arms, its references still naming
	// the definitions they named (r41StarCompound).
	withBody := len(body.CTEs) != 0
	if withBody {
		if !r41CTEsLiftable(stmt, body) {
			return nil, false
		}
		defer p.pushCTEScope(body.CTEs)()
	}
	first := *body
	first.Compound, first.CTEs = nil, nil
	arms := []*SelectStmt{&first}
	for _, c := range body.Compound {
		if c.Op != "UNION ALL" || c.Stmt == nil { // (17a)
			return nil, false
		}
		arms = append(arms, c.Stmt)
	}
	// (17h), compoundHasDifferentAffinities (select.c:4092).
	funcs := p.mayHoldIntReal()
	aff0, ok := p.cArmAffinities(arms[0], funcs)
	if !ok {
		return nil, false
	}
	for _, arm := range arms[1:] {
		affs, aok := p.cArmAffinities(arm, funcs)
		if !aok || len(affs) != len(aff0) {
			return nil, false
		}
		for k := range affs {
			if affs[k] != aff0[k] {
				return nil, false
			}
		}
	}
	// substExpr gives an arm's copy whose collation is not the LEFTMOST arm's
	// an implicit COLLATE of the leftmost's (select.c:3857-3870, pCList is
	// findLeftmostExprlist) -- which this AST cannot spell, since its COLLATE
	// is always the explicit kind. Measured on collate5.test: over t1(a, b
	// COLLATE nocase) UNION ALL t2(c, d) with no collation, "WHERE b='BbB'"
	// matched t2's 'bbb' in C, and flattening without the wrapper lost it.
	colls0, ok := p.r41ArmCollations(arms[0])
	if !ok {
		return nil, false
	}
	for _, arm := range arms[1:] {
		colls, cok := p.r41ArmCollations(arm)
		if !cok || len(colls) != len(colls0) {
			return nil, false
		}
		for k := range colls {
			// A copy that is no column takes an explicit COLLATE of the
			// leftmost arm's sequence, which for BINARY is the one every
			// flattened expression is given (wrapComparedLeft).
			if colls[k] != colls0[k] && !(funcs && r41BinaryOrNone(colls[k]) && r41BinaryOrNone(colls0[k])) {
				return nil, false
			}
		}
	}
	if !withBody {
		if out, ok := p.r41SubstCompound(stmt, i, it, arms); ok {
			return out, true
		}
	}
	if out, ok := p.r41StarCompound(stmt, i, body, arms); ok {
		return out, true
	}
	if withBody || !funcs || stmt.From[i].Subquery != body {
		return nil, false
	}
	return p.r41SplitCompound(stmt, i, body, arms)
}

// r41CTEsLiftable reports whether body's WITH can move up onto stmt, whose
// FROM item body is: no definition is recursive, and none takes a name stmt's
// own WITH defines or one of its bodies names.
func r41CTEsLiftable(stmt, body *SelectStmt) bool {
	for _, d := range body.CTEs {
		if d.Select == nil || cteSelfReferences(d) {
			return false
		}
		for _, o := range stmt.CTEs {
			if equalFoldName(o.Name, d.Name) || selectNamesFromItem(o.Select, d.Name) {
				return false
			}
		}
	}
	return true
}

// r41StarCompound is the compound-subquery flattening (select.c:4470-4538)
// of a parent that is nothing but "SELECT * FROM (<compound>)": one copy of
// the parent per arm, the arm substituted into it, which is the arm under
// the parent's flags, so a result list the parent did not make complex is
// not (SF_ComplexResult): each copy's own FROM items are flattened by that.
// Taken where an arm reads a CTE, which r41SubstCompound does not
// substitute, or the body carries the WITH, which moves up onto the parent.
func (p *ReadOnlyPager) r41StarCompound(stmt *SelectStmt, i int, body *SelectStmt, arms []*SelectStmt) (*SelectStmt, bool) {
	if i != 0 || len(stmt.From) != 1 || len(stmt.Columns) != 1 || !stmt.Columns[0].Star || stmt.Columns[0].StarQualifier != "" ||
		stmt.Where != nil || len(stmt.GroupBy) != 0 || stmt.Having != nil || len(stmt.OrderBy) != 0 || stmt.Distinct ||
		stmt.Limit != nil || stmt.LimitParam != nil || stmt.Offset != nil || stmt.OffsetParam != nil ||
		len(stmt.Compound) != 0 || stmt.ValuesArms != 0 || len(stmt.Windows) != 0 || stmt.winSubSelect {
		return nil, false
	}
	it := stmt.From[0]
	if it.On != nil || len(it.Using) != 0 || it.Natural || it.IndexedBy != "" || it.NotIndexed || it.GroupLen != 0 {
		return nil, false
	}
	readsCTE := len(body.CTEs) != 0
	for _, a := range arms {
		if a.Distinct || cSelectIsAggregate(a) || cHasWindow(a) || len(a.From) == 0 || a.ValuesArms != 0 ||
			len(a.OrderBy) != 0 || a.Limit != nil || a.LimitParam != nil || len(a.CTEs) != 0 {
			return nil, false
		}
		for _, o := range a.From {
			if o.Subquery == nil && !o.TableFunc && o.Schema == "" && p.cteVisible(o.Table) {
				readsCTE = true
			}
		}
	}
	if !readsCTE {
		return nil, false
	}
	// The names are the subquery's columns (sqlite3GenerateColumnNames runs
	// before the flattener), which the first arm's give unless two clash.
	seen := map[string]bool{}
	for _, c := range arms[0].Columns {
		ce, bare := c.Expr.(ColumnExpr)
		var n string
		switch {
		case c.Star:
			return nil, false
		case c.HasAlias:
			n = c.Alias
		case c.cName != "":
			n = c.cName
		case bare:
			n = ce.Name
		case c.Text != "":
			n = c.Text
		default:
			return nil, false
		}
		if f := r33sFoldIdent(n); seen[f] {
			return nil, false
		} else {
			seen[f] = true
		}
	}
	plain := !r41ComplexResult(stmt)
	var out *SelectStmt
	for _, a := range arms {
		ck := *stmt
		ck.Columns, ck.From, ck.Where, ck.Windows = a.Columns, a.From, a.Where, a.Windows
		ck.cFrom, ck.nfBound = a.cFrom, a.nfBound
		ck.FromParenthesized, ck.FromNestedParenJoin = a.FromParenthesized, a.FromNestedParenJoin
		ck.compoundArm, ck.plainResult = true, plain
		ck.Compound = nil
		if out == nil {
			ck.CTEs = append(append([]CTEDef(nil), stmt.CTEs...), body.CTEs...)
			out = &ck
			continue
		}
		ck.CTEs = nil
		out.Compound = append(out.Compound, CompoundArm{Op: "UNION ALL", Stmt: &ck})
	}
	return out, true
}

// r41SubstCompound is r41FlattenCompound once C is known to flatten: each
// arm's copy of the parent with the arm substituted into it.
func (p *ReadOnlyPager) r41SubstCompound(stmt *SelectStmt, i int, it FromItem, arms []*SelectStmt) (*SelectStmt, bool) {
	a0, ok := p.r41Arm(stmt, i, it, arms[0], nil)
	if !ok {
		return nil, false
	}
	names := make([]string, len(a0.f.cols))
	for k, dc := range a0.f.cols {
		names[k] = dc.name
	}
	out, ok := a0.parent(stmt, i, it)
	if !ok {
		return nil, false
	}
	for _, arm := range arms[1:] {
		ak, ok := p.r41Arm(stmt, i, it, arm, names)
		if !ok {
			return nil, false
		}
		ck, ok := ak.parent(stmt, i, it)
		if !ok {
			return nil, false
		}
		ck.CTEs, ck.OrderBy = nil, nil
		ck.Limit, ck.LimitParam, ck.Offset, ck.OffsetParam = nil, nil, nil, nil
		out.Compound = append(out.Compound, CompoundArm{Op: "UNION ALL", Stmt: ck})
	}
	return out, true
}

// r41SplitCompound is the first half alone of the compound-subquery
// flattening (select.c:4470-4538), for arms r41SubstCompound does not
// substitute: one copy of the parent per arm, each reading its arm as the
// subquery it was. C goes on to flatten each copy as it would any subquery,
// which is how each copy is then compiled here, so a value an arm reads its
// own way is read that way. Only where C certainly flattens the compound.
func (p *ReadOnlyPager) r41SplitCompound(stmt *SelectStmt, i int, body *SelectStmt, arms []*SelectStmt) (*SelectStmt, bool) {
	if len(stmt.Compound) != 0 {
		return nil, false
	}
	if flat, certain := p.cFlattensBody(stmt, stmt.From, i, body, nil); flat || certain {
		return nil, false
	}
	if same, known := p.cArmsSameAffinities(arms); !same || !known {
		return nil, false
	}
	var names []string
	for _, c := range arms[0].Columns {
		ce, bare := c.Expr.(ColumnExpr)
		switch {
		case c.Star:
			return nil, false
		case c.HasAlias:
			names = append(names, c.Alias)
		case c.cName != "":
			names = append(names, c.cName)
		case bare:
			names = append(names, ce.Name)
		case c.Text != "":
			names = append(names, c.Text)
		default:
			return nil, false
		}
	}
	var out *SelectStmt
	for k, arm := range arms {
		if len(arm.Columns) != len(names) || len(arm.CTEs) != 0 || arm.ValuesArms != 0 {
			return nil, false
		}
		a := *arm
		a.Compound = nil
		a.Columns = make([]SelectColumn, len(arm.Columns))
		for j, c := range arm.Columns {
			if c.Star {
				return nil, false
			}
			if k > 0 {
				c.Alias, c.HasAlias = names[j], true
			}
			a.Columns[j] = c
		}
		ck := *stmt
		ck.From = append([]FromItem(nil), stmt.From...)
		ck.From[i].Subquery = &a
		if out == nil {
			out = &ck
			out.Compound = nil
			continue
		}
		ck.CTEs, ck.OrderBy, ck.Compound = nil, nil, nil
		ck.Limit, ck.LimitParam, ck.Offset, ck.OffsetParam = nil, nil, nil, nil
		out.Compound = append(out.Compound, CompoundArm{Op: "UNION ALL", Stmt: &ck})
	}
	return out, true
}

func r41BinaryOrNone(coll string) bool { return coll == "" || coll == "binary" }

// r41ItemNames is a FROM item's scope name and the column names it exposes to
// an unqualified reference: an ordinary table's columns, or the result names of
// a subquery, view or CTE -- read off its leftmost arm the way
// sqlite3ColumnsFromExprList names them (alias, else the column's name, else
// the expression's text). false when the item is anything else, or its names
// cannot be read without resolving it.
func (p *ReadOnlyPager) r41ItemNames(o FromItem) (string, []string, bool) {
	return p.r41ItemNamesWith(o, false)
}

// r41ItemNamesWith also names a MATERIALIZED CTE's columns when m10d is set:
// for a caller that leaves the item where it is.
func (p *ReadOnlyPager) r41ItemNamesWith(o FromItem, m10d bool) (string, []string, bool) {
	return p.r41ItemNamesDepth(o, m10d, 0)
}

// r41ItemNamesDepth bounds the walk through "SELECT *" bodies: a CTE whose
// body reads its own name finds itself again through the pager's CTE scopes.
func (p *ReadOnlyPager) r41ItemNamesDepth(o FromItem, m10d bool, depth int) (string, []string, bool) {
	if depth > 32 {
		return "", nil, false
	}
	name := o.Alias
	if o.Subquery == nil {
		if name == "" {
			name = o.Table
		}
		if o.TableFunc || len(o.TableFuncArgs) != 0 {
			cols := r41TVFColumns(o)
			return name, cols, cols != nil
		}
		b := o
		b.On = nil
		if t, ok := p.r37cOrdinaryBase(b); ok {
			cols := make([]string, len(t.cols))
			for k, c := range t.cols {
				cols[k] = c.Name
			}
			return name, cols, true
		}
		ex, ok := p.r38cExpandCTERefWith(o, m10d)
		if !ok {
			ex, ok = p.r37cExpandViewRef(o)
		}
		if !ok {
			return "", nil, false
		}
		o = ex
	}
	body := o.Subquery
	var cols []string
	for _, c := range body.Columns {
		switch {
		case c.Star:
			if c.StarQualifier != "" || len(body.From) != 1 {
				return "", nil, false
			}
			_, inner, ok := p.r41ItemNamesDepth(body.From[0], m10d, depth+1)
			if !ok {
				return "", nil, false
			}
			cols = append(cols, inner...)
		case c.HasAlias:
			cols = append(cols, c.Alias)
		default:
			if ce, isCol := c.Expr.(ColumnExpr); isCol {
				cols = append(cols, ce.Name)
			} else {
				cols = append(cols, c.Text)
			}
		}
	}
	return name, cols, true
}

// r41TVFColumns is every column name, hidden ones included, of a
// table-valued function item whose module r41 reads (json_each and its kin,
// and generate_series, which r41SeriesBase flattens), or nil.
func r41TVFColumns(o FromItem) []string {
	if o.Schema != "" || o.Subquery != nil {
		return nil
	}
	mod, ok := lookupVtabModule(o.Table)
	if !ok {
		return nil
	}
	_, isJSON := mod.(jsonEachModule)
	_, isSeries := mod.(seriesModule)
	if !isJSON && !isSeries {
		return nil
	}
	cols, _, err := mod.Connect(nil)
	if err != nil {
		return nil
	}
	out := make([]string, len(cols))
	for k, c := range cols {
		out[k] = c.Name
	}
	return out
}

// r41WalkStmt visits every column reference and every qualified "*" anywhere in
// s, subqueries and CTE bodies included, and reports false when a visit does
// or when s holds a node it does not know.
func r41WalkStmt(s *SelectStmt, col func(ColumnExpr) bool, star func(string) bool) bool {
	return r41WalkStmtE(s, col, star, nil, false)
}

// r41WalkStmtE is r41WalkStmt that calls enter, when set, on every SELECT it
// walks before anything in it (fromItem: it is a FROM-clause subquery), and
// the function enter returns once that SELECT is done.
func r41WalkStmtE(s *SelectStmt, col func(ColumnExpr) bool, star func(string) bool,
	enter func(s *SelectStmt, fromItem bool) func(), fromItem bool) bool {
	if s == nil {
		return true
	}
	if enter != nil {
		defer enter(s, fromItem)()
	}
	ok := true
	var expr func(Expr)
	stmt := func(s *SelectStmt) {
		if ok && !r41WalkStmtE(s, col, star, enter, false) {
			ok = false
		}
	}
	fromStmt := func(s *SelectStmt) {
		if ok && !r41WalkStmtE(s, col, star, enter, true) {
			ok = false
		}
	}
	spec := func(w *WindowSpec) {
		if w == nil {
			return
		}
		for _, e := range w.PartitionBy {
			expr(e)
		}
		for _, t := range w.OrderBy {
			expr(t.Expr)
		}
		if w.Frame != nil {
			expr(w.Frame.Start.Offset)
			expr(w.Frame.End.Offset)
		}
	}
	expr = func(e Expr) {
		if !ok || e == nil {
			return
		}
		switch x := e.(type) {
		case LiteralExpr, ParamExpr:
		case ColumnExpr:
			if !col(x) {
				ok = false
			}
		case SubqueryExpr:
			stmt(x.Stmt)
		case ExistsExpr:
			stmt(x.Stmt)
		case InExpr:
			stmt(x.Sub)
			expr(x.X)
			for _, a := range x.List {
				expr(a)
			}
		case MatchExpr:
			expr(x.X)
			expr(x.Pattern)
		case RaiseExpr:
			expr(x.Msg)
		case FuncExpr:
			for _, a := range x.walkArgs() {
				expr(a)
			}
			expr(x.Filter)
			spec(x.Over)
		case UnaryExpr, BinaryExpr, IsNullExpr, BetweenExpr, LikeExpr, GlobExpr,
			CollateExpr, CastExpr, CaseExpr, RowExpr:
			walkExprOperands(e, expr)
		default:
			ok = false
		}
	}
	for _, c := range s.Columns {
		if c.Star {
			if c.StarQualifier != "" && !star(c.StarQualifier) {
				return false
			}
			continue
		}
		expr(c.Expr)
	}
	for _, it := range s.From {
		expr(it.On)
		for _, a := range it.TableFuncArgs {
			expr(a)
		}
		fromStmt(it.Subquery)
	}
	expr(s.Where)
	for _, g := range s.GroupBy {
		expr(g)
	}
	expr(s.Having)
	for _, t := range s.OrderBy {
		expr(t.Expr)
	}
	expr(s.LimitParam)
	expr(s.OffsetParam)
	for _, a := range s.Compound {
		stmt(a.Stmt)
	}
	for _, c := range s.CTEs {
		stmt(c.Select)
	}
	for _, w := range s.Windows {
		spec(w.Spec)
	}
	return ok
}

func (f *r41Flat) hasExprCol() bool {
	for _, dc := range f.cols {
		if dc.expr != nil {
			return true
		}
	}
	return false
}

// exprColCompared reports a reference to an expression column of the derived
// table within an operand of a comparison. substExpr gives the copy the
// column's own implicit collating sequence (an un-flagged COLLATE, BINARY for
// an expression that has none, select.c:3858-3866), where the copy spelled
// here carries the body's COLLATE as an explicit one, or no sequence at all --
// a node this AST has no spelling for. Everywhere else the copy and the bare
// expression collate alike, BINARY being the default.
//
// wrap reports a comparison whose sequence the spelled copy would change:
// wrapComparedLeft spells C's sequence out on the operand that decides it.
// decline reports one this does not follow at all.
func (f *r41Flat) exprColCompared(stmt *SelectStmt, colls r41OperandColls) (decline, wrap bool) {
	visit := func(e Expr) {
		c, d := f.copyColl(e, colls)
		wrap = wrap || c != ""
		decline = decline || d
	}
	walk := func(e Expr) {
		// A subquery that names nothing of the derived table holds no such
		// reference; the flatten leaves it as it is (subqueryUntouched).
		if e != nil && !r41WalkQ(e, visit, f.subqueryUntouched) {
			// A node the walk does not enter could hold one.
			decline = true
		}
	}
	for _, c := range stmt.Columns {
		if !c.Star {
			walk(c.Expr)
		}
	}
	walk(stmt.Where)
	walk(stmt.Having)
	for _, it := range stmt.From {
		walk(it.On)
		for _, a := range it.TableFuncArgs {
			walk(a)
		}
	}
	for _, g := range stmt.GroupBy {
		walk(g)
	}
	for _, ot := range stmt.OrderBy {
		walk(ot.Expr)
	}
	return decline, wrap
}

// r41OperandColls names the sequences sqlite3ExprCollSeq gives the operands
// of a comparison in the parent: copy is a copy's (an expression column of
// the derived table), column any other column's, "" for one with none. A
// false ok is a sequence not known; guess, set by copyColl, then stands in
// for that column's.
type r41OperandColls struct {
	copy   func(Expr) (string, bool)
	column func(ColumnExpr) (string, bool)
	guess  func(ColumnExpr) r41OperandColl
}

// r41OperandColl is one operand's sequence for sqlite3BinaryCompareCollSeq:
// explicit for an operand carrying a COLLATE (EP_Collate), name "" for one
// with no sequence at all.
type r41OperandColl struct {
	explicit bool
	name     string
}

func r41SkipCastPlus(e Expr) Expr {
	for {
		switch x := e.(type) {
		case CastExpr:
			e = x.X
			continue
		case UnaryExpr:
			if x.Op == "+" {
				e = x.X
				continue
			}
		}
		return e
	}
}

// operandColl is operand o's sequence as C reads it, the copy of an
// expression column carrying its sequence unflagged, or, spelled, as this
// reads o once each copy is the expression written in the body.
func (f *r41Flat) operandColl(o Expr, colls r41OperandColls, spelled bool) (r41OperandColl, bool) {
	ex := o
	if spelled {
		holds, ok := f.holdsExprColRef(o)
		if !ok {
			return r41OperandColl{}, false
		}
		if holds {
			if ex, ok = r41RewriteW(o, func(ce ColumnExpr) (Expr, bool) {
				if f.isExprColRef(ce) {
					k, _ := f.derivedCol(ce)
					return f.cols[k].expr, true
				}
				return ce, true
			}, nil, true); !ok {
				return r41OperandColl{}, false
			}
		}
	}
	if n, ok := exprCollation(ex); ok {
		return r41OperandColl{explicit: true, name: n}, true
	}
	ce, ok := r41SkipCastPlus(o).(ColumnExpr)
	if !ok {
		return r41OperandColl{}, true
	}
	if !f.isExprColRef(ce) {
		n, ok := colls.column(ce)
		if !ok {
			return colls.guess(ce), true
		}
		return r41OperandColl{name: n}, true
	}
	k, _ := f.derivedCol(ce)
	cp := f.cols[k].expr
	if spelled {
		// No COLLATE in it (exprCollation above): a column's own sequence
		// through CAST and unary plus, else none.
		if _, ok := r41SkipCastPlus(cp).(ColumnExpr); !ok {
			return r41OperandColl{}, true
		}
	}
	n, ok := colls.copy(cp)
	return r41OperandColl{name: n}, ok
}

// holdsExprColRef reports a reference to an expression column anywhere in e;
// false ok for a node the walk does not enter.
func (f *r41Flat) holdsExprColRef(e Expr) (holds, ok bool) {
	ok = r41WalkQ(e, func(n Expr) {
		if ce, isCol := n.(ColumnExpr); isCol && f.isExprColRef(ce) {
			holds = true
		}
	}, f.subqueryUntouched)
	return holds, ok
}

// copyColl is exprColCompared for one node: coll, when not "", is the
// sequence C compares the node's operands under where the spelled copies
// would give another, for wrapComparedLeft to spell on the operand that
// decides; decline for a shape that is not followed.
//
// That operand is the comparison's left one (sqlite3BinaryCompareCollSeq,
// expr.c:430: an explicit COLLATE on either side first, then the left
// operand's sequence, then the right's), BETWEEN's X (coded as two comparisons
// with X on the left), a CASE's base (compared with each WHEN on the right),
// and IN's X: a list takes X's sequence alone (sqlite3CodeRhsOfIN), a
// subquery compares X with its result column as a comparison does. An
// explicit COLLATE on it decides every comparison the node makes.
//
// A column whose sequence is not known has one of its own, none (a rowid), or
// an explicit one (an alias of an expression carrying a COLLATE): the node is
// followed only where each of these, for each such column, gives one answer.
func (f *r41Flat) copyColl(e Expr, colls r41OperandColls) (coll string, decline bool) {
	var unknown []ColumnExpr
	var state []int
	stray := false
	colls.guess = func(ce ColumnExpr) r41OperandColl {
		ce.authRef = 0
		i := slices.Index(unknown, ce)
		if state == nil {
			if i < 0 {
				unknown = append(unknown, ce)
			}
			return r41OperandColl{}
		}
		if i < 0 {
			stray = true
			return r41OperandColl{}
		}
		own := "\x00\x02" + strconv.Itoa(i)
		return [...]r41OperandColl{{}, {name: own}, {explicit: true, name: own}}[state[i]]
	}
	coll, _, decline = f.copyCollUnder(e, colls)
	if len(unknown) == 0 || decline {
		return coll, decline
	}
	if len(unknown) > 3 {
		return "", true
	}
	// Only an unqualified name can be a result alias.
	last := make([]int, len(unknown))
	for i, ce := range unknown {
		last[i] = 1
		if ce.Qualifier == "" && ce.Schema == "" {
			last[i] = 2
		}
	}
	// A state the spelled copy compares alike in takes the wrap only where
	// C compares under the wrap's sequence there too.
	var plain []string
	state = make([]int, len(unknown))
	for coll = ""; ; {
		c, cAll, d := f.copyCollUnder(e, colls)
		if d || stray || c != "" && coll != "" && !equalFoldName(c, coll) {
			return "", true
		}
		if c == "" {
			plain = append(plain, cAll)
		} else {
			coll = c
		}
		i := 0
		for ; i < len(state) && state[i] == last[i]; i++ {
			state[i] = 0
		}
		if i == len(state) {
			break
		}
		state[i]++
	}
	for _, c := range plain {
		if coll != "" && !equalFoldName(c, coll) {
			return "", true
		}
	}
	return coll, false
}

// copyCollUnder is copyColl with every column's sequence named; cAll is the
// one sequence C compares each of the node's comparisons under, "\x00" for
// none known.
func (f *r41Flat) copyCollUnder(e Expr, colls r41OperandColls) (coll, cAll string, decline bool) {
	isRef := f.isExprColRef
	var x Expr
	var others []Expr
	switch n := e.(type) {
	case BinaryExpr:
		switch strings.ToUpper(n.Op) {
		case "=", "==", "<", "<=", ">", ">=", "!=", "<>", "IS", "IS NOT":
		default:
			return "", "\x00", false
		}
		x, others = n.L, []Expr{n.R}
	case BetweenExpr:
		x, others = n.X, []Expr{n.Lo, n.Hi}
	case CaseExpr:
		if n.Base == nil {
			return "", "\x00", false
		}
		x = n.Base
		for _, w := range n.Whens {
			others = append(others, w.When)
		}
	case InExpr:
		x, others = n.X, n.List
	default:
		return "", "\x00", false
	}
	operands := append([]Expr{x}, others...)
	holds := false
	for _, o := range operands {
		// A row value compares element by element, each with its own
		// sequence; not followed.
		if r, ok := o.(RowExpr); ok {
			for _, el := range r.Elems {
				if isRef(el) {
					return "", "", true
				}
			}
		}
		// The NULL row's copy is TK_IF_NULL_ROW, which sqlite3ExprAffinity
		// looks through to the expression's own affinity; the CASE spelling
		// here has none, so it stands in only for an expression that has
		// none either.
		if f.outerRowid != "" && isRef(o) && f.refMayHaveAffinity(o) {
			return "", "", true
		}
		h, ok := f.holdsExprColRef(o)
		if !ok {
			return "", "", true
		}
		holds = holds || h
	}
	if !holds {
		return "", "\x00", false
	}
	in, isIn := e.(InExpr)
	cx, ok := f.operandColl(x, colls, false)
	if !ok {
		return "", "", true
	}
	mx, ok := f.operandColl(x, colls, true)
	if !ok {
		return "", "", true
	}
	choose := func(l, r r41OperandColl) string {
		switch {
		case l.explicit:
			return l.name
		case r.explicit:
			return r.name
		case l.name != "":
			return l.name
		case r.name != "":
			return r.name
		}
		return "BINARY"
	}
	known := func(c string) bool { return !strings.HasPrefix(c, "\x00") }
	same := equalFoldName
	if isIn && in.Sub != nil {
		// The result column's sequence is not looked up: only where X's
		// decides, both ways, is the node followed.
		rhsExplicit := false
		for _, arm := range append([]*SelectStmt{in.Sub}, compoundArmStmts(in.Sub)...) {
			for _, c := range arm.Columns {
				if c.Star || exprHasCollate(c.Expr) {
					rhsExplicit = true
				}
			}
		}
		picks := func(o r41OperandColl) bool { return o.explicit || !rhsExplicit && o.name != "" }
		cAll = "\x00"
		if picks(cx) {
			cAll = cx.name
		}
		switch {
		case !picks(cx) && !picks(mx):
			return "", cAll, false
		case picks(cx) && picks(mx) && mx.explicit == cx.explicit && same(cx.name, mx.name):
			return "", cAll, false
		case picks(cx) && known(cx.name):
			return cx.name, cAll, false
		}
		return "", "", true
	}
	xHolds, _ := f.holdsExprColRef(x)
	var cs []string
	differ := false
	if isIn {
		// A list compares under X's sequence alone, BINARY where it has none,
		// which is spelled out for a copy as well.
		if !xHolds {
			return "", "\x00", false
		}
		others = nil
		c := choose(cx, r41OperandColl{})
		cs, differ = []string{c}, !same(c, mx.name)
	}
	for _, o := range others {
		co, ok := f.operandColl(o, colls, false)
		if !ok {
			return "", "", true
		}
		mo, ok := f.operandColl(o, colls, true)
		if !ok {
			return "", "", true
		}
		c := choose(cx, co)
		cs = append(cs, c)
		// A comparison of no copy compares alike either way.
		if h, _ := f.holdsExprColRef(o); (xHolds || h) && !same(c, choose(mx, mo)) {
			differ = true
		}
	}
	// An explicit COLLATE on X decides every comparison the node makes.
	cAll = cs[0]
	for _, c := range cs {
		if !known(c) || !equalFoldName(c, cs[0]) {
			cAll = "\x00"
		}
	}
	if !differ {
		return "", cAll, false
	}
	if cAll == "\x00" {
		return "", "", true
	}
	return cAll, cAll, false
}

// exprHasCollate reports a COLLATE anywhere in e (EP_Collate propagates up
// from it), or a node r41Walk does not know.
func exprHasCollate(e Expr) bool {
	found := false
	if !r41Walk(e, func(n Expr) {
		if _, ok := n.(CollateExpr); ok {
			found = true
		}
	}) {
		return true
	}
	return found
}

// refMayHaveAffinity reports whether the expression column o refers to
// (through unary plus) may carry an affinity of its own: a column, a CAST, a
// scalar subquery, under any COLLATE. A CAST over the reference brings its
// own and is answered false.
func (f *r41Flat) refMayHaveAffinity(o Expr) bool {
	for {
		if u, ok := o.(UnaryExpr); ok && u.Op == "+" {
			o = u.X
			continue
		}
		break
	}
	ce, ok := o.(ColumnExpr)
	if !ok {
		return false
	}
	k, ok := f.byName[r33sFoldIdent(ce.Name)]
	if !ok {
		return true
	}
	x := f.cols[k].expr
	for {
		if c, ok := x.(CollateExpr); ok {
			x = c.X
			continue
		}
		break
	}
	switch x.(type) {
	case ColumnExpr, CastExpr, SubqueryExpr:
		return true
	}
	return false
}

// isExprColRef reports a parent reference to an expression column of the
// derived table, also under CAST or unary plus, which sqlite3ExprCollSeq looks
// through to the copy's sequence.
func (f *r41Flat) isExprColRef(e Expr) bool {
	for {
		switch x := e.(type) {
		case CastExpr:
			e = x.X
			continue
		case UnaryExpr:
			if x.Op == "+" {
				e = x.X
				continue
			}
		}
		break
	}
	ce, ok := e.(ColumnExpr)
	if !ok {
		return false
	}
	if ce.Qualifier != "" && (f.dName == "" || !equalFoldName(ce.Qualifier, f.dName)) {
		return false
	}
	k, ok := f.byName[r33sFoldIdent(ce.Name)]
	return ok && f.cols[k].expr != nil && !f.cols[k].colRef
}

// wrapComparedLeft returns stmt with the deciding operand of every node
// copyColl names a sequence for given an explicit COLLATE of it: the
// sequence C compares under, which spelled on that operand decides every
// comparison the node makes. false for a clause holding such a node inside
// one this does not rebuild.
func (f *r41Flat) wrapComparedLeft(stmt *SelectStmt, colls r41OperandColls) (*SelectStmt, bool) {
	needs := func(e Expr) string {
		coll, _ := f.copyColl(e, colls)
		return coll
	}
	wrapped := func(e Expr, coll string) Expr { return CollateExpr{X: e, Name: coll} }
	ok := true
	var rw func(Expr) Expr
	list := func(es []Expr) []Expr {
		if es == nil {
			return nil
		}
		out := make([]Expr, len(es))
		for k, x := range es {
			out[k] = rw(x)
		}
		return out
	}
	rw = func(e Expr) Expr {
		if !ok || e == nil {
			return e
		}
		wrap := needs(e)
		switch x := e.(type) {
		case LiteralExpr, ParamExpr, ColumnExpr:
			return e
		case BinaryExpr:
			x.L, x.R = rw(x.L), rw(x.R)
			if wrap != "" {
				x.L = wrapped(x.L, wrap)
			}
			return x
		case UnaryExpr:
			x.X = rw(x.X)
			return x
		case CastExpr:
			x.X = rw(x.X)
			return x
		case CollateExpr:
			x.X = rw(x.X)
			return x
		case IsNullExpr:
			x.X = rw(x.X)
			return x
		case InExpr:
			if x.Sub != nil && !f.subqueryUntouched(x.Sub) {
				break
			}
			x.X, x.List = rw(x.X), list(x.List)
			if wrap != "" {
				x.X = wrapped(x.X, wrap)
			}
			return x
		case BetweenExpr:
			x.X, x.Lo, x.Hi = rw(x.X), rw(x.Lo), rw(x.Hi)
			if wrap != "" {
				x.X = wrapped(x.X, wrap)
			}
			return x
		case LikeExpr:
			x.X, x.Pattern, x.Escape = rw(x.X), rw(x.Pattern), rw(x.Escape)
			return x
		case GlobExpr:
			x.X, x.Pattern = rw(x.X), rw(x.Pattern)
			return x
		case RowExpr:
			x.Elems = list(x.Elems)
			return x
		case CaseExpr:
			x.Base, x.Else = rw(x.Base), rw(x.Else)
			whens := make([]WhenClause, len(x.Whens))
			for k, w := range x.Whens {
				whens[k] = WhenClause{When: rw(w.When), Then: rw(w.Then)}
			}
			x.Whens = whens
			if wrap != "" {
				x.Base = wrapped(x.Base, wrap)
			}
			return x
		case FuncExpr:
			if len(x.OrderBy) == 0 && x.Over == nil {
				x.Args = list(x.Args)
				x.Filter = rw(x.Filter)
				return x
			}
		}
		// A node not rebuilt here: refused if it holds a node to wrap. A
		// subquery naming nothing of the derived table holds none.
		hit := false
		if !r41WalkQ(e, func(n Expr) {
			if needs(n) != "" {
				hit = true
			}
		}, f.subqueryUntouched) || hit {
			ok = false
		}
		return e
	}
	out := *stmt
	out.Columns = make([]SelectColumn, len(stmt.Columns))
	for k, c := range stmt.Columns {
		if !c.Star {
			c.Expr = rw(c.Expr)
			if c.blanked != nil {
				c.blanked = rw(c.blanked)
			}
		}
		out.Columns[k] = c
	}
	out.Where, out.Having = rw(stmt.Where), rw(stmt.Having)
	out.From = append([]FromItem(nil), stmt.From...)
	for k := range out.From {
		out.From[k].On = rw(out.From[k].On)
		out.From[k].TableFuncArgs = list(out.From[k].TableFuncArgs)
	}
	out.GroupBy = list(stmt.GroupBy)
	if stmt.OrderBy != nil {
		out.OrderBy = make([]OrderTerm, len(stmt.OrderBy))
		for k, ot := range stmt.OrderBy {
			ot.Expr = rw(ot.Expr)
			out.OrderBy[k] = ot
		}
	}
	return &out, ok
}

// windowBareBody is whether item, a subquery, view or CTE, hands out nothing
// but columns of the tables below it. An expression among its result columns
// is computed where the sub-select scans, and the window's buffer holds its
// value: a MEM_IntReal it came to is an integer to the query above
// (windowIntReals), which a copy of the expression computed there is not.
func (p *ReadOnlyPager) windowBareBody(item FromItem, depth int) bool {
	body, _, _, ok := p.cSubqueryBody(item)
	if !ok || body == nil {
		return true
	}
	if depth > 8 || len(body.Compound) != 0 {
		return false
	}
	for _, sc := range body.Columns {
		if _, bare := sc.Expr.(ColumnExpr); !bare && !sc.Star {
			return false
		}
	}
	for _, it := range body.From {
		if !p.windowBareBody(it, depth+1) {
			return false
		}
	}
	return true
}
