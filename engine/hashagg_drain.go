package engine

import (
	"slices"
	"sync/atomic"
)

// The drain of a hash aggregate whose groups are many INTEGER keys and whose
// results read nothing but the key: a GROUP BY that only lists or counts its
// keys. Draining it a group at a time costs four instructions a group, each
// loading the group's state that none of them reads (#688).
//
// hashAggDrainPeephole puts OpHashAggDrain in the drain's OpHashAggData, the
// loop otherwise unchanged:
//
//	top:  HashAggData -> rk
//	      AggResult rk -> r[base+i] ...   one for each result column, in order
//	      ResultRow r[base..]
//	      HashAggNext -> top
//
// OpHashAggDrain writes the rows of the dense tail's groups (hashAggState.tail)
// whose results it can read off the key, as those instructions would, and
// jumps past the loop when that was the last group. At any other group it is
// OpHashAggData, and the loop runs it.

// hashAggDrainHits counts the runs of OpHashAggDrain that read groups off
// their keys.
var hashAggDrainHits atomic.Int64

// hashAggDrain is OpHashAggDrain's P4: the loop's instructions after it.
type hashAggDrain struct {
	results []*Instruction
	row     *Instruction
	next    int // the OpHashAggNext's address
}

// hashAggDrainPeephole rewrites each drain loop of prog it recognises, and
// reports whether it rewrote one.
func hashAggDrainPeephole(prog *Program) bool {
	if !jitEnabled || prog == nil {
		return false
	}
	in := prog.Insns
	done := false
	for top := range in {
		if in[top].Op != OpHashAggData {
			continue
		}
		rk := in[top].P2
		at := top + 1
		var results []*Instruction
		for at < len(in) && in[at].Op == OpAggResult {
			r := &in[at]
			info, ok := r.P4.(*aggResultInfo)
			if !ok || r.P3 != rk || info.set != aggSetOut || info.preset != nil || info.conv || info.plan == nil || info.plan.slot != 0 ||
				!hashAggDrainKeyOnly(info) {
				break
			}
			results = append(results, r)
			at++
		}
		if len(results) == 0 || at+1 >= len(in) {
			continue
		}
		row, next := &in[at], &in[at+1]
		if row.Op != OpResultRow || row.P4 != nil || row.P2 != len(results) ||
			next.Op != OpHashAggNext || next.P2 != top {
			continue
		}
		for i, r := range results {
			if r.P1 != row.P1+i {
				results = nil
				break
			}
		}
		if results == nil || hashAggDrainJumpedInto(in, top, at+1) {
			continue
		}
		in[top] = Instruction{Op: OpHashAggDrain, P2: rk, P3: at + 2, P4: &hashAggDrain{results: results, row: row, next: at + 1}}
		done = true
	}
	return done
}

// hashAggDrainKeyOnly reports whether info's result may be a read of the
// group's key: it aggregates nothing and its program runs nothing.
func hashAggDrainKeyOnly(info *aggResultInfo) bool {
	if info.idx >= len(info.plan.outPlans) {
		return false
	}
	it := info.plan.outPlans[info.idx]
	return it != nil && len(it.aggTemplates) == 0 && it.prog != nil && it.prog.prog != nil && it.prog.runsNothing()
}

// hashAggDrainJumpedInto reports whether any instruction of in jumps to an
// address in (top, last]: the loop is then not only entered at its top.
func hashAggDrainJumpedInto(in []Instruction, top, last int) bool {
	for pc := range in {
		if pc > top && pc <= last {
			continue
		}
		i := in[pc]
		if explainJumpsComputed(i.Op) {
			return true
		}
		if explainJumpsP2(i) && i.P2 > top && i.P2 <= last || explainJumpsP3(i.Op) && i.P3 > top && i.P3 <= last {
			return true
		}
	}
	return false
}

// hashAggDrainKey is how one result reads its group's key: the key itself,
// the key as a column of the group's first row (keyColumn), with its column's
// conversions, or NULL for a column that is no key's.
type hashAggDrainKey struct {
	col        bool
	null       bool
	real, ints bool
}

// hashAggDrainKeys is how each of d's results reads the key, for groups whose
// state is a's with no accumulator values; false where one reads anything
// else, or its value is not the key's by every group's state.
func hashAggDrainKeys(a *aggAccumulators, d *hashAggDrain, ks []hashAggDrainKey) ([]hashAggDrainKey, bool) {
	ks = ks[:0]
	for _, r := range d.results {
		info := r.P4.(*aggResultInfo)
		plan := info.plan
		if info.idx >= len(plan.outPlans) || info.idx >= len(a.out) || len(a.out[info.idx]) != 0 || len(plan.keyCols) != 1 {
			return nil, false
		}
		p := plan.outPlans[info.idx].prog
		if p == nil || p.prog == nil || !p.runsNothing() {
			return nil, false
		}
		reg := p.resultReg
		switch {
		case reg >= p.aggBase && reg < p.aggBase+p.nAgg:
			return nil, false
		case reg >= p.keyBase && reg < p.keyBase+p.nKey:
			if reg != p.keyBase {
				return nil, false
			}
			ks = append(ks, hashAggDrainKey{})
		default:
			c := reg - p.colBase
			if !a.fromKeys || c < 0 || c >= p.nCols || c >= a.rowWidth || !slices.Contains(a.cols, c) {
				return nil, false
			}
			k := slices.Index(plan.keyCols, c)
			ks = append(ks, hashAggDrainKey{col: true, null: k != 0,
				real: slices.Contains(plan.realCols, c), ints: slices.Contains(plan.intCols, c)})
		}
	}
	return ks, true
}

// value is the result of a group whose key is k and whose state has the
// anchor flag anchor; false where aggResult would read more than the key.
func (k hashAggDrainKey) value(key int64, anchor bool) (Value, bool) {
	v := Value{Typ: Int, I: key}
	if !k.col {
		return v, true
	}
	if !anchor {
		return Value{}, false
	}
	if k.null {
		v = Value{}
	}
	if k.real {
		if v.Typ == Int {
			v = Value{Typ: Float, F: float64(v.I)}
		} else {
			v.intReal = false
		}
	}
	if k.ints {
		v = recordValue(v)
	}
	return v, true
}

// hashAggDrainFast writes the rows of the drain's groups from the current
// one, while each is a tail group whose results are its key's, as the loop
// would. It returns the rows, whether the run stops there to hand them over
// (the machine then resumes at the OpHashAggNext), and whether the groups are
// exhausted. At a group it does not write, the current one, it has done
// nothing to it.
func (m *vdbe) hashAggDrainFast(d *hashAggDrain, rows [][]Value) (_ [][]Value, yield, exhausted bool) {
	h := m.hashAgg
	if h == nil || h.denseAccs == nil || len(h.denseItems) != 0 || h.stream || len(h.tail) == 0 {
		return rows, false, false
	}
	if m.firstRow || m.yieldReuse || m.memberSeen != nil || m.countHeld || m.maxRows > 0 {
		return rows, false, false
	}
	lo, hi := h.tailAt, h.tailAt+len(h.tail)
	if h.pos < lo || h.pos >= hi {
		return rows, false, false
	}
	a := h.denseAccs
	if a.anchorRisk {
		return rows, false, false
	}
	ks, ok := hashAggDrainKeys(a, d, m.drainKeys[:0])
	m.drainKeys = ks
	if !ok {
		return rows, false, false
	}
	h.storeDense()
	a.conv = nil
	m.aggAccs = a
	hashAggDrainHits.Add(1)
	n := d.row.P2
	// The registers end as the last row the loop wrote leaves them.
	var row []Value
	defer func() {
		if row != nil {
			copy(m.regs[d.row.P1:d.row.P1+n], row)
		}
	}()
	total := len(h.sorted) + len(h.tail)
	for h.pos < hi {
		if m.intr != nil && m.intr.Load() {
			return rows, false, false
		}
		// The groups up to the end of the tail, of the batch, or of a chunk
		// that keeps an interrupt in reach.
		cnt := min(hi-h.pos, 4096)
		if m.yield {
			cnt = min(cnt, max(m.yieldBatch-len(rows), 1))
		}
		g := h.pos - lo
		keys, flags := h.tail[g:g+cnt], h.denseFlags[h.tailDense+int32(g):][:cnt]
		vals := m.rowAlloc(n * cnt)
		for i, key := range keys {
			next := vals[i*n : i*n+n : i*n+n]
			anchor := flags[i]&denseAnchor != 0
			for j, k := range ks {
				v, ok := k.value(key, anchor)
				if !ok {
					h.pos += i
					if m.yield && m.yieldBatch > 0 {
						m.batchRows = rows
					}
					return rows, false, false
				}
				next[j] = v
			}
			row = next
			rows = appendRow(rows, row)
		}
		h.pos += cnt - 1
		if m.yield {
			if m.yieldBatch == 0 || len(rows) >= m.yieldBatch {
				return rows, true, false
			}
			m.batchRows = rows
		}
		if h.pos++; h.pos >= total {
			return rows, false, true
		}
	}
	return rows, false, false
}
