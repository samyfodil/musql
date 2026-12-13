package engine

// segKeyExpr is an ORDER BY key the loop computes from INTEGER columns and
// literals with +, -, *, / and %, held in postfix. It is evaluated with
// intArith, the loop's own integer arm, so a row gets the key the loop would
// give it; where that arm would leave the integers (an overflow goes to REAL,
// a zero divisor gives NULL) the statement declines to the loop.
type segKeyExpr struct {
	cols  []int // the table columns it reads
	terms []segKeyTerm
}

// segKeyTerm is one postfix step: OpColumn pushes cols[arg], OpInteger pushes
// arg, and an arithmetic opcode pops its right then its left operand.
type segKeyTerm struct {
	op  OpCode
	arg int64
}

// segKeyExprDepth bounds the operand stack eval keeps on its own stack.
const segKeyExprDepth = 16

func segKeyColumn(col int) *segKeyExpr {
	return &segKeyExpr{terms: []segKeyTerm{{op: OpColumn, arg: int64(col)}}}
}

func segKeyLiteral(v int64) *segKeyExpr {
	return &segKeyExpr{terms: []segKeyTerm{{op: OpInteger, arg: v}}}
}

// column is the table column a bare column key reads, or false.
func (e *segKeyExpr) column() (int, bool) {
	if len(e.terms) == 1 && e.terms[0].op == OpColumn {
		return int(e.terms[0].arg), true
	}
	return 0, false
}

// segKeyArithOf is r[P3] = r[P2] op r[P1] over two keys, or nil when its stack
// would outgrow eval's.
func segKeyArithOf(op OpCode, left, right *segKeyExpr) *segKeyExpr {
	terms := make([]segKeyTerm, 0, len(left.terms)+len(right.terms)+1)
	terms = append(terms, left.terms...)
	terms = append(terms, right.terms...)
	e := &segKeyExpr{terms: append(terms, segKeyTerm{op: op})}
	depth, top := 0, 0
	for _, t := range e.terms {
		if t.op == OpColumn || t.op == OpInteger {
			top++
		} else {
			top--
		}
		depth = max(depth, top)
	}
	if depth > segKeyExprDepth {
		return nil
	}
	return e
}

// segKeyOperandsInt reports whether every column the operands read is one an
// INTEGER block answers as the loop's OpColumn would: not REAL, whose integral
// values the loop reads as REAL, and not generated.
func segKeyOperandsInt(l, r *segKeyExpr, tbl *resolvedTable) bool {
	if tbl == nil {
		return false
	}
	for _, e := range [2]*segKeyExpr{l, r} {
		for _, t := range e.terms {
			if t.op != OpColumn {
				continue
			}
			c := int(t.arg)
			if c < 0 || c >= len(tbl.cols) || tbl.cols[c].IsGenerated() || tbl.cols[c].Aff == affReal {
				return false
			}
		}
	}
	return true
}

// finish numbers the columns the key reads, so that eval reads them from one
// slice of values the caller fills per row.
func (e *segKeyExpr) finish() {
	e.cols = nil
	for i, t := range e.terms {
		if t.op != OpColumn {
			continue
		}
		at := -1
		for j, c := range e.cols {
			if int64(c) == t.arg {
				at = j
			}
		}
		if at < 0 {
			at = len(e.cols)
			e.cols = append(e.cols, int(t.arg))
		}
		e.terms[i].arg = int64(at)
	}
}

// eval is the key for a row whose columns hold args, in cols' order.
func (e *segKeyExpr) eval(args []int64) (int64, bool) {
	var st [segKeyExprDepth]int64
	n := 0
	for _, t := range e.terms {
		switch t.op {
		case OpColumn:
			st[n] = args[t.arg]
			n++
		case OpInteger:
			st[n] = t.arg
			n++
		default:
			v, ok := intArith(t.op, Value{Typ: Int, I: st[n-2]}, Value{Typ: Int, I: st[n-1]})
			if !ok || v.Typ != Int {
				return 0, false
			}
			n--
			st[n-1] = v.I
		}
	}
	return st[0], true
}

// evalBatch is the keys of rows [lo, hi) of s, its columns read from blocks
// (segOrderColumns over e.cols). The result is one of st's buffers, which
// hold the operands eval would keep on its stack, made as they are needed.
func (e *segKeyExpr) evalBatch(s *segment, lo, hi int, blocks [][]int64, isRowid []bool, st [][]int64) ([]int64, bool) {
	n := hi - lo
	buf := func(at int) []int64 {
		if st[at] == nil {
			st[at] = make([]int64, segFilterBatch)
		}
		return st[at][:n]
	}
	var stack [segKeyExprDepth][]int64
	top := 0
	for _, t := range e.terms {
		switch t.op {
		case OpColumn:
			if j := t.arg; isRowid[j] {
				b := buf(top)
				for i := range b {
					b[i] = int64(s.Rowid(lo + i))
				}
				stack[top] = b
			} else if hi <= len(blocks[j]) {
				stack[top] = blocks[j][lo:hi]
			} else {
				return nil, false
			}
		case OpInteger:
			b := buf(top)
			for i := range b {
				b[i] = t.arg
			}
			stack[top] = b
		default:
			dst := buf(top - 2)
			if !segKeyArithBlock(t.op, dst, stack[top-2], stack[top-1]) {
				return nil, false
			}
			top--
			stack[top-1] = dst
			continue
		}
		top++
	}
	return stack[0], true
}

// segKeyArithBlock is dst[i] = l[i] op r[i], as intArith computes it; false
// where intArith would not give an INTEGER.
func segKeyArithBlock(op OpCode, dst, l, r []int64) bool {
	r = r[:len(l)]
	dst = dst[:len(l)]
	switch op {
	case OpAdd:
		for i, a := range l {
			v, ok := addInt64(a, r[i])
			if !ok {
				return false
			}
			dst[i] = v
		}
	case OpSubtract:
		for i, a := range l {
			v, ok := subInt64(a, r[i])
			if !ok {
				return false
			}
			dst[i] = v
		}
	case OpMultiply:
		for i, a := range l {
			v, ok := mulInt64(a, r[i])
			if !ok {
				return false
			}
			dst[i] = v
		}
	default:
		for i, a := range l {
			v, ok := intArith(op, Value{Typ: Int, I: a}, Value{Typ: Int, I: r[i]})
			if !ok || v.Typ != Int {
				return false
			}
			dst[i] = v.I
		}
	}
	return true
}

// hasKeyExpr reports whether some key is computed rather than read.
func (plan *segOrderPlan) hasKeyExpr() bool {
	for _, e := range plan.keyExpr {
		if e != nil {
			return true
		}
	}
	return false
}

// segKeyExprRun is an expression key's state in one run: its column blocks in
// the segment being read, and evalBatch's buffers.
type segKeyExprRun struct {
	expr    *segKeyExpr
	blocks  [][]int64
	isRowid []bool
	st      [][]int64
}

// segOrderKeyRuns is a run's state for the plan's expression keys, nil where
// there are none.
func segOrderKeyRuns(plan *segOrderPlan) []segKeyExprRun {
	if !plan.hasKeyExpr() {
		return nil
	}
	ex := make([]segKeyExprRun, len(plan.keyExpr))
	for i, e := range plan.keyExpr {
		if e != nil {
			ex[i] = segKeyExprRun{expr: e, st: make([][]int64, segKeyExprDepth)}
		}
	}
	return ex
}

// segOrderKeyColumns is segOrderColumns for the plan's keys: a computed key
// has no block of its own, and its entry in ex gets the blocks of the
// columns it reads.
func segOrderKeyColumns(s *segment, plan *segOrderPlan, ipkCol int, ex []segKeyExprRun) (blocks [][]int64, isRowid []bool, ok bool) {
	if ex == nil {
		return segOrderColumns(s, plan.keyCols, ipkCol)
	}
	blocks = make([][]int64, len(plan.keyCols))
	isRowid = make([]bool, len(plan.keyCols))
	for i, c := range plan.keyCols {
		if e := ex[i].expr; e != nil {
			b, r, okE := segOrderColumns(s, e.cols, ipkCol)
			if !okE {
				return nil, nil, false
			}
			ex[i].blocks, ex[i].isRowid = b, r
			continue
		}
		b, r, okC := segOrderColumns(s, []int{c}, ipkCol)
		if !okC {
			return nil, nil, false
		}
		blocks[i], isRowid[i] = b[0], r[0]
	}
	return blocks, isRowid, true
}

// segOrderRowKey is segOrderRowCells for the plan's keys, computing those that
// are expressions.
func segOrderRowKey(plan *segOrderPlan, vals []Value, ipkCol int, rid int64) (out []int64, bad bool) {
	if !plan.hasKeyExpr() {
		return segOrderRowCells(vals, plan.keyCols, ipkCol, rid)
	}
	out = make([]int64, len(plan.keyCols))
	for i, c := range plan.keyCols {
		e := plan.keyExpr[i]
		if e == nil {
			v, b := segOrderRowCells(vals, []int{c}, ipkCol, rid)
			if b {
				return nil, true
			}
			out[i] = v[0]
			continue
		}
		args, b := segOrderRowCells(vals, e.cols, ipkCol, rid)
		if b {
			return nil, true
		}
		v, ok := e.eval(args)
		if !ok {
			return nil, true
		}
		out[i] = v
	}
	return out, false
}
