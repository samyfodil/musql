package engine

import (
	"errors"
	"math"
	"unsafe"

	"github.com/samyfodil/musql/internal/jit"
)

// seriesJIT is a generate_series cursor native code walks itself (jit.VSerOpen
// and the rest): every open of it streams ds (seriesStreamed), and more is the
// register each of Filter's inputs -- start, stop, step and a value equal to
// -- comes from, -1 where none does.
type seriesJIT struct {
	ds   *derivedSource
	more [4]int
}

// seriesSlotBits is, per input of a seriesJIT, the idxNum bit that has
// Filter read it.
var seriesSlotBits = [4]int{seriesHasStart, seriesHasStop, seriesHasStep, seriesValueEq}

// seriesJITs is, per cursor number, the seriesJIT of a cursor every open of
// which streams one generate_series source whose inputs are each a register
// or a constant, and that nothing but opens, rewinds, advances, column and
// rowid reads and closes touch; nil when there is none.
func seriesJITs(prog *Program) []*seriesJIT {
	var out []*seriesJIT
	bad := make([]bool, prog.NCursors)
	for i := range prog.Insns {
		in := &prog.Insns[i]
		c := in.P1
		if c < 0 || c >= prog.NCursors || bad[c] {
			continue
		}
		switch in.Op {
		case OpOpenDerived:
			ds, _ := in.P4.(*derivedSource)
			sp := seriesJITOf(ds)
			if sp == nil || out != nil && out[c] != nil && out[c].ds != ds {
				bad[c] = true
				continue
			}
			if out == nil {
				out = make([]*seriesJIT, prog.NCursors)
			}
			if out[c] == nil {
				out[c] = sp
			}
		case OpOpenRead, OpOpenWrite, OpNullRow, OpRowidReadBound, OpSeekRowidHint, OpSeekRowidRangeHint, OpSeekRowidSetHint,
			OpSeekIndexHint, OpSortedSeek, OpAutoIndexOrder, OpVtabOmitOffset, OpIfEmpty, OpRightJoinMark, OpRightJoinSweepOrder,
			OpRightJoinSweepNext:
			bad[c] = true
		case OpRewind:
			bad[c] = in.P4 != nil
		case OpColumn:
			bad[c] = in.P2 < seriesColValue || in.P2 > seriesColStep
		}
	}
	found := false
	for c := range out {
		if bad[c] {
			out[c] = nil
		}
		found = found || out[c] != nil
	}
	if !found {
		return nil
	}
	return out
}

// seriesJITOf is ds's seriesJIT: every input it takes from the outer row an
// equality on start, stop, step or value, and no IN it filters once per value
// of (vtabInLoopFn); nil for any other.
func seriesJITOf(ds *derivedSource) *seriesJIT {
	if ds == nil || !seriesStreamed(ds) || ds.vtabOffset > 0 || ds.rightJoin {
		return nil
	}
	for _, conj := range ds.vtab.tvfWhere {
		if f, isLoop := conj.(FuncExpr); isLoop && f.Name == vtabInLoopFn {
			return nil
		}
	}
	sp := &seriesJIT{ds: ds, more: [4]int{-1, -1, -1, -1}}
	for _, t := range ds.vtabCorr {
		s := -1
		if t.op == VtabEQ && t.elem == 0 {
			switch t.col {
			case seriesColValue:
				s = 3
			case seriesColStart, seriesColStop, seriesColStep:
				s = t.col - 1
			}
		}
		if s < 0 || sp.more[s] >= 0 || t.reg < 0 {
			return nil
		}
		sp.more[s] = t.reg
	}
	return sp
}

// lowerSeries is in's native form on a cursor sp describes, and false for an
// instruction that is not one of its cursor's. Only a correlated source,
// whose scan the machine keeps (keptVtabStream), is opened natively.
func lowerSeries(in *Instruction, sp *seriesJIT, nReg int) (jit.VInsn, bool) {
	c := in.P1
	switch in.Op {
	case OpOpenDerived:
		if len(sp.ds.vtabCorr) == 0 {
			return jit.VInsn{Op: jit.VExit}, true
		}
		return jit.VInsn{Op: jit.VSerOpen, A: c, More: sp.more[:]}, true
	case OpRewind:
		return jit.VInsn{Op: jit.VSerRewind, A: c, T: in.P2}, true
	case OpNext:
		return jit.VInsn{Op: jit.VSerNext, A: c, T: in.P2}, true
	case OpColumn:
		if in.P3 >= 0 && in.P3 < nReg {
			return jit.VInsn{Op: jit.VSerCol, A: c, B: in.P2, C: in.P3}, true
		}
		return jit.VInsn{Op: jit.VExit}, true
	case OpRowid:
		if in.P2 >= 0 && in.P2 < nReg {
			return jit.VInsn{Op: jit.VSerCol, A: c, C: in.P2}, true
		}
		return jit.VInsn{Op: jit.VExit}, true
	case OpClose:
		return jit.VInsn{Op: jit.VSerClose, A: c}, true
	}
	return jit.VInsn{}, false
}

// keptSeries is the scan the machine keeps for ds, as it stands.
func (m *vdbe) keptSeries(ds *derivedSource) *vtabStream {
	for _, k := range m.vtKept {
		if k.ds == ds {
			return k.s
		}
	}
	return nil
}

// args sets jc's inputs from sc, the scan the cursor filters (again): the
// constants it folded, the defaults Filter takes for those it lacks, and the
// values its registers last gave, reporting false unless sc filters on the
// inputs sp names and no others, each an INTEGER or a NULL.
func (sp *seriesJIT) args(sc *vtabScan, jc *jit.VCursor) bool {
	idx := sc.idxNum
	if idx&^(seriesHasStart|seriesHasStop|seriesHasStep|seriesValueEq) != 0 || sc.omitOffset || len(sc.argv) != len(sc.argvFrom) {
		return false
	}
	k := 0
	for s, bit := range seriesSlotBits {
		if idx&bit == 0 {
			if sp.more[s] >= 0 {
				return false
			}
			continue
		}
		if k >= len(sc.argv) {
			return false
		}
		from := sc.argvFrom[k]
		if from >= 0 && (from >= len(sp.ds.vtabCorr) || sp.ds.vtabCorr[from].reg != sp.more[s]) || from < 0 && sp.more[s] >= 0 {
			return false
		}
		switch v := sc.argv[k]; {
		case v.Typ == Int:
			jc.SArg[s] = v.I
		case v.Typ == Null && from < 0:
			jc.SNullC = 1
		case v.Typ == Null:
			jc.SNull |= 1 << s
		default:
			return false
		}
		k++
	}
	if k != len(sc.argv) {
		return false
	}
	low := idx&seriesValueEq != 0
	if idx&seriesHasStart == 0 {
		jc.SArg[0] = 0
		if idx&seriesHasStep == 0 && low {
			jc.SArg[0] = math.MinInt64
		}
	}
	if idx&seriesHasStop == 0 {
		jc.SArg[1] = 0xffffffff
		if idx&seriesHasStep == 0 && low {
			jc.SArg[1] = math.MaxInt64
		}
	}
	if idx&seriesHasStep == 0 {
		jc.SArg[2] = 1
	}
	if low {
		jc.SEq = 1
	}
	return true
}

// handSeries hands series cursor c over (handCursor): ready to open, filter
// and close (Rewind 1) when its scan filters as native code can, and on its
// current value (Ok 1) when the cursor is open over that scan.
func (jx *vmJIT) handSeries(m *vdbe, c int, cur *vdbeCursor, jc *jit.VCursor) {
	jc.SVal, jc.SBy, jc.SArg, jc.SIn, jc.SEq, jc.SNullC, jc.SNull = 0, 0, [4]int64{}, [3]int64{}, 0, 0, 0
	sp := jx.series[c]
	vs := m.keptSeries(sp.ds)
	if vs == nil && len(sp.ds.vtabCorr) == 0 && cur != nil {
		vs = cur.vt
	}
	if vs == nil || vs.scan == nil {
		return
	}
	if sp.args(vs.scan, jc) {
		jc.Rewind = 1
	}
	if cur == nil || cur.closed || cur.vt != vs || cur.streamErrPending != nil || cur.rowidNull || cur.billCapped || vs.fresh {
		return
	}
	sc, ok := vs.scan.cur.(*seriesCursor)
	if !ok || sc.full || sc.count > math.MaxInt64 {
		return
	}
	jc.Pos, jc.N = -1, 0
	if cur.pos >= 0 {
		// On value k, or past the last, which advanceVtab leaves at count-1.
		switch {
		case !sc.done && uint64(cur.pos) == sc.k:
			jc.Pos = int64(sc.k)
		case sc.done && sc.count > 0 && uint64(cur.pos)+1 == sc.count:
			jc.Pos = int64(sc.count)
		default:
			return
		}
		jc.N = int64(sc.count)
	}
	jc.Ok, jc.SVal, jc.SBy, jc.SIn = 1, sc.value, sc.by, [3]int64{sc.start, sc.stop, sc.step}
}

var errSeriesSync = errors.New("engine: internal: a generate_series cursor native code opened has no scan")

// syncSeries brings series cursor c up to date with what native code did to
// it, as the VDBE's open, rewind, advances and close of it would have left it.
func (jx *vmJIT) syncSeries(m *vdbe, c int, jc *jit.VCursor) error {
	if jc.Dirty == 0 {
		return nil
	}
	if vmJITCountSyncs {
		vmJITSeriesSyncs.Add(1)
	}
	sp, cur := jx.series[c], m.cursors[c]
	switch {
	case jc.State == 2:
		if cur != nil {
			cur.close()
		}
		return nil
	case jc.State == 1 || jc.State == 3 && len(sp.ds.vtabCorr) > 0:
		// Opened, as OpOpenDerived opens a kept scan, on the inputs native
		// code read.
		vs := m.keptVtabStream(sp.ds)
		if vs == nil || vs.scan == nil {
			return errSeriesSync
		}
		k := 0
		for s, bit := range seriesSlotBits {
			if vs.scan.idxNum&bit == 0 {
				continue
			}
			if vs.scan.argvFrom[k] >= 0 {
				vs.scan.argv[k] = Value{Typ: Int, I: jc.SArg[s]}
				if jc.SNull&(1<<s) != 0 {
					vs.scan.argv[k] = Value{Typ: Null}
				}
			}
			k++
		}
		cur = m.openCursorInto(c, nil, sp.ds.tbl)
		cur.pos, cur.vt = -1, vs
		vs.unread = ^m.cursorMask(unsafe.Slice(jx.insns, jx.n), c)
		if jc.State == 1 {
			return nil
		}
	case jc.State == 0 && jc.N == 0:
		return nil
	}
	if cur == nil || cur.vt == nil || cur.vt.scan == nil {
		return errSeriesSync
	}
	sc, ok := cur.vt.scan.cur.(*seriesCursor)
	if !ok {
		return errSeriesSync
	}
	if jc.State == 3 {
		// Filtered: as OpRewind leaves it, its rows billed from here on.
		cur.billLeft = 0
		if m.billedCursor(unsafe.Slice(jx.insns, jx.n), c) {
			cur.billLeft = cur.readCap()
			cur.billCapped = cur.billLeft != math.MaxInt64
		}
		cur.rowidNull, cur.streamErrPending = false, nil
	}
	cur.vt.fresh = false
	sc.start, sc.stop, sc.step = jc.SIn[0], jc.SIn[1], jc.SIn[2]
	sc.full, sc.count, sc.by = false, uint64(jc.N), jc.SBy
	if jc.N == 0 {
		sc.k, sc.done, cur.pos = 0, true, -1
		return nil
	}
	at := min(jc.Pos, jc.N-1)
	sc.base = jc.SVal - at*jc.SBy
	sc.k, sc.value, sc.done, cur.pos = uint64(at), jc.SVal, false, int(at)
	cur.readVtabRow(sc)
	if jc.Pos >= jc.N {
		// Past the last value, on which the row stays.
		sc.k, sc.value, sc.done = uint64(jc.N), jc.SVal+jc.SBy, true
	}
	return nil
}
