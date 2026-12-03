package engine

// selectIndexFree reports whether every row source stmt reaches, at any depth,
// is a plain table that carries no index. whereLoopAddBtree (where.c) builds
// loops only from the indexes of the tables in the FROM it plans, so C codes
// such a statement exactly as it would in a database holding no index at all,
// whatever the flattener does with it first. Over-inclusive: a name is checked
// as a schema object and as a CTE both, and anything unresolved refuses.
//
// Must be called with the CTE scope that resolves stmt's FROM active.
func (p *ReadOnlyPager) selectIndexFree(stmt *SelectStmt) bool {
	if p == nil || stmt == nil {
		return false
	}
	rows, err := p.Schema()
	if err != nil {
		return false
	}
	w := indexFreeWalk{p: p, rows: rows, declared: map[string]bool{}, seen: map[*cteBinding]bool{}}
	return w.sel(stmt)
}

type indexFreeWalk struct {
	p        *ReadOnlyPager
	rows     []SchemaRow
	declared map[string]bool
	seen     map[*cteBinding]bool
	views    map[string]bool
}

func (w *indexFreeWalk) sel(s *SelectStmt) bool {
	if s == nil {
		return true
	}
	for _, d := range s.CTEs {
		if name := r33sFoldIdent(d.Name); !w.declared[name] {
			w.declared[name] = true
			defer delete(w.declared, name)
		}
	}
	for _, d := range s.CTEs {
		if !w.sel(d.Select) {
			return false
		}
	}
	for i := range s.From {
		if !w.from(&s.From[i]) {
			return false
		}
	}
	for _, sc := range s.Columns {
		if !w.expr(sc.Expr) {
			return false
		}
	}
	for _, g := range s.GroupBy {
		if !w.expr(g) {
			return false
		}
	}
	for _, ot := range s.OrderBy {
		if !w.expr(ot.Expr) {
			return false
		}
	}
	for _, nw := range s.Windows {
		if !w.window(nw.Spec) {
			return false
		}
	}
	for _, arm := range s.Compound {
		if !w.sel(arm.Stmt) {
			return false
		}
	}
	return w.expr(s.Where) && w.expr(s.Having) && w.expr(s.LimitParam) && w.expr(s.OffsetParam)
}

func (w *indexFreeWalk) from(it *FromItem) bool {
	if it.TableFunc || !w.expr(it.On) {
		return false
	}
	if it.Subquery != nil {
		return w.sel(it.Subquery)
	}
	if it.Table == "" {
		return it.GroupLen > 0
	}
	scope := fromItemScope(*it)
	found := false
	if it.Schema != "" {
		if ok, err := w.p.qualifierResolvesLocally(it.Schema); err != nil || !ok {
			return false
		}
	} else {
		if w.declared[r33sFoldIdent(it.Table)] {
			found = true
		}
		if b, ok := w.p.lookupCTE(it.Table); ok {
			found = true
			if !w.seen[b] {
				w.seen[b] = true
				leave := w.p.enterCTEBodyScope(it.Table, b)
				ok := w.sel(b.core)
				leave()
				if !ok {
					return false
				}
			}
		}
	}
	for i := range w.rows {
		r := &w.rows[i]
		if !scope.accepts(r.Temp) {
			continue
		}
		switch {
		case r.Type == "index" && equalFoldName(r.TblName, it.Table):
			return false
		case r.Type == "table" && equalFoldName(r.Name, it.Table):
			if isCreateVirtualTableSQL(r.SQL) {
				return false
			}
			found = true
		case r.Type == "view" && equalFoldName(r.Name, it.Table):
			key := scopeCacheKey(scope, it.Table)
			if w.views[key] {
				found = true
				continue
			}
			pcv, ok, err := w.p.sharedViewDefIn(scope, it.Table)
			if err != nil || !ok || pcv == nil {
				return false
			}
			if w.views == nil {
				w.views = map[string]bool{}
			}
			w.views[key] = true
			leave := w.p.hideCTEScopes()
			ok = w.sel(pcv.selectStmt)
			leave()
			if !ok {
				return false
			}
			found = true
		}
	}
	return found
}

func (w *indexFreeWalk) window(spec *WindowSpec) bool {
	if spec == nil {
		return true
	}
	for _, e := range spec.PartitionBy {
		if !w.expr(e) {
			return false
		}
	}
	for _, ot := range spec.OrderBy {
		if !w.expr(ot.Expr) {
			return false
		}
	}
	if spec.Frame != nil {
		return w.expr(spec.Frame.Start.Offset) && w.expr(spec.Frame.End.Offset)
	}
	return true
}

func (w *indexFreeWalk) expr(e Expr) bool {
	switch x := e.(type) {
	case nil, LiteralExpr, ParamExpr, ColumnExpr:
		return true
	case SubqueryExpr:
		return w.sel(x.Stmt)
	case ExistsExpr:
		return w.sel(x.Stmt)
	case MatchExpr:
		return w.expr(x.X) && w.expr(x.Pattern)
	case InExpr:
		if !w.sel(x.Sub) {
			return false
		}
	case FuncExpr:
		if !w.window(x.Over) {
			return false
		}
	case UnaryExpr, BinaryExpr, IsNullExpr, BetweenExpr, LikeExpr, GlobExpr, CollateExpr, CastExpr, CaseExpr, RowExpr:
	default:
		return false
	}
	ok := true
	walkExprOperands(e, func(sub Expr) {
		ok = ok && w.expr(sub)
	})
	return ok
}
