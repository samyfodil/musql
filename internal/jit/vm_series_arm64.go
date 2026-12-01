//go:build arm64

package jit

import "math"

// The generate_series cursor ops on arm64: vm_series_amd64.go's. X9 holds
// the cursor array; cb is the cursor's offset in it.

func (e *vmEmitArm) serOpen(pc int, in VInsn) {
	a, L := e.a, e.lay
	cb := in.A * VCursorSize
	a.LdrImm(X9, X0, POffCur)
	e.ldrAt(X10, X9, cb+VCursorOffRew)
	a.Cbz(X10, e.stub(pc))
	for _, r := range in.More {
		if r < 0 {
			continue
		}
		ok := e.vmLabel("so")
		e.ldrb(X10, r, L.OffTyp)
		a.CmpImm(X10, uint32(L.TypInt))
		a.Bcond(CondE, ok)
		a.CmpImm(X10, uint32(L.TypNull))
		a.Bcond(CondNE, e.stub(pc))
		a.Label(ok)
	}
	a.MovImm16(X12, 0) // SNull
	for k, r := range in.More {
		if r < 0 {
			continue
		}
		null, done := e.vmLabel("sn"), e.vmLabel("sd")
		e.ldrb(X10, r, L.OffTyp)
		a.CmpImm(X10, uint32(L.TypInt))
		a.Bcond(CondNE, null)
		e.ldr(X10, r, L.OffI)
		e.strAt(X10, X9, cb+VCursorOffSArg+8*k)
		a.B(done)
		a.Label(null)
		a.MovImm16(X10, 1<<k)
		a.OrrReg(X12, X12, X10)
		a.Label(done)
	}
	e.strAt(X12, X9, cb+VCursorOffSNull)
	a.MovImm16(X12, 1)
	e.strAt(X12, X9, cb+VCursorOffOk)
	e.strAt(X12, X9, cb+VCursorOffDirty)
	e.strAt(X12, X9, cb+VCursorOffState)
	e.strAt(xzr, X9, cb+VCursorOffN)
	a.MovImm64(X10, -1)
	e.strAt(X10, X9, cb+VCursorOffPos)
}

func (e *vmEmitArm) serRewind(pc int, in VInsn) {
	a := e.a
	cb := in.A * VCursorSize
	empty, noEq, on, done, stepOK := e.vmLabel("se"), e.vmLabel("sq"), e.vmLabel("sr"), e.vmLabel("sx"), e.vmLabel("ss")
	a.LdrImm(X9, X0, POffCur)
	e.ldrAt(X10, X9, cb+VCursorOffOk)
	a.Cbz(X10, e.stub(pc))
	e.ldrAt(X10, X9, cb+VCursorOffRew)
	a.Cbz(X10, e.stub(pc))
	// A negative step is the VDBE's; 0 reads as 1.
	e.ldrAt(X5, X9, cb+VCursorOffSArg+16)
	a.CmpImm(X5, 0)
	a.Bcond(CondL, e.stub(pc))
	a.Cbnz(X5, stepOK)
	a.MovImm16(X5, 1)
	a.Label(stepOK)
	e.ldrAt(X10, X9, cb+VCursorOffSNull)
	a.Cbnz(X10, empty)
	e.ldrAt(X10, X9, cb+VCursorOffSNulC)
	a.Cbnz(X10, empty)
	e.ldrAt(X6, X9, cb+VCursorOffSArg)   // start
	e.ldrAt(X7, X9, cb+VCursorOffSArg+8) // stop
	e.strAt(X6, X9, cb+VCursorOffSIn)
	e.strAt(X7, X9, cb+VCursorOffSIn+8)
	e.strAt(X5, X9, cb+VCursorOffSIn+16)
	a.Cmp(X6, X7)
	a.Bcond(CondG, empty)
	e.ldrAt(X10, X9, cb+VCursorOffSEq)
	a.Cbz(X10, noEq)
	e.ldrAt(X8, X9, cb+VCursorOffSArg+24)
	a.Cmp(X8, X6)
	a.Bcond(CondL, empty)
	a.Cmp(X8, X7)
	a.Bcond(CondG, empty)
	e.strAt(X8, X9, cb+VCursorOffSVal)
	a.SubReg(X10, X8, X6)
	a.Udiv(X11, X10, X5)
	a.Msub(X10, X11, X5, X10)
	a.Cbnz(X10, empty)
	a.MovImm16(X10, 1)
	e.strAt(X10, X9, cb+VCursorOffN)
	a.B(on)
	a.Label(noEq)
	// (stop - start) / step + 1 values, unsigned, which must fit an int64.
	a.SubReg(X10, X7, X6)
	a.Udiv(X10, X10, X5)
	a.AddImm(X10, X10, 1)
	a.CmpImm(X10, 0)
	a.Bcond(CondLE, e.stub(pc))
	e.strAt(X10, X9, cb+VCursorOffN)
	e.strAt(X6, X9, cb+VCursorOffSVal)
	a.Label(on)
	a.MovImm16(X10, 3)
	e.strAt(X10, X9, cb+VCursorOffState)
	e.strAt(X5, X9, cb+VCursorOffSBy)
	e.strAt(xzr, X9, cb+VCursorOffPos)
	e.strAt(xzr, X9, cb+VCursorOffLast)
	a.MovImm16(X10, 1)
	e.strAt(X10, X9, cb+VCursorOffDirty)
	e.ldrAt(X10, X9, cb+VCursorOffSteps)
	a.AddImm(X10, X10, 1)
	e.strAt(X10, X9, cb+VCursorOffSteps)
	a.B(done)
	a.Label(empty)
	a.MovImm16(X10, 3)
	e.strAt(X10, X9, cb+VCursorOffState)
	e.strAt(xzr, X9, cb+VCursorOffN)
	e.strAt(xzr, X9, cb+VCursorOffPos)
	a.MovImm16(X10, 1)
	e.strAt(X10, X9, cb+VCursorOffDirty)
	e.jmpBlock(pc, in.T)
	a.Label(done)
}

func (e *vmEmitArm) serNext(pc int, in VInsn) {
	a := e.a
	cb := in.A * VCursorSize
	off := e.vmLabel("sf")
	a.LdrImm(X9, X0, POffCur)
	e.ldrAt(X10, X9, cb+VCursorOffOk)
	a.Cbz(X10, e.stub(pc))
	e.ldrAt(X10, X9, cb+VCursorOffPos)
	a.AddImm(X10, X10, 1)
	e.strAt(X10, X9, cb+VCursorOffPos)
	a.MovImm16(X11, 1)
	e.strAt(X11, X9, cb+VCursorOffDirty)
	e.ldrAt(X11, X9, cb+VCursorOffN)
	a.Cmp(X10, X11)
	a.Bcond(CondGE, off)
	e.strAt(X10, X9, cb+VCursorOffLast)
	e.ldrAt(X11, X9, cb+VCursorOffSteps)
	a.AddImm(X11, X11, 1)
	e.strAt(X11, X9, cb+VCursorOffSteps)
	e.ldrAt(X10, X9, cb+VCursorOffSVal)
	e.ldrAt(X11, X9, cb+VCursorOffSBy)
	a.AddReg(X10, X10, X11)
	e.strAt(X10, X9, cb+VCursorOffSVal)
	e.jmpBlock(pc, in.T)
	a.Label(off)
}

func (e *vmEmitArm) serCol(pc int, in VInsn) {
	a := e.a
	cb := in.A * VCursorSize
	e.destNoS(pc, in.C)
	a.LdrImm(X9, X0, POffCur)
	e.ldrAt(X10, X9, cb+VCursorOffOk)
	a.Cbz(X10, e.stub(pc))
	e.ldrAt(X10, X9, cb+VCursorOffPos)
	e.ldrAt(X11, X9, cb+VCursorOffN)
	a.Cmp(X10, X11)
	a.BcondRaw(armHS, e.stub(pc)) // unsigned: before the first value is huge
	at := VCursorOffSVal
	if in.B > 0 {
		at = VCursorOffSIn + 8*(in.B-1)
	}
	m := e.dest(pc, in.C, X5)
	e.ldrAt(m, X9, cb+at)
	e.storeInt(in, in.C, m)
}

func (e *vmEmitArm) serClose(pc int, in VInsn) {
	a := e.a
	cb := in.A * VCursorSize
	a.LdrImm(X9, X0, POffCur)
	e.ldrAt(X10, X9, cb+VCursorOffRew)
	a.Cbz(X10, e.stub(pc))
	e.strAt(xzr, X9, cb+VCursorOffOk)
	a.MovImm16(X10, 1)
	e.strAt(X10, X9, cb+VCursorOffDirty)
	a.MovImm16(X10, 2)
	e.strAt(X10, X9, cb+VCursorOffState)
}

func (e *vmEmitArm) serBound(pc int, in VInsn) {
	a, L := e.a, e.lay
	e.destNoS(pc, in.C)
	e.ldrb(X10, in.A, L.OffTyp)
	a.CmpImm(X10, uint32(L.TypInt))
	a.Bcond(CondNE, e.stub(pc))
	e.ldrb(X10, in.B, L.OffTyp)
	a.CmpImm(X10, uint32(L.TypInt))
	a.Bcond(CondNE, e.stub(pc))
	e.ldr(X6, in.B, L.OffI)
	a.CmpImm(X6, 4)
	a.BcondRaw(armHI, e.stub(pc)) // unsigned: no operator past GE
	m := e.dest(pc, in.C, X5)
	e.ldr(m, in.A, L.OffI)
	lt, done := e.vmLabel("bl"), e.vmLabel("bd")
	a.CmpImm(X6, 3)
	a.Bcond(CondE, lt)
	a.CmpImm(X6, 1)
	a.Bcond(CondNE, done)
	a.MovImm64(X10, math.MaxInt64)
	a.Cmp(m, X10)
	a.Bcond(CondE, e.stub(pc))
	a.AddImm(m, m, 1)
	a.B(done)
	a.Label(lt)
	a.SubsImm(m, m, 1)
	a.BcondRaw(armVS, e.stub(pc))
	a.Label(done)
	e.storeInt(in, in.C, m)
}
