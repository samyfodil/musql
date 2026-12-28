package engine

import (
	"fmt"
	"slices"
)

// C takes a table-valued function's input from every equality the statement
// puts on the hidden column, wherever it is written: a WHERE conjunct, a
// conjunct of an inner join's ON (sqlite3ProcessJoin moves it to the WHERE),
// the function's own ON when it is the right side of a LEFT JOIN, "col IN
// (...)", which xBestIndex sees as an equality and which runs the function once
// for each value, an OR of equalities (exprAnalyzeOrTerm makes it an IN) and a
// row value's IN (exprAnalyze makes it one term a column).
//
// vtabInputTerms puts them all where buildVtabConstraints reads: the item's
// tvfWhere. The statement's own clauses keep every term it rewrites, so each
// row is tested again as written; that is exact because the hidden column
// reads back the input the row came from, and a module whose column does not
// (a non-TEXT JSON, a number tokenized) refuses the value where the constraint
// is not marked Omitted.

// vtabInputCols is the columns of module mod whose equalities are the
// function's inputs: its hidden ones, and fts3tokenize's input, which C does
// not hide.
func vtabInputCols(mod VtabModule, cols []columnInfo) []int {
	if _, ok := mod.(fts3TokModule); ok {
		return []int{fts3TokColInput}
	}
	return hiddenColIndices(cols)
}

// vtabInputTerms is called on a statement's resolved sources before anything
// reads their ON clauses or its WHERE. It returns stmt, or a copy whose WHERE
// took what C moves there.
func vtabInputTerms(p *ReadOnlyPager, c *compiler, stmt *SelectStmt, srcs []joinSource) (*SelectStmt, error) {
	if !slices.ContainsFunc(srcs, func(s joinSource) bool { return len(s.vtabInputs) > 0 }) {
		return stmt, nil
	}
	saved := c.scopes
	c.scopes = joinScopes(srcs)
	defer func() { c.scopes = saved }()
	reduceRightJoin(srcs, stmt)
	stmt = vtabInputJoins(c, stmt, srcs)
	for i := range srcs {
		s := &srcs[i]
		if len(s.vtabInputs) == 0 {
			continue
		}
		if err := vtabInputMissed(srcs, i, stmt.Where, false); err != nil {
			return nil, err
		}
		clause, own := vtabInputClause(srcs, i, stmt)
		if own {
			s.vtabItem.tvfWhere = vtabWhereTerms(clause)
			s.vtabOmitCandidate = 0
		}
		if clause == nil {
			continue
		}
		if err := vtabInputSource(c, s, splitTopLevelAnd(clause), rightJoinItem(srcs) >= 0); err != nil {
			return nil, err
		}
		if s.vtabInputRequired {
			if err := vtabInputNeeds(c, srcs, i); err != nil {
				return nil, err
			}
		}
	}
	return stmt, nil
}

// vtabInputClause is the clause whose conjuncts C offers source i: the WHERE,
// or (own) nothing but its own ON where an outer join NULL-extends its rows or
// has it on the left of a RIGHT JOIN (constraintCompatibleWithOuterJoin).
func vtabInputClause(srcs []joinSource, i int, stmt *SelectStmt) (clause Expr, own bool) {
	own = srcs[i].left || srcs[i].rightOuter ||
		slices.ContainsFunc(srcs[i+1:], func(s joinSource) bool { return s.rightOuter })
	if own {
		return srcs[i].on, true
	}
	return stmt.Where, false
}

// vtabInputMissed refuses the input of source i that C reads and this engine
// does not, or not at the same time: that of a RIGHT JOIN's own table, whose
// WHERE C takes away for the join and gives back for its unmatched rows
// (sqlite3WhereRightJoinLoop), and one from an ON inside a parenthesized group,
// or left where it is by vtabInputJoins. A source to the left of a RIGHT JOIN
// is given nothing but its own ON by C too, and has no rows without an input,
// but for generate_series, which C refuses without a START.
func vtabInputMissed(srcs []joinSource, i int, where Expr, group bool) error {
	s := &srcs[i]
	if !s.vtabInputRequired || len(s.vtabItem.TableFuncArgs) > 0 {
		return nil
	}
	gives := func(e Expr) bool { return slices.ContainsFunc(splitTopLevelAnd(e), s.vtabInputEach) }
	right := slices.ContainsFunc(srcs[i:], func(s joinSource) bool { return s.rightOuter })
	missed := s.rightOuter && gives(s.on) || right && (s.rightOuter || s.vtabSeries) && gives(where)
	for k := range srcs {
		inner := !srcs[k].left && (right && s.vtabSeries && k != i || !right && !srcs[k].rightOuter)
		missed = missed || (group || inner) && gives(srcs[k].on)
	}
	if !missed {
		return nil
	}
	return fmt.Errorf("%w: %s() takes its input from the clause of a join this engine does not read it from", errVDBEUnsupported, s.vtabItem.Table)
}

// vtabInputJoins moves to the WHERE what C has there when it plans and a
// function's input may come from: the conjuncts of an inner join's ON that name
// an input, and the ON of a function a WHERE term makes an inner join's
// (sqlite3ExprImpliesNonNullRow, tag-select-0220).
func vtabInputJoins(c *compiler, stmt *SelectStmt, srcs []joinSource) *SelectStmt {
	if len(srcs) < 2 || len(srcs) != len(stmt.From) || groupPresent(srcs) {
		return stmt
	}
	names := func(e Expr, i int) bool {
		found := false
		r41WalkQ(e, func(x Expr) {
			if ce, ok := x.(ColumnExpr); ok && !found {
				cur, col, _, bound, _, hard := resolveInScopes(c.scopes, ce, c.pager)
				found = hard == nil && bound && slices.ContainsFunc(srcs, func(s joinSource) bool {
					return s.scope.cursor == cur && slices.Contains(s.vtabInputs, col) && (i < 0 || srcs[i].scope.cursor == cur)
				})
			}
		}, func(*SelectStmt) bool { return true })
		return found
	}
	var moved []Expr
	from := stmt.From
	set := func(i int, join JoinKind, on []Expr) {
		if len(moved) == 0 {
			from = slices.Clone(from)
		}
		srcs[i].left, srcs[i].on = false, andConjuncts(on)
		from[i].Join, from[i].On = join, srcs[i].on
	}
	first := 0 // past the last RIGHT JOIN, which keeps the ON of what it joins
	for i := range srcs {
		if srcs[i].rightOuter {
			first = i + 1
		}
	}
	for i := first; i < len(srcs); i++ {
		if srcs[i].on == nil || srcs[i].left {
			continue
		}
		var stay, move []Expr
		for _, e := range splitTopLevelAnd(srcs[i].on) {
			if names(e, -1) {
				move = append(move, e)
			} else {
				stay = append(stay, e)
			}
		}
		if len(move) > 0 {
			join := from[i].Join
			if join == JoinRight { // reduceRightJoin
				join = JoinInner
			}
			set(i, join, stay)
			moved = append(moved, move...)
		}
	}
	where := func() Expr { return andConjuncts(append(splitTopLevelAnd(stmt.Where), moved...)) }
	for i := first; i < len(srcs); i++ {
		if !srcs[i].left || len(srcs[i].vtabInputs) == 0 {
			continue
		}
		w := where()
		if w == nil || !slices.ContainsFunc(splitTopLevelAnd(w), func(e Expr) bool { return names(e, i) }) ||
			!wherePlanImpliesNonNullRow(w, wherePlanNonNullWalk{jts: joinedTablesFor(srcs), scopes: tableScopesOf(srcs), iTab: i}) {
			continue
		}
		on := splitTopLevelAnd(srcs[i].on)
		set(i, JoinInner, nil)
		moved = append(moved, on...)
	}
	if len(moved) == 0 && len(from) > 0 && &from[0] == &stmt.From[0] {
		return stmt
	}
	s2 := *stmt
	s2.From, s2.Where = from, where()
	for i := range srcs {
		if it := srcs[i].vtabItem; it != nil && it.tvfWhere != nil {
			it.tvfWhere = vtabWhereTerms(s2.Where)
			srcs[i].vtabOmitCandidate = 0
		}
	}
	return &s2
}

// vtabInputSource rewrites the offers of s, whose clause is conj: the module
// sees its terms on an input as C's xBestIndex does. right is whether the FROM
// has a RIGHT JOIN.
func vtabInputSource(c *compiler, s *joinSource, conj []Expr, right bool) error {
	it := s.vtabItem
	terms := slices.Clone(it.tvfWhere)
	changed := false
	given := len(it.TableFuncArgs) > 0
	offer := func(at int, col int, e Expr) {
		switch {
		case at >= 0:
			terms[at] = e
		case s.vtabSeries:
			s.vtabRowIn = append(s.vtabRowIn, e)
		default:
			terms = append(terms, e)
		}
		changed = true
		given = given || col == s.vtabInputs[0]
	}
	for j, e := range conj {
		switch x := wherePlanSkipCollateAndLikely(e).(type) {
		case BinaryExpr:
			if col, coll, rhs, ok := s.vtabInputEq(x); ok {
				given = given || col == s.vtabInputs[0]
				_, bare := e.(BinaryExpr)
				if ce, isCol := rhs.(ColumnExpr); isCol && ce.UsingRepr && !ce.UsingPinned && !right {
					// USING's left side, which only a RIGHT JOIN coalesces.
					bare, rhs = false, ColumnExpr{Qualifier: ce.Qualifier, Name: ce.Name}
				}
				if coll != "" || !bare {
					offer(j, col, BinaryExpr{Op: "=", L: s.vtabInputRef(col), R: rhs})
				}
			}
		case InExpr:
			if col, coll, ok := s.vtabInputCol(x.X); ok && !x.Not {
				offer(j, col, c.vtabInputIn(s, col, coll, x.List, x.Sub))
			}
		}
	}
	// The virtual terms, as exprAnalyzeAll adds them: from the last conjunct.
	var undecided bool
	for j := len(conj) - 1; j >= 0; j-- {
		switch x := conj[j].(type) {
		case InExpr:
			row, ok := x.X.(RowExpr)
			if !ok || x.Not || x.Sub == nil {
				continue
			}
			for k, el := range row.Elems {
				if col, coll, ok := s.vtabInputCol(el); ok {
					offer(-1, col, c.vtabInputIn(s, col, coll, nil, selectNthColumn(x.Sub, k)))
				}
			}
		case BinaryExpr:
			if x.Op != "OR" && (x.row == nil || x.row.op != "IN") {
				continue
			}
			if x.row != nil && x.row.op == "IN" {
				for k, el := range x.row.l {
					if col, coll, ok := s.vtabInputCol(el); ok {
						list := make([]Expr, len(x.row.list))
						for r := range list {
							list[r] = x.row.list[r][k]
						}
						offer(-1, col, c.vtabInputIn(s, col, coll, list, nil))
					}
				}
				continue
			}
			if col, list, ok := c.vtabInputOr(s, x); ok {
				if s.vtabSeries {
					given = given || col == s.vtabInputs[0] // seriesTermOrIn
					continue
				}
				offer(-1, col, c.vtabInputIn(s, col, "", list, nil))
			} else if s.vtabInputEach(x) {
				undecided = true
			}
		}
	}
	if undecided && !given {
		// whereLoopAddOr: C runs the function for each side of the OR, and
		// drops a row whose rowid a side before it gave, though it came from
		// another input.
		return fmt.Errorf("%w: %s() takes its input from an OR whose sides are not all \"%s = value\"",
			errVDBEUnsupported, it.Table, s.scope.cols[s.vtabInputs[0]].Name)
	}
	if changed {
		it.tvfWhere = terms
		s.vtabOmitCandidate = 0
	}
	return nil
}

// vtabInputCol is the input of s that e names, and the collation written on it.
func (s *joinSource) vtabInputCol(e Expr) (col int, coll string, ok bool) {
	for {
		x, isColl := e.(CollateExpr)
		if !isColl {
			break
		}
		if coll == "" {
			coll = x.Name
		}
		e = x.X
	}
	col, ok = vtabColMatch(e, s.scope.cols, s.scope.name)
	return col, coll, ok && slices.Contains(s.vtabInputs, col)
}

// vtabInputRef is input col of s as an expression.
func (s *joinSource) vtabInputRef(col int) Expr {
	return ColumnExpr{Qualifier: s.scope.name, Name: s.scope.cols[col].Name}
}

// vtabInputEq is b as "input = rhs".
func (s *joinSource) vtabInputEq(b BinaryExpr) (col int, coll string, rhs Expr, ok bool) {
	if b.Op != "=" && b.Op != "==" {
		return 0, "", nil, false
	}
	if col, coll, ok = s.vtabInputCol(b.L); ok {
		return col, coll, b.R, true
	}
	col, coll, ok = s.vtabInputCol(b.R)
	return col, coll, b.L, ok
}

// vtabInputOr is the IN exprAnalyzeOrTerm makes of an OR of equalities on one
// input: none when a right-hand side has an affinity the input does not, whose
// comparison the IN would change.
func (c *compiler) vtabInputOr(s *joinSource, e Expr) (col int, list []Expr, ok bool) {
	for i, d := range splitTopLevelOr(e) {
		b, isBin := d.(BinaryExpr)
		if !isBin {
			return 0, nil, false
		}
		at, coll, rhs, isEq := s.vtabInputEq(b)
		if !isEq || coll != "" || i > 0 && at != col {
			return 0, nil, false
		}
		if _, isColl := rhs.(CollateExpr); isColl {
			return 0, nil, false
		}
		if aff := exprAffinity(c.affCtx(), rhs); aff != s.scope.cols[at].Aff && !c.trigColumnBare(rhs, aff) {
			// A column's, a CAST's and a subquery's affinity can be BLOB, which
			// is not none.
			switch rhs.(type) {
			case ColumnExpr, CastExpr, SubqueryExpr:
				return 0, nil, false
			}
			if aff != affNone {
				return 0, nil, false
			}
		}
		col, list = at, append(list, rhs)
	}
	return col, list, true
}

// trigColumnBare reports a trigger's NEW or OLD column, to which C gives no
// affinity in an expression unless it is the rowid (TK_TRIGGER, resolve.c).
func (c *compiler) trigColumnBare(e Expr, aff affinity) bool {
	x, ok := e.(ColumnExpr)
	if !ok || c.trig == nil || aff == affInteger || isRowidAliasName(x.Name) {
		return false
	}
	_, _, _, found, _, hard := resolveInScopes(c.scopes, x, c.pager)
	q := r33sFoldIdent(x.Qualifier)
	return !found && hard == nil && (q == "new" || q == "old")
}

// vtabInputEach reports whether every side of OR e gives s its first input.
func (s *joinSource) vtabInputEach(e Expr) bool {
	for _, d := range splitTopLevelOr(e) {
		if !slices.ContainsFunc(splitTopLevelAnd(d), func(t Expr) bool {
			switch x := wherePlanSkipCollateAndLikely(t).(type) {
			case InExpr:
				if row, ok := x.X.(RowExpr); ok {
					return !x.Not && slices.ContainsFunc(row.Elems, func(el Expr) bool {
						col, _, ok := s.vtabInputCol(el)
						return ok && col == s.vtabInputs[0]
					})
				}
				col, _, ok := s.vtabInputCol(x.X)
				return ok && !x.Not && col == s.vtabInputs[0]
			case BinaryExpr:
				if x.Op == "OR" {
					return s.vtabInputEach(x)
				}
				if x.row != nil && x.row.op == "IN" {
					return slices.ContainsFunc(x.row.l, func(el Expr) bool {
						col, _, ok := s.vtabInputCol(el)
						return ok && col == s.vtabInputs[0]
					})
				}
				col, _, _, ok := s.vtabInputEq(x)
				return ok && col == s.vtabInputs[0]
			}
			return false
		}) {
			return false
		}
	}
	return true
}

// vtabInputIn is "input IN (list)" or "input IN (sub)" as the module is offered
// it. An IN of one constant is an equality to C's parser.
func (c *compiler) vtabInputIn(s *joinSource, col int, coll string, list []Expr, sub *SelectStmt) Expr {
	if len(list) == 1 && exprRefsOnly(list[0], func(ColumnExpr) bool { return false }) {
		return BinaryExpr{Op: "=", L: s.vtabInputRef(col), R: list[0]}
	}
	aff := s.scope.cols[col].Aff
	if sub != nil {
		list = []Expr{FuncExpr{Name: vtabInRowsFn, Args: []Expr{SubqueryExpr{Stmt: sub}}}}
		if in, ok := c.inSubquery(sub); ok {
			aff = cCompareAffinity(aff, true, in.aff, in.isCol)
			if coll == "" {
				coll = in.coll
			}
		}
	}
	return vtabInLoopCall(col, aff, coll, list, nil, true)
}

// selectNthColumn is a row-value IN's select with result column k alone, or
// with none where C makes no term of one (a compound that is not a VALUES) or
// taking the others away could change its rows.
func selectNthColumn(s *SelectStmt, k int) *SelectStmt {
	one := func(s *SelectStmt) *SelectStmt {
		cp := *s
		cp.Columns = nil
		if k < len(s.Columns) && !slices.ContainsFunc(s.Columns, func(sc SelectColumn) bool { return sc.Star }) &&
			!s.Distinct && len(s.OrderBy) == 0 && !selectIsAggregateQuery(s) && !selectHasWindow(s) {
			cp.Columns = s.Columns[k : k+1]
		}
		return &cp
	}
	if len(s.Compound) != s.ValuesArms {
		return &SelectStmt{}
	}
	out := one(s)
	out.Compound = slices.Clone(s.Compound)
	for i := range out.Compound {
		out.Compound[i].Stmt = one(out.Compound[i].Stmt)
	}
	return out
}

// inSubquery is what an IN's subquery gives the key of its loop, and which of
// the statement's own tables it reads, by cursor.
type inSubquery struct {
	aff   affinity
	isCol bool   // the affinity is a column's
	coll  string // the collation written on its column
	reads map[int]bool
}

// inSubquery describes s, one column wide, compiled where this statement's
// tables and those around it are in scope; false when it does not compile, or
// reads something no loop's opening can compute it from. The answer is kept: a
// source annotated later asks which of its tables are bound.
func (c *compiler) inSubquery(s *SelectStmt) (inSubquery, bool) {
	if in, done := c.inSubqueries[s]; done {
		return in, in.reads != nil
	}
	if c.inSubqueries == nil {
		c.inSubqueries = map[*SelectStmt]inSubquery{}
	}
	c.inSubqueries[s] = inSubquery{}
	if len(s.Columns) != 1 {
		return inSubquery{}, false
	}
	sink, saved, live := &outerReadSink{}, c.subSink, c.rowLive
	c.subSink, c.rowLive = sink, true // the loop opens where the rows it reads are current
	var err error
	c.pager.keepingCTEUses(func() { _, err = compileSubProgram(c.pager, s, c) })
	c.subSink, c.rowLive = saved, live
	if err != nil {
		return inSubquery{}, false
	}
	in := inSubquery{reads: map[int]bool{}}
	for _, r := range sink.reads {
		if r.level == 0 {
			in.reads[r.p1] = true
		}
	}
	if sink.opaque && len(in.reads) == 0 {
		// Something it reads is not recorded: none of this statement's tables,
		// if it compiles without them.
		c.pager.keepingCTEUses(func() { _, err = compileSubProgram(c.pager, s, c.outer) })
	}
	if err != nil {
		if c.outer != nil || c.trig == nil {
			return inSubquery{}, false
		}
	}
	if s.ValuesArms > 0 {
		// Not analyzed (inRHSCore): the input's affinity alone.
		c.inSubqueries[s] = in
		return in, true
	}
	affs, mats, ok := c.pager.subqueryOutputAffinities(s, c.affCtx())
	colls, ok2 := c.pager.subqueryOutputCollations(s, c.affCtx())
	if !ok || !ok2 || len(affs) != 1 || len(colls) != 1 {
		return inSubquery{}, false
	}
	in.aff, in.isCol = affs[0], mats[0]
	// The subquery column's when written with COLLATE, else BINARY, the
	// input's, before any its column was declared with
	// (sqlite3BinaryCompareCollSeq).
	if coll, explicit := exprCollation(colls[0]); explicit {
		in.coll = coll
	}
	c.inSubqueries[s] = in
	return in, true
}

// vtabInputNeeds sets source i's vtabGiven and vtabNeeds: the other tables its
// inputs are read from, which a module that refuses to run without them has to
// follow. One past a CROSS or an outer JOIN that follows the function never
// gives C the input (whereLoopAddAll's mUnusable), and is refused.
func vtabInputNeeds(c *compiler, srcs []joinSource, i int) error {
	s := &srcs[i]
	scopes := tableScopesOf(srcs)
	if len(scopes) != len(srcs) {
		return nil
	}
	needs := map[int]bool{}
	add := func(e Expr) {
		collectTableRefs(e, scopes, needs)
		if f, ok := e.(FuncExpr); ok && f.Name == vtabInRowsFn {
			reads := c.inSubqueries[f.Args[0].(SubqueryExpr).Stmt].reads
			for k := range srcs {
				if reads[srcs[k].scope.cursor] {
					needs[k] = true
				}
			}
		}
	}
	for _, e := range s.vtabItem.tvfWhere {
		if list, ok := vtabInLoopList(e); ok {
			col := int(e.(FuncExpr).Args[0].(LiteralExpr).Val.I)
			s.vtabGiven = append(s.vtabGiven, slices.Index(s.vtabInputs, col))
			for _, v := range list {
				add(v)
			}
		} else if b, ok := e.(BinaryExpr); ok {
			if col, _, rhs, ok := s.vtabInputEq(b); ok {
				s.vtabGiven = append(s.vtabGiven, slices.Index(s.vtabInputs, col))
				add(rhs)
			}
		}
	}
	delete(needs, i)
	s.vtabNeeds = needs
	barrier := false
	for k := i + 1; k < len(srcs); k++ {
		barrier = barrier || srcs[k].left || srcs[k].rightOuter || srcs[k].cross
		if barrier && needs[k] {
			return fmt.Errorf("%w: %s() takes its input from a table that a CROSS or LEFT JOIN keeps after it", errVDBEUnsupported, s.vtabItem.Table)
		}
	}
	return nil
}
