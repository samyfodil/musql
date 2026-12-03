package engine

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
	if inner < 0 {
		levels := windowLevels(calls)
		if len(levels) != 1 {
			return false
		}
		inner = levels[0]
	}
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
	for _, call := range calls {
		for _, a := range call.args {
			operand(a)
		}
		if call.filter != nil {
			operand(call.filter)
		}
	}
	if !ok {
		return false
	}
	if len(sub.Columns) == 0 {
		sub.Columns = []SelectColumn{{Expr: LiteralExpr{Val: Value{Typ: Int, I: 0}}, Text: "0"}}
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
