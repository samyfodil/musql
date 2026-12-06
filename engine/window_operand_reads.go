package engine

import (
	"math"
	"slices"
	"strings"
)

// windowIntReals is how a window batch entry keeps a MEM_IntReal, the
// integral value of a REAL VIRTUAL generated column (windowRows.appendRow):
// reads[i] for value i, guard, the scanned columns whose MEM_IntReal declines
// the row, and how each operand's compile reads the columns it names.
//
// sqlite3WindowRewrite codes one sub-select per distinct window, nested
// (windowLayout): the outermost select runs the first window, its sub-select
// the next one, and the innermost scans the FROM clause. A window's
// operands are evaluated in the sub-select below it (window.c:1029-1047), and
// the record of that sub-select's buffer stores a MEM_IntReal as an integer.
//
// In the innermost sub-select an operand reads the FROM clause itself. In any
// other, selectWindowRewriteExprCb has replaced each column it names with a
// column of the buffer below, read with that column's affinity
// (sqlite3ColumnDefault): a REAL column is a REAL, any other the integer the
// record holds. That reaches the columns of this query a subquery of the
// operand names, and an enclosing query's columns the operand names outside
// one. Over g(k, a, b REAL AS (a)) holding a=1,2,3:
//
//	SELECT max(b) OVER (ORDER BY k), min(b) OVER () FROM g   -- 1.0 1 | 2.0 1 | 3.0 1
//	SELECT min(b) OVER (), max(b) OVER (ORDER BY k) FROM g   -- 1.0 1 | 1.0 2 | 1.0 3
//
// and over a view's y = coalesce(b, 0), max(y/2) is 0.5 in the innermost
// sub-select and 0 in any other.
//
// The outer select list reads every column through the buffer the same way,
// so a REAL column is stored as the REAL it reads as.
//
// What the innermost sub-select reads from a subquery in its FROM clause
// depends on how C codes that subquery (windowInnerReads). Where that is not
// known, or the windows cannot be told apart as C tells them, an operand
// whose value would differ declines the row instead.
type windowIntReals struct {
	reads []uint8
	guard []int
	// leaves[i] is operand i's compiler.bufferedLeaves, and outer[i] its
	// compiler.bufferedOuter.
	leaves []func(cursor, colIdx int) bool
	outer  []bool
	// sorted: a subquery C flattens into the innermost sub-select reached
	// this query through its own sorter's record (windowSourceReads.sorted),
	// so what its MEM_IntReals were is lost.
	sorted bool
	// runs[k]: window class k takes its partitions and peers from the rows
	// as the window below sorted them (windowRawSorted).
	runs []bool
}

// mayHoldIntReal is whether some table a statement on p can see may have a
// generated column, the one source of a MEM_IntReal: its CREATE TABLE text
// holds an AS followed by a parenthesis.
func (p *ReadOnlyPager) mayHoldIntReal() bool {
	for _, cat := range p.schemaLoadCatalogs() {
		rows, err := cat.Schema()
		if err != nil {
			return true
		}
		for i := range rows {
			if rows[i].Type != "table" {
				continue
			}
			sql := rows[i].SQL
			for j := 0; j+2 < len(sql); j++ {
				if (sql[j] != 'a' && sql[j] != 'A') || (sql[j+1] != 's' && sql[j+1] != 'S') {
					continue
				}
				if strings.HasPrefix(strings.TrimLeft(sql[j+2:], " \t\r\n"), "(") {
					return true
				}
			}
		}
	}
	return false
}

// How the innermost window sub-select reads a scanned column.
const (
	winInnerRaw      uint8 = iota // as the scan holds it
	winInnerBuffered              // as a buffer gives it back
	winInnerUnknown
)

func windowIntRealPlan(c *compiler, stmt *SelectStmt, plan *windowPlan, srcs []joinSource) *windowIntReals {
	payload := plan.nCols + len(srcs)
	ir := &windowIntReals{
		reads:  make([]uint8, payload+plan.nOps),
		leaves: make([]func(int, int) bool, plan.nOps),
		outer:  make([]bool, plan.nOps),
	}
	lay := windowLayoutOf(plan)
	var innerSpec *WindowSpec
	if lay.ok {
		innerSpec = lay.heads[lay.n-1].spec
	}
	srcReads := windowInnerReads(c, stmt, srcs, innerSpec, lay.ok)
	// A subquery C flattens brings its ORDER BY along, and the sub-select
	// evaluates the operands ahead of that sorter: its rows are read as they
	// were before this engine's sorter for it (joinSource.flatRead). Where
	// the flattening is not known they are read so too, and the guards below
	// decline what an operand would read differently. A body whose sorter
	// was not deferred has lost them, as has one that did not take the
	// sorter of a subquery of its own (orderBelow) for its own.
	for si := range srcs {
		s, r := &srcs[si], srcReads[si]
		if !r.flat && r.real != winInnerUnknown || stmt != nil && stmt.winOverGroups {
			continue
		}
		if r.flat {
			// markRecordRows asked how C codes the item in the statement,
			// which flattens nothing under a window (restriction (25)).
			s.record = derivedRaw
		}
		switch {
		case s.derived != nil && s.derived.sortDeferred:
			s.flatRead = true
		case s.derived != nil:
			ir.sorted = ir.sorted || s.derived.sortRecorded || r.orderBelow
		case s.cteItem != nil && s.cteItem.flatBody != nil && r.flat:
			s.derived, s.cteItem, s.flatRead = s.cteItem.flatBody, nil, true
		case s.cteItem != nil && s.cteItem.binding != nil && s.cteItem.binding.core != nil:
			ir.sorted = ir.sorted || len(s.cteItem.binding.core.OrderBy) != 0 || r.orderBelow
		}
	}
	// real: the column reads as a REAL through a buffer. derived: it is a
	// subquery's, which alone can hold a MEM_IntReal without being REAL.
	real := make([]bool, plan.nCols)
	derived := make([]bool, plan.nCols)
	inner := make([]uint8, plan.nCols)
	open := make([]bool, plan.nCols)
	at := map[[2]int]int{}
	for si, s := range srcs {
		isDerived := s.tbl.name == ""
		for j, col := range s.tbl.cols {
			k := s.scope.offset + j
			if k >= plan.nCols {
				continue
			}
			at[[2]int{s.scope.cursor, s.scope.colBase + j}] = k
			real[k] = col.readsIntRealAsReal(isDerived) || col.liftsReal
			derived[k] = isDerived
			open[k] = col.liftOpen
			if real[k] {
				ir.reads[k] = winReadReal
			}
			if isDerived {
				inner[k] = srcReads[si].of(real[k])
			}
		}
	}
	windowFilterRecords(stmt, plan, srcs, srcReads, func(k int) bool { return derived[k] && !real[k] })
	leavesOf := func(want func(k int) bool) func(int, int) bool {
		return func(cursor, colIdx int) bool {
			k, found := at[[2]int{cursor, colIdx}]
			return found && (real[k] || derived[k]) && want(k)
		}
	}
	innerLeaves := leavesOf(func(k int) bool { return inner[k] == winInnerBuffered })
	outerLeaves := leavesOf(func(int) bool { return true })

	var rawSorted, runs []bool
	if lay.ok {
		rawSorted, runs = windowRawSorted(plan, lay.heads)
		// The batch computes a level per class (windowBatchLevels).
		for ci := range plan.calls {
			if lay.mixed[ci] {
				runs = nil
				break
			}
		}
		ir.runs = runs
	}
	levels := make([]uint8, plan.nOps)
	isArg := make([]bool, plan.nOps)
	rawKey := make([]bool, plan.nOps)
	exprs := make([]Expr, plan.nOps)
	use := func(col int, e Expr, ci int, arg, key bool) {
		if col < 0 || col >= plan.nOps {
			return
		}
		lv := lay.level(ci)
		if cls := lay.class[ci]; lv == lvOuter && !(runs != nil && runs[cls]) {
			rawKey[col] = rawKey[col] || key && rawSorted[cls]
		}
		levels[col] |= lv
		isArg[col] = isArg[col] || arg
		exprs[col] = e
	}
	for ci := range plan.calls {
		call := &plan.calls[ci]
		if call.spec != nil {
			for i, e := range call.spec.PartitionBy {
				if i < len(call.partCols) {
					use(call.partCols[i], e, ci, false, true)
				}
			}
			for i, ot := range call.spec.OrderBy {
				if i < len(call.orderCols) {
					use(call.orderCols[i], ot.Expr, ci, false, true)
				}
			}
		}
		use(call.filterCol, call.filter, ci, false, false)
		for j, col := range call.argCols {
			use(col, call.args[j], ci, true, false)
		}
	}
	if sub := plan.subSort; sub != nil {
		// The innermost sub-select's own ORDER BY.
		for i, ot := range sub.spec.OrderBy {
			if col := atCol(sub.orderCols, i); col >= 0 && col < plan.nOps {
				levels[col] |= lvInner
				exprs[col] = ot.Expr
			}
		}
	}

	guarded := open
	if windowGroupOrderOpen(stmt, srcs) {
		for k := range guarded {
			guarded[k] = true
		}
	}
	for i := range plan.projLifts {
		ir.reads[payload+i] = winReadDecline
		if i < len(plan.projLiftReads) {
			ir.reads[payload+i] = plan.projLiftReads[i]
		}
	}
	for col, e := range exprs {
		if e == nil {
			continue
		}
		sh := windowOperandShapeOf(e, plan)
		cols := sh.cols
		if sh.any {
			cols = cols[:0]
			for k := range plan.nCols {
				cols = append(cols, k)
			}
		}
		decline := false
		switch levels[col] {
		case lvOuter:
			ir.leaves[col], ir.outer[col] = outerLeaves, true
			// An aggregate query's result is not a column read here. An
			// enclosing one's column is a TK_AGG_COLUMN, which
			// selectWindowRewriteExprCb leaves where it is: the operand
			// reads it as the innermost sub-select would, where that
			// query reads its FROM clause in place.
			decline = sh.heldOpen
			if rawKey[col] {
				// The rows come sorted by this key as the innermost
				// sub-select computes it, and are told apart by it as
				// computed here.
				for _, k := range cols {
					if derived[k] && !real[k] && inner[k] != winInnerBuffered && sh.bare != k {
						guarded[k] = true
					}
				}
			}
		case lvInner:
			ir.leaves[col] = innerLeaves
			for _, k := range cols {
				if inner[k] != winInnerUnknown {
					continue
				}
				if real[k] {
					decline = true
				} else if sh.bare != k {
					guarded[k] = true
				}
			}
		default:
			// Either level: only what both read alike is known.
			ir.leaves[col] = innerLeaves
			decline = sh.any || sh.outer || sh.held
			for _, k := range cols {
				if inner[k] == winInnerBuffered {
					continue
				}
				if real[k] {
					decline = true
				} else if derived[k] && sh.bare != k {
					guarded[k] = true
				}
			}
		}
		if decline && isArg[col] {
			ir.reads[payload+col] = winReadDecline
		}
	}
	for i, g := range guarded {
		if g {
			ir.guard = append(ir.guard, i)
		}
	}
	return ir
}

// windowFilterRecords sets how the WHERE and ON clauses read each subquery
// the innermost sub-select keeps, which is where C evaluates them: out of a
// record where it fills a table or an automatic index with the subquery's
// rows, as the body made them where it runs a co-routine in place. Where
// that is not known, a subquery one of them reads a column of beyond
// comparing it, or its sum, difference or product, which are the same
// number either way, declines a MEM_IntReal (derivedRecordUnknown), and any
// other leaves it to the operands' guards; open is the columns that can hold
// one.
func windowFilterRecords(stmt *SelectStmt, plan *windowPlan, srcs []joinSource, reads []windowSourceReads, open func(k int) bool) {
	if stmt == nil || stmt.winOverGroups {
		return
	}
	var named []bool
	names := func(si int) bool {
		if named == nil {
			named = make([]bool, plan.nCols)
			var mark func(e Expr)
			mark = func(e Expr) {
				if be, ok := e.(BinaryExpr); ok {
					switch be.Op {
					case "AND", "OR", "=", "==", "<>", "!=", "<", "<=", ">", ">=", "IS", "IS NOT", "+", "-", "*":
						mark(be.L)
						mark(be.R)
						return
					}
				}
				if _, bare := e.(ColumnExpr); bare || e == nil {
					return
				}
				sh := windowOperandShapeOf(e, plan)
				if sh.any {
					for k := range named {
						named[k] = true
					}
				}
				for _, k := range sh.cols {
					named[k] = true
				}
			}
			mark(stmt.Where)
			for i := range srcs {
				mark(srcs[i].on)
			}
		}
		s := srcs[si]
		for j := range s.tbl.cols {
			if k := s.scope.offset + j; k < plan.nCols && named[k] && open(k) {
				return true
			}
		}
		return false
	}
	for si := range srcs {
		s := &srcs[si]
		if reads[si].flat || s.derived == nil && (s.cteItem == nil || s.cteItem.queue != nil || s.cteItem.recSelf != nil) {
			continue
		}
		switch reads[si].other {
		case winInnerBuffered:
			s.record = derivedFromRecord
		case winInnerRaw:
			s.record = derivedRaw
		case winInnerUnknown:
			s.record = derivedRaw
			if names(si) {
				s.record = derivedRecordUnknown
			}
		}
	}
}

// windowBodyOmitsRefs is whether body, the one FROM item of parent, is a
// window query whose sorter hands a result column back from the ORDER BY
// term standing for it, as the statement's own does (windowLayoutOf): C keeps
// the ORDER BY of a lone subquery under no ORDER BY (tag-select-0230), never
// flattens a window query, and yields its rows from a co-routine, which is no
// table (selectInnerLoop's SQLITE_ECEL_OMITREF).
func (p *ReadOnlyPager) windowBodyOmitsRefs(parent *SelectStmt, i int, body *SelectStmt) bool {
	if p == nil || parent == nil || body == nil || i != 0 || len(parent.From) != 1 || parent.From[0].Subquery != body {
		return false
	}
	return p.windowLoneBodyOmitsRefs(parent, body, 1)
}

// windowCTEOmitsRefs is windowBodyOmitsRefs for b, the CTE that parent's one
// FROM item names, asked ahead of entering its body: each reference is a
// subquery of its own to sqlite3Select, and one that runs as a co-routine
// (fromClauseTermCanBeCoroutine) yields its rows as a subquery written there
// would.
func (p *ReadOnlyPager) windowCTEOmitsRefs(parent *SelectStmt, i int, b *cteBinding) bool {
	if p == nil || parent == nil || b == nil || b.core == nil || i != 0 || len(parent.From) != 1 || parent.From[0].Subquery != nil {
		return false
	}
	if _, cte, _, ok := p.cSubqueryBody(parent.From[0]); !ok || cte != b {
		return false
	}
	return p.windowLoneBodyOmitsRefs(parent, b.core, 0)
}

// windowViewOmitsRefs is windowBodyOmitsRefs for body, the view that it,
// parent's one FROM item, names.
func (p *ReadOnlyPager) windowViewOmitsRefs(parent *SelectStmt, it FromItem, body *SelectStmt) bool {
	if p == nil || parent == nil || body == nil || len(parent.From) != 1 {
		return false
	}
	f := parent.From[0]
	if f.Subquery != nil || f.Table != it.Table || f.Schema != it.Schema || f.Alias != it.Alias {
		return false
	}
	if _, _, view, ok := p.cSubqueryBody(f); !ok || !view {
		return false
	}
	return p.windowLoneBodyOmitsRefs(parent, body, 1)
}

// windowLoneBodyOmitsRefs is the rule the three share. It does not hold in
// the right-hand side of an IN, which C codes from a copy
// (sqlite3CodeRhsOfIN) whose windows sqlite3SelectDup links anew, the ORDER
// BY term's among them.
func (p *ReadOnlyPager) windowLoneBodyOmitsRefs(parent, body *SelectStmt, depth int) bool {
	if p.inRHSCopies != 0 {
		return false
	}
	if len(body.OrderBy) == 0 || len(body.Compound) != 0 || !cHasWindow(body) || p.fromBodyDepth != depth ||
		len(parent.OrderBy) != 0 || len(parent.Compound) != 0 || parent.hasUpdateTarget() || !p.mayHoldIntReal() {
		return false
	}
	co, certain := p.cCoroutineVerdict(parent, parent.From, 0, nil)
	return co && certain
}

// windowGroupOrderOpen is whether stmt's windows run over the groups of a
// GROUP BY of several terms that C reads back from its sorter, or is not
// known to take from its loop: what an operand that is one of the terms reads
// there is not followed. Such a query declines a row holding a MEM_IntReal.
// Groups the loop delivers come out in its order (Program.groupsDelivered).
func windowGroupOrderOpen(stmt *SelectStmt, srcs []joinSource) bool {
	if stmt == nil || !stmt.winOverGroups || len(stmt.From) != 1 || stmt.From[0].Subquery == nil {
		return false
	}
	if len(stmt.From[0].Subquery.GroupBy) <= 1 {
		return false
	}
	return len(srcs) != 1 || srcs[0].derived == nil || !srcs[0].derived.groupsDelivered
}

// windowOuterGuards buffers each column of an enclosing query's subquery that
// is not REAL and that an operand outside the innermost sub-select names
// outside a subquery, as a column whose MEM_IntReal declines the row
// (plan.projLifts). C lifts such a reference into the buffer below, but what
// it lifts depends on how it coded the enclosing subquery: flattened, the
// reference is by then an expression over that subquery's own columns.
func windowOuterGuards(c *compiler, plan *windowPlan) {
	lay := windowLayoutOf(plan)
	own := &evalCtx{tables: plan.scopes}
	aff := c.affCtx()
	first := len(plan.projLifts)
	var walk func(Expr)
	walk = func(e Expr) {
		ce, isCol := e.(ColumnExpr)
		if !isCol {
			wherePlanWalkChildren(e, walk)
			return
		}
		if found, _, _, _, err := resolveColumnEx(own, ce); err == nil && found == own {
			return
		}
		found, idx, col, rowidTab, err := resolveColumnEx(aff, ce)
		if err != nil || found == nil || rowidTab >= 0 || col == nil {
			return
		}
		if real, other, derived := scopeColumnReads(found.tables, idx, ce.Name); !other || !derived ||
			!real && (scopeColumnFlatLifted(found.tables, idx) || scopeColumnKeptLifted(found.tables, idx)) {
			return
		}
		for _, prev := range plan.projLifts[first:] {
			if prev == Expr(ce) {
				return
			}
		}
		plan.projLifts = append(plan.projLifts, ce)
	}
	for ci := range plan.calls {
		call := &plan.calls[ci]
		if lay.level(ci) == lvInner {
			continue
		}
		if call.spec != nil {
			for _, e := range call.spec.PartitionBy {
				walk(e)
			}
			for _, ot := range call.spec.OrderBy {
				walk(ot.Expr)
			}
		}
		walk(call.filter)
		for _, a := range call.args {
			walk(a)
		}
	}
	for len(plan.projLiftReads) < len(plan.projLifts) {
		plan.projLiftReads = append(plan.projLiftReads, winReadDecline)
	}
}

// cFlatLift is a FROM-clause subquery of outer, asked whether a window query
// nested in outer reads one of its columns as a REAL.
//
// C codes a correlated subquery after it has flattened the FROM clause of the
// SELECT around it, so a reference to a flattened subquery's column is by then
// that column's expression over the subquery's own tables. A window query's
// sub-selects lift each column of it out of the buffer below
// (selectWindowRewriteExprCb), a REAL one as a REAL: over a view's
// y = coalesce(b, 0), with b the REAL generated column, a nested window
// query's v.y/2 is 0.5 where the view is flattened and 0 where it is not.
// Evaluating the expression over such columns is the column's own value made
// a REAL, since nothing but a record tells a MEM_IntReal from one.
type cFlatLift struct {
	pager *ReadOnlyPager
	outer *SelectStmt
	i     int
	item  FromItem
	done  bool
	cols  []bool
	// flat, kept: C certainly flattened the subquery, or certainly did not.
	flat, kept bool
	// outerSide: it is an outer join's side. Flattened, a column is a
	// TK_IF_NULL_ROW node, lifted whole as the column of a subquery C fills
	// a table with is.
	outerSide bool
	// sole: outer is no arm of a compound, nor inside a CTE's body, whose
	// arms are compiled one by one.
	sole bool
}

func newFlatLift(p *ReadOnlyPager, outer *SelectStmt, items []FromItem, i int) *cFlatLift {
	if p == nil || outer == nil || len(items) != len(outer.From) {
		return nil
	}
	return &cFlatLift{pager: p, outer: outer, i: i, item: items[i], sole: p.r41LimitHeld == 0 && len(p.cteExpansion) == 0}
}

// real is whether column j is known to read as a REAL there.
func (l *cFlatLift) real(j int) bool {
	if l == nil {
		return false
	}
	if !l.done {
		l.done, l.cols = true, l.flattened()
	}
	return j >= 0 && j < len(l.cols) && l.cols[j]
}

// flattened is, per column of the subquery, whether C certainly flattened it
// and the column is an expression of no subquery, whose value is not a column
// to lift. An outer join's side is left out: its columns are TK_IF_NULL_ROW
// nodes, lifted whole.
func (l *cFlatLift) flattened() []bool {
	if cSelectIsAggregate(l.outer) {
		return nil
	}
	flat, kept, body := l.absorbed()
	l.kept = kept
	if !flat {
		return nil
	}
	cols, ok := l.liftCols(body, 0)
	if !ok {
		return nil
	}
	l.flat = true
	return cols
}

// liftCols is, per column of a body C flattened, whether it is an expression
// of no subquery, a column of a body flattened below it being that body's
// expression. ok is false where a name is not followed: a star over a table,
// or a body over more than the one subquery.
func (l *cFlatLift) liftCols(body *SelectStmt, depth int) ([]bool, bool) {
	var below []bool
	var names []string
	nested := false
	for _, it := range body.From {
		sub, _, _, isSub := l.pager.cSubqueryBody(it)
		if !isSub {
			continue
		}
		if len(body.From) != 1 || depth > 8 || len(sub.Compound) != 0 {
			return nil, false
		}
		var ok bool
		if below, ok = l.liftCols(sub, depth+1); !ok {
			return nil, false
		}
		if ns, named := cResultNames(sub); named {
			names = ns
		}
		nested = true
	}
	var cols []bool
	for _, sc := range body.Columns {
		if sc.Star {
			if !nested || sc.StarQualifier != "" {
				return nil, false
			}
			cols = append(cols, below...)
			continue
		}
		lifted := !exprContainsSubquery(sc.Expr)
		if lifted && nested {
			if names == nil {
				return nil, false
			}
			known := true
			var walk func(Expr)
			walk = func(e Expr) {
				ce, isCol := e.(ColumnExpr)
				if !isCol {
					wherePlanWalkChildren(e, walk)
					return
				}
				at := -1
				for k, n := range names {
					if strings.EqualFold(n, ce.Name) {
						at = k
					}
				}
				if at < 0 || at >= len(below) {
					known = false
					return
				}
				lifted = lifted && below[at]
			}
			walk(sc.Expr)
			if !known {
				return nil, false
			}
		}
		cols = append(cols, lifted)
	}
	return cols, true
}

// absorbed is whether C certainly flattened the subquery into outer (flat,
// with its body), or certainly did not (kept). Neither where that cannot be
// told, as for an outer join's side (outerSide) and a compound body.
func (l *cFlatLift) absorbed() (flat, kept bool, body *SelectStmt) {
	o, i := l.outer, l.i
	if i >= len(o.From) || len(o.Compound) != 0 {
		return false, false, nil
	}
	it := o.From[i]
	if it.Subquery != l.item.Subquery || it.Table != l.item.Table || it.Schema != l.item.Schema || it.Alias != l.item.Alias {
		return false, false, nil
	}
	if it.Join == JoinLeft || it.Join == JoinRight || it.Join == JoinFull || cItemIsLTORJ(o.From, i) {
		l.outerSide = true
		return false, false, nil
	}
	entries, ok := l.pager.cEntries(o.From)
	if !ok || len(entries) != len(o.From) || entries[i].orig != i || entries[i].sub == nil {
		return false, false, nil
	}
	parent := *o
	parent.soleSelect = l.sole
	var deep cFlatDeep
	post, ok := l.pager.cPostFlattenDeep(&parent, entries, &deep)
	if !ok {
		return false, false, nil
	}
	below := false
	for _, e := range post {
		if e.orig == i && e.sub != nil {
			return false, true, nil
		}
		below = below || e.orig < 0 && !e.group && e.root == i && e.sub != nil
	}
	if below {
		return false, false, nil
	}
	body = entries[i].sub
	if len(body.Compound) != 0 {
		return false, false, nil
	}
	return true, false, body
}

// aggScopesInPlace is whether an aggregate query reads its FROM clause where
// it stands: tables, and subqueries C certainly flattened. A column of it is
// then, to a window query nested in it, an expression over TK_AGG_COLUMN
// nodes.
func aggScopesInPlace(owner *aggPlan) bool {
	if owner == nil {
		return false
	}
	for k := range owner.scopes {
		ts := &owner.scopes[k]
		if ts.lift == nil {
			if ts.noRowid {
				return false
			}
			continue
		}
		if flat, _, _ := ts.lift.absorbed(); !flat || ts.coalesceFallback != nil {
			return false
		}
	}
	return true
}

// inPlace is whether a window query nested in outer evaluates column j where
// it stands: one holding a subquery, in a subquery C flattened, is that
// expression by then, and no column to lift. C lifts an unflattened
// subquery's like any other column. known is false where which it is cannot
// be told.
func (l *cFlatLift) inPlace(j int) (raw, known bool) {
	if l == nil {
		return false, true
	}
	l.real(j)
	switch {
	case l.kept || l.outerSide:
		return false, true
	case l.flat:
		return j >= 0 && j < len(l.cols) && !l.cols[j], true
	}
	body, _, _, ok := l.pager.cSubqueryBody(l.item)
	if !ok || body == nil {
		return false, false
	}
	arms := []*SelectStmt{body}
	for _, a := range body.Compound {
		arms = append(arms, a.Stmt)
	}
	for _, a := range arms {
		for _, sc := range a.Columns {
			if !sc.Star && exprContainsSubquery(sc.Expr) {
				return false, false
			}
		}
	}
	return false, true
}

// scopeColumnFlatLifted is cFlatLift.real for flat column idx of tables.
func scopeColumnFlatLifted(tables []tableScope, idx int) bool {
	for k := range tables {
		ts := &tables[k]
		if idx >= ts.offset && idx < ts.offset+len(ts.cols) {
			return ts.coalesceFallback == nil && ts.lift.real(idx-ts.offset)
		}
	}
	return false
}

// scopeColumnKeptLifted is whether flat column idx of tables is a column of a
// subquery C lifts whole whether or not it flattened it: one it certainly kept,
// a TK_COLUMN, or an outer join's side, a TK_IF_NULL_ROW node where flattened.
func scopeColumnKeptLifted(tables []tableScope, idx int) bool {
	for k := range tables {
		ts := &tables[k]
		if idx >= ts.offset && idx < ts.offset+len(ts.cols) {
			return ts.coalesceFallback == nil && ts.lift.wholeLifted(idx-ts.offset)
		}
	}
	return false
}

func (l *cFlatLift) wholeLifted(j int) bool {
	if l == nil {
		return false
	}
	l.real(j)
	return l.kept || l.outerSide
}

// windowRawSorted is, for each window class but the innermost, whether its
// rows reach it in the order the innermost sub-select sorted them:
// sqlite3WindowRewrite drops a sub-select's ORDER BY, the window above's
// PARTITION BY and ORDER BY, when its own window's begins with the same terms
// (window.c:1004-1014), and so on down. A comparison that is not known counts
// as the same. runs[c] is that class c's own sort is certainly dropped: the
// window then takes its partitions and peers from the rows as they arrive,
// telling them apart by its keys as it computes them.
func windowRawSorted(plan *windowPlan, heads []*windowCall) (sorted, runs []bool) {
	n := len(heads)
	keys := func(s *WindowSpec) []OrderTerm {
		if s == nil {
			return nil
		}
		var out []OrderTerm
		for _, e := range s.PartitionBy {
			out = append(out, OrderTerm{Expr: e})
		}
		return append(out, s.OrderBy...)
	}
	sorted, runs = make([]bool, n), make([]bool, n)
	for c := n - 2; c >= 0; c-- {
		a, b := keys(heads[c].spec), keys(heads[c+1].spec)
		elided := len(a) != 0 && len(a) <= len(b)
		certain := elided
		for i := 0; elided && i < len(a); i++ {
			same, known := windowExprSameC(a[i].Expr, b[i].Expr, plan.scopes)
			elided = a[i].Desc == b[i].Desc && a[i].NullsFirst() == b[i].NullsFirst() && (same || !known)
			certain = certain && elided && known
		}
		sorted[c] = elided && (c+1 == n-1 || sorted[c+1])
		runs[c] = certain
	}
	return sorted, runs
}

// windowOperandShape is what an operand reads: cols, the scanned columns it
// names outside a subquery, and bare, the one it is and nothing more (-1
// otherwise). any: it may read any scanned column (a subquery names its own,
// or the shape is not walked). outer: it may name an enclosing query's column
// outside a subquery. held: it holds an aggregate query's result.
type windowOperandShape struct {
	cols             []int
	bare             int
	any, outer, held bool
	// heldOpen: what it holds is an aggregate function's value, or a column
	// of this query's own groups or of an enclosing query not known to read
	// its FROM clause in place (aggScopesInPlace).
	heldOpen bool
}

func windowOperandShapeOf(e Expr, plan *windowPlan) windowOperandShape {
	sh := windowOperandShape{bare: -1}
	ctx := &evalCtx{tables: plan.scopes}
	for _, s := range plan.scopes {
		// A RIGHT/FULL JOIN's merged column reads its owners too.
		sh.any = sh.any || s.coalesceFallback != nil
	}
	column := func(ce ColumnExpr) int {
		if ce.UsingRepr || ce.UsingPinned || ce.Schema != "" {
			sh.any = true
			return -1
		}
		found, idx, col, rowidTab, err := resolveColumnEx(ctx, ce)
		switch {
		case err != nil || found != ctx:
			if ce.FallbackLiteral == nil {
				sh.outer = true
			}
		case rowidTab >= 0:
		case col == nil || idx < 0 || idx >= plan.nCols:
			sh.any = true
		default:
			sh.cols = append(sh.cols, idx)
			return idx
		}
		return -1
	}
	if ce, isCol := e.(ColumnExpr); isCol {
		sh.bare = column(ce)
		return sh
	}
	var walk func(Expr)
	walk = func(e Expr) {
		switch x := e.(type) {
		case nil, LiteralExpr, ParamExpr:
		case ColumnExpr:
			column(x)
		case groupAggExpr:
			sh.held, sh.heldOpen = true, true
		case groupKeyExpr:
			sh.held, sh.heldOpen = true, sh.heldOpen || !aggScopesInPlace(x.owner)
		case groupBareColExpr:
			sh.held, sh.heldOpen = true, sh.heldOpen || !aggScopesInPlace(x.owner)
		case UnaryExpr, BinaryExpr, IsNullExpr, CollateExpr, CastExpr, BetweenExpr, LikeExpr, GlobExpr, CaseExpr, FuncExpr, RowExpr:
			wherePlanWalkChildren(e, walk)
		case InExpr:
			sh.any = sh.any || x.Sub != nil
			wherePlanWalkChildren(e, walk)
		default:
			sh.any = true
		}
	}
	walk(e)
	return sh
}

// windowSourceReads is how C's innermost window sub-select reads one FROM
// item's columns: a REAL column (real), and any other. flat: C flattened the
// item into the sub-select.
type windowSourceReads struct {
	real, other uint8
	flat        bool
	// orderBelow: the ORDER BY it brought along is a subquery's or view's
	// of its own FROM clause.
	orderBelow bool
}

func (r windowSourceReads) of(real bool) uint8 {
	if real {
		return r.real
	}
	return r.other
}

// windowInnerReads is windowSourceReads for each of srcs that is a subquery,
// spec being the innermost window's (known false when it is not known).
//
// The sub-select sqlite3WindowRewrite builds keeps the statement's FROM,
// WHERE, GROUP BY and HAVING, takes the window's PARTITION BY and ORDER BY as
// its ORDER BY, and carries SF_OrderByReqd (window.c:1004-1005, :1068-1084).
// sqlite3Select then codes each subquery of its FROM one of three ways:
//
//   - flattened into the sub-select: its result expressions are evaluated in
//     place, so a column is whatever its expression yields;
//   - as a co-routine: its registers are copied (translateColumnToCopy,
//     where.c), and the OP_RealAffinity sqlite3ColumnDefault coded after a
//     REAL column's read stays, so that one is a REAL and any other is as the
//     subquery yields it. Beside another FROM item an automatic index may
//     stand between, whose record this does not place;
//   - materialized: every column comes back out of a record.
func windowInnerReads(c *compiler, stmt *SelectStmt, srcs []joinSource, spec *WindowSpec, known bool) []windowSourceReads {
	p := c.pager
	out := make([]windowSourceReads, len(srcs))
	for i := range out {
		out[i] = windowSourceReads{real: winInnerUnknown, other: winInnerUnknown}
	}
	if stmt != nil && stmt.winOverGroups {
		// The aggregate query is that sub-select: nothing stands between.
		for i := range out {
			out[i] = windowSourceReads{real: winInnerRaw, other: winInnerRaw}
		}
		return out
	}
	if p == nil || stmt == nil || !known || len(stmt.From) != len(srcs) {
		return out
	}
	entries, ok := p.cEntries(cReducedFrom(srcs, stmt))
	if !ok || len(entries) != len(srcs) {
		return out
	}
	parent := *stmt
	parent.Columns, parent.Windows = nil, nil
	parent.Distinct = false
	parent.Limit, parent.LimitParam, parent.Offset, parent.OffsetParam = nil, nil, nil, nil
	parent.OrderBy = nil
	parent.winSubSelect = true
	if spec != nil {
		for _, e := range spec.PartitionBy {
			parent.OrderBy = append(parent.OrderBy, OrderTerm{Expr: e})
		}
		parent.OrderBy = append(parent.OrderBy, spec.OrderBy...)
	}
	if p.windowCompoundFlat(&parent, entries) {
		out[0] = windowSourceReads{real: winInnerRaw, other: winInnerRaw}
		return out
	}
	var auto []bool
	planned := false
	var deep cFlatDeep
	post, ok := p.cPostFlattenDeep(&parent, entries, &deep)
	if !ok {
		return out
	}
	parent.From = cEntryItems(post)
	for i := range out {
		if entries[i].orig != i || entries[i].sub == nil {
			continue
		}
		at, below := -1, false
		for k, e := range post {
			if e.orig == i && e.sub != nil {
				at = k
			}
			below = below || e.orig < 0 && e.root == i && e.sub != nil
		}
		if below {
			// Flattened down to one subquery C keeps: the sub-select reads
			// that co-routine's registers, a REAL column of it as a REAL.
			// An ORDER BY of that subquery's with no LIMIT is one the
			// body around it, compiled on its own, omits (tag-select-0230),
			// and the sub-select keeps (SF_OrderByReqd): not followed. Nor
			// is a sorter of a body between them, which the operands are
			// evaluated ahead of, known to have been deferred.
			out[i].orderBelow = deep.ordered[i]
			kept := post[0].sub
			if len(post) != 1 || kept == nil || post[0].root != i ||
				len(kept.OrderBy) != 0 && kept.Limit == nil && kept.LimitParam == nil ||
				!cBareColumns(p, entries[i].sub, kept, srcs[i].tbl) {
				continue
			}
			if co, certain := p.cCoroutineVerdict(&parent, parent.From, 0, nil); co && certain {
				out[i] = windowSourceReads{real: winInnerBuffered, other: winInnerRaw, flat: true, orderBelow: deep.ordered[i]}
			}
			continue
		}
		if at < 0 {
			out[i] = windowSourceReads{real: winInnerRaw, other: winInnerRaw, flat: true, orderBelow: deep.ordered[i]}
			continue
		}
		out[i].real = winInnerBuffered
		switch coroutine, certain := p.cCoroutineVerdict(&parent, parent.From, at, nil); {
		case !certain:
		case !coroutine:
			out[i].other = winInnerBuffered
		case len(post) == 1, len(post) == 2 && at == 0 && post[1].it.Join == JoinLeft:
			// Alone, or the outer loop of a LEFT JOIN: nothing drives an
			// automatic index.
			out[i].other = winInnerRaw
		default:
			// Beside another FROM item the plan of the sub-select says
			// whether an automatic index stands between.
			if auto == nil && !planned {
				auto, planned = windowSubSelectAuto(c, stmt, &parent, entries, post, srcs), true
			}
			switch {
			case auto == nil:
			case auto[i]:
				out[i].other = winInnerBuffered
			default:
				out[i].other = winInnerRaw
			}
		}
	}
	return out
}

// windowSubSelectAuto is, for each FROM item of a window query whose
// sub-select C flattens nothing into, whether C's plan of that sub-select
// (parent's FROM and ORDER BY) reads it through an automatic index; nil where
// the plan is not followed. The sub-select names every column the statement's
// select list does (selectWindowRewriteExprCb), so it is planned over that
// list; one whose result set may be long enough to weigh on a sort's cost as
// that list does not (whereSortingCost counts its columns by thirties) is not
// followed. The statement's own ORDER BY adds the columns it names, so under
// one only the plan the sources took, made over the sub-select itself
// (windowFollowSubqueryPlan), answers.
func windowSubSelectAuto(c *compiler, stmt, parent *SelectStmt, entries, post []cFromEntry, srcs []joinSource) []bool {
	if c.winSubPlan == nil || len(post) != len(entries) || len(stmt.GroupBy) != 0 || stmt.Having != nil ||
		len(stmt.Windows) != 0 || selectIsAggregateQuery(stmt) {
		return nil
	}
	n := 4*len(stmt.Columns) + len(parent.OrderBy)
	for i := range srcs {
		if srcs[i].tbl == nil {
			return nil
		}
		n += len(srcs[i].tbl.cols)
	}
	if n > 30 {
		return nil
	}
	for k, e := range post {
		if e.orig != k || e.sub != entries[k].sub {
			return nil
		}
	}
	sub := *stmt
	sub.Distinct = false
	sub.Limit, sub.LimitParam, sub.Offset, sub.OffsetParam = nil, nil, nil, nil
	sub.OrderBy = parent.OrderBy
	sub.winSubSelect = true
	auto, ok := c.winSubPlan(&sub, len(stmt.OrderBy) != 0)
	if !ok {
		return nil
	}
	return auto
}

// cBareColumns reports that every REAL column of body, whose columns tbl
// describes, names a result column of kept through each body flattened
// between them, so the read of it is the read of kept's column. kept is the
// one subquery left of body's FROM clause, however deep.
func cBareColumns(p *ReadOnlyPager, body, kept *SelectStmt, tbl *resolvedTable) bool {
	var bare func(cur *SelectStmt, depth int) ([]bool, bool)
	bare = func(cur *SelectStmt, depth int) ([]bool, bool) {
		if cur == nil || depth > 8 || len(cur.Compound) != 0 || len(cur.From) != 1 {
			return nil, false
		}
		sb, _, _, ok := p.cSubqueryBody(cur.From[0])
		if !ok {
			return nil, false
		}
		names, named := cResultNames(sb)
		if !named {
			return nil, false
		}
		below := make([]bool, len(names))
		if sb == kept {
			for k := range below {
				below[k] = true
			}
		} else if below, ok = bare(sb, depth+1); !ok || len(below) != len(names) {
			return nil, false
		}
		var cols []bool
		for _, sc := range cur.Columns {
			if sc.Star {
				if sc.StarQualifier != "" {
					return nil, false
				}
				cols = append(cols, below...)
				continue
			}
			at := -1
			if ce, isCol := sc.Expr.(ColumnExpr); isCol && ce.Schema == "" &&
				(ce.Qualifier == "" || equalFoldName(ce.Qualifier, cur.From[0].Alias)) {
				at = slices.IndexFunc(names, func(n string) bool { return equalFoldName(n, ce.Name) })
			}
			cols = append(cols, at >= 0 && below[at])
		}
		return cols, true
	}
	cols, ok := bare(body, 0)
	if !ok || tbl == nil || len(cols) != len(tbl.cols) {
		return false
	}
	for j, col := range tbl.cols {
		if col.Aff == affReal && !cols[j] {
			return false
		}
	}
	return true
}

// windowCompoundFlat is whether the one FROM item of sub, a window's
// sub-select, is a UNION ALL subquery C certainly flattens into it
// (flattenSubquery's restriction (17)). The sub-select is then the compound:
// each arm evaluates the operands over its own FROM clause, as it would the
// one arm of any other flattened subquery. Under a window with keys the arms
// are sorted by them and merged (multiSelectOrderBy), which restriction (18)
// lets through for every key but an integer (cFlattensBody).
func (p *ReadOnlyPager) windowCompoundFlat(sub *SelectStmt, entries []cFromEntry) bool {
	if len(entries) != 1 || len(sub.From) != 1 || len(p.cteExpansion) != 0 {
		return false
	}
	body := sub.From[0].Subquery
	if body == nil || len(body.Compound) == 0 || entries[0].sub != body || len(body.CTEs) != 0 ||
		body.Limit != nil || body.LimitParam != nil || body.ValuesArms != 0 {
		return false
	}
	// Every restriction that refuses is certain; what is left is (17h).
	if flat, certain := p.cFlattensBody(sub, sub.From, 0, body, nil); flat || certain {
		return false
	}
	arms := []*SelectStmt{body}
	for _, a := range body.Compound {
		arms = append(arms, a.Stmt)
	}
	// An arm reads tables once C has flattened what it flattens into it, or
	// the one subquery left, run as a co-routine: the arm's own compile
	// reads that one's registers as C does, a REAL column through
	// OP_RealAffinity. The arm C codes is a copy of the sub-select, an arm
	// like any other (SF_Compound), that carries its ORDER BY
	// (multiSelectOrderBy) and SF_OrderByReqd, which the arm compiled here
	// does not: a body with an ORDER BY, which restriction (11) then keeps,
	// is not followed, nor under that ORDER BY a compound, which (18) asks
	// about.
	var plain func(s *SelectStmt, depth int) bool
	plain = func(s *SelectStmt, depth int) bool {
		for _, it := range s.From {
			b, _, _, sq := p.cSubqueryBody(it)
			if !sq {
				continue
			}
			if b == nil || depth > 8 || len(b.OrderBy) != 0 || len(b.Compound) != 0 && len(sub.OrderBy) != 0 {
				return false
			}
			for _, ca := range b.Compound {
				if ca.Stmt == nil || !plain(ca.Stmt, depth+1) {
					return false
				}
			}
			if !plain(b, depth+1) {
				return false
			}
		}
		return true
	}
	for _, a := range arms {
		if !plain(a, 0) {
			return false
		}
		arm := *a
		arm.Compound = nil
		arm.OrderBy = sub.OrderBy
		es, ok := p.cEntries(arm.From)
		if !ok {
			return false
		}
		var deep cFlatDeep
		post, ok := p.cPostFlattenDeep(&arm, es, &deep)
		if !ok || slices.Contains(deep.ordered, true) {
			return false
		}
		for k, e := range post {
			if e.sub == nil {
				continue
			}
			if k != 0 || len(post) != 1 || len(e.sub.OrderBy) != 0 || e.cte != nil {
				return false
			}
			arm.From = cEntryItems(post)
			if co, certain := p.cCoroutineVerdict(&arm, arm.From, 0, nil); !co || !certain {
				return false
			}
		}
	}
	same, known := p.cArmsSameAffinities(arms)
	return same && known
}

// The levels a call's operands may be evaluated at.
const (
	lvInner uint8 = 1 << iota // the innermost sub-select
	lvOuter                   // any other
)

// windowLayout is the nest of sub-selects sqlite3WindowRewrite makes of a
// window query: n window classes, class 0 run by the statement itself and
// class n-1 by the sub-select that scans the FROM clause.
//
// sqlite3WindowLink links into the statement the windows that compare equal
// to its first one (sqlite3WindowCompare without the FILTER, after
// sqlite3WindowUpdate has overridden the frame of the built-in window
// functions). selectWindowRewriteExprCb moves every other window function
// into the sub-select, select list first and ORDER BY after, where the same
// happens again.
//
// An ORDER BY term that names a result column -- by ordinal, by alias, or by
// being the same expression -- is replaced by a copy of it (resolveAlias),
// whose windows are new ones that nothing links. So a copy of a class 0
// function is moved into the sub-select like any other, and computed there a
// second time. The sorter then takes the result column from its ORDER BY
// copy (SQLITE_ECEL_OMITREF, selectInnerLoop), unless the statement is
// DISTINCT or its rows go to a table: over g(k, a, b REAL AS (a)),
//
//	SELECT max(b) OVER (ORDER BY k) m, min(b) OVER () FROM g              -- 1.0 | 1
//	SELECT max(b) OVER (ORDER BY k) m, min(b) OVER () FROM g ORDER BY m   -- 1   | 1.0
//
// class[ci] is the class whose value call ci stands for. mixed[ci]: it
// stands for two, one of them the innermost. ok is false when some pair of
// windows is neither provably the same nor provably different.
type windowLayout struct {
	ok    bool
	n     int
	class []int
	mixed []bool
	heads []*windowCall
	// headIdx[k] is heads[k]'s index in the calls. copyClass[ci] is the class
	// that computes call ci a second time, for the ORDER BY term standing for
	// its result column, or -1.
	headIdx   []int
	copyClass []int
}

func (l *windowLayout) level(ci int) uint8 {
	switch {
	case !l.ok || l.mixed[ci]:
		return lvInner | lvOuter
	case l.class[ci] == l.n-1:
		return lvInner
	}
	return lvOuter
}

func windowLayoutOf(plan *windowPlan) *windowLayout {
	calls := plan.calls
	l := &windowLayout{class: make([]int, len(calls)), mixed: make([]bool, len(calls))}
	// sqlite3WalkExpr reaches a LIKE or GLOB's pattern before its left
	// operand: both are calls, like(pattern, x).
	callsIn := func(e Expr) (out []int) {
		var walk func(Expr)
		walk = func(e Expr) {
			switch x := e.(type) {
			case windowResultExpr:
				if x.idx < len(calls) {
					out = append(out, x.idx)
				}
			case LikeExpr:
				walk(x.Pattern)
				walk(x.X)
				walk(x.Escape)
			case GlobExpr:
				walk(x.Pattern)
				walk(x.X)
			default:
				wherePlanWalkChildren(e, walk)
			}
		}
		walk(e)
		return out
	}
	reached := 0
	outCalls := make([][]int, len(plan.outs))
	for i, e := range plan.outs {
		outCalls[i] = callsIn(e)
		reached += len(outCalls[i])
	}
	// alias[j] is the result column ORDER BY term j stands for, or -1.
	alias := make([]int, len(plan.orderExprs))
	ordCalls := make([][]int, len(plan.orderExprs))
	for j, e := range plan.orderExprs {
		alias[j] = -1
		if j < len(plan.orderOrdinal) {
			alias[j] = plan.orderOrdinal[j]
		}
		if alias[j] >= len(plan.outs) {
			return l
		}
		ordCalls[j] = callsIn(e)
		reached += len(ordCalls[j])
		if len(ordCalls[j]) == 0 {
			continue
		}
		for i := range plan.outs {
			if len(outCalls[i]) == 0 {
				continue
			}
			same, known := windowExprSameCalls(e, plan.outs[i], plan.scopes, calls)
			if !known || same && len(outCalls[i]) != len(ordCalls[j]) {
				return l
			}
			if same {
				alias[j] = i
			}
		}
	}
	if reached != len(calls) || reached == 0 {
		return l
	}
	var linked []int
	for i := range outCalls {
		linked = append(linked, outCalls[i]...)
	}
	for j := range ordCalls {
		if alias[j] < 0 {
			linked = append(linked, ordCalls[j]...)
		}
	}
	if len(linked) == 0 {
		return l
	}
	heads := []int{linked[0]}
	first := make([]bool, len(calls))
	for _, ci := range linked {
		same, known := true, true
		if ci != heads[0] {
			same, known = windowSameC(&calls[heads[0]], &calls[ci], plan.scopes)
		}
		if !known {
			return l
		}
		first[ci] = same
	}
	// below is what the sub-select is handed, in its result-list order.
	type moved struct {
		ci   int
		copy bool
	}
	var below []moved
	for i := range outCalls {
		for _, ci := range outCalls[i] {
			if !first[ci] {
				below = append(below, moved{ci, false})
			}
		}
	}
	copied := make([]bool, len(calls))
	// bare[ci]: a term standing for ci's result column has no calls of its
	// own, and sorts by the column's value.
	bare := make([]bool, len(calls))
	for j := range ordCalls {
		if a := alias[j]; a >= 0 {
			for _, ci := range outCalls[a] {
				bare[ci] = bare[ci] || len(ordCalls[j]) == 0
				if first[ci] && !copied[ci] {
					copied[ci] = true
					below = append(below, moved{ci, true})
				}
			}
			continue
		}
		for _, ci := range ordCalls[j] {
			if !first[ci] {
				below = append(below, moved{ci, false})
			}
		}
	}
	copyClass := make([]int, len(calls))
	for _, m := range below {
		c := 0
		for k := 1; k < len(heads) && c == 0; k++ {
			if m.copy && first[heads[k]] {
				// Two copies of class 0 functions.
				c = k
				break
			}
			same, known := windowSameC(&calls[heads[k]], &calls[m.ci], plan.scopes)
			if !known {
				return l
			}
			if same {
				c = k
			}
		}
		if c == 0 {
			c = len(heads)
			heads = append(heads, m.ci)
		}
		if m.copy {
			copyClass[m.ci] = c
		} else {
			l.class[m.ci] = c
		}
	}
	n := len(heads)
	for ci := range calls {
		if !copied[ci] {
			continue
		}
		// The result column is the copy's where the sorter omits it, and the
		// statement's own otherwise, which the copy still sorts.
		switch {
		case plan.rowsOut && !plan.distinct:
			l.class[ci] = copyClass[ci]
		case bare[ci] && copyClass[ci] == n-1:
			l.mixed[ci] = true
		}
	}
	for j := range ordCalls {
		a := alias[j]
		if a < 0 {
			continue
		}
		for t, ci := range ordCalls[j] {
			o := outCalls[a][t]
			l.class[ci], l.mixed[ci] = l.class[o], false
			if copied[o] {
				l.class[ci] = copyClass[o]
			}
		}
	}
	for _, h := range heads {
		l.heads = append(l.heads, &calls[h])
	}
	l.headIdx = heads
	l.copyClass = make([]int, len(calls))
	for ci := range calls {
		l.copyClass[ci] = -1
		if copied[ci] {
			l.copyClass[ci] = copyClass[ci]
		}
	}
	l.ok, l.n = true, n
	return l
}

// windowFrameC is a call's frame as sqlite3WindowCompare sees it. exclude is
// eExclude: 0 when no EXCLUDE is written, so "EXCLUDE NO OTHERS" differs.
type windowFrameC struct {
	mode       FrameMode
	start, end FrameBound
	exclude    int
}

func windowFrameOfC(call *windowCall) (windowFrameC, bool) {
	one := LiteralExpr{Val: Value{Typ: Int, I: 1}}
	unb, cur := FrameBound{Type: FrameUnboundedPreceding}, FrameBound{Type: FrameCurrentRow}
	unbF := FrameBound{Type: FrameUnboundedFollowing}
	fixed := func(m FrameMode, s, e FrameBound) (windowFrameC, bool) {
		return windowFrameC{mode: m, start: s, end: e}, udafs[call.name] == nil
	}
	switch call.name {
	case "row_number":
		return fixed(FrameRows, unb, cur)
	case "rank", "dense_rank":
		return fixed(FrameRange, unb, cur)
	case "percent_rank":
		return fixed(FrameGroups, cur, unbF)
	case "cume_dist":
		return fixed(FrameGroups, FrameBound{Type: FrameFollowing, Offset: one}, unbF)
	case "ntile":
		return fixed(FrameRows, cur, unbF)
	case "lead":
		return fixed(FrameRows, unb, unbF)
	case "lag":
		return fixed(FrameRows, unb, cur)
	}
	var f *WindowFrame
	if call.spec != nil {
		f = call.spec.Frame
	}
	if f == nil {
		return windowFrameC{mode: FrameRange, start: unb, end: cur}, true
	}
	fc := windowFrameC{mode: f.Mode, start: f.Start, end: f.End}
	if f.Exclude {
		fc.exclude = 1 + int(f.ExcludeKind)
	}
	return fc, true
}

// windowSameC is sqlite3WindowCompare(0, a, b, 0)==0 for two calls' windows;
// known is false when it cannot be answered.
func windowSameC(a, b *windowCall, scopes []tableScope) (same, known bool) {
	fa, oka := windowFrameOfC(a)
	fb, okb := windowFrameOfC(b)
	if !oka || !okb {
		return false, false
	}
	if fa.mode != fb.mode || fa.start.Type != fb.start.Type || fa.end.Type != fb.end.Type || fa.exclude != fb.exclude {
		return false, true
	}
	var pa, pb []Expr
	var oa, ob []OrderTerm
	if a.spec != nil {
		pa, oa = a.spec.PartitionBy, a.spec.OrderBy
	}
	if b.spec != nil {
		pb, ob = b.spec.PartitionBy, b.spec.OrderBy
	}
	if len(pa) != len(pb) || len(oa) != len(ob) {
		return false, true
	}
	var t windowSameTally
	t.add(windowExprSameC(fa.start.Offset, fb.start.Offset, scopes))
	t.add(windowExprSameC(fa.end.Offset, fb.end.Offset, scopes))
	for i := range pa {
		t.add(windowExprSameC(pa[i], pb[i], scopes))
	}
	for i := range oa {
		if oa[i].Desc != ob[i].Desc || oa[i].NullsFirst() != ob[i].NullsFirst() {
			return false, true
		}
		t.add(windowExprSameC(oa[i].Expr, ob[i].Expr, scopes))
	}
	return t.result()
}

// windowSameTally combines the comparisons of an expression's parts: one
// provably different part makes the whole different.
type windowSameTally struct{ differ, unknown bool }

func (t *windowSameTally) add(same, known bool) {
	if !known {
		t.unknown = true
	} else if !same {
		t.differ = true
	}
}

func (t *windowSameTally) result() (same, known bool) {
	if t.differ {
		return false, true
	}
	return !t.unknown, !t.unknown
}

// windowExprSameC is sqlite3ExprCompare's "identical" over the shapes it can
// answer here. Columns compare by what they resolve to, a rowid and its
// INTEGER PRIMARY KEY alike. Literals compare by value only where C compares
// one too: a NULL, a string, or an integer it holds in iValue; a REAL or a
// larger integer compares by its token (LiteralExpr.tok).
func windowExprSameC(a, b Expr, scopes []tableScope) (same, known bool) {
	return windowExprSameCalls(a, b, scopes, nil)
}

// windowExprSameCalls is windowExprSameC over trees rewriteWindowCalls has
// been through, a window function standing as its index in calls.
func windowExprSameCalls(a, b Expr, scopes []tableScope, calls []windowCall) (same, known bool) {
	var t windowSameTally
	if ra, rb := windowRootC(a), windowRootC(b); ra != "" && rb != "" && ra != rb {
		return false, true
	}
	switch x := a.(type) {
	case nil:
		return b == nil, b == nil
	case ColumnExpr:
		y, ok := b.(ColumnExpr)
		if !ok || x.FallbackLiteral != nil || y.FallbackLiteral != nil {
			return false, false
		}
		ix, okx := armColumnIdentity(scopes, x)
		iy, oky := armColumnIdentity(scopes, y)
		if !okx || !oky {
			return false, false
		}
		return ix == iy, true
	case LiteralExpr:
		y, ok := b.(LiteralExpr)
		if !ok {
			return false, false
		}
		if !valueExactEqual(x.Val, y.Val) {
			return false, true
		}
		spelled := x.tok != "" && y.tok != ""
		switch x.Val.Typ {
		case Null, Text:
			return true, true
		case Int:
			if x.Val.I >= 0 && x.Val.I <= math.MaxInt32 {
				return true, x.tok == "" && y.tok == ""
			}
			return x.tok == y.tok, spelled && x.Val.I > 0
		case Float:
			return x.tok == y.tok, spelled && x.Val.F >= 0
		}
		return false, false
	case UnaryExpr:
		y, ok := b.(UnaryExpr)
		if !ok || x.Op != y.Op {
			return false, false
		}
		return windowExprSameCalls(x.X, y.X, scopes, calls)
	case BinaryExpr:
		// Roots that differ were told apart above; "=" and "==" are one.
		y, ok := b.(BinaryExpr)
		if !ok || x.Op != y.Op && windowRootC(x) == "" {
			return false, false
		}
		t.add(windowExprSameCalls(x.L, y.L, scopes, calls))
		t.add(windowExprSameCalls(x.R, y.R, scopes, calls))
		return t.result()
	case CollateExpr:
		y, ok := b.(CollateExpr)
		if !ok || !equalFoldName(x.Name, y.Name) {
			return false, false
		}
		return windowExprSameCalls(x.X, y.X, scopes, calls)
	case IsNullExpr:
		y, ok := b.(IsNullExpr)
		if !ok || x.Not != y.Not {
			return false, false
		}
		return windowExprSameCalls(x.X, y.X, scopes, calls)
	case CastExpr:
		// The type name is a token C compares byte for byte.
		y, ok := b.(CastExpr)
		if !ok {
			return false, false
		}
		same, known := windowExprSameCalls(x.X, y.X, scopes, calls)
		if x.Type != y.Type || known && !same {
			return false, true
		}
		if x.tok == "" && !x.noTok || y.tok == "" && !y.noTok {
			return false, false
		}
		return same && x.tok == y.tok, known || x.tok != y.tok
	case BetweenExpr:
		y, ok := b.(BetweenExpr)
		if !ok || x.Not != y.Not {
			return false, false
		}
		t.add(windowExprSameCalls(x.X, y.X, scopes, calls))
		t.add(windowExprSameCalls(x.Lo, y.Lo, scopes, calls))
		t.add(windowExprSameCalls(x.Hi, y.Hi, scopes, calls))
		return t.result()
	case InExpr:
		y, ok := b.(InExpr)
		if !ok || x.Not != y.Not || x.Sub != nil || y.Sub != nil || len(x.List) != len(y.List) {
			return false, false
		}
		t.add(windowExprSameCalls(x.X, y.X, scopes, calls))
		for i := range x.List {
			t.add(windowExprSameCalls(x.List[i], y.List[i], scopes, calls))
		}
		return t.result()
	case LikeExpr:
		y, ok := b.(LikeExpr)
		if !ok || x.Not != y.Not || (x.Escape == nil) != (y.Escape == nil) {
			return false, false
		}
		t.add(windowExprSameCalls(x.X, y.X, scopes, calls))
		t.add(windowExprSameCalls(x.Pattern, y.Pattern, scopes, calls))
		if x.Escape != nil {
			t.add(windowExprSameCalls(x.Escape, y.Escape, scopes, calls))
		}
		return t.result()
	case GlobExpr:
		y, ok := b.(GlobExpr)
		if !ok || x.Not != y.Not {
			return false, false
		}
		t.add(windowExprSameCalls(x.X, y.X, scopes, calls))
		t.add(windowExprSameCalls(x.Pattern, y.Pattern, scopes, calls))
		return t.result()
	case windowResultExpr:
		// A window function equals no plain call (EP_WinFunc).
		if _, plain := b.(FuncExpr); plain {
			return false, true
		}
		y, ok := b.(windowResultExpr)
		if !ok || x.idx >= len(calls) || y.idx >= len(calls) {
			return false, false
		}
		cx, cy := &calls[x.idx], &calls[y.idx]
		if !equalFoldName(cx.name, cy.name) || cx.distinct != cy.distinct || len(cx.args) != len(cy.args) ||
			(cx.filter == nil) != (cy.filter == nil) {
			return false, true
		}
		for i := range cx.args {
			t.add(windowExprSameCalls(cx.args[i], cy.args[i], scopes, calls))
		}
		if cx.filter != nil {
			t.add(windowExprSameCalls(cx.filter, cy.filter, scopes, calls))
		}
		t.add(windowSameC(cx, cy, scopes))
		return t.result()
	case FuncExpr:
		if _, win := b.(windowResultExpr); win {
			return false, true
		}
		y, ok := b.(FuncExpr)
		if !ok || !equalFoldName(x.Name, y.Name) || x.Star != y.Star || x.Distinct != y.Distinct ||
			len(x.Args) != len(y.Args) || x.Over != nil || y.Over != nil || x.Filter != nil || y.Filter != nil ||
			len(x.orderByExprs()) != 0 || len(y.orderByExprs()) != 0 {
			return false, false
		}
		for i := range x.Args {
			t.add(windowExprSameCalls(x.Args[i], y.Args[i], scopes, calls))
		}
		return t.result()
	case CaseExpr:
		y, ok := b.(CaseExpr)
		if !ok || x.isBool != y.isBool || x.isBoolFalse != y.isBoolFalse {
			return false, false
		}
		// iif() and if() are calls to C, compared by name.
		if !equalFoldName(x.iif, y.iif) {
			return false, true
		}
		if len(x.Whens) != len(y.Whens) || (x.Base == nil) != (y.Base == nil) || (x.Else == nil) != (y.Else == nil) {
			return false, false
		}
		if x.Base != nil {
			t.add(windowExprSameCalls(x.Base, y.Base, scopes, calls))
		}
		for i := range x.Whens {
			t.add(windowExprSameCalls(x.Whens[i].When, y.Whens[i].When, scopes, calls))
			t.add(windowExprSameCalls(x.Whens[i].Then, y.Whens[i].Then, scopes, calls))
		}
		if x.Else != nil {
			t.add(windowExprSameCalls(x.Else, y.Else, scopes, calls))
		}
		return t.result()
	}
	return false, false
}

// windowRootC names the token at the root of e's tree as C's parser builds
// it, "" where that is not known. Two trees whose roots differ are never
// equal to sqlite3ExprCompare. A negated BETWEEN, IN, LIKE or GLOB is a
// TK_NOT over it; LIKE and GLOB are function calls, and so are iif() and
// if(); the parser makes a comparison of a one-element IN and a constant of
// an empty one.
func windowRootC(e Expr) string {
	not := func(n bool, s string) string {
		if n {
			return "NOT"
		}
		return s
	}
	switch x := e.(type) {
	case ColumnExpr:
		if x.FallbackLiteral == nil {
			return "COLUMN"
		}
	case UnaryExpr:
		switch x.Op {
		case "+":
			return "UPLUS"
		case "NOT":
			return "NOT"
		}
	case BinaryExpr:
		switch x.Op {
		case "+", "-", "*", "/", "%", "||", "<", "<=", ">", ">=", "&", "|", "<<", ">>", "AND", "OR":
			return x.Op
		case "=", "==":
			return "EQ"
		case "!=", "<>":
			return "NE"
		}
	case LiteralExpr:
		// A negative number is a TK_UMINUS over one.
		if v := x.Val; !(v.Typ == Int && v.I < 0) && !(v.Typ == Float && !(v.F >= 0)) {
			return "LITERAL"
		}
	case ParamExpr:
		return "VARIABLE"
	case IsNullExpr:
		if x.Not {
			return "NOTNULL"
		}
		return "ISNULL"
	case SubqueryExpr:
		return "SELECT"
	case ExistsExpr:
		return not(x.Not, "EXISTS")
	case CollateExpr:
		return "COLLATE"
	case CastExpr:
		return "CAST"
	case BetweenExpr:
		return not(x.Not, "BETWEEN")
	case InExpr:
		if len(x.List) > 1 || x.Sub != nil {
			return not(x.Not, "IN")
		}
	case LikeExpr:
		return not(x.Not, "FUNCTION")
	case GlobExpr:
		return not(x.Not, "FUNCTION")
	case FuncExpr:
		if x.Over == nil {
			return "FUNCTION"
		}
	case windowResultExpr:
		return "FUNCTION"
	case CaseExpr:
		if x.iif != "" {
			return "FUNCTION"
		}
		if !x.isBool {
			return "CASE"
		}
	}
	return ""
}
