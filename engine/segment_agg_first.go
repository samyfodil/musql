package engine

import (
	"math"
	"sync/atomic"
)

// An aggregate with no GROUP BY whose only aggregates are count(*), read
// beside bare columns: "SELECT count(*), a FROM t". C steps every row, and
// takes the bare columns from the first (select.c's regAcc, set once the
// first row's are read). Here the first row is stepped through the loop's
// own OpAggStep, and the rows left are counted without being read.

// segAggFirst is the P4 of the OpSegHashAgg guarding such a loop: the plan of
// its OpAggStep, which P3 addresses.
type segAggFirst struct{ plan *aggPlan }

// segAggFirstServed counts the statements segAggFirstRow answered, for tests.
var segAggFirstServed atomic.Int64

// segAggFirstPeephole puts the guard ahead of the loop of
//
//	Init; AggReset; OpenRead c; Rewind c -> close
//	top:   AggStep; Next c -> top
//	close: Close c; ...
//
// where every aggregate is a plain count(*) and nothing but the first row's
// bare columns is read (aggPlanBareOnly).
func segAggFirstPeephole(prog *Program) bool {
	if !jitEnabled || prog == nil {
		return false
	}
	in := prog.Insns
	if len(in) < 8 || in[0].Op != OpInit || in[1].Op != OpAggReset || in[2].Op != OpOpenRead || in[3].Op != OpRewind ||
		in[4].Op != OpAggStep || in[5].Op != OpNext || in[6].Op != OpClose {
		return false
	}
	c := in[2].P1
	plan, ok := in[4].P4.(*aggPlan)
	if !ok || plan == nil || in[3].P1 != c || in[3].P4 != nil || in[3].P2 != 6 || in[4].P3 != 0 || in[5].P1 != c || in[5].P2 != 4 || in[6].P1 != c ||
		plan.slot != 0 || plan.rowFree || len(plan.cursors) != 1 || plan.cursors[0] != c || !aggPlanBareOnly(plan) {
		return false
	}
	tmpls := aggPlanTemplates(plan)
	if len(tmpls) == 0 {
		return false
	}
	for _, it := range tmpls {
		if it.kind != aggCountStar || it.expr != nil || it.filter != nil || it.distinct || it.orderBy != nil {
			return false
		}
	}
	const guardAt, shift = 3, 1
	out := make([]Instruction, 0, len(in)+shift)
	out = append(out, in[:guardAt]...)
	out = append(out, Instruction{Op: OpSegHashAgg, P1: c, P2: 6 + shift, P3: 4 + shift, P4: &segAggFirst{plan: plan}})
	for _, ins := range in[guardAt:] {
		if segJoinJumpsP2(ins.Op) && ins.P2 >= guardAt {
			ins.P2 += shift
		}
		out = append(out, ins)
	}
	prog.Insns = out
	return true
}

// segAggFirstRow steps the first row of op's cursor through the loop's
// OpAggStep and adds the rows after it to every count(*), reporting whether
// it did: false leaves the loop to run, on a cursor it rewinds itself.
func (m *vdbe) segAggFirstRow(insns []Instruction, op *Instruction, first *segAggFirst) (bool, error) {
	cur := m.cursors[op.P1]
	if cur == nil || cur.tbl == nil || cur.pager == nil || cur.rowStore != nil || cur.fill != nil || cur.sub != nil || cur.vt != nil ||
		op.P3 <= 0 || op.P3 >= len(insns) || insns[op.P3].Op != OpAggStep {
		return false, nil
	}
	cur.segFilter, cur.params = nil, m.params
	// One row is read, so the segments' own rows are always the cheaper.
	cur.segOneRow = true
	err := cur.rewind()
	cur.segOneRow = false
	if err != nil {
		return false, err
	}
	// Only rows that can be passed over unread: a lazy source's, or built ones.
	switch src := cur.segSrc; {
	case src != nil:
		if src.filter != nil || src.point || src.aheadPos < len(src.ahead) {
			return false, nil
		}
	case !cur.materialized:
		return false, nil
	}
	if !cur.advance() {
		return false, cur.streamErrPending
	}
	if err := m.execAggStep(&insns[op.P3], first.plan); err != nil {
		return false, err
	}
	var rest int64
	if src := cur.segSrc; src != nil {
		rest = src.skip(math.MaxInt64)
		cur.pos += int(rest)
	} else {
		rest = int64(len(cur.rows) - 1 - cur.pos)
		cur.pos = len(cur.rows) - 1
	}
	add := func(items []*aggItem) {
		for _, it := range items {
			if it.kind == aggCountStar {
				it.cnt += rest
			}
		}
	}
	accs := m.aggAccs
	for _, set := range accs.out {
		add(set)
	}
	add(accs.having)
	for _, set := range accs.order {
		add(set)
	}
	if m.billedCursor(insns, op.P1) {
		m.nRead += min(1+rest, cur.readCap())
	}
	segAggFirstServed.Add(1)
	return true, nil
}
