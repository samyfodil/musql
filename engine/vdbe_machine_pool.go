package engine

import (
	"sync"
	"sync/atomic"
)

// A pool of reusable VDBE machines, resized to fit each program (vdbe.c's
// sqlite3VdbeReset). Package-level to allow sharing across connections.
//
// WHAT MAY BE REUSED AND WHAT MAY NOT is the whole of the correctness argument,
// and it turns on one question: did the machine HAND THIS MEMORY OUT?
//
//   - regs is reused. Every one of its 27 read sites copies OUT of it
//     (copy(dst, m.regs[a:b]) or append([]Value(nil), ...)); nothing retains a
//     sub-slice. It is CLEARED on release, so a stale value cannot be read as
//     this execution's -- and clearing a []Value zeroes the Value structs, not
//     the byte arrays their .S fields pointed at, so text handed out earlier
//     stays valid.
//   - recRegs is reused on regs' terms. It holds only the HEADERS of records --
//     every reader stores or copies the record itself, never the slice of
//     them -- and the records are recChunk's, below, which is never reused. It
//     is cleared on release so the pool pins no record.
//   - recChunk is DROPPED, never reused. It is a bump allocator, and the
//     records it carves are stored in the row store BY REFERENCE (rowStore.put
//     keeps the caller's slice). Recycling it would overwrite committed rows
//     with the next statement's registers. Dropping it costs nothing: it was
//     allocated per execution already.
//   - Everything else is zeroed by reconstructing the struct from a composite
//     literal, so a field added later is zero by default rather than stale by
//     default. That is deliberate: the failure mode of forgetting one is a
//     wrong answer, and this makes forgetting the SAFE direction.
func (prog *Program) getMachine() *vdbe { return prog.getMachineFrom(nil) }

// getMachineFrom is getMachine taking *spare first when it holds a machine: a
// session's own slot, which a statement loop reuses without the pool's
// per-processor bookkeeping. The slot is emptied, so a nested run (a trigger
// body) goes to the pool.
func (prog *Program) getMachineFrom(spare **vdbe) *vdbe {
	var m *vdbe
	if spare != nil && *spare != nil {
		m, *spare = *spare, nil
	} else {
		m, _ = vdbeMachines.Get().(*vdbe)
	}
	if m == nil {
		m = &vdbe{}
	}
	// Another program's kept scans are never this one's: its sources are not
	// this program's, and the full list would keep none of them.
	if m.vtKeptBy != prog {
		clear(m.vtKept)
		m.vtKept = m.vtKept[:0]
	}
	m.regs = prog.regFile(m.regs, true)
	if cap(m.recRegs) < prog.NRecRegs {
		m.recRegs = make([][]Value, prog.NRecRegs)
	} else {
		m.recRegs = m.recRegs[:prog.NRecRegs]
	}
	if cap(m.cursors) < prog.NCursors {
		m.cursors = make([]*vdbeCursor, prog.NCursors)
	} else {
		// NOT cleared: the slots hold SCRUBBED CURSOR SHELLS that putMachine kept
		// on purpose (see there), and openCursorInto fills one rather than
		// allocating. A slot past the previous program's cursor count is nil, which
		// openCursorInto allocates for.
		m.cursors = m.cursors[:prog.NCursors]
	}
	return m
}

// openCursorInto is openCursor over the machine's own slot, reusing the shell
// pooled there when there is one. A vdbeCursor is 496 bytes and every statement
// with a FROM clause allocates at least one.
//
// The whole struct is cleared, never patched, so a field added to vdbeCursor
// later cannot arrive here still holding the last statement's value: by
// putMachine's scrub, or here for a shell this run already opened.
func (m *vdbe) openCursorInto(slot int, p *ReadOnlyPager, tbl *resolvedTable) *vdbeCursor {
	cur := m.cursorShell(slot)
	if !cur.scrubbed {
		// A list seek's buffers outlive the cursor, for a subquery that opens
		// it once per outer row and seeks once (segListSeek).
		ps := &cur.pointSrc
		src := segRowSource{listSegs: ps.listSegs[:0], listRows: ps.listRows[:0], listKeys: ps.listKeys[:0], listPerm: ps.listPerm[:0], listHits: ps.listHits[:0]}
		// And its sorted seek's rows, for the same table read the same way
		// (segSortedReady checks they are still the table's).
		var kept *segSortedRows
		if cur.pager == p && cur.tbl == tbl {
			kept = cur.keptSorted
			if cur.segSorted != nil {
				kept = cur.segSorted
			}
		}
		// Cleared, then set: a composite literal would be built in a
		// temporary and copied, twice the bytes of a 1.3 KB struct per open.
		*cur = vdbeCursor{}
		cur.pointSrc, cur.keptSorted = src, kept
	}
	cur.pager, cur.tbl, cur.colMask, cur.scrubbed = p, tbl, allColumns, false
	return cur
}

// openRowStoreCursorInto is openRowStoreCursor over the machine's own slot. The
// write path opens one of these per statement -- 465 bytes on a single-row
// INSERT, second only to the change log.
func (m *vdbe) openRowStoreCursorInto(slot int, tbl *tableMeta) *vdbeCursor {
	cur := m.cursorShell(slot)
	if !cur.scrubbed {
		*cur = vdbeCursor{}
	}
	// colMask: see openRowStoreCursor, whose invariant this states too.
	cur.rowStore, cur.pos, cur.colMask, cur.scrubbed = tbl, -1, allColumns, false
	return cur
}

// cursorShell is the machine's slot, allocating one only the first time a
// program of this width runs on this machine.
func (m *vdbe) cursorShell(slot int) *vdbeCursor {
	cur := m.cursors[slot]
	if cur == nil {
		cur = &vdbeCursor{scrubbed: true}
		m.cursors[slot] = cur
	}
	return cur
}

// putMachine returns m to prog's pool, scrubbed. See getMachine for why regs
// survives and recChunk does not.
//
// The scrub is also the TEST: anything that wrongly retained a register file
// reads zeroes afterwards, which the corpus and the harness see as a wrong
// answer rather than as an intermittent one.
func (prog *Program) putMachine(m *vdbe) { prog.putMachineTo(m, nil) }

// putMachineTo is putMachine into *spare when that slot is empty, else the pool.
// The machine is scrubbed the same way either way.
func (prog *Program) putMachineTo(m *vdbe, spare **vdbe) {
	regs, cursors, recRegs := m.regs, m.cursors, m.recRegs[:cap(m.recRegs)]
	// The last accumulator set, for the next execution to rebuild: nothing
	// reads it once this one has finished.
	aggSpare := m.aggAccs
	if aggSpare == nil {
		aggSpare = m.aggSpare
	}
	// Past the file's length too: native code keeps the parameters and outer
	// columns there (jitExtra), and a program of more registers taking this
	// machine would start with one of them in a register it has not written.
	clear(regs[:max(len(regs), min(cap(regs), prog.NReg+prog.jitExtra()))])
	clear(recRegs)
	// The cursor SHELLS are kept and their CONTENTS dropped. Keeping them saves
	// the 496-byte allocation every FROM clause makes; scrubbing them is what
	// stops a finished scan's decoded rows from being pinned by the pool, and
	// stops the next statement from reading the last one's row by accident.
	//
	// Zeroed in place and the list buffers put back, as the machine is below:
	// a composite literal is built whole and copied over.
	lean := prog.leanRun()
	for _, c := range cursors {
		if c != nil && lean {
			// All a lean program's OpenWrite sets (openRowStoreCursorInto).
			c.rowStore, c.pos, c.colMask, c.scrubbed = nil, 0, 0, true
		} else if c != nil {
			ps := &c.pointSrc
			segs, rows, keys, perm, hits := ps.listSegs, ps.listRows, ps.listKeys, ps.listPerm, ps.listHits
			*c = vdbeCursor{}
			keepListBuffers(ps, segs, rows, keys, perm, hits)
			c.scrubbed = true
		}
	}
	// The sub-cache slice too (reuseSubCache), emptied to its full capacity
	// so no cached row is kept alive by the pool.
	sub := m.subCache[:cap(m.subCache)]
	clear(sub)
	// The JIT's cursor views and row copies too (vmJIT.enter), scrubbed: they
	// were three allocations of every point read a native program ran.
	jcur, jsnap, jlive := m.jcur, m.jsnap, m.jLive[:0]
	clear(jcur)
	for i := range jsnap {
		sn := &jsnap[i]
		clear(sn.row[:cap(sn.row)])
		clear(sn.slab[:cap(sn.slab)])
		clear(sn.rows[:cap(sn.rows)])
		*sn = jitSnap{row: sn.row[:0], slab: sn.slab[:0], rows: sn.rows[:0], rids: sn.rids[:0]}
	}
	// The aggregate item machine's shell too (aggItemVM), scrubbed like this one
	// with its register file and sub-cache kept: it was a 1 KB allocation of
	// every aggregate query.
	agg := m.aggVM
	if agg != nil {
		ar, as := agg.regs[:cap(agg.regs)], agg.subCache[:cap(agg.subCache)]
		clear(ar)
		clear(as)
		*agg = vdbe{}
		agg.regs, agg.subCache = ar[:0], as[:0]
	}
	// And the aggregate row context's shell (aggRowCtx), which every use
	// rebuilds whole.
	actx := m.aggCtx
	if actx != nil {
		*actx = evalCtx{}
	}
	// The all-NULL row a row-free aggregate step hands on (aggNullRow), cleared.
	nullRow := m.aggNullRow[:cap(m.aggNullRow)]
	clear(nullRow)
	// The buffers native code gathers rows into (gatherChunk, aggRows), the
	// registers stepGathered borrows and aggResult's values, cleared: a
	// correlated aggregate body allocated them on every run. Only what was
	// written: the step loop clears aggRows as it steps them, and a batch is
	// far longer than the rows a correlated body gathers.
	chunk, aggRows := m.gatherChunk, m.aggRows
	clear(chunk[:m.chunkUsed])
	clear(aggRows)
	if len(chunk) > maxKeptList || cap(aggRows) > maxKeptList {
		chunk, aggRows = nil, nil
	}
	saved, aggVals := m.aggSaved[:cap(m.aggSaved)], m.aggValsBuf[:cap(m.aggValsBuf)]
	clear(saved)
	clear(aggVals)
	// The kept virtual-table scans (keptVtabStream), their last row cleared.
	vtKept := m.vtKept
	for _, k := range vtKept {
		clear(k.s.row)
	}
	if m.coldUsed {
		*m.cold = vdbeCold{}
	}
	// The run's state zeroed in place, without building a literal and copying
	// it over, and the kept slices emptied. The column masks (a pure function
	// of the instructions they are tagged with, cursorMask), the cursor shells,
	// the JIT's views and the aggregate shells stay as they are.
	if lean {
		m.clearLeanRun()
	} else {
		m.vdbeRun = vdbeRun{}
	}
	m.recRegs, m.subCache, m.jLive = recRegs, sub[:0], jlive
	m.aggNullRow, m.gatherChunk, m.aggRows, m.aggSaved, m.aggValsBuf = nullRow, chunk, aggRows[:0], saved[:0], aggVals[:0]
	m.aggSpare = aggSpare
	if spare != nil && *spare == nil {
		// A session's own slot outlives the pool's cycles, so it keeps no
		// scan.
		m.vtKept, m.vtKeptBy = nil, nil
		*spare = m
		return
	}
	m.vtKeptBy = prog
	vdbeMachines.Put(m)
}

// leanRun reports whether prog's run writes no more of vdbeRun than
// clearLeanRun clears: a prepared INSERT ... VALUES into a table with no index,
// trigger or check, run once per row of a load, whose scrub zeroed 1.2 KB to
// clear five fields.
func (prog *Program) leanRun() bool {
	if n := atomic.LoadInt32(&prog.lean); n != 0 {
		return n == 1
	}
	lean := prog.NSorters == 0 && prog.NDistinct == 0 && prog.NSubCache == 0
	for i := range prog.Insns {
		switch prog.Insns[i].Op {
		case OpInit, OpHalt, OpGoto, OpOpenWrite, OpVariable, OpInteger, OpNull, OpSCopy, OpCopy, OpAffinity,
			OpIsNull, OpNotNull, OpMustBeInt, OpNewRowid, OpMakeRecord, OpInsert:
		default:
			lean = false
		}
	}
	n := int32(2)
	if lean {
		n = 1
	}
	atomic.StoreInt32(&prog.lean, n)
	return lean
}

// clearLeanRun zeroes the vdbeRun fields a lean program's run writes
// (leanRun). The engine's tests check that the rest, and the rest of each
// cursor shell, is still zero.
func (m *vdbe) clearLeanRun() {
	m.intr, m.coldUsed, m.jx, m.pager, m.wctx, m.done = nil, false, nil, nil, nil, false
	m.params, m.recChunk, m.recChunkSize = nil, nil, 0
	m.recBytes, m.recBytesSize, m.recBytesAll = nil, 0, nil
	m.sorters, m.distinctSets = nil, nil
	if leanRunCheck != nil {
		leanRunCheck(m)
	}
}

// leanRunCheck, when set, is called on every lean scrub with the rest of
// vdbeRun and of the cursor shells expected zero.
var leanRunCheck func(*vdbe)

// maxKeptList is the most rows a cursor's list buffers may hold and still be
// pooled with its shell.
const maxKeptList = 1 << 16

// keepListBuffers puts a cursor's list buffers back into its cleared source
// emptied, for the next statement's list (an AutoIndexOrder walk builds one
// per execution): listSegs cleared, so the pool pins no segment, and none kept
// past maxKeptList rows.
func keepListBuffers(src *segRowSource, segs []*segment, rows []int, keys []int64, perm []int, hits []int32) {
	if cap(segs) > maxKeptList || cap(rows) > maxKeptList || cap(keys) > maxKeptList || cap(perm) > maxKeptList || cap(hits) > maxKeptList {
		return
	}
	clear(segs[:cap(segs)])
	src.listSegs, src.listRows, src.listKeys, src.listPerm, src.listHits = segs[:0], rows[:0], keys[:0], perm[:0], hits[:0]
}

// vdbeMachines holds every released machine, whatever program it ran.
var vdbeMachines sync.Pool
