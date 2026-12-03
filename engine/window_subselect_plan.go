package engine

import "slices"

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
// the table by rowid the rows differ only by the sorts above the scan: the
// subquery's own ORDER BY, which C keeps under a window with no keys and
// deletes under one with keys (tag-select-0230), where this engine would still
// sort by it.
func windowSubSelectPlanProved(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt, calls []windowCall, inner int) bool {
	if p == nil || c == nil || c.outer != nil || c.rowOuter != nil || c.planWinner != nil ||
		len(srcs) != 1 || len(stmt.From) != 1 || srcs[0].derived == nil && srcs[0].cteItem == nil ||
		len(stmt.Compound) != 0 || len(stmt.GroupBy) != 0 || stmt.Having != nil || stmt.Where != nil ||
		selectIsAggregateQuery(stmt) || p.fullColumnNames || p.shortColumnNamesOff {
		return false
	}
	subp, ok := windowSubSelectStmt(stmt, calls, inner)
	if !ok {
		return false
	}
	sub := *subp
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
	own := SelectStmt{Columns: []SelectColumn{{Star: true}}, From: stmt.From}

	defer func(was bool) { p.r41Counting = was }(p.r41Counting)
	p.r41Counting = false
	plan := func(s *SelectStmt, lim *int64) (flat *SelectStmt, tbl *resolvedTable, ok bool) {
		flat = p.r41Flatten(s, true)
		if flat == s || len(flat.From) != 1 || len(flat.Compound) != 0 || len(flat.GroupBy) != 0 || flat.Distinct ||
			flat.Limit != nil || flat.LimitParam != nil || flat.Offset != nil || flat.OffsetParam != nil {
			return nil, nil, false
		}
		if lim != nil {
			// The LIMIT the flattener brought with the subquery, which C plans
			// the sub-select under (select.c:4695).
			cp := *flat
			cp.Limit = lim
			flat = &cp
		}
		it := flat.From[0]
		if tbl, ok = p.r37cOrdinaryBase(it); !ok || tbl == nil || tbl.withoutRowid {
			return nil, nil, false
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
		key, _, ok := wherePlanSingleTableIndexOrder(p, c, one, flat)
		return flat, tbl, ok && key == nil
	}
	cFlat, cTbl, ok := plan(&sub, stmt.winSubLimit)
	if !ok {
		return false
	}
	ownFlat, ownTbl, ok := plan(&own, nil)
	if !ok || cTbl != ownTbl && !equalFoldName(cTbl.name, ownTbl.name) ||
		!equalFoldName(cFlat.From[0].Schema, ownFlat.From[0].Schema) {
		return false
	}
	if len(sub.OrderBy) != 0 {
		return len(ownFlat.OrderBy) == 0
	}
	if len(cFlat.OrderBy) != len(ownFlat.OrderBy) {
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

// windowSubSelectStmt is the sub-select sqlite3WindowRewrite moves a window
// query's FROM and WHERE into (window.c:1002-1084), as the planner sees it:
// the columns the statement names, then the keys of calls[inner]'s window,
// which order it, and every window's arguments and filter.
func windowSubSelectStmt(stmt *SelectStmt, calls []windowCall, inner int) (*SelectStmt, bool) {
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
		case SubqueryExpr, ExistsExpr, InExpr:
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
		len(stmt.Compound) != 0 || len(stmt.GroupBy) != 0 || stmt.Having != nil || selectIsAggregateQuery(stmt) ||
		p.ReverseUnorderedSelects() {
		return false
	}
	for i := range srcs {
		if srcs[i].wherePlanOK || srcs[i].derived != nil || srcs[i].cteItem != nil || srcs[i].vtabItem != nil {
			return false
		}
	}
	if _, applies, _ := wherePlanExistsToJoin(p, c, srcs, stmt); applies {
		return false
	}
	sub, ok := windowSubSelectStmt(stmt, plan.calls, plan.levelHeads[len(plan.levelHeads)-1])
	if !ok {
		return false
	}
	sub.Limit = stmt.winSubLimit
	return markWherePlanJoin(p, c, srcs, sub)
}

// windowAutoIndexPossible is anchorAutoIndexPossible for a window query's
// FROM clause, asked of the items an automatic index would reorder. The left
// operand of a two-item LEFT JOIN is the outer loop (whereLoopAddAll), which
// takes none, and one over a table of a single column is that column and the
// rowid: a probe's rows in the order the scan has them.
func windowAutoIndexPossible(c *compiler, srcs []joinSource, scopes []tableScope, stmt *SelectStmt) bool {
	inner := append([]joinSource(nil), srcs...)
	if len(srcs) == 2 && !srcs[0].left && srcs[1].left && !srcs[0].rightOuter && !srcs[1].rightOuter {
		inner[0].tbl = nil
	}
	for i := range inner {
		if s := &inner[i]; s.tbl != nil && len(s.tbl.cols) == 1 && s.derived == nil && s.cteItem == nil && s.vtabItem == nil {
			s.tbl = nil
		}
	}
	return anchorAutoIndexPossible(c.pager, c, inner, scopes, stmt)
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
	var joins func(items []FromItem, depth int) bool
	joins = func(items []FromItem, depth int) bool {
		for _, it := range items {
			body, _, _, ok := p.cSubqueryBody(it)
			if !ok || body == nil {
				continue
			}
			if depth > 8 {
				return true
			}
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
		selectIsAggregateQuery(stmt) || p.ReverseUnorderedSelects() {
		return false
	}
	s := &srcs[0]
	if s.singlePlanOK || s.wherePlanOK || s.tbl == nil || s.derived != nil || s.cteItem != nil || s.vtabItem != nil {
		return false
	}
	if _, applies, _ := wherePlanExistsToJoin(p, c, srcs, stmt); applies {
		return false
	}
	sub, ok := windowSubSelectStmt(stmt, plan.calls, plan.levelHeads[len(plan.levelHeads)-1])
	if !ok {
		return false
	}
	sub.Limit = stmt.winSubLimit
	markWherePlanIndexEligibility(p, c, srcs, sub)
	return s.singlePlanOK
}
