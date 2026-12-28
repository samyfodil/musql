package engine

import (
	"fmt"
	"slices"
)

// A virtual table constrained by an IN it consumes is filtered once for every
// distinct value of the IN, as C's IN loop around OP_VFilter does (codeINTerm,
// wherecode.c:668): the values of an ephemeral index over the right-hand side,
// keyed with the IN's affinity and compared as a record under its collation,
// in ascending order, NULLs skipped. The module sees each as the constraint's
// one value and its rows are concatenated with no test of the IN between.
//
// The constraint reaches buildVtabConstraints as a call of vtabInLoopFn in the
// item's tvfWhere: its column, the key's affinity and collation, whether the
// WHERE tests the IN again (vtabInputTerms) or dropped it, then the IN's list
// (vtabInLoopList), or one SubqueryExpr for an uncorrelated IN (SELECT ...).
const vtabInLoopFn = "\x00vtab_in_loop"

const vtabInLoopHead = 4 // the arguments before the list

// vtabInRowsFn wraps an IN's subquery that reads another row: the list's one
// value is then every row the subquery gives for that row, computed where it
// is current (inLoopTerms) and packed into one record (compileSubqueryRows).
const vtabInRowsFn = "\x00vtab_in_rows"

// vtabInLoop is a consumed IN: argv[arg] takes each of vals in turn.
type vtabInLoop struct {
	arg  int
	vals []Value
}

// vtabInLoopCall is "col IN (rhs)" as buildVtabConstraints reads it.
func vtabInLoopCall(col int, aff affinity, coll string, list []Expr, sub *SelectStmt, tested bool) FuncExpr {
	n := func(i int64) Expr { return LiteralExpr{Val: Value{Typ: Int, I: i}} }
	args := []Expr{n(int64(col)), n(int64(aff)), LiteralExpr{Val: Value{Typ: Text, S: []byte(coll)}}, n(boolToInt64(tested))}
	if sub != nil {
		args = append(args, SubqueryExpr{Stmt: sub})
	} else {
		args = append(args, list...)
	}
	return FuncExpr{Name: vtabInLoopFn, Args: args}
}

// vtabInLoopList is the IN's list when e is a consumed IN.
func vtabInLoopList(e Expr) ([]Expr, bool) {
	if f, ok := e.(FuncExpr); ok && f.Name == vtabInLoopFn {
		return f.Args[vtabInLoopHead:], true
	}
	return nil, false
}

// vtabInLoopValues is the constraint call f makes and the values it loops over,
// unusable when one reads a row not current here.
//
// A value that reads another row is the one corr holds for this conjunct
// (conj), computed where that row is current (inLoopTerms).
func (p *ReadOnlyPager) vtabInLoopValues(f FuncExpr, params []Value, outer *evalCtx, trig *trigCompileCtx, from *vdbe, corr []vtabCorrValue, conj int) (VtabConstraint, []Value, error) {
	aff, coll := affinity(f.Args[1].(LiteralExpr).Val.I), string(f.Args[2].(LiteralExpr).Val.S)
	cons := VtabConstraint{Column: int(f.Args[0].(LiteralExpr).Val.I), Op: VtabEQ, Omitted: f.Args[3].(LiteralExpr).Val.I == 0}
	list, _ := vtabInLoopList(f)
	var vals []Value
	if s, isSub := list[0].(SubqueryExpr); isSub && len(list) == 1 && cons.Omitted {
		_, rows, err := p.execSelect(s.Stmt, nil, params, "")
		if err != nil {
			return cons, nil, err
		}
		vals = make([]Value, 0, len(rows))
		for _, r := range rows {
			if len(r) != 1 {
				return cons, nil, fmt.Errorf("%w: an IN subquery of %d columns", errVDBEUnsupported, len(r))
			}
			vals = append(vals, r[0])
		}
	} else {
	values:
		for k, e := range list {
			for _, cv := range corr {
				if cv.arg == 0 && cv.conj == conj && cv.elem == k+1 {
					if f, rows := e.(FuncExpr); rows && f.Name == vtabInRowsFn {
						if cv.v.Typ != Blob {
							return cons, nil, fmt.Errorf("vdbe: an IN subquery's rows are not a record")
						}
						got, err := decodeRecord(cv.v.S)
						if err != nil {
							return cons, nil, err
						}
						vals = append(vals, got...)
					} else {
						vals = append(vals, cv.v)
					}
					continue values
				}
			}
			if f, rows := e.(FuncExpr); rows && f.Name == vtabInRowsFn {
				return cons, nil, nil
			}
			v, err := p.foldVtabInputValue(e, params, outer, trig, from)
			if err != nil {
				return cons, nil, nil
			}
			vals = append(vals, v)
		}
	}
	cons.Usable = true
	out := vals[:0]
	for _, v := range vals {
		if v.Typ != Null {
			out = append(out, applyAffinityToValue(v, aff))
		}
	}
	enc := p.encoding()
	cmp := func(a, b Value) int { return compareValuesCollatedEnc(a, b, coll, enc) }
	// Values already strictly ascending -- a series, an index's order -- are
	// the index as they are.
	ascending := true
	for i := 1; i < len(out) && ascending; i++ {
		if a, b := &out[i-1], &out[i]; a.Typ == Int && b.Typ == Int {
			ascending = a.I < b.I
		} else {
			ascending = cmp(*a, *b) < 0
		}
	}
	if ascending {
		return cons, out, nil
	}
	// A key equal to one already in the index replaces it.
	slices.SortStableFunc(out, cmp)
	keep := out[:0]
	for _, v := range out {
		if n := len(keep); n > 0 && cmp(keep[n-1], v) == 0 {
			keep[n-1] = v
			continue
		}
		keep = append(keep, v)
	}
	return cons, keep, nil
}

// vtabInLoopRows is run's rows for every combination of the loops' values, for a
// module served from the pager rather than through a cursor.
func vtabInLoopRows(loops []vtabInLoop, argv []Value, run func([]Value) ([][]Value, []int64, error)) (rows [][]Value, rowids []int64, err error) {
	if len(loops) == 0 {
		return run(argv)
	}
	argv = slices.Clone(argv)
	for _, v := range loops[0].vals {
		argv[loops[0].arg] = v
		r, ids, err := vtabInLoopRows(loops[1:], argv, run)
		if err != nil {
			return nil, nil, err
		}
		rows, rowids = append(rows, r...), append(rowids, ids...)
	}
	return rows, rowids, nil
}

// vtabInLoopCursor is a module's cursor filtered once for every combination of
// its loops' values, the first loop outermost, as C nests the IN loops in the
// order of the constraints' argv slots.
type vtabInLoopCursor struct {
	VtabCursor
	loops  []vtabInLoop
	at     []int
	idxNum int
	idxStr string
	argv   []Value
	done   bool
}

func newVtabInLoopCursor(cur VtabCursor, loops []vtabInLoop) VtabCursor {
	if len(loops) == 0 {
		return cur
	}
	return &vtabInLoopCursor{VtabCursor: cur, loops: loops, at: make([]int, len(loops))}
}

func (c *vtabInLoopCursor) Filter(idxNum int, idxStr string, argv []Value) error {
	c.idxNum, c.idxStr, c.argv = idxNum, idxStr, slices.Clone(argv)
	clear(c.at)
	c.done = slices.ContainsFunc(c.loops, func(l vtabInLoop) bool { return len(l.vals) == 0 })
	if c.done {
		return nil
	}
	if err := c.filter(); err != nil {
		return err
	}
	return c.settle()
}

// filter filters the module with the loops' current values.
func (c *vtabInLoopCursor) filter() error {
	for k, l := range c.loops {
		c.argv[l.arg] = l.vals[c.at[k]]
	}
	return c.VtabCursor.Filter(c.idxNum, c.idxStr, c.argv)
}

// settle moves on through the loops' values while the module has no row.
func (c *vtabInLoopCursor) settle() error {
	for c.VtabCursor.Eof() {
		k := len(c.at) - 1
		for ; k >= 0; k-- {
			if c.at[k]++; c.at[k] < len(c.loops[k].vals) {
				break
			}
			c.at[k] = 0
		}
		if k < 0 {
			c.done = true
			return nil
		}
		if err := c.filter(); err != nil {
			return err
		}
	}
	return nil
}

func (c *vtabInLoopCursor) Next() error {
	if c.done {
		return nil
	}
	if err := c.VtabCursor.Next(); err != nil {
		return err
	}
	return c.settle()
}

func (c *vtabInLoopCursor) Eof() bool { return c.done }
