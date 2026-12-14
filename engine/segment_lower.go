package engine

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/samyfodil/musql/internal/jit"
)

// Lowering a compiled VDBE loop body into the JIT's IR. Only values that
// are non-NULL int64 are accepted. Three-valued-logic tests on comparisons
// (which cannot produce NULL for integers) are lowered as never-taken.

// segLowered is a loop body compiled to the program JIT's IR, plus what the
// caller must put in the register file before each run.
type segLowered struct {
	insns []jit.ProgInsn
	// fusable is set as insns is built, when a step is appended right after
	// one jit.Fusable pairs it with: EmitProgram's fusion pass runs only for
	// a program that has such a pair, and costs nothing for one that has not.
	fusable bool
	cols    []int  // table column index for each column slot the program reads
	nullCol []bool // parallel to cols: fill this slot from the NULL INDICATOR, not the value
	consts  []int  // register slot for each constant, parallel to constVals
	cvKind  []bool // true when the constant is a bound parameter rather than a literal
	cvIndex []int  // parameter index (1-based) or the literal value
	nRegs   int
	// agg is the aggregate the loop feeds. Aggregates are answered from the
	// running sum and matched-row count.
	agg     aggKind
	sumReg  int
	rowsReg int // counts matched rows; sum()/avg() answer NULL at 0
	// distinct: the program hands back each row's argument (POpEmitVal) for a
	// DISTINCT aggregate, which segRun finishes from the distinct values.
	distinct bool
	// multi, when set, is every aggregate of a statement computed in this one
	// program, each in registers of its own (segProgSource.lower), and agg is
	// not used.
	multi []segAccSlot
	// zone says the program is one segZoneExtreme answers from a segment's
	// zone map (zoneShaped), found as it is lowered.
	zone bool
	// blocks are the service blocks the body stops for (segment_service.go),
	// indexed by POpService's A; none when the whole body is native.
	blocks []segSvcBlock
	// blockIR is the IR index of each block's POpService.
	blockIR []int
	// textCol marks, parallel to cols, a slot holding a TEXT column's cells
	// (with its heap in ProgArgs.Heap) rather than an int64 block.
	textCol []bool
	// textVar is this body with its text operations native (POpTextLen,
	// POpTextUnicode, POpTextInstr, POpTextMatch), for a segment whose text columns are clean TEXT; nil
	// when it has none.
	textVar *segLowered
	// textFold is the LIKE case rule a POpTextMatch was compiled for (true:
	// case-insensitive); a statement run under the other rule uses the
	// service-only program.
	textFold bool
	textLike bool // a POpTextMatch was lowered, so textFold matters
	// sorted are the IN lists over parameters whose values the caller sorts
	// into registers before the call (seedSorted).
	sorted []segSortedKeys
	// real marks the registers holding REALs (segment_lower_real.go), and
	// realCol, parallel to cols, the slots that are REAL blocks.
	real    map[int]bool
	realCol []bool
	// fAcc says the aggregate accumulates REALs in ProgArgs.FAcc, which
	// orders the run: segments one after another, each from the last's sum.
	fAcc bool
	// exactParams are the parameters a REAL comparison converts, which must
	// be INTEGERs a double holds exactly.
	exactParams []int
	// nullFlag is, for a stored REAL comparison whose result an IsNull or
	// NotNull tests, the register holding whether it was NULL.
	nullFlag map[int]int
	// keyCol marks, parallel to cols, a slot holding a clean TEXT column's
	// keys (segTextKey), and textBounds the registers holding a bound TEXT
	// parameter's.
	keyCol     []bool
	textBounds []segTextBound
}

// segSortedKeys is one IN list over bound parameters: regs take the sorted
// values of lits and of the parameters params.
type segSortedKeys struct {
	regs   []int
	lits   []int64
	params []int
}

// seedSorted writes each list's sorted values into its registers; false when
// a bound value is not an INTEGER, since compiled programs hold int64s.
func (l *segLowered) seedSorted(regs []int64, params []Value) bool {
	for _, g := range l.sorted {
		vals := slices.Clip(g.lits)
		for _, p := range g.params {
			if p < 1 || p > len(params) || params[p-1].Typ != Int {
				return false
			}
			vals = append(vals, params[p-1].I)
		}
		slices.Sort(vals)
		for i, r := range g.regs {
			if r >= len(regs) {
				return false
			}
			regs[r] = vals[i]
		}
	}
	return true
}

// segLowerRegOperands returns the operands of in that name a REGISTER, -1 for
// the slots that do not.
func segLowerRegOperands(in Instruction) [3]int {
	switch in.Op {
	case OpColumn: // P1 cursor, P2 column, P3 destination
		return [3]int{in.P3, -1, -1}
	case OpInteger, OpVariable: // P1 value / parameter index, P2 destination
		return [3]int{in.P2, -1, -1}
	case OpGt, OpGe, OpLt, OpLe, OpEq, OpNe: // P1, P2 operands; P3 destination in store form
		return [3]int{in.P1, in.P2, in.P3}
	case OpIfNot, OpIf, OpIsNull, OpNotNull: // P1 register, P2 jump address
		return [3]int{in.P1, -1, -1}
	case OpNot, OpSCopy, OpNegative: // P1 source, P2 destination
		return [3]int{in.P1, in.P2, -1}
	case OpAdd, OpSubtract, OpMultiply, OpDivide, OpRemainder, OpBitAnd, OpBitOr, OpShiftLeft, OpShiftRight: // r[P3] = r[P2] op r[P1]
		return [3]int{in.P1, in.P2, in.P3}
	case OpNull: // P1 destination
		return [3]int{in.P1, -1, -1}
	case OpReal: // P2 destination
		return [3]int{in.P2, -1, -1}
	case OpFunction: // P1 first argument (P1+1 a second), P3 destination
		if segLowerableFunc(in) || segIsMathCall(in) {
			ops := [3]int{in.P1, in.P3, -1}
			switch in.P2 {
			case 0:
				ops[0] = -1
			case 2:
				ops[2] = in.P1 + 1
			}
			return ops
		}
	case OpInList: // P1 operand, P2 destination, P3 the keys' flag
		return [3]int{in.P1, in.P2, in.P3}
	case OpCast: // renamed (segRenameCasts): P1 source, P2 destination
		if in.P3 == segCastRenamed {
			return [3]int{in.P1, in.P2, -1}
		}
	}
	return [3]int{-1, -1, -1} // OpGoto and anything the switch will refuse
}

// segNullTestedOnly reports, per register, whether every instruction that
// reads it is OpIsNull or OpNotNull (so it can hold the NULL INDICATOR
// instead of the value). Conservative: unfamiliar instructions disqualify a register.
func segNullTestedOnly(body []Instruction) map[int]bool {
	loads := map[int]int{}  // register -> how many OpColumns write it
	writes := map[int]int{} // register -> how many instructions write it at all
	reads := map[int]int{}  // register -> reads that are NOT a null test
	for _, in := range body {
		for _, r := range segLowerRegOperands(in) {
			if r >= 0 {
				reads[r]++
			}
		}
		switch in.Op {
		case OpColumn:
			loads[in.P3]++
			writes[in.P3]++
			reads[in.P3]-- // its own destination is not a read
		case OpIsNull, OpNotNull:
			reads[in.P1]-- // a null test does not read the VALUE
		case OpInteger, OpVariable, OpNot, OpSCopy, OpNegative, OpNull, OpReal:
			writes[in.P2]++
			reads[in.P2]--
		case OpAdd, OpSubtract, OpMultiply, OpDivide, OpRemainder, OpBitAnd, OpBitOr, OpShiftLeft, OpShiftRight:
			writes[in.P3]++
			reads[in.P3]--
		case OpFunction:
			if segLowerableFunc(in) || segIsMathCall(in) {
				writes[in.P3]++
				reads[in.P3]--
			}
		case OpCast:
			if in.P3 == segCastRenamed {
				writes[in.P2]++
				reads[in.P2]--
			}
		case OpGt, OpGe, OpLt, OpLe, OpEq, OpNe:
			if store, _ := segCompareLowerable(in.P5); store {
				writes[in.P3]++
				reads[in.P3]--
			}
		}
	}
	out := map[int]bool{}
	for r, n := range loads {
		if n == 1 && writes[r] == 1 && reads[r] <= 0 {
			out[r] = true
		}
	}
	return out
}

// add appends steps to the program, noting a fusable pair (segLowered.fusable)
// with one comparison against the step before each.
func (l *segLowered) add(ins ...jit.ProgInsn) {
	for _, in := range ins {
		if n := len(l.insns); n > 0 && jit.Fusable(l.insns[n-1], in) {
			l.fusable = true
		}
		l.insns = append(l.insns, in)
	}
}

// segAccSlot is one aggregate of a program that computes several: its
// accumulator register (POpRAccCount, POpRAccSum, POpRAccMin, POpRAccMax) and
// its row counter, -1 for the number of rows the run read.
type segAccSlot struct {
	agg       aggKind
	acc, rows int
}

// clone copies a lowered body so several aggregates can share it, each
// appending its own terminal accumulate. The slices are copied rather than
// aliased: appending to two clones of one backing array would have the second
// aggregate's accumulate overwrite the first's.
func (l *segLowered) clone() *segLowered {
	out := *l
	out.insns = append([]jit.ProgInsn(nil), l.insns...)
	out.cols = append([]int(nil), l.cols...)
	out.nullCol = append([]bool(nil), l.nullCol...)
	out.consts = append([]int(nil), l.consts...)
	out.cvKind = append([]bool(nil), l.cvKind...)
	out.cvIndex = append([]int(nil), l.cvIndex...)
	out.blockIR = append([]int(nil), l.blockIR...)
	out.textCol = append([]bool(nil), l.textCol...)
	out.sorted = slices.Clip(l.sorted)
	out.realCol = append([]bool(nil), l.realCol...)
	out.keyCol = slices.Clip(l.keyCol)
	out.textBounds = slices.Clip(l.textBounds)
	out.exactParams = slices.Clip(l.exactParams)
	if l.textVar != nil {
		out.textVar = l.textVar.clone()
	}
	return &out
}

// segLowerBody compiles the instructions of a scan loop body for the column
// and parameter kinds given (nil: every one an INTEGER), or reports false
// when it contains an opcode this does not model.
func segLowerBody(body []Instruction, base int, cursor int, aggAt int, kinds *segKinds) (*segLowered, bool) {
	return segLowerBodyLive(body, base, cursor, aggAt, kinds, nil)
}

// segLowerBodyLive is segLowerBody for a body whose registers live are read
// after it, by IR the caller adds: a service block that writes one writes it
// back to the kernel.
func segLowerBodyLive(body []Instruction, base int, cursor int, aggAt int, kinds *segKinds, live []int) (*segLowered, bool) {
	out, ok := segLowerBodyWith(body, base, cursor, aggAt, false, false, kinds, live)
	if !ok || len(out.blocks) == 0 {
		return out, ok
	}
	// LIKE's default rule is case-insensitive; that is the program compiled.
	if tv, tok := segLowerBodyWith(body, base, cursor, aggAt, true, true, kinds, live); tok && len(tv.textCol) > 0 && slices.Contains(tv.textCol, true) {
		out.textVar = tv
	}
	return out, ok
}

// segLowerBodyWith is segLowerBody, with text operations lowered natively when
// text is set: a block computing length(), unicode() or instr() of a column
// becomes POpTextLen, POpTextUnicode or POpTextInstr over that column's cells,
// with the block kept right after it as the fallback for a cell the op does
// not answer. Only valid over a segment whose column is
// clean TEXT, so it is a second program beside the first, not a replacement.
func segLowerBodyWith(body []Instruction, base int, cursor int, aggAt int, text, textFold bool, kinds *segKinds, live []int) (*segLowered, bool) {
	var rb segRegsBuf
	// AN OpNull ON A PATH THAT RUNS REFUSES THE WHOLE BODY, and modelling NULL
	// any more cleverly than that is how this went wrong before.
	//
	// "col = NULL" and "col = 0" compile to STRUCTURALLY IDENTICAL programs --
	// Column, then Null or Integer into the same register, then Eq -- so a NULL
	// literal is a value the comparison reads, not an unreachable epilogue. This
	// lowering once wrote it as the constant zero, which silently turned every
	// "col op NULL" into "col op 0": slt's index/random/scale1000_slt_good_5
	// answered COUNT(*) = 1000 where C SQLite answers 0. It also wrote that zero
	// to the wrong register (OpNull's destination is P2, not P1).
	//
	// So NULL is never given a value here. What IS admitted is an OpNull no
	// lowered path can reach: the NULL arm of the three-valued epilogue OR and
	// IN compile into, which only an OpIsNull or a not-taken OpNotNull leads to
	// -- and no value in a compiled program is NULL, so neither branches there.
	// Each OpNull lowers to a marker, and after the jumps are resolved a walk of
	// the lowered control flow from the entry refuses the body if any marker
	// is reached. "col = NULL" reaches its OpNull on the straight-line path and
	// is refused exactly as before.
	body = segRenameCasts(body, base)
	out := &segLowered{}
	colSlot := map[int]int{}         // table column -> program column slot
	irOf := make([]int, len(body)+1) // body index -> IR index
	var irJumps [][2]int             // POpJumps whose target is already an IR index
	neverNull := map[int]bool{}      // registers a native text op leaves never NULL
	maxReg := 0
	// One register the lowering owns, above anything the program names, for a
	// comparison whose result the VDBE never stored.
	//
	// It must be derived from the operands that ARE registers, which is why
	// this asks per opcode instead of scanning P1/P2/P3 blindly. Doing that
	// read OpInteger's P1 -- the literal VALUE -- as a register number, so
	// "WHERE v > 500000" sized the register file at 500,003 slots and
	// segSelectRows allocated 4MB of it per segment per query. The same
	// arithmetic on a literal near the int32 ceiling asks for 16GB, which is
	// the never-panic invariant one allocation away from failing.
	scratchReg := 0
	for _, in := range body {
		for _, r := range segLowerRegOperands(in) {
			if r >= scratchReg {
				scratchReg = r + 1
			}
		}
	}
	// WHICH REGISTERS ONLY EVER GET NULL-TESTED.
	//
	// A column loaded as its NULL INDICATOR is a 0/1, not the column's value,
	// so a register holding one may be read by OpIsNull and OpNotNull and by
	// nothing else. This proves that first, over the whole body, because the
	// OpColumn that loads the register comes BEFORE the tests that constrain it
	// and the decision has to be made at the load.
	nullOnly := segNullTestedOnly(body)
	real, okReal := segRegReals(body, cursor, kinds, nullOnly)
	if !okReal {
		return nil, false
	}
	out.real = real
	lits, params := segIntSources(body)
	keyCmps, keyLoads, keyBounds := segTextKeyCmps(body, cursor, kinds.textKey)
	// Instructions with no native form run in service blocks. A register a
	// block reads holds a VALUE, never a NULL indicator.
	svc := segClassifyServices(body, cursor, func(in Instruction) bool {
		if keyCmps[[4]int{int(in.Op), in.P1, in.P2, in.P3}] {
			return true
		}
		if segRealOp(in, real) {
			return segRealNative(in, cursor, real, lits, params)
		}
		return segNativeLowerable(in, cursor)
	})
	if svc == nil {
		return nil, false
	}
	for i, in := range body {
		if svc[i] {
			r, _, _, _ := segInsnRegsInto(in, &rb)
			for _, x := range r {
				delete(nullOnly, x)
			}
		}
	}
	var nullMarks []int // IR indices of OpNull markers
	note := func(r int) {
		if r+1 > maxReg {
			maxReg = r + 1
		}
	}
	blocks, blockAt := segBuildBlocks(body, svc, base, scratchReg+1)
	segBlockHomes(body, svc, blocks, live)
	segFuseCall(blocks)
	for _, b := range blocks {
		for _, x := range append(append([]int(nil), b.load...), b.writeBack...) {
			note(x)
		}
		if b.flag >= 0 {
			note(b.flag)
		}
	}
	out.blocks = blocks
	// Registers past the blocks' flags, for an IN list's constant and its
	// parameters (addInList).
	nextReg, constReg := scratchReg+1+len(blocks), -1

	for i, in := range body {
		irOf[i] = len(out.insns)
		if !svc[i] && segRealOp(in, real) {
			done, ok := out.lowerReal(body, i, base, &nextReg, scratchReg, lits, params, note)
			if !ok {
				return nil, false
			}
			if done {
				continue
			}
		}
		if svc[i] {
			// Run by its block: the block's first instruction stops the
			// kernel for it, and a block ending in a jump branches on the flag
			// it leaves. Nothing branches into the middle of a block.
			if bi := blockAt[i]; bi >= 0 {
				if t := blocks[bi].insns[0]; text && neverNull[t.P1] && segNullTestOf(&blocks[bi], t.P1) {
					// A null test of a native LIKE's result: never NULL, so
					// IsNull is never taken and NotNull always is.
					if t.Op == OpNotNull {
						out.add(jit.ProgInsn{Op: jit.POpJump, A: t.P2 - base})
					}
					continue
				}
				if lk, isLike := segBlockIsLike(blocks, bi, cursor, textFold); text && isLike && len(out.cols) < jit.MaxProgCols {
					// POpTextMatch decides the block's flag (inverted for NOT
					// LIKE / IfNot); then past the block to its own branch.
					slot := len(out.cols)
					out.cols = append(out.cols, lk.col)
					out.nullCol = append(out.nullCol, false)
					for len(out.textCol) < slot {
						out.textCol = append(out.textCol, false)
					}
					out.textCol = append(out.textCol, true)
					out.textFold, out.textLike = textFold, true
					neverNull[lk.result] = true
					flag := blocks[bi].flag
					note(flag)
					at := len(out.insns)
					out.add(jit.ProgInsn{Op: jit.POpTextMatch, A: flag, B: slot, C: jit.ProgNextRow,
						Pat: lk.pat, Mode: lk.mode, Fold: textFold})
					if lk.invert {
						out.add(jit.ProgInsn{Op: jit.POpNot, A: flag, B: flag})
					}
					j := len(out.insns)
					out.add(jit.ProgInsn{Op: jit.POpJump})
					// over the POpService to the flag's POpJumpIfNotZero
					irJumps = append(irJumps, [2]int{j, j + 2})
					_ = at
				} else if tc, isText := segBlockTextCall(body, svc, blocks, bi, cursor); text && isText && len(out.cols) < jit.MaxProgCols {
					// POpTextLen, POpTextUnicode or POpTextInstr; on success
					// jump past the block; the block itself is the fallback
					// for a cell the op does not answer. Both targets
					// are IR indices, patched after the jump resolution below,
					// which reads every jump as a program address.
					slot := len(out.cols)
					out.cols = append(out.cols, tc.col)
					out.nullCol = append(out.nullCol, false)
					for len(out.textCol) < slot {
						out.textCol = append(out.textCol, false)
					}
					out.textCol = append(out.textCol, true)
					note(tc.dst)
					at := len(out.insns)
					out.add(
						jit.ProgInsn{Op: tc.op, A: tc.dst, B: slot, C: at + 2, Pat: tc.pat},
						jit.ProgInsn{Op: jit.POpJump})
					irJumps = append(irJumps, [2]int{at + 1, at + 3})
				}
				out.blockIR = append(out.blockIR, len(out.insns))
				out.add(jit.ProgInsn{Op: jit.POpService, A: bi})
				if blk := blocks[bi]; blk.flag >= 0 {
					last := blk.insns[len(blk.insns)-1]
					out.add(jit.ProgInsn{Op: jit.POpJumpIfNotZero, A: last.P2 - base, B: blk.flag})
				}
			}
			continue
		}
		switch in.Op {
		case OpColumn:
			if in.P1 != cursor {
				return nil, false
			}
			asNull := nullOnly[in.P3] || kinds.null(in.P2)
			asKey := keyLoads[in.P3]
			// The value slot and the indicator slot for one column are
			// DIFFERENT slots, so the key carries which is wanted. "WHERE v > 0
			// AND v IS NULL" would otherwise reuse one for both. A TEXT key is
			// a third.
			key := in.P2
			switch {
			case asKey:
				key = -1<<30 - in.P2
			case asNull:
				key = ^in.P2
			}
			slot, ok := colSlot[key]
			if !ok {
				if len(out.cols) >= jit.MaxProgCols {
					return nil, false
				}
				slot = len(out.cols)
				colSlot[key] = slot
				out.cols = append(out.cols, in.P2)
				out.nullCol = append(out.nullCol, asNull)
				for len(out.realCol) < slot {
					out.realCol = append(out.realCol, false)
				}
				out.realCol = append(out.realCol, !asNull && !asKey && kinds.col(in.P2))
				if asKey {
					for len(out.keyCol) < slot {
						out.keyCol = append(out.keyCol, false)
					}
					out.keyCol = append(out.keyCol, true)
				}
			}
			note(in.P3)
			out.add(jit.ProgInsn{Op: jit.POpLoadCol, A: in.P3, B: slot})
		case OpInteger:
			note(in.P2)
			out.add(jit.ProgInsn{Op: jit.POpSetConst, A: in.P2, B: in.P1})
		case OpVariable:
			// The value is not known until the statement runs, so the caller
			// writes it into this register and the program just reads it. That
			// is also what makes one compiled program reusable across bindings.
			note(in.P2)
			if keyBounds[in.P2] {
				out.textBounds = append(out.textBounds, segTextBound{reg: in.P2, param: in.P1})
				break
			}
			out.consts = append(out.consts, in.P2)
			out.cvKind = append(out.cvKind, true)
			out.cvIndex = append(out.cvIndex, in.P1)
		case OpGt, OpGe, OpLt, OpLe, OpEq, OpNe:
			cond, ok := jitCondOfOpcode(in.Op)
			if !ok {
				return nil, false
			}
			store, okP5 := segCompareLowerable(in.P5)
			if keyCmps[[4]int{int(in.Op), in.P1, in.P2, in.P3}] {
				// Keys order as the TEXT values do (segment_text_key.go).
				store, okP5 = in.P5&p5StoreP2 != 0, true
			}
			if !okP5 {
				return nil, false
			}
			if store {
				// "r[P3] <op> r[P1] -> r[P2]".
				note(in.P2)
				out.add(jit.ProgInsn{
					Op: jit.POpCmp, A: in.P2, B: in.P3, C: in.P1, Cond: cond})
				break
			}
			// The JUMP form: no p5StoreP2, so the comparison branches to P2 on
			// a true result rather than storing one. An IN list is a chain of
			// these, which is why treating every comparison as a store would
			// not merely miss the shape -- it would answer it wrongly.
			scratch := scratchReg
			out.add(
				jit.ProgInsn{Op: jit.POpCmp, A: scratch, B: in.P3, C: in.P1, Cond: cond},
				jit.ProgInsn{Op: jit.POpJumpIfNotZero, A: in.P2 - base, B: scratch})
		case OpIfNot, OpIf:
			op := jit.POpJumpIfZero
			if in.Op == OpIf {
				op = jit.POpJumpIfNotZero
			}
			out.add(jit.ProgInsn{
				Op: op, A: in.P2 - base, B: in.P1})
		case OpGoto:
			out.add(jit.ProgInsn{Op: jit.POpJump, A: in.P2 - base})
		case OpIsNull:
			if f, ok := out.nullFlag[in.P1]; ok {
				out.add(jit.ProgInsn{Op: jit.POpJumpIfNotZero, A: in.P2 - base, B: f})
				break
			}
			if nullOnly[in.P1] {
				// A REAL test, over the indicator block: jump when it is 1.
				out.add(jit.ProgInsn{
					Op: jit.POpJumpIfNotZero, A: in.P2 - base, B: in.P1})
				break
			}
			// Never taken: see the file comment. Emitted as nothing at all, so
			// the IR index still maps for any jump that targets it.
		case OpNotNull:
			if f, ok := out.nullFlag[in.P1]; ok {
				out.add(jit.ProgInsn{Op: jit.POpJumpIfZero, A: in.P2 - base, B: f})
				break
			}
			if nullOnly[in.P1] {
				// The mirror: jump when the indicator is 0.
				out.add(jit.ProgInsn{
					Op: jit.POpJumpIfZero, A: in.P2 - base, B: in.P1})
				break
			}
			// ALWAYS taken, the mirror of OpIsNull: no value in a compiled
			// program can be NULL. An IN list compiles to a chain of these, so
			// lowering it as an unconditional jump is what admits
			// "k IN (1,3,5)" -- the equality tests it guards are the real work
			// and they are already lowerable.
			out.add(jit.ProgInsn{Op: jit.POpJump, A: in.P2 - base})
		case OpNot:
			note(in.P2)
			out.add(jit.ProgInsn{Op: jit.POpNot, A: in.P2, B: in.P1})
		case OpAdd, OpSubtract, OpMultiply, OpRemainder:
			// The VDBE's arithmetic is "r[P3] = r[P2] <op> r[P1]" -- the RIGHT
			// operand is P1 (vdbe_op.go's own note), which is why the operands
			// look reversed here. A remainder by zero is NULL in SQL; POpRem
			// flags it like an overflow and the VDBE answers instead.
			var pop jit.POp
			switch in.Op {
			case OpAdd:
				pop = jit.POpAdd
			case OpSubtract:
				pop = jit.POpSub
			case OpRemainder:
				pop = jit.POpRem
			default:
				pop = jit.POpMul
			}
			note(in.P3)
			out.add(jit.ProgInsn{Op: pop, A: in.P3, B: in.P2, C: in.P1})
		case OpShiftLeft, OpShiftRight:
			// The same operand order: r[P2] shifted by r[P1]. An amount
			// outside 0..63 the VDBE answers.
			pop := jit.POpShl
			if in.Op == OpShiftRight {
				pop = jit.POpShr
			}
			note(in.P3)
			out.add(jit.ProgInsn{Op: pop, A: in.P3, B: in.P2, C: in.P1})
		case OpFunction:
			// The builtin abs() of one argument, which over an int64 is |x|;
			// abs(MinInt64) is SQLite's overflow error, which POpAbs flags so
			// the VDBE answers (and raises it). Any other call is refused below.
			if !segLowerableFunc(in) {
				return nil, false
			}
			note(in.P3)
			out.add(jit.ProgInsn{Op: jit.POpAbs, A: in.P3, B: in.P1})
		case OpNegative:
			// -v as 0 - v. OpNegative's own doc note says a subtraction is NOT
			// equivalent because it does not preserve IEEE negative zero -- and
			// that is a FLOAT fact. Every value in a compiled program is an
			// int64, where -0 is 0, so the rewrite is exact here and nowhere
			// else. POpSub already flags the one integer case that overflows,
			// 0 - MinInt64, which declines the whole program to the VDBE.
			note(scratchReg)
			note(in.P2)
			out.add(
				jit.ProgInsn{Op: jit.POpSetConst, A: scratchReg, B: 0},
				jit.ProgInsn{Op: jit.POpSub, A: in.P2, B: scratchReg, C: in.P1})
		case OpBitAnd, OpBitOr:
			// "r[P3] = r[P2] OP r[P1]", the same reversed-operand convention
			// the arithmetic opcodes use. POpAnd/POpOr emit a full 64-bit
			// AND/OR, so although the IR introduced them for the 0/1 results of
			// POpCmp they ARE the bitwise operators -- no new machine code.
			//
			// bitwiseBinaryValue casts a non-integer operand to integer first;
			// here every operand already is one, so no affinity step is lost.
			// Neither operator can overflow.
			pop := jit.POpAnd
			if in.Op == OpBitOr {
				pop = jit.POpOr
			}
			note(in.P3)
			out.add(jit.ProgInsn{Op: pop, A: in.P3, B: in.P2, C: in.P1})
		case OpNull:
			// A NULL only If and IfNot read is the value they treat as NULL:
			// the three-valued AND and OR store theirs this way.
			if ans, tested, ok := segNullReaders(body, i, in.P2); ok && !tested && in.P3 <= in.P2 {
				note(in.P2)
				out.add(jit.ProgInsn{Op: jit.POpSetConst, A: in.P2, B: int(ans)})
				break
			}
			// Otherwise a marker, proven unreachable below or the body is
			// refused. It writes the lowering's scratch register, never a
			// register the program reads.
			note(scratchReg)
			nullMarks = append(nullMarks, len(out.insns))
			out.add(jit.ProgInsn{Op: jit.POpSetConst, A: scratchReg, B: 0})
		case OpSCopy:
			note(in.P2)
			out.add(jit.ProgInsn{Op: jit.POpLoadReg, A: in.P2, B: in.P1})
		case OpCast:
			// An INTEGER cast to INTEGER is itself (segCastNative).
			note(in.P2)
			out.add(jit.ProgInsn{Op: jit.POpLoadReg, A: in.P2, B: in.P1})
		case OpInList:
			plan, _ := in.P4.(*inListPlan)
			ints, params, ok := plan.nativeKeys()
			if !ok {
				return nil, false
			}
			if constReg < 0 {
				constReg = nextReg
				nextReg++
			}
			// A list with parameters is searched in registers the caller
			// fills with its values, sorted.
			var keyRegs []int
			if len(params) > 0 {
				keyRegs = make([]int, len(ints)+len(params))
				for k := range keyRegs {
					keyRegs[k] = nextReg
					nextReg++
				}
				out.sorted = append(out.sorted, segSortedKeys{regs: keyRegs, lits: ints, params: params})
			}
			note(in.P2)
			note(scratchReg)
			note(nextReg - 1)
			out.addInList(in.P1, in.P2, scratchReg, constReg, ints, keyRegs, &irJumps)
		default:
			return nil, false
		}
	}
	irOf[len(body)] = len(out.insns)

	// Resolve jump targets from PROGRAM addresses to IR indices. A jump to the
	// body's end (aggAt) keeps the row: a WHERE's OR leaves for it once an arm
	// is true. A jump anywhere else outside the body skips the row, and only
	// one such address, the loop's Next, may mean that: a body cut inside an
	// OR has a true arm's jump past its end that keeps the row, so it is
	// refused.
	skip, skipSeen := 0, false
	resolved := make(map[int]bool, len(irJumps))
	for _, j := range irJumps {
		resolved[j[0]] = true
	}
	for i := range out.insns {
		if resolved[i] {
			continue
		}
		switch out.insns[i].Op {
		case jit.POpJump, jit.POpJumpIfZero, jit.POpJumpIfNotZero:
			t := out.insns[i].A
			if t == len(body) && base+t == aggAt {
				out.insns[i].A = irOf[t]
				continue
			}
			if t < 0 || t >= len(body) {
				if skipSeen && t != skip {
					return nil, false
				}
				skip, skipSeen = t, true
				out.insns[i].A = jit.ProgNextRow
				continue
			}
			out.insns[i].A = irOf[t]
		}
	}
	for _, j := range irJumps {
		out.insns[j[0]].A = j[1]
	}
	for len(out.textCol) < len(out.cols) {
		out.textCol = append(out.textCol, false)
	}
	for len(out.realCol) < len(out.cols) {
		out.realCol = append(out.realCol, false)
	}
	for bi := range out.blocks {
		out.blocks[bi].real = real
	}
	if len(nullMarks) > 0 {
		reach := segLoweredReachable(out.insns)
		for _, at := range nullMarks {
			if reach[at] {
				return nil, false
			}
		}
	}
	if scratchReg+1 > maxReg {
		maxReg = scratchReg + 1
	}
	out.nRegs = maxReg + 1
	return out, true
}

// addInList lowers OpInList over integers: r[dst] = 1 when r[x] is a key, by a
// tree of comparisons. The keys are ints, or with keyRegs the sorted registers
// seedSorted fills. tmp holds each comparison and con each constant.
func (l *segLowered) addInList(x, dst, tmp, con int, ints []int64, keyRegs []int, jumps *[][2]int) {
	var found, missed []int
	test := func(cond jit.Cond, r int) int {
		l.add(jit.ProgInsn{Op: jit.POpCmp, A: tmp, B: x, C: r, Cond: cond})
		l.add(jit.ProgInsn{Op: jit.POpJumpIfNotZero, B: tmp})
		return len(l.insns) - 1
	}
	key := func(i int) int {
		if keyRegs != nil {
			return keyRegs[i]
		}
		l.add(jit.ProgInsn{Op: jit.POpSetConst, A: con, B: int(ints[i])})
		return con
	}
	var tree func(lo, hi int)
	tree = func(lo, hi int) {
		if hi-lo <= 3 {
			for i := lo; i < hi; i++ {
				found = append(found, test(jit.CondE, key(i)))
			}
			missed = append(missed, len(l.insns))
			l.add(jit.ProgInsn{Op: jit.POpJump})
			return
		}
		mid := (lo + hi) / 2
		r := key(mid)
		below := test(jit.CondL, r)
		found = append(found, test(jit.CondE, r))
		tree(mid+1, hi)
		*jumps = append(*jumps, [2]int{below, len(l.insns)})
		tree(lo, mid)
	}
	n := len(ints)
	if keyRegs != nil {
		n = len(keyRegs)
	}
	tree(0, n)
	yes := len(l.insns)
	l.add(jit.ProgInsn{Op: jit.POpSetConst, A: dst, B: 1}, jit.ProgInsn{Op: jit.POpJump})
	no := len(l.insns)
	l.add(jit.ProgInsn{Op: jit.POpSetConst, A: dst, B: 0})
	for _, j := range found {
		*jumps = append(*jumps, [2]int{j, yes})
	}
	for _, j := range missed {
		*jumps = append(*jumps, [2]int{j, no})
	}
	*jumps = append(*jumps, [2]int{no - 1, len(l.insns)})
}

// segLoweredReachable marks every IR instruction some path from the entry can
// execute. It follows jumps and fall-through, and it is path-sensitive about
// registers set by POpSetConst: a branch on a register whose value is known on
// that path takes only the edge the value selects. That is what proves the
// NULL arm of an IN list dead -- it hangs off a flag the list sets to 0 and
// sets to 1 only on a NotNull branch no compiled value takes. Every other write
// makes a register unknown, so the walk never assumes more than the code says.
// A body too branchy to finish within the step budget reports every
// instruction reachable, which refuses it.
func segLoweredReachable(insns []jit.ProgInsn) []bool {
	seen := make([]bool, len(insns))
	type state struct {
		at    int
		known map[int]int64
	}
	key := func(st state) string {
		b := make([]byte, 0, 16+len(st.known)*12)
		b = append(b, fmt.Sprint(st.at, ":")...)
		regs := make([]int, 0, len(st.known))
		for r := range st.known {
			regs = append(regs, r)
		}
		slices.Sort(regs)
		for _, r := range regs {
			b = append(b, fmt.Sprint(r, "=", st.known[r], ";")...)
		}
		return string(b)
	}
	visited := map[string]bool{}
	work := []state{{at: 0, known: map[int]int64{}}}
	for steps := 0; len(work) > 0; steps++ {
		if steps > 1<<14 {
			for i := range seen {
				seen[i] = true
			}
			return seen
		}
		st := work[len(work)-1]
		work = work[:len(work)-1]
		if st.at < 0 || st.at >= len(insns) {
			continue
		}
		k := key(st)
		if visited[k] {
			continue
		}
		visited[k] = true
		seen[st.at] = true
		in := insns[st.at]
		next := func(at int, known map[int]int64) { work = append(work, state{at, known}) }
		switch in.Op {
		case jit.POpJump:
			if in.A != jit.ProgNextRow {
				next(in.A, st.known)
			}
			continue
		case jit.POpJumpIfZero, jit.POpJumpIfNotZero:
			v, ok := st.known[in.B]
			taken := ok && (v == 0) == (in.Op == jit.POpJumpIfZero)
			if (!ok || taken) && in.A != jit.ProgNextRow {
				next(in.A, st.known)
			}
			if !ok || !taken {
				next(st.at+1, st.known)
			}
			continue
		case jit.POpSkipIfZero:
			next(st.at+1, st.known)
			continue
		}
		known := st.known
		switch in.Op {
		case jit.POpSetConst:
			known = maps.Clone(known)
			known[in.A] = int64(in.B)
		case jit.POpLoadCol, jit.POpLoadReg, jit.POpCmp, jit.POpAnd, jit.POpOr,
			jit.POpNot, jit.POpAdd, jit.POpSub, jit.POpMul, jit.POpRem, jit.POpAbs,
			jit.POpShl, jit.POpShr,
			jit.POpI2F, jit.POpF2I, jit.POpFAdd, jit.POpFSub, jit.POpFMul, jit.POpFDiv, jit.POpFCmp,
			jit.POpFIsNull, jit.POpFAbs, jit.POpMath:
			if _, ok := known[in.A]; ok {
				known = maps.Clone(known)
				delete(known, in.A)
			}
		}
		next(st.at+1, known)
	}
	return seen
}

// jitCondOfOpcode maps a VDBE comparison opcode to the JIT's condition.
func jitCondOfOpcode(op OpCode) (jit.Cond, bool) {
	switch op {
	case OpGt:
		return jit.CondG, true
	case OpGe:
		return jit.CondGE, true
	case OpLt:
		return jit.CondL, true
	case OpLe:
		return jit.CondLE, true
	case OpEq:
		return jit.CondE, true
	case OpNe:
		return jit.CondNE, true
	}
	return 0, false
}

// segCompareLowerable reports whether a comparison's P5 flags describe one this
// can compile, and whether it STORES its result or jumps.
//
// The affinity bits are accepted only where they cannot change the answer
// between two integers:
//
//   - affNone and affNumeric and affInteger are no-ops on integers.
//   - affText would STRINGIFY both operands, which is a different ordering
//     entirely ('10' < '9').
//   - affReal would compare them as floats, which differs from an integer
//     comparison above 2^53 -- the kind of gap that is invisible in a test with
//     small numbers and wrong in production.
//
// p5JumpIfNull and p5NullEq are refused outright. Nothing in a compiled program
// is NULL so they should never fire, but they encode IS / IS NOT semantics and
// accepting a flag on the grounds that it cannot matter is how it comes to
// matter.
func segCompareLowerable(p5 uint16) (store bool, ok bool) {
	if p5&(p5JumpIfNull|p5NullEq) != 0 {
		return false, false
	}
	switch affinity(p5 & p5AffMask) {
	case affNone, affNumeric, affInteger:
	default:
		return false, false
	}
	return p5&p5StoreP2 != 0, true
}

// segLowerableFunc reports whether in is a call the program JIT has an
// instruction for: today the builtin abs() of one argument. The name alone
// identifies it: RegisterFunction refuses a built-in name, so no application
// function can be called abs.
func segLowerableFunc(in Instruction) bool {
	name, ok := in.P4.(string)
	return ok && in.P2 == 1 && strings.EqualFold(name, "abs")
}
