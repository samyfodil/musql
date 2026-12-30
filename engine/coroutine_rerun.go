package engine

import (
	"cmp"
	"fmt"
	"slices"
	"sync/atomic"
	"weak"
)

// A FROM-clause subquery C codes as a co-routine is run where its loop
// begins: wherecode.c:1550 emits OP_InitCoroutine at the top of that level's
// loop, so a co-routine the planner put in an INNER loop restarts for every
// row of the loops outside it, and a body that is not deterministic is
// evaluated again each time. "WITH t AS (SELECT random() AS r FROM (SELECT 1)
// GROUP BY 1) SELECT count(DISTINCT r) FROM x, t" is 3 over three rows of x.
//
// This engine materializes a subquery once per execution. That is the same
// answer as an OUTERMOST co-routine (run once, its rows paired with every row
// inside) and as a materialization (OP_Once), so only an inner co-routine
// needs anything: its cursor runs the body again at every rewind
// (derivedSource.rerun), with the loops outside it exactly the ones C has
// there, which is why the whole plan is C's (markCoroutineReruns). Only a body
// that is not deterministic can tell the difference; every other subquery is
// left alone.

// cSubqueryBody is a FROM item's subquery as sqlite3Select sees it: an inline
// subquery, a CTE reference (cte non-nil) or a view (view true). ok is false for
// a plain table or a table-valued function.
func (p *ReadOnlyPager) cSubqueryBody(it FromItem) (body *SelectStmt, cte *cteBinding, view bool, ok bool) {
	if it.Subquery != nil {
		return it.Subquery, nil, false, true
	}
	if p == nil || it.TableFunc || it.Table == "" || it.GroupLen != 0 || len(it.NestedGroupSpan) != 0 {
		return nil, nil, false, false
	}
	if it.Schema == "" {
		if b, found := p.lookupCTE(it.Table); found && b.core != nil {
			return b.core, b, false, true
		}
	}
	pcv, found, err := p.sharedViewDefIn(fromItemScope(it), it.Table)
	if err != nil || !found || pcv == nil {
		return nil, nil, false, false
	}
	return pcv.selectStmt, nil, true, true
}

// cSelectIsAggregate is SF_Aggregate: an aggregate in the select list or the
// ORDER BY, or a GROUP BY (resolve.c sets NC_HasAgg for the whole select).
func cSelectIsAggregate(s *SelectStmt) bool {
	if selectIsAggregateQuery(s) {
		return true
	}
	for _, ot := range s.OrderBy {
		if containsAggregate(ot.Expr) {
			return true
		}
	}
	return false
}

// cHasWindow is p->pWin: a window function in the select list or ORDER BY.
func cHasWindow(s *SelectStmt) bool {
	return len(s.Windows) != 0 || selectHasWindow(s) || orderByHasWindow(s)
}

// cFlattens ports sqlite3Select's FROM-loop guards (select.c:7790-7880) and
// flattenSubquery's restrictions (select.c:4341-4440) for items[i] of parent:
// whether C's query flattener absorbs that subquery into parent. certain is
// false for a shape whose answer depends on something this does not model; the
// caller must not guess then.
func (p *ReadOnlyPager) cFlattens(parent *SelectStmt, items []FromItem, i int) (flat, certain bool) {
	sub, cte, _, ok := p.cSubqueryBody(items[i])
	if !ok || sub == nil {
		return false, true
	}
	return p.cFlattensBody(parent, items, i, sub, cte)
}

// cFlattensBody is cFlattens for items[i] whose subquery is sub (cte when it
// is a CTE reference): a parenthesized join's synthetic "SELECT * FROM ..."
// has no FromItem of its own to read it off.
func (p *ReadOnlyPager) cFlattensBody(parent *SelectStmt, items []FromItem, i int, sub *SelectStmt, cte *cteBinding) (flat, certain bool) {
	it := items[i]
	if cte != nil {
		if cte.m10d == cteM10dYes { // (28), select.c:7795
			return false, true
		}
		if cte.recursive != nil || cte.selfRef != nil { // (22)
			return false, true
		}
	}
	isAgg := cSelectIsAggregate(parent)
	arms := []*SelectStmt{sub}
	for _, a := range sub.Compound {
		if a.Stmt == nil {
			return false, false
		}
		arms = append(arms, a.Stmt)
	}
	// pSub is the RIGHTMOST arm in C: SF_Aggregate, SF_Distinct and pSrc are
	// read off it, the ORDER BY and LIMIT off the compound as a whole.
	last := arms[len(arms)-1]
	if cSelectIsAggregate(last) { // select.c:7806
		return false, true
	}
	subOrderBy := len(sub.OrderBy) != 0
	subLimit := sub.Limit != nil || sub.LimitParam != nil
	// tag-select-0230: an ORDER BY that accomplishes nothing is dropped.
	if subOrderBy && (len(parent.OrderBy) != 0 || len(items) > 1 || parent.flatOrderless) && !subLimit &&
		!r41OrderAgg(parent) && !parent.hasUpdateTarget() && !parent.winSubSelect {
		subOrderBy = false
	}
	if subOrderBy && i == 0 && !parent.winSubSelect && r41ComplexResult(parent) &&
		(len(items) == 1 || items[1].CrossKeyword || items[1].Join == JoinLeft || items[1].Join == JoinRight || items[1].Join == JoinFull) {
		return false, true
	}
	// flattenSubquery.
	if cHasWindow(parent) || cHasWindow(last) { // (25)
		return false, true
	}
	parentLimit := parent.Limit != nil || parent.LimitParam != nil
	if subLimit && parentLimit { // (13)
		return false, true
	}
	if sub.Offset != nil || sub.OffsetParam != nil { // (14)
		return false, true
	}
	// (15). The sub-select sqlite3WindowRewrite makes of an arm is a new
	// SELECT, no arm itself. A CTE is left to the callers: one kept is a
	// co-routine or a table by how many references the statement makes to
	// it, which they count as they meet them.
	if subLimit && parent.compoundArm && !parent.winSubSelect && cte == nil {
		return false, true
	}
	// (15) needs to know whether parent is an arm of a compound, which only
	// a statement the parser read says (compoundArm); it only matters with a
	// LIMIT, which (8) refuses in a join anyway. Every restriction refuses
	// alike, so it is asked only once none of the others has.
	unknown15 := subLimit && len(items) == 1 && !isAgg && !parent.winSubSelect && !parent.soleSelect
	if len(last.From) == 0 { // (7)
		return false, true
	}
	if last.Distinct { // (4)
		return false, true
	}
	if subLimit && (len(items) > 1 || isAgg) { // (8), (9)
		return false, true
	}
	if len(parent.OrderBy) != 0 && subOrderBy { // (11)
		return false, true
	}
	if isAgg && subOrderBy { // (16)
		return false, true
	}
	if subLimit && parent.Where != nil { // (19)
		return false, true
	}
	if subLimit && parent.Distinct { // (21)
		return false, true
	}
	outer := it.Join == JoinLeft || it.Join == JoinRight || it.Join == JoinFull || cItemIsLTORJ(items, i)
	if outer {
		if len(last.From) > 1 || parent.Distinct || it.Join == JoinRight || it.Join == JoinFull { // (3a), (3d), (26)
			return false, true
		}
	}
	if i > 0 && cFromHasRightJoin(last.From) { // (27a)
		return false, true
	}
	if len(arms) > 1 {
		if len(sub.OrderBy) != 0 { // (20)
			return false, true
		}
		if isAgg || parent.Distinct || outer { // (17d1), (17d2), (17f)
			return false, true
		}
		for k, a := range arms {
			if a.Distinct || cSelectIsAggregate(a) { // (17b)
				return false, true
			}
			if k > 0 && sub.Compound[k-1].Op != "UNION ALL" { // (17a)
				return false, true
			}
			if len(a.From) == 0 || cHasWindow(a) { // (17c), (17e)
				return false, true
			}
			if i > 0 && cFromHasRightJoin(a.From) { // (17g), (27b)
				return false, true
			}
		}
		if len(parent.OrderBy) != 0 { // (18)
			if parent.winSubSelect {
				// The terms are copies of a window's keys
				// (exprListAppendList). Resolving the sub-select finds each in
				// its result list, where sqlite3WindowRewrite put it, and
				// makes it that column's iOrderByCol (resolveOrderGroupBy);
				// an integer key became a NULL the list does not hold.
				for _, ot := range parent.OrderBy {
					if windowKeyIsInteger(ot.Expr) {
						return false, true
					}
				}
			} else {
				switch cOrderByAllResultCols(parent) {
				case triNo:
					return false, true
				case triUnknown:
					return false, false
				}
			}
		}
		// (23) and (17h): the affinity comparison is compoundHasDifferentAffinities.
		if p.r41CompoundNotFlattened(parent, arms) {
			return false, true
		}
		if same, known := p.cArmsSameAffinities(arms); known && !same {
			return false, true
		}
		return false, false
	}
	if unknown15 {
		return false, false
	}
	return true, true
}

// cArmsSameAffinities is restriction (17h) over a compound's arms, an
// ordinary function's call counted as the expression of no affinity it is
// (cArmAffinities). Asked only where the database can hold a MEM_IntReal,
// which is what a compound C flattens reads differently.
func (p *ReadOnlyPager) cArmsSameAffinities(arms []*SelectStmt) (same, known bool) {
	if !p.mayHoldIntReal() {
		return false, false
	}
	first := *arms[0]
	first.Compound = nil
	aff0, ok := p.cArmAffinities(&first, true)
	if !ok {
		return false, false
	}
	for _, a := range arms[1:] {
		affs, aok := p.cArmAffinities(a, true)
		if !aok || len(affs) != len(aff0) {
			return false, false
		}
		if !slices.Equal(affs, aff0) {
			return false, true
		}
	}
	return true, true
}

// hasUpdateTarget reports the UPDATE ... FROM shape, whose subqueries carry
// SF_OrderByReqd (select.c:7840's condition (3)).
func (s *SelectStmt) hasUpdateTarget() bool {
	for _, it := range s.From {
		if it.UpdateTarget {
			return true
		}
	}
	return false
}

// cItemIsLTORJ is JT_LTORJ on items[i]: some later item is a RIGHT or FULL
// join, which sqlite3SrcListShiftJoinType marks on every item to its left.
func cItemIsLTORJ(items []FromItem, i int) bool {
	for _, it := range items[i+1:] {
		if it.Join == JoinRight || it.Join == JoinFull {
			return true
		}
	}
	return false
}

func cFromHasRightJoin(items []FromItem) bool {
	for _, it := range items {
		if it.Join == JoinRight || it.Join == JoinFull {
			return true
		}
	}
	return false
}

// cSelectRowEst is p->nSelectRow once sqlite3Select has coded body, which is
// what the enclosing planner gets as the subquery item's nRowLogEst
// (select.c:8068, :8127). prog is the body's compiled program, for
// pWInfo->nRowOut; nil when there is none. seed is pParse->nQueryLoop where
// the body is coded, seedOK whether it is known. ok is false where this does
// not follow C.
func cSelectRowEst(body *SelectStmt, prog *Program, compile func(*SelectStmt) *Program, seed logEst, seedOK bool) (logEst, bool) {
	if cValuesCoroutine(body) {
		// sqlite3MultiValues coded the clause when it was parsed, so the FROM
		// loop skips it (select.c:8001) and its table keeps the estimate
		// sqlite3ExpandSubquery gave it (select.c:5905).
		return whereDefaultRowLogEst, true
	}
	if body == nil || body.ValuesArms != 0 || body.LimitParam != nil {
		// A multi-row VALUES (multiSelectValues) and a LIMIT that is not an
		// integer literal are not modelled.
		return 0, false
	}
	if len(body.Compound) == 0 {
		return cArmRowEst(body, prog, body.Limit, compile, seed, seedOK)
	}
	if len(body.Compound) == 1 && (body.Compound[0].Op != "UNION ALL" || len(body.OrderBy) != 0) {
		return cMergeRowEst(body, prog, compile, seed, seedOK)
	}
	// multiSelect's UNION ALL arm (select.c:3005-3049): the left-most select
	// takes the LIMIT (computeLimitRegisters runs there first; every later
	// arm finds iLimit set and returns at once), and each arm's estimate is
	// added onto the running total, which an integer LIMIT then caps. Every
	// other operator, or an ORDER BY, goes through multiSelectByMerge, whose
	// estimates are not modelled.
	if len(body.OrderBy) != 0 || prog == nil || prog.Compound == nil || len(prog.Compound.arms) != len(body.Compound)+1 {
		return 0, false
	}
	first := *body
	first.Compound, first.OrderBy, first.Limit, first.Offset = nil, nil, nil, nil
	total, ok := cArmRowEst(&first, prog.Compound.arms[0], body.Limit, compile, seed, seedOK)
	if !ok {
		return 0, false
	}
	for k, a := range body.Compound {
		if a.Op != "UNION ALL" || a.Stmt == nil {
			return 0, false
		}
		n, ok := cArmRowEst(a.Stmt, prog.Compound.arms[k+1], nil, compile, seed, seedOK)
		if !ok {
			return 0, false
		}
		total = logEstAdd(total, n)
		if body.Limit != nil && *body.Limit > 0 {
			if l := logEstFromInt(uint64(*body.Limit)); total > l {
				total = l
			}
		}
	}
	return total, true
}

// cValuesCoroutine reports a multi-row VALUES clause sqlite3MultiValues codes
// as a co-routine (valuesFoldCoroutine) and nothing more.
func cValuesCoroutine(body *SelectStmt) bool {
	return body != nil && body.ValuesArms != 0 && body.ValuesFold == valuesFoldCoroutine && len(body.Compound) == body.ValuesArms &&
		len(body.OrderBy) == 0 && body.Limit == nil && body.LimitParam == nil && body.Offset == nil && body.OffsetParam == nil
}

// cRecursiveRowEst is generateWithRecursiveQuery's estimate for a recursive
// CTE's body: four billion rows, unless an integer LIMIT is fewer
// (select.c:2702, computeLimitRegisters).
func cRecursiveRowEst(body *SelectStmt) (logEst, bool) {
	if body == nil || body.LimitParam != nil {
		return 0, false
	}
	est := logEst(320)
	if body.Limit != nil && *body.Limit > 0 {
		est = min(est, logEstFromInt(uint64(*body.Limit)))
	}
	return est, true
}

// cMergeRowEst is multiSelectByMerge's estimate for a two-arm compound with no
// LIMIT of its own: a UNION, EXCEPT or INTERSECT, or a UNION ALL under an
// ORDER BY. Each arm is coded under the compound's ORDER BY, then, for an
// operator other than UNION ALL, every result column it lacks in turn under
// the compound's collating sequence (select.c:2997, :3462-3476, :3490); then
// the right arm's estimate stands for an EXCEPT, the smaller one for an
// INTERSECT and the sum for a UNION or a UNION ALL (select.c:3636-3644).
func cMergeRowEst(body *SelectStmt, prog *Program, compile func(*SelectStmt) *Program, seed logEst, seedOK bool) (logEst, bool) {
	right := body.Compound[0].Stmt
	if compile == nil || prog == nil || prog.Compound == nil || right == nil ||
		body.Limit != nil || body.Offset != nil || body.OffsetParam != nil {
		return 0, false
	}
	cp := prog.Compound
	if len(body.OrderBy) != 0 && (cp.viaSubquery || len(cp.orderByIdx) != len(body.OrderBy) || len(cp.orderByColl) != len(body.OrderBy)) {
		return 0, false
	}
	colls := cp.collations
	all := body.Compound[0].Op == "UNION ALL"
	arm := func(s *SelectStmt) (logEst, bool) {
		if len(s.Columns) != len(colls) || slices.ContainsFunc(s.Columns, func(c SelectColumn) bool { return c.Star }) {
			return 0, false
		}
		a := *s
		a.Compound, a.Limit, a.Offset = nil, nil, nil
		a.OrderBy = make([]OrderTerm, 0, len(colls))
		key := func(k int, coll string) Expr {
			if coll != "" && !equalFoldName(coll, "BINARY") {
				return CollateExpr{X: a.Columns[k].Expr, Name: coll}
			}
			return LiteralExpr{Val: Value{Typ: Int, I: int64(k + 1)}}
		}
		for k, ot := range body.OrderBy {
			idx := cp.orderByIdx[k]
			if idx < 0 || idx >= len(colls) {
				return 0, false
			}
			a.OrderBy = append(a.OrderBy, OrderTerm{Expr: key(idx, cp.orderByColl[k]), Desc: ot.Desc, Nulls: ot.Nulls})
		}
		for k := range colls {
			if !all && !slices.Contains(cp.orderByIdx[:len(body.OrderBy)], k) {
				a.OrderBy = append(a.OrderBy, OrderTerm{Expr: key(k, colls[k])})
			}
		}
		return cArmRowEst(&a, compile(&a), nil, compile, seed, seedOK)
	}
	l, ok := arm(body)
	if !ok {
		return 0, false
	}
	r, ok := arm(right)
	if !ok {
		return 0, false
	}
	switch body.Compound[0].Op {
	case "UNION", "UNION ALL":
		return logEstAdd(r, l), true
	case "INTERSECT":
		return min(r, l), true
	case "EXCEPT":
		return r, true
	}
	return 0, false
}

// cPassThroughItem is body's one FROM item when body does nothing but name
// that subquery's result columns, each in its own place: flattened, it leaves
// exactly that item where body stood, with the same columns.
func cPassThroughItem(body *SelectStmt) (FromItem, bool) {
	if body == nil || len(body.Compound) != 0 || len(body.CTEs) != 0 || len(body.From) != 1 ||
		body.Where != nil || len(body.GroupBy) != 0 || body.Having != nil || len(body.OrderBy) != 0 ||
		body.Limit != nil || body.LimitParam != nil || body.Offset != nil || body.OffsetParam != nil ||
		body.Distinct || body.ValuesArms != 0 || cHasWindow(body) {
		return FromItem{}, false
	}
	it := body.From[0]
	if it.Subquery == nil || it.On != nil || len(it.Using) != 0 || it.Natural || it.GroupLen != 0 || len(it.NestedGroupSpan) != 0 {
		return FromItem{}, false
	}
	names, ok := cResultNames(it.Subquery)
	if !ok || len(names) != len(body.Columns) {
		return FromItem{}, false
	}
	for k, c := range body.Columns {
		ce, isCol := c.Expr.(ColumnExpr)
		if c.Star || !isCol || ce.Schema != "" || (ce.Qualifier != "" && !equalFoldName(ce.Qualifier, it.Alias)) ||
			!equalFoldName(ce.Name, names[k]) {
			return FromItem{}, false
		}
	}
	return it, true
}

// cResultNames is the column names of sub's result, read off its left-most
// arm: an alias, else a bare column's name. ok is false for a star, any other
// expression, or a name given twice.
func cResultNames(sub *SelectStmt) ([]string, bool) {
	seen := map[string]bool{}
	out := make([]string, 0, len(sub.Columns))
	for _, c := range sub.Columns {
		n := c.Alias
		if c.Star {
			return nil, false
		}
		if !c.HasAlias {
			ce, ok := c.Expr.(ColumnExpr)
			if !ok {
				return nil, false
			}
			n = ce.Name
		}
		if f := r33sFoldIdent(n); seen[f] {
			return nil, false
		} else {
			seen[f] = true
		}
		out = append(out, n)
	}
	return out, true
}

// cArmRowEst is one simple select's nSelectRow: 320 (tag-select-0650), lowered
// by an integer LIMIT (computeLimitRegisters, select.c:2543), then the WHERE
// loop's row estimate for a plain select (select.c:8295), 66 at most for a
// GROUP BY (select.c:8386) and 0 for an aggregate without one (select.c:8403).
// A window function moves the select into a subquery of a new outer select
// (sqlite3WindowRewrite) whose one loop scans it, so the estimate passes
// through unchanged.
//
// compile compiles a statement where body's FROM clause resolves, for the
// window case; nil when there is none.
func cArmRowEst(body *SelectStmt, prog *Program, limit *int64, compile func(*SelectStmt) *Program, seed logEst, seedOK bool) (logEst, bool) {
	if body.LimitParam != nil || len(body.Compound) != 0 || body.ValuesArms != 0 {
		return 0, false
	}
	n := logEst(320)
	if limit != nil && *limit > 0 {
		if l := logEstFromInt(uint64(*limit)); n > l {
			n = l
		}
	}
	if body.Distinct && len(body.OrderBy) != 0 {
		// The DISTINCT-to-GROUP-BY rewrite (tag-select-0500). Lists of
		// different lengths are never rewritten, nor are lists that
		// certainly differ somewhere (cDistinctOrderDiffers); lists that are
		// certainly the same make the select a GROUP BY (select.c:8386).
		// Anything between is not modelled.
		if slices.ContainsFunc(body.Columns, func(sc SelectColumn) bool { return sc.Star }) {
			return 0, false
		}
		if len(body.OrderBy) == len(body.Columns) && !cDistinctOrderDiffers(body) {
			if !cDistinctOrderSame(body) || cHasWindow(body) || cSelectIsAggregate(body) {
				return 0, false
			}
			return min(n, 66), true
		}
	}
	if cHasWindow(body) && (cSelectIsAggregate(body) || body.Distinct || len(body.OrderBy) != 0) {
		return 0, false
	}
	if cSelectIsAggregate(body) {
		if len(body.GroupBy) == 0 {
			return 0, true // select.c:8403
		}
		if n > 66 { // select.c:8386
			n = 66
		}
		return n, true
	}
	if len(body.From) == 0 {
		// wherePathSolver over no loop leaves nRowOut at the seed path's
		// MIN(nQueryLoop, 48) (where.c:5921, :6250), less 30 for DISTINCT
		// (where.c:7118); seed is pParse->nQueryLoop where the subquery is
		// coded.
		if !seedOK {
			return 0, false
		}
		r := min(seed, 48)
		if body.Distinct {
			r -= 30
		}
		if r < n {
			n = r
		}
		return n, true
	}
	if cHasWindow(body) {
		// The rewrite's inner select keeps the FROM and WHERE and sorts by
		// the window's PARTITION BY and ORDER BY; with no WHERE term every
		// loop of one table outputs its whole row count, so the order cannot
		// change the estimate, which is a plain scan's.
		if body.Where != nil || len(body.From) != 1 || body.From[0].Subquery != nil || compile == nil {
			return 0, false
		}
		prog = compile(&SelectStmt{Columns: []SelectColumn{{Expr: LiteralExpr{Val: Value{Typ: Int, I: 1}}, Text: "1"}}, From: body.From})
	}
	if (prog == nil || !prog.planNRowOK) && compile != nil && seedOK && len(body.From) == 1 &&
		body.From[0].Subquery != nil && body.From[0].On == nil && len(body.From[0].Using) == 0 {
		// One loop over a subquery: its full scan outputs the item's
		// nRowLogEst, the subquery's own estimate (where.c:4142), on the
		// seed path's MIN(nQueryLoop, 48) (where.c:5921, :6250). A term no
		// loop over a subquery can use takes one off (whereLoopOutputAdjust,
		// where.c:3086: no likelihood): an OR, or an inequality reading the
		// subquery. Any other term is not modelled.
		terms := logEst(0)
		for _, cj := range splitTopLevelAnd(body.Where) {
			be, isBin := cj.(BinaryExpr)
			if !isBin || prog == nil || prog.Correlated || body.Distinct {
				return 0, false
			}
			switch be.Op {
			case "OR":
			case "<", "<=", ">", ">=", "!=", "<>":
				reads := false
				if be.row != nil || !wherePlanWalkColumns(cj, func(ce ColumnExpr) bool {
					reads = true
					return ce.Name != "" && !equalFoldName(ce.Name, "true") && !equalFoldName(ce.Name, "false")
				}) || !reads {
					return 0, false
				}
			default:
				return 0, false
			}
			terms++
		}
		sub := body.From[0].Subquery
		est, ok := cSelectRowEst(sub, compile(sub), compile, seed, seedOK)
		if !ok {
			return 0, false
		}
		return min(n, min(seed, 48)+est-terms), true
	}
	if prog == nil || !prog.planNRowOK {
		est, ok := cSeriesScanEst(body, limit != nil, seed, seedOK)
		if !ok {
			return 0, false
		}
		return min(n, est), true
	}
	if prog.planNRow < n { // select.c:8295
		n = prog.planNRow
	}
	return n, true
}

// cDistinctOrderDiffers is whether sqlite3ExprListCompare certainly tells
// body's result list from its ORDER BY of the same length (tag-select-0500),
// so the DISTINCT stays one. A pair differs for certain where one side is a
// column and the other, once an ordinal or an alias has been replaced by the
// result expression it names (resolveOrderGroupBy), is not.
func cDistinctOrderDiffers(body *SelectStmt) bool {
	isCol := func(e Expr) (col, known bool) {
		switch x := e.(type) {
		case ColumnExpr:
			return true, !equalFoldName(x.Name, "true") && !equalFoldName(x.Name, "false")
		case CollateExpr:
			return false, false
		}
		return false, true
	}
	for i, ot := range body.OrderBy {
		term := ot.Expr
		if n, ok := orderByOrdinal(term); ok {
			if n < 1 || int(n) > len(body.Columns) {
				return false
			}
			term = body.Columns[n-1].Expr
		} else if _, isLit := term.(LiteralExpr); isLit {
			continue
		} else if ce, bare := term.(ColumnExpr); bare && ce.Qualifier == "" && ce.Schema == "" {
			if j := slices.IndexFunc(body.Columns, func(sc SelectColumn) bool { return sc.HasAlias && equalFoldName(sc.Alias, ce.Name) }); j >= 0 {
				term = body.Columns[j].Expr
			}
		}
		if exprTopDiffers(term, body.Columns[i].Expr) {
			return true
		}
		tc, tk := isCol(term)
		rc, rk := isCol(body.Columns[i].Expr)
		if tk && rk && tc != rc {
			return true
		}
		if tk && rk && tc {
			// Two columns of different names are two columns, but for the
			// names a rowid goes by.
			a, b := term.(ColumnExpr), body.Columns[i].Expr.(ColumnExpr)
			if !equalFoldName(a.Name, b.Name) && !isRowidName(r33sFoldIdent(a.Name)) && !isRowidName(r33sFoldIdent(b.Name)) {
				return true
			}
		}
	}
	return false
}

// cDistinctOrderSame is whether sqlite3ExprListCompare certainly finds body's
// result list and its ORDER BY of the same length equal (tag-select-0500):
// every term names its own result column by ordinal or alias, or resolves to
// the column that result column is. sqlite3CopySortOrder copies the DESC bit
// alone, so a term placing NULLs against its direction differs.
func cDistinctOrderSame(body *SelectStmt) bool {
	for i, ot := range body.OrderBy {
		if wherePlanSortBigNull(ot) {
			return false
		}
		res := body.Columns[i].Expr
		if exprContainsSubquery(res) {
			return false
		}
		j := -1
		if n, ok := orderByOrdinal(ot.Expr); ok {
			if n < 1 || int(n) > len(body.Columns) {
				return false
			}
			j = int(n) - 1
		} else if ce, bare := ot.Expr.(ColumnExpr); bare && ce.Qualifier == "" && ce.Schema == "" {
			j = slices.IndexFunc(body.Columns, func(sc SelectColumn) bool { return sc.HasAlias && equalFoldName(sc.Alias, ce.Name) })
		}
		if j == i {
			continue
		}
		term := ot.Expr
		if j >= 0 {
			term = body.Columns[j].Expr
		}
		a, aok := term.(ColumnExpr)
		b, bok := res.(ColumnExpr)
		if !aok || !bok || !equalFoldName(a.Name, b.Name) || !equalFoldName(a.Qualifier, b.Qualifier) || !equalFoldName(a.Schema, b.Schema) {
			return false
		}
	}
	return true
}

// exprTopDiffers is whether sqlite3ExprCompare certainly tells a from b by
// their top nodes alone: two arithmetic operators that are not the same one,
// two functions of different names, or an arithmetic operator against a
// function or a literal. Nothing the resolver puts in place of a name is a
// top node here, so it holds before and after an alias is resolved.
func exprTopDiffers(a, b Expr) bool {
	arith := func(e Expr) (string, bool) {
		be, ok := e.(BinaryExpr)
		if !ok {
			return "", false
		}
		switch be.Op {
		case "+", "-", "*", "/", "%":
			return be.Op, true
		}
		return "", false
	}
	fn := func(e Expr) (string, bool) {
		fe, ok := e.(FuncExpr)
		if !ok || fe.Over != nil {
			return "", false
		}
		return r33sFoldIdent(fe.Name), true
	}
	_, aLit := a.(LiteralExpr)
	_, bLit := b.(LiteralExpr)
	aOp, aArith := arith(a)
	bOp, bArith := arith(b)
	aName, aFn := fn(a)
	bName, bFn := fn(b)
	switch {
	case aArith && bArith:
		return aOp != bOp
	case aFn && bFn:
		return aName != bName
	}
	return aArith && (bFn || bLit) || bArith && (aFn || aLit)
}

// cSeriesScanEst is the one loop a body with no WHERE term makes over
// generate_series: the rows seriesBestIndex estimates for its plan, 1000 with
// both start and stop given, 2500 with start and a LIMIT, and a span it makes
// very expensive otherwise (series.c), on the seed path's MIN(nQueryLoop, 48)
// (where.c:5921, :6250). limited is a LIMIT on the body, which
// sqlite3WhereAddLimit offers the module when the body's ORDER BY, if any, is
// of its columns; followed only with no ORDER BY, and not for the left-most
// arm of a compound, which is offered it only without an OFFSET. Only
// constant arguments are followed: a column of another loop leaves one
// unusable where that loop is not outside it.
func cSeriesScanEst(body *SelectStmt, limited bool, seed logEst, seedOK bool) (logEst, bool) {
	if !seedOK || body.Where != nil || body.Distinct || len(body.From) != 1 {
		return 0, false
	}
	it := body.From[0]
	if !it.TableFunc || !equalFoldName(it.Table, "generate_series") || it.Schema != "" || len(it.TableFuncArgs) == 0 || len(it.TableFuncArgs) > 3 {
		return 0, false
	}
	for _, a := range it.TableFuncArgs {
		if u, ok := a.(UnaryExpr); ok && (u.Op == "-" || u.Op == "+") {
			a = u.X
		}
		switch a.(type) {
		case LiteralExpr, ParamExpr:
		default:
			return 0, false
		}
	}
	rows := uint64(2147483647)
	switch {
	case len(it.TableFuncArgs) >= 2:
		rows = 1000
	case limited:
		if body.Limit == nil || len(body.OrderBy) != 0 || len(body.GroupBy) != 0 {
			return 0, false
		}
		rows = 2500
	}
	return min(seed, 48) + logEstFromInt(rows), true
}

// cCoroutineVerdict ports fromClauseTermCanBeCoroutine (select.c:7266) for
// items[i], a subquery C does not flatten, every earlier subquery also being
// one C does not flatten (the caller's check). certain is false where the rule
// reads something this does not model.
func (p *ReadOnlyPager) cCoroutineVerdict(parent *SelectStmt, items []FromItem, i int, pushFree []bool) (coroutine, certain bool) {
	sub, cte, view, _ := p.cSubqueryBody(items[i])
	if cValuesCoroutine(sub) {
		return true, true
	}
	if cte != nil {
		if cte.m10d == cteM10dYes { // (2a)
			return false, true
		}
		if cte.uses() >= 2 && cte.m10d != cteM10dNo { // (2b)
			// A count this compile ran up past the statement's own, by
			// compiling a body again, is not C's: only a MEM_IntReal tells a
			// table from the co-routine C runs.
			return false, cte.declUse != 1 || !p.mayHoldIntReal()
		}
		switch p.cteRefPlacementIn(parent, items, i, cte) {
		case cteRefCoroutine:
			return true, true
		case cteRefMaterialized:
			return false, true
		}
		return false, false
	}
	for _, it := range items {
		if it.Join == JoinRight || it.Join == JoinFull { // (3)
			return false, true
		}
		if it.UpdateTarget { // (1c-iii)
			return false, true
		}
	}
	if view {
		// (5): a later reference to the same view is a self-join, unless a
		// push-down changed one of them (SF_PushDown), which needs a WHERE or
		// ON term to push and is not modelled.
		for _, it := range items[i+1:] {
			if cSameView(items[i], it) {
				return false, pushFree != nil && pushFree[i]
			}
		}
	}
	if i == 0 { // (1a), (1b)
		return true, true
	}
	for k := i; ; k-- {
		it := items[k]
		if it.Join == JoinLeft || it.Join == JoinRight || it.Join == JoinFull || it.CrossKeyword { // (1c-ii)
			return false, true
		}
		if k == 0 {
			break
		}
		if _, _, _, sq := p.cSubqueryBody(items[k-1]); sq { // (1c-i)
			return false, true
		}
	}
	return true, true
}

// cDefersItem reports whether C loads the rows of item i of c.flatOuter, a
// subquery or a view, only past its ORDER BY's LIMIT test: neither it nor a
// subquery ahead of it is flattened and fromClauseTermCanBeCoroutine holds
// (select.c:8063), or it is flattened into a query whose rows C defers. That
// query must be a select of its own in C, so a body inside another is asked
// only when C does not flatten that one either.
func (p *ReadOnlyPager) cDefersItem(c *compiler, i int) bool {
	if p == nil || c == nil || c.pager != p || c.groupSpanRecursion {
		return false
	}
	d := p.fromBodyDepth
	if d < 1 || len(p.cSeparate) != d {
		return false
	}
	if d >= 2 && !p.cSeparate[d-2] {
		return false
	}
	parent := c.flatOuter
	if parent == nil || i < 0 || i >= len(parent.From) {
		return false
	}
	flattens := func(k int) (flat, certain bool) {
		// A scalar or EXISTS body has its LIMIT 1 when C plans it
		// (sqlite3CodeSubselect), so (13) keeps a limited subquery apart.
		if sub, _, _, _ := p.cSubqueryBody(parent.From[k]); parent.cLimitOne && sub != nil && (sub.Limit != nil || sub.LimitParam != nil) {
			return false, true
		}
		return p.cFlattens(parent, parent.From, k)
	}
	for k := 0; k < i; k++ {
		if _, _, _, ok := p.cSubqueryBody(parent.From[k]); !ok {
			continue
		}
		if flat, certain := flattens(k); flat || !certain {
			return false
		}
	}
	flat, certain := flattens(i)
	// Not knowing whether parent is a compound's arm, (15): flattened if it
	// is not, and a co-routine if it is, so the item must defer either way.
	arm := false
	if !certain && !parent.soleSelect {
		sole := *parent
		sole.soleSelect = true
		flat, certain = p.cFlattens(&sole, sole.From, i)
		arm = flat
	}
	if !certain {
		return false
	}
	if flat {
		// The sort moves to parent with the item's tables. Subqueries it reads
		// would move there too, to be decided again in parent's FROM.
		sub, _, _, _ := p.cSubqueryBody(parent.From[i])
		if sub == nil || len(sub.OrderBy) == 0 || sub.Limit == nil && sub.LimitParam == nil || len(sub.Compound) != 0 ||
			slices.ContainsFunc(sub.From, func(it FromItem) bool { _, _, _, sq := p.cSubqueryBody(it); return sq }) {
			return false
		}
		if !(d == 1 && parent.rowsOut || parent.deferDest) || parent.Distinct {
			return false
		}
		if !arm {
			return true
		}
	} else {
		p.cSeparate[d-1] = true
	}
	co, certain := p.cCoroutineVerdict(parent, parent.From, i, nil)
	return co && certain
}

// deferredRows is body marked as one whose rows go where C defers loading a
// sorted row (deferDest), when that can matter: it sorts under a LIMIT, or a
// subquery that does may be flattened into it.
func deferredRows(body *SelectStmt) *SelectStmt {
	if body == nil || body.deferDest {
		return body
	}
	sorted := len(body.OrderBy) != 0 && (body.Limit != nil || body.LimitParam != nil)
	if !sorted && !slices.ContainsFunc(body.From, func(it FromItem) bool { return it.Subquery != nil }) {
		return body
	}
	co := *body
	co.deferDest = true
	return &co
}

// markCoroutineReruns finds the FROM items C runs as an inner-loop co-routine
// over a body that is not deterministic, and makes each re-run its body at
// every rewind under C's own loop order. It answers an error -- a decline --
// for such a body whose coding or loop order it cannot follow, rather than the
// once-per-statement answer this engine would otherwise give.
func markCoroutineReruns(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) error {
	if p == nil || c == nil || stmt == nil || len(srcs) < 2 {
		return nil
	}
	volatile, sub := false, false
	for i := range srcs {
		if srcs[i].derived == nil && (srcs[i].cteItem == nil || srcs[i].cteItem.recSelf != nil) {
			continue
		}
		if q := srcs[i].cteItem; q != nil && q.queue != nil && (q.binding == nil || p.cVolatile(q.binding.core)) {
			continue
		}
		sub = true
		if len(stmt.From) != len(srcs) {
			// A parenthesized join's members are items of their own here:
			// any of them whose body is not deterministic is one this does
			// not place.
			for _, it := range stmt.From {
				if body, _, _, ok := p.cSubqueryBody(it); ok && p.cVolatile(body) {
					volatile = true
				}
			}
			break
		}
		if body, _, _, ok := p.cSubqueryBody(stmt.From[i]); ok && p.cVolatile(body) {
			volatile = true
		}
	}
	// A window select whose reader meets an nth_value error only on reaching
	// its row (nthValueTail) needs the reader's loops to be C's too.
	anyTail := false
	for i := range srcs {
		if srcs[i].nthTail {
			anyTail = true
		}
	}
	if !sub {
		return nil
	}
	for i := range srcs {
		srcs[i].cAutoIndex = triUnknown
	}
	// A deterministic body gives C's rows however it is placed, so nothing
	// here is a decline; C's plan is still taken where it is followed, so an
	// aggregate reading the arrival order answers (cPlanDecided).
	decline := func(why string) error {
		if !volatile && !anyTail {
			return nil
		}
		return fmt.Errorf("%w: a FROM-clause subquery that is not deterministic, %s", errVDBEUnsupported, why)
	}
	if len(stmt.From) != len(srcs) {
		return decline("in a FROM clause whose items do not line up with the compiled sources")
	}
	items := cReducedFrom(srcs, stmt)
	for _, it := range items {
		if it.GroupLen != 0 || len(it.NestedGroupSpan) != 0 {
			return decline("beside a parenthesized join")
		}
	}
	pushFree := cPushDownFree(stmt, srcs)
	// Every subquery left in the FROM clause must be one C does not flatten
	// either, or C's FROM clause is not this one.
	type subq struct {
		body *SelectStmt
		cte  *cteBinding
		co   bool
		// scope is the CTE whose body this one was found in, when it is a
		// pass-through's inner item (cPassThroughItem).
		scope *cteBinding
	}
	subs := map[int]subq{}
	rerun := map[int]bool{}
	flatKept := map[int]*cteBinding{}
	flatPassed := false
	passed := map[int]bool{}
	copied := false
	for i := range srcs {
		body, cte, _, ok := p.cSubqueryBody(items[i])
		if !ok {
			if srcs[i].derived != nil || srcs[i].cteItem != nil {
				return decline("beside a subquery source this cannot place")
			}
			continue
		}
		if srcs[i].derived == nil && srcs[i].cteItem == nil {
			return decline("beside a FROM item this cannot place")
		}
		flat, certain := p.cFlattens(stmt, items, i)
		if !certain {
			return decline("beside a subquery whose flattening is not followed")
		}
		var scope *cteBinding
		passThrough := false
		for flat && !volatile && !anyTail && pushFree[i] {
			// Its ORDER BY is deleted first (tag-select-0230).
			plain := body
			if cDeletesOrderBy(stmt, body) {
				cp := *body
				cp.OrderBy = nil
				plain = &cp
			}
			if len(plain.From) == 1 && plain.From[0].Subquery == nil && scope == nil && cte == nil {
				// A view the body reads is the subquery C expanded it to.
				if ex, isView := p.r37cExpandViewRef(plain.From[0]); isView {
					cp := *plain
					cp.From = []FromItem{ex}
					plain = &cp
				}
			}
			in, ok := cPassThroughItem(plain)
			if !ok {
				break
			}
			// Flattened, a body that only names its one subquery's columns
			// leaves that subquery in its place (flattenSubquery,
			// select.c:4549-4590), which the FROM loop then looks at again.
			if !copied {
				items, copied = append([]FromItem(nil), items...), true
			}
			in.Join, in.On, in.Using, in.Natural, in.CrossKeyword = items[i].Join, items[i].On, items[i].Using, items[i].Natural, items[i].CrossKeyword
			items[i] = in
			if cte != nil {
				scope = cte
			}
			body, cte, passThrough = in.Subquery, nil, true
			if flat, certain = p.cFlattens(stmt, items, i); !certain {
				return decline("beside a subquery whose flattening is not followed")
			}
		}
		if flat {
			// substExpr copies each result expression into every reference
			// (select.c:3797); r41Flatten does that only where it can, and
			// left this one in place. That is still the same answer when
			// nothing that is not deterministic moves: see
			// cFlattenKeepsAnswer.
			if !p.cFlattenKeepsAnswer(body) {
				return decline("in a join C flattens it into")
			}
			if srcs[i].derived == nil && srcs[i].cteItem == nil {
				return decline("beside a FROM item this cannot place")
			}
			flatKept[i] = cte
			flatPassed = flatPassed || passThrough
			continue
		}
		co, certain := p.cCoroutineVerdict(stmt, items, i, pushFree)
		if !certain {
			return decline("whose co-routine placement is not followed")
		}
		if srcs[i].nthTail && !co {
			// Materialized in C, whose window code then returns every row.
			return decline("a window select C materializes, read up to an nth_value error")
		}
		subs[i] = subq{body: body, cte: cte, co: co, scope: scope}
		if passThrough {
			passed[i] = true
		}
		// An item 0 that a CROSS JOIN (or nothing) follows is the outer loop
		// whatever it costs: run once, as here.
		forcedOuter := i == 0 && (len(items) == 1 || items[1].CrossKeyword)
		if co && !forcedOuter && p.cVolatile(body) {
			rerun[i] = true
		}
	}
	// With nothing to re-run the materialization already gives C's rows, and
	// C's plan is still taken when it is followed, so the order rows arrive
	// in is C's too (cPlanDecided); where it is not, nothing is declined.
	optional := len(rerun) == 0 && !anyTail
	passedAny := len(passed) != 0
	giveUp := func(why string) error {
		if optional {
			return nil
		}
		return decline(why)
	}
	// C's FROM clause holds a flattened body's tables where this one holds
	// the subquery: its plan is that FROM clause's (windowFlatPlan).
	flatPlan := len(flatKept) != 0 && optional && !flatPassed && !passedAny && !selectHasWindow(stmt) && !orderByHasWindow(stmt)
	if len(flatKept) != 0 && !flatPlan {
		return giveUp("beside a subquery C flattens")
	}
	der := map[int]wherePlanDerivedItem{}
	for i, sq := range subs {
		var prog *Program
		scopeName, scope := items[i].Table, sq.cte
		if sq.scope != nil {
			scopeName, scope = stmt.From[i].Table, sq.scope
		}
		compile := func(s *SelectStmt) *Program {
			var prog *Program
			p.keepingCTEUses(func() {
				if scope != nil {
					defer p.enterCTEBodyScope(scopeName, scope)()
				}
				sp, err := compileSubProgram(p, s, c.outer)
				if err == nil {
					prog = sp
				}
			})
			return prog
		}
		recursive := srcs[i].cteItem != nil && srcs[i].cteItem.queue != nil
		switch {
		case passed[i]:
			prog = compile(sq.body)
		case recursive:
			prog = srcs[i].cteItem.queue
		case srcs[i].derived != nil:
			prog = srcs[i].derived
		case sq.cte != nil:
			prog = p.cteBodyProgram(c, items[i].Table, sq.cte)
		}
		estBody := sq.body
		if !passed[i] && srcs[i].derived != nil && cDeletesOrderBy(stmt, estBody) {
			// Coded without the ORDER BY tag-select-0230 deleted.
			cp := *estBody
			cp.OrderBy = nil
			estBody = &cp
		}
		var est logEst
		var eok bool
		if recursive {
			est, eok = cRecursiveRowEst(sq.body)
		} else {
			est, eok = cSelectRowEst(p.cStarExpanded(estBody), prog, compile, c.nQueryLoop, c.outer == nil || c.nQueryLoopKnown)
		}
		if sq.cte != nil && !sq.co {
			// A reference that reuses an earlier materialization keeps the
			// table's own default estimate, 200 (select.c:5752; the reuse at
			// select.c:8086 sets only pSub's). The materialization is earlier
			// when a reference before this one in the FROM clause made it;
			// one made anywhere else is not followed (nUse counts more
			// references than this FROM clause holds), unless this is the
			// statement's one place naming the CTE (cteSingleSite).
			reuse, inList := false, 0
			for k := range items {
				if osq, ok := subs[k]; ok && osq.cte == sq.cte {
					inList++
					if k < i && !osq.co {
						reuse = true
					}
				} else if k > i {
					if _, octe, _, ok := p.cSubqueryBody(items[k]); ok && octe == sq.cte {
						inList++
					}
				}
			}
			switch {
			case reuse:
				est, eok = whereDefaultRowLogEst, true
			case inList == 1 && cteSingleSite(sq.cte):
				// The first of its references C codes (cteSingleSite).
			default:
				// An earlier arm of the statement's compound may have made it.
				if fill, known := p.cteArmEarlierFill(sq.cte, inList); known {
					if fill {
						est, eok = whereDefaultRowLogEst, true
					}
				} else if inList != sq.cte.nUse {
					eok = false
				}
			}
		}
		if !eok {
			return giveUp("whose row estimate, or a neighbour's, is not followed")
		}
		subOB, sok := cSubqueryOrderBy(stmt, items, i, p.cStarExpanded(sq.body), sq.cte)
		if !sok {
			return giveUp("beside a subquery whose ORDER BY is not followed")
		}
		der[i] = wherePlanDerivedItem{nRow: est, correlated: prog != nil && prog.Correlated, subOB: subOB, coroutine: sq.co}
	}
	derUnder := func(sub *SelectStmt) (map[int]wherePlanDerivedItem, bool) {
		d := make(map[int]wherePlanDerivedItem, len(der))
		for i, item := range der {
			ob, ok := cSubqueryOrderBy(sub, items, i, p.cStarExpanded(subs[i].body), subs[i].cte)
			if !ok {
				return nil, false
			}
			item.subOB = ob
			d[i] = item
		}
		return d, true
	}
	// follow hands the executor C's plan of s, this statement or the
	// sub-select a window query's FROM clause moves into. It reports whether
	// the plan was taken.
	var install func(s *SelectStmt, order []int, keys []*autoIndexKey, auto []bool, planNRow logEst) (bool, error)
	// subAuto is which sources the sub-select's plan, once taken, reads
	// through an automatic index, and subOrder the ORDER BY it was made under.
	var subAuto []bool
	var subOrder []OrderTerm
	follow := func(s *SelectStmt, der map[int]wherePlanDerivedItem) (bool, error) {
		var auto []bool
		order, keys, planNRow, ok := wherePlanMultiTableOrderWith(p, c, srcs, s, der, &auto)
		if !ok && s.Distinct && len(s.OrderBy) != 0 && len(s.GroupBy) == 0 && !s.distinctAsGroup {
			// The plan of the GROUP BY C rewrites this DISTINCT into
			// (tag-select-0500), for its automatic indexes alone.
			cp := *s
			cp.distinctAsGroup = true
			var gAuto []bool
			if gOrder, _, _, gok := wherePlanMultiTableOrderWith(p, c, srcs, &cp, der, &gAuto); gok && len(gAuto) == len(gOrder) {
				for level, iTab := range gOrder {
					srcs[iTab].cAutoIndex = triNo
					if gAuto[level] {
						srcs[iTab].cAutoIndex = triYes
					}
				}
			}
		}
		if !ok || len(auto) != len(order) {
			return false, giveUp("in a join whose loop order is not followed")
		}
		return install(s, order, keys, auto, planNRow)
	}
	install = func(s *SelectStmt, order []int, keys []*autoIndexKey, auto []bool, planNRow logEst) (bool, error) {
		for level, iTab := range order {
			srcs[iTab].cAutoIndex = triNo
			if auto[level] {
				srcs[iTab].cAutoIndex = triYes
			}
		}
		for level, iTab := range order {
			if optional && auto[level] && (keys[level] == nil || len(keys[level].cols) == 0) {
				// The scan would keep its own order where C's automatic index
				// orders the rows by its key.
				return false, nil
			}
			if rerun[iTab] && level > 0 && !auto[level] {
				srcs[iTab].coroutineRerun = true
			}
			if srcs[iTab].nthTail && level > 0 && auto[level] {
				// An automatic index is built from every row; this one reads them
				// whole, without meeting the error at their end.
				return false, decline("a window select read through an automatic index, up to an nth_value error")
			}
		}
		// The loops outside each re-run co-routine must be C's, so the whole plan
		// is: the same hand-off markWherePlanEligibility makes. It is taken even
		// where nothing re-runs (outermost, or filled once into an automatic
		// index), since it is C's plan either way, and an aggregate reading the
		// arrival order can rely on it (cPlanDecided).
		c.planNRow, c.planNRowOK = planNRow, c.outer == nil || c.nQueryLoopKnown
		// The plan was made under outer join strength reduction; the sources
		// take it now, as markWherePlanEligibility's do.
		if slices.ContainsFunc(srcs, func(js joinSource) bool { return js.left }) {
			jts := make([]joinedTable, len(srcs))
			for i := range srcs {
				jts[i] = joinedTable{tbl: srcs[i].tbl}
			}
			wherePlanReduceOuterJoins(jts, tableScopesOf(srcs), srcs, s.Where)
		}
		noAutoIdx := !p.AutomaticIndex()
		for level, iTab := range order {
			k := keys[level]
			if k == nil {
				k = &autoIndexKey{}
			}
			k.level = level
			srcs[iTab].idxOrderKey = k
			srcs[iTab].groupsKnown, srcs[iTab].groupsSorted = true, k.groupsSorted
			srcs[iTab].groupOrderSat, srcs[iTab].groupSorter = k.groupOrderSat, k.groupSorter
			srcs[iTab].pathOrderSat = k.pathOrderSat
			srcs[iTab].pinConverts, srcs[iTab].pinConvOB, srcs[iTab].pinDistinct = k.pinConverts, k.pinConvOB, k.pinDistinct
		}
		for i, item := range der {
			if len(item.subOB) == 0 || slices.ContainsFunc(item.subOB, func(ob whereSubOB) bool { return ob.bigNull }) {
				continue
			}
			srcs[i].subOrdered, srcs[i].subDesc = true, make([]bool, len(item.subOB))
			for k, ob := range item.subOB {
				srcs[i].subDesc[k] = ob.desc
			}
		}
		for i := range srcs {
			srcs[i].wherePlanOK = true
			srcs[i].cPlanDecided = true
			srcs[i].noAutoIndex = noAutoIdx
			if srcs[i].on != nil && !srcs[i].left && !srcs[i].rightOuter {
				srcs[i].onToWhere = true
			}
		}
		return true, nil
	}
	if flatPlan {
		reordered := false
		order, keys, auto, planNRow, ok := windowFlatPlan(p, c, srcs, items, stmt, flatKept, der, -1, &reordered)
		if !ok {
			if reordered && len(stmt.OrderBy) == 0 && len(stmt.GroupBy) == 0 && !stmt.Distinct && !selectIsAggregateQuery(stmt) {
				// The rows would come out in this engine's order, not C's.
				return fmt.Errorf("%w: a subquery C flattens and reads through an automatic index over columns it does not hand out", errVDBEUnsupported)
			}
			return nil
		}
		_, err := install(stmt, order, keys, auto, planNRow)
		return err
	}
	if cHasWindow(stmt) {
		c.winSubPlan = func(sub *SelectStmt, takenOnly bool) ([]bool, bool) {
			if subAuto != nil && slices.EqualFunc(sub.OrderBy, subOrder, func(a, b OrderTerm) bool {
				return a.Desc == b.Desc && a.Nulls == b.Nulls && exprEqual(a.Expr, b.Expr)
			}) {
				return subAuto, true
			}
			if takenOnly {
				return nil, false
			}
			d, ok := derUnder(sub)
			if !ok {
				return nil, false
			}
			var auto []bool
			order, _, _, ok := wherePlanMultiTableOrderWith(p, c, srcs, sub, d, &auto)
			if !ok || len(auto) != len(order) || len(order) != len(srcs) {
				return nil, false
			}
			out := make([]bool, len(srcs))
			for level, iTab := range order {
				out[iTab] = auto[level]
			}
			return out, true
		}
		if optional {
			c.winSubFollow = func(cur []joinSource, sub *SelectStmt, moved int) bool {
				if len(cur) != len(srcs) || &cur[0] != &srcs[0] {
					return false
				}
				// Once the flattener has handed the sub-select item moved's
				// ORDER BY, the items after it meet a parent that has one.
				asked := sub
				if moved >= 0 {
					sq, isSub := subs[moved]
					if !isSub || len(sub.OrderBy) != 0 || len(sq.body.OrderBy) == 0 {
						return false
					}
					cp := *sub
					cp.OrderBy = sq.body.OrderBy
					asked = &cp
				}
				// The FROM clause is the sub-select's in C, which flattens
				// into it what the window keeps out of the statement (25).
				flatIn := map[int]*cteBinding{}
				for i, sq := range subs {
					flat, certain := i == moved, true
					if !flat {
						flat, certain = p.cFlattens(asked, items, i)
					}
					if !certain {
						return false
					}
					if flat {
						flatIn[i] = sq.cte
					}
				}
				if len(flatIn) != 0 {
					if passedAny {
						return false
					}
					kept := make(map[int]wherePlanDerivedItem, len(der))
					for i, item := range der {
						if _, flat := flatIn[i]; flat {
							continue
						}
						ob, ok := cSubqueryOrderBy(asked, items, i, p.cStarExpanded(subs[i].body), subs[i].cte)
						if !ok {
							return false
						}
						item.subOB = ob
						kept[i] = item
					}
					order, keys, auto, planNRow, ok := windowFlatPlan(p, c, srcs, items, sub, flatIn, kept, moved, &c.winSubReordered)
					if !ok {
						return false
					}
					taken, _ := install(sub, order, keys, auto, planNRow)
					return taken
				}
				d, ok := derUnder(sub)
				if !ok {
					return false
				}
				// existsToJoin rewrites the sub-select, whose loops
				// sqlite3Select codes (windowFlatOrder).
				var auto []bool
				order, keys, planNRow, ok := windowFlatOrder(p, c, srcs, sub, d, &auto)
				if !ok || len(auto) != len(order) {
					return false
				}
				taken, _ := install(sub, order, keys, auto, planNRow)
				if taken {
					subAuto, subOrder = make([]bool, len(srcs)), sub.OrderBy
					for i := range srcs {
						subAuto[i] = srcs[i].cAutoIndex == triYes
					}
				}
				return taken
			}
		}
	}
	if selectHasWindow(stmt) || orderByHasWindow(stmt) {
		// The planner is asked about the sub-select, never the statement
		// (wherePlanSortCtlForOpt).
		return giveUp("in a join whose loop order is not followed")
	}
	_, err := follow(stmt, der)
	return err
}

// windowFlatPlan is C's plan of sub, the sub-select a window query's FROM
// clause moves into, where C flattens every subquery, view and CTE of items
// into it and this engine keeps each as a source of its own. The flattener
// builds C's statement, each body's one table standing where the body stood,
// and the ported planner plans it. The plan is one this engine's sources can
// follow where each such table is read by rowid, forward: a kept body scanned
// that way hands over the same rows in the same order, whichever of them a
// term then picks. cte[i] is item i's CTE, nil for a subquery or a view.
// reordered, when given, is set where the plan is not followed because C's
// automatic index orders a probe's rows by columns the kept body does not
// hand out.
func windowFlatPlan(p *ReadOnlyPager, c *compiler, srcs []joinSource, items []FromItem, sub *SelectStmt,
	cte map[int]*cteBinding, kept map[int]wherePlanDerivedItem, moved int, reordered *bool) (order []int, keys []*autoIndexKey, auto []bool, planNRow logEst, ok bool) {
	fail := func() ([]int, []*autoIndexKey, []bool, logEst, bool) { return nil, nil, nil, 0, false }
	if len(items) != len(srcs) || p.fullColumnNames || p.shortColumnNamesOff {
		return fail()
	}
	tmp := func() *compiler {
		return &compiler{pager: p, outer: c.outer, rowOuter: c.rowOuter, nQueryLoop: c.nQueryLoop, nQueryLoopKnown: c.nQueryLoopKnown}
	}
	// Each kept body reads its table by rowid, or walks one index whole.
	walks := map[int]*autoIndexKey{}
	bodies := map[int]*SelectStmt{}
	// walkSorted is the moved body that serves its own ORDER BY by walking
	// an index: its rows tied on those terms come in that index's order,
	// where C's loop hands them over in its own.
	walkSorted := -1
	// sortedWalk is the index walked whole by walkSorted's own plan, nil for
	// another: where C's level walks that index whole too, the rows come in
	// its order on both sides.
	var sortedWalk *autoIndexKey
	// orderedWalk is the moved body run without its ORDER BY whose ORDER BY
	// walks an index whole: where C walks that index for the sub-select's,
	// the body runs with it again (restoreOrder).
	orderedWalk, restore := map[int]*autoIndexKey{}, -1
	// forward is a sub-select with an ORDER BY under reverse_unordered_selects:
	// C reverses none of its loops (where.c:7126), so the kept bodies run as
	// compiled without it (windowHandOutHidden).
	forward := len(sub.OrderBy) != 0 && p.ReverseUnorderedSelects()
	// flats[i] is kept item i as the one table body C flattens it to.
	flats := map[int]*windowFlatSource{}
	for i := range cte {
		if len(sub.From) != len(items) {
			return fail()
		}
		f, isFlat := p.windowFlatSourceOf(sub.From[i])
		if !isFlat {
			return fail()
		}
		flats[i] = &f
		body, tbl := f.body, f.tbl
		bodies[i] = body
		if body != nil && i == moved && len(body.OrderBy) != 0 {
			f.in(func() {
				if one, err := resolveJoinSources(p, tmp(), body.From); err == nil && len(one) == 1 {
					key, planned := wherePlanOneTableOrder(p, tmp(), one, body)
					switch {
					case srcs[i].orderMoved != nil:
						if planned && key != nil && wholeIndexWalk(key) && f.passes == 0 {
							orderedWalk[i] = key
						}
					case !planned || key != nil:
						walkSorted = i
						if planned && wholeIndexWalk(key) && f.passes == 0 {
							sortedWalk = key
						}
					}
				}
			})
		}
		if body != nil && (i == moved || cDeletesOrderBy(sub, body)) {
			cp := *body
			cp.OrderBy = nil
			body = &cp
		}
		if body == nil || tbl == nil || len(body.OrderBy) != 0 || body.Distinct || body.Limit != nil || body.Offset != nil {
			return fail()
		}
		followed := false
		f.in(func() {
			if forward || i == moved && srcs[i].orderMoved != nil && srcs[i].orderMoved.forward {
				// The sub-select has the ORDER BY: C reverses none of its loops.
				defer p.holdReverse()()
			}
			one, err := resolveJoinSources(p, tmp(), body.From)
			if err != nil || len(one) != 1 {
				return
			}
			key, planned := wherePlanOneTableOrder(p, tmp(), one, body)
			followed = planned && (key == nil || wholeIndexWalk(key) || reversedRowidWalk(key))
			if followed && key != nil {
				walks[i] = key
			}
		})
		if !followed {
			return fail()
		}
	}
	defer func(was bool) { p.r41Written = was }(p.r41Written)
	p.r41Written = true
	defer func(was bool) { p.r41Counting = was }(p.r41Counting)
	p.r41Counting = false
	defer func(was bool) { p.r41PlanOnly = was }(p.r41PlanOnly)
	p.r41PlanOnly = true
	flat := *sub
	flat.From = slices.Clone(items)
	for i, f := range flats {
		if f.passes == 0 {
			continue
		}
		// What C's flattener leaves in the item's place, named as it is.
		in := f.last
		if len(f.body.OrderBy) != 0 {
			sq := *f.body
			in.Subquery = &sq
		}
		in.Join, in.On, in.Using, in.Natural, in.CrossKeyword = items[i].Join, items[i].On, items[i].Using, items[i].Natural, items[i].CrossKeyword
		if name := cmp.Or(items[i].Alias, items[i].Table); name != "" {
			in.Alias = name
		}
		flat.From[i] = in
	}
	cur := p.r41UsingAsOn(&flat)
	// A USING it could not spell as an ON (a subquery with no name) would be
	// planned as a join of the table with itself, not C's.
	if !planStarsByItem(cur) || slices.ContainsFunc(cur.From, func(it FromItem) bool { return len(it.Using) != 0 || it.Natural }) {
		return fail()
	}
	for i := range items {
		if _, isSub := cte[i]; !isSub {
			continue
		}
		f, took := p.r41FlattenItem(cur, i, true)
		if !took || len(f.From) != len(items) || len(f.Compound) != 0 || f.Limit != sub.Limit ||
			i != moved && len(f.OrderBy) != len(cur.OrderBy) || i == moved && (len(cur.OrderBy) != 0 || len(f.OrderBy) == 0) {
			return fail()
		}
		cur = f
	}
	var psrcs []joinSource
	var err error
	p.keepingCTEUses(func() { psrcs, err = resolveJoinSources(p, tmp(), cur.From) })
	if err != nil || len(psrcs) != len(srcs) {
		return fail()
	}
	for i := range psrcs {
		if _, isKept := kept[i]; isKept {
			if (psrcs[i].derived == nil) != (srcs[i].derived == nil) || (psrcs[i].cteItem == nil) != (srcs[i].cteItem == nil) {
				return fail()
			}
			continue
		}
		if psrcs[i].derived != nil || psrcs[i].cteItem != nil || psrcs[i].vtabItem != nil || psrcs[i].tbl == nil {
			return fail()
		}
		if f := flats[i]; f != nil && !equalFoldName(psrcs[i].tbl.name, f.tbl.name) {
			return fail()
		}
		if _, isSub := cte[i]; !isSub && (srcs[i].tbl == nil || srcs[i].derived != nil || srcs[i].cteItem != nil ||
			!equalFoldName(psrcs[i].tbl.name, srcs[i].tbl.name) || psrcs[i].dbIdx != srcs[i].dbIdx) {
			return fail()
		}
	}
	order, keys, planNRow, ok = windowFlatOrder(p, tmp(), psrcs, cur, kept, &auto)
	if !ok || len(auto) != len(order) || len(order) != len(srcs) {
		return fail()
	}
	// hidden[i] is the columns of kept body i's table it is to hand out past
	// its own (flatKeyOnBody), those it already does first.
	hidden := map[int][]int{}
	onBody := func(iTab int, key []int) ([]int, bool) {
		h, seen := hidden[iTab]
		if !seen {
			h = slices.Clone(srcs[iTab].hiddenCols)
		}
		cols, ok := flatKeyOnBody(key, bodies[iTab], psrcs[iTab].tbl, len(srcs[iTab].tbl.cols), &h)
		hidden[iTab] = h
		return cols, ok
	}
	for level, iTab := range order {
		if _, isSub := cte[iTab]; !isSub {
			continue
		}
		// An automatic index hands over, for each row of the loops outside
		// it, the matching rows by rowid, as the kept body's scan does; its
		// record is what a MEM_IntReal would not come out of unchanged.
		plain := !slices.ContainsFunc(psrcs[iTab].tbl.cols, func(ci columnInfo) bool { return ci.readsIntRealAsReal(false) })
		if iTab == walkSorted && sortedWalk != nil && sameIndexWalk(auto[level], keys[level], sortedWalk) {
			kk := *keys[level]
			kk.cols, kk.colls, kk.desc, kk.root, kk.index = nil, nil, nil, 0, ""
			keys[level] = &kk
			srcs[iTab].cFlatPlain = plain
			continue
		}
		if iTab == walkSorted {
			if reordered != nil {
				*reordered = true
			}
			return fail()
		}
		w := walks[iTab]
		if ow := orderedWalk[iTab]; ow != nil && w == nil && sameIndexWalk(auto[level], keys[level], ow) {
			w, restore = ow, iTab
		}
		if w != nil {
			// The same index walked whole on both sides hands over the same
			// rows in the same order; the kept body's own scan sorts nothing.
			k := keys[level]
			if auto[level] && plain && k != nil && len(k.cols) <= k.autoEq+1 && reversedRowidWalk(w) {
				// whereReverseScanOrder reverses the automatic index's probe
				// too: each hands its rows over by rowid backwards, as the
				// kept body's reversed scan does.
				kk := *k
				kk.exprs, kk.cols, kk.colls, kk.desc = nil, nil, nil, nil
				keys[level] = &kk
				auto[level] = false
				srcs[iTab].cFlatPlain = plain
				continue
			}
			if !sameIndexWalk(auto[level], k, w) {
				return fail()
			}
			kk := *k
			kk.cols, kk.colls, kk.desc, kk.root, kk.index = nil, nil, nil, 0, ""
			keys[level] = &kk
			srcs[iTab].cFlatPlain = plain
			continue
		}
		if k := keys[level]; !auto[level] && k != nil && probeSeeksByRowid(k) {
			// Every column of the index before the rowid is pinned by an
			// equality, so each probe hands over its rows by rowid, as the
			// kept body's scan filtered by the same terms does.
			kk := *k
			kk.cols, kk.colls, kk.desc, kk.root, kk.index, kk.probeEq = nil, nil, nil, 0, "", 0
			keys[level] = &kk
			srcs[iTab].cFlatPlain = plain
			continue
		}
		if k := keys[level]; !auto[level] && k != nil && plain && probeThenBinary(k) {
			// Each probe pins the leading columns and hands its rows over in
			// the order of the rest, then the rowid: an automatic index over
			// the kept body, keyed on the same columns, hands them over so.
			cols, ok := onBody(iTab, k.cols)
			if !ok {
				return fail()
			}
			keys[level] = &autoIndexKey{cols: cols, colls: slices.Clone(k.colls), autoEq: k.probeEq, level: k.level,
				groupOrderSat: k.groupOrderSat, pathOrderSat: k.pathOrderSat, nOBSat: k.nOBSat, groupSorter: k.groupSorter,
				pinConverts: k.pinConverts, pinConvOB: k.pinConvOB, pinDistinct: k.pinDistinct}
			auto[level] = true
			srcs[iTab].cFlatPlain = plain
			continue
		}
		if k := keys[level]; auto[level] && !plain || k != nil && !auto[level] && (len(k.cols) != 0 || k.index != "" || k.root != 0 || k.multiOr != nil || k.scanOrder) {
			return fail()
		}
		if auto[level] && keys[level] == nil {
			return fail()
		}
		if k := keys[level]; k != nil && auto[level] {
			kk := *k
			kk.exprs = nil
			if len(k.cols) > k.autoEq+1 {
				// The index carries the table's other columns the statement
				// reads, between the columns a probe pins and the rowid
				// (constructAutomaticIndex, where.c:1086): a probe's rows come
				// in their order. The kept body's rows are sorted by the same
				// columns, where it hands each out.
				cols, ok := onBody(iTab, k.cols)
				if !ok {
					if reordered != nil {
						*reordered = true
					}
					return fail()
				}
				kk.cols = cols
				keys[level] = &kk
				srcs[iTab].cFlatPlain = plain
				continue
			}
			// The key's order is the scan's; what it says of the groups stays.
			kk.cols, kk.colls, kk.desc = nil, nil, nil
			keys[level] = &kk
		}
		auto[level] = false
		srcs[iTab].cFlatPlain = plain
	}
	for iTab := range cte {
		h, seen := hidden[iTab]
		if !seen {
			h = srcs[iTab].hiddenCols
		}
		reSource := !flats[iTab].direct && !srcs[iTab].flatSourced
		if (forward || reSource || len(h) != len(srcs[iTab].hiddenCols)) && !p.windowHandOutHidden(c, &srcs[iTab], flats[iTab], psrcs[iTab].tbl, h, forward) {
			if reordered != nil {
				*reordered = true
			}
			return fail()
		}
	}
	if restore >= 0 && len(srcs[restore].hiddenCols) != 0 {
		// The body as compiled with its ORDER BY hands out none of them: it
		// is compiled again with both.
		if !p.windowRestoreOrderHidden(c, &srcs[restore], flats[restore], bodies[restore].OrderBy, orderedWalk[restore]) {
			return fail()
		}
	} else if restore >= 0 {
		srcs[restore].restoreOrder()
	}
	return order, keys, auto, planNRow, true
}

// windowFlatOrder is wherePlanMultiTableOrderWith for cur, C's statement of a
// window query's sub-select, which existsToJoin (select.c:7326) then rewrites
// where a body C flattened brought a WHERE EXISTS: the join is planned with
// the EXISTS tables in it, and their levels dropped (wherePlanExistsOrder).
func windowFlatOrder(p *ReadOnlyPager, c *compiler, srcs []joinSource, cur *SelectStmt,
	der map[int]wherePlanDerivedItem, auto *[]bool) ([]int, []*autoIndexKey, logEst, bool) {
	ej, applies, ok := wherePlanExistsToJoin(p, c, srcs, cur)
	if !applies {
		return wherePlanMultiTableOrderWith(p, c, srcs, cur, der, auto)
	}
	if !ok {
		return nil, nil, 0, false
	}
	var byTab []bool
	keyOf, levels, nRow, ok := wherePlanExistsOrderWith(p, c, cur, ej, der, &byTab)
	if !ok || ej.distinctGroup {
		return nil, nil, 0, false
	}
	order, keys := make([]int, len(srcs)), make([]*autoIndexKey, len(srcs))
	*auto = make([]bool, len(srcs))
	for iTab, level := range levels {
		order[level], keys[level], (*auto)[level] = iTab, keyOf[iTab], byTab[iTab]
	}
	return order, keys, nRow, true
}

// sameIndexWalk is whether a level of C's plan, auto marking an automatic
// index and k its key, walks the index w walks, whole and the same way.
func sameIndexWalk(auto bool, k, w *autoIndexKey) bool {
	return !auto && k != nil && (wholeIndexWalk(k) || reversedRowidWalk(k)) && k.root == w.root && k.index == w.index && autoIndexKeysEqual(k, w)
}

// reversedRowidWalk is whether k walks the whole table by rowid backwards, as
// whereReverseScanOrder has a loop of a statement that asks no order do.
func reversedRowidWalk(k *autoIndexKey) bool {
	return k != nil && k.root == 0 && k.index == "" && slices.Equal(k.cols, []int{xnRowid}) && slices.Equal(k.desc, []bool{true}) &&
		k.multiOr == nil && k.exprs == nil && !k.scanOrder && k.rjSweep == nil && k.nEq == 0 && k.autoEq == 0
}

// flatKeyOnBody is the key of an automatic index over tbl, the one table
// body reads, as columns of body's n result columns: each key column is the
// first result column that is that column of the table, the rowid staying the
// order the body's scan hands its rows in. A column body does not hand out is
// one more it hands out past the n, listed in hidden, where hidden is given;
// false where it is not.
func flatKeyOnBody(key []int, body *SelectStmt, tbl *resolvedTable, n int, hidden *[]int) ([]int, bool) {
	if body == nil || tbl == nil {
		return nil, false
	}
	at := map[int]int{}
	pos := 0
	for _, c := range body.Columns {
		if c.Star {
			for ci, col := range tbl.cols {
				if col.Hidden {
					continue
				}
				if _, seen := at[ci]; !seen {
					at[ci] = pos
				}
				pos++
			}
			continue
		}
		if ce, isCol := c.Expr.(ColumnExpr); isCol && ce.Schema == "" {
			for ci := range tbl.cols {
				if equalFoldName(tbl.cols[ci].Name, ce.Name) {
					if _, seen := at[ci]; !seen {
						at[ci] = pos
					}
					break
				}
			}
		}
		pos++
	}
	if pos != n {
		return nil, false
	}
	out := make([]int, len(key))
	for i, c := range key {
		if c < 0 {
			out[i] = c
			continue
		}
		d, ok := at[c]
		if !ok {
			if hidden == nil {
				return nil, false
			}
			h := slices.Index(*hidden, c)
			if h < 0 {
				h = len(*hidden)
				*hidden = append(*hidden, c)
			}
			d = n + h
		}
		out[i] = d
	}
	return out, true
}

// windowHandOutHidden recompiles s, a kept subquery, view or CTE, as f, the
// one table body C flattens it to, to hand out the columns hidden of its table
// after its own, where flatKeyOnBody placed them: C reads the table
// flattened, and its automatic index carries columns the body only computes
// others from. Nothing resolved against s moves, since its scope keeps its
// columns; only the cursor's rows are wider. hidden starts with those s hands
// out already. forward compiles it with reverse_unordered_selects off, as C
// codes the table in a sub-select with an ORDER BY. false where the body with
// them would not be read by the plan it is read by without.
func (p *ReadOnlyPager) windowHandOutHidden(c *compiler, s *joinSource, f *windowFlatSource, tbl *resolvedTable, hidden []int, forward bool) bool {
	body := s.derivedBody
	if !f.direct && !s.flatSourced {
		cp := *f.body
		cp.OrderBy = nil
		body = &cp
	}
	if body == nil || s.tbl == nil || tbl == nil || len(body.From) != 1 || len(body.Compound) != 0 ||
		len(hidden) < len(s.hiddenCols) || !slices.Equal(hidden[:len(s.hiddenCols)], s.hiddenCols) {
		return false
	}
	name := body.From[0].Alias
	if name == "" {
		name = body.From[0].Table
	}
	wide := *body
	wide.Columns = slices.Clone(body.Columns)
	for _, ci := range hidden[len(s.hiddenCols):] {
		if ci < 0 || ci >= len(tbl.cols) {
			return false
		}
		wide.Columns = append(wide.Columns, SelectColumn{Expr: ColumnExpr{Qualifier: name, Name: tbl.cols[ci].Name}})
	}
	forward = forward || s.orderMoved != nil && s.orderMoved.forward
	same := false
	f.in(func() {
		if forward {
			defer p.holdReverse()()
		}
		walk := func(b *SelectStmt) (*autoIndexKey, bool) {
			tmp := &compiler{pager: p, outer: c.outer, rowOuter: c.rowOuter, nQueryLoop: c.nQueryLoop, nQueryLoopKnown: c.nQueryLoopKnown}
			one, err := resolveJoinSources(p, tmp, b.From)
			if err != nil || len(one) != 1 {
				return nil, false
			}
			key, planned := wherePlanOneTableOrder(p, tmp, one, b)
			return key, planned
		}
		was, ok := walk(body)
		if !ok {
			return
		}
		now, ok := walk(&wide)
		same = ok && (was == nil) == (now == nil) && (was == nil || was.root == now.root && was.index == now.index && autoIndexKeysEqual(was, now))
	})
	if !same {
		return false
	}
	prog, err := p.windowFlatCompile(c, f, &wide, forward)
	if err != nil || len(prog.ColNames) != len(s.tbl.cols)+len(hidden) || s.derived != nil && prog.Correlated != s.derived.Correlated ||
		s.derived == nil && prog.Correlated {
		return false
	}
	if !s.flatSourced && !f.direct {
		f.in(func() {
			s.derivedOrderProvable, s.derivedOrderNeedsOuterSafety = p.derivedSubqueryScanOrderProvable(c, &wide)
			s.derivedOrderAlone = p.derivedOrderAlone(c, &wide)
		})
	}
	s.derived, s.derivedBody, s.hiddenCols, s.flatSourced = prog, &wide, hidden, !f.direct
	return true
}

// planStarsByItem spells a bare "*" over several FROM items as one star per
// item, which the flattener can then replace for the item it takes. A
// subquery with no name is given one nothing else can spell. The statement is
// planned only, never run: it reads the same columns of the same items. It
// reports false where the stars are not those columns, under USING or
// NATURAL, or where two items share a name.
func planStarsByItem(s *SelectStmt) bool {
	if len(s.From) < 2 || !slices.ContainsFunc(s.Columns, func(c SelectColumn) bool { return c.Star && c.StarQualifier == "" }) {
		return true
	}
	from := slices.Clone(s.From)
	seen := map[string]bool{}
	stars := make([]SelectColumn, len(from))
	for i := range from {
		it := &from[i]
		if len(it.Using) != 0 || it.Natural || it.GroupLen != 0 || len(it.NestedGroupSpan) != 0 {
			return false
		}
		name := it.Alias
		if name == "" {
			name = it.Table
		}
		if name == "" {
			if it.Subquery == nil {
				return false
			}
			name = fmt.Sprintf("\x00%d", i)
			it.Alias = name
		}
		l := r33sFoldIdent(name)
		if seen[l] {
			return false
		}
		seen[l] = true
		stars[i] = SelectColumn{Star: true, StarQualifier: name}
	}
	var cols []SelectColumn
	for _, c := range s.Columns {
		if c.Star && c.StarQualifier == "" {
			cols = append(cols, stars...)
			continue
		}
		cols = append(cols, c)
	}
	s.From, s.Columns = from, cols
	return true
}

// probeSeeksByRowid reports a join level's key that is a real index whose
// columns before the rowid each probe pins by equality: the rows of a probe
// come by rowid, forward.
func probeSeeksByRowid(k *autoIndexKey) bool {
	n := len(k.cols)
	return k.index != "" && n > 1 && k.probeEq >= n-1 && k.cols[n-1] == xnRowid && (len(k.desc) != n || !k.desc[n-1]) &&
		k.multiOr == nil && k.exprs == nil && !k.scanOrder && k.rjSweep == nil && k.autoEq == 0
}

// probeThenBinary reports a real index each probe of which pins its leading
// columns by equality, the rest ascending under BINARY and ending in the
// rowid, as an automatic index's are.
func probeThenBinary(k *autoIndexKey) bool {
	n := len(k.cols)
	if k.index == "" || k.probeEq < 1 || k.probeEq >= n-1 || k.cols[n-1] != xnRowid || len(k.colls) != n ||
		k.multiOr != nil || k.exprs != nil || k.scanOrder || k.rjSweep != nil || k.autoEq != 0 {
		return false
	}
	for j := k.probeEq; j < n; j++ {
		if k.cols[j] < 0 && j != n-1 || j < len(k.desc) && k.desc[j] || k.colls[j] != "" && !equalFoldName(k.colls[j], "BINARY") {
			return false
		}
	}
	return true
}

// wholeIndexWalk reports a key that is one real index read from end to end:
// no equality pins a leading column, so no row is visited out of the index's
// own order.
func wholeIndexWalk(k *autoIndexKey) bool {
	return (k.root != 0 || k.index != "") && len(k.cols) != 0 && k.multiOr == nil && k.exprs == nil &&
		!k.scanOrder && k.rjSweep == nil && k.nEq == 0 && k.autoEq == 0
}

// cteBodyProgram compiles a CTE's body, in the scope it was defined in, for
// its row estimate only: a reference's rows are produced at run time
// (runCTEOnce), so nothing else compiles it here. nil when it does not
// compile. The program is kept for the next ask under the same outer
// compiler: a body compiled for every reference, inside bodies themselves
// compiled for every reference of theirs, cost compiles by the power of the
// nesting.
func (p *ReadOnlyPager) cteBodyProgram(c *compiler, name string, b *cteBinding) *Program {
	for _, seen := range p.cteExpansion {
		if seen.b == b {
			return nil
		}
	}
	outer := weak.Make(c.outer)
	if e := b.est.Load(); e != nil && e.outer == outer && !(cteEstFromProbeOffForTest && e.prog == b.probe.Load()) {
		if e.prog == b.probe.Load() {
			cteEstFromProbe.Add(1)
		}
		return e.prog
	}
	var prog *Program
	p.keepingCTEUses(func() {
		defer p.enterCTEBodyScope(name, b)()
		sp, err := compileSubProgram(p, b.core, c.outer)
		if err == nil {
			prog = sp
		}
	})
	b.est.Store(&cteEstimate{outer, prog})
	return prog
}

// cteEstFromProbeOffForTest has cteBodyProgram compile a body the
// correlation probe already compiled, and cteEstFromProbe counts the
// estimates taken from the probe's program, for tests.
var (
	cteEstFromProbeOffForTest bool
	cteEstFromProbe           atomic.Int64
)

// keepingCTEUses runs fn, a compile made only to read an estimate off, and
// then puts back every in-scope CTE's reference count (cteBinding.nUse):
// resolveCTESource counts each FROM item it resolves, and a reference this
// compile resolved is not one the statement holds.
func (p *ReadOnlyPager) keepingCTEUses(fn func()) {
	saved := map[*cteBinding]int{}
	for _, frame := range p.cteScopes {
		for _, b := range frame {
			if b != nil {
				saved[b] = b.nUse
			}
		}
	}
	defer func() {
		for b, n := range saved {
			b.nUse = n
		}
	}()
	fn()
}

// cOrderByAllResultCols is flattenSubquery's restriction (18) test: every
// ORDER BY term of parent has iOrderByCol set, which resolveOrderGroupBy does
// for an ordinal, a result alias, and a term sqlite3ExprCompare finds equal to
// a result expression (resolve.c:1815-1860).
func cOrderByAllResultCols(parent *SelectStmt) tri {
	for _, ot := range parent.OrderBy {
		e := ot.Expr
		if _, ok := orderByOrdinal(whereSkipCollate(e)); ok {
			continue
		}
		matched, maybe := false, false
		if ce, ok := e.(ColumnExpr); ok && ce.Qualifier == "" {
			for _, c := range parent.Columns {
				if !c.Star && c.HasAlias && equalFoldName(c.Alias, ce.Name) {
					matched = true
				}
			}
		}
		for _, c := range parent.Columns {
			if c.Star {
				maybe = true
				continue
			}
			if exprEqual(e, c.Expr) {
				matched = true
			} else if exprEqualIgnoringQualifier(e, c.Expr) {
				maybe = true
			}
		}
		if matched {
			continue
		}
		if maybe {
			return triUnknown
		}
		return triNo
	}
	return triYes
}

// cStarExpanded is body with a lone "*" over its one FROM item spelled as
// that item's columns, as selectExpander leaves it before the ORDER BY is
// resolved: a term naming one of them then matches its result column
// (resolveOrderByTermToExprList). body itself where the columns are not
// known, or the item is a subquery or a CTE, whose names this scope may not
// resolve as the body did.
func (p *ReadOnlyPager) cStarExpanded(body *SelectStmt) *SelectStmt {
	if body == nil || len(body.OrderBy) == 0 || len(body.Compound) != 0 || len(body.From) != 1 ||
		len(body.Columns) != 1 || !body.Columns[0].Star || body.Columns[0].StarQualifier != "" {
		return body
	}
	it := body.From[0]
	if it.Subquery != nil || it.TableFunc || it.Schema == "" && p.cteVisible(it.Table) {
		return body
	}
	_, names, ok := p.r41ItemNames(it)
	if !ok {
		return body
	}
	seen := map[string]bool{}
	cols := make([]SelectColumn, len(names))
	for k, n := range names {
		if f := r33sFoldIdent(n); seen[f] {
			return body
		} else {
			seen[f] = true
		}
		cols[k] = SelectColumn{Expr: ColumnExpr{Name: n}}
	}
	cp := *body
	cp.Columns = cols
	return &cp
}

func (p *ReadOnlyPager) cteVisible(name string) bool {
	_, ok := p.lookupCTE(name)
	return ok
}

// cSubqueryOrderBy is the ORDER BY a subquery's loop carries into the
// enclosing plan (where.c:4180): the body's own, unless tag-select-0230
// deleted it (select.c:7811-7848: not an aggregate, not a MATERIALIZED CTE, no
// LIMIT, and the parent orders or joins and is no window's sub-select). Each
// term's iOrderByCol is the result column resolveOrderGroupBy matched it to.
// ok is false for a term whose match is not followed. A recursive CTE's ORDER
// BY orders its queue, not its output, and carries none (where.c:4179).
func cSubqueryOrderBy(parent *SelectStmt, items []FromItem, i int, body *SelectStmt, cte *cteBinding) ([]whereSubOB, bool) {
	if cte != nil && cte.recursive != nil {
		return nil, true
	}
	if body != nil && len(body.OrderBy) == 0 && len(body.Compound) != 0 && body.Compound[len(body.Compound)-1].Op != "UNION ALL" {
		// The ORDER BY multiSelect invents for multiSelectByMerge stays on the
		// compound (select.c:2997, :3462-3476): every result column, ascending.
		out := make([]whereSubOB, len(body.Columns))
		for k := range out {
			out[k] = whereSubOB{col: k}
		}
		return out, true
	}
	if body == nil || len(body.OrderBy) == 0 {
		return nil, true
	}
	m10d := cte != nil && cte.m10d == cteM10dYes
	if len(body.Compound) != 0 {
		if !m10d && len(items) == len(parent.From) && cDeletesOrderBy(parent, body) {
			cp := *body
			cp.OrderBy = nil
			return cSubqueryOrderBy(parent, items, i, &cp, cte)
		}
		if !m10d && len(items) != len(parent.From) {
			return nil, false
		}
	} else if !m10d && !cSelectIsAggregate(body) && (len(parent.OrderBy) != 0 || len(items) > 1 || parent.flatOrderless) &&
		body.Limit == nil && body.LimitParam == nil && !r41OrderAgg(parent) && !parent.hasUpdateTarget() &&
		!parent.winSubSelect {
		return nil, true
	}
	out := make([]whereSubOB, len(body.OrderBy))
	for k, ot := range body.OrderBy {
		col := -1
		e := ot.Expr
		if _, isColl := e.(CollateExpr); isColl {
			return nil, false
		}
		if n, ok := orderByOrdinal(e); ok {
			if n < 1 || int(n) > len(body.Columns) {
				return nil, false
			}
			col = int(n) - 1
		} else {
			for j, c := range body.Columns {
				if c.Star {
					return nil, false
				}
				if ce, ok := e.(ColumnExpr); ok && ce.Qualifier == "" && c.HasAlias && equalFoldName(c.Alias, ce.Name) {
					col = j
					break
				}
				if exprEqual(e, c.Expr) {
					col = j
					break
				}
				if exprEqualIgnoringQualifier(e, c.Expr) {
					return nil, false
				}
			}
		}
		if col < 0 && len(body.Compound) != 0 {
			// A later arm may match it (resolveCompoundOrderBy).
			return nil, false
		}
		out[k] = whereSubOB{col: col, desc: ot.Desc, bigNull: wherePlanSortBigNull(ot)}
	}
	if n := len(body.Compound); n != 0 && body.Compound[n-1].Op != "UNION ALL" {
		// multiSelectByMerge adds every result column the ORDER BY lacks
		// (select.c:3462-3476).
		for k := range body.Columns {
			if !slices.ContainsFunc(out, func(ob whereSubOB) bool { return ob.col == k }) {
				out = append(out, whereSubOB{col: k})
			}
		}
	}
	return out, true
}

// cSameView is isSelfJoinView's name test (select.c:7086-7090) for two FROM
// items naming views: the same name in the same schema.
func cSameView(a, b FromItem) bool {
	return a.Subquery == nil && b.Subquery == nil && !a.TableFunc && !b.TableFunc &&
		a.Table != "" && equalFoldName(a.Table, b.Table) && equalFoldName(a.Schema, b.Schema)
}

// cPushDownFree reports, per FROM item, that no term can be pushed into it
// (pushDownWhereTerms, which marks the body SF_PushDown): every candidate
// names some other item, so none is a single-table constraint on this one
// (sqlite3ExprIsSingleTableConstraint, which a constant term also is). The
// right operand of a LEFT JOIN takes only the terms of its own ON clause
// (rule (4)); any other item takes the WHERE's and an inner join's ON terms
// (rule (5)), under outer join strength reduction. A RIGHT or FULL JOIN, a
// USING, or a term holding a subquery leaves every item unknown (false).
func cPushDownFree(stmt *SelectStmt, srcs []joinSource) []bool {
	out := make([]bool, len(srcs))
	if len(stmt.From) != len(srcs) {
		return out
	}
	// reducible is whether a LEFT JOIN could be reduced at all: there is one,
	// and a term to reject its NULL row with.
	anyOn, anyLeft, reducible := false, false, stmt.Where != nil
	for i, it := range stmt.From {
		if len(it.Using) != 0 || it.Natural || it.Join == JoinRight || it.Join == JoinFull || srcs[i].rightOuter {
			return out
		}
		anyLeft = anyLeft || srcs[i].left
		if srcs[i].on != nil {
			if containsSubquery(srcs[i].on) {
				return out
			}
			anyOn = true
			reducible = reducible || !srcs[i].left
		}
	}
	scopes := tableScopesOf(srcs)
	conj := splitTopLevelAnd(stmt.Where)
	for _, cj := range conj {
		if containsSubquery(cj) {
			return out
		}
	}
	left := make([]bool, len(srcs))
	if anyOn {
		var reduced []bool
		if anyLeft && reducible {
			reduced = wherePlanOuterJoinsReduced(joinedTablesFor(srcs), scopes, srcs, stmt.Where)
		}
		for i := range srcs {
			left[i] = srcs[i].left && (reduced == nil || !reduced[i])
			if srcs[i].on != nil && !left[i] {
				conj = append(conj, splitTopLevelAnd(srcs[i].on)...)
			}
		}
	}
	for k := range out {
		terms := conj
		if left[k] {
			terms = splitTopLevelAnd(srcs[k].on)
		}
		free := true
		for _, cj := range terms {
			refs := map[int]bool{}
			collectTableRefs(cj, scopes, refs)
			other := false
			for r := range refs {
				if r != k {
					other = true
				}
			}
			if !other {
				free = false
				break
			}
		}
		out[k] = free
	}
	return out
}

// shareSelfJoinViews ports isSelfJoinView's reuse (select.c:8092-8100): a view
// named again in the same FROM clause is not materialized a second time; the
// later reference opens a copy of the earlier one's ephemeral table
// (OP_OpenDup). Here the later reference reads the earlier one's run-once
// slot. Only where no push-down could have made the two bodies differ, and
// where C materializes the earlier one rather than running it as a co-routine.
func shareSelfJoinViews(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) {
	if p == nil || stmt == nil || len(stmt.From) != len(srcs) || len(srcs) < 2 {
		return
	}
	for _, it := range stmt.From {
		if it.GroupLen != 0 || len(it.NestedGroupSpan) != 0 || it.Join == JoinRight || it.Join == JoinFull {
			return
		}
	}
	var pushFree []bool
	for j := range srcs {
		if srcs[j].derived == nil || srcs[j].derived.Correlated {
			continue
		}
		if _, cte, view, ok := p.cSubqueryBody(stmt.From[j]); !ok || !view || cte != nil {
			continue
		}
		if pushFree == nil {
			pushFree = cPushDownFree(stmt, srcs)
		}
		if !pushFree[j] {
			continue
		}
		for k := 0; k < j; k++ {
			if srcs[k].derived == nil || srcs[k].derived.Correlated || srcs[k].dbIdx != srcs[j].dbIdx ||
				!pushFree[k] || !cSameView(stmt.From[k], stmt.From[j]) {
				continue
			}
			srcs[j].derivedSlot = srcs[k].derivedSlot
			srcs[j].selfJoinShared, srcs[k].selfJoinShared = true, true
			break
		}
	}
}

// cFromEntry is one item of a FROM clause as sqlite3Select's flattening loop
// leaves it.
type cFromEntry struct {
	it FromItem // the join fields; the name, for a table or view
	// sub, when non-nil, is the item's subquery: inline, a CTE reference
	// (cte), a view, or a parenthesized join's "SELECT * FROM ..." (group).
	sub   *SelectStmt
	cte   *cteBinding
	group bool
	// orig is the item's index in the FROM clause as written; -1 for an item
	// a view's or CTE's body brought up, whose names resolve in that body's
	// own scope, not this one.
	orig int
	// span is a group's member indexes in the FROM clause as written.
	span []int
	// here: an item an inline subquery's body brought up, whose names
	// resolve in this scope all the same (cFlatDeep). root is the index, in
	// the FROM clause as written, of the item it came out of, and depth how
	// many bodies down.
	here        bool
	root, depth int
	// scope, when non-nil, is the CTE (scopeName) whose body brought the
	// item up: a name in it is followed only where it resolves there as it
	// does here.
	scope     *cteBinding
	scopeName string
}

// cFlatDeep has cPostFlatten follow the subqueries and views an inline
// subquery's body names, which resolve in the scope the subquery is written
// in. ordered[i]: a body below item i's own brought its ORDER BY up.
type cFlatDeep struct {
	ordered []bool
}

// cEntries is items as sqlite3Select's FROM list: a parenthesized join group
// is one subquery item (the parser's SF_NestedFrom select). ok is false for a
// nested group, which this does not model.
func (p *ReadOnlyPager) cEntries(items []FromItem) ([]cFromEntry, bool) {
	var out []cFromEntry
	for i := 0; i < len(items); i++ {
		it := items[i]
		if len(it.NestedGroupSpan) != 0 || it.NestedNonLeading || it.NestedGroupID != 0 {
			return nil, false
		}
		if it.GroupLen > 0 {
			gl := it.GroupLen
			if i+gl > len(items) {
				return nil, false
			}
			span := make([]FromItem, gl)
			copy(span, items[i:i+gl])
			span[0].Join, span[0].On, span[0].Using, span[0].Natural, span[0].GroupLen = JoinCross, nil, nil, false, 0
			span[0].CrossKeyword = false
			idx := make([]int, gl)
			for k := range idx {
				idx[k] = i + k
				if k > 0 && (items[i+k].GroupLen > 0 || len(items[i+k].NestedGroupSpan) != 0) {
					return nil, false // nested
				}
			}
			out = append(out, cFromEntry{
				it:  FromItem{Join: it.Join, On: it.On, Using: it.Using, Natural: it.Natural, CrossKeyword: it.CrossKeyword, Alias: it.GroupAlias},
				sub: &SelectStmt{Columns: []SelectColumn{{Star: true}}, From: span}, group: true, orig: -1, span: idx,
			})
			i += gl - 1
			continue
		}
		e := cFromEntry{it: it, orig: i}
		if body, cte, _, ok := p.cSubqueryBody(it); ok {
			e.sub, e.cte = body, cte
		}
		out = append(out, e)
	}
	return out, true
}

func cEntryItems(es []cFromEntry) []FromItem {
	out := make([]FromItem, len(es))
	for k, e := range es {
		out[k] = e.it
	}
	return out
}

// cPostFlatten runs sqlite3Select's flattening loop (select.c:7770-7890) over
// entries: each subquery C absorbs is replaced by its body's FROM items, the
// first taking the subquery's place in the join, and the walk restarts. ok is
// false where a verdict is not certain, or a body brings up a subquery whose
// name resolves outside this scope.
func (p *ReadOnlyPager) cPostFlatten(parent *SelectStmt, entries []cFromEntry) ([]cFromEntry, bool) {
	return p.cPostFlattenDeep(parent, entries, nil)
}

// cPostFlattenDeep is cPostFlatten, following nested bodies when deep is
// non-nil: for a window sub-select, which keeps every body's ORDER BY
// (SF_OrderByReqd). A body's ORDER BY and LIMIT then move onto the parent as
// flattenSubquery moves them (select.c:4660-4690).
func (p *ReadOnlyPager) cPostFlattenDeep(parent *SelectStmt, entries []cFromEntry, deep *cFlatDeep) ([]cFromEntry, bool) {
	cur := append([]cFromEntry(nil), entries...)
	if deep != nil {
		deep.ordered = make([]bool, len(cur))
		for k := range cur {
			cur[k].root = k
		}
	}
	state := *parent
	for guard := 0; guard < 64; guard++ {
		merged := false
		for i := range cur {
			if cur[i].sub == nil {
				continue
			}
			if cur[i].orig < 0 && !cur[i].group && !cur[i].here {
				return nil, false
			}
			items := cEntryItems(cur)
			flat, certain := p.cFlattensBody(&state, items, i, cur[i].sub, cur[i].cte)
			if !certain {
				return nil, false
			}
			if !flat {
				continue
			}
			body := cur[i].sub
			inline := false
			if !cur[i].group && (deep != nil || p.mayHoldIntReal()) {
				omitted := deep == nil && (len(state.OrderBy) != 0 || len(items) > 1) &&
					!r41OrderAgg(&state) && !state.hasUpdateTarget()
				if len(body.OrderBy) != 0 && !omitted {
					state.OrderBy = body.OrderBy
					if deep != nil {
						deep.ordered[cur[i].root] = deep.ordered[cur[i].root] || cur[i].depth > 0
					}
				}
				if body.Limit != nil || body.LimitParam != nil {
					state.Limit, state.LimitParam = body.Limit, body.LimitParam
				}
				inline = (cur[i].orig >= 0 || cur[i].here) && len(body.CTEs) == 0 &&
					(cur[i].cte == nil && cur[i].it.Subquery != nil || cur[i].cte != nil && p.mayHoldIntReal())
			}
			scope, scopeName := cur[i].scope, cur[i].scopeName
			if cur[i].cte != nil {
				scope, scopeName = cur[i].cte, cur[i].it.Table
			}
			var spliced []cFromEntry
			if cur[i].group {
				for k, it := range body.From {
					e := cFromEntry{it: it, orig: cur[i].span[k]}
					if k == 0 {
						e.it.Join, e.it.On, e.it.CrossKeyword = cur[i].it.Join, cur[i].it.On, cur[i].it.CrossKeyword
						e.it.Using, e.it.Natural = cur[i].it.Using, cur[i].it.Natural
					}
					if sb, cte, _, ok := p.cSubqueryBody(it); ok {
						e.sub, e.cte = sb, cte
					}
					spliced = append(spliced, e)
				}
			} else {
				for k, it := range body.From {
					e := cFromEntry{it: it, orig: -1, root: cur[i].root, depth: cur[i].depth + 1, scope: scope, scopeName: scopeName}
					if k == 0 {
						e.it.Join, e.it.CrossKeyword = cur[i].it.Join, cur[i].it.CrossKeyword
					}
					if inline {
						if it.GroupLen != 0 || len(it.NestedGroupSpan) != 0 || it.NestedNonLeading || it.NestedGroupID != 0 {
							return nil, false
						}
						sb, cte, _, ok := p.cSubqueryBody(it)
						if scope != nil {
							leave := p.enterCTEBodyScope(scopeName, scope)
							sb2, cte2, _, ok2 := p.cSubqueryBody(it)
							leave()
							if ok != ok2 || cte != cte2 || sb != sb2 || cte == scope {
								return nil, false
							}
						}
						if ok {
							e.sub, e.cte, e.here = sb, cte, true
						}
					} else if it.Subquery != nil || it.GroupLen != 0 {
						e.sub = it.Subquery
						if e.sub == nil {
							return nil, false
						}
						// A subquery written in a view or CTE body, over
						// tables its names find in this scope too, is followed
						// as one written here.
						e.here = deep != nil && it.GroupLen == 0 && p.cTablesAlike(e.sub, scope, scopeName)
					} else if !it.TableFunc && it.Schema == "" {
						// A name in a view or CTE body: whether it is a table,
						// a view or a CTE is that body's scope's question.
						if _, cte, _, ok := p.cSubqueryBody(it); ok || cte != nil {
							return nil, false
						}
					}
					spliced = append(spliced, e)
				}
				if body.Where != nil && state.Where == nil {
					state.Where = body.Where
				}
			}
			next := append([]cFromEntry(nil), cur[:i]...)
			next = append(next, spliced...)
			cur = append(next, cur[i+1:]...)
			state.From = cEntryItems(cur)
			merged = true
			break
		}
		if !merged {
			return cur, true
		}
	}
	return nil, false
}

// cteRefPlacementIn is cteRefPlacementOf over parent, the SELECT whose FROM
// clause items is: C decides on the FROM list its flattener leaves, so that
// list is built first (cPostFlatten), a parenthesized join being a subquery
// like any other.
func (p *ReadOnlyPager) cteRefPlacementIn(parent *SelectStmt, items []FromItem, i int, b *cteBinding) cteRefPlacement {
	if parent == nil {
		return cteRefUnknown
	}
	entries, ok := p.cEntries(items)
	if !ok {
		return cteRefUnknown
	}
	final, ok := p.cPostFlatten(parent, entries)
	if !ok {
		return cteRefUnknown
	}
	for k, e := range final {
		if e.group {
			for _, m := range e.span {
				if m == i {
					// Coded inside the group's own select, over the group's
					// members, which is where its placement is decided.
					sub := e.sub
					return p.cteRefPlacementIn(sub, sub.From, i-e.span[0], b)
				}
			}
			continue
		}
		if e.orig == i {
			if e.cte != b {
				return cteRefUnknown
			}
			return cRefPlacementInList(final, k, b)
		}
	}
	// The reference itself was flattened away: not a placement at all.
	return cteRefUnknown
}

// cTablesAlike is whether every name the FROM clauses of sub and of the
// subqueries in them read is one no CTE takes, in this scope or in the scope
// of the CTE scope (scopeName) where given, or is qualified by this pager's
// schema: a table or a view either way.
func (p *ReadOnlyPager) cTablesAlike(sub *SelectStmt, scope *cteBinding, scopeName string) bool {
	if sub == nil || len(sub.CTEs) != 0 {
		return false
	}
	for _, it := range sub.From {
		if it.Subquery != nil {
			if !p.cTablesAlike(it.Subquery, scope, scopeName) {
				return false
			}
			continue
		}
		if it.TableFunc || it.Table == "" {
			return false
		}
		if it.Schema != "" {
			// A view's body is fixed to its own database (sqlite3FixSrcList),
			// a name no CTE takes.
			if local, err := p.qualifierResolvesLocally(it.Schema); err != nil || !local {
				return false
			}
			continue
		}
		if _, isCTE := p.lookupCTE(it.Table); isCTE {
			return false
		}
		if scope != nil {
			leave := p.enterCTEBodyScope(scopeName, scope)
			_, isCTE := p.lookupCTE(it.Table)
			leave()
			if isCTE {
				return false
			}
		}
	}
	for _, a := range sub.Compound {
		if !p.cTablesAlike(a.Stmt, scope, scopeName) {
			return false
		}
	}
	return true
}

// cRefPlacementInList is fromClauseTermCanBeCoroutine (select.c:7266) for
// list[t], a reference to b, on the FROM list sqlite3Select codes.
func cRefPlacementInList(list []cFromEntry, t int, b *cteBinding) cteRefPlacement {
	for _, e := range list {
		// (3): a RIGHT JOIN anywhere marks the first item JT_LTORJ.
		if e.it.Join == JoinRight || e.it.Join == JoinFull {
			return cteRefMaterialized
		}
		// (1c-iii): UPDATE ... FROM.
		if e.it.UpdateTarget {
			return cteRefMaterialized
		}
	}
	// (5): a later reference to the same CTE (isSelfJoinView). Inside a view
	// every copy of the body has its own selId, so none matches.
	if !b.inView {
		for _, e := range list[t+1:] {
			if e.cte == b && e.orig >= 0 {
				return cteRefMaterialized
			}
		}
	}
	if t == 0 { // (1a), (1b)
		return cteRefCoroutine
	}
	for k := t; ; k-- {
		it := list[k].it
		if it.Join == JoinLeft || it.Join == JoinRight || it.Join == JoinFull || it.CrossKeyword { // (1c-ii)
			return cteRefMaterialized
		}
		if k == 0 {
			break
		}
		if list[k-1].sub != nil { // (1c-i)
			return cteRefMaterialized
		}
	}
	return cteRefCoroutine
}

// cFlattenKeepsAnswer reports that flattening body into its parent, which
// this engine did not do, cannot change an answer: no result column, WHERE,
// GROUP BY or ORDER BY of it calls random() or randomblob() (substExpr would
// copy such a call into every reference, and its WHERE would run per joined
// row), and every subquery its FROM clause brings up that is not
// deterministic is materialized once wherever it lands -- a CTE that is AS
// MATERIALIZED, or that the body itself names twice without AS NOT
// MATERIALIZED (select.c:7276's (2a)/(2b); nUse can only grow from there).
func (p *ReadOnlyPager) cFlattenKeepsAnswer(body *SelectStmt) bool {
	if body == nil || len(body.Compound) != 0 {
		return false
	}
	for _, c := range body.Columns {
		if !c.Star && exprCallsNondeterministicFunc(c.Expr) {
			return false
		}
	}
	if exprCallsNondeterministicFunc(body.Where) || exprCallsNondeterministicFunc(body.Having) {
		return false
	}
	for _, g := range body.GroupBy {
		if exprCallsNondeterministicFunc(g) {
			return false
		}
	}
	for _, ot := range body.OrderBy {
		if exprCallsNondeterministicFunc(ot.Expr) {
			return false
		}
	}
	defs := map[string]CTEDef{}
	for _, d := range body.CTEs {
		defs[r33sFoldIdent(d.Name)] = d
	}
	uses := map[string]int{}
	for _, it := range body.From {
		if it.Subquery == nil && it.Schema == "" && !it.TableFunc {
			uses[r33sFoldIdent(it.Table)]++
		}
	}
	for _, it := range body.From {
		if exprCallsNondeterministicFunc(it.On) {
			return false
		}
		if it.Subquery != nil {
			if p.cVolatile(it.Subquery) {
				return false
			}
			continue
		}
		if it.TableFunc {
			continue
		}
		if it.Schema != "" {
			// Never a CTE; a view's body is followed like any subquery's.
			if sb, _, _, ok := p.cSubqueryBody(it); ok && p.cVolatile(sb) {
				return false
			}
			continue
		}
		name := r33sFoldIdent(it.Table)
		if d, ok := defs[name]; ok {
			if !p.cVolatile(d.Select) {
				continue
			}
			if d.Materialized == cteM10dYes || (d.Materialized != cteM10dNo && uses[name] >= 2) {
				continue
			}
			return false
		}
		if sb, _, _, ok := p.cSubqueryBody(it); ok && p.cVolatile(sb) {
			return false
		}
	}
	return true
}

// cVolatile is selectCallsNondeterministicFunc that also follows FROM items
// naming a CTE in scope or a view into their bodies, which C has expanded into
// subqueries by the time it decides anything: "WITH a AS (SELECT random() ...),
// b AS (SELECT r FROM a) ... FROM x, b" runs a's body wherever b's runs.
func (p *ReadOnlyPager) cVolatile(s *SelectStmt) bool {
	return p.cVolatileDepth(s, map[string]bool{}, 0)
}

func (p *ReadOnlyPager) cVolatileDepth(s *SelectStmt, seen map[string]bool, depth int) bool {
	if s == nil {
		return false
	}
	if selectCallsNondeterministicFunc(s) {
		return true
	}
	if depth > 8 || p == nil {
		return false
	}
	for _, name := range selectFromNames(s) {
		key := r33sFoldIdent(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		if b, ok := p.lookupCTE(name); ok && b.core != nil {
			if p.cVolatileDepth(b.core, seen, depth+1) {
				return true
			}
			continue
		}
		if pcv, ok, err := p.sharedViewDefIn(scopeAny, name); err == nil && ok && pcv != nil {
			if p.cVolatileDepth(pcv.selectStmt, seen, depth+1) {
				return true
			}
		}
	}
	return false
}

// selectFromNames is every unqualified table name a FROM item anywhere in s's
// tree spells: its FROM clauses, compound arms, WITH bodies and the subqueries
// of its expressions.
func selectFromNames(s *SelectStmt) []string {
	var out []string
	var walkSel func(*SelectStmt)
	var walkExpr func(Expr)
	walkExpr = func(e Expr) {
		if e == nil {
			return
		}
		switch x := e.(type) {
		case SubqueryExpr:
			walkSel(x.Stmt)
			return
		case ExistsExpr:
			walkSel(x.Stmt)
			return
		case InExpr:
			if x.Sub != nil {
				walkSel(x.Sub)
			}
		}
		wherePlanWalkChildren(e, walkExpr)
	}
	walkSel = func(s *SelectStmt) {
		if s == nil {
			return
		}
		for _, d := range s.CTEs {
			walkSel(d.Select)
		}
		for _, it := range s.From {
			if it.Subquery != nil {
				walkSel(it.Subquery)
			} else if it.Table != "" && !it.TableFunc {
				out = append(out, it.Table)
			}
			walkExpr(it.On)
		}
		for _, c := range s.Columns {
			if !c.Star {
				walkExpr(c.Expr)
			}
		}
		walkExpr(s.Where)
		walkExpr(s.Having)
		for _, g := range s.GroupBy {
			walkExpr(g)
		}
		for _, ot := range s.OrderBy {
			walkExpr(ot.Expr)
		}
		for _, a := range s.Compound {
			walkSel(a.Stmt)
		}
	}
	walkSel(s)
	return out
}

// wherePlanSingleDerivedOrder is wherePlanSingleTableIndexOrder for a FROM
// clause of one subquery in a nested compile, where the seed path can make an
// automatic index win. A subquery's table has only the fake sPk (as
// wherePlanMultiTableOrderWith's items do), so the choice is its full scan, in
// the order the rows were made, or that index, which orders them by every
// column (wherePlanAutoIndexKey).
//
// A CTE that C materializes is planned at the estimate of whichever reference
// codes it first, the body's, or 200 for a later one reusing it (select.c:8086).
// Which this is depends on coding order, so the plan is taken only when both
// estimates give it.
func wherePlanSingleDerivedOrder(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) (*autoIndexKey, logEst, bool) {
	s := &srcs[0]
	if s.vtabItem != nil || s.catalogScope != scopeAny || s.left || s.rightOuter || s.tbl == nil ||
		len(s.tbl.cols) >= 63 || len(stmt.Compound) > 0 || stmt.From[0].GroupLen != 0 ||
		s.cteItem != nil && (s.cteItem.queue != nil || s.cteItem.recSelf != nil) || p.ReverseUnorderedSelects() {
		return nil, 0, false
	}
	items := stmt.From
	body, cte, _, ok := p.cSubqueryBody(items[0])
	if !ok || p.cVolatile(body) {
		return nil, 0, false
	}
	if flat, certain := p.cFlattens(stmt, items, 0); flat || !certain {
		return nil, 0, false
	}
	co, certain := p.cCoroutineVerdict(stmt, items, 0, cPushDownFree(stmt, srcs))
	if !certain {
		return nil, 0, false
	}
	compile := func(sel *SelectStmt) *Program {
		var prog *Program
		p.keepingCTEUses(func() {
			if cte != nil {
				defer p.enterCTEBodyScope(items[0].Table, cte)()
			}
			sp, err := compileSubProgram(p, sel, c.outer)
			if err == nil {
				prog = sp
			}
		})
		return prog
	}
	var prog *Program
	switch {
	case s.derived != nil:
		prog = s.derived
	case cte != nil:
		prog = p.cteBodyProgram(c, items[0].Table, cte)
	}
	est, ok := cSelectRowEst(p.cStarExpanded(body), prog, compile, c.nQueryLoop, c.nQueryLoopKnown)
	if !ok {
		return nil, 0, false
	}
	ests := []logEst{est}
	if cte != nil && !co {
		ests = append(ests, whereDefaultRowLogEst)
	}
	subOB, ok := cSubqueryOrderBy(stmt, items, 0, p.cStarExpanded(body), cte)
	if !ok {
		return nil, 0, false
	}
	for _, cj := range splitTopLevelAnd(stmt.Where) {
		if wherePlanHasRangeRewrite(cj) {
			return nil, 0, false
		}
	}
	scopes := tableScopesOf(srcs)
	wherePlanBindOuter(c, scopes)
	jts := []joinedTable{{tbl: s.tbl}}
	where := stmt.Where
	if !c.onePassPlan {
		pw, _, pok := wherePlanPropagateConstants(jts, scopes, where)
		if !pok {
			return nil, 0, false
		}
		where = pw
	}
	terms, ok := wherePlanTermsFrom(jts, scopes, where)
	if !ok {
		return nil, 0, false
	}
	colUsed, colUsedOK := wherePlanColUsed(p, c, jts, scopes, srcs, stmt)
	sortCtl, ok := wherePlanSortCtlFor(jts, scopes, stmt)
	if !ok {
		return nil, 0, false
	}
	var key *autoIndexKey
	var nRow logEst
	for k, e := range ests {
		item := whereItem{
			cols: s.tbl.cols, tabName: "\x00subquery0",
			colUsedOK: colUsedOK, ipkIndex: -1, szTabRow: 1,
			idxs: []whereIndexInfo{{
				name: "sqlite_rowid", aiColumn: []int{xnRowid}, azColl: []string{"BINARY"},
				aSortOrder: []bool{false}, nKeyCol: 1, aiRowLogEst: []logEst{e, 0},
				szIdxRow: 3, onError: true, ipk: true,
			}},
			nRowLogEst: e, nRowLogEstSet: true,
			ephemeral: true, correlated: prog != nil && prog.Correlated,
			subOB: subOB, coroutine: co,
		}
		if colUsedOK {
			item.colUsed = colUsed[0]
		}
		in := wherePlanInput{
			items: []whereItem{item}, terms: terms, sort: sortCtl,
			noAutoIndex: !p.AutomaticIndex(), winner: c.planWinner,
		}
		solve := func(in wherePlanInput) (*autoIndexKey, logEst, bool) {
			return wherePlanSingleTableSolve(in, stmt, item.idxs, terms, sortCtl, false)
		}
		var kk *autoIndexKey
		var n logEst
		if c.nQueryLoopKnown {
			in.nQueryLoop = c.nQueryLoop
			kk, n, ok = solve(in)
		} else {
			kk, n, ok = wherePlanSeedInvariant(in, solve)
		}
		if !ok || k > 0 && !autoIndexKeysEqual(key, kk) {
			return nil, 0, false
		}
		key, nRow = kk, n
	}
	return key, nRow, true
}

// autoIndexKeysEqual reports two plans' keys walking the rows alike.
func autoIndexKeysEqual(a, b *autoIndexKey) bool {
	if a == nil || b == nil {
		return a == b
	}
	return slices.Equal(a.cols, b.cols) && slices.Equal(a.colls, b.colls) && slices.Equal(a.desc, b.desc) &&
		a.multiOr == nil && b.multiOr == nil
}

// markRecordRows sets each subquery, view or CTE source's record: from a
// record where C fills a table of its own with the body's rows, neither
// flattening it (cPostFlatten) nor running it as a co-routine
// (cCoroutineVerdict); unknown where either is not followed.
func markRecordRows(p *ReadOnlyPager, srcs []joinSource, stmt *SelectStmt) {
	sub := func(s joinSource) bool {
		return s.derived != nil || s.cteItem != nil && s.cteItem.queue == nil && s.cteItem.recSelf == nil
	}
	for i := range srcs {
		if sub(srcs[i]) {
			srcs[i].record = derivedRecordUnknown
		}
	}
	if len(stmt.From) != len(srcs) {
		return
	}
	windowed := cHasWindow(stmt)
	for i := range srcs {
		body, cte, _, ok := p.cSubqueryBody(stmt.From[i])
		if !ok || !cOmitsOrderBy(stmt, body) {
			continue
		}
		switch s := &srcs[i]; {
		case s.derived != nil:
			s.orderOmitted = cte == nil
		case cte != nil && s.cteItem != nil && s.cteItem.flatBody != nil && !p.cVolatile(body):
			// The body is read with its sorter deferred, unless the rows
			// are certainly a record's (derivedFromRecord), stored alike.
			defer func() {
				if s.record != derivedFromRecord {
					s.derived, s.cteItem, s.orderOmitted = s.cteItem.flatBody, nil, true
				}
			}()
		}
	}
	entries, ok := p.cEntries(cReducedFrom(srcs, stmt))
	if !ok || len(entries) != len(srcs) {
		return
	}
	post, ok := p.cPostFlatten(stmt, entries)
	// A subquery of a flattened body's own FROM clause is coded by C in this
	// statement, and by the body's program on its own.
	if !ok || slices.ContainsFunc(post, func(e cFromEntry) bool { return e.orig < 0 && e.sub != nil && !e.group }) {
		// A lone item that would be a co-routine reaches the query as the
		// body made it whether it is flattened or not.
		if len(entries) == 1 && entries[0].sub != nil && sub(srcs[0]) {
			srcs[0].cFlatLoneOpen = true
			if co, certain := p.cCoroutineVerdict(stmt, stmt.From, 0, nil); co && certain {
				srcs[0].record = derivedRaw
			}
		}
		return
	}
	for i := range srcs {
		if srcs[i].record == derivedRecordUnknown {
			srcs[i].record = derivedRaw
		}
	}
	for i := range srcs {
		flat := sub(srcs[i]) && !slices.ContainsFunc(post, func(e cFromEntry) bool {
			return e.sub != nil && (e.orig == i || slices.Contains(e.span, i))
		})
		if len(srcs) > 1 {
			srcs[i].cFlattened = flat
		} else {
			srcs[i].cFlatLone = flat
		}
	}
	// A window query reads its subqueries where C's sub-select does
	// (windowInnerReads), from the values as the body made them. One nested
	// in this query reads a column of it as this query does.
	parent := *stmt
	parent.From = cEntryItems(post)
	for k, e := range post {
		if e.orig < 0 || e.sub == nil || !sub(srcs[e.orig]) {
			continue
		}
		switch co, certain := p.cCoroutineVerdict(&parent, parent.From, k, nil); {
		case !certain:
			srcs[e.orig].record = derivedRecordUnknown
		case !co:
			srcs[e.orig].record = derivedFromRecord
		case len(srcs) > 1 && srcs[e.orig].cAutoIndex == triYes:
			// The co-routine fills an automatic index, read in its place.
			srcs[e.orig].record = derivedFromRecord
		case len(srcs) > 1 && srcs[e.orig].cAutoIndex == triUnknown && !windowed:
			// Whether one stands between is C's plan, not followed here.
			srcs[e.orig].record = derivedRecordUnknown
		case !windowed:
			srcs[e.orig].record = derivedCoroutine
		}
	}
}

// cOmitsOrderBy is tag-select-0230 for body, a FROM-clause subquery of
// parent: C deletes an ORDER BY that accomplishes nothing, so no sorter
// stores the body's rows. A window's sub-select keeps every one
// (SF_OrderByReqd).
func cOmitsOrderBy(parent, body *SelectStmt) bool {
	return (len(parent.OrderBy) != 0 || len(parent.From) > 1 || parent.flatOrderless) && !parent.hasUpdateTarget() && !r41OrderAgg(parent) &&
		!cHasWindow(parent) && len(body.Compound) == 0 && len(body.OrderBy) != 0 &&
		body.Limit == nil && body.LimitParam == nil && !cSelectIsAggregate(body)
}

// cDeletesOrderBy is tag-select-0230 (select.c:7811-7848) for body, a
// FROM-clause subquery, view or CTE of parent that is no MATERIALIZED CTE: the
// ORDER BY C deletes before it flattens or codes the body, so the body's rows
// leave in the order of its own loops. A compound's ORDER BY goes the same
// way; SF_Aggregate is read off its last arm.
func cDeletesOrderBy(parent, body *SelectStmt) bool {
	if parent == nil || body == nil || len(body.OrderBy) == 0 || body.Limit != nil || body.LimitParam != nil {
		return false
	}
	last := body
	if n := len(body.Compound); n != 0 {
		if last = body.Compound[n-1].Stmt; last == nil {
			return false
		}
	}
	return cOrderBySuperfluous(parent) && !cSelectIsAggregate(last)
}

// cOrderBySuperfluous is tag-select-0230's conditions on the parent: it
// orders its rows itself or joins them, and none of its aggregates reads
// their order. So does a body C flattens into such a parent
// (flatOrderless), whose FROM items become that parent's.
func cOrderBySuperfluous(parent *SelectStmt) bool {
	if parent.flatOrderless {
		return true
	}
	return (len(parent.OrderBy) != 0 && len(parent.Compound) == 0 || len(parent.From) > 1) &&
		!parent.hasUpdateTarget() && !r41OrderAgg(parent) && !cHasWindow(parent) && !parent.winSubSelect
}

// flatOrderlessBody marks body, item i of parent, where C flattens it into
// a parent that deletes its subqueries' ORDER BYs: the ones in the body's
// own FROM clause go too.
func (p *ReadOnlyPager) flatOrderlessBody(parent *SelectStmt, i int, it FromItem, body *SelectStmt) *SelectStmt {
	if parent == nil || i >= len(parent.From) || parent.From[i].Subquery != it.Subquery || parent.From[i].Table != it.Table ||
		parent.From[i].Alias != it.Alias || len(body.Compound) != 0 ||
		!cOrderBySuperfluous(parent) || !p.windowOrderedBelow(body.From, 0) {
		return body
	}
	if flat, certain := p.cFlattens(parent, parent.From, i); !flat || !certain {
		return body
	}
	cp := *body
	cp.flatOrderless = true
	return &cp
}

// omitOrderBy is body as tag-select-0230 leaves it under parent
// (cDeletesOrderBy). C resolves the ORDER BY before it deletes it, so its
// errors are still raised: where the terms cannot be shown to resolve from
// the result list alone (orderByResolves), the body is compiled once with
// them, a compile that leaves no count.
func (p *ReadOnlyPager) omitOrderBy(parent, body *SelectStmt, outer *compiler) (*SelectStmt, error) {
	if !cDeletesOrderBy(parent, body) {
		return body, nil
	}
	if !orderByResolves(body) {
		restore := p.nfSnapshotCounts()
		armed := p.sortDeferArmed
		_, err := compileSubProgram(p, body, outer)
		p.sortDeferArmed = armed
		restore()
		if err != nil {
			return nil, err
		}
	}
	cp := *body
	cp.OrderBy = nil
	return &cp, nil
}

// orderByResolves is whether every ORDER BY term of body resolves wherever
// its result list does, so the body compiled without them reports every
// error C would (resolveOrderGroupBy): an ordinal in range, the alias of a
// result column, or operators over literals and columns the result list
// names too. A column is looked up in the FROM clause first in both places;
// one that is also an alias is left to the compile, as is a compound, whose
// terms must match a result column.
func orderByResolves(body *SelectStmt) bool {
	if len(body.Compound) != 0 || len(body.OrderBy) > 64 {
		return false
	}
	key := func(ce ColumnExpr) string {
		return r33sFoldIdent(ce.Schema) + "." + r33sFoldIdent(ce.Qualifier) + "." + r33sFoldIdent(ce.Name)
	}
	named := map[string]bool{}
	aliases := map[string]bool{}
	for _, sc := range body.Columns {
		if sc.HasAlias {
			aliases[r33sFoldIdent(sc.Alias)] = true
		}
		if sc.Star {
			continue
		}
		r41Walk(sc.Expr, func(e Expr) {
			if ce, ok := e.(ColumnExpr); ok {
				named[key(ce)] = true
			}
		})
	}
	for _, ot := range body.OrderBy {
		if n, ok := orderByOrdinal(ot.Expr); ok {
			if n < 1 || int(n) > len(body.Columns) {
				return false
			}
			continue
		}
		if ce, ok := ot.Expr.(ColumnExpr); ok && ce.Qualifier == "" && ce.Schema == "" && aliases[r33sFoldIdent(ce.Name)] {
			continue
		}
		plain := true
		known := r41Walk(ot.Expr, func(e Expr) {
			switch x := e.(type) {
			case LiteralExpr, UnaryExpr:
			case BinaryExpr:
				plain = plain && x.row == nil
			case ColumnExpr:
				plain = plain && named[key(x)] && !(x.Qualifier == "" && aliases[r33sFoldIdent(x.Name)])
			default:
				plain = false
			}
		})
		if !known || !plain {
			return false
		}
	}
	return true
}

// cReducedFrom is stmt's FROM clause after outer join strength reduction
// (tag-select-0220), which C runs ahead of flattening and of the co-routine
// choice: a LEFT JOIN whose NULL row the WHERE rejects is an inner join.
func cReducedFrom(srcs []joinSource, stmt *SelectStmt) []FromItem {
	from := stmt.From
	if len(from) != len(srcs) {
		return from
	}
	var reduced []bool
	copied := false
	for i := range srcs {
		if from[i].Join != JoinLeft || srcs[i].rightOuter {
			continue
		}
		if srcs[i].left && reduced == nil {
			reduced = wherePlanOuterJoinsReduced(joinedTablesFor(srcs), tableScopesOf(srcs), srcs, stmt.Where)
		}
		if srcs[i].left && !reduced[i] {
			continue
		}
		if !copied {
			from, copied = append([]FromItem(nil), from...), true
		}
		from[i].Join = JoinInner
	}
	return from
}

// sortedRecord is s.record for a body whose ORDER BY sorter left its
// MEM_IntReals to the reader (Program.sortDeferred): they are stored as that
// sorter's record would, unless C flattened the body into the reader or
// deleted its ORDER BY (orderOmitted).
func (s *joinSource) sortedRecord() derivedRecord {
	switch {
	case s.flatRead:
		return derivedRaw
	case s.derived != nil && s.derived.sortDeferred && !s.orderOmitted:
		return derivedFromRecord
	}
	return s.record
}
