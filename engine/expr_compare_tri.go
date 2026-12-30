package engine

import (
	"bytes"
	"math"
)

// sameTermNode reports whether exprCompareTri compares e's node: one whose
// parse is C's own node, with no desugaring in between.
func sameTermNode(e Expr) bool {
	switch x := e.(type) {
	case LiteralExpr:
		v := x.Val
		if x.deferredErr != "" || x.aff != affNone || x.materialized || x.coll != "" || v.Subtype != 0 {
			return false
		}
		switch v.Typ {
		case Int:
			return x.tok != "" || v.I >= 0 && v.I <= math.MaxInt32
		case Float:
			return x.tok != ""
		case Text, Null:
			return true
		}
		return false
	case ColumnExpr:
		return x.Schema == ""
	case UnaryExpr:
		return x.Op == "-" || x.Op == "+" || x.Op == "~"
	case BinaryExpr:
		return isArithOp(x.Op) && x.row == nil
	case CollateExpr:
		return true
	case FuncExpr:
		return x.Over == nil && x.Filter == nil && len(x.OrderBy) == 0 && !x.CurrentTimeKw
	}
	return false
}

func isArithOp(op string) bool {
	switch op {
	case "+", "-", "*", "/", "%", "||", "&", "|", "<<", ">>":
		return true
	}
	return false
}

// notTermOp reports whether e's node is, in C, an operator no sameTermNode node
// ever is: a CAST, CASE, BETWEEN, IN, IS NULL, NOT, comparison or logical
// operator, subquery or variable. Such a node certainly differs from one that
// sameTermNode accepts. iif() is a function in C, so not its CASE.
func notTermOp(e Expr) bool {
	switch x := e.(type) {
	case CastExpr, BetweenExpr, InExpr, IsNullExpr, ExistsExpr, SubqueryExpr, ParamExpr:
		return true
	case CaseExpr:
		return x.iif == ""
	case UnaryExpr:
		return x.Op == "NOT"
	case BinaryExpr:
		return !isArithOp(x.Op)
	}
	return false
}

// sameTermColumns calls fn on each column reference in e, reporting false if e
// holds a node exprCompareTri does not compare or fn turns a reference down.
func sameTermColumns(e Expr, fn func(ColumnExpr) bool) bool {
	if !sameTermNode(e) {
		return false
	}
	switch x := e.(type) {
	case ColumnExpr:
		return fn(x)
	case UnaryExpr:
		return sameTermColumns(x.X, fn)
	case BinaryExpr:
		return sameTermColumns(x.L, fn) && sameTermColumns(x.R, fn)
	case CollateExpr:
		return sameTermColumns(x.X, fn)
	case FuncExpr:
		for _, a := range x.Args {
			if !sameTermColumns(a, fn) {
				return false
			}
		}
	}
	return true
}

// exprCompareTri is sqlite3ExprCompare (expr.c) of a result expression a with a
// resolved ORDER BY term b: triYes where C finds them equal, triNo only where
// it certainly does not. col compares two column references as C does, by the
// table and column each resolved to.
func exprCompareTri(a, b Expr, col func(a, b ColumnExpr) tri) tri {
	if !sameTermNode(a) || !sameTermNode(b) {
		if sameTermNode(a) && notTermOp(b) || sameTermNode(b) && notTermOp(a) {
			return triNo
		}
		return triUnknown
	}
	ca, aCol := a.(ColumnExpr)
	switch y := b.(type) {
	case ColumnExpr:
		if !aCol {
			if _, lit := a.(LiteralExpr); lit && y.FallbackLiteral != nil {
				return triUnknown // a string, if it names no column
			}
			return triNo
		}
		return col(ca, y)
	case LiteralExpr:
		x, ok := a.(LiteralExpr)
		switch {
		case aCol && ca.FallbackLiteral != nil:
			return triUnknown // a string, if it names no column
		case !ok:
			return triNo
		case x.Val.Typ != y.Val.Typ || (x.tok == "") != (y.tok == ""):
			return triNo
		case x.tok != "":
			return triOf(x.tok == y.tok)
		case x.Val.Typ == Int:
			return triOf(x.Val.I == y.Val.I)
		case x.Val.Typ == Text:
			return triOf(bytes.Equal(x.Val.S, y.Val.S))
		}
		return triYes
	case UnaryExpr:
		x, ok := a.(UnaryExpr)
		if !ok || x.Op != y.Op {
			return triNo
		}
		return exprCompareTri(x.X, y.X, col)
	case BinaryExpr:
		x, ok := a.(BinaryExpr)
		if !ok || x.Op != y.Op {
			return triNo
		}
		return triAnd(exprCompareTri(x.L, y.L, col), exprCompareTri(x.R, y.R, col))
	case CollateExpr:
		x, ok := a.(CollateExpr)
		if !ok || !equalFoldName(x.Name, y.Name) {
			return triNo
		}
		return exprCompareTri(x.X, y.X, col)
	case FuncExpr:
		x, ok := a.(FuncExpr)
		switch {
		case !ok || !equalFoldName(x.Name, y.Name) || x.Distinct != y.Distinct:
			return triNo
		case x.Star != y.Star:
			return triUnknown // count() and count(*) both have no arguments
		case len(x.Args) != len(y.Args):
			return triNo
		}
		res := triYes
		for i := range x.Args {
			res = triAnd(res, exprCompareTri(x.Args[i], y.Args[i], col))
		}
		return res
	}
	return triUnknown
}

func triOf(b bool) tri {
	if b {
		return triYes
	}
	return triNo
}

func triAnd(a, b tri) tri {
	switch {
	case a == triNo || b == triNo:
		return triNo
	case a == triUnknown || b == triUnknown:
		return triUnknown
	}
	return triYes
}
