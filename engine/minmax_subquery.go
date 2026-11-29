package engine

// minMaxSubqueryLimit returns stmt with its FROM subquery limited to one row
// when C SQLite would leave that subquery's co-routine after its first row, or
// the SAME pointer when it would not.
//
// C runs "SELECT max(a) FROM (SELECT a FROM u ORDER BY a DESC)" with the
// subquery as a co-routine and hands the WHERE loop minMaxQuery's "ORDER BY a
// DESC". wherePathMatchSubqueryOB (where.c) finds that ORDER BY satisfied by
// the subquery's own -- same column, same direction, same NULL placement, which
// a co-routine cannot run in reverse -- and sqlite3WhereMinMaxOptEarlyOut leaves
// the loop after the first AggStep. That first row is the answer: NULLs sort
// last in both orders the match accepts (max's DESC, and min's BIGNULL ASC,
// "NULLS LAST"), so the aggregate is NULL only when every row is, and the
// query's other columns read that same row.
//
// A derived table here is materialized whole before the outer query reads it,
// so the early exit is the subquery's LIMIT 1. Narrower than C: no WHERE on the
// outer query (C stops at the first row passing it), and a subquery with no
// LIMIT, no compound, no "*", and an ORDER BY that names its result column by
// ordinal, alias or the same expression. Nothing is mutated.
func minMaxSubqueryLimit(stmt *SelectStmt) *SelectStmt {
	if stmt == nil || stmt.Where != nil || len(stmt.From) != 1 || len(stmt.Compound) != 0 ||
		len(stmt.Windows) != 0 || cHasWindow(stmt) {
		return stmt
	}
	it := stmt.From[0]
	sub := it.Subquery
	if sub == nil || it.Table != "" || it.TableFunc || it.On != nil || len(it.Using) != 0 {
		return stmt
	}
	mm, name, arg := wherePlanMinMaxQuery(stmt)
	if !mm {
		return stmt
	}
	col, ok := arg.(ColumnExpr)
	if !ok || col.Schema != "" || (col.Qualifier != "" && !equalFoldName(col.Qualifier, it.Alias)) {
		return stmt
	}
	if len(sub.Compound) != 0 || len(sub.OrderBy) == 0 || sub.ValuesArms != 0 || sub.Limit != nil ||
		sub.Offset != nil || sub.LimitParam != nil || sub.OffsetParam != nil {
		return stmt
	}
	j := minMaxSubqueryColumn(sub, col.Name)
	if j < 0 || minMaxSubqueryOrderColumn(sub, sub.OrderBy[0].Expr) != j {
		return stmt
	}
	// minMaxQuery's sortFlags: max is DESC, min is ASC with KEYINFO_ORDER_BIGNULL
	// (a subquery column can be NULL). The subquery's first term must carry the
	// same: DESC with NULLs last, or ASC NULLS LAST.
	o := sub.OrderBy[0]
	if o.NullsFirst() || o.Desc != equalFoldName(name, "max") {
		return stmt
	}
	one := int64(1)
	nsub := *sub
	nsub.Limit = &one
	nstmt := *stmt
	nstmt.From = []FromItem{it}
	nstmt.From[0].Subquery = &nsub
	return &nstmt
}

// minMaxSubqueryColumn is the index of sub's result column the outer query
// reads as name: its alias, or the name of a bare column, written once.
func minMaxSubqueryColumn(sub *SelectStmt, name string) int {
	found := -1
	for i, c := range sub.Columns {
		if c.Star {
			return -1
		}
		n := c.Alias
		if n == "" {
			if x, ok := c.Expr.(ColumnExpr); ok {
				n = x.Name
			}
		}
		if equalFoldName(n, name) {
			if found >= 0 {
				return -1
			}
			found = i
		}
	}
	return found
}

// minMaxSubqueryOrderColumn is the result column an ORDER BY term of sub
// sorts by, as resolveOrderByTermToExprList finds it: an ordinal, then a
// result alias, then a result expression equal to the term. -1 when the term
// is none of these.
func minMaxSubqueryOrderColumn(sub *SelectStmt, e Expr) int {
	if n, ok := orderByOrdinal(e); ok {
		if n >= 1 && int(n) <= len(sub.Columns) {
			return int(n) - 1
		}
		return -1
	}
	if x, ok := e.(ColumnExpr); ok && x.Qualifier == "" && x.Schema == "" {
		for i, c := range sub.Columns {
			if c.Alias != "" && equalFoldName(c.Alias, x.Name) {
				return i
			}
		}
	}
	for i, c := range sub.Columns {
		if exprEqual(c.Expr, e) || minMaxSameColumn(sub, c.Expr, e) {
			return i
		}
	}
	return -1
}

// minMaxSameColumn reports whether a and b name the same column of sub's one
// FROM item, each bare or qualified by that item's name: "ORDER BY u.a" sorts
// by the result column "a" of "SELECT a FROM u".
func minMaxSameColumn(sub *SelectStmt, a, b Expr) bool {
	x, okA := a.(ColumnExpr)
	y, okB := b.(ColumnExpr)
	if !okA || !okB || len(sub.From) != 1 || sub.From[0].GroupLen > 0 || sub.From[0].NestedGroupSpan != nil ||
		x.Schema != "" || y.Schema != "" || !equalFoldName(x.Name, y.Name) {
		return false
	}
	name := sub.From[0].Alias
	if name == "" {
		name = sub.From[0].Table
	}
	return (x.Qualifier == "" || equalFoldName(x.Qualifier, name)) && (y.Qualifier == "" || equalFoldName(y.Qualifier, name))
}
