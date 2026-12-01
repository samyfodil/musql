//go:build wasm

package jit

import (
	"fmt"
	"math"
	"slices"
)

const (
	opReturn    byte = 0x0F
	opBrTable   byte = 0x0E
	opI32Load8U byte = 0x2D
	opI32Ne     byte = 0x47
	opI64GtU    byte = 0x56
	opI32Eq     byte = 0x46
	opI64LeU    byte = 0x58
	opI64GeU    byte = 0x5A
	opI64Shl    byte = 0x86
	opI64ShrS   byte = 0x87
	opI64LeS    byte = 0x57
	opIf        byte = 0x04
	opElse      byte = 0x05

	opI32LtS        byte = 0x48
	opI32LeU        byte = 0x4D
	opI32GeS        byte = 0x4E
	opI64ExtendI32S byte = 0xAC
	opI64Load32S    byte = 0x34
	opI64Load32U    byte = 0x35
	opI32ShrU       byte = 0x76
)

// MaxVMWasmBytes bounds the module EmitVM produces on wasm. The JS API caps
// a function body at 7,654,321 bytes, and every pc is also a block and a
// br_table entry, which engines spend memory on (v86 measured deep br_tables
// as the cost that matters). A larger program declines and the VDBE runs it.
const MaxVMWasmBytes = 6 << 20

// EmitVM compiles a whole VDBE program to one wasm function, under the
// contract vm.go states.
//
// Layout: a dispatch loop around one block per pc, nested so that block k
// ends right where pc k's code starts, and a br_table on pc picks the block.
// Code then falls from each pc into the next. A forward jump is a br out of
// the blocks in between, so straight-line and forward-branching code never
// goes back through the table; a backward jump or an OP_Return sets pc,
// spends fuel and re-enters the dispatch. An exit stores the pc to resume at
// and returns.
//
// bound and cache are as on amd64 (vm_amd64.go's emitVM). On wasm the cache is
// what the emitter knows (vmKnow): the engine running the module keeps values
// in machine registers itself, so a guard or a full write known to be
// redundant is what there is to skip.
// mapVM is emitVM mapped (Map).
func mapVM(prog []VInsn, nReg int, lay ValueLayout, bound, entry []bool, cache bool) (*Code, error) {
	code, err := emitVM(prog, nReg, lay, bound, entry, cache)
	if err != nil {
		return nil, err
	}
	return Map(code)
}

func emitVM(prog []VInsn, nReg int, lay ValueLayout, bound, entry []bool, cache bool) ([]byte, error) {
	// No entry stubs here: an entry starts a run, like a jump target. So a
	// fused pair whose second pc is an entry is unfused again -- the store of
	// the comparison made, the test its own instruction -- which is what an
	// entry there needs and costs the run nothing it could keep anyway.
	if entry != nil && slices.ContainsFunc(prog, func(in VInsn) bool { return in.Op == VFused }) {
		prog = slices.Clone(prog)
		for pc := 1; pc < len(prog); pc++ {
			if !vmFusedEntry(prog, entry, pc) {
				continue
			}
			f := prog[pc-1]
			op := VCmpSet
			if f.Op == VNotBr {
				op = VNot
			}
			prog[pc-1] = VInsn{Op: op, A: f.A, B: f.B, C: f.C, Cond: f.Cond}
			prog[pc] = VFusedTest(prog[pc])
		}
	}
	if bound != nil && entry != nil {
		b := append([]bool(nil), bound...)
		for pc := range min(len(entry), len(b)) {
			b[pc] = b[pc] || entry[pc]
		}
		bound = b
	}
	if lay.OffTyp != 0 || lay.OffI != 8 || lay.OffF != 16 || lay.Size != lay.OffS+24 {
		return nil, fmt.Errorf("jit: unexpected Value layout %+v", lay)
	}
	n := len(prog)
	if int64(nReg)*int64(lay.Size) > 1<<30 {
		return nil, fmt.Errorf("jit: %d registers", nReg)
	}
	e := &vmEmitWasm{w: &Wasm{}, lay: lay, n: n, prog: prog, bound: bound, cache: cache && bound != nil, know: newVMKnow(),
		zeroS: knowSet{}}
	w := e.w
	e.regs, e.pc, e.fuel = w.Local(wI32), w.Local(wI32), w.Local(wI64)
	e.t1, e.t2, e.t3, e.ovf = w.Local(wI64), w.Local(wI64), w.Local(wI64), w.Local(wI64)
	e.wb, e.rb = w.Local(wI32), w.Local(wI32)
	// The write-barrier flag, read once: it cannot change before this call
	// returns (wb.go).
	w.I32(int32(wbFlagAddr))
	w.op(opI32Load8U)
	w.memarg(0, 0)
	w.Set(e.wb)
	if slices.ContainsFunc(prog, func(in VInsn) bool { return in.Op == VInSet }) {
		e.keyp, e.keyq = w.Local(wI32), w.Local(wI32)
	}
	if slices.ContainsFunc(prog, func(in VInsn) bool {
		return in.Op == VSubstr || in.Op == VTextCmpJump || in.Op == VTextCmpSet || in.Op == VInText || in.Op == VLike ||
			(in.Op == VFAdd || in.Op == VFSub || in.Op == VFMul || in.Op == VFDiv) && in.Imm&VFText != 0
	}) {
		e.txa, e.txb = w.Local(wI32), w.Local(wI32)
	}
	for _, in := range prog {
		switch in.Op {
		case VColumn, VNext, VRewind, VRowid, VOpen, VClose, VSeekRowid, VSeekIdx, VSeekRewind, VNullRow, VSortSeek, VSortEmpty,
			VSerOpen, VSerRewind, VSerNext, VSerCol, VSerClose:
			e.curs, e.rowp, e.valp = w.Local(wI32), w.Local(wI32), w.Local(wI32)
			w.LoadPtr(POffCur)
			w.Set(e.curs)
		}
		if e.curs != 0 {
			break
		}
	}

	w.LoadPtr(POffRegs)
	w.Set(e.regs)
	w.Get(0)
	w.LoadI64(POffPC)
	w.op(opI32WrapI64)
	w.Set(e.pc)
	w.I64(VMFuel)
	w.Set(e.fuel)

	w.op(opLoop, opVoid)  // dispatch
	w.op(opBlock, opVoid) // "fused": exits at the pc local
	w.op(opBlock, opVoid) // "end": falls into the exit at n
	for range n {
		w.op(opBlock, opVoid)
	}
	// br_table: pc k -> depth k (block k, innermost is 0); a VFused pc, which
	// native code never enters, -> depth n+1, the exit at that pc; anything
	// else -> depth n, the end block.
	w.Get(e.pc)
	w.op(opBrTable)
	w.body = uleb(w.body, uint64(n))
	for k := range n {
		if prog[k].Op == VFused {
			w.body = uleb(w.body, uint64(n+1))
		} else {
			w.body = uleb(w.body, uint64(k))
		}
	}
	w.body = uleb(w.body, uint64(n))
	for pc, in := range prog {
		w.op(opEnd) // block pc ends: its code follows
		if vmRunStart(prog, bound, pc) || !e.cache {
			e.know.reset()
		}
		if err := e.insn(pc, in); err != nil {
			return nil, fmt.Errorf("jit: pc %d: %w", pc, err)
		}
	}
	w.op(opEnd) // the end block
	e.exitAt(n)
	w.op(opEnd) // the fused block
	w.Get(0)
	w.Get(e.pc)
	w.op(opI64ExtendI32U)
	w.StoreI64(POffPC)
	w.op(opReturn)
	w.op(opEnd) // dispatch loop
	if len(w.body) > MaxVMWasmBytes {
		return nil, fmt.Errorf("jit: program too large for wasm (%d instructions, %d bytes)", n, len(w.body))
	}
	return w.Module(), nil
}

type vmEmitWasm struct {
	w                *Wasm
	lay              ValueLayout
	n                int
	regs, pc         uint32
	fuel, t1, t2, t3 uint32
	ovf              uint32
	curs, rowp, valp uint32 // the cursor table, a row's header, its first Value (when the program has cursor ops)
	keyp, keyq       uint32 // VInSet's search: the candidate key and the halfway one
	txa, txb         uint32 // the TEXT arms' byte addresses
	txc, txd, txe    uint32 // and the LIKE, IN and numeric-text arms' (textLocals)
	sk1, sk2, skf    uint32 // the segment and seek arms' scratch (segLocals)
	skm              uint32
	f0, f1, fr       uint32 // the REAL arms' scratch (vm_real_wasm.go's flocals)
	fc, fp           uint32 // and a TEXT operand's (ftext)
	cur              int    // the pc whose code is being emitted
	extra            int    // if-blocks opened inside it

	prog  []VInsn
	bound []bool
	cache bool
	know  *vmKnow
	// wb is the write-barrier flag the prologue read; rb a row buffer's
	// address (VResultRow). zeroS is vmEmit.zeroS.
	wb, rb uint32
	zeroS  knowSet
}

// Within pc's code the enclosing blocks are those of pc+1 .. n-1, then the
// end block, the fused block, then the dispatch loop.
// Every if opened inside it adds one more.
func (e *vmEmitWasm) depthToBlock(t int) uint32 { return uint32(t - e.cur - 1 + e.extra) }
func (e *vmEmitWasm) depthDispatch() uint32     { return uint32(e.n - e.cur + 1 + e.extra) }

func (e *vmEmitWasm) addr(r, f int) uint32 { return uint32(r*e.lay.Size + f) }

func (e *vmEmitWasm) loadI64(r, f int) { e.w.Get(e.regs); e.w.LoadI64(e.addr(r, f)) }

func (e *vmEmitWasm) loadTyp(r int) {
	e.w.Get(e.regs)
	e.w.op(opI32Load8U)
	e.w.memarg(0, e.addr(r, e.lay.OffTyp))
}

// exitAt stores pc as the place the VDBE resumes and returns.
func (e *vmEmitWasm) exitAt(pc int) {
	e.w.Get(0)
	e.w.I64(int64(pc))
	e.w.StoreI64(POffPC)
	e.w.op(opReturn)
}

// exitIf exits at pc when the i32 on the stack is non-zero.
func (e *vmEmitWasm) exitIf(pc int) {
	e.w.op(opIf, opVoid)
	e.exitAt(pc)
	e.w.op(opEnd)
}

// A guard pushes an i32 that is non-zero when pc must exit; guards ORs them
// so an instruction has one exit however many guards it has, which keeps
// the function inside the engines' size limit for longer programs.
type guard func(e *vmEmitWasm)

// notInt fails unless r[reg] is an INTEGER.
func notInt(reg int) guard {
	return func(e *vmEmitWasm) {
		e.loadTyp(reg)
		e.w.I32(int32(e.lay.TypInt))
		e.w.op(opI32Ne)
	}
}

// hasS fails unless r[reg] holds no string or blob.
func hasS(reg int) guard {
	return func(e *vmEmitWasm) {
		e.loadI64(reg, e.lay.OffS)
		e.w.op(opI64Eqz)
		e.w.op(opI32Eqz)
	}
}

func (e *vmEmitWasm) guards(pc int, gs ...guard) {
	k := 0
	for _, g := range gs {
		if g == nil {
			continue
		}
		g(e)
		if k > 0 {
			e.w.op(opI32Or)
		}
		k++
	}
	if k > 0 {
		e.exitIf(pc)
	}
}

// isInt and noS are notInt and hasS, or nil when what they check is known
// (and from here on, it is).
func (e *vmEmitWasm) isInt(reg int) guard {
	if e.know.isInt.has(reg) {
		return nil
	}
	e.know.isInt.add(reg)
	return notInt(reg)
}

// nullCmp is vm_amd64.go's: a comparison that answers a NULL operand.
func (e *vmEmitWasm) nullCmp(pc int, in VInsn) {
	w, L := e.w, e.lay
	store := in.Op != VCmpJump && !in.Dead
	knownA, knownB := e.know.isInt.has(in.A), e.know.isInt.has(in.B)
	if store {
		e.guards(pc, e.dstNoS(in, in.C))
	}
	zs := e.zeroS.has(in.C)
	nulls := e.nullOperand(in)
	if nulls {
		if store {
			for _, f := range []struct {
				off int
				v   int64
			}{{0, int64(L.TypNull)}, {L.OffI, 0}, {L.OffF, 0}} {
				w.Get(e.regs)
				w.I64(f.v)
				w.StoreI64(e.addr(in.C, f.off))
			}
			e.clearS(in.C)
			if zs {
				e.zeroS.add(in.C)
			}
		}
		if in.Op == VCmpJump && in.Imm == 2 || in.Op == VCmpBr && in.Imm&VCmpNullJumps != 0 {
			e.jump(in.T)
		}
		w.op(opElse)
	}
	reals := e.realOperand(in)
	if reals {
		e.realCmp(pc, in, zs)
		w.op(opElse)
	}
	e.guards(pc, e.isInt(in.B), e.isInt(in.A))
	e.loadI64(in.B, L.OffI)
	e.loadI64(in.A, L.OffI)
	w.op(scalarCmp(in.Cond))
	if in.Op == VCmpJump {
		e.jumpIf(in.T)
	} else {
		w.op(opI64ExtendI32U)
		w.Set(e.t1)
		e.storeInt(in, in.C, e.t1)
		if in.Op == VCmpBr {
			w.Get(e.t1)
			w.op(opI64Eqz)
			if in.Imm&1 != 0 {
				w.op(opI32Eqz) // jump when 1
			}
			e.jumpIf(in.T)
		}
	}
	if reals {
		e.closeIf()
	}
	if nulls {
		e.closeIf()
	}
	if !knownA {
		e.know.isInt.del(in.A)
	}
	if !knownB {
		e.know.isInt.del(in.B)
	}
	if store {
		e.know.wroteAny(in.C, true)
	}
}

// realOperand is nullOperand's for a REAL operand, which realCmp answers.
func (e *vmEmitWasm) realOperand(in VInsn) bool {
	k := 0
	for _, r := range []int{in.A, in.B} {
		if e.know.isInt.has(r) {
			continue
		}
		e.loadTyp(r)
		e.w.I32(int32(e.lay.TypFloat))
		e.w.op(opI32Eq)
		if k > 0 {
			e.w.op(opI32Or)
		}
		k++
	}
	if k == 0 {
		return false
	}
	e.openIf()
	return true
}

// realCmp is vm_amd64.go's: nullCmp's path for a REAL operand. It writes the
// result in full rather than through storeInt, whose notes the INTEGER path
// after it must not see.
func (e *vmEmitWasm) realCmp(pc int, in VInsn, zs bool) {
	w, L := e.w, e.lay
	f0, f1 := e.flocals()
	e.fcmpLoad(pc, in.B, f0)
	e.fcmpLoad(pc, in.A, f1)
	e.exitNaN(pc, f0)
	e.exitNaN(pc, f1)
	w.Get(f0)
	w.Get(f1)
	w.op(fcmpOp(in.Cond))
	if in.Op == VCmpJump {
		e.jumpIf(in.T)
		return
	}
	w.op(opI64ExtendI32U)
	w.Set(e.t1)
	if !in.Dead {
		w.Get(e.regs)
		w.I64(int64(L.TypInt))
		w.StoreI64(e.addr(in.C, 0))
		w.Get(e.regs)
		w.Get(e.t1)
		w.StoreI64(e.addr(in.C, L.OffI))
		w.Get(e.regs)
		w.I64(0)
		w.StoreI64(e.addr(in.C, L.OffF))
		e.clearS(in.C)
		if zs {
			e.zeroS.add(in.C)
		}
	}
	if in.Op == VCmpBr {
		w.Get(e.t1)
		w.op(opI64Eqz)
		if in.Imm&1 != 0 {
			w.op(opI32Eqz) // jump when 1
		}
		e.jumpIf(in.T)
	}
}

// nullOperand opens an if on either operand of a comparison that answers a
// NULL natively (Imm) being NULL, reporting whether it did: an operand known
// to be an INTEGER is not.
func (e *vmEmitWasm) nullOperand(in VInsn) bool {
	if in.Imm == 0 {
		return false
	}
	k := 0
	for _, r := range []int{in.A, in.B} {
		if e.know.isInt.has(r) {
			continue
		}
		e.loadTyp(r)
		e.w.I32(int32(e.lay.TypNull))
		e.w.op(opI32Eq)
		if k > 0 {
			e.w.op(opI32Or)
		}
		k++
	}
	if k == 0 {
		return false
	}
	e.openIf()
	return true
}

func (e *vmEmitWasm) noS(reg int) guard {
	if e.know.noS.has(reg) {
		return nil
	}
	e.know.noS.add(reg)
	return hasS(reg)
}

// dstNoS readies an instruction's destination to be overwritten (vm_amd64.go's
// destNoS): it fails when r[reg] holds a string or blob and the write barrier
// is on, and with it off the store clears the pointer. nil when its store is
// Dead or r[reg] is known to hold no pointer.
func (e *vmEmitWasm) dstNoS(in VInsn, reg int) guard {
	if in.Dead || e.know.noS.has(reg) || e.zeroS.has(reg) {
		return nil
	}
	e.zeroS.add(reg)
	return func(e *vmEmitWasm) {
		hasS(reg)(e)
		e.w.Get(e.wb)
		e.w.op(opI32And)
	}
}

// clearS clears r[reg]'s string or blob when dstNoS said the store must.
func (e *vmEmitWasm) clearS(reg int) {
	if !e.zeroS.has(reg) {
		return
	}
	e.zeroS.del(reg)
	// Only when there is a pointer (vm_amd64.go's clearS).
	e.loadI64(reg, e.lay.OffS)
	e.w.op(opI64Eqz)
	e.w.op(opI32Eqz)
	e.openIf()
	for k := range 3 {
		e.w.Get(e.regs)
		e.w.I64(0)
		e.w.StoreI64(e.addr(reg, e.lay.OffS+8*k))
	}
	e.closeIf()
}

// pointerWords copies a Value word by word (copy(f) for each word f), given
// on the stack the OR of the source's and the destination's string pointers:
// when it is non-zero, it exits at pc with the write barrier on, and copies
// the S words with it off; the other three words either way.
func (e *vmEmitWasm) pointerWords(pc int, copy func(f int)) {
	w, L := e.w, e.lay
	w.op(opI64Eqz)
	w.op(opI32Eqz)
	e.openIf()
	w.Get(e.wb)
	e.exitIf(pc)
	for _, f := range []int{L.OffS, L.OffS + 8, L.OffS + 16} {
		copy(f)
	}
	e.closeIf()
	for _, f := range []int{0, L.OffI, L.OffF} {
		copy(f)
	}
}

// forgetReg records that r[reg] changed other than by storeInt.
func (e *vmEmitWasm) forgetReg(reg int) {
	e.know.isInt.del(reg)
	e.know.canon.del(reg)
	e.know.noS.del(reg)
	e.know.isFloat.del(reg)
}

// storeInt is writeInt for in's destination: nothing for a Dead store, only
// the I word over an integer native code wrote.
func (e *vmEmitWasm) storeInt(in VInsn, reg int, src uint32) {
	if in.Dead {
		e.forgetReg(reg)
		return
	}
	if e.know.canon.has(reg) {
		e.w.Get(e.regs)
		e.w.Get(src)
		e.w.StoreI64(e.addr(reg, e.lay.OffI))
	} else {
		e.writeInt(reg, src)
	}
	e.know.wroteInt(reg)
}

// writeInt makes r[reg] the INTEGER on top of the stack (in local src).
func (e *vmEmitWasm) writeInt(reg int, src uint32) {
	w := e.w
	w.Get(e.regs)
	w.I64(int64(e.lay.TypInt)) // the type as the whole first word
	w.StoreI64(e.addr(reg, 0))
	w.Get(e.regs)
	w.Get(src)
	w.StoreI64(e.addr(reg, e.lay.OffI))
	w.Get(e.regs)
	w.I64(0)
	w.StoreI64(e.addr(reg, e.lay.OffF))
	e.clearS(reg)
}

// jump goes to target unconditionally: a br for a forward block, the
// dispatch with fuel spent for a backward one, an exit past either end.
func (e *vmEmitWasm) jump(target int) {
	w := e.w
	switch {
	case target < 0 || target >= e.n:
		e.exitAt(target)
	case target > e.cur:
		w.Br(e.depthToBlock(target))
	default:
		e.reenter(func() { w.I32(int32(target)) }, target)
	}
}

// reenter sets pc from push, spends one unit of fuel and dispatches; out of
// fuel it exits at that pc instead. exitPC is the pc when it is a constant,
// or -1 to read it from the pc local.
func (e *vmEmitWasm) reenter(push func(), exitPC int) {
	w := e.w
	push()
	w.Set(e.pc)
	w.Get(e.fuel)
	w.I64(1)
	w.op(opI64Sub)
	w.Set(e.fuel)
	w.Get(e.fuel)
	w.op(opI64Eqz)
	w.op(opIf, opVoid)
	if exitPC >= 0 {
		e.exitAt(exitPC)
	} else {
		w.Get(0)
		w.Get(e.pc)
		w.op(opI64ExtendI32U)
		w.StoreI64(POffPC)
		w.op(opReturn)
	}
	w.op(opEnd)
	w.Br(e.depthDispatch())
}

// jumpIf jumps to target when the i32 on the stack is non-zero.
func (e *vmEmitWasm) jumpIf(target int) {
	if target > e.cur && target < e.n {
		e.w.BrIf(e.depthToBlock(target))
		return
	}
	e.openIf()
	e.jump(target)
	e.closeIf()
}

func (e *vmEmitWasm) openIf()  { e.w.op(opIf, opVoid); e.extra++ }
func (e *vmEmitWasm) closeIf() { e.w.op(opEnd); e.extra-- }

func (e *vmEmitWasm) insn(pc int, in VInsn) error {
	e.know.wrote(in, pc)
	w, L := e.w, e.lay
	e.cur, e.extra = pc, 0
	clear(e.zeroS)
	switch in.Op {
	case VExit:
		e.exitAt(pc)
	case VFused:
		// The instruction before is this one too.
	case VGoto:
		e.jump(in.T)
	case VInt:
		if in.Dead {
			e.forgetReg(in.A)
			break
		}
		e.guards(pc, e.dstNoS(in, in.A))
		w.I64(in.Imm)
		w.Set(e.t1)
		e.storeInt(in, in.A, e.t1)
	case VCopy:
		if in.Dead {
			e.forgetReg(in.B)
			break
		}
		if in.Imm != 0 && !e.know.noS.has(in.A) {
			e.copyAny(pc, in)
			break
		}
		e.guards(pc, e.noS(in.A), e.dstNoS(in, in.B))
		if e.know.canon.has(in.A) && in.A != in.B {
			e.loadI64(in.A, L.OffI)
			w.Set(e.t1)
			e.storeInt(VInsn{}, in.B, e.t1)
			break
		}
		for _, f := range []int{0, L.OffI, L.OffF} {
			w.Get(e.regs)
			e.loadI64(in.A, f)
			w.StoreI64(e.addr(in.B, f))
		}
		e.clearS(in.B)
		if in.A != in.B {
			isInt, isFloat := e.know.isInt.has(in.A), e.know.isFloat.has(in.A)
			e.know.wroteAny(in.B, true)
			if isInt {
				e.know.isInt.add(in.B)
			}
			if isFloat {
				e.know.isFloat.add(in.B)
			}
		}
	case VAdd, VSub, VMul, VAnd, VOr:
		e.guards(pc, e.isInt(in.B), e.isInt(in.A), e.dstNoS(in, in.C))
		e.loadI64(in.B, L.OffI)
		w.Set(e.t1)
		e.loadI64(in.A, L.OffI)
		w.Set(e.t2)
		switch in.Op {
		case VAnd, VOr:
			w.Get(e.t1)
			w.Get(e.t2)
			if in.Op == VAnd {
				w.op(opI64And)
			} else {
				w.op(opI64Or)
			}
			w.Set(e.t1)
		default:
			// Overflow exits before anything is written, so the VDBE runs
			// this pc again with its own (promoting) arithmetic.
			op := map[VOp]POp{VAdd: POpAdd, VSub: POpSub, VMul: POpMul}[in.Op]
			w.I64(0)
			w.Set(e.ovf)
			emitCheckedArith(w, op, e.t1, e.t2, e.t3, e.ovf)
			w.Get(e.ovf)
			w.op(opI64Eqz)
			w.op(opI32Eqz)
			e.exitIf(pc)
			w.Get(e.t3)
			w.Set(e.t1)
		}
		e.storeInt(in, in.C, e.t1)
	case VShl, VShr:
		e.guards(pc, e.isInt(in.B), e.isInt(in.A), e.dstNoS(in, in.C))
		e.loadI64(in.A, L.OffI)
		w.Set(e.t2)
		w.Get(e.t2)
		w.I64(63)
		w.op(opI64GtU) // unsigned: a negative amount is huge
		e.exitIf(pc)
		e.loadI64(in.B, L.OffI)
		w.Get(e.t2)
		if in.Op == VShl {
			w.op(opI64Shl)
		} else {
			w.op(opI64ShrS)
		}
		w.Set(e.t1)
		e.storeInt(in, in.C, e.t1)
	case VDiv, VRem:
		e.guards(pc, e.isInt(in.B), e.isInt(in.A), e.dstNoS(in, in.C))
		e.loadI64(in.A, L.OffI)
		w.Set(e.t2)
		// A divisor of 0 (NULL) or -1 (the one overflow, and a trap) is the
		// VDBE's.
		w.Get(e.t2)
		w.op(opI64Eqz)
		w.Get(e.t2)
		w.I64(-1)
		w.op(opI64Eq)
		w.op(opI32Or)
		e.exitIf(pc)
		e.loadI64(in.B, L.OffI)
		w.Get(e.t2)
		if in.Op == VDiv {
			w.op(opI64DivS)
		} else {
			w.op(opI64RemS)
		}
		w.Set(e.t1)
		e.storeInt(in, in.C, e.t1)
	case VCmpJump:
		if in.Imm != 0 {
			e.nullCmp(pc, in)
			break
		}
		e.guards(pc, e.isInt(in.B), e.isInt(in.A))
		e.loadI64(in.B, L.OffI)
		e.loadI64(in.A, L.OffI)
		w.op(scalarCmp(in.Cond))
		e.jumpIf(in.T)
	case VCmpSet, VCmpBr:
		if in.Op == VCmpSet && in.Imm != 0 || in.Op == VCmpBr && in.Imm&VCmpNull != 0 {
			e.nullCmp(pc, in)
			break
		}
		e.guards(pc, e.isInt(in.B), e.isInt(in.A), e.dstNoS(in, in.C))
		e.loadI64(in.B, L.OffI)
		e.loadI64(in.A, L.OffI)
		w.op(scalarCmp(in.Cond))
		w.op(opI64ExtendI32U)
		w.Set(e.t1)
		e.storeInt(in, in.C, e.t1)
		if in.Op == VCmpBr {
			w.Get(e.t1)
			w.op(opI64Eqz)
			if in.Imm&1 != 0 {
				w.op(opI32Eqz) // jump when 1
			}
			e.jumpIf(in.T)
		}
	case VNot, VNotBr:
		e.guards(pc, e.isInt(in.A), e.dstNoS(in, in.C))
		e.loadI64(in.A, L.OffI)
		w.op(opI64Eqz)
		w.op(opI64ExtendI32U)
		w.Set(e.t1)
		e.storeInt(in, in.C, e.t1)
		if in.Op == VNotBr {
			w.Get(e.t1)
			w.op(opI64Eqz)
			if in.Imm != 0 {
				w.op(opI32Eqz)
			}
			e.jumpIf(in.T)
		}
	case VNullJump:
		if e.know.isInt.has(in.A) {
			// An INTEGER is not NULL.
			if in.Imm == 0 {
				e.jump(in.T)
			}
			break
		}
		e.loadTyp(in.A)
		w.I32(int32(L.TypNull))
		if in.Imm != 0 {
			w.op(opI32Eq)
		} else {
			w.op(opI32Ne)
		}
		e.jumpIf(in.T)
	case VNull:
		if in.Dead {
			e.forgetReg(in.C)
			break
		}
		e.guards(pc, e.dstNoS(in, in.C))
		for _, f := range []int{0, L.OffI, L.OffF} {
			w.Get(e.regs)
			w.I64(0)
			w.StoreI64(e.addr(in.C, f))
		}
		e.clearS(in.C)
		e.know.wroteAny(in.C, true)
	case VNeg:
		e.guards(pc, e.isInt(in.A), e.dstNoS(in, in.C))
		e.loadI64(in.A, L.OffI)
		w.Set(e.t2)
		w.Get(e.t2)
		w.I64(math.MinInt64)
		w.op(opI64Eq)
		e.exitIf(pc) // -MinInt64 is the VDBE's
		w.I64(0)
		w.Get(e.t2)
		w.op(opI64Sub)
		w.Set(e.t1)
		e.storeInt(in, in.C, e.t1)
	case VIf:
		if e.know.isInt.has(in.A) {
			e.loadI64(in.A, L.OffI)
			w.op(opI64Eqz)
			if in.Imm != 0 {
				w.op(opI32Eqz) // jump when non-zero
			}
			e.jumpIf(in.T)
			break
		}
		// An INTEGER jumps on its truth; a NULL jumps when C says so; anything
		// else is the VDBE's.
		e.loadTyp(in.A)
		w.I32(int32(L.TypInt))
		w.op(opI32Ne)
		e.openIf() // not an integer
		e.loadTyp(in.A)
		w.I32(int32(L.TypNull))
		w.op(opI32Ne)
		e.exitIf(pc)
		if in.C != 0 {
			e.jump(in.T)
		}
		w.op(opElse)
		e.loadI64(in.A, L.OffI)
		w.op(opI64Eqz)
		if in.Imm != 0 {
			w.op(opI32Eqz) // jump when non-zero
		}
		e.jumpIf(in.T)
		e.closeIf()
	case VGosub:
		e.guards(pc, e.dstNoS(VInsn{}, in.A))
		w.I64(int64(pc))
		w.Set(e.t1)
		e.writeInt(in.A, e.t1)
		e.jump(in.T)
	case VReturn:
		e.guards(pc, e.isInt(in.A))
		e.loadI64(in.A, L.OffI)
		w.Set(e.t1)
		w.Get(e.t1)
		w.I64(int64(e.n - 1))
		w.op(opI64GtU) // r < 0 or r >= n: the VDBE's error
		e.exitIf(pc)
		e.reenter(func() {
			w.Get(e.t1)
			w.op(opI32WrapI64)
			w.I32(1)
			w.op(opI32Add)
		}, -1)
	case VSerOpen:
		e.serOpen(pc, in)
	case VSerRewind:
		e.serRewind(pc, in)
	case VSerNext:
		e.serNext(pc, in)
	case VSerBound:
		if in.Dead {
			e.forgetReg(in.C)
			break
		}
		e.serBound(pc, in)
	case VSerCol:
		if in.Dead {
			e.forgetReg(in.C)
			break
		}
		e.serCol(pc, in)
	case VSerClose:
		e.serClose(pc, in)
	case VColumn:
		// See vm_amd64.go's VColumn: the same steps.
		if in.Imm == 1 {
			e.segColumn(pc, in)
			break
		}
		e.cursorChecks(pc, in)
		e.rowColumn(pc, in)
		e.know.wroteAny(in.C, false)
	case VSeekRowid:
		e.seekRowid(pc, in)
	case VSeekIdx:
		e.seekIdx(pc, in)
	case VSeekRewind:
		e.seekRewind(pc, in)
	case VNullRow:
		e.nullRow(pc, in)
	case VSortSeek:
		e.sortSeek(pc, in)
	case VSortEmpty:
		e.cursorField(in.A, VCursorOffSort)
		w.op(opI64Eqz)
		e.exitIf(pc)
		e.cursorField(in.A, VCursorOffSort)
		w.op(opI32WrapI64)
		w.LoadI64(VSortOffN)
		w.op(opI64Eqz)
		e.jumpIf(in.T)
	case VReal, VFAdd, VFSub, VFMul, VFDiv, VFCmpJump, VFCmpSet, VFCmpBr, VMath:
		return e.realInsn(pc, in)
	case VSubstr:
		e.substr(pc, in)
	case VTextCmpJump, VTextCmpSet:
		if textCmpIsInt(in, e.know.isInt.has(in.A), e.know.isInt.has(in.B)) {
			return e.insn(pc, vmIntCmp(in))
		}
		e.textCmp(pc, in)
	case VInSet:
		e.inSet(pc, in)
	case VInText:
		e.inText(pc, in)
	case VText:
		e.text(pc, in)
	case VCastConst:
		e.loadTyp(in.A)
		w.I32(int32(L.TypText))
		w.op(opI32Ne)
		e.loadI64(in.A, L.OffS)
		w.I64(in.Imm)
		w.op(opI64Ne)
		w.op(opI32Or)
		e.loadI64(in.A, L.OffS+8)
		w.I64(int64(in.B))
		w.op(opI64Ne)
		w.op(opI32Or)
		e.exitIf(pc)
		return e.insn(pc, castConstValue(in))
	case VLike:
		e.like(pc, in)
	case VInSub:
		e.inSub(pc, in)
	case VResultRow:
		e.resultRow(pc, in)
	case VIntGuard:
		e.guards(pc, e.isInt(in.A))
	case VGuardCopy:
		e.guards(pc, e.isInt(in.C))
		return e.insn(pc, VInsn{Op: VCopy, A: in.A, B: in.B, Imm: 1})
	case VRowid:
		e.segRowid(pc, in)
	case VOpen, VClose:
		cb := uint32(in.A * VCursorSize)
		w.Get(e.curs)
		w.LoadI64(cb + VCursorOffReop)
		w.op(opI64Eqz)
		e.exitIf(pc)
		set := func(off uint32, v int64) {
			w.Get(e.curs)
			w.I64(v)
			w.StoreI64(cb + off)
		}
		if in.Op == VOpen {
			// A seek cursor (Reopen 4 or 5): the rows its last seek's run
			// served are counted, and the open marked native (5).
			e.cursorField(in.A, VCursorOffReop)
			w.I64(VReopenSeek)
			w.op(opI64GeS)
			w.op(opIf, opVoid)
			e.seekIdxServed(in.A)
			set(VCursorOffReop, VReopenSeekOpened)
			w.op(opEnd)
			w.Get(e.curs)
			w.Get(e.curs)
			w.LoadI64(cb + VCursorOffN)
			w.StoreI64(cb + VCursorOffPos)
			set(VCursorOffLast, -1)
			set(VCursorOffOk, 1)
			set(VCursorOffState, 1)
		} else {
			set(VCursorOffOk, 0)
		}
		set(VCursorOffDirty, 1)
	case VRewind:
		cb := uint32(in.A * VCursorSize)
		w.Get(e.curs)
		w.LoadI64(cb + VCursorOffOk)
		w.op(opI64Eqz)
		e.exitIf(pc)
		w.Get(e.curs)
		w.LoadI64(cb + VCursorOffRew)
		w.op(opI64Eqz)
		e.exitIf(pc)
		w.Get(e.curs)
		w.I64(0)
		w.StoreI64(cb + VCursorOffPos)
		w.Get(e.curs)
		w.I64(1)
		w.StoreI64(cb + VCursorOffDirty)
		w.Get(e.curs)
		w.LoadI64(cb + VCursorOffN)
		w.op(opI64Eqz)
		e.openIf() // no rows
		e.jump(in.T)
		w.op(opElse)
		w.Get(e.curs)
		w.I64(0)
		w.StoreI64(cb + VCursorOffLast)
		e.incSteps(in.A)
		e.closeIf()
	case VNext:
		cb := uint32(in.A * VCursorSize)
		w.Get(e.curs)
		w.LoadI64(cb + VCursorOffOk)
		w.op(opI64Eqz)
		e.exitIf(pc)
		w.Get(e.curs)
		w.LoadI64(cb + VCursorOffAdv)
		w.op(opI64Eqz)
		e.exitIf(pc)
		w.Get(e.curs)
		w.LoadI64(cb + VCursorOffPos)
		w.I64(1)
		w.op(opI64Add)
		w.Set(e.t1)
		// Off the end of the rows handed over: one with more past them (Adv 2)
		// exits for the VDBE's OP_Next to fetch them; any other falls through.
		w.Get(e.t1)
		w.Get(e.curs)
		w.LoadI64(cb + VCursorOffN)
		w.op(opI64GeU)
		w.Get(e.curs)
		w.LoadI64(cb + VCursorOffAdv)
		w.I64(2)
		w.op(opI64Eq)
		w.op(opI32And)
		e.exitIf(pc)
		w.Get(e.curs)
		w.Get(e.t1)
		w.StoreI64(cb + VCursorOffPos)
		w.Get(e.curs)
		w.I64(1)
		w.StoreI64(cb + VCursorOffDirty)
		w.Get(e.t1)
		w.Get(e.curs)
		w.LoadI64(cb + VCursorOffN)
		w.op(opI64GeU)
		w.op(opI32Eqz) // still on a row
		e.openIf()
		w.Get(e.curs)
		w.Get(e.t1)
		w.StoreI64(cb + VCursorOffLast)
		e.incSteps(in.A)
		e.jump(in.T)
		e.closeIf()
	default:
		return fmt.Errorf("unknown VM op %d", in.Op)
	}
	return nil
}

// copyAny is vm_amd64.go's: VCopy of any Value, its pointer shared.
func (e *vmEmitWasm) copyAny(pc int, in VInsn) {
	w, L := e.w, e.lay
	if in.A == in.B {
		return // a copy onto itself changes nothing
	}
	e.loadI64(in.A, L.OffS)
	if !e.know.noS.has(in.B) {
		e.loadI64(in.B, L.OffS)
		w.op(opI64Or)
	}
	e.pointerWords(pc, func(f int) {
		w.Get(e.regs)
		e.loadI64(in.A, f)
		w.StoreI64(e.addr(in.B, f))
	})
	isInt := e.know.isInt.has(in.A)
	e.know.wroteAny(in.B, false)
	if isInt {
		e.know.isInt.add(in.B)
	}
}

// vmWasmRowMax bounds the registers a VResultRow copies, unrolled, on wasm; a
// wider row exits to the VDBE.
const vmWasmRowMax = 32

// resultRow is vm_amd64.go's: the row handed over or gathered.
func (e *vmEmitWasm) resultRow(pc int, in VInsn) {
	w, L := e.w, e.lay
	if in.B > vmWasmRowMax {
		e.exitAt(pc)
		return
	}
	w.Get(e.wb)
	e.exitIf(pc)
	w.Get(0)
	w.LoadI64(POffRowsBuf)
	w.op(opI64Eqz)
	e.openIf()
	// One row, handed over.
	w.Get(0)
	w.LoadI64(POffRowCap)
	w.I64(int64(in.B))
	w.op(opI64LtS)
	e.exitIf(pc)
	if in.B > 0 {
		w.Get(0)
		w.LoadI64(POffRowBuf)
		w.op(opI32WrapI64)
		w.Set(e.rb)
		e.copyRow(in)
	}
	w.Get(0)
	w.I64(int64(in.B + 1))
	w.StoreI64(POffYield)
	w.Get(0)
	w.I64(int64(pc + 1))
	w.StoreI64(POffPC)
	w.op(opReturn)
	e.closeIf()

	// Rows gathered; an empty row is the VDBE's.
	if in.B == 0 {
		e.exitAt(pc)
		return
	}
	w.Get(0)
	w.LoadI64(POffYield)
	w.Set(e.t1)
	w.Get(0)
	w.LoadI64(POffRowUsed)
	w.Set(e.t2)
	w.Get(e.t1)
	w.Get(0)
	w.LoadI64(POffRowsCap)
	w.op(opI64LtS)
	w.op(opI32Eqz) // no header left
	w.Get(0)
	w.LoadI64(POffRowCap)
	w.Get(e.t2)
	w.op(opI64Sub)
	w.I64(int64(in.B))
	w.op(opI64LtS) // too few Values left
	w.op(opI32Or)
	e.exitIf(pc)
	// The header at RowsBuf + Yield*24: {the row, B, B}.
	w.Get(0)
	w.LoadI64(POffRowsBuf)
	w.Get(e.t1)
	w.I64(sliceHeaderSize)
	w.op(opI64Mul)
	w.op(opI64Add)
	w.op(opI32WrapI64)
	w.Set(e.rb)
	w.Get(e.rb)
	w.Get(0)
	w.LoadI64(POffRowBuf)
	w.Get(e.t2)
	w.I64(int64(L.Size))
	w.op(opI64Mul)
	w.op(opI64Add)
	w.StoreI64(0)
	for _, off := range []uint32{8, 16} {
		w.Get(e.rb)
		w.I64(int64(in.B))
		w.StoreI64(off)
	}
	w.Get(0)
	w.Get(e.t1)
	w.I64(1)
	w.op(opI64Add)
	w.StoreI64(POffYield)
	w.Get(0)
	w.Get(e.t2)
	w.I64(int64(in.B))
	w.op(opI64Add)
	w.StoreI64(POffRowUsed)
	// The row itself.
	w.Get(0)
	w.LoadI64(POffRowBuf)
	w.Get(e.t2)
	w.I64(int64(L.Size))
	w.op(opI64Mul)
	w.op(opI64Add)
	w.op(opI32WrapI64)
	w.Set(e.rb)
	e.copyRow(in)
	// Falls into the next pc's code, which starts a run.
}

// copyRow copies the B registers from A, unrolled, to the address in rb.
func (e *vmEmitWasm) copyRow(in VInsn) {
	w, L := e.w, e.lay
	for k := 0; k < in.B*L.Size; k += 8 {
		if in.Skip&(1<<uint(k/L.Size)) != 0 {
			continue // a register the row leaves out
		}
		w.Get(e.rb)
		w.Get(e.regs)
		w.LoadI64(e.addr(in.A, k))
		w.StoreI64(uint32(k))
	}
}

// inSet is VInSet, as vm_amd64.go's: t1 keys left from the one whose I word
// keyp addresses, t2 half of them, keyq the key there.
func (e *vmEmitWasm) inSet(pc int, in VInsn) {
	w, L := e.w, e.lay
	flag := int(in.Imm)
	e.guards(pc, e.isInt(flag), e.isInt(in.A), e.dstNoS(in, in.C))
	e.loadI64(flag, L.OffI)
	w.Set(e.t1)
	w.Get(e.t1)
	w.I64(0)
	w.op(opI64LtS)
	e.exitIf(pc)
	w.Get(e.regs)
	w.I32(int32(e.addr(in.B, L.OffI)))
	w.op(opI32Add)
	w.Set(e.keyp)
	w.op(opBlock, opVoid, opLoop, opVoid)
	w.Get(e.t1)
	w.I64(1)
	w.op(opI64LeS)
	w.BrIf(1)
	w.Get(e.t1)
	w.I64(1)
	w.op(opI64ShrS)
	w.Set(e.t2)
	w.Get(e.t1)
	w.Get(e.t2)
	w.op(opI64Sub)
	w.Set(e.t1)
	w.Get(e.keyp)
	w.Get(e.t2)
	w.op(opI32WrapI64)
	w.I32(int32(L.Size))
	w.op(opI32Mul)
	w.op(opI32Add)
	w.Set(e.keyq)
	// keyp = that key when it is not above x
	w.Get(e.keyq)
	w.Get(e.keyp)
	w.Get(e.keyq)
	w.LoadI64(0)
	e.loadI64(in.A, L.OffI)
	w.op(opI64LeS)
	w.op(opSelect)
	w.Set(e.keyp)
	w.Br(0)
	w.op(opEnd, opEnd)
	w.I64(0)
	w.Set(e.t3)
	w.Get(e.t1)
	w.op(opI64Eqz)
	w.op(opI32Eqz)
	e.openIf()
	w.Get(e.keyp)
	w.LoadI64(0)
	e.loadI64(in.A, L.OffI)
	w.op(opI64Eq)
	w.op(opI64ExtendI32U)
	w.Set(e.t3)
	e.closeIf()
	e.storeInt(in, in.C, e.t3)
}
