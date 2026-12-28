package engine

import (
	"fmt"
	"slices"
)

// windowSubSelectLimit takes the LIMIT off the subquery a window query reads
// and hands it to the window code (SelectStmt.winSubLimit), where C's
// flattener moves it.
//
// sqlite3WindowRewrite (window.c:1002-1070) moves the FROM clause into a
// sub-select ordered by the innermost window's PARTITION BY and ORDER BY.
// Restriction (25) looks at the statement's own windows only, so
// flattenSubquery takes the subquery into that sub-select and its LIMIT with
// it (select.c:4695): the rows are sorted by the window's keys first and
// counted after. Over t(id, a) = (1,3),(2,1),(3,3),(4,2),(5,1),(6,2),
//
//	SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5)
//
// is (2,1),(5,2),(4,3),(6,4),(1,5): row 6 is in, row 3 is not.
//
// The sub-select is neither aggregate nor a join nor DISTINCT only where the
// statement is not, takes the statement's WHERE, and has no LIMIT of its own:
// restrictions (8), (9) and (19) are asked of the statement, (13) and (21)
// never refuse. A subquery C leaves alone keeps its LIMIT. With no window
// keyed the rows are counted as they come, in the order of the sub-select's
// scan: the LIMIT of a subquery over tables moves all the same, for the
// window code to tell whether that order is known (windowSubLimitStrict).
// One further down, or beside an ORDER BY, stays, and the statement declines
// where the scan under it is not known to be C's (compileScanWindow).
func (p *ReadOnlyPager) windowSubSelectLimit(stmt *SelectStmt) (*SelectStmt, error) {
	if p == nil || stmt == nil || stmt.winSubLimit != nil || stmt.winLimitStays || len(stmt.From) != 1 || len(stmt.Compound) != 0 ||
		stmt.Where != nil || len(stmt.GroupBy) != 0 || stmt.Having != nil || !cHasWindow(stmt) {
		return stmt, nil
	}
	stmt = p.windowFoldLimits(stmt)
	var keys []OrderTerm
	agg, intKey, ok := false, false, true
	inKey := false
	var walk func(e Expr)
	walk = func(e Expr) {
		if x, isFunc := e.(FuncExpr); isFunc {
			if x.Over != nil && inKey {
				// C refuses a window function in a window's keys ("misuse
				// of window function"), and a named window may name itself.
				ok = false
				return
			}
			if x.Over == nil {
				agg = agg || isAggregateCall(x)
			} else {
				spec, err := resolveWindowSpec(x.Over, stmt.Windows, 0)
				if err != nil || spec == nil {
					ok = ok && err == nil
					spec = &WindowSpec{}
				}
				terms := append([]OrderTerm(nil), spec.OrderBy...)
				for _, pe := range spec.PartitionBy {
					terms = append(terms, OrderTerm{Expr: pe})
				}
				inKey = true
				for _, ot := range terms {
					intKey = intKey || windowKeyIsInteger(ot.Expr)
					walk(ot.Expr)
				}
				inKey = false
				if keys == nil {
					keys = terms
				}
			}
		}
		walkExprOperands(e, walk)
	}
	for _, sc := range stmt.Columns {
		if !sc.Star {
			walk(sc.Expr)
		}
	}
	for _, ot := range stmt.OrderBy {
		walk(ot.Expr)
	}
	if !ok || agg || len(keys) == 0 && !p.windowLimitOverTables(stmt.From[0]) {
		return stmt, nil
	}
	parent := *stmt
	parent.Columns, parent.Windows, parent.OrderBy = nil, nil, keys
	parent.Distinct = false
	parent.Limit, parent.LimitParam, parent.Offset, parent.OffsetParam = nil, nil, nil, nil
	parent.winSubSelect = true
	it, lim, verdict := p.windowLiftLimit(&parent, stmt.From[0], intKey, 0)
	switch verdict {
	case winLimitStays:
		return stmt, nil
	case winLimitUnknown:
		if len(keys) == 0 {
			return stmt, nil
		}
		return nil, fmt.Errorf("%w: window over a subquery whose LIMIT C SQLite may apply after the window's sort", errVDBEUnsupported)
	}
	out := *stmt
	out.From = []FromItem{it}
	out.winSubLimit, out.winSubLimitUnfixed = lim, parent.winSubLimitUnfixed
	return &out, nil
}

// windowFoldLimits is stmt with the LIMIT and OFFSET of each subquery down
// its one FROM item evaluated, where one is a constant expression naming no
// parameter and evaluates to an integer: "LIMIT 1+2". C codes it into the
// counter when the sub-select runs (computeLimitRegisters), which reads the
// same value, but plans the sub-select without SF_FixedLimit (limitUnfixed).
func (p *ReadOnlyPager) windowFoldLimits(stmt *SelectStmt) *SelectStmt {
	folded := func(e Expr) (*int64, bool) {
		if e == nil || exprHasParam(e) || !exprIsConstantValue(e) {
			return nil, false
		}
		n, err := foldLimitOffsetExpr(p, e, nil)
		return &n, err == nil
	}
	var walk func(body *SelectStmt, depth int) *SelectStmt
	walk = func(body *SelectStmt, depth int) *SelectStmt {
		if body == nil || depth > 8 || len(body.Compound) != 0 || len(body.From) != 1 {
			return body
		}
		out := body
		if in := walk(body.From[0].Subquery, depth+1); in != body.From[0].Subquery {
			cp := *out
			cp.From = []FromItem{body.From[0]}
			cp.From[0].Subquery = in
			out = &cp
		}
		lim, limOK := folded(out.LimitParam)
		off, offOK := folded(out.OffsetParam)
		if limOK || offOK {
			cp := *out
			if limOK {
				cp.Limit, cp.LimitParam, cp.limitUnfixed = lim, nil, true
			}
			if offOK {
				cp.Offset, cp.OffsetParam = off, nil
			}
			out = &cp
		}
		return out
	}
	if in := walk(stmt.From[0].Subquery, 0); in != stmt.From[0].Subquery {
		cp := *stmt
		cp.From = []FromItem{stmt.From[0]}
		cp.From[0].Subquery = in
		return &cp
	}
	return stmt
}

// windowLimitOverTables is whether item is a subquery with a LIMIT, no ORDER
// BY and no compound, whose FROM clause holds tables only.
func (p *ReadOnlyPager) windowLimitOverTables(item FromItem) bool {
	body, _, _, ok := p.cSubqueryBody(item)
	if !ok || body == nil || body.Limit == nil || len(body.OrderBy) != 0 || len(body.Compound) != 0 {
		return false
	}
	for _, it := range body.From {
		if _, _, _, isSub := p.cSubqueryBody(it); isSub || it.TableFunc || it.GroupLen != 0 {
			return false
		}
	}
	return true
}

const (
	winLimitStays = iota
	winLimitMoves
	winLimitUnknown
)

// windowLiftLimit follows the subqueries C flattens into parent, the stand-in
// for the window's sub-select, one inside the other down to the one with a
// LIMIT, and returns item without that LIMIT.
func (p *ReadOnlyPager) windowLiftLimit(parent *SelectStmt, item FromItem, intKey bool, depth int) (FromItem, *int64, int) {
	if item.On != nil || len(item.Using) != 0 || item.Natural || item.GroupLen != 0 || len(item.NestedGroupSpan) != 0 ||
		item.NestedGroupID != 0 || item.UpdateTarget {
		return item, nil, winLimitStays
	}
	body, cte, _, ok := p.cSubqueryBody(item)
	if !ok || body == nil {
		return item, nil, winLimitStays
	}
	limited := body.Limit != nil || body.LimitParam != nil
	unknown := func() (FromItem, *int64, int) {
		if limited || p.windowChainHasLimit(body, depth) {
			return item, nil, winLimitUnknown
		}
		return item, nil, winLimitStays
	}
	if depth > 8 {
		return unknown()
	}
	asked := *parent
	asked.From = []FromItem{item}
	if len(body.Compound) != 0 {
		// Restriction (18) passes every key but an integer, which
		// exprListAppendList makes a NULL the result list does not hold: the
		// others are found there when the sub-select is resolved, and take
		// its column (resolveOrderGroupBy).
		if intKey {
			return unknown()
		}
		asked.OrderBy = nil
	}
	flat, certain := p.cFlattensBody(&asked, asked.From, 0, body, cte)
	if !certain && len(body.Compound) != 0 && len(p.cteExpansion) == 0 {
		// What is left unanswered of a compound is (17h).
		flat, certain = p.windowArmsSameAffinities(body)
	}
	if !certain {
		return unknown()
	}
	if !flat {
		return item, nil, winLimitStays
	}
	inline := func() (FromItem, bool) {
		if item.Subquery != nil {
			return item, true
		}
		if ex, ok := p.r38cExpandCTERef(item); ok {
			return ex, true
		}
		return p.r37cExpandViewRef(item)
	}
	if limited {
		ex, ok := inline()
		if !ok || ex.Subquery == nil || ex.Subquery.Limit == nil || ex.Subquery.LimitParam != nil {
			return unknown()
		}
		cp := *ex.Subquery
		lim := cp.Limit
		parent.winSubLimitUnfixed = cp.limitUnfixed
		cp.Limit, cp.limitUnfixed = nil, false
		ex.Subquery = &cp
		return ex, lim, winLimitMoves
	}
	// The sub-select is now the body's: a join (8), a compound (15) or one
	// with a WHERE (19) takes no LIMIT from further down.
	if len(body.Compound) != 0 || len(body.From) != 1 || body.Where != nil {
		return item, nil, winLimitStays
	}
	if len(body.CTEs) != 0 {
		return unknown()
	}
	sub, lim, verdict := p.windowLiftLimit(parent, body.From[0], intKey, depth+1)
	if verdict != winLimitMoves {
		return item, nil, verdict
	}
	ex, ok := inline()
	if !ok || ex.Subquery == nil || len(ex.Subquery.From) != 1 {
		return item, nil, winLimitUnknown
	}
	cp := *ex.Subquery
	cp.From = []FromItem{sub}
	ex.Subquery = &cp
	return ex, lim, winLimitMoves
}

// windowArmsSameAffinities is compoundHasDifferentAffinities (select.c:4092)
// over a compound's arms, answered where every result's affinity is known.
func (p *ReadOnlyPager) windowArmsSameAffinities(body *SelectStmt) (same, known bool) {
	first := *body
	first.Compound = nil
	aff0, ok := p.cArmAffinities(&first, true)
	if !ok {
		return false, false
	}
	for _, a := range body.Compound {
		affs, aok := p.cArmAffinities(a.Stmt, true)
		if !aok || len(affs) != len(aff0) {
			return false, false
		}
		if !slices.Equal(affs, aff0) {
			return false, true
		}
	}
	return true, true
}

// windowChainHasLimit reports a LIMIT somewhere down the one-subquery chain
// under body.
func (p *ReadOnlyPager) windowChainHasLimit(body *SelectStmt, depth int) bool {
	seen := []*SelectStmt{body}
	for ; depth <= 8 && body != nil && len(body.From) == 1; depth++ {
		sub, _, _, ok := p.cSubqueryBody(body.From[0])
		if !ok || sub == nil || slices.Contains(seen, sub) { // a recursive CTE names itself
			return false
		}
		if sub.Limit != nil || sub.LimitParam != nil {
			return true
		}
		seen = append(seen, sub)
		body = sub
	}
	return body != nil && len(body.From) == 1
}

// windowKeyIsInteger is sqlite3ExprIsInteger over a window key under its
// COLLATE and likelihood wrappers (sqlite3ExprSkipCollateAndLikely).
func windowKeyIsInteger(e Expr) bool {
	for {
		switch x := e.(type) {
		case CollateExpr:
			e = x.X
			continue
		case FuncExpr:
			switch r33sFoldIdent(x.Name) {
			case "likely", "unlikely", "likelihood":
				if x.Over == nil && len(x.Args) > 0 {
					e = x.Args[0]
					continue
				}
			}
		case UnaryExpr:
			if x.Op == "-" || x.Op == "+" {
				e = x.X
				continue
			}
		case LiteralExpr:
			return x.Val.Typ == Int
		}
		return false
	}
}

// windowInnermostCall is a call of the window C's innermost sub-select sorts
// by, the one that scans the FROM clause (windowLayout).
func windowInnermostCall(plan *windowPlan) (int, bool) {
	calls := plan.calls
	if len(calls) == 0 {
		return 0, false
	}
	keyless := func(s *WindowSpec) bool { return s == nil || len(s.PartitionBy)+len(s.OrderBy) == 0 }
	alike := true
	for i := range calls[1:] {
		a, b := calls[0].spec, calls[i+1].spec
		alike = alike && (keyless(a) && keyless(b) || sameWindowSpec(a, b))
	}
	if alike {
		return 0, true
	}
	lay := windowLayoutOf(plan)
	if !lay.ok || lay.n == 0 || len(lay.heads) != lay.n {
		return 0, false
	}
	for ci := range calls {
		if &calls[ci] == lay.heads[lay.n-1] {
			return ci, true
		}
	}
	return 0, false
}

// windowSubLimit sorts the batch as C's innermost sub-select does, by its
// window's PARTITION BY and ORDER BY, and keeps the rows its LIMIT keeps:
// the first of each tie, in the order they came.
//
// Where that order is not known to be C's (windowPlan.subLimitStrict), rows
// that tie across the cut and differ are declined.
func (m *vdbe) windowSubLimit(plan *windowPlan, batch *windowRows, vals [][]Value, order []int) ([]int, error) {
	if plan.subLimit == nil || *plan.subLimit < 0 || *plan.subLimit >= int64(len(order)) {
		return order, nil
	}
	n := int(*plan.subLimit)
	if n == 0 {
		return order[:0], nil
	}
	lvl := plan.calls[plan.subLimitCall]
	parts, _, err := m.partitionAndOrder(plan, lvl, batch, vals, order, false, false)
	if err != nil {
		return nil, err
	}
	if err := m.sortPartitionsByKey(plan, lvl, parts, batch, vals); err != nil {
		return nil, err
	}
	sorted := make([]int, 0, n)
	for _, part := range parts {
		room := n - len(sorted)
		if len(part) <= room {
			sorted = append(sorted, part...)
			if len(part) == room {
				break
			}
			continue
		}
		if plan.subLimitStrict {
			ends, err := m.windowPeerEnds(plan, lvl, part, batch, vals)
			if err != nil {
				return nil, err
			}
			if end := ends[room-1]; end > room {
				start := room - 1
				for start > 0 && ends[start-1] == end {
					start--
				}
				for k := start + 1; k < end; k++ {
					if !batch.identicalSlots(part[start], part[k], nil) {
						return nil, errWindowPeerOrder(lvl.name)
					}
				}
			}
		}
		sorted = append(sorted, part[:room]...)
		break
	}
	return sorted, nil
}

// windowSubLimitStrict is whether the rows the LIMIT keeps of a tie are not
// known to be the ones C keeps: the first to arrive, in the order of C's scan
// of the sub-select the LIMIT moved to. The order is known from C's plan of
// the sub-select, or over tables with no index to walk, each read alone
// through its subqueries: a join C plans again under the window's ORDER BY,
// and a table with an index it may read through that index, with keys or
// without: the sub-select reads only the columns the statement names, which
// an index the subquery's own scan had no use for may cover. The arms of a UNION ALL are merged, the left one first on a tie
// (multiSelectByMerge).
func windowSubLimitStrict(c *compiler, plan *windowPlan, srcs []joinSource, stmt *SelectStmt) bool {
	if windowSubSelectPlanProved(c.pager, c, srcs, stmt, plan.calls, plan.subLimitCall) ||
		!plan.orderStrict && windowUnflattenedBodyProved(c.pager, srcs, stmt, plan.calls[plan.subLimitCall].spec) {
		return false
	}
	return plan.orderStrict || len(stmt.From) != 1 || !c.pager.windowScansByRowid(stmt, stmt.From[0], 0)
}

// windowScansByRowid is whether item reads, through its subqueries, tables
// with no index, one to a FROM clause.
func (p *ReadOnlyPager) windowScansByRowid(stmt *SelectStmt, item FromItem, depth int) bool {
	if depth > 8 {
		return false
	}
	body, _, _, ok := p.cSubqueryBody(item)
	if !ok || body == nil {
		tbl, ok := p.r37cOrdinaryBase(item)
		if !ok || tbl == nil {
			return false
		}
		idxs, _, ok := wherePlanIndexList(p, tbl, item.Table, "", false, stmt)
		return ok && len(idxs) == 1 && idxs[0].ipk
	}
	arms := []*SelectStmt{body}
	for _, a := range body.Compound {
		if a.Op != "UNION ALL" || a.Stmt == nil {
			return false
		}
		arms = append(arms, a.Stmt)
	}
	for _, arm := range arms {
		if len(arm.From) != 1 || !p.windowScansByRowid(stmt, arm.From[0], depth+1) {
			return false
		}
	}
	return true
}

// windowWherePushDown settles, for each window query in stmt's FROM clause
// whose subquery's LIMIT would move (windowSubSelectLimit), whether C copies a
// term of stmt's WHERE into it first. pushDownWhereTerms (select.c:5134) runs
// before the subquery is coded, and the term lands in the WHERE of the
// sub-select the window makes of its FROM clause, where restriction (19) then
// keeps the LIMIT in its subquery. Over t(id, a) with a=1 in rows 2-5 and 7-9,
//
//	SELECT group_concat(k) FROM (SELECT k, w, sum(k) OVER (PARTITION BY w ORDER BY k DESC)
//	  FROM (SELECT id k, a w FROM t LIMIT 6)) WHERE w=1
//
// is 5,4,3,2, and 9,8,7,5,4,3 under "WHERE k>0", which is not pushed: a term
// goes in only where every window has the one PARTITION BY and each column
// the term reads is one of its terms (pushDownWindowCheck, restriction (6)).
//
// A query a term is pushed into is marked to keep its LIMIT (winLimitStays).
// Where the answer is not known, and for a window query further down the FROM
// clause, which a term reaches once C has flattened what is between, the
// statement declines.
func (p *ReadOnlyPager) windowWherePushDown(stmt *SelectStmt) (*SelectStmt, error) {
	if p == nil || stmt == nil || len(stmt.Compound) != 0 {
		return stmt, nil
	}
	// The terms pushDownWhereTerms walks: the WHERE with the ON clauses
	// sqlite3ProcessJoin moved into it. A HAVING term may join them
	// (havingToWhere), and so may the WHERE of another subquery, flattened.
	conj := append(splitTopLevelAnd(stmt.Where), splitTopLevelAnd(stmt.Having)...)
	plain := stmt.Having == nil
	for _, it := range stmt.From {
		conj = append(conj, splitTopLevelAnd(it.On)...)
		plain = plain && (it.Join == JoinInner || it.Join == JoinCross) && len(it.Using) == 0 && !it.Natural &&
			it.GroupLen == 0 && len(it.NestedGroupSpan) == 0 && it.NestedGroupID == 0 && !it.UpdateTarget
		if len(stmt.From) > 1 {
			if sub, _, _, ok := p.cSubqueryBody(it); ok && sub != nil && !cHasWindow(sub) {
				conj = append(conj, sub.Where)
				plain = plain && sub.Where == nil
			}
		}
	}
	if len(conj) == 0 {
		return stmt, nil
	}
	unknown := fmt.Errorf("%w: window over a subquery whose LIMIT moves, under a WHERE C SQLite may push into it", errVDBEUnsupported)
	out := stmt
	for i, it := range stmt.From {
		body, cte, view, ok := p.cSubqueryBody(it)
		if !ok || body == nil {
			continue
		}
		if p.windowLimitBelow(body, cte, view, it.Table, &[]*SelectStmt{}) {
			return nil, unknown
		}
		if !p.windowLimitMayMove(body, cte, view, it.Table) {
			continue
		}
		if cte != nil && !cteUsedOnce(cte) {
			continue // select.c:8014: no push into a CTE used twice or MATERIALIZED
		}
		ex := it
		if it.Subquery == nil {
			if ex, ok = p.r38cExpandCTERef(it); !ok {
				ex, ok = p.r37cExpandViewRef(it)
			}
			if !ok || ex.Subquery == nil {
				return nil, unknown
			}
		}
		switch v := p.windowWherePushed(stmt, i, ex, conj, plain); {
		case v == winLimitStays && plain:
			continue
		case v != winLimitMoves:
			return nil, unknown
		}
		if out == stmt {
			cp := *stmt
			cp.From = append([]FromItem(nil), stmt.From...)
			out = &cp
		}
		kept := *ex.Subquery
		kept.winLimitStays = true
		ex.Subquery = &kept
		out.From[i] = ex
	}
	return out, nil
}

// windowBodyScope resolves names as body does, a FROM item's subquery: name's
// CTE, a view or an inline one. The caller runs what it returns to leave.
func (p *ReadOnlyPager) windowBodyScope(body *SelectStmt, cte *cteBinding, view bool, name string) func() {
	leave := func() {}
	switch {
	case cte != nil:
		leave = p.enterCTEBodyScope(name, cte)
	case view:
		leave = p.hideCTEScopes()
	}
	if len(body.CTEs) == 0 {
		return leave
	}
	pop := p.pushCTEScope(body.CTEs)
	return func() {
		pop()
		leave()
	}
}

// windowLimitMayMove is whether body is a window query whose subquery's LIMIT
// windowSubSelectLimit moves, or cannot tell.
func (p *ReadOnlyPager) windowLimitMayMove(body *SelectStmt, cte *cteBinding, view bool, name string) bool {
	if body.winLimitStays || len(body.Compound) != 0 || len(body.From) != 1 || !cHasWindow(body) {
		return false
	}
	defer p.windowBodyScope(body, cte, view, name)()
	lifted, err := p.windowSubSelectLimit(body)
	return err != nil || lifted != body
}

// windowLimitBelow is whether a window query whose LIMIT may move sits in a
// FROM clause under body.
func (p *ReadOnlyPager) windowLimitBelow(body *SelectStmt, cte *cteBinding, view bool, name string, seen *[]*SelectStmt) bool {
	if slices.Contains(*seen, body) { // a recursive CTE names itself
		return false
	}
	if *seen = append(*seen, body); len(*seen) > 64 {
		return true
	}
	defer p.windowBodyScope(body, cte, view, name)()
	arms := []*SelectStmt{body}
	for _, a := range body.Compound {
		if a.Stmt != nil {
			arms = append(arms, a.Stmt)
		}
	}
	for _, arm := range arms {
		for _, it := range arm.From {
			sub, subCTE, subView, ok := p.cSubqueryBody(it)
			if !ok || sub == nil {
				continue
			}
			if p.windowLimitMayMove(sub, subCTE, subView, it.Table) || p.windowLimitBelow(sub, subCTE, subView, it.Table, seen) {
				return true
			}
		}
	}
	return false
}

// windowWherePushed is whether pushDownWhereTerms copies one of conj, the
// terms of stmt's WHERE and ON clauses, into the window query item, FROM item
// i of stmt as an inline subquery: winLimitMoves where one certainly goes in,
// winLimitStays where none does.
func (p *ReadOnlyPager) windowWherePushed(stmt *SelectStmt, i int, item FromItem, conj []Expr, plain bool) int {
	body := item.Subquery
	if body.Limit != nil || body.LimitParam != nil { // (3)
		return winLimitStays
	}
	// Restriction (6a), and select.c:5153: every window has the first one's
	// PARTITION BY, which is not empty.
	var parts [][]Expr
	known := true
	var walk func(e Expr)
	walk = func(e Expr) {
		if x, isFunc := e.(FuncExpr); isFunc && x.Over != nil {
			spec, err := resolveWindowSpec(x.Over, body.Windows, 0)
			if err != nil || spec == nil {
				known = known && err == nil
				spec = &WindowSpec{}
			}
			parts = append(parts, spec.PartitionBy)
		}
		walkExprOperands(e, walk)
	}
	names := map[string]Expr{}
	star := false
	for _, sc := range body.Columns {
		if sc.Star {
			star = true
			continue
		}
		walk(sc.Expr)
		name := sc.Alias
		if col, isCol := sc.Expr.(ColumnExpr); !sc.HasAlias && isCol {
			name = col.Name
		} else if !sc.HasAlias {
			continue
		}
		key := r33sFoldIdent(name)
		if _, dup := names[key]; dup {
			known = false
		}
		names[key] = sc.Expr
	}
	for _, ot := range body.OrderBy {
		walk(ot.Expr)
	}
	if !known || len(parts) == 0 {
		return winLimitUnknown
	}
	unsure := false
	for _, pb := range parts {
		if len(pb) == 0 || len(pb) != len(parts[0]) {
			return winLimitStays
		}
		for k := range pb {
			a, aCol := pb[k].(ColumnExpr)
			b, bCol := parts[0][k].(ColumnExpr)
			switch {
			case aCol && bCol && a.Qualifier == "" && b.Qualifier == "" && a.Schema == "" && b.Schema == "":
				if !equalFoldName(a.Name, b.Name) {
					return winLimitStays
				}
			case !exprEqual(pb[k], parts[0][k]):
				unsure = true
			}
		}
	}
	if unsure {
		return winLimitUnknown
	}
	// A term "x = constant" turns x into the constant in every other term
	// (propagateConstants, tag-select-0330, ahead of the push-down), and one
	// left with no column goes in.
	fixed := map[string]int{}
	columns := func(e Expr) (out []string) {
		if !wherePlanWalkColumns(e, func(ce ColumnExpr) bool {
			out = append(out, r33sFoldIdent(ce.Name))
			return true
		}) {
			out = append(out, "") // a node not walked: any column
		}
		return out
	}
	for k, term := range conj {
		eq, isEq := term.(BinaryExpr)
		if !isEq || eq.Op != "=" && eq.Op != "==" {
			continue
		}
		for _, side := range [2][2]Expr{{eq.L, eq.R}, {eq.R, eq.L}} {
			if col, isCol := side[0].(ColumnExpr); isCol && len(columns(side[1])) == 0 {
				if _, dup := fixed[r33sFoldIdent(col.Name)]; dup {
					return winLimitUnknown
				}
				fixed[r33sFoldIdent(col.Name)] = k
			}
		}
	}
	itemName := item.Alias
	verdict := winLimitStays
	for k, term := range conj {
		v := p.windowTermPushed(term, body, parts[0], names, star, itemName, len(stmt.From) == 1)
		if v == winLimitStays {
			for _, name := range columns(term) {
				if at, isFixed := fixed[name]; isFixed && at != k || name == "" && len(fixed) != 0 {
					v = winLimitUnknown
				}
			}
		}
		switch v {
		case winLimitMoves:
			if !plain || p.fullColumnNames || p.shortColumnNamesOff {
				return winLimitUnknown
			}
			verdict = winLimitMoves
		case winLimitUnknown:
			return winLimitUnknown
		}
	}
	return verdict
}

// windowTermPushed is windowWherePushed for one term: it goes in where it
// reads this item alone (sqlite3ExprIsSingleTableConstraint) and every column
// it reads is a PARTITION BY term of BINARY collation
// (sqlite3ExprIsConstantOrGroupBy).
func (p *ReadOnlyPager) windowTermPushed(term Expr, body *SelectStmt, partition []Expr, names map[string]Expr, star bool, itemName string, alone bool) int {
	verdict := winLimitMoves
	settle := func(v int) {
		if verdict != winLimitStays && (v == winLimitStays || verdict == winLimitMoves) {
			verdict = v
		}
	}
	var walk func(e Expr)
	walk = func(e Expr) {
		switch x := e.(type) {
		case nil, LiteralExpr, ParamExpr:
		case ColumnExpr:
			if x.Schema != "" || x.Qualifier != "" && !equalFoldName(x.Qualifier, itemName) {
				settle(winLimitStays) // another table's
				return
			}
			def, named := names[r33sFoldIdent(x.Name)]
			switch {
			case !named && !star && x.Qualifier != "":
				settle(winLimitUnknown)
			case !named && !star:
				// A column of another FROM item or of an enclosing query, or
				// an alias of the statement's own result list.
				settle(winLimitUnknown)
			case !named:
				def = ColumnExpr{Name: x.Name}
				fallthrough
			default:
				if x.Qualifier == "" && !alone {
					settle(winLimitUnknown)
					return
				}
				if exprHasWindow(def) {
					settle(winLimitStays)
					return
				}
				col, isCol := def.(ColumnExpr)
				if !isCol {
					settle(winLimitUnknown)
					return
				}
				at := -1
				for k, pe := range partition {
					pc, ok := pe.(ColumnExpr)
					if !ok || !equalFoldName(pc.Name, col.Name) {
						continue
					}
					if pc.Qualifier != col.Qualifier || pc.Schema != col.Schema || at >= 0 {
						settle(winLimitUnknown)
						return
					}
					at = k
				}
				if at < 0 {
					settle(winLimitStays)
					return
				}
				syn := SelectStmt{Columns: []SelectColumn{{Expr: partition[at]}}, From: body.From}
				if len(body.CTEs) != 0 {
					settle(winLimitUnknown)
					return
				}
				if colls, ok := p.r41ArmCollations(&syn); !ok || len(colls) != 1 || colls[0] != "binary" {
					settle(winLimitUnknown)
				}
			}
		case BinaryExpr, UnaryExpr, IsNullExpr, BetweenExpr, CastExpr:
			walkExprOperands(e, walk)
		case InExpr:
			if x.Sub != nil {
				settle(winLimitUnknown)
				return
			}
			walkExprOperands(e, walk)
		default:
			settle(winLimitUnknown)
			walkExprOperands(e, walk)
		}
	}
	walk(term)
	return verdict
}
