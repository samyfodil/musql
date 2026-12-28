package engine

import (
	"fmt"
	"math"
	"sync/atomic"
)

// "SELECT DISTINCT col FROM t" over a columnar table: the loop built a record
// per row and probed the distinct set with it. When col is a clean int64 block
// (or the rowid alias) the distinct values come straight off the block, in the
// order the loop would first meet them -- segment by segment, row by row, which
// is rowid order -- and OpSegEmitRow hands them out. A collation cannot matter:
// every value is an integer.

// segDistinctPlan is what OpSegDistinct carries.
type segDistinctPlan struct {
	col int
}

// segDistinctPeephole rewrites
//
//	Init; DistinctOpen d; OpenRead c; <prologue>; Rewind c -> close
//	top:  Column c.col -> r; [SCopy r -> base]; MakeRecord base 1 -> rr
//	      Distinct d -> next, rr; ResultRow base 1
//	next: Next c -> top
//	close: Close c; Halt
//
// by putting an OpSegDistinct guard after the OpenRead and appending the emit
// loop OpSegOrderLimit uses. Anything else is left alone.
func segDistinctPeephole(prog *Program) bool {
	if !jitEnabled || prog == nil {
		return false
	}
	in := prog.Insns
	if len(in) < 11 || in[0].Op != OpInit || in[1].Op != OpDistinctOpen || in[2].Op != OpOpenRead {
		return false
	}
	set, cursor := in[1].P1, in[2].P1
	rewindAt := 3
	for rewindAt < len(in) && segIsScanPrologue(in[rewindAt].Op) {
		if in[rewindAt].Op == OpAutoIndexOrder {
			return false // index order, not rowid order: a different first row
		}
		rewindAt++
	}
	pc := rewindAt + 1
	if pc+5 >= len(in) || in[rewindAt].Op != OpRewind || in[rewindAt].P1 != cursor {
		return false
	}
	col := in[pc]
	if col.Op != OpColumn || col.P1 != cursor {
		return false
	}
	base := col.P3
	pc++
	if in[pc].Op == OpSCopy && in[pc].P1 == col.P3 {
		base = in[pc].P2
		pc++
	}
	if pc+5 >= len(in) {
		return false
	}
	rec, dist, row, next, cl, halt := in[pc], in[pc+1], in[pc+2], in[pc+3], in[pc+4], in[pc+5]
	nextAt := pc + 3
	if rec.Op != OpMakeRecord || rec.P1 != base || rec.P2 != 1 ||
		dist.Op != OpDistinct || dist.P1 != set || dist.P2 != nextAt || dist.P3 != rec.P3 ||
		row.Op != OpResultRow || row.P1 != base || row.P2 != 1 ||
		next.Op != OpNext || next.P1 != cursor || next.P2 != rewindAt+1 ||
		in[rewindAt].P2 != nextAt+1 || cl.Op != OpClose || cl.P1 != cursor || halt.Op != OpHalt || pc+5 != len(in)-1 {
		return false
	}
	out := make([]Instruction, 0, len(in)+5)
	out = append(out, in[0], in[1], in[2])
	emitAt := len(in) + 1
	out = append(out, Instruction{Op: OpSegDistinct, P1: base, P2: cursor, P3: emitAt, P4: &segDistinctPlan{col: col.P2}})
	for _, ins := range in[3:] {
		switch ins.Op {
		case OpRewind, OpNext, OpDistinct, OpGoto, OpIf, OpIfNot:
			ins.P2++
		}
		out = append(out, ins)
	}
	out = append(out,
		Instruction{Op: OpSegEmitRow, P1: base, P2: emitAt + 3, P3: 1},
		Instruction{Op: OpResultRow, P1: base, P2: 1},
		Instruction{Op: OpGoto, P2: emitAt},
		Instruction{Op: OpHalt})
	prog.Insns = out
	return true
}

// segDistinctTable answers the statement: col's distinct values in first-seen
// order, one row each. It serves a clean table only (no log to merge) and a
// column that is a clean int64 block or the rowid alias, else declines.
func (p *ReadOnlyPager) segDistinctTable(rootPage uint32, col, ipkCol int) ([][]Value, bool) {
	if p == nil || p.segs == nil || !p.segCleanFor(rootPage) {
		return nil, false
	}
	segs, ok := p.segs.byRoot[rootPage]
	if !ok {
		return nil, false
	}
	blocks := make([][]int64, len(segs))
	lo, hi := int64(math.MaxInt64), int64(math.MinInt64)
	for i, s := range segs {
		if col == ipkCol {
			continue // read from the rowid block below
		}
		if !segPredColsFilterable(s, []segPred{{Col: col}}) {
			return nil, false
		}
		b, okb := s.Int64Column(col)
		if !okb || len(b) < s.nRows {
			return nil, false
		}
		blocks[i] = b[:s.nRows]
		for _, v := range blocks[i] {
			lo, hi = min(lo, v), max(hi, v)
		}
	}
	// A narrow range is marked in a bitset, a probe per row costing a shift
	// and a mask; a wide one (or the rowid, unique anyway) in a map.
	var bits []uint64
	var seen map[int64]struct{}
	if col != ipkCol && lo <= hi && uint64(hi-lo) < 1<<22 {
		bits = make([]uint64, uint64(hi-lo)/64+1)
	} else {
		seen = map[int64]struct{}{}
	}
	var vals []Value
	for i, s := range segs {
		block := blocks[i]
		for r := 0; r < s.nRows; r++ {
			var v int64
			if block == nil {
				v = int64(s.Rowid(r))
			} else {
				v = block[r]
			}
			if bits != nil {
				o := uint64(v - lo)
				if bits[o/64]&(1<<(o%64)) != 0 {
					continue
				}
				bits[o/64] |= 1 << (o % 64)
			} else {
				if _, dup := seen[v]; dup {
					continue
				}
				seen[v] = struct{}{}
			}
			vals = append(vals, Value{Typ: Int, I: v})
		}
	}
	rows := make([][]Value, len(vals))
	for i := range vals {
		rows[i] = vals[i : i+1 : i+1]
	}
	return rows, true
}

// segDistinctWalk runs the loop of a statement whose every aggregate is a
// DISTINCT count, sum, total or avg of the one column it reads, where the
// cursor walks a stored order led by that column (a cover, positioned by
// OpAutoIndexOrder): it reads the rows the loop would, in its order, and steps
// the aggregates only on a value not identical to the one before it, which
// they would find a duplicate. In the key's order nearly every repeat is
// that, so the aggregates step about once per distinct value, as C's
// WHERE_DISTINCT_ORDERED loop compares each value with the last instead of
// probing its ephemeral index. It answers each aggregate's final value, in
// the order of plan's; false, having done nothing, for any other loop.
func (m *vdbe) segDistinctWalk(cur *vdbeCursor, plan *segProgPlan, insns []Instruction, pc int) ([]Value, bool, error) {
	ps := plan.src
	if segDistinctWalkOff || ps == nil || ps.series != nil || pc+1 >= len(insns) || insns[pc+1].Op != OpRewind || insns[pc+1].P1 != ps.cursor {
		return nil, false, nil
	}
	src := &cur.pointSrc
	if !cur.keyListReady || !src.cover || cur.materialized || cur.seekReseek || cur.segFilter != nil ||
		src.filter != nil || src.spans != nil || src.ranged || len(src.segs) == 0 || src.segs[0].cover == nil {
		return nil, false, nil
	}
	body := ps.body
	if len(body) == 0 || body[0].Op != OpColumn || body[0].P1 != ps.cursor || body[0].P2 != src.segs[0].cover.cols[0] {
		return nil, false, nil
	}
	for _, in := range body[1:] {
		if in.Op != OpSCopy {
			return nil, false, nil
		}
	}
	step := &insns[ps.aggAt]
	ap, ok := step.P4.(*aggPlan)
	if !ok || step.Op != OpAggStep || ap.slot != 0 || !ap.rowFree {
		return nil, false, nil
	}
	for _, a := range ps.aggs {
		if !a.distinct || a.distinctRuns || a.filter != nil || a.orderBy != nil {
			return nil, false, nil
		}
		switch a.kind {
		case aggCount, aggSum, aggTotal, aggAvg:
		default:
			return nil, false, nil
		}
	}
	c, dst := body[0].P2, body[0].P3
	if c < 0 || c >= len(src.cols) {
		return nil, false, nil
	}
	if m.aggAccs == nil {
		return nil, false, nil
	}
	sorted := func(accs []*aggItem) {
		for _, it := range accs {
			if it.distinct {
				it.distState().sorted = true
			}
		}
	}
	for _, accs := range m.aggAccs.out {
		sorted(accs)
	}
	sorted(m.aggAccs.having)
	for _, accs := range m.aggAccs.order {
		sorted(accs)
	}
	var prev Value
	have := false
	for _, s := range src.segs {
		if m.intr != nil && m.intr.Load() {
			return nil, false, ErrInterrupted
		}
		// A row whose cell repeats the previous row's reads the same value,
		// unless a NULL reads as the rowid.
		run, cells := s.cellRun(c)
		cells = cells && s.fullWidth && !src.cols[c].isIPK
		back := 1
		if src.rev {
			back = -1
		}
		for k := range s.nRows {
			i := k
			if src.rev {
				i = s.nRows - 1 - k
			}
			if k > 0 && cells && run.same(i, i-back) {
				continue
			}
			v := segColumnValue(src.cols, s, i, min(s.Width(i), len(src.cols)), s.Rowid(i), c)
			if have && valuesIdentical(v, prev) {
				continue
			}
			prev, have = v, true
			m.regs[dst] = v
			for _, in := range body[1:] {
				m.regs[in.P2] = m.regs[in.P1]
			}
			if err := m.execAggStep(step, ap); err != nil {
				return nil, false, err
			}
		}
	}
	var out []Value
	for _, accs := range m.aggAccs.out {
		for _, it := range accs {
			v, err := it.finalize()
			if err != nil {
				return nil, false, err
			}
			out = append(out, v)
		}
	}
	if len(out) != len(ps.aggs) {
		return nil, false, fmt.Errorf("engine: internal: %d aggregates walked, %d planned", len(out), len(ps.aggs))
	}
	segDistinctWalks.Add(1)
	return out, true, nil
}

// segDistinctWalkOff turns segDistinctWalk off, for tests that compare it
// with the loop; segDistinctWalks counts the loops it ran.
var (
	segDistinctWalkOff bool
	segDistinctWalks   atomic.Int64
)

// segCellRun reads a column's cells to tell whether a row repeats another:
// fixed is its 8-byte cells, or cells its TEXT or BLOB ones (offset and
// length in heap); nulls and exc its NULL and exception bitmaps, nil where
// no row has one.
type segCellRun struct {
	fixed []int64
	cells []uint64
	heap  []byte
	nulls []byte
	exc   []uint64
}

// cellRun is column c's segCellRun; false where its cells are not read so.
func (s *segment) cellRun(c int) (segCellRun, bool) {
	var r segCellRun
	if c < 0 || c >= len(s.cols) {
		return r, false
	}
	if n := int(s.cols[c].nullOff); n != 0 {
		if n+(s.nRows+7)/8 > len(s.buf) {
			return r, false
		}
		r.nulls = s.buf[n : n+(s.nRows+7)/8]
	}
	if c < len(s.excRows) {
		r.exc = s.excRows[c]
	}
	var ok bool
	if r.fixed, ok = s.fixedBlock(c); ok {
		return r, true
	}
	r.cells, ok = s.rawBytesCells(c)
	r.heap = s.heap
	return r, ok
}

// same reports whether rows i and j read the same value: both NULL, or
// neither NULL nor an exception and the same cell or the same heap bytes.
// false says nothing.
func (r *segCellRun) same(i, j int) bool {
	if r.nulls != nil {
		ni, nj := r.nulls[i/8]&(1<<uint(i%8)) != 0, r.nulls[j/8]&(1<<uint(j%8)) != 0
		if ni || nj {
			return ni && nj
		}
	}
	if r.exc != nil && (r.exc[i/64]&(1<<uint(i%64)) != 0 || r.exc[j/64]&(1<<uint(j%64)) != 0) {
		return false
	}
	if r.fixed != nil {
		return r.fixed[i] == r.fixed[j]
	}
	a, b := r.cells[i], r.cells[j]
	if a == b {
		return true
	}
	n := a >> 32
	if n != b>>32 || uint64(uint32(a))+n > uint64(len(r.heap)) || uint64(uint32(b))+n > uint64(len(r.heap)) {
		return false
	}
	return string(r.heap[uint32(a):uint64(uint32(a))+n]) == string(r.heap[uint32(b):uint64(uint32(b))+n])
}
