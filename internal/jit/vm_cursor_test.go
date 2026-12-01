//go:build ((amd64 || arm64) && (unix || windows)) || js

package jit

import (
	"runtime"
	"runtime/debug"
	"testing"
	"unsafe"
)

// noGC holds the collector off for the rest of t, after one collection: the
// write barrier is then off, deterministically, and native code takes its
// fast path for every pointer store.
func noGC(t *testing.T) {
	t.Helper()
	old := debug.SetGCPercent(-1)
	runtime.GC()
	t.Cleanup(func() { debug.SetGCPercent(old) })
}

// tvalue is a Value as the engine lays it out (48 bytes: the type and subtype
// in the first word, then I, F and the S slice header).
type tvalue struct {
	Typ uint8
	Sub uint8
	_   [6]byte
	I   int64
	F   float64
	S   []byte
}

const (
	tvNull = 0
	tvInt  = 1
	tvReal = 2
	tvText = 3
)

func TestVCursorLayout(t *testing.T) {
	var c VCursor
	for _, f := range []struct {
		name      string
		got, want uintptr
	}{
		{"size", unsafe.Sizeof(c), VCursorSize},
		{"Rows", unsafe.Offsetof(c.Rows), VCursorOffRows},
		{"N", unsafe.Offsetof(c.N), VCursorOffN},
		{"Pos", unsafe.Offsetof(c.Pos), VCursorOffPos},
		{"Last", unsafe.Offsetof(c.Last), VCursorOffLast},
		{"Ok", unsafe.Offsetof(c.Ok), VCursorOffOk},
		{"Dirty", unsafe.Offsetof(c.Dirty), VCursorOffDirty},
		{"Rewind", unsafe.Offsetof(c.Rewind), VCursorOffRew},
		{"Adv", unsafe.Offsetof(c.Adv), VCursorOffAdv},
		{"Mask", unsafe.Offsetof(c.Mask), VCursorOffMask},
		{"Rowids", unsafe.Offsetof(c.Rowids), VCursorOffRids},
		{"Reopen", unsafe.Offsetof(c.Reopen), VCursorOffReop},
		{"State", unsafe.Offsetof(c.State), VCursorOffState},
		{"Seg", unsafe.Offsetof(c.Seg), VCursorOffSeg},
		{"Tab", unsafe.Offsetof(c.Tab), VCursorOffTab},
		{"Key", unsafe.Offsetof(c.Key), VCursorOffKey},
		{"Served", unsafe.Offsetof(c.Served), VCursorOffSrvd},
		{"Sel", unsafe.Offsetof(c.Sel), VCursorOffSel},
		{"Idx", unsafe.Offsetof(c.Idx), VCursorOffIdx},
		{"Segs", unsafe.Offsetof(c.Segs), VCursorOffSegs},
		{"Sort", unsafe.Offsetof(c.Sort), VCursorOffSort},
		{"SortLo", unsafe.Offsetof(c.SortLo), VCursorOffSLo},
		{"Steps", unsafe.Offsetof(c.Steps), VCursorOffSteps},
		{"SVal", unsafe.Offsetof(c.SVal), VCursorOffSVal},
		{"SBy", unsafe.Offsetof(c.SBy), VCursorOffSBy},
		{"SArg", unsafe.Offsetof(c.SArg), VCursorOffSArg},
		{"SIn", unsafe.Offsetof(c.SIn), VCursorOffSIn},
		{"SEq", unsafe.Offsetof(c.SEq), VCursorOffSEq},
		{"SNullC", unsafe.Offsetof(c.SNullC), VCursorOffSNulC},
		{"SNull", unsafe.Offsetof(c.SNull), VCursorOffSNull},
	} {
		if f.got != f.want {
			t.Errorf("VCursor %s is %d, generated code uses %d", f.name, f.got, f.want)
		}
	}
	var sg VSeg
	var sc VSegCol
	if unsafe.Offsetof(sg.Cols) != VSegOffCols || unsafe.Offsetof(sg.First) != VSegOffFirst || unsafe.Offsetof(sg.Dense) != VSegOffDense ||
		unsafe.Offsetof(sg.Rowids) != VSegOffRowids || unsafe.Sizeof(sc) != VSegColSize || unsafe.Offsetof(sc.Kind) != VSegColOffKind ||
		unsafe.Offsetof(sc.Block) != VSegColOffBlock || unsafe.Offsetof(sc.Nulls) != VSegColOffNulls ||
		unsafe.Offsetof(sc.Exc) != VSegColOffExc || unsafe.Offsetof(sc.Heap) != VSegColOffHeap ||
		unsafe.Offsetof(sc.Plain) != VSegColOffPlain {
		t.Fatalf("VSeg or VSegCol is laid out differently from what generated code uses")
	}
	var so VSort
	if unsafe.Offsetof(so.Ints) != VSortOffInts || unsafe.Offsetof(so.Rows) != VSortOffRows || unsafe.Offsetof(so.Ids) != VSortOffIds ||
		unsafe.Offsetof(so.N) != VSortOffN || unsafe.Offsetof(so.Key) != VSortOffKey || unsafe.Offsetof(so.KLen) != VSortOffKLen ||
		unsafe.Offsetof(so.KLo) != VSortOffKLo || unsafe.Offsetof(so.KN) != VSortOffKN || unsafe.Offsetof(so.KInt) != VSortOffKInt {
		t.Fatalf("VSort is laid out differently from what generated code uses")
	}
	var ix VIdx
	if unsafe.Offsetof(ix.Vals) != VIdxOffVals || unsafe.Offsetof(ix.NVals) != VIdxOffNVals || unsafe.Offsetof(ix.Starts) != VIdxOffStarts ||
		unsafe.Offsetof(ix.Rows) != VIdxOffRows || unsafe.Offsetof(ix.Seg) != VIdxOffSeg || unsafe.Offsetof(ix.Mask) != VIdxOffMask ||
		unsafe.Offsetof(ix.Count) != VIdxOffCount || unsafe.Offsetof(ix.Lo) != VIdxOffLo || unsafe.Offsetof(ix.Hi) != VIdxOffHi || unsafe.Offsetof(ix.Segs) != VIdxOffSegs ||
		unsafe.Offsetof(ix.Pack) != VIdxOffPack ||
		unsafe.Offsetof(ix.Filter) != VIdxOffFilter || unsafe.Offsetof(ix.FilterBlocks) != VIdxOffFBlocks || unsafe.Offsetof(ix.FilterShift) != VIdxOffFShift || unsafe.Sizeof(ix) != VIdxSize {
		t.Fatalf("VIdx is laid out differently from what generated code uses")
	}
	var v tvalue
	if unsafe.Sizeof(v) != 48 || unsafe.Offsetof(v.I) != 8 || unsafe.Offsetof(v.F) != 16 || unsafe.Offsetof(v.S) != 24 {
		t.Fatalf("the test's Value is laid out differently from the engine's")
	}
	if unsafe.Sizeof([]tvalue(nil)) != sliceHeaderSize {
		t.Fatalf("a slice header is %d bytes, generated code uses %d", unsafe.Sizeof([]tvalue(nil)), sliceHeaderSize)
	}
}

// runVMCursor runs prog over one cursor and returns where native code stopped.
func runVMCursor(t *testing.T, prog []VInsn, regs []tvalue, rows [][]tvalue, cur *VCursor, pc int) int {
	t.Helper()
	return runVMCursorArgs(t, prog, regs, rows, cur, &ProgArgs{PC: int64(pc)})
}

// runVMCursorArgs is runVMCursor with the rest of args as the caller set them.
func runVMCursorArgs(t *testing.T, prog []VInsn, regs []tvalue, rows [][]tvalue, cur *VCursor, args *ProgArgs) int {
	t.Helper()
	lay := ValueLayout{Size: 48, OffTyp: 0, OffI: 8, OffF: 16, OffS: 24, TypNull: tvNull, TypInt: tvInt, TypFloat: tvReal, TypText: tvText}
	b, err := EmitVM(prog, len(regs), lay)
	if err != nil {
		t.Fatalf("EmitVM: %v", err)
	}
	code, err := Map(b)
	if err != nil {
		t.Fatalf("Map: %v", err)
	}
	defer code.Close()
	args.Regs, args.Cur = (*int64)(unsafe.Pointer(&regs[0])), cur
	code.Call2(args)
	return int(args.PC)
}

func TestVMCursorColumnAndNext(t *testing.T) {
	if !Available {
		t.Skip("no JIT on this platform")
	}
	// r0, r1 = the row's columns 0 and 1; r2 += r0 + r1 (r2 starts at 0).
	prog := []VInsn{
		{Op: VColumn, A: 0, B: 0, C: 0},
		{Op: VColumn, A: 0, B: 1, C: 1},
		{Op: VAdd, A: 0, B: 1, C: 3},
		{Op: VAdd, A: 3, B: 2, C: 2},
		{Op: VNext, A: 0, T: 0},
		{Op: VExit},
	}
	newRows := func(n int) [][]tvalue {
		rows := make([][]tvalue, n)
		for i := range rows {
			rows[i] = []tvalue{{Typ: tvInt, I: int64(i)}, {Typ: tvInt, I: 10 * int64(i)}, {Typ: tvNull}}
		}
		return rows
	}
	cursor := func(rows [][]tvalue, pos int64) *VCursor {
		return &VCursor{Rows: unsafe.Pointer(unsafe.SliceData(rows)), N: int64(len(rows)), Pos: pos, Last: -1, Ok: 1, Rewind: 1, Adv: 1, Mask: ^uint64(0)}
	}
	newRegs := func() []tvalue {
		regs := make([]tvalue, 4)
		regs[2] = tvalue{Typ: tvInt}
		return regs
	}

	t.Run("a scan to the end", func(t *testing.T) {
		rows := newRows(100)
		regs, cur := newRegs(), cursor(rows, 0)
		if pc := runVMCursor(t, prog, regs, rows, cur, 0); pc != 5 {
			t.Fatalf("stopped at %d, want 5 (off the end)", pc)
		}
		if want := int64(11 * 99 * 100 / 2); regs[2].I != want {
			t.Fatalf("sum %d, want %d", regs[2].I, want)
		}
		if cur.Pos != 100 || cur.Last != 99 || cur.Dirty != 1 {
			t.Fatalf("cursor left at pos %d last %d dirty %d, want 100, 99, 1", cur.Pos, cur.Last, cur.Dirty)
		}
	})
	t.Run("the column is copied whole", func(t *testing.T) {
		rows := [][]tvalue{{{Typ: tvReal, F: 2.5, Sub: 74}, {Typ: tvNull}}}
		regs := newRegs()
		regs[0].I = 99 // stale words of the destination are overwritten
		cur := cursor(rows, 0)
		pc := runVMCursor(t, []VInsn{{Op: VColumn, A: 0, B: 0, C: 0}, {Op: VExit}}, regs, rows, cur, 0)
		if pc != 1 || regs[0].Typ != tvReal || regs[0].F != 2.5 || regs[0].I != 0 || regs[0].Sub != 74 {
			t.Fatalf("pc %d, r0 = %+v", pc, regs[0])
		}
		if cur.Dirty != 0 {
			t.Fatalf("a read dirtied the cursor")
		}
	})
	t.Run("what exits leaves the registers alone", func(t *testing.T) {
		cases := []struct {
			name string
			rows [][]tvalue
			pos  int64
			ok   int64
			col  int
		}{
			{"a column past the row", [][]tvalue{{{Typ: tvInt}}}, 0, 1, 1},
			{"before the first row", [][]tvalue{{{Typ: tvInt}}}, -1, 1, 0},
			{"past the last row", [][]tvalue{{{Typ: tvInt}}}, 1, 1, 0},
			{"a cursor native code may not read", [][]tvalue{{{Typ: tvInt}}}, 0, 0, 0},
		}
		for _, c := range cases {
			regs := newRegs()
			regs[0] = tvalue{Typ: tvInt, I: 7}
			cur := cursor(c.rows, c.pos)
			cur.Ok = c.ok
			pc := runVMCursor(t, []VInsn{{Op: VColumn, A: 0, B: c.col, C: 0}, {Op: VExit}}, regs, c.rows, cur, 0)
			if pc != 0 || regs[0].Typ != tvInt || regs[0].I != 7 {
				t.Errorf("%s: pc %d, r0 = %+v", c.name, pc, regs[0])
			}
		}
	})
	t.Run("a column outside the mask exits", func(t *testing.T) {
		rows := newRows(2)
		regs := newRegs()
		regs[0] = tvalue{Typ: tvInt, I: 7}
		cur := cursor(rows, 0)
		cur.Mask = 1 << 1 // column 1 only
		prog := []VInsn{{Op: VColumn, A: 0, B: 0, C: 0}, {Op: VColumn, A: 0, B: 1, C: 1}, {Op: VExit}}
		if pc := runVMCursor(t, prog, regs, rows, cur, 0); pc != 0 || regs[0].I != 7 {
			t.Fatalf("column 0, outside the mask: pc %d r0 %+v", pc, regs[0])
		}
		if pc := runVMCursor(t, prog, regs, rows, cur, 1); pc != 2 || regs[1].I != 0 {
			t.Fatalf("column 1, in the mask: pc %d r1 %+v", pc, regs[1])
		}
	})
	t.Run("a batch with rows past it exits at its end", func(t *testing.T) {
		rows := newRows(10)
		regs, cur := newRegs(), cursor(rows, 3)
		cur.Adv = 2
		if pc := runVMCursor(t, prog, regs, rows, cur, 0); pc != 4 {
			t.Fatalf("stopped at %d, want 4 (the Next, for the VDBE's)", pc)
		}
		if want := int64(11 * (3 + 4 + 5 + 6 + 7 + 8 + 9)); regs[2].I != want {
			t.Fatalf("sum %d, want %d", regs[2].I, want)
		}
		if cur.Pos != 9 || cur.Last != 9 {
			t.Fatalf("cursor left at pos %d last %d, want 9, 9: on the batch's last row", cur.Pos, cur.Last)
		}
	})
	t.Run("next on a cursor native code may read but not move", func(t *testing.T) {
		rows := newRows(2)
		cur := cursor(rows, 0)
		cur.Adv = 0
		pc := runVMCursor(t, []VInsn{{Op: VNext, A: 0, T: 2}, {Op: VExit}, {Op: VExit}}, newRegs(), rows, cur, 0)
		if pc != 0 || cur.Pos != 0 || cur.Dirty != 0 {
			t.Fatalf("pc %d pos %d dirty %d, want the cursor untouched at pc 0", pc, cur.Pos, cur.Dirty)
		}
	})
	t.Run("a text value is copied with its pointer", func(t *testing.T) {
		noGC(t)
		text := []byte("abc")
		rows := [][]tvalue{{{Typ: tvText, Sub: 74, S: text}}}
		regs := newRegs()
		regs[0] = tvalue{Typ: tvInt, I: 7}
		if pc := runVMCursor(t, []VInsn{{Op: VColumn, A: 0, B: 0, C: 0}, {Op: VExit}}, regs, rows, cursor(rows, 0), 0); pc != 1 {
			t.Fatalf("pc %d", pc)
		}
		if regs[0].Typ != tvText || regs[0].Sub != 74 || regs[0].I != 0 || len(regs[0].S) != 3 || cap(regs[0].S) != cap(text) || &regs[0].S[0] != &text[0] {
			t.Fatalf("r0 = %+v", regs[0])
		}
	})
	t.Run("a destination holding a string is overwritten whole", func(t *testing.T) {
		noGC(t)
		rows := newRows(2)
		regs := newRegs()
		regs[0] = tvalue{Typ: tvText, S: []byte("x")}
		if pc := runVMCursor(t, []VInsn{{Op: VColumn, A: 0, B: 1, C: 0}, {Op: VExit}}, regs, rows, cursor(rows, 1), 0); pc != 1 {
			t.Fatalf("pc %d", pc)
		}
		if regs[0].Typ != tvInt || regs[0].I != 10 || regs[0].S != nil || cap(regs[0].S) != 0 {
			t.Fatalf("r0 = %+v", regs[0])
		}
	})
	t.Run("with the write barrier on, a pointer read or overwritten exits", func(t *testing.T) {
		defer ForceWriteBarrierOnForTest()()
		text := []byte("abc")
		for _, c := range []struct {
			name string
			dst  tvalue
			src  tvalue
		}{
			{"a text column", tvalue{Typ: tvInt, I: 7}, tvalue{Typ: tvText, S: text}},
			{"over a text register", tvalue{Typ: tvText, S: []byte("x")}, tvalue{Typ: tvInt, I: 3}},
		} {
			rows := [][]tvalue{{c.src}}
			regs := newRegs()
			regs[0] = c.dst
			pc := runVMCursor(t, []VInsn{{Op: VColumn, A: 0, B: 0, C: 0}, {Op: VExit}}, regs, rows, cursor(rows, 0), 0)
			if pc != 0 || regs[0].Typ != c.dst.Typ || regs[0].I != c.dst.I || string(regs[0].S) != string(c.dst.S) {
				t.Errorf("%s: pc %d, r0 = %+v", c.name, pc, regs[0])
			}
		}
		// Integers over integers need no barrier, and run.
		rows := newRows(3)
		regs := newRegs()
		if pc := runVMCursor(t, prog, regs, rows, cursor(rows, 0), 0); pc != 5 || regs[2].I != 33 {
			t.Fatalf("an integer scan with the barrier on: pc %d sum %d", pc, regs[2].I)
		}
	})
	t.Run("next from before the first row", func(t *testing.T) {
		rows := newRows(3)
		cur := cursor(rows, -1)
		pc := runVMCursor(t, []VInsn{{Op: VNext, A: 0, T: 2}, {Op: VExit}, {Op: VExit}}, newRegs(), rows, cur, 0)
		if pc != 2 || cur.Pos != 0 || cur.Last != 0 {
			t.Fatalf("pc %d pos %d last %d, want 2, 0, 0", pc, cur.Pos, cur.Last)
		}
	})
	t.Run("next off the end, repeatedly", func(t *testing.T) {
		rows := newRows(2)
		cur := cursor(rows, 1)
		pc := runVMCursor(t, []VInsn{{Op: VNext, A: 0, T: 2}, {Op: VExit}, {Op: VExit}}, newRegs(), rows, cur, 0)
		if pc != 1 || cur.Pos != 2 || cur.Last != -1 || cur.Dirty != 1 {
			t.Fatalf("pc %d pos %d last %d dirty %d, want 1, 2, -1, 1", pc, cur.Pos, cur.Last, cur.Dirty)
		}
		pc = runVMCursor(t, []VInsn{{Op: VNext, A: 0, T: 2}, {Op: VExit}, {Op: VExit}}, newRegs(), rows, cur, 0)
		if pc != 1 || cur.Pos != 3 {
			t.Fatalf("pc %d pos %d, want 1, 3", pc, cur.Pos)
		}
	})
	t.Run("next on a cursor native code may not advance", func(t *testing.T) {
		rows := newRows(2)
		cur := cursor(rows, 0)
		cur.Ok = 0
		pc := runVMCursor(t, []VInsn{{Op: VNext, A: 0, T: 2}, {Op: VExit}, {Op: VExit}}, newRegs(), rows, cur, 0)
		if pc != 0 || cur.Pos != 0 || cur.Dirty != 0 {
			t.Fatalf("pc %d pos %d dirty %d, want the cursor untouched at pc 0", pc, cur.Pos, cur.Dirty)
		}
	})
	t.Run("the second cursor of a table", func(t *testing.T) {
		rows := newRows(4)
		curs := []VCursor{{}, *cursor(rows, 0)}
		regs := newRegs()
		pc := runVMCursor(t, []VInsn{{Op: VColumn, A: 1, B: 1, C: 0}, {Op: VNext, A: 1, T: 0}, {Op: VExit}}, regs, rows, &curs[0], 0)
		// curs[0] is unusable and unreferenced; cursor 1 runs the scan.
		if pc != 2 || curs[1].Pos != 4 || regs[0].I != 30 {
			t.Fatalf("pc %d pos %d r0 %d, want 2, 4, 30", pc, curs[1].Pos, regs[0].I)
		}
	})
	t.Run("rewind", func(t *testing.T) {
		prog := []VInsn{{Op: VRewind, A: 0, T: 2}, {Op: VExit}, {Op: VExit}}
		rows := newRows(3)
		cur := cursor(rows, 2)
		if pc := runVMCursor(t, prog, newRegs(), rows, cur, 0); pc != 1 || cur.Pos != 0 || cur.Last != 0 || cur.Dirty != 1 {
			t.Fatalf("pc %d pos %d last %d dirty %d, want 1, 0, 0, 1", pc, cur.Pos, cur.Last, cur.Dirty)
		}
		empty := newRows(0)
		cur = cursor(empty, 5)
		cur.Rows = nil
		if pc := runVMCursor(t, prog, newRegs(), empty, cur, 0); pc != 2 || cur.Pos != 0 || cur.Last != -1 || cur.Dirty != 1 {
			t.Fatalf("empty: pc %d pos %d last %d dirty %d, want 2, 0, -1, 1", pc, cur.Pos, cur.Last, cur.Dirty)
		}
		cur = cursor(rows, 1)
		cur.Ok = 0
		if pc := runVMCursor(t, prog, newRegs(), rows, cur, 0); pc != 0 || cur.Pos != 1 || cur.Dirty != 0 {
			t.Fatalf("unusable: pc %d pos %d dirty %d, want the cursor untouched at pc 0", pc, cur.Pos, cur.Dirty)
		}
		cur = cursor(rows, 1)
		cur.Rewind = 0 // readable and advanceable, but a rewind builds rows
		if pc := runVMCursor(t, prog, newRegs(), rows, cur, 0); pc != 0 || cur.Pos != 1 || cur.Dirty != 0 {
			t.Fatalf("re-seeking: pc %d pos %d dirty %d, want the cursor untouched at pc 0", pc, cur.Pos, cur.Dirty)
		}
	})
	t.Run("open and close", func(t *testing.T) {
		// Three times over: open, sum column 0 into r2, close.
		prog := []VInsn{
			{Op: VInt, A: 3, Imm: 3},
			{Op: VOpen, A: 0},
			{Op: VRewind, A: 0, T: 6},
			{Op: VColumn, A: 0, B: 0, C: 0},
			{Op: VAdd, A: 0, B: 2, C: 2},
			{Op: VNext, A: 0, T: 3},
			{Op: VClose, A: 0},
			{Op: VInt, A: 1, Imm: 1},
			{Op: VSub, A: 1, B: 3, C: 3},
			{Op: VIf, A: 3, T: 1, Imm: 1},
			{Op: VExit},
		}
		rows := newRows(4)
		regs := newRegs()
		cur := cursor(rows, 2)
		cur.Ok, cur.Reopen = 0, 1 // closed, and reopened over rows
		if pc := runVMCursor(t, prog, regs, rows, cur, 0); pc != 10 || regs[2].I != 3*6 {
			t.Fatalf("pc %d sum %d, want 10, 18", pc, regs[2].I)
		}
		if cur.Ok != 0 || cur.State != 1 || cur.Dirty != 1 || cur.Pos != 4 || cur.Last != 3 {
			t.Fatalf("cursor ok %d state %d dirty %d pos %d last %d, want 0, 1, 1, 4, 3", cur.Ok, cur.State, cur.Dirty, cur.Pos, cur.Last)
		}
		// Stopped between the open and the rewind: open, on no row, and a
		// next falls through.
		regs, cur = newRegs(), cursor(rows, 2)
		cur.Ok, cur.Reopen = 0, 1
		if pc := runVMCursor(t, []VInsn{{Op: VOpen, A: 0}, {Op: VExit}}, regs, rows, cur, 0); pc != 1 ||
			cur.Ok != 1 || cur.State != 1 || cur.Pos != 4 || cur.Last != -1 || cur.Dirty != 1 {
			t.Fatalf("pc %d ok %d state %d pos %d last %d dirty %d, want 1, 1, 1, 4, -1, 1", pc, cur.Ok, cur.State, cur.Pos, cur.Last, cur.Dirty)
		}
		cur = cursor(rows, 2)
		cur.Ok, cur.Reopen = 0, 1
		if pc := runVMCursor(t, []VInsn{{Op: VOpen, A: 0}, {Op: VNext, A: 0, T: 3}, {Op: VExit}, {Op: VExit}}, newRegs(), rows, cur, 0); pc != 2 || cur.Last != -1 {
			t.Fatalf("next after open: pc %d last %d, want 2, -1", pc, cur.Last)
		}
		// A close alone.
		cur = cursor(rows, 2)
		cur.Reopen = 1
		if pc := runVMCursor(t, []VInsn{{Op: VClose, A: 0}, {Op: VExit}}, newRegs(), rows, cur, 0); pc != 1 || cur.Ok != 0 || cur.State != 0 || cur.Dirty != 1 {
			t.Fatalf("close: pc %d ok %d state %d dirty %d, want 1, 0, 0, 1", pc, cur.Ok, cur.State, cur.Dirty)
		}
		// A cursor the engine has not said may be reopened: both exit with it
		// untouched.
		for _, op := range []VOp{VOpen, VClose} {
			cur = cursor(rows, 2)
			if pc := runVMCursor(t, []VInsn{{Op: op, A: 0}, {Op: VExit}}, newRegs(), rows, cur, 0); pc != 0 ||
				cur.Ok != 1 || cur.State != 0 || cur.Pos != 2 || cur.Dirty != 0 {
				t.Fatalf("op %d: pc %d ok %d state %d pos %d dirty %d, want the cursor untouched at pc 0", op, pc, cur.Ok, cur.State, cur.Pos, cur.Dirty)
			}
		}
	})
}

// TestVMRowidAndIntGuard: VRowid reads the current row's rowid from the
// cursor's list and exits where the list is missing or the cursor is off its
// rows; VIntGuard goes on past an INTEGER and exits at anything else.
func TestVMRowidAndIntGuard(t *testing.T) {
	if !Available {
		t.Skip("no JIT on this platform")
	}
	rows := [][]tvalue{{{Typ: tvNull}}, {{Typ: tvNull}}, {{Typ: tvNull}}}
	rowids := []uint64{5, 9, 1 << 40}
	cursor := func(pos int64) *VCursor {
		return &VCursor{Rows: unsafe.Pointer(unsafe.SliceData(rows)), N: 3, Pos: pos, Last: -1, Ok: 1, Adv: 1, Mask: ^uint64(0),
			Rowids: unsafe.Pointer(unsafe.SliceData(rowids))}
	}
	rowid := []VInsn{{Op: VRowid, A: 0, C: 0}, {Op: VExit}}
	for pos, want := range rowids {
		regs := make([]tvalue, 2)
		regs[0] = tvalue{Typ: tvReal, F: 1.5}
		if pc := runVMCursor(t, rowid, regs, rows, cursor(int64(pos)), 0); pc != 1 || regs[0].Typ != tvInt || regs[0].I != int64(want) || regs[0].F != 0 {
			t.Errorf("row %d: pc %d, r0 = %+v, want the INTEGER %d", pos, pc, regs[0], want)
		}
	}
	for _, c := range []struct {
		name string
		cur  *VCursor
	}{
		{"no rowid list", func() *VCursor { c := cursor(0); c.Rowids = nil; return c }()},
		{"before the first row", cursor(-1)},
		{"past the last row", cursor(3)},
		{"a cursor native code may not read", func() *VCursor { c := cursor(0); c.Ok = 0; return c }()},
	} {
		regs := make([]tvalue, 2)
		regs[0] = tvalue{Typ: tvInt, I: 7}
		if pc := runVMCursor(t, rowid, regs, rows, c.cur, 0); pc != 0 || regs[0].I != 7 {
			t.Errorf("%s: pc %d, r0 = %+v, want an exit with r0 untouched", c.name, pc, regs[0])
		}
	}
	guard := []VInsn{{Op: VIntGuard, A: 0}, {Op: VInt, A: 1, Imm: 1}, {Op: VExit}}
	for _, c := range []struct {
		v      tvalue
		wantPC int
	}{
		{tvalue{Typ: tvInt, I: 3}, 2},
		{tvalue{Typ: tvNull}, 0},
		{tvalue{Typ: tvReal, F: 3}, 0},
	} {
		regs := make([]tvalue, 2)
		regs[0] = c.v
		if pc := runVMCursor(t, guard, regs, rows, cursor(0), 0); pc != c.wantPC || regs[0].Typ != c.v.Typ || regs[0].I != c.v.I || regs[0].F != c.v.F {
			t.Errorf("guard on %+v: pc %d, want %d with the register untouched", c.v, pc, c.wantPC)
		}
	}
}

// TestVMGuardCopy: VGuardCopy copies r[A] to r[B] when r[C] is an INTEGER and
// exits at its pc, r[B] untouched, when it is anything else.
func TestVMGuardCopy(t *testing.T) {
	if !Available {
		t.Skip("no JIT on this platform")
	}
	rows := [][]tvalue{{{Typ: tvNull}}}
	cur := &VCursor{Rows: unsafe.Pointer(unsafe.SliceData(rows)), N: 1, Pos: 0, Last: -1, Ok: 1, Adv: 1, Mask: ^uint64(0)}
	prog := []VInsn{{Op: VGuardCopy, A: 1, B: 0, C: 2}, {Op: VExit}}
	for _, v := range []tvalue{{Typ: tvInt, I: 42}, {Typ: tvReal, F: 2.5}, {Typ: tvNull}} {
		for _, c := range []struct {
			flag   tvalue
			wantPC int
		}{
			{tvalue{Typ: tvInt, I: 1}, 1},
			{tvalue{Typ: tvNull}, 0},
			{tvalue{Typ: tvReal, F: 1}, 0},
		} {
			old := tvalue{Typ: tvInt, I: -7}
			regs := []tvalue{old, v, c.flag}
			pc := runVMCursor(t, prog, regs, rows, cur, 0)
			want := old
			if c.wantPC == 1 {
				want = v
			}
			if pc != c.wantPC || !same(regs[0], want) {
				t.Errorf("value %+v flag %+v: pc %d r0 %+v, want pc %d r0 %+v", v, c.flag, pc, regs[0], c.wantPC, want)
			}
		}
	}
}

// TestVMSortSeek: VSortSeek puts the cursor on the run of its Sort's rows
// whose key is the INTEGER in the register -- one row, several, none before,
// between and past the keys -- which the VRewind after it walks; an empty
// run's pointers are the lists' starts, never past their end. Any other key
// and a cursor with no Sort exit untouched. VSortEmpty jumps when the Sort
// holds no row.
func TestVMSortSeek(t *testing.T) {
	if !Available {
		t.Skip("no JIT on this platform")
	}
	noGC(t)
	keys := []int64{1, 3, 3, 3, 7, 7, 9}
	ids := []uint64{11, 12, 13, 14, 15, 16, 17}
	rows := make([][]tvalue, len(keys))
	for i, k := range keys {
		rows[i] = []tvalue{{Typ: tvInt, I: k}, {Typ: tvInt, I: 1 << (4 * i)}}
	}
	sort := &VSort{Ints: unsafe.Pointer(unsafe.SliceData(keys)), Rows: unsafe.Pointer(unsafe.SliceData(rows)),
		Ids: unsafe.Pointer(unsafe.SliceData(ids)), N: int64(len(keys))}
	other := [][]tvalue{{{Typ: tvInt, I: 5}, {Typ: tvInt, I: 5}}}
	cursor := func(s *VSort) *VCursor {
		return &VCursor{Rows: unsafe.Pointer(unsafe.SliceData(other)), N: 1, Pos: 0, Last: 0, Ok: 1, Adv: 1, Rewind: 1, Mask: ^uint64(0),
			Sort: unsafe.Pointer(s), SortLo: -1}
	}
	// r2 = the sum of the run's column 1, each row a digit of its own.
	prog := []VInsn{
		{Op: VSortSeek, A: 0, B: 0},
		{Op: VRewind, A: 0, T: 6},
		{Op: VColumn, A: 0, B: 1, C: 1},
		{Op: VAdd, A: 1, B: 2, C: 2},
		{Op: VNext, A: 0, T: 2},
		{Op: VExit},
		{Op: VExit},
	}
	for _, c := range []struct {
		key    int64
		lo, n  int
		sum    int64
		wantPC int
	}{
		{0, 0, 0, 0, 6}, {1, 0, 1, 0x1, 5}, {2, 1, 0, 0, 6}, {3, 1, 3, 0x1110, 5}, {7, 4, 2, 0x110000, 5}, {8, 6, 0, 0, 6},
		{9, 6, 1, 0x1000000, 5}, {10, 7, 0, 0, 6},
	} {
		regs := []tvalue{{Typ: tvInt, I: c.key}, {Typ: tvInt}, {Typ: tvInt}}
		cur := cursor(sort)
		pc := runVMCursor(t, prog, regs, nil, cur, 0)
		// An empty run points at the lists' starts, never past their end.
		at := c.lo
		if c.n == 0 {
			at = 0
		}
		if pc != c.wantPC || cur.SortLo != int64(c.lo) || cur.N != int64(c.n) || regs[2].I != c.sum ||
			cur.Rows != unsafe.Add(sort.Rows, at*24) || cur.Rowids != unsafe.Add(sort.Ids, at*8) {
			t.Errorf("key %d: pc %d lo %d n %d sum %#x, want pc %d lo %d n %d sum %#x", c.key, pc, cur.SortLo, cur.N, regs[2].I,
				c.wantPC, c.lo, c.n, c.sum)
		}
	}
	// A TEXT constant's run, the engine's: the register holding its very
	// bytes takes it, whatever the keys are.
	konst := []byte("TN")
	textSort := *sort
	textSort.Ints, textSort.Key, textSort.KLen = nil, unsafe.Pointer(unsafe.SliceData(konst)), int64(len(konst))
	for _, c := range []struct{ lo, n, wantPC int }{{1, 3, 5}, {4, 0, 6}, {0, 7, 5}} {
		ts := textSort
		ts.KLo, ts.KN = int64(c.lo), int64(c.n)
		regs := []tvalue{{Typ: tvText, S: konst}, {Typ: tvInt}, {Typ: tvInt}}
		cur := cursor(&ts)
		pc := runVMCursor(t, prog, regs, nil, cur, 0)
		at, sum := c.lo, int64(0)
		if c.n == 0 {
			at = 0
		}
		for i := c.lo; i < c.lo+c.n; i++ {
			sum += 1 << (4 * i)
		}
		if pc != c.wantPC || cur.SortLo != int64(c.lo) || cur.N != int64(c.n) || regs[2].I != sum ||
			cur.Rows != unsafe.Add(sort.Rows, at*24) || cur.Rowids != unsafe.Add(sort.Ids, at*8) {
			t.Errorf("constant run %d+%d: pc %d lo %d n %d sum %#x, want pc %d sum %#x", c.lo, c.n, pc, cur.SortLo, cur.N, regs[2].I, c.wantPC, sum)
		}
	}
	// An INTEGER constant's run, on keys that are not all INTEGERs: the
	// register holding that INTEGER takes it.
	intSort := *sort
	intSort.Ints, intSort.KLen, intSort.KInt = nil, -1, -5
	for _, c := range []struct{ lo, n, wantPC int }{{1, 3, 5}, {4, 0, 6}, {0, 7, 5}} {
		is := intSort
		is.KLo, is.KN = int64(c.lo), int64(c.n)
		regs := []tvalue{{Typ: tvInt, I: -5}, {Typ: tvInt}, {Typ: tvInt}}
		cur := cursor(&is)
		pc := runVMCursor(t, prog, regs, nil, cur, 0)
		at, sum := c.lo, int64(0)
		if c.n == 0 {
			at = 0
		}
		for i := c.lo; i < c.lo+c.n; i++ {
			sum += 1 << (4 * i)
		}
		if pc != c.wantPC || cur.SortLo != int64(c.lo) || cur.N != int64(c.n) || regs[2].I != sum ||
			cur.Rows != unsafe.Add(sort.Rows, at*24) || cur.Rowids != unsafe.Add(sort.Ids, at*8) {
			t.Errorf("INTEGER constant run %d+%d: pc %d lo %d n %d sum %#x, want pc %d sum %#x", c.lo, c.n, pc, cur.SortLo, cur.N, regs[2].I, c.wantPC, sum)
		}
	}
	for _, c := range []struct {
		name string
		key  tvalue
		s    *VSort
	}{
		{"another INTEGER", tvalue{Typ: tvInt, I: 5}, &intSort},
		{"the INTEGER constant as a REAL", tvalue{Typ: tvReal, F: -5}, &intSort},
		{"a TEXT on an INTEGER constant", tvalue{Typ: tvText, S: konst}, &intSort},
		{"a REAL key", tvalue{Typ: tvReal, F: 3}, sort},
		{"a NULL key", tvalue{Typ: tvNull}, sort},
		{"no Sort", tvalue{Typ: tvInt, I: 3}, nil},
		{"a TEXT key and no constant", tvalue{Typ: tvText, S: konst}, sort},
		{"the constant's bytes elsewhere", tvalue{Typ: tvText, S: []byte("TN")}, &textSort},
		{"a prefix of the constant", tvalue{Typ: tvText, S: konst[:1]}, &textSort},
		{"the constant as a BLOB", tvalue{Typ: tvBlob, S: konst}, &textSort},
		{"an INTEGER key and no INTEGERs", tvalue{Typ: tvInt, I: 3}, &textSort},
	} {
		regs := []tvalue{c.key, {Typ: tvInt}, {Typ: tvInt}}
		cur := cursor(c.s)
		if pc := runVMCursor(t, prog, regs, nil, cur, 0); pc != 0 || cur.SortLo != -1 || cur.N != 1 || cur.Rows != unsafe.Pointer(unsafe.SliceData(other)) {
			t.Errorf("%s: pc %d lo %d n %d, want an exit with the cursor untouched", c.name, pc, cur.SortLo, cur.N)
		}
	}
	empty := []VInsn{{Op: VSortEmpty, A: 0, T: 2}, {Op: VExit}, {Op: VExit}}
	for _, c := range []struct {
		name   string
		s      *VSort
		wantPC int
	}{{"rows", sort, 1}, {"none", &VSort{}, 2}, {"no Sort", nil, 0}} {
		if pc := runVMCursor(t, empty, []tvalue{{}}, nil, cursor(c.s), 0); pc != c.wantPC {
			t.Errorf("VSortEmpty, %s: pc %d, want %d", c.name, pc, c.wantPC)
		}
	}
}
