package engine

import "maps"

// joinFirstMatch is a DISTINCT's leave of its inner loops: no result or ORDER
// BY term reads a table bound from level on, so every further row those loops
// find for the same outer rows repeats the one just tested. C runs them all.
type joinFirstMatch struct {
	level   int
	patches []int
}

// distinctFirstMatch finds the innermost loops a DISTINCT may leave at their
// first row: plain inner-joined tables that exprs, the result and ORDER BY
// terms, do not read. Their tests and columns are ones that raise no error,
// so a row left unread could not have ended the statement, and the rank that
// picks a group's survivor orders the tables outside them first, so the first
// row stands for the rest.
func (c *compiler) distinctFirstMatch(stmt *SelectStmt, srcs []joinSource, plan joinPlan, deferred Expr, exprs []Expr) *joinFirstMatch {
	order := plan.execOrder
	if !stmt.Distinct || len(srcs) < 2 || len(order) != len(srcs) {
		return nil
	}
	for i := range srcs {
		if srcs[i].rightOuter {
			return nil
		}
	}
	best := srcs[0].distinctBest
	if best != nil && (best.last || best.sweep) {
		return nil
	}
	used := map[int]bool{}
	read := func(x ColumnExpr) bool {
		cursor, _, _, found, fb, hard := resolveInScopes(c.scopes, x, c.pager)
		if hard != nil || !found || fb.has {
			return false
		}
		used[cursor] = true
		return true
	}
	for _, e := range exprs {
		if !firstMatchExpr(e, true, read) {
			return nil
		}
	}
	resultUsed := maps.Clone(used)
	test := func(e Expr) bool { return e == nil || firstMatchExpr(e, false, read) }
	if !test(deferred) {
		return nil
	}
	level := len(srcs)
	for level > 1 {
		s := &srcs[order[level-1]]
		if resultUsed[s.scope.cursor] || s.left || s.tbl == nil || s.derived != nil || s.cteItem != nil || s.vtabItem != nil ||
			s.catalogScope != scopeAny || len(s.memberScopes) != 0 || hasGeneratedCols(s.tbl.cols) || !test(s.on) {
			break
		}
		ok := true
		if level-1 < len(plan.buckets) {
			for _, cj := range plan.buckets[level-1] {
				ok = ok && test(cj)
			}
		}
		if !ok {
			break
		}
		level--
	}
	if level == len(srcs) {
		return nil
	}
	if best != nil {
		levelOf := make([]int, len(srcs))
		for l, i := range order {
			levelOf[i] = l
		}
		inner := false
		for _, i := range best.src {
			if i < 0 || i >= len(srcs) {
				return nil
			}
			if levelOf[i] >= level {
				inner = true
			} else if inner {
				return nil
			}
		}
	}
	return &joinFirstMatch{level: level}
}

// firstMatchExpr reports whether e is built of columns read accepts and of
// nodes whose value depends on nothing else. Without calls it also raises no
// error: no function, and only comparisons, logic and arithmetic.
func firstMatchExpr(e Expr, calls bool, read func(ColumnExpr) bool) bool {
	switch x := e.(type) {
	case LiteralExpr, ParamExpr:
		return true
	case ColumnExpr:
		return !x.UsingRepr && !x.UsingPinned && x.Schema == "" && read(x)
	case UnaryExpr:
		return firstMatchExpr(x.X, calls, read)
	case BinaryExpr:
		if !calls {
			switch x.Op {
			case "=", "==", "!=", "<>", "<", "<=", ">", ">=", "AND", "OR", "IS", "IS NOT", "+", "-", "*", "/", "%":
			default:
				return false
			}
		}
		return firstMatchExpr(x.L, calls, read) && firstMatchExpr(x.R, calls, read)
	case CastExpr:
		return firstMatchExpr(x.X, calls, read)
	case CollateExpr:
		return firstMatchExpr(x.X, calls, read)
	case IsNullExpr:
		return firstMatchExpr(x.X, calls, read)
	case BetweenExpr:
		return firstMatchExpr(x.X, calls, read) && firstMatchExpr(x.Lo, calls, read) && firstMatchExpr(x.Hi, calls, read)
	case FuncExpr:
		name := r33sFoldIdent(x.Name)
		if !calls || x.Over != nil || x.Filter != nil || isAggregateCall(x) || nonConstantFuncs[name] || udfNonDeterministic(name) {
			return false
		}
		for _, a := range x.walkArgs() {
			if !firstMatchExpr(a, calls, read) {
				return false
			}
		}
		return true
	case CaseExpr:
		if x.Base != nil && !firstMatchExpr(x.Base, calls, read) {
			return false
		}
		for _, w := range x.Whens {
			if !firstMatchExpr(w.When, calls, read) || !firstMatchExpr(w.Then, calls, read) {
				return false
			}
		}
		return x.Else == nil || firstMatchExpr(x.Else, calls, read)
	}
	return false
}

// emitFirstMatchLeave ends a DISTINCT's row at bodyEnd, where the row has been
// tested: the loops joinFirstMatch names are left. It returns where a row that
// failed a test goes instead, the next row of the innermost loop.
func (c *compiler) emitFirstMatchLeave() int {
	if fm := c.firstMatch; fm != nil {
		fm.patches = append(fm.patches, c.emit(Instruction{Op: OpGoto}))
	}
	return c.here()
}
