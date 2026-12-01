//go:build wasm

package jit

import "math"

const (
	opI64DivU byte = 0x80
	opI64RemU byte = 0x82
)

// The generate_series cursor ops on wasm: vm_series_amd64.go's.

func (e *vmEmitWasm) serReady(pc int, a int, off uint32) {
	e.cursorField(a, off)
	e.w.op(opI64Eqz)
	e.exitIf(pc)
}

func (e *vmEmitWasm) serOpen(pc int, in VInsn) {
	w, L := e.w, e.lay
	e.serReady(pc, in.A, VCursorOffRew)
	// Every input an INTEGER or a NULL before anything changes.
	var gs []guard
	for _, r := range in.More {
		if r < 0 {
			continue
		}
		gs = append(gs, func(e *vmEmitWasm) {
			e.loadTyp(r)
			w.I32(int32(L.TypInt))
			w.op(opI32Ne)
			e.loadTyp(r)
			w.I32(int32(L.TypNull))
			w.op(opI32Ne)
			w.op(opI32And)
		})
	}
	e.guards(pc, gs...)
	e.setCursorImm(in.A, VCursorOffSNull, 0)
	for k, r := range in.More {
		if r < 0 {
			continue
		}
		e.loadTyp(r)
		w.I32(int32(L.TypInt))
		w.op(opI32Eq)
		w.op(opIf, opVoid)
		e.setCursorField(in.A, VCursorOffSArg+uint32(8*k), func() { e.loadI64(r, L.OffI) })
		w.op(opElse)
		e.setCursorField(in.A, VCursorOffSNull, func() {
			e.cursorField(in.A, VCursorOffSNull)
			w.I64(1 << k)
			w.op(opI64Or)
		})
		w.op(opEnd)
	}
	e.setCursorImm(in.A, VCursorOffOk, 1)
	e.setCursorImm(in.A, VCursorOffPos, -1)
	e.setCursorImm(in.A, VCursorOffN, 0)
	e.setCursorImm(in.A, VCursorOffDirty, 1)
	e.setCursorImm(in.A, VCursorOffState, 1)
}

// serRewind: t1 start, t2 stop, t3 step, ovf the number of values.
func (e *vmEmitWasm) serRewind(pc int, in VInsn) {
	w := e.w
	start, stop, step, n := e.t1, e.t2, e.t3, e.ovf
	x := func() { e.cursorField(in.A, VCursorOffSArg+24) }
	e.serReady(pc, in.A, VCursorOffOk)
	e.serReady(pc, in.A, VCursorOffRew)
	// A negative step is the VDBE's; 0 reads as 1.
	e.cursorField(in.A, VCursorOffSArg+16)
	w.Set(step)
	w.Get(step)
	w.I64(0)
	w.op(opI64LtS)
	e.exitIf(pc)
	w.Get(step)
	w.op(opI64Eqz)
	w.op(opIf, opVoid)
	w.I64(1)
	w.Set(step)
	w.op(opEnd)
	w.I64(0)
	w.Set(n)
	e.cursorField(in.A, VCursorOffSNull)
	e.cursorField(in.A, VCursorOffSNulC)
	w.op(opI64Or)
	w.op(opI64Eqz)
	w.op(opIf, opVoid) // no NULL input
	e.cursorField(in.A, VCursorOffSArg)
	w.Set(start)
	e.cursorField(in.A, VCursorOffSArg+8)
	w.Set(stop)
	e.setCursorField(in.A, VCursorOffSIn, func() { w.Get(start) })
	e.setCursorField(in.A, VCursorOffSIn+8, func() { w.Get(stop) })
	e.setCursorField(in.A, VCursorOffSIn+16, func() { w.Get(step) })
	w.Get(start)
	w.Get(stop)
	w.op(opI64LeS)
	w.op(opIf, opVoid) // start not past stop
	e.cursorField(in.A, VCursorOffSEq)
	w.op(opI64Eqz)
	w.op(opIf, opVoid)
	// (stop - start) / step + 1 values, unsigned, which must fit an int64.
	w.Get(stop)
	w.Get(start)
	w.op(opI64Sub)
	w.Get(step)
	w.op(opI64DivU)
	w.I64(1)
	w.op(opI64Add)
	w.Set(n)
	w.Get(n)
	w.I64(0)
	w.op(opI64LeS)
	e.exitIf(pc)
	e.setCursorField(in.A, VCursorOffSVal, func() { w.Get(start) })
	w.op(opElse)
	// value = X: the one value when start <= X <= stop and X is a whole
	// number of steps past start.
	x()
	w.Get(start)
	w.op(opI64GeS)
	x()
	w.Get(stop)
	w.op(opI64LeS)
	w.op(opI32And)
	w.op(opIf, opVoid)
	x()
	w.Get(start)
	w.op(opI64Sub)
	w.Get(step)
	w.op(opI64RemU)
	w.op(opI64Eqz)
	w.op(opIf, opVoid)
	w.I64(1)
	w.Set(n)
	e.setCursorField(in.A, VCursorOffSVal, x)
	w.op(opEnd)
	w.op(opEnd)
	w.op(opEnd)
	w.op(opEnd)
	w.op(opEnd)
	e.setCursorImm(in.A, VCursorOffState, 3)
	e.setCursorImm(in.A, VCursorOffPos, 0)
	e.setCursorImm(in.A, VCursorOffDirty, 1)
	e.setCursorField(in.A, VCursorOffN, func() { w.Get(n) })
	w.Get(n)
	w.op(opI64Eqz)
	e.openIf()
	e.jump(in.T)
	w.op(opElse)
	e.setCursorField(in.A, VCursorOffSBy, func() { w.Get(step) })
	e.setCursorImm(in.A, VCursorOffLast, 0)
	e.incSteps(in.A)
	e.closeIf()
}

func (e *vmEmitWasm) serNext(pc int, in VInsn) {
	w := e.w
	e.serReady(pc, in.A, VCursorOffOk)
	e.cursorField(in.A, VCursorOffPos)
	w.I64(1)
	w.op(opI64Add)
	w.Set(e.t1)
	e.setCursorField(in.A, VCursorOffPos, func() { w.Get(e.t1) })
	e.setCursorImm(in.A, VCursorOffDirty, 1)
	w.Get(e.t1)
	e.cursorField(in.A, VCursorOffN)
	w.op(opI64LtS)
	e.openIf()
	e.setCursorField(in.A, VCursorOffLast, func() { w.Get(e.t1) })
	e.incSteps(in.A)
	e.setCursorField(in.A, VCursorOffSVal, func() {
		e.cursorField(in.A, VCursorOffSVal)
		e.cursorField(in.A, VCursorOffSBy)
		w.op(opI64Add)
	})
	e.jump(in.T)
	e.closeIf()
}

func (e *vmEmitWasm) serCol(pc int, in VInsn) {
	w := e.w
	e.guards(pc, e.dstNoS(in, in.C))
	e.serReady(pc, in.A, VCursorOffOk)
	e.cursorField(in.A, VCursorOffPos)
	e.cursorField(in.A, VCursorOffN)
	w.op(opI64GeU) // unsigned: before the first value is huge
	e.exitIf(pc)
	at := uint32(VCursorOffSVal)
	if in.B > 0 {
		at = VCursorOffSIn + uint32(8*(in.B-1))
	}
	e.cursorField(in.A, at)
	w.Set(e.t1)
	e.storeInt(in, in.C, e.t1)
}

func (e *vmEmitWasm) serClose(pc int, in VInsn) {
	e.serReady(pc, in.A, VCursorOffRew)
	e.setCursorImm(in.A, VCursorOffOk, 0)
	e.setCursorImm(in.A, VCursorOffDirty, 1)
	e.setCursorImm(in.A, VCursorOffState, 2)
}

func (e *vmEmitWasm) serBound(pc int, in VInsn) {
	w, L := e.w, e.lay
	is := func(r int, v int64) {
		e.loadI64(r, L.OffI)
		w.I64(v)
		w.op(opI64Eq)
	}
	e.guards(pc, e.dstNoS(in, in.C), notInt(in.A), notInt(in.B), func(e *vmEmitWasm) {
		e.loadI64(in.B, L.OffI)
		w.I64(4)
		w.op(opI64GtU) // unsigned: no operator past GE
	}, func(e *vmEmitWasm) {
		is(in.B, 1)
		is(in.A, math.MaxInt64)
		w.op(opI32And)
		is(in.B, 3)
		is(in.A, math.MinInt64)
		w.op(opI32And)
		w.op(opI32Or)
	})
	e.loadI64(in.A, L.OffI)
	is(in.B, 1)
	w.op(opI64ExtendI32U)
	w.op(opI64Add)
	is(in.B, 3)
	w.op(opI64ExtendI32U)
	w.op(opI64Sub)
	w.Set(e.t1)
	e.storeInt(in, in.C, e.t1)
}
