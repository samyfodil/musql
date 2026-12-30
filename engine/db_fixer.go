package engine

import "slices"

// dbFixer is C's DbFixer (attach.c:466-631) for an object not in TEMP: every
// table a trigger's WHEN and steps or a view's body names -- each step's target,
// every FROM item of every SELECT, subquery and CTE body, the upsert's -- is
// bound to the object's own database (fixSelectCb, attach.c:485-527), so a TEMP
// table of the same name never shadows it. C pins the parsed tree at CREATE and
// at every schema load (sqlite3FinishTrigger, trigger.c:346; sqlite3CreateView,
// build.c:3032) and keeps the text as written. Here a trigger's body is pinned
// on a copy when it compiles, tr.body being shared, and a view's when its text
// is parsed (viewDefFromSchemaRow, CreateView).
//
// Two kinds of name are left unqualified, as each already resolves the way the
// pin would have it:
//   - one a WITH clause in scope binds. C pins it too, but a pinned item with no
//     written qualifier still matches a CTE first (select.c:5698-5707), while
//     here a qualified name never does;
//   - a table-valued function or eponymous table, which sqlite3LocateTable finds
//     whatever the database (build.c:425-449) and itemOwner never sends to TEMP.
type dbFixer struct{ schema string }

func (f dbFixer) step(bs triggerBodyStmt) triggerBodyStmt {
	switch {
	case bs.insert != nil:
		s := *bs.insert
		s.schema = f.schema
		ctes := f.with(nil, s.ctes)
		ctes = f.with(ctes, s.ownCTEs)
		s.ctes = f.cteBodies(s.ctes, ctes)
		s.selectStmt = f.sel(s.selectStmt, ctes)
		if s.rows != nil {
			s.rows = slices.Clone(s.rows)
			for i, row := range s.rows {
				s.rows[i] = f.exprs(row, ctes)
			}
		}
		s.upsert = f.upsert(s.upsert, ctes)
		bs.insert = &s
	case bs.update != nil:
		s := *bs.update
		s.schema = f.schema
		ctes := f.with(nil, s.ctes)
		s.ctes = f.cteBodies(s.ctes, ctes)
		s.sets = f.sets(s.sets, ctes)
		s.where = f.expr(s.where, ctes)
		s.from = f.from(s.from, ctes)
		bs.update = &s
	case bs.delete != nil:
		s := *bs.delete
		s.schema = f.schema
		ctes := f.with(nil, s.ctes)
		s.ctes = f.cteBodies(s.ctes, ctes)
		s.where = f.expr(s.where, ctes)
		bs.delete = &s
	case bs.sel != nil:
		bs.sel = f.sel(bs.sel, nil)
	}
	return bs
}

// trigger is tr with its WHEN and steps pinned, for a check that resolves them
// without compiling.
func (f dbFixer) trigger(tr *triggerMeta) *triggerMeta {
	cp := *tr
	cp.when = f.expr(tr.when, nil)
	cp.body = make([]triggerBodyStmt, len(tr.body))
	for i, bs := range tr.body {
		cp.body[i] = f.step(bs)
	}
	return &cp
}

// pinnedTrigger is tr as its own database's schema fix leaves it; a TEMP
// trigger is not pinned.
func (db *DB) pinnedTrigger(tr *triggerMeta) *triggerMeta {
	if tr.isTemp {
		return tr
	}
	return dbFixer{localSchemaOr(db.localSchema)}.trigger(tr)
}

// with returns ctes plus the names defs binds; ctes itself is not changed.
func (f dbFixer) with(ctes map[string]bool, defs []CTEDef) map[string]bool {
	if len(defs) == 0 {
		return ctes
	}
	next := make(map[string]bool, len(ctes)+len(defs))
	for k := range ctes {
		next[k] = true
	}
	for _, d := range defs {
		next[r33sFoldIdent(d.Name)] = true
	}
	return next
}

func (f dbFixer) cteBodies(defs []CTEDef, ctes map[string]bool) []CTEDef {
	if defs == nil {
		return nil
	}
	defs = slices.Clone(defs)
	for i := range defs {
		defs[i].Select = f.sel(defs[i].Select, ctes)
	}
	return defs
}

func (f dbFixer) sel(s *SelectStmt, ctes map[string]bool) *SelectStmt {
	if s == nil {
		return nil
	}
	c := *s
	ctes = f.with(ctes, c.CTEs)
	c.CTEs = f.cteBodies(c.CTEs, ctes)
	c.From = f.from(c.From, ctes)
	if c.Columns != nil {
		c.Columns = slices.Clone(c.Columns)
		for i := range c.Columns {
			c.Columns[i].Expr = f.expr(c.Columns[i].Expr, ctes)
		}
	}
	c.Where = f.expr(c.Where, ctes)
	c.GroupBy = f.exprs(c.GroupBy, ctes)
	c.Having = f.expr(c.Having, ctes)
	c.OrderBy = f.orders(c.OrderBy, ctes)
	if c.Windows != nil {
		c.Windows = slices.Clone(c.Windows)
		for i, w := range c.Windows {
			if w.Spec != nil {
				sp := *w.Spec
				sp.PartitionBy = f.exprs(sp.PartitionBy, ctes)
				sp.OrderBy = f.orders(sp.OrderBy, ctes)
				c.Windows[i].Spec = &sp
			}
		}
	}
	c.LimitParam = f.expr(c.LimitParam, ctes)
	c.OffsetParam = f.expr(c.OffsetParam, ctes)
	if c.Compound != nil {
		c.Compound = slices.Clone(c.Compound)
		for i := range c.Compound {
			c.Compound[i].Stmt = f.sel(c.Compound[i].Stmt, ctes)
		}
	}
	return &c
}

func (f dbFixer) from(items []FromItem, ctes map[string]bool) []FromItem {
	if items == nil {
		return nil
	}
	items = slices.Clone(items)
	for i := range items {
		it := &items[i]
		if it.Subquery != nil {
			it.Subquery = f.sel(it.Subquery, ctes)
		} else if it.Schema == "" && it.Table != "" && !it.TableFunc && !ctes[r33sFoldIdent(it.Table)] && !isEponymousVtabName(it.Table) {
			it.Schema = f.schema
		}
		it.NestedGroupSpan = f.from(it.NestedGroupSpan, ctes)
		it.On = f.expr(it.On, ctes)
		it.TableFuncArgs = f.exprs(it.TableFuncArgs, ctes)
	}
	return items
}

func (f dbFixer) upsert(u *upsertClause, ctes map[string]bool) *upsertClause {
	if u == nil {
		return nil
	}
	c := *u
	c.targetWhere = f.expr(c.targetWhere, ctes)
	c.sets = f.sets(c.sets, ctes)
	c.where = f.expr(c.where, ctes)
	c.next = f.upsert(c.next, ctes)
	return &c
}

func (f dbFixer) sets(as []assignment, ctes map[string]bool) []assignment {
	if as == nil {
		return nil
	}
	as = slices.Clone(as)
	for i := range as {
		as[i].expr = f.expr(as[i].expr, ctes)
	}
	return as
}

func (f dbFixer) orders(os []OrderTerm, ctes map[string]bool) []OrderTerm {
	if os == nil {
		return nil
	}
	os = slices.Clone(os)
	for i := range os {
		os[i].Expr = f.expr(os[i].Expr, ctes)
	}
	return os
}

func (f dbFixer) exprs(es []Expr, ctes map[string]bool) []Expr {
	if es == nil {
		return nil
	}
	es = slices.Clone(es)
	for i := range es {
		es[i] = f.expr(es[i], ctes)
	}
	return es
}

func (f dbFixer) expr(e Expr, ctes map[string]bool) Expr {
	if e == nil {
		return nil
	}
	return nfMapExpr(e, func(c ColumnExpr) Expr { return c }, func(s *SelectStmt) *SelectStmt { return f.sel(s, ctes) })
}
