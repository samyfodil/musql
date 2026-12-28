package engine

import (
	"maps"
	"math"
	"slices"
)

// C's generate_series omits every constraint its xBestIndex consumes
// (series.c: "omit = !SQLITE_SERIES_CONSTRAINT_VERIFY || i>=3", and VERIFY is
// 0), and xFilter reads the value with sqlite3_value_numeric_type and
// sqlite3_value_int64. So "WHERE value = '5'" finds the row 5, though the
// column has no affinity and 5 = '5' is false; "value > '3'" and
// "value BETWEEN '3' AND '6'" read their bounds as numbers. This engine tests
// every WHERE conjunct again over the rows the module made, which for those
// bounds answered nothing (#138).
//
// So a constraint C consumes is rewritten, here, into a test that holds on
// exactly the rows seriesFilter makes from it, and every other conjunct is
// tested as written, as C tests it. The module is offered the consumed
// constraints alone, so it narrows the series by nothing C does not.
//
// Which constraints C consumes is worked out the way seriesBestIndex walks
// them, in the order sqlite3WhereBegin builds them: the WHERE's conjuncts, the
// call's arguments, then the virtual terms exprAnalyze adds, walking the
// conjuncts from the last -- a BETWEEN's ">=" and "<=", an OR's combined
// comparison (whereCombineDisjuncts) and its IN (exprAnalyzeOrTerm). The
// rowid is the value. A column whose constraints C may or may not be able to
// use (a bound reading this statement's own FROM) is left as it is. A consumed
// IN runs the series once for every value of it (vtab_in_loop.go).

const (
	seriesValueBoundFn = "\x00series_value_bound"
	seriesIntBoundFn   = "\x00series_int_bound"
	seriesStepBoundFn  = "\x00series_step_bound"
)

// seriesColRowid is the rowid, which seriesBestIndex constrains as value.
const seriesColRowid = -1

var seriesOpBit = [...]int{VtabEQ: seriesValueEq, VtabGT: seriesValueGT, VtabLE: seriesValueLE, VtabLT: seriesValueLT, VtabGE: seriesValueGE}

// isSeriesBoundFn reports one of the series bound functions, which are
// deterministic and raise no error.
func isSeriesBoundFn(name string) bool {
	return name == seriesValueBoundFn || name == seriesIntBoundFn || name == seriesStepBoundFn
}

// seriesValueBound is the bound seriesFilter reads from "value op v", as an
// INTEGER: the value an equality selects, the smallest value a lower bound
// lets through, or the largest an upper bound does. NULL when it lets nothing
// through.
func seriesValueBound(v Value, op VtabOp) Value {
	if v.Typ == Null {
		return v
	}
	lo, hi, ok := seriesValueRange(seriesOpBit[op], []Value{v})
	switch {
	case !ok:
		return Value{}
	case op == VtabLE || op == VtabLT:
		return Value{Typ: Int, I: hi}
	}
	return Value{Typ: Int, I: lo}
}

// seriesIntBound is a start, stop or step bound as seriesFilter reads it:
// sqlite3_value_int64, and a step of 0 as 1.
func seriesIntBound(v Value, step bool) Value {
	if v.Typ == Null {
		return v
	}
	n := seriesInt(v)
	if step && n == 0 {
		n = 1
	}
	return Value{Typ: Int, I: n}
}

type seriesTermKind int

const (
	seriesTermReal    seriesTermKind = iota
	seriesTermArg                    // a call argument
	seriesTermBetween                // a BETWEEN's ">=" (half 0) or "<=" (half 1)
	seriesTermOr                     // an OR's combined comparison, not its child
	seriesTermOrIn                   // an OR's IN, its only child
)

// seriesTerm is one constraint seriesBestIndex walks, on column col.
type seriesTerm struct {
	kind     seriesTermKind
	conj     int // the conjunct it is or comes from; -1 for an argument
	half     int
	col      int
	op       VtabOp
	is       bool // "IS", which only value takes as an equality
	commuted bool // the column is the right operand as written
	colX     Expr
	rhs      Expr
	list     []Expr      // an IN of two values or more
	sub      *SelectStmt // an IN (SELECT ...)
	known    bool        // usable, or not, before the statement runs
	loop     bool        // an IN, which C runs the series once for each value of
}

// seriesScope resolves a generate_series item's columns.
type seriesScope struct {
	cols  []columnInfo
	name  string
	rowid bool // an unqualified rowid is this item's
	known func(Expr) bool
	// sub is what an IN subquery gives its loop, false for one that no loop
	// can take its values from.
	sub func(*SelectStmt) (inSubquery, bool)
	// rows are the IN subqueries that read another row: their values are
	// computed where that row is current (vtabInRowsFn).
	rows map[*SelectStmt]bool
}

func (s seriesScope) column(e Expr) (int, bool) {
	if ci, ok := vtabColMatch(e, s.cols, s.name); ok {
		return ci, true
	}
	c, ok := e.(ColumnExpr)
	if !ok || !isRowidAliasName(c.Name) {
		return 0, false
	}
	if c.Qualifier == "" {
		return seriesColRowid, s.rowid
	}
	return seriesColRowid, equalFoldName(c.Qualifier, s.name)
}

// comparison is e as a constraint, column on the left.
func (s seriesScope) comparison(e Expr) (seriesTerm, bool) {
	b, ok := e.(BinaryExpr)
	if !ok {
		return seriesTerm{}, false
	}
	op, ok := binaryToVtabOp(b.Op)
	is := false
	if !ok && b.Op == "IS" {
		if l, isLit := b.R.(LiteralExpr); isLit && l.Val.Typ == Null {
			return seriesTerm{}, false // "x IS NULL", TK_ISNULL
		}
		op, ok, is = VtabEQ, true, true
	}
	if !ok {
		return seriesTerm{}, false
	}
	if ci, ok := s.column(b.L); ok {
		return seriesTerm{col: ci, op: op, is: is, colX: b.L, rhs: b.R, known: s.known(b.R)}, true
	}
	if ci, ok := s.column(b.R); ok {
		return seriesTerm{col: ci, op: flipVtabOp(op), is: is, commuted: true, colX: b.R, rhs: b.L, known: s.known(b.L)}, true
	}
	return seriesTerm{}, false
}

// real is conjunct e as a constraint: a comparison or an IN.
func (s seriesScope) real(e Expr) (seriesTerm, bool) {
	in, ok := e.(InExpr)
	if !ok {
		return s.comparison(e)
	}
	ci, ok := s.column(in.X)
	if !ok || in.Not || in.Sub == nil && len(in.List) == 0 {
		return seriesTerm{}, false
	}
	t := seriesTerm{col: ci, op: VtabEQ, colX: in.X, known: true}
	for _, v := range in.List {
		t.known = t.known && s.known(v)
	}
	switch {
	case in.Sub != nil:
		sub, ok := s.sub(in.Sub)
		t.sub, t.loop, t.known = in.Sub, ok, ok && len(sub.reads) == 0
	case len(in.List) == 1:
		t.rhs = in.List[0]
	default:
		t.list, t.loop = in.List, true
	}
	return t, true
}

// terms is every constraint on the item, in C's order, or false for a WHERE
// whose virtual terms are not worked out here.
func (s seriesScope) terms(conj []Expr, args int) ([]seriesTerm, bool) {
	var terms []seriesTerm
	for j, e := range conj {
		if t, ok := s.real(e); ok {
			t.kind, t.conj = seriesTermReal, j
			terms = append(terms, t)
		}
	}
	hidden := hiddenColIndices(s.cols)
	for ai := 0; ai < args && ai < len(hidden); ai++ {
		terms = append(terms, seriesTerm{kind: seriesTermArg, conj: -1, col: hidden[ai], op: VtabEQ, known: true})
	}
	for j := len(conj) - 1; j >= 0; j-- {
		switch x := conj[j].(type) {
		case BetweenExpr:
			if ci, ok := s.column(x.X); ok && !x.Not {
				for h, rhs := range []Expr{x.Lo, x.Hi} {
					op := []VtabOp{VtabGE, VtabLE}[h]
					terms = append(terms, seriesTerm{kind: seriesTermBetween, conj: j, half: h, col: ci, op: op, colX: x.X, rhs: rhs, known: s.known(rhs)})
				}
			}
		case BinaryExpr:
			if x.Op != "OR" {
				continue
			}
			ts, ok := s.orTerms(j, x)
			if !ok {
				return nil, false
			}
			terms = append(terms, ts...)
		}
	}
	return terms, true
}

// orTerms is the virtual terms exprAnalyzeOrTerm adds for OR conjunct j: for
// two disjuncts, a comparison combined from each pair of their subterms, then
// an IN when every disjunct is "col = x" on one column.
func (s seriesScope) orTerms(j int, e Expr) ([]seriesTerm, bool) {
	ors := splitTopLevelOr(e)
	var out []seriesTerm
	if len(ors) == 2 {
		a, okA := s.subterms(ors[0])
		b, okB := s.subterms(ors[1])
		if !okA || !okB {
			return nil, false
		}
		for _, x := range a {
			for _, y := range b {
				if t, ok := seriesCombine(x, y); ok {
					t.kind, t.conj = seriesTermOr, j
					out = append(out, t)
				}
			}
		}
	}
	in := seriesTerm{kind: seriesTermOrIn, conj: j, op: VtabEQ, known: true}
	for i, d := range ors {
		t, ok := s.comparison(d)
		if !ok || t.op != VtabEQ || t.is || i > 0 && t.col != in.col {
			return out, true
		}
		// The IN would convert what a disjunct compares (whereexpr.c:891).
		if aff, ok := seriesExprAffinity(t.rhs); !ok {
			in.known = false
		} else if aff != affNone && aff != seriesColAffinity(t.col) {
			return out, true
		}
		in.col, in.colX, in.known = t.col, t.colX, in.known && t.known
		in.list = append(in.list, t.rhs)
	}
	in.loop = true
	return append(out, in), true
}

// subterms is a disjunct's terms as whereNthSubterm walks them: its
// conjuncts, then the halves of each BETWEEN among them, from the last.
func (s seriesScope) subterms(d Expr) ([]seriesTerm, bool) {
	parts := splitTopLevelAnd(d)
	var out []seriesTerm
	for _, p := range parts {
		if b, ok := p.(BinaryExpr); ok && b.Op == "OR" {
			return nil, false
		}
		if t, ok := s.comparison(p); ok && !t.is {
			out = append(out, t)
		}
	}
	for k := len(parts) - 1; k >= 0; k-- {
		if b, ok := parts[k].(BetweenExpr); ok && !b.Not {
			if ci, ok := s.column(b.X); ok {
				out = append(out,
					seriesTerm{col: ci, op: VtabGE, colX: b.X, rhs: b.Lo, known: s.known(b.Lo)},
					seriesTerm{col: ci, op: VtabLE, colX: b.X, rhs: b.Hi, known: s.known(b.Hi)})
			}
		}
	}
	return out, true
}

// seriesCombine is whereCombineDisjuncts: "x op1 y OR x op2 y" as one
// comparison, when both are equalities or bounds on the same side.
func seriesCombine(a, b seriesTerm) (seriesTerm, bool) {
	if a.col != b.col || a.commuted != b.commuted || !exprEqual(a.rhs, b.rhs) {
		return seriesTerm{}, false
	}
	bit := func(op VtabOp) int { return [...]int{VtabEQ: 1, VtabLT: 2, VtabLE: 4, VtabGT: 8, VtabGE: 16}[op] }
	e := bit(a.op) | bit(b.op)
	if e&^7 != 0 && e&^25 != 0 {
		return seriesTerm{}, false
	}
	t := a
	if e&(e-1) != 0 {
		t.op = VtabGE
		if e&6 != 0 {
			t.op = VtabLE
		}
	}
	return t, true
}

func seriesColAffinity(col int) affinity {
	switch col {
	case seriesColValue:
		return affNone
	case seriesColRowid:
		return affInteger
	}
	return affNumeric
}

// seriesExprAffinity is sqlite3ExprAffinity for an expression whose affinity
// needs no schema, or false.
func seriesExprAffinity(e Expr) (affinity, bool) {
	switch x := e.(type) {
	case CollateExpr:
		return seriesExprAffinity(x.X)
	case LiteralExpr, CastExpr:
		return exprAffinity(nil, e), true
	case ColumnExpr, SubqueryExpr:
		return affNone, false
	}
	return affNone, true
}

// seriesTake is which of terms seriesBestIndex consumes (series.c:753-842):
// for value the last equality, or else the last lower and the last upper
// bound; for start, stop and step the last equality.
func seriesTake(terms []seriesTerm, skip func(seriesTerm) bool) []int {
	low, high := -1, -1
	eq := false
	input := map[int]int{}
	for k, t := range terms {
		if skip(t) {
			continue
		}
		switch t.col {
		case seriesColValue, seriesColRowid:
			switch t.op {
			case VtabEQ:
				eq, low, high = true, k, -1
			case VtabGE, VtabGT:
				if !eq {
					low = k
				}
			case VtabLE, VtabLT:
				if !eq {
					high = k
				}
			}
		default:
			if t.op == VtabEQ && !t.is {
				input[t.col] = k
			}
		}
	}
	var out []int
	for _, k := range append([]int{low, high}, slices.Collect(maps.Values(input))...) {
		if k >= 0 {
			out = append(out, k)
		}
	}
	return out
}

// bound is consumed constraint t as a test that holds on exactly the rows
// seriesFilter makes from it.
func (t seriesTerm) bound() Expr {
	switch {
	case t.col == seriesColStart || t.col == seriesColStop:
		return BinaryExpr{Op: "=", L: t.colX, R: seriesBoundExpr(seriesIntBoundFn, t.rhs, VtabEQ)}
	case t.col == seriesColStep:
		return BinaryExpr{Op: "=", L: t.colX, R: seriesBoundExpr(seriesStepBoundFn, t.rhs, VtabEQ)}
	}
	op := "="
	switch t.op {
	case VtabGE, VtabGT:
		op = ">="
	case VtabLE, VtabLT:
		op = "<="
	}
	return BinaryExpr{Op: op, L: t.colX, R: seriesBoundExpr(seriesValueBoundFn, t.rhs, t.op)}
}

// loopCall is consumed IN t as the module runs it: once for every distinct
// value of its right-hand side, keyed with the IN's affinity (sqlite3CodeRhsOfIN:
// the column's for a list, exprINAffinity's for a subquery).
func (t seriesTerm) loopCall(s seriesScope) Expr {
	col, aff, coll := t.col, seriesColAffinity(t.col), ""
	if col == seriesColRowid {
		col = seriesColValue
	}
	if t.sub != nil {
		sub, _ := s.sub(t.sub)
		coll = sub.coll
		aff = cCompareAffinity(aff, true, sub.aff, sub.isCol)
		if seriesOuterValue(t.sub, s.known) {
			// Its one row's one value, read like a list's.
			return vtabInLoopCall(col, aff, coll, []Expr{t.sub.Columns[0].Expr}, nil, false)
		}
		if s.rows[t.sub] {
			return vtabInLoopCall(col, aff, coll, []Expr{FuncExpr{Name: vtabInRowsFn, Args: []Expr{SubqueryExpr{Stmt: t.sub}}}}, nil, false)
		}
	}
	return vtabInLoopCall(col, aff, coll, t.list, t.sub, false)
}

// seriesBoundExpr is bound e read through conversion fn: a literal read here,
// so a constant bound stays a constant the series' native loop can take, and
// anything else through fn, at run time.
func seriesBoundExpr(fn string, e Expr, op VtabOp) Expr {
	if v, ok := seriesLiteral(e); ok {
		switch fn {
		case seriesValueBoundFn:
			v = seriesValueBound(v, op)
		default:
			v = seriesIntBound(v, fn == seriesStepBoundFn)
		}
		return LiteralExpr{Val: v}
	}
	args := []Expr{e}
	if fn == seriesValueBoundFn {
		args = append(args, LiteralExpr{Val: Value{Typ: Int, I: int64(op)}})
	}
	return FuncExpr{Name: fn, Args: args}
}

func seriesLiteral(e Expr) (Value, bool) {
	switch x := e.(type) {
	case LiteralExpr:
		return x.Val, true
	case UnaryExpr:
		l, ok := x.X.(LiteralExpr)
		switch {
		case !ok || x.Op != "-":
		case l.Val.Typ == Float:
			return Value{Typ: Float, F: -l.Val.F}, true
		case l.Val.Typ == Int && l.Val.I != math.MinInt64:
			return Value{Typ: Int, I: -l.Val.I}, true
		}
	}
	return Value{}, false
}

var seriesTrue = LiteralExpr{Val: Value{Typ: Int, I: 1}}

// seriesPlan is what one generate_series item makes of the conjuncts.
type seriesPlan struct {
	it        *FromItem
	at        map[int]Expr    // conjunct j as the WHERE tests it
	loops     map[int]Expr    // conjunct j as the module is offered it, a consumed IN
	halves    map[[2]int]Expr // a BETWEEN half the module is offered in its place
	blank     map[int]bool    // a conjunct the module is not offered
	blankHalf map[[2]int]bool
	extra     []Expr // consumed virtual terms the WHERE tests besides
}

// seriesItemPlan is the plan for it, or false when it changes nothing.
func seriesItemPlan(it *FromItem, conj []Expr, rowid bool, known func(Expr) bool, sub func(*SelectStmt) (inSubquery, bool), rows map[*SelectStmt]bool) (seriesPlan, bool, error) {
	vcols, _, err := seriesModule{}.Connect(nil)
	if err != nil {
		return seriesPlan{}, false, nil
	}
	cols := make([]columnInfo, len(vcols))
	for i, c := range vcols {
		cols[i] = columnInfo{Name: c.Name, Hidden: c.Hidden}
	}
	name := it.Alias
	if name == "" {
		name = it.Table
	}
	s := seriesScope{cols: cols, name: name, rowid: rowid, known: known, sub: sub, rows: rows}
	terms, ok := s.terms(conj, len(it.TableFuncArgs))
	if !ok {
		return seriesPlan{}, false, nil
	}
	// The rowid is value's: a column with a constraint whose usability, or
	// whose rows, cannot be told here is left whole. An IN alone on an input
	// is used or the plan refused (series.c:867).
	slot := func(col int) int {
		if col == seriesColRowid {
			return seriesColValue
		}
		return col
	}
	on := map[int]int{}
	for _, t := range terms {
		on[slot(t.col)]++
	}
	unknown := map[int]bool{}
	for _, t := range terms {
		if !t.known && !(t.loop && slot(t.col) != seriesColValue && on[t.col] == 1) {
			unknown[slot(t.col)] = true
		}
	}
	skip := func(t seriesTerm) bool { return unknown[slot(t.col)] }
	pl := seriesPlan{it: it, at: map[int]Expr{}, loops: map[int]Expr{}, halves: map[[2]int]Expr{}, blank: map[int]bool{}, blankHalf: map[[2]int]bool{}}
	taken := map[int]bool{}
	for _, k := range seriesTake(terms, skip) {
		taken[k] = true
	}
	both := map[int]int{}
	for k, t := range terms {
		if t.kind == seriesTermArg || skip(t) {
			continue
		}
		if !taken[k] {
			switch t.kind {
			case seriesTermReal:
				pl.blank[t.conj] = true
			case seriesTermBetween:
				pl.blankHalf[[2]int{t.conj, t.half}] = true
			}
			continue
		}
		switch t.kind {
		case seriesTermReal, seriesTermOrIn:
			if t.loop {
				// C tests it no more: the module made every row from it.
				pl.at[t.conj], pl.loops[t.conj] = seriesTrue, t.loopCall(s)
				continue
			}
			pl.at[t.conj] = t.bound()
		case seriesTermBetween:
			pl.halves[[2]int{t.conj, t.half}] = t.bound()
			both[t.conj]++
		case seriesTermOr:
			pl.extra = append(pl.extra, t.bound())
		}
	}
	// A BETWEEN is tested again unless both its halves are consumed.
	for j, n := range both {
		if n == 2 {
			b := conj[j].(BetweenExpr)
			b.Lo = pl.halves[[2]int{j, 0}].(BinaryExpr).R
			b.Hi = pl.halves[[2]int{j, 1}].(BinaryExpr).R
			pl.at[j] = b
			continue
		}
		for h := range 2 {
			if e, ok := pl.halves[[2]int{j, h}]; ok {
				pl.extra = append(pl.extra, e)
			}
		}
	}
	if len(pl.at) == 0 && len(pl.extra) == 0 && len(pl.blank) == 0 && len(pl.blankHalf) == 0 {
		return seriesPlan{}, false, nil
	}
	return pl, true, nil
}

// seriesBoundConjuncts is stmt with every constraint a generate_series in srcs
// consumes tested as C's series makes its rows, and those sources' tvfWhere
// offering the module the consumed constraints alone. It is stmt itself when
// there is none. A series on the right of a LEFT JOIN consumes its own ON's
// (vtabInputClause).
func seriesBoundConjuncts(p *ReadOnlyPager, c *compiler, stmt *SelectStmt, srcs []joinSource) (*SelectStmt, error) {
	if stmt == nil || !slices.ContainsFunc(srcs, func(s joinSource) bool { return s.vtabSeries }) {
		return stmt, nil
	}
	saved := c.scopes
	c.scopes = joinScopes(srcs)
	defer func() { c.scopes = saved }()
	own := map[string]bool{}
	for _, it := range stmt.From {
		if it.Alias != "" {
			own[r33sFoldIdent(it.Alias)] = true
		}
		if it.Table != "" {
			own[r33sFoldIdent(it.Table)] = true
		}
	}
	known := func(e Expr) bool {
		return exprRefsOnly(e, func(c ColumnExpr) bool { return c.Qualifier != "" && !own[r33sFoldIdent(c.Qualifier)] })
	}
	rows := map[*SelectStmt]bool{}
	sub := func(s *SelectStmt) (inSubquery, bool) {
		in, ok := c.inSubquery(s)
		if ok && !rows[s] {
			// One that compiles with no enclosing scope reads nothing outside
			// it. Another gives the one value, when it is no more than that
			// (seriesOuterValue), or else its rows, run for each row it reads.
			_, err := compileSubProgram(p, s, nil)
			rows[s] = err != nil && !seriesOuterValue(s, known)
		}
		return in, ok
	}
	plan := func(clause Expr, items []int) (Expr, error) {
		return seriesBoundClause(clause, srcs, items, func(it *FromItem, conj []Expr) (seriesPlan, bool, error) {
			return seriesItemPlan(it, conj, len(stmt.From) == 1, known, sub, rows)
		})
	}
	var inWhere []int
	for i := range srcs {
		if !srcs[i].vtabSeries {
			continue
		}
		clause, own := vtabInputClause(srcs, i, stmt)
		if !own {
			inWhere = append(inWhere, i)
		} else if srcs[i].left && clause != nil && !hasRightOuter(joinedTablesFor(srcs)) {
			on, err := plan(clause, []int{i})
			if err != nil {
				return nil, err
			}
			srcs[i].on = on
		}
	}
	if stmt.Where != nil && len(inWhere) > 0 {
		where, err := plan(stmt.Where, inWhere)
		if err != nil {
			return nil, err
		}
		s2 := *stmt
		s2.Where = where
		stmt = &s2
	}
	for i := range srcs {
		if it := srcs[i].vtabItem; srcs[i].vtabSeries && len(srcs[i].vtabRowIn) > 0 {
			it.tvfWhere = append(it.tvfWhere[:len(it.tvfWhere):len(it.tvfWhere)], srcs[i].vtabRowIn...)
		}
	}
	return stmt, nil
}

// seriesBoundClause is clause with every constraint the series among srcs at
// items consume tested as C's series makes its rows, their tvfWhere rewritten.
func seriesBoundClause(clause Expr, srcs []joinSource, items []int, plan func(*FromItem, []Expr) (seriesPlan, bool, error)) (Expr, error) {
	conj := splitTopLevelAnd(clause)
	var betweens []int
	for j, e := range conj {
		if b, ok := e.(BetweenExpr); ok && !b.Not {
			betweens = append(betweens, j)
		}
	}
	var plans []seriesPlan
	at := map[int]Expr{}
	var extra []Expr
	for _, i := range items {
		it := srcs[i].vtabItem
		if len(it.tvfWhere) != len(conj)+2*len(betweens) {
			continue
		}
		pl, ok, err := plan(it, conj)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for j, e := range pl.at {
			if _, dup := at[j]; dup {
				return clause, nil // two series consume it: neither's bound is it
			}
			at[j] = e
		}
		extra = append(extra, pl.extra...)
		plans = append(plans, pl)
	}
	if len(plans) == 0 {
		return clause, nil
	}
	out := slices.Clone(conj)
	for j, e := range at {
		out[j] = e
	}
	out = append(out, extra...)
	for _, pl := range plans {
		tvf := slices.Clone(out[:len(conj)])
		for j, e := range pl.it.tvfWhere[:len(conj)] {
			// An IN the clause tests again (vtabInputTerms).
			if _, isLoop := vtabInLoopList(e); isLoop {
				tvf[j] = e
			}
		}
		for j := range pl.blank {
			tvf[j] = seriesTrue
		}
		for j, e := range pl.at {
			tvf[j] = e
		}
		for j, e := range pl.loops {
			tvf[j] = e
		}
		for _, j := range betweens {
			b := conj[j].(BetweenExpr)
			for h, half := range []Expr{BinaryExpr{Op: ">=", L: b.X, R: b.Lo}, BinaryExpr{Op: "<=", L: b.X, R: b.Hi}} {
				k := [2]int{j, h}
				switch e, ok := pl.halves[k]; {
				case ok:
					half = e
				case pl.blankHalf[k]:
					half = seriesTrue
				}
				tvf = append(tvf, half)
			}
		}
		pl.it.tvfWhere = append(tvf, extra...)
	}
	return andConjuncts(out), nil
}

// seriesOuterValue reports a subquery that is one value computed from what
// known accepts: a FROM-less SELECT of one column, with no clause that could
// drop its one row.
func seriesOuterValue(s *SelectStmt, known func(Expr) bool) bool {
	return s != nil && len(s.From) == 0 && len(s.CTEs) == 0 && len(s.Compound) == 0 && s.Where == nil &&
		len(s.GroupBy) == 0 && s.Having == nil && len(s.OrderBy) == 0 && s.Limit == nil && s.Offset == nil &&
		s.LimitParam == nil && s.OffsetParam == nil && !s.Distinct && s.ValuesArms == 0 && len(s.Windows) == 0 &&
		len(s.Columns) == 1 && !s.Columns[0].Star && known(s.Columns[0].Expr)
}
