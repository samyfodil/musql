package engine

import (
	"bytes"
	"slices"
	"sync/atomic"
)

// An aggregate over a MULTI-INDEX OR: C's sub-scans are covering for
// count(*), so it counts the rowids its RowSet keeps without reading a row,
// and for any other aggregate it reads each kept row once. The loop here
// fetched every row of the union and ran the WHERE on it. Where the WHERE is
// that OR and comparisons beside it, every disjunct the comparison its
// sub-scan's index seeks (multiOrWhole), OpSegUnionCount decides each row of
// the union from the compared columns instead, before the loop, which stays
// for when it declines: a count it counts, and any other aggregate's
// accumulators it steps over the kept rows' arguments.

// segUnionCountsServed counts the statements OpSegUnionCount answered, for
// tests.
var segUnionCountsServed atomic.Int64

// segUnionCountPlan is OpSegUnionCount's P4: the union its cursor seeks, and
// the column count(col) counts, or -1 for count(*). With step set, the guard
// instead steps the loop's accumulators (step, its AggStep; reset, its
// AggReset's plan) once for each row it keeps, each args register loaded
// with its column.
type segUnionCountPlan struct {
	hint  *indexUnionHint
	col   int
	step  *Instruction
	reset *aggPlan
	args  []unionArg
}

// unionArg is a register an aggregate reads its argument from, and the
// table column the loop loads it with.
type unionArg struct{ reg, col int }

// segUnionCountPeephole puts OpSegUnionCount ahead of the AutoIndexOrder, or
// else the Rewind, of
//
//	Init; AggReset; OpenRead c; <keys>; SeekRowidSetHint c (whole union)
//	[AutoIndexOrder c]
//	Rewind c -> close
//	top:   <the WHERE>; (Column c; SCopy)...; AggStep
//	       Next c -> top
//	close: Close c; AggResult...; ResultRow; Halt
//
// and reports whether it did. A count(*), or a count(col) whose column is
// the one load, gets the counting guard; any other set of count, sum, total,
// avg, min and max of the loaded columns the stepping one.
func segUnionCountPeephole(prog *Program) bool {
	if !jitEnabled || prog == nil {
		return false
	}
	in := prog.Insns
	end := len(in)
	if end < 10 || segMainEnd(in) != end || in[0].Op != OpInit || in[1].Op != OpAggReset || in[2].Op != OpOpenRead ||
		in[end-1].Op != OpHalt || in[end-2].Op != OpResultRow {
		return false
	}
	nAgg := 0
	for i := end - 3; i >= 0 && in[i].Op == OpAggResult; i-- {
		nAgg++
	}
	if nAgg == 0 || in[end-2].P2 != nAgg {
		return false
	}
	c := in[2].P1
	var hint *indexUnionHint
	// Ahead of the OpAutoIndexOrder that orders the union's rows for the
	// loop, which the guard does not read them in.
	rewindAt, guardAt := 3, -1
	for ; rewindAt < end && in[rewindAt].Op != OpRewind; rewindAt++ {
		switch ins := in[rewindAt]; ins.Op {
		case OpSeekRowidSetHint:
			h, ok := ins.P4.(*indexUnionHint)
			if !ok || !h.whole || hint != nil || ins.P1 != c {
				return false
			}
			hint = h
		case OpAutoIndexOrder:
			if hint != nil && guardAt < 0 {
				guardAt = rewindAt
			}
		case OpInteger, OpInt64, OpReal, OpString8, OpNull, OpBlob, OpVariable, OpNegative, OpSCopy:
		default:
			return false
		}
	}
	if guardAt < 0 {
		guardAt = rewindAt
	}
	closeAt := end - 3 - nAgg
	nextAt, aggAt := closeAt-1, closeAt-2
	if hint == nil || rewindAt >= aggAt || in[rewindAt].P1 != c || in[rewindAt].P2 != closeAt || in[rewindAt].P4 != nil ||
		in[closeAt].Op != OpClose || in[closeAt].P1 != c || in[nextAt].Op != OpNext || in[nextAt].P1 != c || in[nextAt].P2 != rewindAt+1 ||
		in[aggAt].Op != OpAggStep || in[aggAt].P3 != 0 {
		return false
	}
	plan, ok := in[aggAt].P4.(*aggPlan)
	if !ok || !segPlanNoMagnet(plan) {
		return false
	}
	// The argument loads ending the body: Column c into a register, copied
	// to the one the aggregate reads.
	var args []unionArg
	bodyEnd := aggAt
	for bodyEnd-2 > rewindAt {
		col, scopy := in[bodyEnd-2], in[bodyEnd-1]
		if col.Op != OpColumn || col.P1 != c || scopy.Op != OpSCopy || scopy.P1 != col.P3 {
			break
		}
		args = append(args, unionArg{reg: scopy.P2, col: col.P2})
		bodyEnd -= 2
	}
	for _, ins := range in[rewindAt+1 : bodyEnd] {
		switch ins.Op {
		case OpColumn:
			if ins.P1 != c {
				return false
			}
		case OpIf, OpIfNot, OpIsNull, OpNotNull, OpGoto:
			if ins.P2 <= rewindAt || ins.P2 > nextAt || ins.P2 > bodyEnd && ins.P2 < nextAt {
				return false
			}
		case OpEq, OpNe, OpLt, OpLe, OpGt, OpGe, OpInList, OpInteger, OpInt64, OpReal, OpString8, OpNull, OpBlob, OpVariable, OpNegative, OpSCopy:
		default:
			return false
		}
	}
	var guard Instruction
	var tail []Instruction
	if a := segPlanSoleAgg(plan); nAgg == 1 && a != nil && a.filter == nil &&
		(segPlanIsPlainCountStar(plan) && len(args) == 0 || a.kind == aggCount && a.expr != nil && len(args) == 1) {
		// The count lands in the result register; the guard jumps to a copy
		// of the tail, whose original AggResult would overwrite it with the
		// accumulators the loop never filled.
		countCol := -1
		if len(args) == 1 {
			countCol = args[0].col
		}
		results, ok := segServedResults(in[end-3:end-2], -1)
		if !ok {
			return false
		}
		guard = Instruction{Op: OpSegUnionCount, P1: in[end-3].P1, P2: c, P3: end + 1, P4: &segUnionCountPlan{hint: hint, col: countCol}}
		tail = append(append([]Instruction{in[closeAt]}, results...), in[end-2], in[end-1])
	} else {
		reset, ok := in[1].P4.(*aggPlan)
		if !ok || reset != plan || !unionStepsPlan(plan, nAgg, args) {
			return false
		}
		step := in[aggAt]
		guard = Instruction{Op: OpSegUnionCount, P2: c, P3: closeAt + 1, P4: &segUnionCountPlan{hint: hint, col: -1, step: &step, reset: reset, args: args}}
	}
	out := make([]Instruction, 0, end+1+len(tail))
	out = append(out, in[:guardAt]...)
	out = append(out, guard)
	for _, ins := range in[guardAt:] {
		if segJumpsP2(ins.Op) && ins.P2 >= guardAt {
			ins.P2++
		}
		out = append(out, ins)
	}
	prog.Insns = append(out, tail...)
	return true
}

// unionStepsPlan reports whether the guard can step plan's accumulators for
// a kept row from args alone: every aggregate count(*), or a count, sum,
// total, avg, min or max of a loaded register, with no FILTER, ORDER BY or
// anything else read per row.
func unionStepsPlan(plan *aggPlan, nAgg int, args []unionArg) bool {
	if !plan.rowFree || segPlanAggs(plan, nAgg, 1) == nil || !plan.registersKnown() {
		return false
	}
	for _, it := range aggPlanTemplates(plan) {
		if it.filter != nil || it.sepExpr != nil || len(it.orderBy) != 0 {
			return false
		}
		switch it.kind {
		case aggCountStar:
			continue
		case aggCount, aggSum, aggTotal, aggAvg, aggMin, aggMax:
		default:
			return false
		}
		reg := it.rowRegs[aggExprArg] - 1
		if it.expr == nil || !slices.ContainsFunc(args, func(a unionArg) bool { return a.reg == reg }) {
			return false
		}
	}
	return true
}

// segUnionCount answers op, an OpSegUnionCount, reporting whether it did.
func (m *vdbe) segUnionCount(insns []Instruction, op *Instruction) bool {
	p, ok := op.P4.(*segUnionCountPlan)
	cur := m.cursors[op.P2]
	if !ok || cur == nil || cur.pager == nil {
		return false
	}
	var read int64
	if p.step != nil {
		if read, ok = m.unionStep(cur, p); !ok {
			return false
		}
	} else {
		var n int64
		if n, read, ok = cur.unionCount(p.hint, p.col); !ok {
			return false
		}
		m.regs[op.P1] = Value{Typ: Int, I: n}
	}
	if m.billedCursor(insns, op.P2) {
		m.nRead += min(read, cur.readCap())
	}
	segUnionCountsServed.Add(1)
	return true
}

// unionCount is count(*), or count(col) for col >= 0, over cur's union of
// seeks (unionRows).
func (cur *vdbeCursor) unionCount(h *indexUnionHint, col int) (n, read int64, ok bool) {
	if col >= 0 && cur.tbl != nil && col == cur.tbl.ipkIndex {
		return 0, 0, false
	}
	read, ok = cur.unionRows(h, func(r *storedRow) bool {
		if col < 0 {
			n++
			return true
		}
		v, ok := r.col(col)
		if ok && v.Typ != Null {
			n++
		}
		return ok
	})
	return n, read, ok
}

// unionStep steps the loop's accumulators over the arguments of the rows of
// cur's union the WHERE keeps (unionRows), in the union's order rather than
// the loop's: an accumulator whose value could depend on the order is armed
// as orderRiskErr describes, and when the rows turn out to matter every
// accumulator is reset, for the loop to answer.
func (m *vdbe) unionStep(cur *vdbeCursor, p *segUnionCountPlan) (read int64, ok bool) {
	if m.aggAccs == nil || cur.tbl == nil || isUTF16(cur.pager.encoding()) {
		return 0, false
	}
	var vals []Value
	n := 0
	read, ok = cur.unionRows(p.hint, func(r *storedRow) bool {
		for _, a := range p.args {
			v, ok := r.col(a.col)
			if !ok || a.col == cur.tbl.ipkIndex {
				return false
			}
			switch {
			case v.Typ == Int && cur.tbl.cols[a.col].Aff == affReal:
				v = Value{Typ: Float, F: float64(v.I)}
			case v.Typ == Text || v.Typ == Blob:
				v.S = bytes.Clone(v.S)
			}
			vals = append(vals, v)
		}
		n++
		return true
	})
	if !ok {
		return 0, false
	}
	// Armed on the accumulator's own copy of the plan, which the program
	// shares.
	for _, accs := range m.aggAccs.out {
		for _, it := range accs {
			if it.orderSensitive() && !it.orderStrict {
				armed := *it.aggItemPlan
				armed.orderStrict = true
				it.aggItemPlan = &armed
			}
		}
	}
	served := true
	for i := range n {
		for j, a := range p.args {
			m.regs[a.reg] = vals[i*len(p.args)+j]
		}
		if m.execAggStep(p.step, p.reset) != nil {
			served = false
			break
		}
	}
	for _, accs := range m.aggAccs.out {
		for _, it := range accs {
			served = served && it.orderRiskErr() == nil
		}
	}
	if !served {
		m.aggAccs = reuseAggAccs(nil, p.reset)
		return 0, false
	}
	return read, true
}

// unionRows calls keep with each row of cur's union of seeks under a whole
// WHERE (h) that the WHERE keeps: one of its sub-scans' comparisons and every
// term holds of it, read from the compared columns alone instead of the
// fetched row. read is the rows the loop would have stepped onto. ok is false
// where a comparison is not settled so, or keep returns false, and the loop
// answers.
func (cur *vdbeCursor) unionRows(h *indexUnionHint, keep func(r *storedRow) bool) (read int64, ok bool) {
	checks, terms := cur.seekChecks, cur.seekTerms
	if !h.whole || !cur.seekSetConfigured || cur.rowStore != nil || cur.tbl == nil || cur.hasGeneratedCols() ||
		len(checks) != len(h.keys) || len(terms) != len(h.terms) || len(cur.seekGroups) != len(cur.seekSet) {
		return 0, false
	}
	for _, k := range checks {
		if !k.ok || k.col < 0 || k.col == cur.tbl.ipkIndex {
			return 0, false
		}
	}
	enc := cur.pager.encoding()
	bytesEq := make([]bool, len(checks))
	for g, k := range checks {
		bytesEq[g] = k.rng == nil && k.set == nil && k.probe.Typ == Text && !isUTF16(enc) && equalFoldName(effectiveCollation(k.coll), "BINARY")
	}
	decides := func(g int, r *storedRow) (holds, known bool) {
		k := &checks[g]
		v, ok := r.col(k.col)
		switch {
		case !ok:
			return false, false
		case bytesEq[g] && v.Typ == Text:
			return bytes.Equal(v.S, k.probe.S), true
		}
		return k.decides(v, enc)
	}
	served := cur.pager.eachStoredRow(cur.tbl.root, cur.seekSet, func(i int, r *storedRow) bool {
		read++
		g := int(cur.seekGroups[i])
		holds, known := decides(g, r)
		unknown := !known
		for h := 0; !holds && h < len(checks); h++ {
			if h != g {
				holds, known = decides(h, r)
				unknown = unknown || !known
			}
		}
		switch {
		case unknown && !holds:
			return false
		case !holds:
			return true
		}
		for t := range terms {
			v, ok := r.col(terms[t].col)
			if !ok {
				return false
			}
			holds, known := terms[t].decides(v, enc)
			if !known {
				return false
			}
			if !holds {
				return true
			}
		}
		return keep(r)
	})
	if !served {
		return 0, false
	}
	return read, true
}

// decides is holds where v settles k's comparison: known is false for a TEXT
// or BLOB a range's bounds that are not numbers do not order.
func (k *unionCheck) decides(v Value, enc TextEncoding) (holds, known bool) {
	switch r := k.rng; {
	case v.Typ == Null:
		return false, true
	case r != nil:
		switch {
		case v.Typ == Int && r.lo.Typ != Float && r.hi.Typ != Float:
			lo, hi, x := r.lo.I, r.hi.I, v.I
			return (r.lo.Typ == Null || x > lo || x == lo && r.loIncl) && (r.hi.Typ == Null || x < hi || x == hi && r.hiIncl), true
		case v.Typ != Int && v.Typ != Float:
			return k.holds(v, enc), r.numeric()
		}
		return !r.below(v) && !r.above(v), true
	case v.Typ == Int && k.probe.Typ == Int && k.set == nil:
		return v.I == k.probe.I, true
	}
	return k.holds(v, enc), true
}
