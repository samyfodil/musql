package engine

import (
	"bytes"
	"sync/atomic"
)

// A count over a MULTI-INDEX OR: C's sub-scans are covering for count(*), so
// it counts the rowids its RowSet keeps without reading a row. The loop here
// fetched every row of the union and ran the WHERE on it. Where the WHERE is
// that OR alone and every disjunct the comparison its sub-scan's index seeks
// (multiOrWhole), OpSegUnionCount counts the union from the compared columns
// instead, before the loop, which stays for when it declines.

// segUnionCountsServed counts the statements OpSegUnionCount answered, for
// tests.
var segUnionCountsServed atomic.Int64

// segUnionCountPlan is OpSegUnionCount's P4: the union its cursor seeks, and
// the column count(col) counts, or -1 for count(*).
type segUnionCountPlan struct {
	hint *indexUnionHint
	col  int
}

// segUnionCountPeephole puts OpSegUnionCount ahead of the Rewind of
//
//	Init; AggReset; OpenRead c; <keys>; SeekRowidSetHint c (whole union)
//	Rewind c -> close
//	top:   <the WHERE>; AggStep count(*)
//	       Next c -> top
//	close: Close c; AggResult; ResultRow; Halt
//
// or its count(col), the column loaded just before the AggStep (Column;
// SCopy), and reports whether it did.
func segUnionCountPeephole(prog *Program) bool {
	if !jitEnabled || prog == nil {
		return false
	}
	in := prog.Insns
	end := len(in)
	if end < 10 || segMainEnd(in) != end || in[0].Op != OpInit || in[1].Op != OpAggReset || in[2].Op != OpOpenRead ||
		in[end-1].Op != OpHalt || in[end-2].Op != OpResultRow || in[end-3].Op != OpAggResult || in[end-4].Op != OpClose {
		return false
	}
	c := in[2].P1
	var hint *indexUnionHint
	rewindAt := 3
	for ; rewindAt < end && in[rewindAt].Op != OpRewind; rewindAt++ {
		switch ins := in[rewindAt]; ins.Op {
		case OpSeekRowidSetHint:
			h, ok := ins.P4.(*indexUnionHint)
			if !ok || !h.whole || hint != nil || ins.P1 != c {
				return false
			}
			hint = h
		case OpInteger, OpInt64, OpReal, OpString8, OpNull, OpBlob, OpVariable, OpNegative, OpSCopy, OpAutoIndexOrder:
		default:
			return false
		}
	}
	closeAt, nextAt, aggAt := end-4, end-5, end-6
	if hint == nil || rewindAt >= aggAt || in[rewindAt].P1 != c || in[rewindAt].P2 != closeAt || in[rewindAt].P4 != nil ||
		in[closeAt].P1 != c || in[nextAt].Op != OpNext || in[nextAt].P1 != c || in[nextAt].P2 != rewindAt+1 ||
		in[aggAt].Op != OpAggStep || in[aggAt].P3 != 0 {
		return false
	}
	plan, ok := in[aggAt].P4.(*aggPlan)
	a := segPlanSoleAgg(plan)
	if !ok || a == nil || a.filter != nil || !segPlanNoMagnet(plan) {
		return false
	}
	countCol, bodyEnd := -1, aggAt
	switch {
	case segPlanIsPlainCountStar(plan):
	case a.kind == aggCount && a.expr != nil:
		col, scopy := in[aggAt-2], in[aggAt-1]
		if col.Op != OpColumn || col.P1 != c || scopy.Op != OpSCopy || scopy.P1 != col.P3 {
			return false
		}
		countCol, bodyEnd = col.P2, aggAt-2
	default:
		return false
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
	results, ok := segServedResults(in[end-3:end-2], -1)
	if !ok {
		return false
	}
	// The guard jumps to a copy of the tail: the original's AggResult would
	// overwrite the count with the accumulators the loop never filled.
	out := make([]Instruction, 0, end+3+len(results))
	out = append(out, in[:rewindAt]...)
	out = append(out, Instruction{Op: OpSegUnionCount, P1: in[end-3].P1, P2: c, P3: end + 1, P4: &segUnionCountPlan{hint: hint, col: countCol}})
	for _, ins := range in[rewindAt:] {
		if segJumpsP2(ins.Op) && ins.P2 >= rewindAt {
			ins.P2++
		}
		out = append(out, ins)
	}
	out = append(out, in[closeAt])
	out = append(out, results...)
	out = append(out, in[end-2], in[end-1])
	prog.Insns = out
	return true
}

// segUnionCount answers op, an OpSegUnionCount, reporting whether it did.
func (m *vdbe) segUnionCount(insns []Instruction, op *Instruction) bool {
	p, ok := op.P4.(*segUnionCountPlan)
	cur := m.cursors[op.P2]
	if !ok || cur == nil || cur.pager == nil {
		return false
	}
	n, read, ok := cur.unionCount(p.hint, p.col)
	if !ok {
		return false
	}
	m.regs[op.P1] = Value{Typ: Int, I: n}
	if m.billedCursor(insns, op.P2) {
		m.nRead += min(read, cur.readCap())
	}
	segUnionCountsServed.Add(1)
	return true
}

// unionCount is count(*), or count(col) for col >= 0, over cur's union of
// seeks under a whole WHERE (h): a row counts when one of its sub-scans'
// comparisons holds of it, read from the compared columns alone instead of
// the fetched row. read is the rows the loop would have stepped onto. ok is
// false where a comparison is not settled so, and the loop answers.
func (cur *vdbeCursor) unionCount(h *indexUnionHint, col int) (n, read int64, ok bool) {
	checks := cur.seekChecks
	if !h.whole || !cur.seekSetConfigured || cur.rowStore != nil || cur.tbl == nil || cur.hasGeneratedCols() ||
		len(checks) != len(h.keys) || len(cur.seekGroups) != len(cur.seekSet) || col >= 0 && col == cur.tbl.ipkIndex {
		return 0, 0, false
	}
	for _, k := range checks {
		if !k.ok || k.col < 0 || k.col == cur.tbl.ipkIndex {
			return 0, 0, false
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
		case holds && col >= 0:
			v, ok := r.col(col)
			if !ok {
				return false
			}
			if v.Typ != Null {
				n++
			}
		case holds:
			n++
		case unknown:
			return false
		}
		return true
	})
	if !served {
		return 0, 0, false
	}
	return n, read, true
}

// decides is holds where v settles k's comparison: known is false for a value
// a range does not order against its numeric bounds.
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
			return false, false
		}
		return !r.below(v) && !r.above(v), true
	case v.Typ == Int && k.probe.Typ == Int && k.set == nil:
		return v.I == k.probe.I, true
	}
	return k.holds(v, enc), true
}
