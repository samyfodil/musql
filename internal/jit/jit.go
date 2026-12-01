// Package jit emits and executes machine code at runtime: x86-64 or AArch64.
// The JIT is the second sanctioned execution path (after the VDBE).
//
// Architecture rules (load-bearing, not stylistic):
//
//   - one pointer in, at a fixed offset layout (Args). Generated code reaches
//     everything through it, so the ABI is a struct rather than a calling
//     convention;
//   - every address in Args is a real Go pointer, never a uintptr, because the
//     GC scans this struct through callKernel's signature. A uintptr is
//     invisible to it and the slice behind it could be collected mid-kernel;
//   - Args is APPEND-ONLY. Generated code addresses fields by byte offset, so
//     inserting one silently repoints every load in every kernel;
//   - generated code makes no Go call and grows no stack, which is what lets
//     the trampoline be NOSPLIT -- and is also why a kernel cannot be
//     async-preempted, so each one must be bounded work;
//   - the goroutine's register is never touched: R14 on amd64, X28 on arm64.
//     Go pins g there, and a kernel that clobbered it corrupts g, which does
//     not fail near its cause. arm64 additionally leaves X27 (the assembler's
//     temporary) and X18 (darwin's platform register) alone.
package jit

import (
	"strconv"
	"unsafe"

	"github.com/samyfodil/musql/internal/fir"
)

// Args is the single struct a generated kernel reads, at fixed byte offsets.
// APPEND ONLY -- see the package comment.
type Args struct {
	A   unsafe.Pointer // first column block                 (offset 0)
	C   unsafe.Pointer // second column block, or nil        (offset 8)
	N   int64  // rows                                (offset 16)
	XA  int64  // first comparison constant           (offset 24)
	XC  int64  // second comparison constant          (offset 32)
	Out unsafe.Pointer // where the kernel writes its answer  (offset 40)
	// EmitFilterSumSIMD only: the column summed over matching rows, and where
	// the number of matching rows goes (Out receives the sum).
	V    unsafe.Pointer // (offset 48)
	Out2 unsafe.Pointer // (offset 56)
}

// Byte offsets of Args' fields, asserted by TestArgsLayout. Generated code uses
// these numbers directly.
const (
	OffA   = 0
	OffC   = 8
	OffN   = 16
	OffXA  = 24
	OffXC  = 32
	OffOut = 40
	OffV    = 48
	OffOut2 = 56
)

// Cond is a condition code. Its numeric values are x86 Jcc nibbles, which is an
// accident of which architecture was written first -- nothing outside an
// encoder may depend on them, and asm_arm64.go's armCond is the translation
// that keeps that true.
type Cond uint8

const (
	CondE  Cond = 0x4 // ==
	CondNE Cond = 0x5 // !=
	CondL  Cond = 0xC // <   signed
	CondGE Cond = 0xD // >=  signed
	CondLE Cond = 0xE // <=  signed
	CondG  Cond = 0xF // >   signed
)

// condOverflow is x86's OF condition (the 0 nibble), used only by SETO after an
// ADD. It is not part of the portable Cond set -- no comparison produces it and
// arm64's armCond has no case for it -- so it lives here with that stated
// rather than sitting in the enum looking like an ordering.
const condOverflow Cond = 0x0

// condSign is x86's SF condition, used only by CMOVS in POpAbs.
const condSign Cond = 0x8

// Negate returns the condition that is true exactly when c is false, which is
// what a filter loop jumps on: "skip this row unless it matches".
func (c Cond) Negate() Cond {
	switch c {
	case CondE:
		return CondNE
	case CondNE:
		return CondE
	case CondL:
		return CondGE
	case CondGE:
		return CondL
	case CondLE:
		return CondG
	default:
		return CondLE
	}
}

// ---- The PROGRAM JIT: machine code for a compiled loop body, not a fixed
// kernel.
//
// EmitFilterCount and EmitFilterCountSIMD each answer ONE shape, chosen when
// the emitter was written: a count with one or two integer comparisons. Every
// further shape -- a third predicate, an OR, arithmetic in the comparison, a
// sum instead of a count -- needed a new matcher and a new emitter, which is a
// combinatorial way to build a JIT.
//
// This compiles a small INSTRUCTION LIST instead. The engine lowers a
// recognised VDBE loop body into it, and what runs is machine code for that
// particular body. Adding a shape becomes a matter of lowering one more opcode
// rather than writing another kernel.
//
// The IR is deliberately tiny and int64-only: loads from a column block,
// constants, comparisons, boolean combination, and an accumulate. That is the
// subset a columnar scan actually spends its time in, and keeping it small is
// what keeps the emitter something one person can check.

// POp is a program-JIT opcode.
type POp uint8

const (
	// POpLoadCol: r[A] = Col[B][i] -- the row's value from column block B.
	POpLoadCol POp = iota
	// POpLoadReg: r[A] = r[B]. Used to seed a constant the caller parked in
	// the register file before the call.
	POpLoadReg
	// POpCmp: r[A] = 1 when r[B] <cond> r[C], else 0.
	POpCmp
	// POpAnd: r[A] = r[B] & r[C], over the 0/1 values POpCmp produces.
	POpAnd
	// POpOr: r[A] = r[B] | r[C].
	POpOr
	// POpSkipIfZero: when r[A] == 0, abandon this row and start the next.
	POpSkipIfZero
	// POpAccCount: acc += 1.
	POpAccCount
	// POpAccSum: acc += r[A], and r[B]++ to count the rows that reached it.
	//
	// The row count is not bookkeeping: sum() of NO rows is NULL and not 0, and
	// the accumulator alone cannot tell "no rows" from "rows that summed to
	// zero". Counting in the same pass is what makes the distinction without a
	// second walk.
	//
	// acc starts from *Out, so a caller running rows in order carries the sum
	// from one run into the next. Signed overflow is detected and recorded at
	// the row where C SQLite's sum() would latch it.
	POpAccSum
	// POpSetConst: r[A] = B. The VDBE's OpInteger, and the constant halves of
	// the three-valued-logic epilogue OR and BETWEEN compile into.
	POpSetConst
	// POpJump: go to IR index A, or to the next row when A is ProgNextRow.
	POpJump
	// POpJumpIfZero / POpJumpIfNotZero: the same, conditional on r[B].
	// These are the VDBE's OpIfNot and OpIf, and having them is what lets a
	// whole compiled expression be lowered instead of a fixed predicate list --
	// an OR is a branch, not a shape.
	POpJumpIfZero
	POpJumpIfNotZero
	// POpNot: r[A] = 1 when r[B] is zero, else 0 -- the VDBE's OpNot over
	// values that cannot be NULL.
	POpNot
	// POpAdd / POpSub / POpMul: r[A] = r[B] <op> r[C], with signed overflow
	// recorded the way POpAcSum records it.
	//
	// Overflow has to be detected, not ignored: SQLite promotes an integer
	// expression that overflows to floating point, and a wrapped int64 here
	// would be a wrong answer rather than a slow one. The caller declines and
	// the interpreter, which does promote, answers instead.
	POpAdd
	POpSub
	POpMul

	// POpAccMin / POpAccMax: acc = min(acc, r[A]) / max(acc, r[A]), and r[B]++
	// to count the rows that reached it.
	//
	// The accumulator is SEEDED at the top of the program -- MaxInt64 for a
	// min, MinInt64 for a max -- rather than tested for "first row". That turns
	// the whole accumulate into one compare and one conditional move, and it
	// costs nothing in correctness because the seed can never win: a program
	// that matched no rows is detected by r[B] being zero, and the caller
	// answers NULL without looking at the accumulator at all.
	POpAccMin
	POpAccMax

	// POpRem: r[A] = r[B] % r[C], truncating like C's %. A zero divisor is
	// SQL's NULL, which the IR cannot hold, so it is recorded the way an
	// overflow is and the caller declines; a divisor of -1 gives 0 (vdbe.c's
	// "if( iA==-1 ) iA = 1"), which also keeps MinInt64 % -1 from trapping.
	POpRem

	// POpAbs: r[A] = |r[B]|. abs(MinInt64) is SQLite's "integer overflow"
	// error, which the program cannot raise, so it is flagged like an
	// overflow and the caller declines; the VDBE then reports the error.
	POpAbs

	// POpService: hand the current row to the caller's service A (0-based) and
	// stop. The program returns with ProgArgs.PC = A+1 and ProgArgs.Row = the
	// loop index, the accumulator and overflow flag stored as at the end; the
	// caller performs the service on that row -- whatever the engine has no
	// native form for -- writing any results into the register file, and calls
	// again with PC unchanged, which resumes right after this instruction on
	// the same row. A normal finish leaves PC = 0. The program never calls
	// out: native code returns, Go runs the service, native code is entered
	// again, so Go's stack, GC and preemption only ever see Go frames.
	POpService

	// POpTextLen: r[A] = length() of the TEXT cell in column slot B -- its
	// characters before the first NUL. Pure ASCII is counted natively, a
	// SIMD chunk at a time; a cell with any byte >= 0x80 jumps to IR index C
	// instead, where the lowering puts the service that counts it the way
	// SQLite's UTF-8 reader does.
	POpTextLen

	// POpTextMatch: r[A] = 1 when the TEXT cell in slot B matches Pat as Mode
	// says, else 0 -- LIKE's comparison of the text before its first NUL. C is
	// a fallback target, for a pattern this cannot test.
	POpTextMatch

	// POpEmitRow appends the current row index to Sel and counts it in the
	// accumulator, which the epilogue leaves in *Out. It is what turns a
	// compiled predicate into a SELECTION rather than a tally: the program
	// answers WHICH rows matched, and the caller visits only those.
	//
	// The index written is the loop's own, which counts UP from -n to 0, so
	// the caller adds n. That is deliberate -- it keeps the emitted store to
	// one instruction on both architectures rather than paying an add per
	// selected row to make the number prettier.
	//
	// A selection is a PERFORMANCE HINT and nothing else: the statement's real
	// predicate stays in the VDBE program and runs again on every row this
	// hands back. A row selected that should not have been costs time; the
	// answer cannot change. That asymmetry is the whole safety argument, and
	// it is why this may be reached for shapes an accumulator could not be.
	POpEmitRow

	// POpCmpSkip: abandon this row unless operand B <Cond> r[C]. Operand B is
	// r[B], or with BCol the row's value in column slot B. The fusion pass
	// (fuse.go) makes it from a POpCmp and the POpSkipIfZero testing it, and
	// from the POpLoadCol feeding it: one compare-and-branch, no register
	// written.
	POpCmpSkip
	// POpCmpJump: jump to A when operand B <Cond> r[C], operand B as for
	// POpCmpSkip; fused from a POpCmp and the jump testing it.
	POpCmpJump

	// ---- REAL values. A REAL lives in a register as its IEEE bits, as a
	// double lives in an integer slot in V8, and NULL as a NaN: SQLite never
	// holds a NaN (an operation that yields one yields NULL instead), so no
	// value is one, and the arithmetic carries it as SQL carries NULL.

	// POpI2F: r[A] = float64(int64 r[B]).
	POpI2F
	// POpF2I: r[A] = the REAL r[B] as an INTEGER by CAST's rule (vdbemem.c's
	// doubleToInt64): truncated, and MinInt64 or MaxInt64 past either end. A
	// NULL has no INTEGER: it raises the overflow flag.
	POpF2I
	// POpFAdd, POpFSub, POpFMul, POpFDiv: r[A] = r[B] op r[C]. A zero divisor
	// gives NaN, since dividing by zero is NULL in SQL.
	POpFAdd
	POpFSub
	POpFMul
	POpFDiv
	// POpFCmp: r[A] = 1 when r[B] Cond r[C], else 0. When either is NULL r[A]
	// is Imm, or with Imm == ProgNullDeclines the overflow flag is raised and
	// the caller declines.
	POpFCmp
	// POpFIsNull: r[A] = 1 when r[B] is NULL, else 0.
	POpFIsNull
	// POpFAbs: r[A] = -r[B] when r[B] < 0, else r[B]: SQLite's abs(), which
	// leaves -0.0 as it is.
	POpFAbs
	// POpMath: r[A] = Kernel(r[B]) or Kernel(r[B], r[C]), the kernel's code
	// inline. An Exit in the kernel stops the program for service Imm, as
	// POpService does: the caller computes the function and resumes the
	// program after this instruction. With Imm == ProgMathSelects it goes
	// to the program's POpEmitRow instead: a selection may hold rows it
	// could not judge.
	POpMath
	// POpFAccSum: unless r[A] is NULL, add it to the sum in FAcc by SQLite's
	// Kahan-Babuska-Neumaier step (func.c's kahanBabuskaNeumaierStep: FAcc[0]
	// the sum, FAcc[1] its compensation) and r[B]++.
	POpFAccSum
	// POpFAccMin, POpFAccMax: unless r[A] is NULL, FAcc[0] = r[A] when it is
	// smaller (larger), and r[B]++. The caller seeds FAcc[0] with +Inf (-Inf).
	POpFAccMin
	POpFAccMax
	// POpFAccCount: acc++ unless r[A] is NULL.
	POpFAccCount

	// POpEmitVal appends r[A] to Sel and counts it in the accumulator, as
	// POpEmitRow appends the row index: the program hands back the values it
	// computed, for the caller to finish -- a DISTINCT aggregate's dedup.
	POpEmitVal

	// POpShl / POpShr: r[A] = r[B] shifted left / right, arithmetically, by
	// r[C], for an amount in 0..63. Any other amount -- a negative one shifts
	// the other way, 64 and past leave 0 or -1 (vdbe.c's OP_ShiftLeft) -- is
	// flagged like an overflow, and the caller declines for the VDBE to answer.
	POpShl
	POpShr
	// POpRemK: r[A] = r[B] % Imm, for Imm from 2 to MaxInt32: the absolute
	// value of a constant divisor (C's % takes the dividend's sign, so a % -d
	// is a % d). Fusion makes it of a POpRem whose divisor a POpSetConst of
	// the same straight run set, and the emitters multiply by Imm's magic
	// number (sdivMagic) in place of a division.
	POpRemK

	// POpRAccCount, POpRAccSum, POpRAccMin, POpRAccMax: the accumulate steps
	// with their accumulator in register A rather than the one accumulator,
	// so one program computes several aggregates in one pass. POpRAccCount is
	// r[A]++; the others fold r[B] into r[A] as POpAccSum, POpAccMin and
	// POpAccMax fold into the accumulator, without a row count: the
	// aggregates of one pass see the same rows, which one POpRAccCount
	// counts. The caller seeds r[A] and reads it after the run.
	POpRAccCount
	POpRAccSum
	POpRAccMin
	POpRAccMax

	// POpTextAccMin, POpTextAccMax: the accumulator = r[A], a TEXT cell of
	// column slot C, when its bytes sort before (after) those of the cell the
	// accumulator holds, by the BINARY collation (memcmp, then the shorter
	// first), and r[B]++. The accumulator starts at -1, which no cell is, and
	// the first row takes its cell.
	POpTextAccMin
	POpTextAccMax

	// POpTextUnicode: r[A] = unicode() of the TEXT cell in column slot B, its
	// first byte, when that is ASCII and not NUL. Any other cell -- empty, a
	// NUL first, a byte >= 0x80 first -- jumps to IR index C instead, where
	// the lowering puts the service that reads it as SQLite's UTF-8 reader
	// does.
	POpTextUnicode
	// POpTextInstr: r[A] = instr() of the TEXT cell in slot B and Pat (ASCII,
	// no NUL, 1 to 16 bytes): one past the offset of its first match, 0 for
	// none. An ASCII byte is never a UTF-8 continuation byte, so the first
	// match is the one SQLite's walk over characters finds, and its offset is
	// its character position when every byte before it is ASCII; a cell with
	// one that is not jumps to IR index C.
	POpTextInstr
	// POpFAccSumInt: add the INTEGER r[A] to the sum in FAcc as POpFAccSum
	// adds a REAL, by SQLite's kahanBabuskaNeumaierStepInt64 (a value of
	// 2^52 or more in magnitude in two steps, so none loses bits), and r[B]++.
	POpFAccSumInt
)

// isTextAcc reports whether op is POpTextAccMin or POpTextAccMax.
func isTextAcc(op POp) bool { return op == POpTextAccMin || op == POpTextAccMax }

// textCellOp reports whether op reads the TEXT cell of column slot B into
// r[A], with IR index C its fallback: POpTextLen, POpTextMatch,
// POpTextUnicode and POpTextInstr.
func textCellOp(op POp) bool {
	switch op {
	case POpTextLen, POpTextMatch, POpTextUnicode, POpTextInstr:
		return true
	}
	return false
}

// ProgNullDeclines is POpFCmp's Imm for a comparison whose NULL the program
// cannot represent: one NULL operand declines the statement.
const ProgNullDeclines = 2

// ProgMathSelects is POpMath's Imm in a selection (POpEmitRow) program: the
// kernel's Exit selects the row.
const ProgMathSelects = -1

// ProgNextRow is the jump target meaning "abandon this row and start the next".
// The VDBE's equivalent is a jump to the loop's OpNext.
const ProgNextRow = -1

// ProgInsn is one instruction of the program JIT's IR.
type ProgInsn struct {
	Op      POp
	A, B, C int
	Cond    Cond
	// POpTextMatch only: the pattern (ASCII, no NUL, at most 16 bytes, already
	// lower-cased when Fold), the mode, and whether ASCII letters compare
	// case-insensitively. POpTextInstr's needle is Pat too.
	Pat  []byte
	Mode TextMode
	Fold bool
	// BCol is POpCmpSkip's, POpCmpJump's and the arithmetic steps' (POpAdd,
	// POpSub, POpMul, POpRem, POpRemK, POpShl, POpShr): B is a column slot,
	// read at the current row, rather than a register. CCol is the same for
	// C, on the arithmetic steps but POpRemK.
	BCol, CCol bool
	// CImm is POpAdd's, POpSub's and POpMul's: C is the constant Imm, an
	// int32, rather than a register.
	CImm bool
	// Imm is POpFCmp's NULL answer, POpMath's service, POpRemK's divisor and
	// the constant of a CImm step.
	Imm int64
	// Kernel is POpMath's function.
	Kernel *fir.Func
}

// TextMode is what POpTextMatch tests.
type TextMode uint8

const (
	TextEq       TextMode = iota // the text before its first NUL equals Pat
	TextPrefix                   // it starts with Pat
	TextContains                 // Pat occurs in it
	TextSuffix                   // it ends with Pat
)

// MaxProgCols is how many distinct column blocks one compiled program may
// read. They are preloaded into registers outside the row loop, so the limit is
// the register file's, and four covers a filter of three predicates plus the
// column an aggregate sums.
const MaxProgCols = 4

// ProgArgs is the program JIT's ABI: one pointer in, everything reached from
// it, exactly as Args is for the fixed kernels.
//
// Col is an ARRAY rather than a slice of pointers on purpose. The GC scans this
// struct through callKernel's signature, so every pointer the generated code
// follows has to live inside it as a real Go pointer; a slice header would be
// scanned too, but an array keeps the offsets constant, which is what the
// emitted loads need.
//
// APPEND ONLY, for the same reason Args is.
type ProgArgs struct {
	Col      [MaxProgCols]*int64 // column bases          (offset 0)
	N        int64               // rows                  (32)
	Regs     *int64              // the register file      (40)
	Out      *int64              // accumulator out, and a sum's start (48)
	Overflow *int64              // set non-zero by POpAccSum on overflow (56)
	Sel      *int64              // POpEmitRow's selection buffer, POpEmitVal's values (64)
	PC       int64               // EmitVM: the pc to enter at, and on return the pc to resume at (72); EmitProgram: the service to resume after, 1-based, 0 to start
	Row      int64               // EmitProgram: the loop index a POpService stopped at (80)
	// Heap is, per column slot holding TEXT cells, the base of the bytes those
	// cells point into (88..). A cell is offset | length<<32.
	Heap [MaxProgCols]*byte
	// HeapLen is each heap's length: a 16-byte load is taken only where it
	// ends inside the heap, so reading past a short cell never leaves it.
	HeapLen [MaxProgCols]int64
	// Cur is EmitVM's cursor table (VCursor), one entry per cursor number the
	// program's native instructions name.
	Cur *VCursor
	// WB is EmitVM's copy of the runtime's write-barrier flag, which the
	// prologue reads at every entry (wb.go). Non-zero: native code makes no
	// store of a string or blob pointer, and exits instead.
	WB int64
	// A native OP_ResultRow (VResultRow) copies its row into the RowCap
	// Values at RowBuf; RowCap -1 means the engine wants the VDBE to run it.
	//
	// With RowsBuf nil it copies one row to RowBuf's head and returns to Go:
	// Yield is the row's width plus one, and PC the pc after it.
	//
	// With RowsBuf non-nil the engine gathers rows, and native code goes on
	// after each one: it copies the row to RowBuf past the RowUsed Values
	// already used, writes the row's slice header at RowsBuf past the Yield
	// headers already written (RowsCap of them fit), adds the width to RowUsed
	// and one to Yield, and runs the next pc. Out of room it exits at the
	// OP_ResultRow. The engine takes the rows over after the call, wherever it
	// ended.
	RowBuf  *int64
	RowCap  int64
	RowUsed int64
	RowsBuf *int64
	RowsCap int64
	Yield   int64
	// FAcc is a program's floating-point accumulator: the running sum and
	// its compensation for POpFAccSum, the running extreme in FAcc[0] for
	// POpFAccMin and POpFAccMax. The caller seeds it, and finds it there
	// after the call, as for Out.
	FAcc [2]float64
	// Scratch is where a float kernel (POpMath) keeps the values it has no
	// register for. Nothing in it outlives the kernel.
	Scratch [ProgScratch]int64
	// UTF16 is non-zero when the engine compares TEXT converted to UTF-16
	// (VTextCmpJump).
	UTF16 int64
	// TextPtr and TextLen: the TEXT bytes at TextPtr, TextLen of them, are
	// ASCII and none NUL, which VSubstr checked in this entry. A Value's
	// bytes are never written in place, and every pointer native code meets
	// in an entry was held when it began, so the same pointer is the same
	// bytes until it returns. The engine zeroes TextPtr at every entry.
	TextPtr, TextLen int64
	// LikeCS is non-zero under PRAGMA case_sensitive_like, where VLike exits.
	LikeCS int64
	// InSets is the program's IN subquery sets, VInSub's B indexing them.
	InSets *VInSubSet
	// IntTexts is the program's INTEGER constants with their texts,
	// VIntText's Slot indexing them.
	IntTexts *VIntTextSlot
}

// ProgScratch is how many words of ProgArgs.Scratch a kernel may use.
const ProgScratch = 32

// Byte offsets of ProgArgs' fields, asserted by TestProgArgsLayout.
const (
	POffCol      = 0
	POffN        = MaxProgCols * 8
	POffRegs     = POffN + 8
	POffOut      = POffRegs + 8
	POffOverflow = POffOut + 8
	POffSel      = POffOverflow + 8
	POffPC       = POffSel + 8
	POffRow      = POffPC + 8
	POffHeap     = POffRow + 8
	POffHeapLen  = POffHeap + MaxProgCols*8
	POffCur      = POffHeapLen + MaxProgCols*8
	POffWB       = POffCur + 8
	POffRowBuf   = POffWB + 8
	POffRowCap   = POffRowBuf + 8
	POffRowUsed  = POffRowCap + 8
	POffRowsBuf  = POffRowUsed + 8
	POffRowsCap  = POffRowsBuf + 8
	POffYield    = POffRowsCap + 8
	POffFAcc     = POffYield + 8
	POffScratch  = POffFAcc + 16
	POffUTF16    = POffScratch + ProgScratch*8
	POffTextPtr  = POffUTF16 + 8
	POffTextLen  = POffTextPtr + 8
	POffLikeCS   = POffTextLen + 8
	POffInSets   = POffLikeCS + 8
	POffIntTexts = POffInSets + 8
)

// progHasService reports whether a program can stop for a service, and so
// needs the re-entry dispatch.
func progHasService(insns []ProgInsn) bool {
	for _, in := range insns {
		if _, ok := progService(in); ok {
			return true
		}
	}
	return false
}

// progService is the service in stops for: POpService's, or the one a
// POpMath's kernel leaves its inputs to.
func progService(in ProgInsn) (int, bool) {
	switch in.Op {
	case POpService:
		return in.A, true
	case POpMath:
		if in.Imm == ProgMathSelects {
			return 0, false
		}
		return int(in.Imm), true
	}
	return 0, false
}

// progEmitAt is the index of the program's POpEmitRow, or -1.
func progEmitAt(insns []ProgInsn) int {
	for i, in := range insns {
		if in.Op == POpEmitRow {
			return i
		}
	}
	return -1
}

// progHasFloat reports whether a program keeps a REAL accumulator in FAcc.
func progHasFloat(insns []ProgInsn) bool {
	for _, in := range insns {
		switch in.Op {
		case POpFAccSum, POpFAccSumInt, POpFAccMin, POpFAccMax:
			return true
		}
	}
	return false
}

// svcLabel names the resume point after service k.
func svcLabel(k int) string { return "sr" + strconv.Itoa(k) }
