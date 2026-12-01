package engine

import (
	"slices"

	"github.com/samyfodil/musql/internal/jit"
)

// SERVICE BLOCKS: what a compiled loop body does with an instruction it has no
// native form for.
//
// The program JIT's IR is int64-only, and the lowering used to refuse a whole
// loop over one instruction outside it -- a length(), a LIKE, a comparison
// under a collation -- so one such call kept the entire loop in the VDBE. Now a
// run of such instructions becomes a SERVICE BLOCK: the kernel stops at it
// (jit.POpService), Go runs the block's instructions on that row against a
// window of Values with the VDBE's own opcode code, and the kernel resumes on
// the same row. Nothing is reimplemented: a block's Function is opFunction, its
// LIKE opLike, its comparison compareOp, its column read segColumnValue -- the
// same functions the run loop calls.
//
// REGISTERS have one of two homes. A register only blocks touch lives in the
// window as a Value, NULL and TEXT included. A register native code reads or
// writes lives in the kernel's int64 file: a block loads it from there as an
// integer, and writes it back after, where a value that is not an INTEGER --
// a NULL, a REAL, a TEXT -- cannot be represented, and the block declines the
// statement exactly as an overflow does: the VDBE answers it instead. The
// window starts as a copy of the interpreter's registers, so a constant the
// program loaded before the loop is already in it.

// segSvcBlock is one service block: body instructions it runs, in order.
type segSvcBlock struct {
	insns     []Instruction
	load      []int // kernel registers read into the window first
	writeBack []int // window registers written back to the kernel after
	// flag is the kernel register the block's closing jump decision lands
	// in (1 taken, 0 not), -1 when it does not end in a jump.
	flag int
	// real marks the kernel registers holding REALs, which a block loads
	// and writes back as REALs (NULL as a NaN).
	real map[int]bool
	// math marks the block of a POpMath: the call its kernel leaves an input
	// to.
	math bool
	// call, when set, is the block's one scalar call over columns and
	// constants (segFuseCall), which run makes without stepping the
	// instructions that gather its arguments.
	call *segSvcCall
}

// segSvcCall is a block that opens by gathering a scalar call's arguments
// from columns and constants, through any SCopys, and making the call: each
// source's value goes to the registers and argument slots the block puts it
// in, so the window is as stepping those instructions would leave it, and
// the instructions after the call (rest on) are stepped as usual.
type segSvcCall struct {
	fn   *Instruction
	srcs []segSvcSrc
	rest int
}

// segSvcSrc is a column (col >= 0) or a constant v, with the registers and
// argument slots that receive it.
type segSvcSrc struct {
	col  int
	v    Value
	regs []int
	args []int
}

// segFuseCall sets the call of each block that opens with a scalar call
// whose every argument comes from a column or a constant the block reads
// first, no register written twice on the way.
func segFuseCall(blocks []segSvcBlock) {
	for bi := range blocks {
		blocks[bi].call = segCallOf(&blocks[bi])
	}
}

func segCallOf(b *segSvcBlock) *segSvcCall {
	if b.math {
		return nil
	}
	fi := slices.IndexFunc(b.insns, func(in Instruction) bool { return in.Op == OpFunction })
	if fi < 1 {
		return nil
	}
	fn := &b.insns[fi]
	if name, ok := fn.P4.(string); !ok || name == "rtreecheck" || name == "vec1_config" || fn.P2 < 1 {
		return nil
	}
	c := &segSvcCall{fn: fn, rest: fi}
	of := map[int]int{} // register -> its source
	for _, in := range b.insns[:fi] {
		var dst int
		src := segSvcSrc{col: -1}
		switch in.Op {
		case OpColumn:
			dst, src.col = in.P3, in.P2
		case OpInteger:
			dst, src.v = in.P2, Value{Typ: Int, I: int64(in.P1)}
		case OpString8:
			dst, src.v = in.P2, string8Value(in.P4.(string))
		case OpNull:
			dst, src.v = in.P2, Value{Typ: Null}
		case OpSCopy:
			dst = in.P2
		default:
			return nil
		}
		if _, twice := of[dst]; twice {
			return nil
		}
		if in.Op == OpSCopy {
			k, ok := of[in.P1]
			if !ok {
				return nil
			}
			of[dst] = k
			c.srcs[k].regs = append(c.srcs[k].regs, dst)
			continue
		}
		of[dst] = len(c.srcs)
		src.regs = []int{dst}
		c.srcs = append(c.srcs, src)
	}
	for i := range fn.P2 {
		k, ok := of[fn.P1+i]
		if !ok {
			return nil
		}
		c.srcs[k].args = append(c.srcs[k].args, i)
	}
	return c
}

// segInsnRegs is the registers in reads and writes, and whether it may end in
// a jump. ok is false for an opcode a service block cannot run.
func segInsnRegs(in Instruction) (reads, writes []int, jump, ok bool) {
	var buf segRegsBuf
	return segInsnRegsInto(in, &buf)
}

// segRegsBuf holds the lists segInsnRegsInto returns, so a caller that keeps
// neither allocates nothing.
type segRegsBuf struct {
	r [4]int
	w [1]int
}

// segInsnRegsInto is segInsnRegs with its lists in buf, valid until buf is
// used again.
func segInsnRegsInto(in Instruction, buf *segRegsBuf) (reads, writes []int, jump, ok bool) {
	r, w := buf.r[:0], buf.w[:0]
	switch in.Op {
	case OpColumn:
		return nil, append(w, in.P3), false, true
	case OpInteger, OpInt64, OpReal, OpString8, OpNull, OpVariable:
		return nil, append(w, in.P2), false, true
	case OpSCopy, OpCopy, OpNot, OpNegative, OpBitNot:
		return append(r, in.P1), append(w, in.P2), false, true
	case OpBitAnd, OpBitOr, OpShiftLeft, OpShiftRight:
		return append(r, in.P1, in.P2), append(w, in.P3), false, true
	case OpFunction:
		for i := range in.P2 {
			r = append(r, in.P1+i)
		}
		return r, append(w, in.P3), false, true
	case OpLike:
		r = append(r, in.P1, in.P3)
		if esc, isInt := in.P4.(int); isInt && esc >= 0 {
			r = append(r, esc)
		}
		return r, append(w, in.P2), false, true
	case OpGlob:
		return append(r, in.P1, in.P3), append(w, in.P2), false, true
	case OpEq, OpNe, OpLt, OpLe, OpGt, OpGe:
		if in.P5&p5StoreP2 != 0 {
			return append(r, in.P1, in.P3), append(w, in.P2), false, true
		}
		return append(r, in.P1, in.P3), nil, true, true
	case OpIf, OpIfNot, OpIsNull, OpNotNull:
		return append(r, in.P1), nil, true, true
	case OpInList:
		return append(r, in.P1), append(w, in.P2), false, true
	case OpConcat, OpAdd, OpSubtract, OpMultiply, OpDivide, OpRemainder:
		return append(r, in.P1, in.P2), append(w, in.P3), false, true
	case OpCast:
		if in.P3 == segCastRenamed {
			return append(r, in.P1), append(w, in.P2), false, true
		}
		return append(r, in.P1), append(w, in.P1), false, true
	}
	return nil, nil, false, false
}

// segNativeLowerable mirrors segLowerBody's switch: whether in has a native
// form at all. A Column or a copy may still go to a block when only blocks
// read what it writes (segClassifyServices).
func segNativeLowerable(in Instruction, cursor int) bool {
	switch in.Op {
	case OpColumn:
		return in.P1 == cursor
	case OpInteger, OpVariable, OpIfNot, OpIf, OpGoto, OpIsNull, OpNotNull, OpNot,
		OpAdd, OpSubtract, OpMultiply, OpRemainder, OpNegative, OpBitAnd, OpBitOr, OpShiftLeft, OpShiftRight, OpNull, OpSCopy:
		return true
	case OpGt, OpGe, OpLt, OpLe, OpEq, OpNe:
		_, ok := segCompareLowerable(in.P5)
		return ok
	case OpFunction:
		return segLowerableFunc(in)
	case OpInList:
		plan, _ := in.P4.(*inListPlan)
		_, _, ok := plan.nativeKeys()
		return ok
	case OpCast:
		return segCastNative(in) == affInteger
	}
	return false
}

// segServiceable reports whether a block may run in. A function must be a
// deterministic built-in named by its string: a kernel that declines part way
// hands the statement to the VDBE, which runs every call again, and a call
// with an effect or a varying answer must not be made twice.
func segServiceable(in Instruction, cursor int) bool {
	var rb segRegsBuf
	if _, _, _, ok := segInsnRegsInto(in, &rb); !ok {
		return false
	}
	switch in.Op {
	case OpColumn:
		return in.P1 == cursor
	case OpFunction:
		name, isName := in.P4.(string)
		return isName && name != "rtreecheck" && !nonConstantFuncs[r33sFoldIdent(name)]
	}
	return true
}

// segClassifyServices decides which body instructions run in service blocks:
// every one with no native form, plus any Column, copy, NULL or test whose
// value only blocks would use or that reads what a block wrote -- so a text
// column feeding length() is read by the block that calls it, the IfNot
// after a LIKE sees its NULL, and the NotNull of an inline coalesce() whose
// value a block reads runs with it. nil when an instruction can be neither.
func segClassifyServices(body []Instruction, cursor int, native func(Instruction) bool) []bool {
	var rb segRegsBuf
	svc := make([]bool, len(body))
	some := false
	for i, in := range body {
		if !native(in) {
			if !segServiceable(in, cursor) {
				return nil
			}
			svc[i] = true
			some = true
		}
	}
	if !some {
		return svc
	}
	// The NULL arm of a three-valued OR or IN: native lowering admits an
	// OpNull only where it proves no path reaches it, and a test that runs in
	// a block (an IsNull of a LIKE's result) defeats that proof. Run it in a
	// block instead: a NULL that reaches a native register declines the
	// statement there, and on rows that never take the arm it costs nothing.
	for i, in := range body {
		if in.Op == OpNull {
			svc[i] = true
		}
	}
	readers, writers := map[int][]int{}, map[int][]int{}
	for i, in := range body {
		r, w, _, ok := segInsnRegsInto(in, &rb)
		if !ok {
			r = nil
			for _, x := range segLowerRegOperands(in) {
				if x >= 0 {
					r = append(r, x)
				}
			}
		}
		for _, x := range r {
			readers[x] = append(readers[x], i)
		}
		for _, x := range w {
			writers[x] = append(writers[x], i)
		}
	}
	for changed := true; changed; {
		changed = false
		allSvc := func(is []int) bool {
			for _, i := range is {
				if !svc[i] {
					return false
				}
			}
			return len(is) > 0
		}
		anySvc := func(is []int) bool {
			for _, i := range is {
				if svc[i] {
					return true
				}
			}
			return false
		}
		for i, in := range body {
			if svc[i] || !segServiceable(in, cursor) {
				continue
			}
			pull := false
			switch in.Op {
			case OpColumn:
				pull = allSvc(readers[in.P3])
			case OpNull, OpInteger:
				pull = allSvc(readers[in.P2])
			case OpSCopy, OpNot:
				pull = allSvc(readers[in.P2]) || anySvc(writers[in.P1])
			case OpIf, OpIfNot, OpIsNull, OpNotNull:
				pull = anySvc(writers[in.P1]) || anySvc(readers[in.P1])
			}
			if pull {
				svc[i] = true
				changed = true
			}
		}
	}
	return svc
}

// segBuildBlocks groups consecutive service instructions into blocks. A jump
// target starts a new block (a branch must land on the kernel's
// POpService), and a jump ends one. startOf[i] is the block starting at body
// index i, -1 elsewhere.
func segBuildBlocks(body []Instruction, svc []bool, base int, flagFrom int) (blocks []segSvcBlock, startOf []int) {
	var rb segRegsBuf
	target := make([]bool, len(body)+1)
	for _, in := range body {
		switch in.Op {
		case OpGoto, OpIf, OpIfNot, OpIsNull, OpNotNull, OpEq, OpNe, OpLt, OpLe, OpGt, OpGe:
			if in.Op >= OpEq && in.Op <= OpGe && in.P5&p5StoreP2 != 0 {
				continue
			}
			if t := in.P2 - base; t >= 0 && t < len(body) {
				target[t] = true
			}
		}
	}
	startOf = make([]int, len(body))
	for i := range startOf {
		startOf[i] = -1
	}
	for i := 0; i < len(body); {
		if !svc[i] {
			i++
			continue
		}
		b := segSvcBlock{flag: -1}
		start := i
		computed := false // the block already made a call or a test
		for i < len(body) && svc[i] && (i == start || !target[i]) && !(computed && body[i].Op == OpColumn) {
			switch body[i].Op {
			case OpFunction, OpLike, OpGlob, OpConcat, OpEq, OpNe, OpLt, OpLe, OpGt, OpGe:
				computed = true
			}
			b.insns = append(b.insns, body[i])
			_, _, jump, _ := segInsnRegsInto(body[i], &rb)
			i++
			if jump {
				b.flag = flagFrom + len(blocks)
				break
			}
		}
		startOf[start] = len(blocks)
		blocks = append(blocks, b)
	}
	return blocks, startOf
}

// segBlockHomes fills each block's load and writeBack lists: what it reads
// that native code may have written, and what it writes that native code
// reads or also writes, live among them (read after the body).
func segBlockHomes(body []Instruction, svc []bool, blocks []segSvcBlock, live []int) {
	var rb segRegsBuf
	nativeRead, nativeWrite := map[int]bool{}, map[int]bool{}
	for _, x := range live {
		nativeRead[x] = true
	}
	for i, in := range body {
		if svc[i] {
			continue
		}
		for _, x := range segLowerRegOperands(in) {
			if x >= 0 {
				nativeRead[x] = true // a destination counts too: it is written
			}
		}
		if _, w, _, ok := segInsnRegsInto(in, &rb); ok {
			for _, x := range w {
				nativeWrite[x] = true
			}
		}
		if in.Op == OpColumn {
			nativeWrite[in.P3] = true
		}
	}
	for bi := range blocks {
		b := &blocks[bi]
		seenL, seenW := map[int]bool{}, map[int]bool{}
		for _, in := range b.insns {
			r, w, _, _ := segInsnRegsInto(in, &rb)
			for _, x := range r {
				if nativeWrite[x] && !seenL[x] {
					seenL[x] = true
					b.load = append(b.load, x)
				}
			}
			for _, x := range w {
				if (nativeRead[x] || nativeWrite[x]) && !seenW[x] {
					seenW[x] = true
					b.writeBack = append(b.writeBack, x)
				}
			}
		}
	}
}

// segSvcRunner runs a kernel's service blocks over one statement: one window
// for the whole run, as the interpreter has one register file.
type segSvcRunner struct {
	vm    vdbe // a shallow copy of the running machine, regs = the window
	plans []segColPlan
	// column, when set, reads a block's columns instead of a segment: a
	// series' (segment_series.go).
	column func(row, col int) Value
}

func newSegSvcRunner(m *vdbe, tbl *resolvedTable) *segSvcRunner {
	return newSegSvcRunnerFor(m, segColPlansFor(tbl))
}

// newSegSvcRunnerFor is newSegSvcRunner for columns read as plans say.
func newSegSvcRunnerFor(m *vdbe, plans []segColPlan) *segSvcRunner {
	r := &segSvcRunner{vm: *m, plans: plans}
	r.vm.regs = append([]Value(nil), m.regs...)
	r.vm.fnArgBuf = nil
	r.vm.likePlan = nil
	return r
}

// run performs block b on row `row` of s, reading and writing the kernel's
// registers. false declines the statement: a value the kernel cannot hold, or
// an error, which the VDBE will raise when it runs the statement itself.
func (r *segSvcRunner) run(b *segSvcBlock, s *segment, row int, regs []int64) bool {
	w := r.vm.regs
	for _, x := range b.load {
		if b.real[x] {
			w[x] = segRealValue(regs[x])
			continue
		}
		w[x] = Value{Typ: Int, I: regs[x]}
	}
	m := &r.vm
	if c := b.call; c != nil {
		args := growValues(&m.fnArgBuf, c.fn.P2)
		for i := range c.srcs {
			src := &c.srcs[i]
			v := src.v
			if src.col >= 0 {
				if r.column != nil {
					v = r.column(row, src.col)
				} else {
					v = segColumnValue(r.plans, s, row, min(s.Width(row), len(r.plans)), s.Rowid(row), src.col)
				}
			}
			for _, x := range src.regs {
				w[x] = v
			}
			for _, a := range src.args {
				args[a] = v
			}
		}
		v, err := callScalarFuncIn(c.fn.family, c.fn.P4.(string), args, m.likeCaseSensitive(), m.encoding(), c.fn.P5)
		if err != nil {
			return false
		}
		w[c.fn.P3] = v
	}
	column := func(op *Instruction) Value {
		if r.column != nil {
			return r.column(row, op.P2)
		}
		width := min(s.Width(row), len(r.plans))
		return segColumnValue(r.plans, s, row, width, s.Rowid(row), op.P2)
	}
	from := 0
	if b.call != nil {
		from = b.call.rest + 1
	}
	for k := from; k < len(b.insns); k++ {
		taken, ok := m.segEvalInsn(&b.insns[k], column)
		if !ok {
			return false
		}
		if b.flag >= 0 && k == len(b.insns)-1 {
			regs[b.flag] = 0
			if taken {
				regs[b.flag] = 1
			}
		}
	}
	return r.writeBack(b, regs)
}

// writeBack copies b's written registers from the window to the kernel's.
func (r *segSvcRunner) writeBack(b *segSvcBlock, regs []int64) bool {
	w := r.vm.regs
	for _, x := range b.writeBack {
		v := w[x]
		if b.real[x] {
			bits, ok := segRealBits(v)
			if !ok {
				return false
			}
			regs[x] = bits
			continue
		}
		if v.Typ != Int {
			return false
		}
		regs[x] = v.I
	}
	return true
}

// segEvalInsn runs one instruction of a service block, or of an expression
// the join kernel computes (segment_join.go), on m's registers -- the window
// -- with the VDBE's own code for each opcode. column reads an OpColumn's
// value from wherever the caller's row is. taken is whether an instruction
// that may jump would; ok is false for an opcode it does not run, or an
// error, which the VDBE will raise when it runs the statement itself.
func (m *vdbe) segEvalInsn(op *Instruction, column func(*Instruction) Value) (taken, ok bool) {
	w := m.regs
	switch op.Op {
	case OpColumn:
		w[op.P3] = column(op)
	case OpInteger:
		w[op.P2] = Value{Typ: Int, I: int64(op.P1)}
	case OpInt64:
		w[op.P2] = Value{Typ: Int, I: op.P4.(int64)}
	case OpReal:
		w[op.P2] = Value{Typ: Float, F: op.P4.(float64)}
	case OpString8:
		w[op.P2] = string8Value(op.P4.(string))
	case OpNull:
		w[op.P2] = Value{Typ: Null}
	case OpVariable:
		w[op.P2] = paramAt(m.params, op.P1)
	case OpCopy:
		w[op.P2] = copyValue(w[op.P1])
	case OpSCopy:
		w[op.P2] = w[op.P1]
	case OpNegative:
		w[op.P2] = negateValueUnary(w[op.P1])
	case OpBitNot:
		w[op.P2] = bitNotValueUnary(w[op.P1])
	case OpBitAnd, OpBitOr, OpShiftLeft, OpShiftRight:
		w[op.P3] = bitwiseBinaryValue(bitwiseOpName[op.Op], w[op.P2], w[op.P1])
	case OpNot:
		if v := w[op.P1]; v.Typ == Null {
			w[op.P2] = Value{Typ: Null}
		} else {
			w[op.P2] = boolValue(!isTruthy(v))
		}
	case OpFunction:
		if m.opFunction(op) != nil {
			return false, false
		}
	case OpLike:
		if m.opLike(op) != nil {
			return false, false
		}
	case OpGlob:
		if m.opGlob(op) != nil {
			return false, false
		}
	case OpConcat:
		w[op.P3] = concatValuesEnc(w[op.P2], w[op.P1], m.encoding())
	case OpAdd, OpSubtract, OpMultiply, OpDivide, OpRemainder:
		if v, ok := intArith(op.Op, w[op.P2], w[op.P1]); ok {
			w[op.P3] = v
			break
		}
		v, err := evalArith(arithOpName(op.Op), w[op.P2], w[op.P1])
		if err != nil {
			return false, false
		}
		w[op.P3] = v
	case OpEq, OpNe, OpLt, OpLe, OpGt, OpGe:
		taken, _ = m.compareOp(op)
	case OpIf:
		taken = m.jumpIf(op.P1, op.P3, true)
	case OpIfNot:
		taken = m.jumpIf(op.P1, op.P3, false)
	case OpIsNull:
		taken = w[op.P1].Typ == Null
	case OpNotNull:
		taken = w[op.P1].Typ != Null
	case OpInList:
		w[op.P2] = m.inList(op)
	case OpCast:
		dst := op.P1
		if op.P3 == segCastRenamed {
			dst = op.P2
		}
		w[dst] = castValueEnc(w[op.P1], op.P4.(string), m.encoding())
	default:
		return false, false
	}
	return taken, true
}

// segCallKernel runs kern to completion, performing each service it stops
// for. false declines the statement.
func segCallKernel(kern *jit.Code, args *jit.ProgArgs, svc *segSvcRunner, blocks []segSvcBlock, s *segment, regs []int64) bool {
	// A block's registers are the kernel's, which may be past the machine's
	// (segRenameCasts): the window covers them all.
	if svc != nil && len(svc.vm.regs) < len(regs) {
		svc.vm.regs = append(svc.vm.regs, make([]Value, len(regs)-len(svc.vm.regs))...)
	}
	for {
		kern.Call2(args)
		if args.PC == 0 {
			return true
		}
		k := int(args.PC - 1)
		if svc == nil || k < 0 || k >= len(blocks) {
			return false
		}
		if !svc.run(&blocks[k], s, int(args.N+args.Row), regs) {
			return false
		}
	}
}

// readNatively records that native code outside the lowered body -- the
// accumulate an aggregate appends -- reads r, so any block that writes r must
// write it back. Without it max(length(s)) took the max of a register the
// block never wrote, and count(f(x)) would count a NULL f(x) as a row.
func (l *segLowered) readNatively(r int) {
	var rb segRegsBuf
	for bi := range l.blocks {
		b := &l.blocks[bi]
		writes := false
		for _, in := range b.insns {
			_, w, _, _ := segInsnRegsInto(in, &rb)
			for _, x := range w {
				writes = writes || x == r
			}
		}
		if writes && !slices.Contains(b.writeBack, r) {
			b.writeBack = append(b.writeBack, r)
		}
	}
}

// segTextCall is a block segBlockTextCall recognises: op of column col into
// register dst, with instr()'s needle pat.
type segTextCall struct {
	op       jit.POp
	col, dst int
	pat      []byte
}

// segBlockTextCall reports whether block bi is exactly length(col),
// unicode(col) or instr(col, 'needle') into one register native code reads:
// Column, the needle's String8 (ASCII, no NUL, 1 to 16 bytes), SCopys of
// either, then the built-in, nothing loaded and nothing else written back --
// and that no other block reads what it leaves in the window, since the
// native op skips it.
func segBlockTextCall(body []Instruction, svc []bool, blocks []segSvcBlock, bi, cursor int) (tc segTextCall, ok bool) {
	var rb segRegsBuf
	b := &blocks[bi]
	if len(b.load) != 0 || b.flag >= 0 || len(b.writeBack) > 1 || len(b.insns) < 2 {
		return tc, false
	}
	// Column, SCopys of it, the call, then any SCopys of its result -- an
	// aggregate's argument is copied into the aggregate's own register.
	colOf := map[int]int{}
	strOf := map[int]string{}
	called := false
	for _, in := range b.insns {
		switch {
		case !called && in.Op == OpColumn && in.P1 == cursor:
			colOf[in.P3] = in.P2
		case !called && in.Op == OpSCopy:
			if c, have := colOf[in.P1]; have {
				colOf[in.P2] = c
			} else if v, have := strOf[in.P1]; have {
				strOf[in.P2] = v
			} else {
				return tc, false
			}
		case !called && in.Op == OpString8:
			v, _ := in.P4.(string)
			if _, dup := strOf[in.P2]; dup {
				return tc, false
			}
			strOf[in.P2] = v
		case !called && in.Op == OpFunction:
			name, _ := in.P4.(string)
			c, have := colOf[in.P1]
			if !have {
				return tc, false
			}
			switch r33sFoldIdent(name) {
			case "length":
				tc.op = jit.POpTextLen
			case "unicode":
				tc.op = jit.POpTextUnicode
			case "instr":
				tc.op = jit.POpTextInstr
				needle, have := strOf[in.P1+1]
				if !have || !segInstrNeedle(needle) {
					return tc, false
				}
				tc.pat = []byte(needle)
			default:
				return tc, false
			}
			if nArgs := 1 + min(len(tc.pat), 1); in.P2 != nArgs {
				return tc, false
			}
			tc.col, tc.dst, called = c, in.P3, true
		case called && in.Op == OpSCopy && in.P1 == tc.dst:
			colOf[tc.dst] = tc.col // the earlier result is a window register now
			tc.dst = in.P2
		default:
			return tc, false
		}
	}
	// The result is written back, or read by no one at all (a min()/max()
	// census copy the kernel never consults): the native op writes it either way.
	if !called || (len(b.writeBack) == 1 && b.writeBack[0] != tc.dst) {
		return tc, false
	}
	for r := range strOf {
		colOf[r] = -1
	}
	for obi, ob := range blocks {
		if obi == bi {
			continue
		}
		for _, in := range ob.insns {
			r, _, _, _ := segInsnRegsInto(in, &rb)
			for _, x := range r {
				if _, written := colOf[x]; written {
					return tc, false
				}
			}
		}
	}
	return tc, true
}

// segInstrNeedle reports whether s is a needle POpTextInstr searches for.
func segInstrNeedle(s string) bool {
	if len(s) == 0 || len(s) > 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] == 0 || s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// segVecColumn is column c of s when it is clean TEXT: every row a TEXT
// value, no NULL (so no row predates the column) and no exception -- what a
// text operation in a kernel may read as cells.
func segVecColumn(s *segment, c int) (cells []uint64, heap []byte, ok bool) {
	if c < 0 || c >= len(s.cols) || s.cols[c].phys != PhysText {
		return nil, nil, false
	}
	cells, heap, ok = s.BytesColumn(c)
	return cells, heap, ok && len(cells) >= s.nRows
}

// segBlockWindowPrivate reports whether no other block reads a register block
// bi writes into the window -- what lets a native form skip the block.
func segBlockWindowPrivate(blocks []segSvcBlock, bi int) bool {
	var rb segRegsBuf
	writes := map[int]bool{}
	for _, in := range blocks[bi].insns {
		_, w, _, _ := segInsnRegsInto(in, &rb)
		for _, x := range w {
			writes[x] = true
		}
	}
	for obi, ob := range blocks {
		if obi == bi {
			continue
		}
		for _, in := range ob.insns {
			r, _, _, _ := segInsnRegsInto(in, &rb)
			for _, x := range r {
				if writes[x] {
					return false
				}
			}
		}
	}
	return true
}

// segBlockLike is a block that is exactly "col [NOT] LIKE 'literal'" and the
// If/IfNot on it, reduced to one POpTextMatch: the mode and pattern, and
// whether the branch flag is the match inverted.
type segBlockLike struct {
	col    int
	pat    []byte
	mode   jit.TextMode
	invert bool
	result int // the LIKE's result register: never NULL once it is native
}

// segNullTestOf reports whether block b is exactly one IsNull or NotNull of r.
func segNullTestOf(b *segSvcBlock, r int) bool {
	return len(b.insns) == 1 && (b.insns[0].Op == OpIsNull || b.insns[0].Op == OpNotNull) && b.insns[0].P1 == r
}

// segBlockIsLike recognizes block bi as a LIKE the kernel can test natively,
// given the case rule the program is compiled for (fold: case-insensitive).
// The pattern must be a literal: it is compiled into the machine code.
func segBlockIsLike(blocks []segSvcBlock, bi, cursor int, fold bool) (segBlockLike, bool) {
	var no segBlockLike
	b := &blocks[bi]
	n := len(b.insns)
	if len(b.load) != 0 || b.flag < 0 || len(b.writeBack) != 0 || n < 3 {
		return no, false
	}
	colOf, lit := map[int]int{}, map[int]string{}
	for k, in := range b.insns[:n-2] {
		switch {
		case in.Op == OpColumn && in.P1 == cursor:
			colOf[in.P3] = in.P2
		case in.Op == OpSCopy:
			if c, have := colOf[in.P1]; have {
				colOf[in.P2] = c
			} else if l, have := lit[in.P1]; have {
				lit[in.P2] = l
			} else {
				return no, false
			}
		case in.Op == OpString8:
			lit[in.P2] = in.P4.(string)
		default:
			_ = k
			return no, false
		}
	}
	like, test := b.insns[n-2], b.insns[n-1]
	if esc, _ := like.P4.(int); like.Op != OpLike || esc >= 0 ||
		(test.Op != OpIf && test.Op != OpIfNot) || test.P1 != like.P2 {
		return no, false
	}
	col, okC := colOf[like.P1]
	pat, okP := lit[like.P3]
	if !okC || !okP {
		return no, false
	}
	// Another block may read what this one leaves in the window only to test
	// the LIKE's result for NULL -- the three-valued OR's epilogue -- which
	// the native form answers: over clean TEXT and a literal it is never NULL.
	for obi := range blocks {
		if obi != bi && !segNullTestOf(&blocks[obi], like.P2) {
			only := []segSvcBlock{blocks[bi], blocks[obi]}
			if !segBlockWindowPrivate(only, 0) {
				return no, false
			}
		}
	}
	lp := newLikePlan([]byte(pat))
	if !lp.ok || len(lp.pieces) != 1 || len(lp.pieces[0]) == 0 || len(lp.pieces[0]) > 16 {
		return no, false
	}
	out := segBlockLike{col: col, pat: append([]byte(nil), lp.pieces[0]...), result: like.P2}
	switch {
	case lp.exact:
		out.mode = jit.TextEq
	case lp.head && !lp.tail:
		out.mode = jit.TextPrefix
	case !lp.head && !lp.tail:
		out.mode = jit.TextContains
	default:
		out.mode = jit.TextSuffix
	}
	if fold {
		for i, c := range out.pat {
			if c >= 'A' && c <= 'Z' {
				out.pat[i] = c + 0x20
			}
		}
	}
	// The flag is "the jump is taken": If jumps on a true LIKE, IfNot on a
	// false one, and NOT LIKE turns the match around first.
	out.invert = (like.P5&p5LikeNot != 0) != (test.Op == OpIfNot)
	return out, true
}
