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
		switch x.Op {
		case "-", "+", "~":
			return true
		case "NOT":
			// Not the NOT an empty IN list or "IS NOT TRUE" desugars to.
			_, lit := x.X.(LiteralExpr)
			c, isCase := x.X.(CaseExpr)
			return !lit && !(isCase && c.isBool)
		}
		return false
	case BinaryExpr:
		return x.row == nil && (isArithOp(x.Op) || cmpOp(x.Op) != "")
	case CollateExpr:
		return true
	case FuncExpr:
		return x.Over == nil && x.Filter == nil && len(x.OrderBy) == 0 && !x.CurrentTimeKw
	case CastExpr:
		return x.tok != "" || x.noTok
	case IsNullExpr:
		// C's parser folds a literal's test to a constant (sqlite3PExprIsNull).
		y := x.X
		for u, ok := y.(UnaryExpr); ok && (u.Op == "+" || u.Op == "-"); u, ok = y.(UnaryExpr) {
			y = u.X
		}
		_, lit := y.(LiteralExpr)
		return !lit
	case BetweenExpr:
		return true
	case InExpr:
		// One value is a comparison to C's parser, none a constant.
		return x.Sub == nil && len(x.List) > 1
	case CaseExpr:
		return x.iif == "" && !x.isBool && !x.nullRow
	}
	return false
}

// cmpOp is the comparison op names, "" for any other operator.
func cmpOp(op string) string {
	switch op {
	case "=", "==":
		return "="
	case "!=", "<>":
		return "!="
	case "<", "<=", ">", ">=":
		return op
	}
	return ""
}

// arithTermNode reports whether e, a sameTermNode node, is one of the
// arithmetic family notTermOp is stated against.
func arithTermNode(e Expr) bool {
	switch x := e.(type) {
	case UnaryExpr:
		return x.Op != "NOT"
	case BinaryExpr:
		return isArithOp(x.Op)
	case LiteralExpr, ColumnExpr, CollateExpr, FuncExpr:
		return true
	}
	return false
}

// termKids is e's operands in the order exprCompareTri compares them.
func termKids(e Expr) []Expr {
	switch x := e.(type) {
	case UnaryExpr:
		return []Expr{x.X}
	case BinaryExpr:
		return []Expr{x.L, x.R}
	case CollateExpr:
		return []Expr{x.X}
	case FuncExpr:
		return x.Args
	case CastExpr:
		return []Expr{x.X}
	case IsNullExpr:
		return []Expr{x.X}
	case BetweenExpr:
		return []Expr{x.X, x.Lo, x.Hi}
	case InExpr:
		return append([]Expr{x.X}, x.List...)
	case CaseExpr:
		var k []Expr
		if x.Base != nil {
			k = append(k, x.Base)
		}
		for _, w := range x.Whens {
			k = append(k, w.When, w.Then)
		}
		if x.Else != nil {
			k = append(k, x.Else)
		}
		return k
	}
	return nil
}

// withTermKids is e with its operands replaced by k, in termKids's order.
func withTermKids(e Expr, k []Expr) Expr {
	switch x := e.(type) {
	case UnaryExpr:
		x.X = k[0]
		return x
	case BinaryExpr:
		x.L, x.R = k[0], k[1]
		return x
	case CollateExpr:
		x.X = k[0]
		return x
	case FuncExpr:
		x.Args = k
		return x
	case CastExpr:
		x.X = k[0]
		return x
	case IsNullExpr:
		x.X = k[0]
		return x
	case BetweenExpr:
		x.X, x.Lo, x.Hi = k[0], k[1], k[2]
		return x
	case InExpr:
		x.X, x.List = k[0], k[1:]
		return x
	case CaseExpr:
		if x.Base != nil {
			x.Base, k = k[0], k[1:]
		}
		whens := make([]WhenClause, len(x.Whens))
		for i := range whens {
			whens[i] = WhenClause{When: k[0], Then: k[1]}
			k = k[2:]
		}
		x.Whens = whens
		if x.Else != nil {
			x.Else = k[0]
		}
		return x
	}
	return e
}

func isArithOp(op string) bool {
	switch op {
	case "+", "-", "*", "/", "%", "||", "&", "|", "<<", ">>":
		return true
	}
	return false
}

// notTermOp reports whether e's node is, in C, an operator no arithTermNode
// node ever is: a CAST, CASE, BETWEEN, IN, IS NULL, NOT, comparison or logical
// operator, subquery or variable. iif() is a function in C, so not its CASE.
// What C's parser folds to a constant is not: a literal's IS NULL, an AND
// with a false operand, and the NOT an empty IN list desugars to, which is
// TK_TRUEFALSE as "true" can be.
func notTermOp(e Expr) bool {
	switch x := e.(type) {
	case CastExpr, BetweenExpr, InExpr, ExistsExpr, SubqueryExpr, ParamExpr:
		return true
	case IsNullExpr:
		return sameTermNode(x)
	case CaseExpr:
		return x.iif == ""
	case UnaryExpr:
		_, lit := x.X.(LiteralExpr)
		return x.Op == "NOT" && !lit
	case BinaryExpr:
		return !isArithOp(x.Op) && !(x.Op == "AND" && andFoldsAtParse(x))
	}
	return false
}

// sameTermColumns calls fn on each column reference in e, reporting false if e
// holds a node exprCompareTri does not compare or fn turns a reference down.
func sameTermColumns(e Expr, fn func(ColumnExpr) bool) bool {
	if !sameTermNode(e) {
		return false
	}
	if x, ok := e.(ColumnExpr); ok {
		return fn(x)
	}
	for _, k := range termKids(e) {
		if !sameTermColumns(k, fn) {
			return false
		}
	}
	return true
}

// cNotForm is e as C's parser builds it: a negated BETWEEN or IN is a TK_NOT
// over it.
func cNotForm(e Expr) Expr {
	switch x := e.(type) {
	case BetweenExpr:
		if x.Not {
			x.Not = false
			return UnaryExpr{Op: "NOT", X: x}
		}
	case InExpr:
		if x.Not {
			x.Not = false
			return UnaryExpr{Op: "NOT", X: x}
		}
	}
	return e
}

// exprCompareTri is sqlite3ExprCompare (expr.c) of a result expression a with a
// resolved ORDER BY term b: triYes where C finds them equal, triNo only where
// it certainly does not. col compares a column reference with another or with
// a literal, as C does: by the table and column each resolved to, or as the
// string a double-quoted name nothing holds is.
func exprCompareTri(a, b Expr, col func(a, b Expr) tri) tri {
	if !sameTermNode(a) || !sameTermNode(b) {
		if sameTermNode(a) && arithTermNode(a) && notTermOp(b) || sameTermNode(b) && arithTermNode(b) && notTermOp(a) {
			return triNo
		}
		return triUnknown
	}
	a, b = cNotForm(a), cNotForm(b)
	_, aCol := a.(ColumnExpr)
	_, aLit := a.(LiteralExpr)
	res := triYes
	switch y := b.(type) {
	case ColumnExpr:
		if aCol || aLit {
			return col(a, b)
		}
		return triNo
	case LiteralExpr:
		x, ok := a.(LiteralExpr)
		switch {
		case aCol:
			return col(a, b)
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
		res = triOf(ok && x.Op == y.Op)
	case BinaryExpr:
		x, ok := a.(BinaryExpr)
		res = triOf(ok && (x.Op == y.Op || cmpOp(x.Op) != "" && cmpOp(x.Op) == cmpOp(y.Op)))
	case CollateExpr:
		x, ok := a.(CollateExpr)
		res = triOf(ok && equalFoldName(x.Name, y.Name))
	case FuncExpr:
		x, ok := a.(FuncExpr)
		switch {
		case !ok || !equalFoldName(x.Name, y.Name) || x.Distinct != y.Distinct || len(x.Args) != len(y.Args):
			return triNo
		case x.Star != y.Star:
			res = triUnknown // count() and count(*) both have no arguments
		}
	case CastExpr:
		// The type name is a token C compares byte for byte.
		x, ok := a.(CastExpr)
		res = triOf(ok && x.tok == y.tok)
	case IsNullExpr:
		x, ok := a.(IsNullExpr)
		res = triOf(ok && x.Not == y.Not)
	case BetweenExpr:
		_, ok := a.(BetweenExpr)
		res = triOf(ok)
	case InExpr:
		_, ok := a.(InExpr)
		res = triOf(ok)
	case CaseExpr:
		// The operand, then the WHEN, THEN and ELSE list.
		x, ok := a.(CaseExpr)
		res = triOf(ok && (x.Base == nil) == (y.Base == nil) && len(x.Whens) == len(y.Whens) && (x.Else == nil) == (y.Else == nil))
	default:
		return triUnknown
	}
	if res == triNo {
		return triNo
	}
	ka, kb := termKids(a), termKids(b)
	if len(ka) != len(kb) {
		return triNo
	}
	for i := range ka {
		res = triAnd(res, exprCompareTri(ka[i], kb[i], col))
	}
	return res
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
