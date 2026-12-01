//go:build arm64

package jit

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// vmPool is the machine registers a fused program keeps values in between
// steps (vmfuse.go). Under the ABI0 trampoline every one of them is the
// kernel's (trampoline_arm64.s); X9-X13 are the emitter's scratch, X0-X3 its
// fixed registers, and X18, X26-X28 are never touched.
var vmPool = []Reg64{X14, X15, X16, X17, X19, X20, X21, X22, X23, X24, X25}

// emitVM compiles a whole VDBE program. Layout: a prologue, one block per pc
// in order with exit stubs in islands between them, and a dispatch table.
//
// AArch64's conditional branches reach only +-1 MB, and a large program (Doom's
// is ~12 MB) puts its last blocks far beyond that from anything at either end.
// So every exit stub lives in an island within islandBytes of the branches
// that use it, the table is found through a literal beside the prologue, and a
// forward conditional jump falls back to an inverted branch over a B (+-128 MB)
// when the short form does not reach.
//
// bound and cache are as on amd64 (vm_amd64.go's emitVM).
func emitVM(prog []VInsn, nReg int, lay ValueLayout, bound, entry []bool, cache bool) ([]byte, error) {
	return emitVMWith(newArmFor(len(prog)), prog, nReg, lay, bound, entry, cache)
}

// mapVM is emitVM mapped (Map), its encoder taken from a pool and given back
// once the code is copied out: what compiling a program allocated was most of
// all the encoder's buffers.
func mapVM(prog []VInsn, nReg int, lay ValueLayout, bound, entry []bool, cache bool) (*Code, error) {
	a := armFor(len(prog))
	defer a.release()
	code, err := emitVMWith(a, prog, nReg, lay, bound, entry, cache)
	if err != nil {
		return nil, err
	}
	return Map(code)
}

// emitVMWith is emitVM encoding into arm.
func emitVMWith(arm *Arm, prog []VInsn, nReg int, lay ValueLayout, bound, entry []bool, cache bool) ([]byte, error) {
	b, err := emitVMArm(arm, prog, nReg, lay, bound, entry, cache, false)
	if err != nil && strings.Contains(err.Error(), "out of range") {
		arm.reset(len(prog))
		b, err = emitVMArm(arm, prog, nReg, lay, bound, entry, cache, true)
	}
	return b, err
}

// islandBytes bounds the code between a stub and the branches to it, well
// inside the +-1 MB a conditional branch reaches.
const islandBytes = 256 << 10

func emitVMArm(arm *Arm, prog []VInsn, nReg int, lay ValueLayout, bound, entry []bool, cache, far bool) ([]byte, error) {
	if lay.OffTyp != 0 || lay.OffI != 8 || lay.OffF != 16 || lay.Size != lay.OffS+24 {
		// writeInt stores the type as the whole first word -- type, subtype and
		// padding together -- so the type must lead it.
		return nil, fmt.Errorf("jit: unexpected Value layout %+v", lay)
	}
	n := len(prog)
	if int64(nReg)*int64(lay.Size) > 1<<30 || n > 1<<28 {
		return nil, fmt.Errorf("jit: program too large (%d instructions, %d registers)", n, nReg)
	}
	e := &vmEmitArm{a: arm, lay: lay, n: n, stubs: make(knowSet, n/64+1), far: far,
		prog: prog, bound: bound, cache: cache && bound != nil, know: newVMKnow(),
		holds: map[int]Reg64{}, pinned: knowSet{}, fusedStub: map[int]string{}, zeroS: knowSet{},
		consts: &firPool{labels: map[uint64]string{}, prefix: "i0"}}
	e.heads = vmLoopHeads(prog)
	e.steps = vmStepsOf(prog)
	a := e.a

	a.LdrImm(X1, X0, POffRegs)
	a.LdrImm(X3, X0, POffPC)
	a.MovImm64(X2, VMFuel)
	// The write-barrier flag, read once: it cannot change before this call
	// returns (wb.go).
	a.MovImm64(X9, int64(wbFlagAddr))
	a.LdrbImm(X9, X9, 0)
	a.StrImm(X9, X0, POffWB)
	a.Label("dispatch")
	a.Adr(X9, "tabrel")
	a.LdrImm(X10, X9, 0) // the table's offset from tabrel
	a.AddReg(X9, X9, X10)
	a.LdrswRegLSL2(X10, X9, X3)
	a.AddReg(X9, X9, X10)
	a.Br(X9)
	a.Label("tabrel")
	tabrel := len(a.buf)
	a.emit(0) // patched below: (table - tabrel) in bytes, 64-bit
	a.emit(0)

	islandAt := len(a.buf)
	for pc, in := range prog {
		if vmRunStart(prog, bound, pc) {
			e.forget()
			if e.cache && e.heads[pc] {
				padArm(a, loopAlign)
			}
		} else if e.cache && pc < len(entry) && entry[pc] && in.Op != VFused {
			// (An entry at a fused pair's second pc has a block of its own,
			// below; the run goes through the pair knowing what it knew.)
			e.entryPoint(pc)
		}
		a.Label(vmBlock(pc))
		clear(e.pinned)
		clear(e.zeroS)
		if in.Op == VFused && !vmFusedEntry(prog, entry, pc) {
			// Never entered; should anything dispatch here, the VDBE runs it.
			e.fusedStub[pc] = e.stub(pc)
		}
		if err := e.insn(pc, in); err != nil {
			return nil, fmt.Errorf("jit: pc %d: %w", pc, err)
		}
		if !e.cache {
			e.forget()
		}
		if (len(a.buf)-islandAt)*4 >= islandBytes {
			e.island(vmBlock(pc + 1))
			islandAt = len(a.buf)
		}
	}
	// Running off the last block is running off the program.
	a.Label("end")
	e.exitAt(n)
	e.island("")
	// An entry at a fused pair's second pc runs its test alone, then goes on
	// at the next pc as on amd64 (vm_amd64.go).
	for pc, in := range prog {
		if !vmFusedEntry(prog, entry, pc) {
			continue
		}
		e.fusedStub[pc] = "f" + strconv.Itoa(pc)
		a.Label(e.fusedStub[pc])
		e.forget()
		clear(e.pinned)
		clear(e.zeroS)
		cache := e.cache
		e.cache = false
		if err := e.insn(pc, VFusedTest(in)); err != nil {
			return nil, fmt.Errorf("jit: pc %d: %w", pc, err)
		}
		e.cache = cache
		e.forget()
		switch {
		case pc+1 >= n:
			a.B("end")
		case vmRunStart(prog, bound, pc+1):
			e.jmpBlock(pc, pc+1)
		case pc+1 < len(entry) && entry[pc+1]:
			a.B("n" + strconv.Itoa(pc+1))
		default:
			a.B(e.stub(pc + 1))
		}
		if (len(a.buf)-islandAt)*4 >= islandBytes {
			e.island("")
			islandAt = len(a.buf)
		}
	}
	for _, en := range e.entries {
		a.Label("n" + strconv.Itoa(en.pc))
		for _, r := range en.ints {
			e.guardInt(en.pc, r)
		}
		for _, r := range en.noS {
			e.guardNoS(en.pc, r)
		}
		for _, h := range en.holds {
			e.ldr(h.m, h.r, lay.OffI)
		}
		a.B(vmBlock(en.pc))
		if (len(a.buf)-islandAt)*4 >= islandBytes {
			e.island("")
			islandAt = len(a.buf)
		}
	}
	if e.segRead != "" {
		e.emitSegRead()
	}
	e.island("")

	a.Label("table")
	tab := len(a.buf)
	off := uint64(tab-tabrel) * 4
	a.buf[tabrel], a.buf[tabrel+1] = uint32(off), uint32(off>>32)
	for pc := 0; pc <= n; pc++ {
		target := a.labels["end"]
		if pc < n {
			target = a.labels[vmBlock(pc)]
			if l, ok := e.fusedStub[pc]; ok {
				target = a.labels[l]
			} else if l, ok := a.labels["n"+strconv.Itoa(pc)]; ok {
				target = l
			}
		}
		a.emit(uint32(int32((target - tab) * 4)))
	}
	return a.Code()
}

// armNop is AArch64's NOP.
const armNop uint32 = 0xD503201F

// padArm pads a's code with NOPs to a multiple of align bytes (loopAlign).
func padArm(a *Arm, align int) {
	if align <= 4 {
		return
	}
	for len(a.buf)%(align/4) != 0 {
		a.emit(armNop)
	}
}

// island emits the exit stubs requested since the last island, after a branch
// over them to next ("" when nothing falls through).
func (e *vmEmitArm) island(next string) {
	if !e.stubs.any() && !e.exitpc && len(e.cold) == 0 && len(e.consts.order) == 0 {
		return
	}
	if next != "" {
		e.a.B(next)
	}
	// The cold paths first: they may ask for stubs, which go in this island.
	cold := e.cold
	e.cold = nil
	for _, c := range cold {
		c()
	}
	e.stubs.each(func(pc int) {
		e.a.Label(e.stubLabel(pc))
		e.exitAt(pc)
	})
	if e.exitpc {
		e.a.Label(e.exitpcLabel())
		e.a.StrImm(X3, X0, POffPC)
		e.a.Ret()
	}
	clear(e.stubs)
	e.exitpc = false
	e.islandN++
	e.consts.emit(e.a)
	e.consts = &firPool{labels: map[uint64]string{}, prefix: "i" + strconv.Itoa(e.islandN)}
}

func vmBlock(pc int) string { return "b" + strconv.Itoa(pc) }

type vmEmitArm struct {
	a       *Arm
	lay     ValueLayout
	n       int
	stubs   knowSet // exit stubs the next island must hold
	exitpc  bool    // ...and whether it needs an "exit at X3" stub
	islandN int     // which island is next, for unique labels
	skips   int
	far     bool // forward conditional jumps use the long form

	prog []VInsn
	// steps is every pc's step and keep the set entryPoint reuses, made once
	// for the emission (vmStepsOf).
	steps     []progStep
	keep      knowSet
	bound     []bool
	cache     bool
	know      *vmKnow
	holds     map[int]Reg64 // see vmEmit.holds
	pinned    knowSet
	heads     []bool
	fusedStub map[int]string // a VFused pc's exit stub or entry block, which the table points at
	entries   []vmEntryStubArm
	entryRegs []int    // vmEmit.entryRegs
	zeroS     knowSet  // vmEmit.zeroS
	cold      []func() // vmEmit.cold, emitted in the next island
	segRead   string   // vmEmit.segRead
	consts    *firPool // the next island's doubles (vm_real_arm64.go)
}

// coldPath is vm_amd64.go's: when reg is non-zero, branch to body, emitted in
// the next island (within a conditional branch's reach), which jumps back.
func (e *vmEmitArm) coldPath(reg Reg64, body func()) {
	e.skips++
	in, back := "c"+strconv.Itoa(e.skips), "c"+strconv.Itoa(e.skips)+".back"
	e.a.Cbnz(reg, in)
	e.a.Label(back)
	e.cold = append(e.cold, func() {
		e.a.Label(in)
		body()
		e.a.B(back)
	})
}

// vmEntryStubArm is vm_amd64.go's vmEntryStub.
type vmEntryStubArm struct {
	pc        int
	ints, noS []int
	holds     []vmHoldArm
}

type vmHoldArm struct {
	r int
	m Reg64
}

// entryPoint is vm_amd64.go's.
func (e *vmEmitArm) entryPoint(pc int) {
	e.keep = vmEntryKeepInto(e.keep, e.prog, e.steps, e.bound, pc)
	keep := e.keep
	st := vmEntryStubArm{pc: pc}
	st.ints, st.noS = e.know.pruneForEntry(keep, &e.entryRegs)
	for k, m := range e.holds {
		if k < 0 || !keep.has(k) || !e.know.isInt.has(k) {
			delete(e.holds, k)
			continue
		}
		st.holds = append(st.holds, vmHoldArm{k, m})
	}
	slices.SortFunc(st.holds, func(x, y vmHoldArm) int { return x.r - y.r })
	e.entries = append(e.entries, st)
}

// off is the byte offset of field f of register r.
func (e *vmEmitArm) off(r, f int) int { return r*e.lay.Size + f }

// ldr/str move a word of register r at field f; ldrb reads its type byte. An
// offset an immediate cannot reach goes through X11.
func (e *vmEmitArm) ldr(rt Reg64, r, f int) {
	if o := e.off(r, f); o%8 == 0 && o/8 < 4096 {
		e.a.LdrImm(rt, X1, o)
	} else {
		e.a.MovImm64(X11, int64(o))
		e.a.LdrReg(rt, X1, X11)
	}
}

func (e *vmEmitArm) str(rt Reg64, r, f int) {
	if o := e.off(r, f); o%8 == 0 && o/8 < 4096 {
		e.a.StrImm(rt, X1, o)
	} else {
		e.a.MovImm64(X11, int64(o))
		e.a.StrReg(rt, X1, X11)
	}
}

// ldrAt/strAt are ldr/str over a plain base register: a displacement an
// immediate cannot reach goes through X13.
func (e *vmEmitArm) ldrAt(rt, base Reg64, off int) {
	if off%8 == 0 && off/8 < 4096 {
		e.a.LdrImm(rt, base, off)
		return
	}
	e.a.MovImm64(X13, int64(off))
	e.a.LdrReg(rt, base, X13)
}

func (e *vmEmitArm) strAt(rt, base Reg64, off int) {
	if off%8 == 0 && off/8 < 4096 {
		e.a.StrImm(rt, base, off)
		return
	}
	e.a.MovImm64(X13, int64(off))
	e.a.StrReg(rt, base, X13)
}

func (e *vmEmitArm) ldrb(rt Reg64, r, f int) {
	if o := e.off(r, f); o < 4096 {
		e.a.LdrbImm(rt, X1, o)
	} else {
		e.a.MovImm64(X11, int64(o))
		e.a.LdrbReg(rt, X1, X11)
	}
}

// exitAt returns to Go asking the VDBE to run pc.
func (e *vmEmitArm) exitAt(pc int) {
	e.a.MovImm64(X9, int64(pc))
	e.a.StrImm(X9, X0, POffPC)
	e.a.Ret()
}

// stub is the label of the out-of-line exit at pc, in the next island.
func (e *vmEmitArm) stub(pc int) string {
	e.stubs.add(pc)
	return e.stubLabel(pc)
}

func (e *vmEmitArm) stubLabel(pc int) string {
	return "x" + strconv.Itoa(e.islandN) + "." + strconv.Itoa(pc)
}

// exitpcLabel is the next island's "exit at the pc in X3" stub.
func (e *vmEmitArm) exitpcLabel() string { return "e" + strconv.Itoa(e.islandN) }

// jmpBlock branches to target's block, or exits when target is past the end.
// A backward branch spends fuel first, exiting at target when it runs out.
// realCmp is vm_amd64.go's: nullCmp's path for a REAL operand.
func (e *vmEmitArm) realCmp(pc int, in VInsn, real string, zs bool) {
	a, L := e.a, e.lay
	store := in.Op != VCmpJump && !in.Dead
	a.Label(real)
	e.fcmpLoad(pc, in.B, 0)
	e.fcmpLoad(pc, in.A, 1)
	// Without a NaN, which exits, FCMP's flags answer the signed conditions
	// as a CMP's would.
	a.Fcmp(0, 1)
	a.BcondRaw(armVS, e.stub(pc))
	if store {
		a.Cset(X9, in.Cond)
		a.MovImm16(X10, uint16(L.TypInt))
		e.str(X10, in.C, 0)
		e.str(X9, in.C, L.OffI)
		e.str(xzr, in.C, L.OffF)
		if zs {
			e.zeroS.add(in.C)
		}
		e.clearS(in.C)
	}
	switch in.Op {
	case VCmpJump:
		e.jccBlock(in.Cond, pc, in.T)
	case VCmpBr:
		c := in.Cond
		if in.Imm&1 == 0 {
			c = c.Negate()
		}
		e.jccBlock(c, pc, in.T)
	}
}

// nullCmp is vm_amd64.go's: a comparison that answers a NULL operand.
func (e *vmEmitArm) nullCmp(pc int, in VInsn) {
	a, L := e.a, e.lay
	store := in.Op != VCmpJump && !in.Dead
	knownA, knownB := e.know.isInt.has(in.A), e.know.isInt.has(in.B)
	if store {
		e.destNoS(pc, in.C)
	}
	zs := e.zeroS.has(in.C)
	null, real, done := e.vmLabel("cn"), e.vmLabel("cr"), e.vmLabel("cd")
	for _, r := range []int{in.A, in.B} {
		if !e.know.isInt.has(r) {
			e.ldrb(X10, r, L.OffTyp)
			a.CmpImm(X10, uint32(L.TypNull))
			a.Bcond(CondE, null)
		}
	}
	for _, r := range []int{in.A, in.B} {
		if !e.know.isInt.has(r) {
			e.ldrb(X10, r, L.OffTyp)
			a.CmpImm(X10, uint32(L.TypFloat))
			a.Bcond(CondE, real)
		}
	}
	x := e.src(pc, in.B, X9)
	y := e.src(pc, in.A, X10)
	a.Cmp(x, y)
	if store {
		a.Cset(X9, in.Cond)
		e.storeInt(in, in.C, X9) // stores leave the flags alone
	}
	switch in.Op {
	case VCmpJump:
		e.jccBlock(in.Cond, pc, in.T)
	case VCmpBr:
		c := in.Cond
		if in.Imm&1 == 0 {
			c = c.Negate()
		}
		e.jccBlock(c, pc, in.T)
	}
	a.B(done)
	if !knownA || !knownB {
		e.realCmp(pc, in, real, zs)
		a.B(done)
	}
	a.Label(null)
	if store {
		a.MovImm16(X10, uint16(L.TypNull))
		e.str(X10, in.C, 0)
		e.str(xzr, in.C, L.OffI)
		e.str(xzr, in.C, L.OffF)
		if zs {
			e.zeroS.add(in.C)
		}
		e.clearS(in.C)
	}
	if in.Op == VCmpJump && in.Imm == 2 || in.Op == VCmpBr && in.Imm&VCmpNullJumps != 0 {
		e.jmpBlock(pc, in.T)
	}
	a.Label(done)
	e.unmap(in.A)
	e.unmap(in.B)
	if !knownA {
		e.know.isInt.del(in.A)
	}
	if !knownB {
		e.know.isInt.del(in.B)
	}
	if in.Op != VCmpJump {
		if in.Dead {
			e.clobber(in.C)
		} else {
			e.unmap(in.C)
			e.know.wroteAny(in.C, true)
		}
	}
}

func (e *vmEmitArm) jmpBlock(from, target int) {
	if target < 0 || target >= e.n {
		e.a.B(e.stub(target))
		return
	}
	if target <= from {
		e.a.SubsImm(X2, X2, 1)
		if !e.far {
			// The branch back is the fuel test's own: one branch a loop.
			e.a.Bcond(CondNE, vmBlock(target))
			e.a.B(e.stub(target))
			return
		}
		e.a.Bcond(CondE, e.stub(target))
	}
	e.a.B(vmBlock(target))
}

// jccBlock branches to target when c holds.
func (e *vmEmitArm) jccBlock(c Cond, from, target int) {
	if !e.far && target >= 0 && target < e.n && target > from {
		e.a.Bcond(c, vmBlock(target))
		return
	}
	e.skips++
	skip := "s" + strconv.Itoa(e.skips)
	e.a.Bcond(c.Negate(), skip)
	e.jmpBlock(from, target)
	e.a.Label(skip)
}

// guardInt exits at pc unless r[reg] is an INTEGER. Guards read into X12, so
// an operand already loaded into X9 or X10 survives one.
func (e *vmEmitArm) guardInt(pc, reg int) {
	e.ldrb(X12, reg, e.lay.OffTyp)
	e.a.CmpImm(X12, uint32(e.lay.TypInt))
	e.a.Bcond(CondNE, e.stub(pc))
}

// guardNoS exits at pc unless r[reg] holds no string or blob, which is what
// lets native code overwrite it without a write barrier.
func (e *vmEmitArm) guardNoS(pc, reg int) {
	e.ldr(X12, reg, e.lay.OffS)
	e.a.Cbnz(X12, e.stub(pc))
}

// writeInt makes r[reg] the INTEGER in src: Value{Typ: Int, I: src}.
func (e *vmEmitArm) writeInt(reg int, src Reg64) {
	e.a.MovImm16(X12, uint16(e.lay.TypInt))
	e.str(X12, reg, 0)
	e.str(src, reg, e.lay.OffI)
	e.str(xzr, reg, e.lay.OffF)
	e.clearS(reg)
}

// clearS, branchWB and destNoS are vm_amd64.go's.
func (e *vmEmitArm) clearS(reg int) {
	if !e.zeroS.has(reg) {
		return
	}
	e.zeroS.del(reg)
	// Only when there is a pointer (vm_amd64.go's clearS); CBZ sets no flags.
	e.skips++
	skip := "s" + strconv.Itoa(e.skips) + ".cs"
	e.ldr(X12, reg, e.lay.OffS)
	e.a.Cbz(X12, skip)
	for k := range 3 {
		e.str(xzr, reg, e.lay.OffS+8*k)
	}
	e.a.Label(skip)
}

// branchWB exits at pc when the GC's write barrier is on (wb.go). X12.
func (e *vmEmitArm) branchWB(pc int) {
	e.a.LdrImm(X12, X0, POffWB)
	e.a.Cbnz(X12, e.stub(pc))
}

func (e *vmEmitArm) destNoS(pc, r int) {
	if e.know.noS.has(r) || e.zeroS.has(r) {
		return
	}
	e.ldr(X12, r, e.lay.OffS)
	e.coldPath(X12, func() { e.branchWB(pc) })
	e.zeroS.add(r)
}

// ---- what the emitter keeps between steps: vm_amd64.go's, on arm64 ---------

func (e *vmEmitArm) forget() {
	e.know.reset()
	clear(e.holds)
}

func (e *vmEmitArm) unmap(key int) { delete(e.holds, key) }

func (e *vmEmitArm) clobber(r int) {
	e.unmap(r)
	e.know.isInt.del(r)
	e.know.canon.del(r)
	e.know.noS.del(r)
	e.know.isFloat.del(r)
}

func (e *vmEmitArm) nextUse(key, pc int) int {
	return vmEmitNextUseIn(e.prog, e.steps, e.bound, key, pc)
}

func (e *vmEmitArm) alloc(pc, want int) (Reg64, bool) {
	if !e.cache {
		return 0, false
	}
	var far [256]int // for each pool register in use, 1 + when it is next wanted
	for k, m := range e.holds {
		u := e.nextUse(k, pc)
		if u < 0 {
			u = 1 << 30
		}
		far[m] = max(far[m], u+1)
	}
	var best Reg64
	bestAt := -1
	for _, m := range vmPool {
		if e.pinned.has(int(m)) {
			continue
		}
		at := far[m] - 1
		if at < 0 {
			best, bestAt = m, 1<<31
			break
		}
		if at > bestAt {
			best, bestAt = m, at
		}
	}
	if bestAt < 0 || bestAt <= want {
		return 0, false
	}
	for k, m := range e.holds {
		if m == best {
			delete(e.holds, k)
		}
	}
	e.pinned.add(int(best))
	return best, true
}

func (e *vmEmitArm) src(pc, r int, scratch Reg64) Reg64 {
	if !e.know.isInt.has(r) {
		e.guardInt(pc, r)
		e.know.isInt.add(r)
	}
	if m, ok := e.holds[r]; ok {
		e.pinned.add(int(m))
		return m
	}
	if u := e.nextUse(r, pc); u >= 0 {
		if m, ok := e.alloc(pc, u); ok {
			e.ldr(m, r, e.lay.OffI)
			e.holds[r] = m
			return m
		}
	}
	e.ldr(scratch, r, e.lay.OffI)
	return scratch
}

func (e *vmEmitArm) needNoS(pc, r int) {
	if !e.know.noS.has(r) {
		e.guardNoS(pc, r)
		e.know.noS.add(r)
	}
}

func (e *vmEmitArm) dest(pc, r int, scratch Reg64) Reg64 {
	if u := e.nextUse(r, pc); u >= 0 {
		if m, ok := e.alloc(pc, u); ok {
			return m
		}
	}
	return scratch
}

func (e *vmEmitArm) inPlace(pc, r int) (Reg64, bool) {
	m, ok := e.holds[r]
	if !ok {
		return 0, false
	}
	for k, mk := range e.holds {
		if mk == m && e.nextUse(k, pc) >= 0 {
			return 0, false
		}
	}
	return m, true
}

func (e *vmEmitArm) storeInt(in VInsn, r int, m Reg64) {
	for k, mk := range e.holds {
		if mk == m {
			delete(e.holds, k)
		}
	}
	if in.Dead {
		e.clobber(r)
		return
	}
	if e.know.canon.has(r) {
		e.str(m, r, e.lay.OffI)
	} else {
		e.writeInt(r, m)
	}
	e.unmap(r)
	e.know.wroteInt(r)
	if e.cache && isPoolArm(m) {
		e.holds[r] = m
	}
}

func isPoolArm(m Reg64) bool {
	for _, p := range vmPool {
		if p == m {
			return true
		}
	}
	return false
}

func (e *vmEmitArm) insn(pc int, in VInsn) error {
	e.know.wrote(in, pc)
	if ok, err := e.realInsn(pc, in); ok {
		return err
	}
	a, L := e.a, e.lay
	switch in.Op {
	case VExit:
		e.exitAt(pc)
	case VFused:
	case VGoto:
		e.jmpBlock(pc, in.T)
	case VInt:
		if in.Dead {
			e.clobber(in.A)
			break
		}
		e.destNoS(pc, in.A)
		m := e.dest(pc, in.A, X10)
		a.MovImm64(m, in.Imm)
		e.storeInt(in, in.A, m)
		e.know.setKonst(in.A, in.Imm)
	case VCopy:
		if in.Dead {
			e.clobber(in.B)
			break
		}
		if in.Imm != 0 && !e.know.noS.has(in.A) {
			e.copyAny(pc, in)
			break
		}
		e.needNoS(pc, in.A)
		e.destNoS(pc, in.B)
		if e.know.canon.has(in.A) && in.A != in.B {
			m := e.src(pc, in.A, X10)
			if e.know.canon.has(in.B) {
				e.str(m, in.B, L.OffI)
			} else {
				e.writeInt(in.B, m)
			}
			e.unmap(in.B)
			e.know.wroteInt(in.B)
			if isPoolArm(m) {
				e.holds[in.B] = m
			}
			break
		}
		for _, f := range []int{0, L.OffI, L.OffF} {
			e.ldr(X9, in.A, f)
			e.str(X9, in.B, f)
		}
		e.clearS(in.B)
		if in.A != in.B {
			isInt := e.know.isInt.has(in.A)
			e.unmap(in.B)
			e.know.wroteAny(in.B, true)
			if isInt {
				e.know.isInt.add(in.B)
			}
			if m, ok := e.holds[in.A]; ok {
				e.holds[in.B] = m
			}
		}
	case VAdd, VSub, VMul, VAnd, VOr:
		y := e.src(pc, in.A, X10)
		b := e.src(pc, in.B, X9)
		if !in.Dead {
			e.destNoS(pc, in.C)
		}
		x := X9
		if m, ok := e.inPlace(pc, in.B); ok && m == b && in.A != in.B {
			x = m
		} else {
			x = e.dest(pc, in.C, X9)
		}
		switch in.Op {
		case VAdd:
			a.AddsReg(x, b, y)
			a.BcondRaw(armVS, e.stub(pc))
		case VSub:
			a.SubsReg(x, b, y)
			a.BcondRaw(armVS, e.stub(pc))
		case VMul:
			// No flag-setting multiply: the product fits exactly when its high
			// half is the low half's sign extension (see Smulh).
			a.Smulh(X12, b, y)
			a.Mul(x, b, y)
			a.CmpAsr63(X12, x)
			a.Bcond(CondNE, e.stub(pc))
		case VAnd:
			a.AndReg(x, b, y)
		default:
			a.OrrReg(x, b, y)
		}
		e.storeInt(in, in.C, x)
	case VShl, VShr:
		y := e.src(pc, in.A, X10)
		a.CmpImm(y, 63)
		a.BcondRaw(armHI, e.stub(pc)) // unsigned: a negative amount is huge
		b := e.src(pc, in.B, X9)
		if !in.Dead {
			e.destNoS(pc, in.C)
		}
		x := e.dest(pc, in.C, X9)
		if in.Op == VShl {
			a.Lslv(x, b, y)
		} else {
			a.Asrv(x, b, y)
		}
		e.storeInt(in, in.C, x)
	case VDiv, VRem:
		if d, ok := e.know.konstOf(in.A); ok && d >= 2 && d <= math.MaxInt32 {
			e.divConst(pc, in, d)
			break
		}
		y := e.src(pc, in.A, X10)
		b := e.src(pc, in.B, X9)
		if !in.Dead {
			e.destNoS(pc, in.C)
		}
		// A divisor of 0 (NULL) or -1 (the one overflow) is the VDBE's.
		a.Cbz(y, e.stub(pc))
		a.MovImm64(X12, -1)
		a.Cmp(y, X12)
		a.Bcond(CondE, e.stub(pc))
		x := e.dest(pc, in.C, X9)
		a.Sdiv(X12, b, y)
		if in.Op == VRem {
			a.Msub(x, X12, y, b) // b - (b/y)*y
		} else {
			a.MovReg(x, X12)
		}
		e.storeInt(in, in.C, x)
	case VCmpJump:
		if in.Imm != 0 {
			e.nullCmp(pc, in)
			break
		}
		x := e.src(pc, in.B, X9)
		y := e.src(pc, in.A, X10)
		a.Cmp(x, y)
		e.jccBlock(in.Cond, pc, in.T)
	case VCmpSet, VCmpBr:
		if in.Op == VCmpSet && in.Imm != 0 || in.Op == VCmpBr && in.Imm&VCmpNull != 0 {
			e.nullCmp(pc, in)
			break
		}
		x := e.src(pc, in.B, X9)
		y := e.src(pc, in.A, X10)
		if !in.Dead {
			e.destNoS(pc, in.C)
		}
		a.Cmp(x, y)
		if !in.Dead {
			m := e.dest(pc, in.C, X9)
			a.Cset(m, in.Cond)
			e.storeInt(in, in.C, m) // stores leave the flags alone
		} else {
			e.clobber(in.C)
		}
		if in.Op == VCmpBr {
			c := in.Cond
			if in.Imm&1 == 0 {
				c = c.Negate()
			}
			e.jccBlock(c, pc, in.T)
		}
	case VNot, VNotBr:
		x := e.src(pc, in.A, X9)
		if !in.Dead {
			e.destNoS(pc, in.C)
		}
		a.CmpImm(x, 0)
		if !in.Dead {
			m := e.dest(pc, in.C, X9)
			a.Cset(m, CondE)
			e.storeInt(in, in.C, m)
		} else {
			e.clobber(in.C)
		}
		if in.Op == VNotBr {
			c := CondE
			if in.Imm == 0 {
				c = CondNE
			}
			e.jccBlock(c, pc, in.T)
		}
	case VNullJump:
		if e.know.isInt.has(in.A) {
			if in.Imm == 0 {
				e.jmpBlock(pc, in.T)
			}
			break
		}
		e.ldrb(X9, in.A, L.OffTyp)
		a.CmpImm(X9, uint32(L.TypNull))
		if in.Imm != 0 {
			e.jccBlock(CondE, pc, in.T)
		} else {
			e.jccBlock(CondNE, pc, in.T)
		}
	case VNull:
		if in.Dead {
			e.clobber(in.C)
			break
		}
		e.destNoS(pc, in.C)
		e.str(xzr, in.C, 0)
		e.str(xzr, in.C, L.OffI)
		e.str(xzr, in.C, L.OffF)
		e.clearS(in.C)
		e.unmap(in.C)
		e.know.wroteAny(in.C, true)
	case VNeg:
		y := e.src(pc, in.A, X10)
		if !in.Dead {
			e.destNoS(pc, in.C)
		}
		x := X9
		if m, ok := e.inPlace(pc, in.A); ok && m == y {
			x = m
		} else {
			x = e.dest(pc, in.C, X9)
		}
		a.SubsReg(x, xzr, y)
		a.BcondRaw(armVS, e.stub(pc)) // -MinInt64 is the VDBE's
		e.storeInt(in, in.C, x)
	case VIf:
		if e.know.isInt.has(in.A) {
			x := e.src(pc, in.A, X10)
			a.CmpImm(x, 0)
			if in.Imm != 0 {
				e.jccBlock(CondNE, pc, in.T)
			} else {
				e.jccBlock(CondE, pc, in.T)
			}
			break
		}
		// An INTEGER jumps on its truth; a NULL jumps when C says so; anything
		// else is the VDBE's.
		e.skips++
		notInt, done := "s"+strconv.Itoa(e.skips), "s"+strconv.Itoa(e.skips)+".done"
		e.ldrb(X9, in.A, L.OffTyp)
		a.CmpImm(X9, uint32(L.TypInt))
		a.Bcond(CondNE, notInt)
		e.ldr(X10, in.A, L.OffI)
		a.CmpImm(X10, 0)
		if in.Imm != 0 {
			e.jccBlock(CondNE, pc, in.T)
		} else {
			e.jccBlock(CondE, pc, in.T)
		}
		a.B(done)
		a.Label(notInt)
		a.CmpImm(X9, uint32(L.TypNull))
		a.Bcond(CondNE, e.stub(pc))
		if in.C != 0 {
			e.jmpBlock(pc, in.T)
		}
		a.Label(done)
	case VGosub:
		e.destNoS(pc, in.A)
		a.MovImm64(X10, int64(pc))
		e.writeInt(in.A, X10)
		e.jmpBlock(pc, in.T)
	case VReturn:
		e.guardInt(pc, in.A)
		e.ldr(X3, in.A, L.OffI)
		a.MovImm64(X10, int64(e.n-1))
		a.Cmp(X3, X10)
		a.BcondRaw(armHI, e.stub(pc)) // r < 0 or r >= n: the VDBE's error
		a.AddImm(X3, X3, 1)
		a.SubsImm(X2, X2, 1)
		e.exitpc = true
		a.Bcond(CondE, e.exitpcLabel())
		a.B("dispatch")
	case VSerOpen:
		e.unmap(^in.A)
		e.serOpen(pc, in)
	case VSerRewind:
		e.unmap(^in.A)
		e.serRewind(pc, in)
	case VSerNext:
		e.unmap(^in.A)
		e.serNext(pc, in)
	case VSerBound:
		if in.Dead {
			e.clobber(in.C)
			break
		}
		e.serBound(pc, in)
	case VSerCol:
		if in.Dead {
			e.clobber(in.C)
			break
		}
		e.serCol(pc, in)
	case VSerClose:
		e.unmap(^in.A)
		e.serClose(pc, in)
	case VColumn:
		if in.Imm == 1 {
			e.segColumn(pc, in)
			break
		}
		e.column(pc, in)
	case VSeekRowid:
		e.seekRowid(pc, in)
	case VSeekIdx:
		e.seekIdx(pc, in)
	case VInText:
		e.inText(pc, in)
	case VSeekRewind:
		e.seekRewind(pc, in)
	case VNullRow:
		e.nullRow(pc, in)
	case VSortSeek:
		e.sortSeek(pc, in)
	case VSortEmpty:
		e.skips++
		nonEmpty := "s" + strconv.Itoa(e.skips) + ".sort"
		a.LdrImm(X9, X0, POffCur)
		e.ldrAt(X10, X9, in.A*VCursorSize+VCursorOffSort)
		a.Cbz(X10, e.stub(pc))
		a.LdrImm(X10, X10, VSortOffN)
		a.Cbnz(X10, nonEmpty)
		e.jmpBlock(pc, in.T)
		a.Label(nonEmpty)
	case VText:
		e.text(pc, in)
	case VCastConst:
		e.ldrb(X10, in.A, L.OffTyp)
		a.CmpImm(X10, uint32(L.TypText))
		a.Bcond(CondNE, e.stub(pc))
		e.ldr(X10, in.A, L.OffS)
		a.MovImm64(X8, in.Imm)
		a.Cmp(X10, X8)
		a.Bcond(CondNE, e.stub(pc))
		e.ldr(X10, in.A, L.OffS+8)
		a.MovImm64(X8, int64(in.B))
		a.Cmp(X10, X8)
		a.Bcond(CondNE, e.stub(pc))
		return e.insn(pc, castConstValue(in))
	case VLike:
		e.like(pc, in)
	case VInSub:
		e.inSub(pc, in)
	case VSubstr:
		e.substr(pc, in)
	case VTextCmpJump, VTextCmpSet:
		if textCmpIsInt(in, e.know.isInt.has(in.A), e.know.isInt.has(in.B)) {
			return e.insn(pc, vmIntCmp(in))
		}
		e.textCmp(pc, in)
	case VInSet:
		e.inSet(pc, in)
	case VResultRow:
		e.resultRow(pc, in)
	case VIntGuard:
		if !e.know.isInt.has(in.A) {
			e.guardInt(pc, in.A)
			e.know.isInt.add(in.A)
		}
	case VGuardCopy:
		if !e.know.isInt.has(in.C) {
			e.guardInt(pc, in.C)
			e.know.isInt.add(in.C)
		}
		return e.insn(pc, VInsn{Op: VCopy, A: in.A, B: in.B, Imm: 1})
	case VRowid:
		if in.Dead {
			e.clobber(in.C)
			break
		}
		e.destNoS(pc, in.C)
		dense, have := e.vmLabel("rd"), e.vmLabel("rh")
		e.curBase(in.A)
		a.LdrImm(X10, X9, VCursorOffOk)
		a.Cbz(X10, e.stub(pc))
		a.LdrImm(X10, X9, VCursorOffPos)
		a.LdrImm(X4, X9, VCursorOffN)
		a.Cmp(X10, X4)
		a.BcondRaw(armHS, e.stub(pc)) // unsigned: a position before the first row is huge
		// A row of several segments' run (VCursor.Segs) is the VDBE's.
		a.LdrImm(X4, X9, VCursorOffSegs)
		a.Cbnz(X4, e.stub(pc))
		// A selection's position names its segment row (VCursor.Sel).
		row := e.vmLabel("rs")
		a.LdrImm(X4, X9, VCursorOffSel)
		a.Cbz(X4, row)
		a.LdrRegIdx(X10, X4, X10)
		a.Label(row)
		a.LdrImm(X4, X9, VCursorOffRids)
		a.Cbz(X4, dense)
		a.LdrRegIdx(X5, X4, X10)
		a.B(have)
		// No rowid list: a dense segment's rowid is its first plus the row.
		a.Label(dense)
		a.LdrImm(X4, X9, VCursorOffSeg)
		a.Cbz(X4, e.stub(pc))
		a.LdrImm(X6, X4, VSegOffDense)
		a.Cbz(X6, e.stub(pc))
		a.LdrImm(X5, X4, VSegOffFirst)
		a.AddReg(X5, X5, X10)
		a.Label(have)
		m := e.dest(pc, in.C, X5)
		if m != X5 {
			a.MovReg(m, X5)
		}
		e.storeInt(in, in.C, m)
	case VRewind:
		e.unmap(^in.A)
		cb := in.A * VCursorSize
		e.skips++
		nonEmpty := "s" + strconv.Itoa(e.skips) + ".rows"
		a.LdrImm(X9, X0, POffCur)
		e.ldrAt(X10, X9, cb+VCursorOffOk)
		a.Cbz(X10, e.stub(pc))
		e.ldrAt(X10, X9, cb+VCursorOffRew)
		a.Cbz(X10, e.stub(pc))
		e.strAt(xzr, X9, cb+VCursorOffPos)
		a.MovImm16(X11, 1)
		e.strAt(X11, X9, cb+VCursorOffDirty)
		e.ldrAt(X10, X9, cb+VCursorOffN)
		a.Cbnz(X10, nonEmpty)
		e.jmpBlock(pc, in.T) // no rows
		a.Label(nonEmpty)
		e.strAt(xzr, X9, cb+VCursorOffLast)
		e.ldrAt(X10, X9, cb+VCursorOffSteps)
		a.AddImm(X10, X10, 1)
		e.strAt(X10, X9, cb+VCursorOffSteps)
	case VNext:
		e.unmap(^in.A)
		cb := in.A * VCursorSize
		e.skips++
		done := "s" + strconv.Itoa(e.skips) + ".done"
		a.LdrImm(X9, X0, POffCur)
		e.ldrAt(X10, X9, cb+VCursorOffOk)
		a.Cbz(X10, e.stub(pc))
		e.ldrAt(X10, X9, cb+VCursorOffAdv)
		a.Cbz(X10, e.stub(pc))
		e.ldrAt(X10, X9, cb+VCursorOffPos)
		a.AddImm(X10, X10, 1)
		e.ldrAt(X11, X9, cb+VCursorOffN)
		a.Cmp(X10, X11)
		a.BcondRaw(armHS, done)
		e.strAt(X10, X9, cb+VCursorOffPos)
		a.MovImm16(X11, 1)
		e.strAt(X11, X9, cb+VCursorOffDirty)
		e.strAt(X10, X9, cb+VCursorOffLast)
		e.ldrAt(X11, X9, cb+VCursorOffSteps)
		a.AddImm(X11, X11, 1)
		e.strAt(X11, X9, cb+VCursorOffSteps)
		e.jmpBlock(pc, in.T)
		a.Label(done)
		// Off the end of the rows handed over: one with more past them (Adv 2)
		// exits for the VDBE's OP_Next to fetch them; any other falls through.
		e.ldrAt(X11, X9, cb+VCursorOffAdv)
		a.CmpImm(X11, 2)
		a.Bcond(CondE, e.stub(pc))
		e.strAt(X10, X9, cb+VCursorOffPos)
		a.MovImm16(X11, 1)
		e.strAt(X11, X9, cb+VCursorOffDirty)
	case VOpen, VClose:
		e.unmap(^in.A)
		cb := in.A * VCursorSize
		a.LdrImm(X9, X0, POffCur)
		e.ldrAt(X10, X9, cb+VCursorOffReop)
		a.Cbz(X10, e.stub(pc))
		if in.Op == VOpen {
			// A seek cursor (Reopen 4 or 5): as vm_amd64.go's.
			gen := e.vmLabel("og")
			a.CmpImm(X10, VReopenSeek)
			a.Bcond(CondL, gen)
			e.curBase(in.A)
			e.seekIdxServed(e.vmLabel("ov"), e.vmLabel("ok"))
			a.MovImm16(X10, VReopenSeekOpened)
			a.StrImm(X10, X9, VCursorOffReop)
			a.LdrImm(X9, X0, POffCur)
			a.Label(gen)
		}
		a.MovImm16(X11, 1)
		if in.Op == VOpen {
			e.ldrAt(X10, X9, cb+VCursorOffN)
			e.strAt(X10, X9, cb+VCursorOffPos)
			a.MovImm64(X10, -1)
			e.strAt(X10, X9, cb+VCursorOffLast)
			e.strAt(X11, X9, cb+VCursorOffOk)
			e.strAt(X11, X9, cb+VCursorOffState)
		} else {
			e.strAt(xzr, X9, cb+VCursorOffOk)
		}
		e.strAt(X11, X9, cb+VCursorOffDirty)
	default:
		return fmt.Errorf("unknown VM op %d", in.Op)
	}
	return nil
}

// column is VColumn; see vm_amd64.go's column for the run-wide checks.
func (e *vmEmitArm) column(pc int, in VInsn) {
	a, L := e.a, e.lay
	cb := in.A * VCursorSize
	vb := in.B * L.Size
	row, have := e.holds[^in.A]
	if have {
		e.pinned.add(int(row))
	} else {
		mask, maxCol := uint64(1)<<uint(in.B), in.B
		if e.cache {
			mask, maxCol = vmRunColumns(e.prog, e.bound, pc, mask, maxCol)
		}
		a.LdrImm(X9, X0, POffCur)
		e.ldrAt(X10, X9, cb+VCursorOffOk)
		a.Cbz(X10, e.stub(pc))
		e.ldrAt(X10, X9, cb+VCursorOffMask) // the columns must be ones the engine made readable
		a.MovImm64(X11, int64(mask))
		a.AndReg(X10, X10, X11)
		a.Cmp(X10, X11)
		a.Bcond(CondNE, e.stub(pc))
		e.ldrAt(X10, X9, cb+VCursorOffPos)
		e.ldrAt(X11, X9, cb+VCursorOffN)
		a.Cmp(X10, X11)
		a.BcondRaw(armHS, e.stub(pc)) // unsigned: a position before the first row is huge
		a.MovImm64(X11, sliceHeaderSize)
		a.Mul(X10, X10, X11)
		e.ldrAt(X11, X9, cb+VCursorOffRows)
		a.AddReg(X10, X11, X10)
		a.LdrImm(X11, X10, 8) // the row's length
		a.MovImm64(X12, int64(maxCol))
		a.Cmp(X11, X12)
		a.BcondRaw(armLS, e.stub(pc)) // a row narrower than the column: the VDBE's
		row = X10
		if u := e.nextUse(^in.A, pc); u >= 0 {
			if m, ok := e.alloc(pc, u); ok {
				row = m
				e.holds[^in.A] = m
			}
		}
		a.LdrImm(row, X10, 0) // the row's first Value
	}
	// A string or blob is copied with its pointer, as on amd64.
	// The destination's first: a far register's load goes through X11.
	if !e.know.noS.has(in.C) {
		e.ldr(X12, in.C, L.OffS)
		e.ldrAt(X11, row, vb+L.OffS)
		a.OrrReg(X11, X11, X12)
	} else {
		e.ldrAt(X11, row, vb+L.OffS)
	}
	e.coldPath(X11, func() {
		e.branchWB(pc)
		for _, f := range []int{L.OffS, L.OffS + 8, L.OffS + 16} {
			e.ldrAt(X12, row, vb+f)
			e.str(X12, in.C, f)
		}
	})
	val := X9
	if u := e.nextUse(in.C, pc); u >= 0 {
		if m, ok := e.alloc(pc, u); ok {
			val = m
		}
	}
	e.ldrAt(X12, row, vb)
	e.str(X12, in.C, 0)
	e.ldrAt(val, row, vb+L.OffI)
	e.str(val, in.C, L.OffI)
	e.ldrAt(X12, row, vb+L.OffF)
	e.str(X12, in.C, L.OffF)
	for k, m := range e.holds {
		if m == val && k != ^in.A {
			delete(e.holds, k)
		}
	}
	e.unmap(in.C)
	e.know.wroteAny(in.C, false)
	if val != X9 {
		e.holds[in.C] = val
	}
}

// copyAny is vm_amd64.go's: VCopy of any Value, its pointer shared.
func (e *vmEmitArm) copyAny(pc int, in VInsn) {
	a, L := e.a, e.lay
	if in.A == in.B {
		return // a copy onto itself changes nothing
	}
	// B's first: a far register's load goes through X11.
	if !e.know.noS.has(in.B) {
		e.ldr(X12, in.B, L.OffS)
	}
	e.ldr(X11, in.A, L.OffS)
	if !e.know.noS.has(in.B) {
		a.OrrReg(X11, X11, X12)
	}
	e.coldPath(X11, func() {
		e.branchWB(pc)
		for _, f := range []int{L.OffS, L.OffS + 8, L.OffS + 16} {
			e.ldr(X9, in.A, f)
			e.str(X9, in.B, f)
		}
	})
	for _, f := range []int{0, L.OffI, L.OffF} {
		e.ldr(X9, in.A, f)
		e.str(X9, in.B, f)
	}
	isInt := e.know.isInt.has(in.A)
	e.unmap(in.B)
	e.know.wroteAny(in.B, false)
	if isInt {
		e.know.isInt.add(in.B)
	}
	if m, ok := e.holds[in.A]; ok {
		e.holds[in.B] = m
	}
}

// resultRow is vm_amd64.go's. X9-X13 are scratch: nothing is kept across it.
func (e *vmEmitArm) resultRow(pc int, in VInsn) {
	a, L := e.a, e.lay
	e.branchWB(pc)
	e.skips++
	gather := "s" + strconv.Itoa(e.skips) + ".rg"
	a.LdrImm(X9, X0, POffRowsBuf)
	a.Cbnz(X9, gather)

	// One row, handed over.
	a.LdrImm(X10, X0, POffRowCap)
	a.MovImm64(X11, int64(in.B))
	a.Cmp(X10, X11)
	a.Bcond(CondL, e.stub(pc))
	if in.B > 0 {
		a.LdrImm(X10, X0, POffRowBuf)
		e.copyRow(in, X10)
	}
	a.MovImm64(X12, int64(in.B+1))
	a.StrImm(X12, X0, POffYield)
	a.MovImm64(X12, int64(pc+1))
	a.StrImm(X12, X0, POffPC)
	a.Ret()

	// Rows gathered; an empty row is the VDBE's.
	a.Label(gather)
	if in.B == 0 {
		a.B(e.stub(pc))
		return
	}
	a.LdrImm(X10, X0, POffYield)
	a.LdrImm(X11, X0, POffRowsCap)
	a.Cmp(X10, X11)
	a.Bcond(CondGE, e.stub(pc))
	a.LdrImm(X11, X0, POffRowUsed)
	a.LdrImm(X12, X0, POffRowCap)
	a.SubsReg(X12, X12, X11)
	a.MovImm64(X13, int64(in.B))
	a.Cmp(X12, X13)
	a.Bcond(CondL, e.stub(pc))
	a.MovImm64(X12, int64(L.Size))
	a.Mul(X12, X11, X12)
	a.LdrImm(X13, X0, POffRowBuf)
	a.AddReg(X13, X13, X12) // the row's first Value
	a.MovImm64(X12, sliceHeaderSize)
	a.Mul(X12, X10, X12)
	a.AddReg(X9, X9, X12) // its header
	a.StrImm(X13, X9, 0)
	a.MovImm64(X12, int64(in.B))
	a.StrImm(X12, X9, 8)
	a.StrImm(X12, X9, 16)
	a.AddImm(X10, X10, 1)
	a.StrImm(X10, X0, POffYield)
	a.AddReg(X11, X11, X12)
	a.StrImm(X11, X0, POffRowUsed)
	e.copyRow(in, X13)
	// Falls into the next pc's block, which starts a run.
}

// copyRow copies the B registers from A, word by word, to dst onward. X9,
// X11 and X12 are scratch.
func (e *vmEmitArm) copyRow(in VInsn, dst Reg64) {
	a, L := e.a, e.lay
	if in.Skip != 0 {
		// Only the registers kept, each a Value's words, unrolled; dst is
		// left where it was.
		for i := 0; i < in.B; i++ {
			if in.Skip&(1<<uint(i)) != 0 {
				continue
			}
			for w := 0; w < L.Size; w += 8 {
				e.ldr(X12, in.A+i, w)
				a.StrImm(X12, dst, i*L.Size+w)
			}
		}
		return
	}
	a.MovImm64(X9, int64(e.off(in.A, 0)))
	a.AddReg(X9, X1, X9)
	a.MovImm64(X11, int64(in.B*L.Size/8))
	e.skips++
	loop := "s" + strconv.Itoa(e.skips) + ".rr"
	a.Label(loop)
	a.LdrImm(X12, X9, 0)
	a.StrImm(X12, dst, 0)
	a.AddImm(X9, X9, 8)
	a.AddImm(dst, dst, 8)
	a.SubsImm(X11, X11, 1)
	a.Bcond(CondNE, loop)
}

// inSet is VInSet, as vm_amd64.go's: X10 keys left from the one whose I word
// X11 points at, X12 and X13 the halving's scratch.
func (e *vmEmitArm) inSet(pc int, in VInsn) {
	a, L := e.a, e.lay
	if n := e.src(pc, int(in.Imm), X10); n != X10 {
		a.MovReg(X10, n)
	}
	a.CmpImm(X10, 0)
	a.Bcond(CondL, e.stub(pc))
	x := e.src(pc, in.A, X9)
	if !in.Dead {
		e.destNoS(pc, in.C)
	}
	loop, done, none := "in"+strconv.Itoa(pc), "in"+strconv.Itoa(pc)+".d", "in"+strconv.Itoa(pc)+".n"
	a.MovImm64(X11, int64(e.off(in.B, L.OffI)))
	a.AddReg(X11, X1, X11)
	a.Label(loop)
	a.CmpImm(X10, 1)
	a.Bcond(CondLE, done)
	a.LsrImm(X12, X10, 1)
	a.SubsReg(X10, X10, X12)
	a.MovImm64(X13, int64(L.Size))
	a.Mul(X13, X12, X13)
	a.AddReg(X13, X11, X13)
	a.LdrImm(X12, X13, 0)
	a.Cmp(x, X12)
	a.Csel(X11, X13, X11, CondGE) // that key is not above x
	a.B(loop)
	// X10 is 0 (no keys, the answer) or 1; the answer is left in it, clear of
	// X12, which writeInt stores the type from.
	a.Label(done)
	a.Cbz(X10, none)
	a.LdrImm(X13, X11, 0)
	a.Cmp(x, X13)
	a.Cset(X10, CondE)
	a.Label(none)
	if in.Dead {
		e.clobber(in.C)
		return
	}
	m := e.dest(pc, in.C, X10)
	if m != X10 {
		a.MovReg(m, X10)
	}
	e.storeInt(in, in.C, m)
}
