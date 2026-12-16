package engine

import (
	"slices"
	"strconv"
)

// windowSubSelectPlanProved reports whether the rows of a window query's one
// subquery reach the window in the order C's rows do, by C's own plan.
//
// sqlite3WindowRewrite (window.c:1002-1084) moves the FROM clause into a
// sub-select whose result list is the columns the statement names with the
// windows' keys and arguments, ordered by the window's keys. flattenSubquery
// then takes the subquery into it, with its ORDER BY when the window has no
// keys (select.c:4640), and where.c plans what is left: one table. That
// statement is built here by the same flattener and handed to the ported
// planner, and so is the subquery this engine runs on its own. Where both read
// the table by rowid, or by the same walk of an index where the subquery
// follows the plan made of it alone (derivedOrderAlone), the rows differ only
// by the sorts above the scan: the subquery's own ORDER BY and LIMIT, which
// the flattener hands a sub-select with no keys (select.c:4640, 4695) and
// which keep a subquery out of one with keys (restriction (11)).
func windowSubSelectPlanProved(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt, calls []windowCall, inner int) bool {
	if p == nil || c == nil || c.outer != nil || c.rowOuter != nil || c.planWinner != nil ||
		len(srcs) != 1 || len(stmt.From) != 1 || srcs[0].derived == nil && srcs[0].cteItem == nil ||
		len(stmt.Compound) != 0 || len(stmt.GroupBy) != 0 || stmt.Having != nil || stmt.Where != nil ||
		selectIsAggregateQuery(stmt) || p.fullColumnNames || p.shortColumnNamesOff {
		return false
	}
	subp, ok := windowSubSelectStmt(p, stmt, calls, inner)
	if !ok {
		return false
	}
	sub := *subp
	if body := stmt.From[0].Subquery; body != nil && len(body.Compound) != 0 {
		return windowCompoundPlansProved(p, c, stmt, sub, calls[inner].spec)
	}
	// C's own verdicts on each body, down to the table.
	entries, ok := p.cEntries(stmt.From)
	if !ok || len(entries) != 1 {
		return false
	}
	asked := sub
	asked.Columns = nil
	var deep cFlatDeep
	if post, ok := p.cPostFlattenDeep(&asked, entries, &deep); !ok || len(post) != 1 || post[0].sub != nil || post[0].it.TableFunc {
		return false
	}
	sub.From = p.windowRowidAsLiteral(stmt.From)
	alone := srcs[0].derived != nil && srcs[0].derivedOrderAlone || srcs[0].cteItem != nil && srcs[0].cteItem.orderAlone
	return windowBodyPlanAlike(p, c, stmt, sub, alone)
}

// windowCompoundPlansProved is windowSubSelectPlanProved for a UNION ALL
// subquery under a window with no keys. flattenSubquery takes the compound
// into the sub-select (restriction (17)), which then holds an arm for each
// of the subquery's: the columns the statement names, read off that arm,
// and multiSelect codes each as a statement of its own. The rows are each
// arm's in turn, so each arm C plans must walk its table as the arm this
// engine runs alone does.
func windowCompoundPlansProved(p *ReadOnlyPager, c *compiler, stmt *SelectStmt, sub SelectStmt, inner *WindowSpec) bool {
	body := stmt.From[0].Subquery
	if inner != nil && len(inner.PartitionBy)+len(inner.OrderBy) != 0 || len(body.OrderBy) != 0 ||
		body.Limit != nil || body.LimitParam != nil || body.Offset != nil || body.OffsetParam != nil || len(body.CTEs) != 0 {
		return false
	}
	asked := sub
	asked.Columns = nil
	// Past every other restriction cFlattens leaves (17h) open where the
	// database holds no MEM_IntReal; it is asked here.
	if flat, certain := p.cFlattens(&asked, asked.From, 0); flat || certain || len(p.cteExpansion) != 0 {
		return false
	}
	if same, known := p.windowArmsSameAffinities(body); !same || !known {
		return false
	}
	first := *body
	first.Compound = nil
	arms := []*SelectStmt{&first}
	for _, a := range body.Compound {
		if a.Op != "UNION ALL" || a.Stmt == nil || len(a.Stmt.Compound) != 0 {
			return false
		}
		arms = append(arms, a.Stmt)
	}
	names := make([]string, len(first.Columns))
	for j, sc := range first.Columns {
		names[j] = sc.Alias
		if ce, isCol := sc.Expr.(ColumnExpr); !sc.HasAlias && isCol && !sc.Star {
			names[j] = ce.Name
		} else if !sc.HasAlias {
			return false
		}
		if slices.ContainsFunc(names[:j], func(n string) bool { return equalFoldName(n, names[j]) }) {
			return false
		}
	}
	for _, a := range arms {
		if len(a.Columns) != len(names) || !p.derivedOrderAlone(c, a) {
			return false
		}
		arm := *a
		arm.Columns = slices.Clone(a.Columns)
		for j := range arm.Columns {
			if arm.Columns[j].Star {
				return false
			}
			arm.Columns[j].HasAlias, arm.Columns[j].Alias = true, names[j]
		}
		s := sub
		s.From = []FromItem{stmt.From[0]}
		s.From[0].Subquery = &arm
		if !windowBodyPlanAlike(p, c, stmt, s, true) {
			return false
		}
	}
	return true
}

// windowBodyPlanAlike is whether sub, the sub-select of a window query whose
// one FROM item is a subquery C flattens into it, reads the subquery's table
// as the subquery does on its own (alone where its body follows that plan).
func windowBodyPlanAlike(p *ReadOnlyPager, c *compiler, stmt *SelectStmt, sub SelectStmt, alone bool) bool {
	own := SelectStmt{Columns: []SelectColumn{{Star: true}}, From: sub.From}
	defer func(was bool) { p.r41Counting = was }(p.r41Counting)
	p.r41Counting = false
	defer func(was bool) { p.r41PlanOnly = was }(p.r41PlanOnly)
	p.r41PlanOnly = true
	plan := func(s *SelectStmt, lim *int64) (flat *SelectStmt, tbl *resolvedTable, key *autoIndexKey, ok bool) {
		flat = p.r41Flatten(s, true)
		if flat == s || len(flat.From) != 1 || len(flat.Compound) != 0 || len(flat.GroupBy) != 0 || flat.Distinct ||
			flat.Limit != nil && (!alone || lim != nil) || flat.LimitParam != nil || flat.Offset != nil || flat.OffsetParam != nil {
			return nil, nil, nil, false
		}
		if lim != nil {
			// The LIMIT the flattener brought with the subquery, which C plans
			// the sub-select under (select.c:4695).
			cp := *flat
			cp.Limit, cp.limitUnfixed = lim, stmt.winSubLimitUnfixed
			flat = &cp
		}
		it := flat.From[0]
		if tbl, ok = p.r37cOrdinaryBase(it); !ok || tbl == nil {
			return nil, nil, nil, false
		}
		name := it.Alias
		if name == "" {
			name = it.Table
		}
		one := []joinSource{{
			tbl: tbl,
			scope: compileScope{tableScope: tableScope{
				name: name, tableName: it.Table, cols: tbl.cols, colIndex: buildColIndex(tbl.cols),
			}},
		}}
		key, ok = wherePlanOneTableOrder(p, c, one, flat)
		// A WITHOUT ROWID table's rows are in the order of any one walk
		// (windowSameWalk), and so are those of a body that follows the
		// plan made of it on its own.
		return flat, tbl, key, ok && (key == nil || tbl.withoutRowid || alone)
	}
	cFlat, cTbl, cKey, ok := plan(&sub, stmt.winSubLimit)
	if !ok {
		return false
	}
	ownFlat, ownTbl, ownKey, ok := plan(&own, nil)
	if !ok || cTbl != ownTbl && !equalFoldName(cTbl.name, ownTbl.name) ||
		!equalFoldName(cFlat.From[0].Schema, ownFlat.From[0].Schema) {
		return false
	}
	if !windowSameWalk(cKey, ownKey) && !(ownKey == nil && !ownTbl.withoutRowid && windowKeySortsRowids(cKey, cFlat.OrderBy, cTbl)) {
		return false
	}
	if len(sub.OrderBy) != 0 {
		return len(ownFlat.OrderBy) == 0 && cFlat.Limit == stmt.winSubLimit && ownFlat.Limit == nil
	}
	// A LIMIT the body keeps is one C's flattener hands the sub-select.
	if len(cFlat.OrderBy) != len(ownFlat.OrderBy) ||
		stmt.winSubLimit == nil && ((cFlat.Limit == nil) != (ownFlat.Limit == nil) || cFlat.limitUnfixed != ownFlat.limitUnfixed ||
			cFlat.Limit != nil && *cFlat.Limit != *ownFlat.Limit) {
		return false
	}
	for i, ot := range cFlat.OrderBy {
		o := ownFlat.OrderBy[i]
		if ot.Desc != o.Desc || ot.Nulls != o.Nulls || !exprEqual(ot.Expr, o.Expr) {
			return false
		}
	}
	return true
}

// windowRowidAsLiteral is from with each result column of its one subquery
// that names the rowid of the table it reads, under an alias, made a
// literal. A rowid credits no column to the table's colUsed (resolve.c
// lookupName) and only sets fg.rowidUsed, which where.c reads for a virtual
// table alone, so the plans of the flattened statement are those of the
// literal.
func (p *ReadOnlyPager) windowRowidAsLiteral(from []FromItem) []FromItem {
	if len(from) != 1 || from[0].Subquery == nil {
		return from
	}
	body := from[0].Subquery
	if len(body.From) != 1 || len(body.Compound) != 0 {
		return from
	}
	tbl, ok := p.r37cOrdinaryBase(body.From[0])
	if !ok || tbl == nil || tbl.withoutRowid {
		return from
	}
	name := body.From[0].Alias
	if name == "" {
		name = body.From[0].Table
	}
	var cols []SelectColumn
	for i, sc := range body.Columns {
		ce, isCol := sc.Expr.(ColumnExpr)
		if sc.Star || !isCol || !sc.HasAlias || !isRowidName(r33sFoldIdent(ce.Name)) || ce.Schema != "" ||
			ce.Qualifier != "" && !equalFoldName(ce.Qualifier, name) {
			continue
		}
		if slices.ContainsFunc(tbl.cols, func(c columnInfo) bool { return equalFoldName(c.Name, ce.Name) }) {
			continue
		}
		if cols == nil {
			cols = slices.Clone(body.Columns)
		}
		cols[i].Expr, cols[i].Text = LiteralExpr{Val: Value{Typ: Int}}, "0"
	}
	if cols == nil {
		return from
	}
	cp := *body
	cp.Columns = cols
	out := []FromItem{from[0]}
	out[0].Subquery = &cp
	return out
}

// windowKeySortsRowids is whether key, C's walk of tbl for a sub-select
// ordered by the window's keys, is exactly those keys and then the rowid
// ascending: the order the window's sort leaves the rows of a rowid scan in,
// ties as they came.
func windowKeySortsRowids(key *autoIndexKey, orderBy []OrderTerm, tbl *resolvedTable) bool {
	if key == nil || len(orderBy) == 0 || len(key.cols) != len(orderBy)+1 || len(key.desc) != len(key.cols) ||
		len(key.colls) != len(key.cols) || key.rjSweep != nil || key.multiOr != nil || key.noNulls != nil || key.scanOrder ||
		key.cols[len(orderBy)] != xnRowid || key.desc[len(orderBy)] {
		return false
	}
	for k, ot := range orderBy {
		if ot.Desc != key.desc[k] || ot.Nulls != NullsDefault || !equalFoldName(key.colls[k], "BINARY") {
			return false
		}
		switch ci := key.cols[k]; {
		case ci == xnExpr:
			if k >= len(key.exprs) || key.exprs[k] == nil || !exprEqualIgnoringQualifier(key.exprs[k].expr, ot.Expr) {
				return false
			}
		case ci >= 0 && ci < len(tbl.cols):
			ce, isCol := ot.Expr.(ColumnExpr)
			if !isCol || !equalFoldName(ce.Name, tbl.cols[ci].Name) ||
				tbl.cols[ci].Collation != "" && !equalFoldName(tbl.cols[ci].Collation, "BINARY") {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// windowSameWalk is whether two plans of one table read its rows in one
// order: both by its own scan, or both along the same index columns, each in
// the same direction and collation, with nothing else ordering them.
func windowSameWalk(a, b *autoIndexKey) bool {
	if a == nil || b == nil {
		return a == b
	}
	plain := func(k *autoIndexKey) bool {
		return k.rjSweep == nil && k.multiOr == nil && k.noNulls == nil
	}
	// An expression key column is the same walk only of the same index.
	if (a.exprs != nil || b.exprs != nil) && (a.index == "" || !equalFoldName(a.index, b.index) || a.root != b.root) {
		return false
	}
	return plain(a) && plain(b) && a.scanOrder == b.scanOrder && slices.Equal(a.cols, b.cols) &&
		slices.Equal(a.desc, b.desc) && slices.EqualFunc(a.colls, b.colls, equalFoldName)
}

// windowSubSelectStmt is the sub-select sqlite3WindowRewrite moves a window
// query's FROM and WHERE into (window.c:1002-1084), as the planner sees it:
// the columns the statement names, then the keys of calls[inner]'s window,
// which order it, and every window's arguments and filter. A scalar or
// EXISTS sub-select of the result list or ORDER BY that names nothing
// outside itself stays with the statement and adds no column
// (selectWindowRewriteExprCb).
func windowSubSelectStmt(p *ReadOnlyPager, stmt *SelectStmt, calls []windowCall, inner int) (*SelectStmt, bool) {
	sub := *stmt
	sub.Columns, sub.Windows, sub.OrderBy = nil, nil, nil
	sub.Distinct = false
	sub.Limit, sub.LimitParam, sub.Offset, sub.OffsetParam = nil, nil, nil, nil
	sub.winSubSelect, sub.winSubLimit = true, nil
	ok := true
	seen := map[string]bool{}
	var named func(e Expr)
	named = func(e Expr) {
		switch x := e.(type) {
		case nil:
		case ColumnExpr:
			if k := r33sFoldIdent(x.Schema) + "." + r33sFoldIdent(x.Qualifier) + "." + r33sFoldIdent(x.Name); !seen[k] {
				seen[k] = true
				sub.Columns = append(sub.Columns, SelectColumn{Expr: x})
			}
		case FuncExpr:
			if x.Over != nil {
				return
			}
			walkExprOperands(e, named)
		case SubqueryExpr, ExistsExpr:
			// A column of this FROM clause a subquery reads is one more of
			// the sub-select's (selectWindowRewriteExprCb).
			var outside []ColumnExpr
			if p == nil || !wherePlanSubqueryNames(p, e, func(ce ColumnExpr) bool { outside = append(outside, ce); return true }) {
				ok = false
			}
			for _, ce := range outside {
				if ce.Schema != "" || !slices.ContainsFunc(stmt.From, func(it FromItem) bool {
					return ce.Qualifier != "" && (equalFoldName(it.Alias, ce.Qualifier) || it.Alias == "" && equalFoldName(it.Table, ce.Qualifier))
				}) {
					ok = false
				}
				named(ce)
			}
		case InExpr:
			ok = false
		default:
			walkExprOperands(e, named)
		}
	}
	for _, sc := range stmt.Columns {
		if sc.Star {
			sub.Columns = append(sub.Columns, sc)
			continue
		}
		named(sc.Expr)
	}
	for _, ot := range stmt.OrderBy {
		// A term standing for a result column names what that column does.
		if ce, isCol := ot.Expr.(ColumnExpr); isCol && ce.Qualifier == "" && ce.Schema == "" &&
			slices.ContainsFunc(stmt.Columns, func(sc SelectColumn) bool { return sc.HasAlias && equalFoldName(sc.Alias, ce.Name) }) {
			continue
		}
		named(ot.Expr)
	}
	operand := func(e Expr) {
		if exprHasWindow(e) || !r41Walk(e, func(Expr) {}) {
			ok = false
		}
		sub.Columns = append(sub.Columns, SelectColumn{Expr: e})
	}
	if spec := calls[inner].spec; spec != nil {
		for _, e := range spec.PartitionBy {
			sub.OrderBy = append(sub.OrderBy, OrderTerm{Expr: e})
			operand(e)
		}
		for _, ot := range spec.OrderBy {
			sub.OrderBy = append(sub.OrderBy, ot)
			operand(ot.Expr)
		}
	}
	for ci, call := range calls {
		// A window of another class moves into the sub-select whole, its
		// keys with it.
		if spec := call.spec; spec != nil && ci != inner && spec != calls[inner].spec {
			for _, e := range spec.PartitionBy {
				operand(e)
			}
			for _, ot := range spec.OrderBy {
				operand(ot.Expr)
			}
		}
		for _, a := range call.args {
			operand(a)
		}
		if call.filter != nil {
			operand(call.filter)
		}
	}
	if !ok {
		return nil, false
	}
	if len(sub.Columns) == 0 {
		sub.Columns = []SelectColumn{{Expr: LiteralExpr{Val: Value{Typ: Int, I: 0}}, Text: "0"}}
	}
	return &sub, true
}

// windowFollowJoinPlan hands the join of a window query to C's plan of the
// sub-select its FROM clause moves into, ordered by the innermost window's
// keys: the loop order and each level's index, automatic ones included, whose
// keys order the rows a level delivers. It reports whether the plan is
// followed.
func windowFollowJoinPlan(c *compiler, stmt *SelectStmt, srcs []joinSource, plan *windowPlan) bool {
	p := c.pager
	if p == nil || len(srcs) < 2 || !plan.levelsKnown || len(plan.levelHeads) == 0 || stmt.winOverGroups ||
		len(stmt.Compound) != 0 || len(stmt.GroupBy) != 0 || stmt.Having != nil || selectIsAggregateQuery(stmt) {
		return false
	}
	for i := range srcs {
		if srcs[i].wherePlanOK || srcs[i].derived != nil || srcs[i].cteItem != nil || srcs[i].vtabItem != nil {
			return false
		}
	}
	sub, ok := windowSubSelectStmt(p, stmt, plan.calls, plan.levelHeads[len(plan.levelHeads)-1])
	if !ok {
		return false
	}
	sub.Limit, sub.limitUnfixed = stmt.winSubLimit, stmt.winSubLimitUnfixed
	if ej, applies, ok := wherePlanExistsToJoin(p, c, srcs, sub); applies {
		return ok && windowFollowExistsPlan(p, c, srcs, stmt, sub, ej)
	}
	return markWherePlanJoin(p, c, srcs, sub)
}

// windowFollowExistsPlan follows C's plan of sub, a window query's sub-select
// whose WHERE holds an EXISTS that existsToJoin (select.c:7326) turns into a
// join: the sub-select is what sqlite3Select codes the loops of, and so what
// existsToJoin rewrites. The EXISTS terms are placed by that plan, as for a
// statement of its own (planExistsJoinTerms).
func windowFollowExistsPlan(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt, sub *SelectStmt, ej *wherePlanExistsJoin) bool {
	markWherePlanExistsEligibility(p, c, srcs, sub, ej)
	if c.existsJoinPlan != ej || ej.distinctGroup {
		return false
	}
	planExistsJoinTerms(p, c, srcs, stmt)
	if len(srcs) == 1 {
		return true
	}
	return srcs[0].wherePlanOK
}

// windowFollowSubqueryPlan is windowFollowJoinPlan for a join holding a
// subquery, view or CTE that C flattens into neither the statement nor the
// sub-select: placed by its row estimate, as a co-routine or a table of its
// own (markCoroutineReruns). moved is the item whose ORDER BY the sub-select
// took (windowMovedOrder), -1 for none.
func windowFollowSubqueryPlan(c *compiler, stmt *SelectStmt, srcs []joinSource, plan *windowPlan, moved int) bool {
	p := c.pager
	if p == nil || c.winSubFollow == nil || len(srcs) < 2 || len(stmt.From) != len(srcs) || !plan.levelsKnown ||
		len(plan.levelHeads) == 0 || stmt.winOverGroups || len(stmt.Compound) != 0 || len(stmt.GroupBy) != 0 ||
		stmt.Having != nil || selectIsAggregateQuery(stmt) {
		return false
	}
	for i := range srcs {
		if srcs[i].wherePlanOK || srcs[i].vtabItem != nil {
			return false
		}
	}
	sub, ok := windowSubSelectStmt(p, stmt, plan.calls, plan.levelHeads[len(plan.levelHeads)-1])
	if !ok {
		return false
	}
	sub.Limit, sub.limitUnfixed = stmt.winSubLimit, stmt.winSubLimitUnfixed
	return c.winSubFollow(srcs, sub, moved)
}

// windowAutoIndexPossible is anchorAutoIndexPossible for a window query's
// FROM clause, asked of the items an automatic index would reorder. The left
// operand of a two-item LEFT JOIN is the outer loop (whereLoopAddAll), which
// takes none, and one over a table of a single column is that column and the
// rowid: a probe's rows in the order the scan has them. So is one over the
// right operand where that is a subquery of a single column of a table, and
// one over a right operand a term holds to a single row for each row of the
// left (windowItemPinned) has no rows to reorder.
func windowAutoIndexPossible(c *compiler, srcs []joinSource, scopes []tableScope, stmt *SelectStmt) bool {
	inner := append([]joinSource(nil), srcs...)
	if leftJoinPinsOrder(srcs, scopes, stmt.Where) {
		inner[0].tbl = nil
		if s := &inner[1]; s.tbl != nil && s.vtabItem == nil && len(stmt.From) == 2 &&
			(len(s.tbl.cols) == 1 && c.pager.windowItemOneColumn(stmt.From[1]) || windowItemPinned(c.pager, srcs, scopes, stmt, 1)) {
			s.tbl = nil
		}
	}
	for i := range inner {
		if s := &inner[i]; s.tbl != nil && len(s.tbl.cols) == 1 && s.derived == nil && s.cteItem == nil && s.vtabItem == nil {
			s.tbl = nil
		}
	}
	return anchorAutoIndexPossible(c.pager, c, inner, scopes, stmt)
}

// windowItemOneColumn is whether item is a subquery, view or CTE reading one
// table and nothing else: flattened, an automatic index over the table holds
// the one column the statement can name and the rowid, and left alone, one
// over its rows holds them in the order of the scan.
func (p *ReadOnlyPager) windowItemOneColumn(item FromItem) bool {
	body, tbl := p.windowItemPlainBody(item)
	return body != nil && tbl != nil && len(body.Columns) == 1 && !body.Columns[0].Star && body.Where == nil &&
		!body.Distinct && len(body.OrderBy) == 0 && body.Limit == nil && body.Offset == nil
}

// windowItemPlainBody is the body of a subquery, view or CTE item that reads
// one ordinary table with no aggregate, window or compound, and that table.
func (p *ReadOnlyPager) windowItemPlainBody(item FromItem) (*SelectStmt, *resolvedTable) {
	if p == nil {
		return nil, nil
	}
	body, cte, _, ok := p.cSubqueryBody(item)
	if !ok || body == nil || cte != nil && cte.recursive != nil || len(body.From) != 1 || len(body.Compound) != 0 ||
		len(body.CTEs) != 0 || body.LimitParam != nil || body.OffsetParam != nil || cSelectIsAggregate(body) || cHasWindow(body) {
		return nil, nil
	}
	tbl, ok := p.r37cOrdinaryBase(body.From[0])
	if !ok || tbl == nil || tbl.withoutRowid {
		return nil, nil
	}
	return body, tbl
}

// windowFlatSource is the body that reads the one table a subquery, view or
// CTE item stands for once C has flattened it: flattenSubquery leaves a body
// that only names its own one subquery's columns as that subquery, and the
// FROM loop looks at the item again (select.c:4549-4590, 7656), through views
// and CTEs alike, each of which is a subquery by then.
type windowFlatSource struct {
	body *SelectStmt
	tbl  *resolvedTable
	// frames enter, in turn, the scope of each view and CTE on the way.
	frames []func() func()
	// view is whether one is a view, whose body binds no enclosing query.
	view bool
	// passes counts the bodies passed through.
	passes int
	// last is the item whose body body is.
	last FromItem
	// direct is whether body is the item's own subquery.
	direct bool
	// orderUp is whether body's ORDER BY is the item's own pass-through
	// body's, naming the columns of the subquery under it: once flattened,
	// each term is a copy of such a column (substExpr), which reads NULL on
	// the row a LEFT JOIN extends with NULLs (TK_IF_NULL_ROW).
	orderUp bool
}

// in runs fn with the scope body resolves in.
func (f *windowFlatSource) in(fn func()) {
	leaves := make([]func(), 0, len(f.frames))
	for _, fr := range f.frames {
		leaves = append(leaves, fr())
	}
	defer func() {
		for i := len(leaves) - 1; i >= 0; i-- {
			leaves[i]()
		}
	}()
	fn()
}

// compile compiles s, a form of body, in body's scope, as the source's rows.
func (p *ReadOnlyPager) windowFlatCompile(c *compiler, f *windowFlatSource, s *SelectStmt, forward bool) (prog *Program, err error) {
	outer := derivedOuterBarrier(c)
	if f.view {
		outer = nil
	}
	p.keepingCTEUses(func() {
		f.in(func() {
			if forward {
				defer p.holdReverse()()
			}
			leave := p.enterFromBody()
			p.sortDeferArmed = true
			prog, err = compileSubProgram(p, s, outer)
			leave()
		})
	})
	return prog, err
}

// windowFlatSourceOf is item's windowFlatSource, where the body reads one
// ordinary table with no aggregate, window or compound.
func (p *ReadOnlyPager) windowFlatSourceOf(item FromItem) (f windowFlatSource, ok bool) {
	if p == nil {
		return f, false
	}
	var leaves []func()
	defer func() {
		for i := len(leaves) - 1; i >= 0; i-- {
			leaves[i]()
		}
	}()
	it := item
	// order is the ORDER BY of the item's own body where that body is
	// otherwise a pass-through: the flattener hands it to the parent, which
	// takes the subquery left in its place under it (restriction (11) holds
	// that subquery to none of its own).
	var order []OrderTerm
	for depth := 0; depth < 8; depth++ {
		body, cte, view, isSub := p.cSubqueryBody(it)
		if !isSub || body == nil {
			return f, false
		}
		switch {
		case cte != nil:
			if cte.recursive != nil || cte.selfRef != nil || cte.m10d == cteM10dYes {
				return f, false
			}
			name := it.Table
			fr := func() func() { return p.enterCTEBodyScope(name, cte) }
			f.frames, leaves = append(f.frames, fr), append(leaves, fr())
		case view:
			f.frames, leaves, f.view = append(f.frames, p.hideCTEScopes), append(leaves, p.hideCTEScopes()), true
		}
		if in, pass := p.cPassThroughAny(body); pass {
			it, f.passes = in, f.passes+1
			continue
		}
		if depth == 0 && item.Subquery != nil && len(body.OrderBy) != 0 && windowOrderByResults(body) {
			bare := *body
			bare.OrderBy = nil
			if in, pass := cPassThroughItem(&bare); pass {
				it, f.passes, order = in, f.passes+1, body.OrderBy
				continue
			}
		}
		flat := false
		if len(body.From) == 1 && body.From[0].Subquery != nil && len(body.Compound) == 0 {
			// A body over a subquery it is not a pass-through of: C flattens
			// that subquery into it first, and reads its table there.
			if fl := p.r41Flatten(body, false); fl != body {
				body, flat = fl, true
			}
		}
		if len(body.From) != 1 || len(body.Compound) != 0 || len(body.CTEs) != 0 || body.LimitParam != nil || body.OffsetParam != nil ||
			cSelectIsAggregate(body) || cHasWindow(body) {
			return f, false
		}
		tbl, isTbl := p.r37cOrdinaryBase(body.From[0])
		if !isTbl || tbl == nil || tbl.withoutRowid {
			return f, false
		}
		if order != nil {
			if it.Subquery == nil || len(body.OrderBy) != 0 || body.Limit != nil || body.Offset != nil || body.Distinct {
				return f, false
			}
			cp := *body
			cp.OrderBy = order
			body = &cp
		}
		f.body, f.tbl, f.direct, f.last, f.orderUp = body, tbl, depth == 0 && item.Subquery != nil && !flat, it, order != nil
		return f, true
	}
	return f, false
}

// windowOrderByResults is whether each ORDER BY term of body names one of its
// result columns, by position or by the name it hands out, which a body that
// hands out its one subquery's columns as they are resolves as that subquery
// would.
func windowOrderByResults(body *SelectStmt) bool {
	names, ok := cResultNames(body)
	if !ok {
		return false
	}
	for _, ot := range body.OrderBy {
		switch e := stripOrderCollate(ot.Expr).(type) {
		case ColumnExpr:
			if e.Schema != "" || e.Qualifier != "" || !slices.ContainsFunc(names, func(n string) bool { return equalFoldName(n, e.Name) }) {
				return false
			}
		default:
			if n, isOrd := orderByOrdinal(e); !isOrd || n < 1 || int(n) > len(names) {
				return false
			}
		}
	}
	return true
}

// cPassThroughAny is cPassThroughItem where the one item may also name a view
// or CTE with no column list of its own, looked up in the scope in hand.
func (p *ReadOnlyPager) cPassThroughAny(body *SelectStmt) (FromItem, bool) {
	if it, ok := cPassThroughItem(body); ok {
		return it, true
	}
	if body == nil || len(body.From) != 1 || body.From[0].Subquery != nil {
		return FromItem{}, false
	}
	it := body.From[0]
	sub, cte, view, ok := p.cSubqueryBody(it)
	if !ok || sub == nil || cte != nil && (cte.colNames != nil || cte.recursive != nil || cte.selfRef != nil || cte.m10d == cteM10dYes) {
		return FromItem{}, false
	}
	if view {
		if pcv, found, err := p.sharedViewDefIn(fromItemScope(it), it.Table); err != nil || !found || pcv == nil || pcv.colNames != nil {
			return FromItem{}, false
		}
	}
	named := *body
	named.From = []FromItem{it}
	named.From[0].Subquery = sub
	if _, ok := cPassThroughItem(&named); !ok {
		return FromItem{}, false
	}
	return it, true
}

// windowItemPinned is whether item i of a two-item FROM clause is a subquery,
// view or CTE held to one row for each row of the other item: a term of the
// WHERE or of an ON clause equates a column that is its table's INTEGER
// PRIMARY KEY, distinct on every row, with an expression that names no column
// of it. No index it is read through has two rows to order.
func windowItemPinned(p *ReadOnlyPager, srcs []joinSource, scopes []tableScope, stmt *SelectStmt, i int) bool {
	if srcs[0].rightOuter || srcs[1].rightOuter || srcs[i].derived == nil && srcs[i].cteItem == nil {
		return false
	}
	body, tbl := p.windowItemPlainBody(stmt.From[i])
	if body == nil || tbl.ipkIndex < 0 || len(srcs[i].tbl.cols) != len(body.Columns) {
		return false
	}
	key := func(col, other Expr) bool {
		ce, ok := whereSkipCollate(col).(ColumnExpr)
		if !ok {
			return false
		}
		refs := map[int]bool{}
		collectTableRefs(ce, scopes, refs)
		if len(refs) != 1 || !refs[i] {
			return false
		}
		ci, hit := scopes[i].colIndex[r33sFoldIdent(ce.Name)]
		if !hit || ci >= len(body.Columns) || body.Columns[ci].Star {
			return false
		}
		src, ok := body.Columns[ci].Expr.(ColumnExpr)
		if !ok || src.Schema != "" || !equalFoldName(src.Name, tbl.cols[tbl.ipkIndex].Name) {
			return false
		}
		if it := body.From[0]; src.Qualifier != "" && !equalFoldName(src.Qualifier, it.Alias) &&
			(it.Alias != "" || !equalFoldName(src.Qualifier, it.Table)) {
			return false
		}
		orefs := map[int]bool{}
		collectTableRefs(other, scopes, orefs)
		return !orefs[i]
	}
	conjuncts := splitTopLevelAnd(stmt.Where)
	for k := range srcs {
		conjuncts = append(conjuncts, splitTopLevelAnd(srcs[k].on)...)
	}
	for _, cj := range conjuncts {
		be, ok := cj.(BinaryExpr)
		if !ok || !(be.Op == "=" || be.Op == "==" || equalFoldName(be.Op, "IS")) {
			continue
		}
		if key(be.L, be.R) || key(be.R, be.L) {
			return true
		}
	}
	return false
}

// joinArrivesPlanned is whether stmt, a join under an ORDER BY, hands its
// sorter the rows in the order C's plan of it does, so that rows the ORDER BY
// leaves tied come out as C's: the ported planner decided the plan under that
// ORDER BY, or a two-item LEFT JOIN pins the loop order and no index offers
// another scan. It is asked of a FROM-clause body, which C may flatten into
// its reader and plan there reading other columns: no index may be in reach
// for those to cover (selectIndexFree), and no automatic index may order a
// probe's rows by them (windowAutoIndexPossible).
func joinArrivesPlanned(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) bool {
	if p == nil || p.fromBodyDepth == 0 || len(srcs) < 2 || len(stmt.From) != len(srcs) || len(stmt.OrderBy) == 0 || len(stmt.Compound) != 0 ||
		len(stmt.GroupBy) != 0 || stmt.Distinct || stmt.Having != nil ||
		stmt.Limit != nil || stmt.LimitParam != nil || stmt.Offset != nil || stmt.OffsetParam != nil ||
		selectIsAggregateQuery(stmt) || cHasWindow(stmt) || p.ReverseUnorderedSelects() || windowJoinBelow(p, stmt) {
		return false
	}
	scopes := tableScopesOf(srcs)
	if windowAutoIndexPossible(c, srcs, scopes, stmt) || !p.selectIndexFree(stmt) {
		return false
	}
	if wherePlanIndexOrderDecided(p, c, srcs, stmt) {
		return true
	}
	return leftJoinPinsOrder(srcs, scopes, stmt.Where) &&
		!anchorMultiOrInPlay(p, srcs, scopes, stmt) && anchorNoIndexInPlay(p, srcs, scopes, stmt)
}

// windowJoinBodyPlanned is whether the one FROM item of a window query, a
// subquery joining tables under an ORDER BY, delivers its rows as C's does.
// With no keys the window's sub-select has no ORDER BY, so the body keeps its
// own there (tag-select-0230), flattened or not, and the join is planned
// under it either way. The two plans differ only in the columns read
// (joinArrivesPlanned).
func windowJoinBodyPlanned(c *compiler, stmt *SelectStmt, srcs []joinSource, plan *windowPlan) bool {
	if len(srcs) != 1 || len(stmt.From) != 1 || stmt.Where != nil || stmt.winOverGroups || stmt.winSubLimit != nil ||
		len(stmt.Compound) != 0 || len(stmt.GroupBy) != 0 || stmt.Having != nil || selectIsAggregateQuery(stmt) ||
		!plan.levelsKnown || len(plan.levelHeads) == 0 {
		return false
	}
	if spec := plan.calls[plan.levelHeads[len(plan.levelHeads)-1]].spec; spec != nil && len(spec.PartitionBy)+len(spec.OrderBy) != 0 {
		return false
	}
	body, _, _, isSub := c.pager.cSubqueryBody(stmt.From[0])
	if !isSub || body == nil || c.pager.windowOrderedBelow(body.From, 0) {
		// A subquery of the body with an ORDER BY keeps it where C flattens
		// the body into the sub-select, and loses it where the body is coded
		// alone (tag-select-0230).
		return false
	}
	switch s := &srcs[0]; {
	case s.derived != nil:
		return s.derived.joinPlanned
	case s.cteItem != nil && s.cteItem.binding != nil && s.cteItem.queue == nil && s.cteItem.recSelf == nil:
		probe := s.cteItem.binding.probe.Load()
		return probe != nil && probe.joinPlanned
	}
	return false
}

// windowItemOrdered is whether item is a subquery, view or CTE with an ORDER
// BY.
func (p *ReadOnlyPager) windowItemOrdered(item FromItem) bool {
	body, _, _, ok := p.cSubqueryBody(item)
	return ok && body != nil && len(body.OrderBy) != 0
}

// windowOrderedBelow is whether a subquery, view or CTE among items, or in
// the FROM clause of one however deep, has an ORDER BY.
func (p *ReadOnlyPager) windowOrderedBelow(items []FromItem, depth int) bool {
	for _, it := range items {
		body, _, _, ok := p.cSubqueryBody(it)
		if !ok || body == nil {
			continue
		}
		if depth > 8 || len(body.OrderBy) != 0 || p.windowOrderedBelow(body.From, depth+1) {
			return true
		}
		for _, a := range body.Compound {
			if a.Stmt != nil && (len(a.Stmt.OrderBy) != 0 || p.windowOrderedBelow(a.Stmt.From, depth+1)) {
				return true
			}
		}
	}
	return false
}

// windowMovedOrder finds the ORDER BY that C's flattener moves from a subquery
// among the several items of a window query's FROM clause onto the innermost
// window sub-select, where that one has no keys: the sub-select is
// SF_OrderByReqd (sqlite3WindowRewrite), so tag-select-0230 leaves each
// subquery its ORDER BY, and flattenSubquery hands the first it takes to the
// sub-select (select.c:4695), which sorts the whole join by it. by is a
// window ordered by those terms, written over the item's columns, for the
// batch to be sorted by ahead of every window (windowPlan.subSort). open is
// set where an ORDER BY may move and is not followed; item is the FROM item
// the ORDER BY came from, and hidden the columns of its table the terms read
// past the item's own (windowMovedTerms).
func windowMovedOrder(c *compiler, stmt *SelectStmt, srcs []joinSource, plan *windowPlan) (by *windowCall, item int, hidden []int, open bool) {
	p := c.pager
	if p == nil || len(stmt.From) < 2 || stmt.winOverGroups || !slices.ContainsFunc(stmt.From, p.windowItemOrdered) {
		return nil, -1, nil, false
	}
	if len(stmt.From) != len(srcs) || !plan.levelsKnown || len(plan.levelHeads) == 0 {
		return nil, -1, nil, true
	}
	if spec := plan.calls[plan.levelHeads[len(plan.levelHeads)-1]].spec; spec != nil && len(spec.PartitionBy)+len(spec.OrderBy) != 0 {
		// Restriction (11): the sub-select has an ORDER BY of its own.
		return nil, -1, nil, false
	}
	asked := *stmt
	asked.Columns, asked.OrderBy, asked.Windows = nil, nil, nil
	asked.Distinct = false
	asked.Limit, asked.LimitParam, asked.Offset, asked.OffsetParam = nil, nil, nil, nil
	asked.winSubSelect = true
	// A LEFT JOIN the WHERE turns into an inner join is one before the
	// flattener looks at it (tag-select-0220).
	asked.From = cReducedFrom(srcs, stmt)
	for i, it := range stmt.From {
		if body, _, _, isSub := p.cSubqueryBody(it); isSub && body != nil && len(body.Compound) != 0 {
			// A compound C flattens makes the sub-select one (select.c:4490),
			// and a later item's ORDER BY moves onto each arm, not onto the
			// join. Not followed.
			if flat, certain := p.cFlattens(&asked, asked.From, i); flat || !certain {
				return nil, -1, nil, true
			}
		}
		if !p.windowItemOrdered(it) {
			continue
		}
		flat, certain := p.cFlattens(&asked, asked.From, i)
		if !certain {
			return nil, -1, nil, true
		}
		if !flat {
			continue
		}
		// Past two items the loops C nests under the moved ORDER BY are not
		// followed.
		terms, hidden, ok := p.windowMovedTerms(stmt, srcs, i, slices.ContainsFunc(asked.From, func(o FromItem) bool { return o.Join != JoinInner && o.Join != JoinCross }))
		if !ok || len(srcs) != 2 {
			return nil, -1, nil, true
		}
		return &windowCall{name: "row_number", spec: &WindowSpec{OrderBy: terms}}, i, hidden, false
	}
	return nil, -1, nil, false
}

// windowMoveBodyOrder runs item i, the subquery, view or CTE whose ORDER BY
// windowMovedOrder moved onto the sub-select, without that ORDER BY: C sorts
// the joined rows by it once, ties in the order its loops hand them over, and
// the body's own sort, an index walked for it among them, would reorder the
// rows of a probe first. The body hands out the columns hidden of its table
// past its own, under the names windowHiddenColumn binds to. It reports false
// where it hands out none of them, so that no term can read one.
func (p *ReadOnlyPager) windowMoveBodyOrder(c *compiler, stmt *SelectStmt, srcs []joinSource, i int, hidden []int) bool {
	if i < 0 || i >= len(stmt.From) || len(srcs) != len(stmt.From) {
		return len(hidden) == 0
	}
	it, s := stmt.From[i], &srcs[i]
	var f *windowFlatSource
	var bare SelectStmt
	fs, flat := p.windowFlatSourceOf(it)
	if it.Subquery != nil && (!flat || fs.direct) {
		if s.derived == nil || s.cteItem != nil || s.vtabItem != nil || len(it.Subquery.OrderBy) == 0 ||
			len(it.Subquery.Compound) != 0 || it.Subquery.Limit != nil || it.Subquery.LimitParam != nil {
			return len(hidden) == 0
		}
		bare = *it.Subquery
		f = &windowFlatSource{direct: true}
		if len(hidden) != 0 {
			body, tbl := p.windowItemPlainBody(it)
			if body != it.Subquery || tbl == nil {
				return false
			}
			f.body, f.tbl = body, tbl
		}
	} else {
		// A view or CTE C flattens is a subquery by then, and a body handing
		// out its subquery's columns under an ORDER BY is that subquery.
		if !flat || s.vtabItem != nil || s.derived == nil && s.cteItem == nil || len(fs.body.OrderBy) == 0 ||
			fs.body.Limit != nil || fs.body.Offset != nil || fs.body.Distinct {
			return len(hidden) == 0
		}
		f, bare = &fs, *fs.body
	}
	bare.OrderBy = nil
	if len(hidden) != 0 {
		if s.scope.colIndex == nil {
			return false
		}
		name := f.body.From[0].Alias
		if name == "" {
			name = f.body.From[0].Table
		}
		bare.Columns = slices.Clone(bare.Columns)
		for _, tc := range hidden {
			bare.Columns = append(bare.Columns, SelectColumn{Expr: ColumnExpr{Qualifier: name, Name: f.tbl.cols[tc].Name}})
		}
	}
	// The sub-select has an ORDER BY, so C reverses none of its loops; a
	// subquery within the body plans its own (holdReverse).
	prog, err := p.windowFlatCompile(c, f, &bare, true)
	n := len(s.tbl.cols)
	if err != nil || len(prog.ColNames) != n+len(hidden) || s.derived != nil && !slices.Equal(prog.ColNames[:n], s.derived.ColNames) ||
		s.derived == nil && prog.Correlated {
		return len(hidden) == 0
	}
	s.orderMoved = &orderedBody{s.derived, s.derivedBody, s.derivedOrderProvable, s.derivedOrderNeedsOuterSafety, s.derivedOrderAlone, true, s.flatSourced}
	f.in(func() {
		popSubCTEs := func() {}
		if len(bare.CTEs) > 0 {
			popSubCTEs = p.pushCTEScope(bare.CTEs)
		}
		s.derivedOrderProvable, s.derivedOrderNeedsOuterSafety = p.derivedSubqueryScanOrderProvable(c, &bare)
		s.derivedOrderAlone = p.derivedOrderAlone(c, &bare)
		popSubCTEs()
	})
	s.derived, s.derivedBody, s.hiddenCols, s.flatSourced = prog, &bare, hidden, !f.direct
	for h := range hidden {
		s.scope.colIndex[windowHiddenName(h)] = n + h
	}
	return true
}

// orderedBody is a body as compiled with its ORDER BY (joinSource.orderMoved).
type orderedBody struct {
	prog                              *Program
	body                              *SelectStmt
	orderProvable, outerSafety, alone bool
	// forward marks the body run without it compiled as reverse_unordered_selects
	// off (reverseHeld).
	forward bool
	// flatSourced is joinSource.flatSourced with it.
	flatSourced bool
}

// restoreOrder runs s with the ORDER BY windowMoveBodyOrder took from it.
func (s *joinSource) restoreOrder() {
	if o := s.orderMoved; o != nil {
		s.derived, s.derivedBody = o.prog, o.body
		s.derivedOrderProvable, s.derivedOrderNeedsOuterSafety, s.derivedOrderAlone = o.orderProvable, o.outerSafety, o.alone
		s.flatSourced = o.flatSourced
		s.orderMoved = nil
	}
}

// windowRestoreOrderHidden is restoreOrder for s, a body windowMoveBodyOrder
// ran without its ORDER BY handing out hidden columns: the body is compiled
// again with order, still handing them out, where its plan then walks the
// index walk, which C walks for the sub-select's ORDER BY.
func (p *ReadOnlyPager) windowRestoreOrderHidden(c *compiler, s *joinSource, f *windowFlatSource, order []OrderTerm, walk *autoIndexKey) bool {
	if s.orderMoved == nil || s.derived == nil || s.derivedBody == nil || f == nil || len(order) == 0 || walk == nil {
		return false
	}
	ordered := *s.derivedBody
	ordered.OrderBy = order
	same := false
	f.in(func() {
		defer p.holdReverse()()
		tmp := &compiler{pager: p, outer: c.outer, rowOuter: c.rowOuter, nQueryLoop: c.nQueryLoop, nQueryLoopKnown: c.nQueryLoopKnown}
		one, err := resolveJoinSources(p, tmp, ordered.From)
		if err != nil || len(one) != 1 {
			return
		}
		key, planned := wherePlanOneTableOrder(p, tmp, one, &ordered)
		same = planned && key != nil && key.root == walk.root && key.index == walk.index && autoIndexKeysEqual(key, walk)
	})
	if !same {
		return false
	}
	prog, err := p.windowFlatCompile(c, f, &ordered, true)
	if err != nil || !slices.Equal(prog.ColNames, s.derived.ColNames) || prog.Correlated != s.derived.Correlated {
		return false
	}
	f.in(func() {
		s.derivedOrderProvable, s.derivedOrderNeedsOuterSafety = p.derivedSubqueryScanOrderProvable(c, &ordered)
		s.derivedOrderAlone = p.derivedOrderAlone(c, &ordered)
	})
	s.derived, s.derivedBody, s.orderMoved = prog, &ordered, nil
	return true
}

// windowMovedTerms is the ORDER BY of item i's body as the sub-select sorts
// by it once C has flattened the item, written over the item's columns: each
// column a term reads is one the body hands out as it is, so the term
// computes the same on a row the join extends with NULLs. Where no join
// does that to the item (nullRow is false), any column it hands out serves.
// A term that is a column of the body's table the body does not hand out
// reads it past the body's own columns (windowHiddenColumn): hidden lists
// those columns of the table, in that order.
func (p *ReadOnlyPager) windowMovedTerms(stmt *SelectStmt, srcs []joinSource, i int, nullRow bool) (terms []OrderTerm, hidden []int, ok bool) {
	it := stmt.From[i]
	body, tbl := p.windowItemPlainBody(it)
	if f, ok := p.windowFlatSourceOf(it); body == nil && ok && f.passes != 0 && len(f.body.OrderBy) != 0 {
		body, tbl = f.body, f.tbl
		nullRow = nullRow && !f.orderUp
	}
	if body == nil || srcs[i].tbl == nil || len(srcs[i].tbl.cols) != len(body.Columns) {
		return nil, nil, false
	}
	name := it.Alias
	if name == "" {
		name = it.Table
	}
	if name == "" {
		return nil, nil, false
	}
	for j, o := range stmt.From {
		if j != i && (equalFoldName(o.Alias, name) || o.Alias == "" && equalFoldName(o.Table, name)) {
			return nil, nil, false
		}
	}
	// plain[j] is the table column result column j hands out, or -1.
	plain := make([]int, len(body.Columns))
	tableCol := func(ce ColumnExpr) int {
		if b := body.From[0]; ce.Schema != "" || ce.Qualifier != "" && !equalFoldName(ce.Qualifier, b.Alias) &&
			(b.Alias != "" || !equalFoldName(ce.Qualifier, b.Table)) {
			return -1
		}
		at := -1
		for k := range tbl.cols {
			if equalFoldName(tbl.cols[k].Name, ce.Name) {
				if at >= 0 {
					return -1
				}
				at = k
			}
		}
		return at
	}
	for j, sc := range body.Columns {
		plain[j] = -1
		if ce, isCol := sc.Expr.(ColumnExpr); isCol && !sc.Star {
			plain[j] = tableCol(ce)
		}
	}
	cols := srcs[i].tbl.cols
	out := func(j int) (Expr, bool) {
		if j < 0 || j >= len(cols) || plain[j] < 0 && nullRow {
			return nil, false
		}
		for k := range cols {
			if k != j && equalFoldName(cols[k].Name, cols[j].Name) {
				return nil, false
			}
		}
		return ColumnExpr{Qualifier: name, Name: cols[j].Name}, true
	}
	terms = make([]OrderTerm, len(body.OrderBy))
	for k, ot := range body.OrderBy {
		var core Expr
		ok := false
		bare := stripOrderCollate(ot.Expr)
		// unseen is the column of the table a bare column term reads where
		// the body does not hand it out, or -1.
		unseen := -1
		if ce, isCol := bare.(ColumnExpr); isCol {
			if tc := tableCol(ce); tc >= 0 && !slices.Contains(plain, tc) && !tbl.cols[tc].Hidden {
				unseen = tc
			}
		}
		if n, isOrd := orderByOrdinal(bare); isOrd {
			core, ok = out(int(n) - 1)
		} else if ce, isCol := bare.(ColumnExpr); isCol && ce.Qualifier == "" && ce.Schema == "" &&
			slices.ContainsFunc(body.Columns, func(sc SelectColumn) bool { return sc.HasAlias && equalFoldName(sc.Alias, ce.Name) }) {
			// resolveOrderGroupBy takes a result column's alias first.
			core, ok = out(slices.IndexFunc(body.Columns, func(sc SelectColumn) bool { return sc.HasAlias && equalFoldName(sc.Alias, ce.Name) }))
		} else if unseen >= 0 {
			// Read past the body's own columns, under the column's collating
			// sequence, as the flattened term reads it.
			h := slices.Index(hidden, unseen)
			if h < 0 {
				h = len(hidden)
				hidden = append(hidden, unseen)
			}
			coll := tbl.cols[unseen].Collation
			if coll == "" {
				coll = "BINARY"
			}
			core, ok = CollateExpr{X: windowHiddenColumn(i, h), Name: coll}, true
		} else {
			core, ok = r41RewriteS(bare, func(ce ColumnExpr) (Expr, bool) {
				tc := tableCol(ce)
				if tc < 0 {
					return nil, false
				}
				return out(slices.Index(plain, tc))
			}, nil)
		}
		if !ok || core == nil {
			return nil, nil, false
		}
		var wrap func(e Expr) Expr
		wrap = func(e Expr) Expr {
			if ce, isColl := e.(CollateExpr); isColl {
				ce.X = wrap(ce.X)
				return ce
			}
			return core
		}
		terms[k] = OrderTerm{Expr: wrap(ot.Expr), Desc: ot.Desc, Nulls: ot.Nulls}
	}
	return terms, hidden, true
}

// windowHiddenColumn is the h-th column item i's rows carry past its own
// (joinSource.hiddenCols). No statement can spell its name, and it binds by
// the item's position (ColumnExpr.UsingPinned) to the name
// windowMoveBodyOrder files in the item's scope.
func windowHiddenColumn(i, h int) ColumnExpr {
	return ColumnExpr{Name: windowHiddenName(h), UsingPinned: true, UsingPinnedItem: i}
}

func windowHiddenName(h int) string {
	return "\x00hidden" + strconv.Itoa(h)
}

// rowsTable is the table s's cursor holds: tbl, with the columns its rows
// carry past tbl's (hiddenCols), so a NULL row has them too.
func (s *joinSource) rowsTable() *resolvedTable {
	if len(s.hiddenCols) == 0 || s.tbl == nil {
		return s.tbl
	}
	cols := slices.Clone(s.tbl.cols)
	for h := range s.hiddenCols {
		cols = append(cols, columnInfo{Name: windowHiddenName(h), Hidden: true})
	}
	return &resolvedTable{name: s.tbl.name, cols: cols, ipkIndex: s.tbl.ipkIndex}
}

// windowJoinBelow is whether a subquery, view or CTE in the FROM clause of a
// window query joins tables of its own, however deep. C flattens such a body
// into the window's sub-select and plans the join again there, under the
// window's keys and reading only the columns the statement names: another
// loop order, or an automatic index over other columns, than the body's own.
func windowJoinBelow(p *ReadOnlyPager, stmt *SelectStmt) bool {
	if p == nil {
		return false
	}
	// A recursive CTE names itself in its own arms: that reference is the
	// queue's rows, no body to walk again.
	within := map[*SelectStmt]bool{}
	var joins func(items []FromItem, depth int) bool
	joins = func(items []FromItem, depth int) bool {
		for _, it := range items {
			body, cte, _, ok := p.cSubqueryBody(it)
			if !ok || body == nil || cte != nil && cte.recursive != nil && within[body] {
				continue
			}
			if depth > 8 {
				return true
			}
			within[body] = true
			arms := []*SelectStmt{body}
			for _, a := range body.Compound {
				if a.Stmt != nil {
					arms = append(arms, a.Stmt)
				}
			}
			for _, a := range arms {
				if len(a.From) > 1 || joins(a.From, depth+1) {
					return true
				}
			}
		}
		return false
	}
	return joins(stmt.From, 0)
}

// windowFollowScanPlan is windowFollowJoinPlan for one table: the index C's
// plan of the sub-select walks it through orders the scan.
func windowFollowScanPlan(c *compiler, stmt *SelectStmt, srcs []joinSource, plan *windowPlan) bool {
	p := c.pager
	if p == nil || len(srcs) != 1 || len(stmt.From) != 1 || !plan.levelsKnown || len(plan.levelHeads) == 0 ||
		stmt.winOverGroups || len(stmt.Compound) != 0 || len(stmt.GroupBy) != 0 || stmt.Having != nil ||
		selectIsAggregateQuery(stmt) {
		return false
	}
	s := &srcs[0]
	if s.singlePlanOK || s.wherePlanOK || s.tbl == nil || s.derived != nil || s.cteItem != nil || s.vtabItem != nil {
		return false
	}
	sub, ok := windowSubSelectStmt(p, stmt, plan.calls, plan.levelHeads[len(plan.levelHeads)-1])
	if !ok {
		return false
	}
	sub.Limit, sub.limitUnfixed = stmt.winSubLimit, stmt.winSubLimitUnfixed
	if ej, applies, ok := wherePlanExistsToJoin(p, c, srcs, sub); applies {
		return ok && windowFollowExistsPlan(p, c, srcs, stmt, sub, ej)
	}
	markWherePlanIndexEligibility(p, c, srcs, sub)
	return s.singlePlanOK
}
