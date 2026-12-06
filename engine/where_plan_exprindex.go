package engine

// Indexed expressions (XN_EXPR): which operand of a WHERE term, and which
// ORDER BY term, is a key column of an expression index.

// whereIdxExprs is, per FROM item, the expression key columns of every index
// on its table: what exprMightBeIndexed2 (whereexpr.c) walks. A constant
// expression is left out, as there.
type whereIdxExprs struct {
	jts    []joinedTable
	scopes []tableScope
	cv     *pcxConv
	loaded bool
	failed bool
	byTab  [][]*pcx
	any    bool
}

func newWhereIdxExprs(jts []joinedTable, scopes []tableScope) *whereIdxExprs {
	return &whereIdxExprs{jts: jts, scopes: scopes}
}

func (x *whereIdxExprs) load() {
	x.loaded = true
	if len(x.scopes) == 0 || x.scopes[0].planPager == nil {
		return
	}
	x.byTab = make([][]*pcx, len(x.scopes))
	for i := range x.scopes {
		if i >= len(x.jts) || x.jts[i].tbl == nil || x.jts[i].tbl.name == "" {
			continue
		}
		tbl := x.jts[i].tbl
		list, ok := x.scopes[0].planPager.forDB(x.scopes[i].dbIdx).tableIdxExprs(tbl)
		if ok && x.scopes[i].dbIdx != 0 {
			// A table of another database: the main one's catalog may hold
			// its indexes, or those of a table of the same name.
			var more []*pcx
			more, ok = x.scopes[0].planPager.tableIdxExprs(tbl)
			ok = ok && len(more) == 0 && len(list) == 0
		}
		if !ok {
			x.failed = true
			return
		}
		x.byTab[i] = list
		x.any = x.any || len(list) > 0
	}
}

// tableIdxExprs is the expression key columns of tbl's indexes, mirrored over
// tbl's own columns. ok is false for an index that does not parse.
func (p *ReadOnlyPager) tableIdxExprs(tbl *resolvedTable) ([]*pcx, bool) {
	if p == nil {
		return nil, false
	}
	rows, err := p.Schema()
	if err != nil {
		return nil, false
	}
	var out []*pcx
	var cv *pcxConv
	for i := range rows {
		r := &rows[i]
		if r.Type != "index" || r.SQL == "" || !equalFoldName(r.TblName, tbl.name) {
			continue
		}
		ix, perr := p.indexStmtOf(r.SQL)
		if perr != nil {
			return nil, false
		}
		for _, e := range ix.exprs {
			if e == nil || wherePlanExprIsConstant(e) {
				continue
			}
			if cv == nil {
				cv = wherePlanTableConv(tbl, tbl.name)
			}
			out = append(out, cv.conv(wherePlanSkipCollateAndLikely(e)))
		}
	}
	return out, true
}

// match is exprMightBeIndexed2 for e, an operand that is no column: the FROM
// item whose index holds e as a key column, with e mirrored for whereScanNext
// to compare again. tab is -1 for none. ok is false when the comparison
// (sqlite3ExprCompareSkip) cannot be answered for some indexed expression.
func (x *whereIdxExprs) match(e Expr) (tab int, px *pcx, ok bool) {
	if x == nil {
		return -1, nil, true
	}
	if !x.loaded {
		x.load()
	}
	if x.failed {
		return -1, nil, false
	}
	if !x.any || e == nil {
		return -1, nil, true
	}
	if x.cv == nil {
		x.cv = wherePlanTermConv(x.jts, x.scopes)
	}
	px = x.cv.conv(wherePlanSkipCollateAndLikely(e))
	tab = -1
	for i, list := range x.byTab {
		for _, ie := range list {
			switch pcxCompareParse(px, ie, i, false) {
			case 0:
				if tab < 0 {
					tab = i
				}
			case -1:
				return -1, nil, false
			}
		}
	}
	if tab < 0 {
		return -1, nil, true
	}
	return tab, px, true
}

// whereIdxExprAffinity is sqlite3ExprAffinity of an index's key expression.
func whereIdxExprAffinity(e Expr) affinity {
	for {
		switch x := e.(type) {
		case CollateExpr:
			e = x.X
		case CastExpr:
			return typeAffinity(x.Type)
		default:
			return affNone
		}
	}
}

// The answers of whereIsCoveringIndex (where.c:3831).
const (
	whereCovNone    uint8 = iota // not a covering index
	whereCovIdxOnly              // WHERE_IDX_ONLY
	whereCovExprIdx              // WHERE_EXPRIDX: scored as covering, the table kept open
)

// whereCoverCheck is CoveringIndexCheck (where.c:3757) over one statement:
// unidx is a column of the table the index does not hold, outside any indexed
// expression; expr is a use of an indexed expression. unknown is a node whose
// columns this walk cannot attribute.
type whereCoverCheck struct {
	jts    []joinedTable
	scopes []tableScope
	stmt   *SelectStmt
	cv     *pcxConv
	iTab   int
	idx    *whereIndexInfo

	unidx, expr, unknown bool
}

func (ck *whereCoverCheck) column(ce ColumnExpr) {
	tab, col, ok := wherePlanColumnRef(ck.jts, ck.scopes, ce)
	if !ok {
		if _, _, _, _, bound := wherePlanBoundOuter(ck.scopes, ce); bound {
			return // another cursor's
		}
		if ce.Qualifier == "" && selectAliasIndex(ck.stmt, ce.Name) >= 0 {
			return // a copy of a result expression, walked where it is written
		}
		ck.unknown = true
		return
	}
	if tab != ck.iTab {
		return
	}
	for _, c := range ck.idx.aiColumn {
		if c == col {
			return
		}
	}
	ck.unidx = true
}

// indexed is exprIsCoveredByIndex (where.c:3735): px is one of the index's
// expressions. A comparison with no answer also ends the descent.
func (ck *whereCoverCheck) indexed(px *pcx) bool {
	for j, ie := range ck.idx.exprPcxFull {
		if ie == nil || ck.idx.aiColumn[j] != xnExpr {
			continue
		}
		switch pcxCompareParse(px, ie, ck.iTab, false) {
		case 0:
			ck.expr = true
			return true
		case -1:
			ck.unknown = true
			return true
		}
	}
	return false
}

// walk is whereIsCoveringIndexWalkCallback (where.c:3779) under
// sqlite3WalkExpr. A column sqlite3ExprAnalyzeAggregates made TK_AGG_COLUMN
// still equals the index's (sqlite3ExprCompare, expr.c:6588).
func (ck *whereCoverCheck) walk(e Expr) {
	if e == nil || ck.unidx {
		return
	}
	switch x := e.(type) {
	case LiteralExpr, ParamExpr, groupKeyExpr, groupBareColExpr, groupAggExpr:
		return
	case whereFixedCol:
		ck.column(x.col)
		return
	case ColumnExpr:
		ck.column(x)
		return
	}
	if ck.indexed(ck.cv.conv(e)) {
		return // WRC_Prune
	}
	sub := func(s Expr) {
		// sqlite3WalkSelect descends: a name that leaves the subquery for
		// this item is its column there too, and an indexed expression over
		// such names is one here.
		if len(ck.scopes) == 0 || ck.scopes[0].planPager == nil {
			ck.unknown = true
			return
		}
		ok := wherePlanSubqueryNamesPruned(ck.scopes[0].planPager, s, func(ce ColumnExpr) bool {
			ck.column(ce)
			return true
		}, func(n Expr, outward func(ColumnExpr) bool) bool {
			cv := &pcxConv{
				col: func(ce ColumnExpr) (int, int, pcxColKind) {
					if outward(ce) {
						return ck.cv.col(ce)
					}
					return 0, 0, pcxColOther
				},
				notNull: func(ColumnExpr) bool { return false },
			}
			return ck.indexed(cv.conv(n))
		})
		if !ok {
			ck.unknown = true
		}
	}
	switch x := e.(type) {
	case UnaryExpr:
		ck.walk(x.X)
	case BinaryExpr:
		if x.row != nil {
			ck.unknown = true
			return
		}
		ck.walk(x.L)
		ck.walk(x.R)
	case IsNullExpr:
		ck.walk(x.X)
	case CollateExpr:
		ck.walk(x.X)
	case CastExpr:
		ck.walk(x.X)
	case BetweenExpr:
		ck.walk(x.X)
		ck.walk(x.Lo)
		ck.walk(x.Hi)
	case LikeExpr:
		ck.walk(x.X)
		ck.walk(x.Pattern)
		ck.walk(x.Escape)
	case GlobExpr:
		ck.walk(x.X)
		ck.walk(x.Pattern)
	case InExpr:
		ck.walk(x.X)
		if x.Sub != nil {
			sub(SubqueryExpr{Stmt: x.Sub})
		}
		for _, a := range x.List {
			ck.walk(a)
		}
	case CaseExpr:
		ck.walk(x.Base)
		for _, w := range x.Whens {
			ck.walk(w.When)
			ck.walk(w.Then)
		}
		ck.walk(x.Else)
	case FuncExpr:
		if x.Over != nil {
			ck.unknown = true
			return
		}
		for _, a := range x.Args {
			ck.walk(a)
		}
		ck.walk(x.Filter)
		for _, ob := range x.orderByExprs() {
			ck.walk(ob)
		}
	case SubqueryExpr, ExistsExpr:
		sub(e)
	default:
		ck.unknown = true
	}
}

// wherePlanExprIndexCover is whereIsCoveringIndex (where.c:3831) for every
// index of item iTab that holds an expression: the answer is left on the
// index for whereLoopAddBtree. onePass is a statement with no pSelect, whose
// index is never covering this way. ok is false when the walk cannot say.
func wherePlanExprIndexCover(jts []joinedTable, scopes []tableScope, stmt *SelectStmt, iTab int, idxs []whereIndexInfo, onePass bool) bool {
	var outExprs []Expr
	var outAlias []string
	listed := false
	for k := range idxs {
		idx := &idxs[k]
		if !idxHasExpr(idx) {
			continue
		}
		idx.isCovering = idx.schemaCovering
		idx.exprCovSet, idx.exprCov = true, whereCovNone
		if onePass || idx.isCovering {
			continue
		}
		ck := &whereCoverCheck{jts: jts, scopes: scopes, stmt: stmt, cv: wherePlanTermConv(jts, scopes), iTab: iTab, idx: idx}
		if len(stmt.Compound) > 0 || len(stmt.Windows) > 0 {
			ck.unknown = true
		}
		for i := range stmt.From {
			if len(stmt.From[i].TableFuncArgs) > 0 {
				ck.unknown = true
			}
		}
		for _, sc := range stmt.Columns {
			if !sc.Star {
				ck.walk(sc.Expr)
				continue
			}
			// "*" is every column of the items it names.
			if iTab < len(scopes) && (sc.StarQualifier == "" || equalFoldName(scopes[iTab].name, sc.StarQualifier)) {
				for c := range jts[iTab].tbl.cols {
					col := c
					if jts[iTab].tbl.cols[c].IsRowidAlias {
						col = xnRowid
					}
					found := false
					for _, x := range idx.aiColumn {
						found = found || x == col
					}
					if !found {
						ck.unidx = true
					}
				}
			}
		}
		ck.walk(stmt.Where)
		for i := range jts {
			ck.walk(jts[i].on)
		}
		ck.walk(stmt.Having)
		sortTerm := func(e Expr) {
			if !listed {
				var ok bool
				outExprs, outAlias, ok = wherePlanSelectListExprs(stmt, jts, scopes)
				if !ok {
					ck.unknown = true
				}
				listed = true
			}
			if r, ok := wherePlanResolveSortExpr(jts, scopes, e, outExprs, outAlias); ok {
				ck.walk(r)
			} else {
				ck.unknown = true
			}
		}
		for _, g := range stmt.GroupBy {
			sortTerm(g)
		}
		for _, ot := range stmt.OrderBy {
			sortTerm(ot.Expr)
		}
		switch {
		case ck.unidx:
		case ck.unknown:
			return false
		case ck.expr:
			idx.exprCov = whereCovExprIdx
		default:
			idx.exprCov = whereCovIdxOnly
		}
	}
	return true
}
