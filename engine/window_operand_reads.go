package engine

import "math"

// windowIntReals is how a window batch entry keeps a MEM_IntReal, the
// integral value of a REAL VIRTUAL generated column (windowRows.appendRow):
// reads[i] for value i, and guard, the scanned columns whose MEM_IntReal
// declines the row.
//
// sqlite3WindowRewrite codes one sub-select per distinct window, nested in
// first-appearance order: the outermost select runs the first window, its
// sub-select the next one, and the innermost scans the table. A window's
// operands are evaluated in the sub-select below it (window.c:1029-1047). In
// the innermost one a column reads as the MEM_IntReal itself, which the
// buffer's record stores as an integer, and nothing applies affinity on the
// way back out. In any other, the column is a REAL column of the next
// sub-select's buffer, read with OP_RealAffinity (sqlite3ColumnDefault), so
// the operand sees a plain REAL. Over g(k, a, b REAL AS (a)) holding a=1,2,3:
//
//	SELECT max(b) OVER (ORDER BY k), min(b) OVER () FROM g   -- 1.0 1 | 2.0 1 | 3.0 1
//	SELECT min(b) OVER (), max(b) OVER (ORDER BY k) FROM g   -- 1.0 1 | 1.0 2 | 1.0 3
//
// The outer select list reads every column through the buffer the same way,
// so a REAL column is stored as the REAL it reads as. Keys and FILTERs are
// only compared or tested, where an integer and the REAL it equals agree.
//
// Only a table's own column is known to hold a MEM_IntReal exactly where C
// holds one. A derived table's column may hold one C does not (an aggregate
// over a GROUP BY's sorter reads REAL there), so a MEM_IntReal reaching an
// operand from one declines, as does one from a subquery or an enclosing
// query. Outside the innermost select such a column that is not REAL reads
// as an integer, which an operand then computes over (y/2 is 0, not 0.5), so
// there a MEM_IntReal in a derived column an operand reads declines the row.
// When the windows cannot be told apart as C tells them, every operand is
// taken to be outside the innermost select and every argument declines.
type windowIntReals struct {
	reads []uint8
	guard []int
}

func windowIntRealPlan(plan *windowPlan, srcs []joinSource) *windowIntReals {
	payload := plan.nCols + len(srcs)
	ir := &windowIntReals{reads: make([]uint8, payload+plan.nOps)}
	derived := make([]bool, plan.nCols)
	for _, s := range srcs {
		for j, col := range s.tbl.cols {
			if k := s.scope.offset + j; k < plan.nCols {
				if col.Aff == affReal && !col.noRealRead {
					ir.reads[k] = winReadReal
				}
				derived[k] = s.tbl.name == ""
			}
		}
	}
	for i := range plan.projLifts {
		ir.reads[payload+i] = winReadDecline
	}
	guarded := make([]bool, plan.nCols)
	// operand guards the derived columns e reads when it is evaluated outside
	// the innermost select, and reports whether a MEM_IntReal in its value
	// can only have come from a table's own column.
	operand := func(e Expr, inner bool) bool {
		cols, known := windowOperandCols(e, plan)
		if !known {
			if !inner {
				copy(guarded, derived)
			}
			return false
		}
		own := true
		for _, c := range cols {
			if derived[c] {
				own = false
				guarded[c] = guarded[c] || !inner
			}
		}
		return own
	}
	order, ok := windowCallOrder(plan)
	classes, n, known := windowCClasses(plan.calls, order, plan.scopes)
	ok = ok && known
	for ci := range plan.calls {
		call := &plan.calls[ci]
		inner := ok && classes[ci] == n-1
		if call.spec != nil {
			for i, e := range call.spec.PartitionBy {
				if i < len(call.partCols) && call.partCols[i] >= 0 {
					operand(e, inner)
				}
			}
			for i, ot := range call.spec.OrderBy {
				if i < len(call.orderCols) && call.orderCols[i] >= 0 {
					operand(ot.Expr, inner)
				}
			}
		}
		if call.filterCol >= 0 {
			operand(call.filter, inner)
		}
		for j, col := range call.argCols {
			if col < 0 {
				continue
			}
			read := winReadDecline
			switch own := operand(call.args[j], inner); {
			case !own || !ok:
			case inner:
				read = winReadRecord
			default:
				read = winReadReal
			}
			ir.reads[payload+col] = read
		}
	}
	for i, g := range guarded {
		if g {
			ir.guard = append(ir.guard, i)
		}
	}
	return ir
}

// windowOperandCols is the scanned columns e reads, or known false when e
// reads anything else: a subquery, an enclosing query, a shape exprRefsOnly
// does not walk.
func windowOperandCols(e Expr, plan *windowPlan) (cols []int, known bool) {
	ctx := &evalCtx{tables: plan.scopes}
	known = exprRefsOnly(e, func(ce ColumnExpr) bool {
		found, idx, col, rowidTab, err := resolveColumnEx(ctx, ce)
		switch {
		case err != nil || found != ctx:
			return false
		case rowidTab >= 0:
			return true
		case col == nil || idx < 0 || idx >= plan.nCols:
			return false
		}
		cols = append(cols, idx)
		return true
	})
	return cols, known
}

// windowCallOrder is plan.calls' indices in the order C resolves them: the
// select list, then the ORDER BY, walked as sqlite3WalkExpr walks them, which
// reaches a LIKE or GLOB's pattern before its left operand (both are calls,
// like(pattern, x)). ok is false when some call was not reached.
func windowCallOrder(plan *windowPlan) (order []int, ok bool) {
	seen := make([]bool, len(plan.calls))
	var walk func(Expr)
	walk = func(e Expr) {
		switch x := e.(type) {
		case windowResultExpr:
			if x.idx < len(seen) && !seen[x.idx] {
				seen[x.idx] = true
				order = append(order, x.idx)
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
	for _, e := range plan.outs {
		walk(e)
	}
	for _, e := range plan.orderExprs {
		walk(e)
	}
	return order, len(order) == len(plan.calls)
}

// windowCClasses numbers each call's window in the given order, two calls
// sharing a number when sqlite3WindowLink would link them into one select:
// sqlite3WindowCompare without the FILTER, after sqlite3WindowUpdate has
// overridden the frame of the built-in window functions. ok is false when
// some pair is neither provably identical nor provably different.
func windowCClasses(calls []windowCall, order []int, scopes []tableScope) (classes []int, n int, ok bool) {
	classes = make([]int, len(calls))
	var heads []int
	for _, ci := range order {
		classes[ci] = -1
		for k, h := range heads {
			same, known := windowSameC(&calls[h], &calls[ci], scopes)
			if !known {
				return nil, 0, false
			}
			if same {
				classes[ci] = k
				break
			}
		}
		if classes[ci] < 0 {
			classes[ci] = len(heads)
			heads = append(heads, ci)
		}
	}
	return classes, len(heads), true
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
// larger integer compares by its spelling, which is gone.
func windowExprSameC(a, b Expr, scopes []tableScope) (same, known bool) {
	var t windowSameTally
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
		switch x.Val.Typ {
		case Null, Text:
			return true, true
		case Int:
			return true, x.Val.I >= 0 && x.Val.I <= math.MaxInt32
		}
		return false, false
	case UnaryExpr:
		y, ok := b.(UnaryExpr)
		if !ok || x.Op != y.Op {
			return false, false
		}
		return windowExprSameC(x.X, y.X, scopes)
	case BinaryExpr:
		y, ok := b.(BinaryExpr)
		if !ok || x.Op != y.Op {
			return false, false
		}
		t.add(windowExprSameC(x.L, y.L, scopes))
		t.add(windowExprSameC(x.R, y.R, scopes))
		return t.result()
	case CollateExpr:
		y, ok := b.(CollateExpr)
		if !ok || !equalFoldName(x.Name, y.Name) {
			return false, false
		}
		return windowExprSameC(x.X, y.X, scopes)
	case IsNullExpr:
		y, ok := b.(IsNullExpr)
		if !ok || x.Not != y.Not {
			return false, false
		}
		return windowExprSameC(x.X, y.X, scopes)
	}
	return false, false
}
