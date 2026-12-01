package jit

// The generate_series cursor ops (VSerOpen and the rest, vm.go). Each reads
// the cursor array into R10; cb is the cursor's offset in it.

func (e *vmEmit) serOpen(pc int, in VInsn) {
	a, L := e.a, e.lay
	cb := int32(in.A * VCursorSize)
	a.MovRegMemD(R10, RDI, POffCur)
	a.CmpMemDImm8(R10, cb+VCursorOffRew, 0)
	e.jccStub(CondE, pc)
	// Every input an INTEGER or a NULL before anything changes.
	for _, r := range in.More {
		if r < 0 {
			continue
		}
		ok := e.vmLabel()
		a.CmpMemDByte(RSI, e.d(r, L.OffTyp), L.TypInt)
		a.JccL(CondE, ok)
		a.CmpMemDByte(RSI, e.d(r, L.OffTyp), L.TypNull)
		e.jccStub(CondNE, pc)
		a.Bind(ok)
	}
	a.XorRegReg(R9, R9) // SNull
	for k, r := range in.More {
		if r < 0 {
			continue
		}
		null, done := e.vmLabel(), e.vmLabel()
		a.CmpMemDByte(RSI, e.d(r, L.OffTyp), L.TypInt)
		a.JccL(CondNE, null)
		a.MovRegMemD(RDX, RSI, e.d(r, L.OffI))
		a.MovMemDReg(R10, cb+VCursorOffSArg+int32(8*k), RDX)
		a.JmpL(done)
		a.Bind(null)
		a.MovRegImm64(RDX, 1<<k)
		a.OrRegReg(R9, RDX)
		a.Bind(done)
	}
	a.MovMemDReg(R10, cb+VCursorOffSNull, R9)
	a.MovMemDImm(R10, cb+VCursorOffOk, 1)
	a.MovMemDImm(R10, cb+VCursorOffPos, -1)
	a.MovMemDImm(R10, cb+VCursorOffN, 0)
	a.MovMemDImm(R10, cb+VCursorOffDirty, 1)
	a.MovMemDImm(R10, cb+VCursorOffState, 1)
}

func (e *vmEmit) serRewind(pc int, in VInsn) {
	a := e.a
	cb := int32(in.A * VCursorSize)
	empty, noEq, on, done := e.vmLabel(), e.vmLabel(), e.vmLabel(), e.vmLabel()
	a.MovRegMemD(R10, RDI, POffCur)
	a.CmpMemDImm8(R10, cb+VCursorOffOk, 0)
	e.jccStub(CondE, pc)
	a.CmpMemDImm8(R10, cb+VCursorOffRew, 0)
	e.jccStub(CondE, pc)
	// A negative step is the VDBE's; 0 reads as 1.
	a.MovRegMemD(R9, R10, cb+VCursorOffSArg+16)
	a.TestRegReg(R9, R9)
	e.jccStub(CondL, pc)
	stepOK := e.vmLabel()
	a.JccL(CondNE, stepOK)
	a.MovRegImm64(R9, 1)
	a.Bind(stepOK)
	a.CmpMemDImm8(R10, cb+VCursorOffSNull, 0)
	a.JccL(CondNE, empty)
	a.CmpMemDImm8(R10, cb+VCursorOffSNulC, 0)
	a.JccL(CondNE, empty)
	a.MovRegMemD(RCX, R10, cb+VCursorOffSArg) // start
	a.MovRegMemD(RAX, R10, cb+VCursorOffSArg+8)
	a.MovMemDReg(R10, cb+VCursorOffSIn, RCX)
	a.MovMemDReg(R10, cb+VCursorOffSIn+8, RAX)
	a.MovMemDReg(R10, cb+VCursorOffSIn+16, R9)
	a.CmpRegReg(RCX, RAX)
	a.JccL(CondG, empty) // start past stop
	a.CmpMemDImm8(R10, cb+VCursorOffSEq, 0)
	a.JccL(CondE, noEq)
	// value = X: the one value when start <= X <= stop and X is a whole
	// number of steps past start.
	a.MovRegMemD(RAX, R10, cb+VCursorOffSArg+24)
	a.CmpRegReg(RAX, RCX)
	a.JccL(CondL, empty)
	a.AluRegMemD(AluCmp, RAX, R10, cb+VCursorOffSArg+8)
	a.JccL(CondG, empty)
	a.MovMemDReg(R10, cb+VCursorOffSVal, RAX)
	a.SubRegReg(RAX, RCX)
	a.XorRegReg(RDX, RDX)
	a.DivReg(R9)
	a.TestRegReg(RDX, RDX)
	a.JccL(CondNE, empty)
	a.MovMemDImm(R10, cb+VCursorOffN, 1)
	a.JmpL(on)
	a.Bind(noEq)
	// (stop - start) / step + 1 values, unsigned, which must fit an int64.
	a.SubRegReg(RAX, RCX)
	a.XorRegReg(RDX, RDX)
	a.DivReg(R9)
	a.IncReg(RAX)
	a.TestRegReg(RAX, RAX)
	e.jccStub(CondLE, pc)
	a.MovMemDReg(R10, cb+VCursorOffN, RAX)
	a.MovMemDReg(R10, cb+VCursorOffSVal, RCX)
	a.Bind(on)
	a.MovMemDImm(R10, cb+VCursorOffState, 3)
	a.MovMemDReg(R10, cb+VCursorOffSBy, R9)
	a.MovMemDImm(R10, cb+VCursorOffPos, 0)
	a.MovMemDImm(R10, cb+VCursorOffLast, 0)
	a.MovMemDImm(R10, cb+VCursorOffDirty, 1)
	a.IncMemD(R10, cb+VCursorOffSteps)
	a.JmpL(done)
	a.Bind(empty)
	a.MovMemDImm(R10, cb+VCursorOffState, 3)
	a.MovMemDImm(R10, cb+VCursorOffN, 0)
	a.MovMemDImm(R10, cb+VCursorOffPos, 0)
	a.MovMemDImm(R10, cb+VCursorOffDirty, 1)
	e.jmpBlock(pc, in.T)
	a.Bind(done)
}

func (e *vmEmit) serNext(pc int, in VInsn) {
	a := e.a
	cb := int32(in.A * VCursorSize)
	off := e.vmLabel()
	a.MovRegMemD(R10, RDI, POffCur)
	a.CmpMemDImm8(R10, cb+VCursorOffOk, 0)
	e.jccStub(CondE, pc)
	a.MovRegMemD(RDX, R10, cb+VCursorOffPos)
	a.IncReg(RDX)
	a.MovMemDReg(R10, cb+VCursorOffPos, RDX)
	a.MovMemDImm(R10, cb+VCursorOffDirty, 1)
	a.AluRegMemD(AluCmp, RDX, R10, cb+VCursorOffN)
	a.JccL(CondGE, off)
	a.MovMemDReg(R10, cb+VCursorOffLast, RDX)
	a.IncMemD(R10, cb+VCursorOffSteps)
	a.MovRegMemD(RAX, R10, cb+VCursorOffSVal)
	a.AluRegMemD(AluAdd, RAX, R10, cb+VCursorOffSBy)
	a.MovMemDReg(R10, cb+VCursorOffSVal, RAX)
	e.jmpBlock(pc, in.T)
	a.Bind(off)
}

func (e *vmEmit) serCol(pc int, in VInsn) {
	a := e.a
	cb := int32(in.A * VCursorSize)
	e.destNoS(pc, in.C)
	a.MovRegMemD(R10, RDI, POffCur)
	a.CmpMemDImm8(R10, cb+VCursorOffOk, 0)
	e.jccStub(CondE, pc)
	a.MovRegMemD(R9, R10, cb+VCursorOffPos)
	a.AluRegMemD(AluCmp, R9, R10, cb+VCursorOffN)
	e.jccStub(condAboveEq, pc) // unsigned: before the first value is huge
	at := int32(VCursorOffSVal)
	if in.B > 0 {
		at = VCursorOffSIn + int32(8*(in.B-1))
	}
	m := e.dest(pc, in.C, RAX)
	a.MovRegMemD(m, R10, cb+at)
	e.storeInt(pc, in, in.C, m)
}

func (e *vmEmit) serClose(pc int, in VInsn) {
	a := e.a
	cb := int32(in.A * VCursorSize)
	a.MovRegMemD(R10, RDI, POffCur)
	a.CmpMemDImm8(R10, cb+VCursorOffRew, 0)
	e.jccStub(CondE, pc)
	a.MovMemDImm(R10, cb+VCursorOffOk, 0)
	a.MovMemDImm(R10, cb+VCursorOffDirty, 1)
	a.MovMemDImm(R10, cb+VCursorOffState, 2)
}

func (e *vmEmit) serBound(pc int, in VInsn) {
	a, L := e.a, e.lay
	e.destNoS(pc, in.C)
	a.CmpMemDByte(RSI, e.d(in.A, L.OffTyp), L.TypInt)
	e.jccStub(CondNE, pc)
	a.CmpMemDByte(RSI, e.d(in.B, L.OffTyp), L.TypInt)
	e.jccStub(CondNE, pc)
	a.MovRegMemD(RDX, RSI, e.d(in.B, L.OffI))
	a.CmpRegImm32(RDX, 4)
	e.jccStub(condAbove, pc) // unsigned: no operator past GE
	m := e.dest(pc, in.C, RAX)
	a.MovRegMemD(m, RSI, e.d(in.A, L.OffI))
	lt, done := e.vmLabel(), e.vmLabel()
	a.CmpRegImm32(RDX, 3)
	a.JccL(CondE, lt)
	a.CmpRegImm32(RDX, 1)
	a.JccL(CondNE, done)
	a.AddRegImm8(m, 1)
	e.jccStub(condOverflow, pc)
	a.JmpL(done)
	a.Bind(lt)
	a.AddRegImm8(m, -1)
	e.jccStub(condOverflow, pc)
	a.Bind(done)
	e.storeInt(pc, in, in.C, m)
}
