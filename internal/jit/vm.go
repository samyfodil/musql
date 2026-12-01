package jit

import (
	"unsafe"

	"github.com/samyfodil/musql/internal/fir"
)

// VM JIT: compiling whole VDBE programs to machine code.
// EmitProgram compiles every recognized instruction to native blocks.
// next. Nothing is lost by an opcode the emitter does not know except the speed
// of that one instruction.
//
// THE CONTRACT, which is what makes the two interchangeable mid-program:
//
//   - The register file is the VDBE's own []Value, read and written in place.
//     There is no second copy of any register, so an exit needs no spill and an
//     entry needs no reload.
//   - Every native instruction checks its operands' types BEFORE it writes
//     anything. When a guard fails -- a NULL, a REAL, a TEXT, an integer
//     overflow -- the code exits at that instruction's pc with every register
//     exactly as it was, and the VDBE runs the instruction with its full
//     semantics. Native code therefore implements only the INTEGER arm of each
//     opcode, the one the VDBE itself tests first.
//   - A store that writes or overwrites a string or blob pointer (a copy of a
//     TEXT value, an integer stored over one) is made natively only while the
//     GC's write barrier is off, which the prologue reads once per entry
//     (wb.go). While it is on, the instruction exits before it writes
//     anything, and the VDBE's ordinary assignment makes the store, barrier
//     and all. A store of an integer, a NULL or a REAL over a register known
//     to hold no pointer needs no test.
//   - Every backward jump, and every OP_Return, spends one unit of fuel. When
//     it runs out the code exits at the jump's target. Generated code cannot be
//     preempted, so this is what bounds the time between two returns to Go.

// VOp is a VM-JIT opcode.
type VOp uint8

const (
	// VExit: no native form; return pc for the VDBE to run.
	VExit VOp = iota
	// VGoto: jump to T.
	VGoto
	// VInt: r[A] = integer Imm.
	VInt
	// VCopy: r[B] = r[A]. With Imm == 0 (OP_Copy, which copies a string's
	// bytes) only a Value with no string or blob; with Imm != 0 (OP_SCopy, a
	// shallow copy) any Value, its pointer shared.
	VCopy
	// VAdd, VSub, VMul: r[C] = r[B] op r[A], integers, exiting on overflow.
	VAdd
	VSub
	VMul
	// VAnd, VOr: r[C] = r[B] op r[A], integers.
	VAnd
	VOr
	// VShl, VShr: r[C] = r[B] shifted by r[A], integers, for a shift amount in
	// 0..63 (VShr is arithmetic). Any other amount exits.
	VShl
	VShr
	// VCmpJump: jump to T when r[B] Cond r[A], both integers. With Imm not 0 a
	// NULL operand answers too, as a comparison that is not IS does: it falls
	// through (Imm 1) or jumps to T (Imm 2, SQLITE_JUMPIFNULL).
	VCmpJump
	// VCmpSet: r[C] = 1 if r[B] Cond r[A] else 0, both integers: the store form
	// of a comparison. With Imm not 0 a NULL operand stores NULL.
	VCmpSet
	// VNullJump: jump to T when r[A] is NULL (Imm != 0) or is not NULL (Imm == 0).
	// Any type answers; nothing is guarded.
	VNullJump
	// VNull: r[C] = NULL.
	VNull
	// VNeg: r[C] = -r[A], an integer other than the minimum (which exits).
	VNeg
	// VIf: jump to T when r[A] is an integer whose truth is Imm != 0; a NULL
	// jumps when C != 0.
	VIf
	// VGosub: r[A] = this pc, jump to T.
	VGosub
	// VReturn: jump to r[A] + 1, an integer inside the program.
	VReturn
	// VColumn: r[C] = column B of cursor A's current row, when the cursor is
	// usable (VCursor.Ok), positioned on a row, and the value holds no string
	// or blob. Anything else exits.
	VColumn
	// VRewind: put cursor A on its first row and fall through, or jump to T when
	// it has none. A cursor that is not usable exits, as does the first rewind
	// of one the engine has not yet materialized (it is not usable).
	VRewind
	// VNext: advance cursor A one row and jump to T if it is on one; fall
	// through when it ran off the end. A cursor that is not usable exits.
	VNext
	// VDiv, VRem: r[C] = r[B] / r[A] or r[B] % r[A], integers (truncating), for
	// a divisor other than 0 and -1 (which exit: NULL, and the one overflow).
	VDiv
	VRem
	// VNot: r[C] = 1 if r[A] is the integer 0, 0 for any other integer.
	VNot
	// VCmpBr is a VCmpSet at its pc fused with the VIf at the next that tests
	// its result: compare r[B] Cond r[A], store the 0 or 1 in r[C] unless Dead,
	// and jump to T when the result is Imm&1. The next pc is VFused. With
	// VCmpNull in Imm a NULL operand stores NULL unless Dead and jumps to T
	// when VCmpNullJumps is in it too (the test's NULL arm).
	VCmpBr
	// VNotBr is a VNot fused the same way: r[C] = !r[A] unless Dead, jump to T
	// when that is Imm.
	VNotBr
	// VFused: the second half of the fused instruction at the pc before. It
	// emits nothing in the run, and nothing jumps to it; an entry at it runs
	// the test it was (VFusedTest) in a block of its own.
	VFused
	// VResultRow: OP_ResultRow of the B registers from A. Native code copies
	// them (a shallow copy, pointers shared) into the engine's row buffer
	// (ProgArgs.RowBuf) when it has room and the write barrier is off. A
	// machine that hands each row over returns to Go with Yield set and PC the
	// next pc, and resumes native code there; one that gathers its rows goes
	// on natively, the row's header written into its list (RowsBuf). Anything
	// else exits at the pc.
	VResultRow
	// VIntGuard: go on when r[A] is an INTEGER, exit at the pc otherwise. It
	// changes nothing: the engine lowers an OP_Affinity that is the identity on
	// an INTEGER to it, so only any other value needs the VDBE.
	VIntGuard
	// VRowid: r[C] = the rowid of cursor A's current row, from its rowid list
	// (VCursor.Rowids); a cursor with none, or past its rows, exits.
	VRowid
	// VInSet: r[C] = 1 when the INTEGER in r[A] is among the ascending
	// INTEGERs from r[B] on, counted by the INTEGER in r[Imm]; else 0. A
	// non-INTEGER operand, or a count that is not a non-negative INTEGER,
	// exits.
	VInSet

	// ---- REAL arms, which the engine chooses where an operand is a REAL.

	// VReal: r[A] = the REAL whose bits are Imm.
	VReal
	// VFAdd, VFSub, VFMul, VFDiv: r[C] = r[B] op r[A] in floating point, each
	// operand an INTEGER (read as a double) or a REAL, at least one a REAL.
	// Two INTEGERs, any other operand, a zero divisor and a NaN result (each
	// NULL or the INTEGER arm) exit. Under Imm VFText a TEXT operand that
	// spells a REAL plainly reads as that REAL too.
	VFAdd
	VFSub
	VFMul
	VFDiv
	// VFCmpJump, VFCmpSet, VFCmpBr: VCmpJump, VCmpSet and VCmpBr over REALs,
	// and over INTEGERs a double holds exactly; any other operand exits.
	VFCmpJump
	VFCmpSet
	VFCmpBr
	// VMath: r[C] = Kernel(r[A]), or Kernel(r[A], r[A+1]) when B is 2, each
	// argument a REAL or (Imm zero) an INTEGER read as a double. Any other
	// argument, a NaN answer and the kernel's own Exit exit.
	VMath

	// ---- TEXT arms.

	// VSubstr: r[C] = substr(r[A], r[A+1], r[A+2]) where that is ASCII: r[A]
	// a TEXT, r[A+1] the INTEGER y, from 1 to the TEXT's length, r[A+2] the
	// INTEGER z, at least 1, and the TEXT's bytes up to y-1+z (or its end)
	// ASCII and none NUL. The answer is those bytes from y-1, sharing the
	// TEXT's, with the capacity capped at the length. Anything else exits, as
	// does a write barrier that is on. The bytes already checked in this entry
	// are not checked again (ProgArgs.TextPtr).
	VSubstr
	// VTextCmpJump, VTextCmpSet: VCmpJump and VCmpSet over two TEXTs, ordered
	// as bytes.Compare orders their bytes, or two INTEGERs. Any other pair
	// exits, as do two TEXTs when ProgArgs.UTF16 is set: the engine compares
	// those converted. Under Imm&1 (a numeric affinity) a TEXT that is a whole
	// number exits too, and an INTEGER or a REAL is less than any other TEXT,
	// as it is than any TEXT under VTextCmpNoAff. With VCmpNull in Imm a NULL operand answers as
	// VCmpBr's does: VTextCmpSet stores NULL, and VTextCmpJump falls through,
	// or jumps to T with VCmpNullJumps too. Without VMTextOrder only Cond E
	// and NE, and no numeric affinity.
	VTextCmpJump
	VTextCmpSet

	// ---- Cursor lifetime.

	// VOpen: reopen cursor A over Rows, on no row until a VRewind (Pos is
	// N, so a VNext falls through as the VDBE's advance of an unfilled cursor
	// does). Only a cursor whose VCursor.Reopen the engine set; any other
	// exits.
	VOpen
	// VClose: close cursor A (Ok zero), when VCursor.Reopen is set; any other
	// exits.
	VClose

	// ---- Segment seeks (VMSegCursor).

	// VSeekRowid: find the row whose rowid is the INTEGER in r[B] among the
	// segments of cursor A's table (VCursor.Tab) and put the cursor on it in
	// segment mode, as the VDBE's OP_SeekRowidHint and OP_Rewind would, then
	// fall through to the VSeekRewind; jump to T when no row has it. A key
	// that is no INTEGER, a cursor with no Tab, and the write barrier on exit.
	VSeekRowid
	// VSeekRewind: the OP_Rewind after a VSeekRowid, which has done its work:
	// go on (State 2 becomes 4). After a seek that found none and fell through
	// to it (State 3), the rewind's jump to T. Reached any other way, it exits.
	VSeekRewind
	// VSeekIdx: put cursor A in segment mode on the rows of its table whose
	// indexed column (VCursor.Idx) holds the INTEGER in r[B], in the index's
	// row order, as the VDBE's OP_SeekIndexHint, OP_AutoIndexOrder and
	// OP_Rewind of that key would, then fall through to the VSeekRewind; jump
	// to T when no row does. A key that is no INTEGER, a cursor with no Idx, a
	// key a later segment's range also holds (its rows may span segments) and
	// the write barrier exit. Key and State are as VSeekRowid leaves them;
	// Served gains, at each VSeekIdx, the rows the last seek's run served up
	// to the cursor's row -- State 5 being a list the engine seeked and handed
	// over on its row Last, with Served set so the gain is the rows past it.
	// More, when set, is the registers of the seek's further keys, each an
	// INTEGER or the seek exits; with an Idx whose Pack is set, the key
	// searched is r[B] and theirs packed into one (VIdx.Pack), and a key
	// outside its width matches no row.
	VSeekIdx
	// VInText: r[C] = 1 when the TEXT in r[A] is, byte for byte, one of the B
	// TEXTs of the VTextLit list at Imm (which the engine keeps alive and never
	// writes), else 0. A non-TEXT operand, and ProgArgs.UTF16, exit.
	// (VMTextOrder)
	VInText

	// VText: r[A] = the TEXT of the B bytes at Imm, which the engine keeps
	// alive and never writes, shared as the VDBE's OP_String8 shares its
	// constant. The write barrier on exits. (VMTextOrder)
	VText
	// VLike: r[C] = r[A] LIKE r[B] (NOT LIKE when Pat.Not), 1 or 0, for the
	// pattern Pat, which r[B] must be: the TEXT sharing Pat's constant bytes.
	// Matched as the engine's likePlan matches, ASCII letters in either case.
	// A non-TEXT operand, any other pattern, a NUL in r[A]'s TEXT and
	// ProgArgs.LikeCS (case_sensitive_like) exit. (VMTextOrder)
	VLike
	// VInSub: r[C] = 1 when the INTEGER in r[A] is in the set
	// ProgArgs.InSets[B] holds, else 0; the other way round under Imm 1 (NOT
	// IN). An empty set answers without reading r[A]. A set not Ready, any
	// other r[A], and a miss in a set holding a NULL exit. (VMTextOrder)
	VInSub
	// VNullRow: the OP_NullRow of a cursor VSeekIdx seeks, which its next
	// seek moves on: cursor A on NullSeg's one row (State 6), every column
	// below 64 reading NULL; VRowid, VNext and VRewind exit. The cursor's
	// segment pointer is stored, so the write barrier exits.
	VNullRow
	// VGuardCopy: VCopy (shallow, Imm 1) when r[C] is an INTEGER, exiting at
	// the pc otherwise: a value the VDBE makes once a run, which native code
	// copies once it is made, with r[C] saying whether it is.
	VGuardCopy
	// VSortSeek: the OP_SortedSeek of cursor A, which walks a row list: the
	// cursor's rows become the run of its Sort's whose key equals the INTEGER
	// in r[B], or the Sort's run for its constant when r[B] holds that
	// TEXT constant's bytes, or that INTEGER where the keys are not all
	// INTEGERs (Rows, Rowids and N, and SortLo where the run starts),
	// on no row (Last -1) until the VRewind after it. Any other key, a cursor
	// with no Sort, and the write barrier on exit.
	VSortSeek
	// VSortEmpty: the OP_IfEmpty of a cursor VSortSeek seeks: jump to T when
	// its Sort, every row the cursor has, holds none. A cursor with no Sort
	// exits.
	VSortEmpty
	// VCastConst: r[A] = K, an INTEGER, or with C 1 the REAL whose bits K
	// are, where r[A] is the TEXT of the B bytes at Imm: the constant a VText
	// put there, which the engine cast to K. With C 2 the cast is to TEXT and
	// r[A] stays as it is. Any other value exits.
	VCastConst

	// ---- generate_series cursors, whose rows native code computes: the
	// series' state is the cursor's (VCursor.SVal on), N its values and Pos
	// the one it is on. Each exits when the engine did not ready the cursor
	// for them (Rewind 0).

	// VSerOpen: open series cursor A, on no value (Pos -1, N 0), its inputs
	// read now: the start, stop, step and the value an equality selects are
	// r[More[k]] for each k whose More is a register, each an INTEGER or a
	// NULL (bit k of SNull), and SArg[k] as the engine set it for the others.
	// Any other value exits, before anything is changed. State 1.
	VSerOpen
	// VSerRewind: filter cursor A on its inputs as seriesFilter does and put
	// it on its first value, or jump to T when it has none (State 3). Only a positive
	// step (0 reads as 1) and at most one value constraint, an equality
	// (SEq): a negative step, or a series of 2^63 values or more, exits.
	VSerRewind
	// VSerNext: advance cursor A to its next value and jump to T, or fall
	// through past its last.
	VSerNext
	// VSerCol: r[C] = cursor A's value (B 0, or -1 for the rowid), or its
	// start, stop or step input (B 1 to 3), an INTEGER, when the cursor is on
	// a value.
	VSerCol
	// VSerClose: close cursor A (Ok 0, State 2).
	VSerClose
	// VSerBound: r[C] = the bound a generate_series filter reads from
	// "value op r[A]", r[B] the operator (EQ 0, GT 1, LE 2, LT 3, GE 4): r[A]
	// itself, plus one for GT, minus one for LT. Both are INTEGERs; any other
	// value, operator, or a GT of the largest or LT of the smallest exits.
	VSerBound
)

// VFText, on a VFAdd, VFSub, VFMul or VFDiv, reads a TEXT operand spelled
// [-]digits.digits, with fewer than 2^53 as its digits and at most 22 after
// the point, as the REAL sqlite3AtoF makes of it: the digits over a power of
// ten, which one IEEE divide rounds as AtoF does. Any other TEXT exits.
const VFText = 1

// VCmpBr's Imm bits past the result it jumps on.
const (
	VCmpNull      = 2
	VCmpNullJumps = 4
)

// VTextCmpNoAff, on a VTextCmpJump or VTextCmpSet, is a comparison with no
// affinity, where an INTEGER or a REAL is less than any TEXT.
const VTextCmpNoAff = 8

// NullSeg is the one row VNullRow puts a cursor on: every column below 64
// NULL, and no rowid.
var NullSeg VSeg

var (
	nullCell uint64
	nullBits = [1]byte{0xff}
	nullCols [64]VSegCol
)

func nullSegAddr() int64 { return int64(uintptr(unsafe.Pointer(&NullSeg))) }

func init() {
	for i := range nullCols {
		nullCols[i] = VSegCol{Kind: VSegInt, Block: unsafe.Pointer(&nullCell), Nulls: unsafe.Pointer(&nullBits[0])}
	}
	NullSeg.Cols = unsafe.Pointer(&nullCols[0])
}

// VInSubSet is an uncorrelated IN subquery's rows as VInSub probes them, which
// the engine publishes at every entry: Keys the INTEGERs ascending, N of
// them; HasNull, Empty and Ready flags.
type VInSubSet struct {
	Keys    unsafe.Pointer
	N       int64
	HasNull int64
	Empty   int64
	Ready   int64
}

const (
	VInSubSize       = 40
	VInSubOffKeys    = 0
	VInSubOffN       = 8
	VInSubOffHasNull = 16
	VInSubOffEmpty   = 24
	VInSubOffReady   = 32
)

// VLikePat is the LIKE pattern a VLike matches: a constant with no '_', no
// NUL and nothing past ASCII, split at its '%'s as the engine's likePlan
// splits it.
type VLikePat struct {
	Src    uintptr  // the constant's bytes, which the pattern register shares
	SrcLen int      // and their length
	Pieces [][]byte // the text between the '%'s, none empty (but an exact "")
	Head   bool     // the pattern does not start with '%'
	Tail   bool     // nor end with one
	Exact  bool     // it has no '%': the text must be Pieces[0]
	Not    bool     // NOT LIKE
}

// sdivMagic is the multiplier m and shift s with which n/d, truncated, is
// (mulhs(m, n) [+ n when m < 0]) >> s, plus 1 when n < 0 -- for a divisor
// from 2 that is not a power of two (Hacker's Delight, 10-1).
func sdivMagic(d int64) (m int64, s uint) {
	const two63 = uint64(1) << 63
	ad := uint64(d)
	anc := two63 - 1 - two63%ad
	p := 63
	q1, r1 := two63/anc, two63-two63/anc*anc
	q2, r2 := two63/ad, two63-two63/ad*ad
	for {
		p++
		q1, r1 = 2*q1, 2*r1
		if r1 >= anc {
			q1, r1 = q1+1, r1-anc
		}
		q2, r2 = 2*q2, 2*r2
		if r2 >= ad {
			q2, r2 = q2+1, r2-ad
		}
		if delta := ad - r2; q1 > delta || q1 == delta && r1 != 0 {
			break
		}
	}
	return int64(q2 + 1), uint(p - 64)
}

// vmIntCmp is a VTextCmpJump or VTextCmpSet as the VCmpJump or VCmpSet it is
// when an operand is known to be an INTEGER: the other must be one too, or a
// NULL where the comparison answers one.
func vmIntCmp(in VInsn) VInsn {
	null, jumps := in.Imm&VCmpNull != 0, in.Imm&VCmpNullJumps != 0
	in.Imm = 0
	if in.Op == VTextCmpJump {
		in.Op = VCmpJump
		switch {
		case null && jumps:
			in.Imm = 2
		case null:
			in.Imm = 1
		}
	} else {
		in.Op = VCmpSet
		if null {
			in.Imm = 1
		}
	}
	return in
}

// textCmpIsInt reports whether a VTextCmpJump or VTextCmpSet whose operands
// are known INTEGERs (intA, intB) is the INTEGER compare vmIntCmp makes. An
// operand holding the IntText constant is one, but the other may be a TEXT
// the compare reads it against as text. Under a numeric affinity or none the
// other may be a TEXT the compare answers.
func textCmpIsInt(in VInsn, intA, intB bool) bool {
	if in.Imm&(1|VTextCmpNoAff) != 0 {
		return intA && intB
	}
	if k := in.IntText; k != nil {
		if k.OnA {
			return intB
		}
		return intA
	}
	return intA || intB
}

// VInsn is one instruction of a VM program: the one at its index's pc.
type VInsn struct {
	Op VOp
	// A VFused keeps the operands of the test it was (A, C, T and Imm of a
	// VIf), so an entry at its pc can run that test alone.
	A, B, C int
	T       int
	Imm     int64
	Cond    Cond
	// Dead: no instruction reads the register this one writes before it is
	// written again (the fusion pass's liveness), so its store may be skipped.
	Dead bool
	// Skip, on a VResultRow that gathers (an UPDATE's records), is the
	// registers A+i (bit i) it does not copy: their slots in the row are left
	// as they were, and nothing here reads them, so the instructions that set
	// them may be dead. The engine sets it only where it does not read those
	// slots and does not need those registers.
	Skip uint64
	// More is VSeekIdx's further key registers.
	More []int
	// Kernel is VMath's function.
	Kernel *fir.Func
	// K is VCastConst's value.
	K int64
	// Pat is VLike's pattern.
	Pat *VLikePat
	// IntText, on a VTextCmpJump or VTextCmpSet under TEXT affinity, is
	// the INTEGER one operand is expected to hold (VMTextIntConst).
	IntText *VIntText
}

// VIntText is a TEXT compare's operand expected to hold a number, which
// under TEXT affinity is compared with a TEXT as its text: where it holds
// ProgArgs.IntTexts[Slot]'s number, the compare reads that slot's text. Any
// other value leaves the compare to the VDBE as before.
type VIntText struct {
	OnA  bool // the operand is A, else B
	Slot int
}

// VIntTextSlot is one number and its text, which the engine fills at every
// entry. Ok is the number's kind, VIntTextInt or VIntTextReal, whose K is
// the INTEGER or the REAL's bits; zero where there is none: the compare
// exits.
type VIntTextSlot struct {
	K    int64
	Text unsafe.Pointer
	Len  int64
	Ok   int64
}

// VIntTextSlot.Ok's kinds.
const (
	VIntTextInt  = 1
	VIntTextReal = 2
)

// Byte offsets of VIntTextSlot's fields and its size, asserted by
// TestProgArgsLayout.
const (
	VIntTextOffK    = 0
	VIntTextOffText = 8
	VIntTextOffLen  = 16
	VIntTextOffOk   = 24
	VIntTextSize    = 32
	// MaxIntTexts bounds the slots a program reads.
	MaxIntTexts = 64
)

// VCursor is native code's view of one materialized cursor: the rows the
// cursor holds, and its position. The engine fills it before every entry
// (from the cursor, if the cursor is a kind native code may read -- Ok) and
// reads Pos/Last back after every exit, if Dirty.
//
// Native code writes only Pos, Last and Dirty, all plain integers, so no
// write barrier is needed; it never changes the cursor's rows, its current
// row slice, its rowid or any pointer. The engine does that when it syncs
// (Dirty), which is why an exit may leave a cursor "ahead" of the Go object.
//
// The fields are at the offsets VCursorOff* name, asserted by TestVCursorLayout.
type VCursor struct {
	Rows  unsafe.Pointer // first element of the cursor's [][]Value (24-byte headers)
	N     int64          // how many rows
	Pos   int64          // index of the current row; -1 before the first
	Last  int64          // the last index native code advanced onto a row, or -1
	Ok    int64          // non-zero: native code may read and advance this cursor
	Dirty int64          // non-zero: native code changed Pos
	// Rewind is non-zero when a rewind of the cursor is a reset of Pos: it needs
	// no new rows built (a cursor that re-seeks on every rewind does).
	Rewind int64
	// Adv is non-zero when native code may advance the cursor (VNext). A cursor
	// the engine can only read -- a streamed scan's current row, copied into a
	// one-row list for the length of the call -- has Adv and Rewind zero, so
	// native code never moves it. Adv 2 says the cursor has rows past the N
	// handed over: a VNext off the end exits rather than falling through.
	Adv int64
	// Mask has bit c set for each column c < 64 native code may read; a
	// column outside it exits. A materialized cursor has them all. A copied
	// row has only the columns the engine decoded for this entry.
	Mask uint64
	// Rowids is the first element of the cursor's []uint64 of rowids, one per
	// row, or nil: VRowid exits.
	Rowids unsafe.Pointer
	// Reopen is non-zero when an open of the cursor (VOpen) would give it
	// Rows again, so native code may close and reopen it: Rows, N, Rowids and
	// Mask are then the reopened cursor's even while it is closed (Ok zero).
	// The engine's value says what state it handed the cursor over in. At
	// VReopenSeek the cursor is one VSeekIdx positions, which an open marks
	// VReopenSeekOpened for the engine to open when it takes it back.
	Reopen int64
	// State is 1 once native code has reopened the cursor (VOpen).
	State int64
	// Seg, when not nil, is the cursor's current segment (a *VSeg): a
	// VColumn marked segment-capable (Imm 1) reads row Pos's cell from the
	// column blocks there instead of from Rows, and N is where the segment's
	// rows the cursor walks end. Only where VMSegCursor.
	Seg unsafe.Pointer
	// Tab, when not nil, is the segments of the cursor's table (a *VTab),
	// every row of which they hold: what VSeekRowid searches. Key is the last
	// key it searched for, State 2 when it found the row (4 once its
	// VSeekRewind ran) and 3 when not; Served counts its finds.
	Tab    unsafe.Pointer
	Key    int64
	Served int64
	// Sel, when not nil, is in segment mode the segment row of each position:
	// a list of N ints, the row at Pos being Sel[Pos] (an index seek's rows,
	// a scan in a key's order). Nil, the row is Pos.
	Sel unsafe.Pointer
	// Idx, when not nil, is the equality indexes VSeekIdx searches: the first
	// of the VIdxs of the table's segments, in order.
	Idx unsafe.Pointer
	// Segs, when not nil, is in segment mode the VSeg of each position, a
	// list of N pointers: the row at Pos is read from Segs[Pos] rather than
	// Seg (a seek's run over several segments). VRowid exits.
	Segs unsafe.Pointer
	// Sort, when not nil, is the cursor's rows sorted on the key VSortSeek
	// searches (a *VSort), and SortLo where its last run starts, or -1.
	Sort   unsafe.Pointer
	SortLo int64
	// Steps counts the rows native code moved the cursor onto: a rewind
	// onto its first row, a VNext onto the next, a seek's find. The engine
	// adds them to the statement's rows read when it takes the cursor back.
	Steps int64
	// A generate_series cursor's state (VSerOpen and the rest): the value it
	// is on, the step to the next, its inputs -- start, stop, step and the
	// value an equality selects -- and its start, stop and step as its hidden
	// columns report them. SEq is 1 when it has the equality; SNullC is 1
	// when an input the engine set is NULL, and SNull has bit k set when
	// VSerOpen read input k as one: either makes it empty. State is what
	// native code did last: 1 opened it, 3 filtered it, 2 closed it.
	SVal, SBy   int64
	SArg        [4]int64
	SIn         [3]int64
	SEq, SNullC int64
	SNull       int64
}

// VSort is a row list sorted on a key, as VSortSeek searches it: Ints the N
// keys ascending when each is an INTEGER (nil otherwise), Rows (24-byte
// headers) and Ids the rows and their rowids in the same order. Key, when
// KLen is above 0, is the bytes of a TEXT constant the seek's key register
// holds, and KLo and KN the run the engine found for it: a register holding
// those very bytes holds that constant. KLen -1 is an INTEGER constant, KInt,
// on keys that are not all INTEGERs (Ints nil), and KLo and KN its run.
type VSort struct {
	Ints unsafe.Pointer
	Rows unsafe.Pointer
	Ids  unsafe.Pointer
	N    int64
	Key  unsafe.Pointer
	KLen int64
	KLo  int64
	KN   int64
	KInt int64
}

// VTextLit is one TEXT of a VInText list: its bytes and their length.
type VTextLit struct {
	Ptr unsafe.Pointer
	Len int64
}

// VIdx is one segment's equality index over a column, as VSeekIdx searches
// it: Vals the NVals distinct INTEGERs ascending, from Lo to Hi, Starts the
// NVals+1 int32s where each value's rows begin in Rows, Rows the segment rows
// (ints) in the order a seek visits them, Seg the segment's VSeg and Mask the
// columns native code reads from it. Count is how many VIdxs this one and
// those after it in the table's array make. Segs, when not nil, makes it an
// index over several segments: the VSeg of each of Rows, a seek's run its
// cursor's Segs; Seg is then any one of them.
type VIdx struct {
	Vals   unsafe.Pointer
	NVals  int64
	Starts unsafe.Pointer
	Rows   unsafe.Pointer
	Seg    unsafe.Pointer
	Mask   uint64
	Count  int64
	Lo, Hi int64
	Segs   unsafe.Pointer
	// Pack, when not nil, makes Vals packed keys, a VSeekIdx's key and its
	// further keys in one: int64s, the first key's limit, then for each
	// further key its width and limit. Every key is at least 0 and below its
	// limit, which is 1 << width; the packed key is each width's shift of
	// the key before and the next ORed in.
	Pack unsafe.Pointer
	// Filter, when not nil, has a packed index's bits VIdxFilterBits set
	// for each of its keys (uint64 words): a key with either clear has no row.
	// It is FilterBlocks blocks of 512 bits; a key's block is its prefix's,
	// the key shifted right by FilterShift, so a join's probes that share a
	// prefix read one cache line however large the filter.
	Filter       unsafe.Pointer
	FilterBlocks uint64
	FilterShift  int64
}

// VIdxFilterMul and VIdxFilterMul2 are the multipliers of VIdxFilterBits'
// two hashes, the block's and the bits' in it.
const (
	VIdxFilterMul  = 0x9E3779B97F4A7C15
	VIdxFilterMul2 = 0xC2B2AE3D27D4EB4F
)

// VIdxFilterBits are packed key k's two bits in a VIdx's Filter, both in
// one block.
func VIdxFilterBits(k int64, blocks uint64, shift int64) (uint64, uint64) {
	b, h := (uint64(k>>shift)*VIdxFilterMul>>32*blocks>>32)<<9, uint64(k)*VIdxFilterMul2
	return b | h>>55, b | h>>46&511
}

// VTab is the segments of a table, in the order the engine searches them.
type VTab struct {
	Segs unsafe.Pointer // the first of N VTabSegs
	N    int64
}

// VTabSeg is one segment of a VTab: the rowids from Lo to Hi it holds, its
// Rows, its VSeg, and the columns native code reads from it.
type VTabSeg struct {
	Lo, Hi int64
	Rows   int64
	Seg    unsafe.Pointer
	Mask   uint64
}

// VSeg is native code's view of one segment of a table: per column, where its
// cells are and how they read. The engine builds it once per segment and keeps
// it with the segment, which it outlives no entry.
type VSeg struct {
	Cols   unsafe.Pointer // the first of the segment's VSegCols, column c at c*VSegColSize
	First  int64          // row 0's rowid, when Dense
	Dense  int64          // non-zero: row i's rowid is First+i
	Rowids unsafe.Pointer // the rowid block (uint64s) when not Dense
}

// VSegCol is one column of a VSeg. A column whose Kind is VSegNone is never in
// a segment cursor's Mask.
type VSegCol struct {
	Kind  int64
	Block unsafe.Pointer // the cells: 8 bytes a row, or for VSegText nRows+1 uint32 heap bounds
	Nulls unsafe.Pointer // the NULL bitmap (bit i%8 of byte i/8), or nil
	Exc   unsafe.Pointer // the exceptions' bitmap (bit i%64 of uint64 i/64), or nil: one exits
	Heap  unsafe.Pointer // VSegText's bytes
	// Plain is Kind for a column with no NULL bitmap and no exceptions, else
	// 0: a VColumn that predicted the kind (T) reads such a cell with one test.
	Plain int64
}

// VSegCol kinds: how a cell reads as a Value.
const (
	VSegNone    = iota
	VSegInt     // an int64 cell, an INTEGER
	VSegFloat   // a double cell, a REAL
	VSegNumeric // a double cell, an INTEGER when integral and within 2^53, else a REAL
	VSegIntReal // an int64 cell read as a REAL (a column of REAL affinity)
	VSegRowid   // the rowid (an INTEGER PRIMARY KEY, stored NULL)
	VSegText    // TEXT between two heap bounds
)

const (
	VCursorSize     = 272
	VCursorOffRows  = 0
	VCursorOffN     = 8
	VCursorOffPos   = 16
	VCursorOffLast  = 24
	VCursorOffOk    = 32
	VCursorOffDirty = 40
	VCursorOffRew   = 48
	VCursorOffAdv   = 56
	VCursorOffMask  = 64
	VCursorOffRids  = 72
	VCursorOffReop  = 80
	VCursorOffState = 88
	VCursorOffSeg   = 96
	VCursorOffTab   = 104
	VCursorOffKey   = 112
	VCursorOffSrvd  = 120
	VCursorOffSel   = 128
	VCursorOffIdx   = 136
	VCursorOffSegs  = 144
	VCursorOffSort  = 152
	VCursorOffSLo   = 160
	VCursorOffSteps = 168
	VCursorOffSVal  = 176
	VCursorOffSBy   = 184
	VCursorOffSArg  = 192
	VCursorOffSIn   = 224
	VCursorOffSEq   = 248
	VCursorOffSNulC = 256
	VCursorOffSNull = 264
	VSortOffInts    = 0
	VSortOffRows    = 8
	VSortOffIds     = 16
	VSortOffN       = 24
	VSortOffKey     = 32
	VSortOffKLen    = 40
	VSortOffKLo     = 48
	VSortOffKN      = 56
	VSortOffKInt    = 64
	VIdxOffVals     = 0
	VIdxOffNVals    = 8
	VIdxOffStarts   = 16
	VIdxOffRows     = 24
	VIdxOffSeg      = 32
	VIdxOffMask     = 40
	VIdxOffCount    = 48
	VIdxOffLo       = 56
	VIdxOffHi       = 64
	VIdxOffSegs     = 72
	VIdxOffPack     = 80
	VIdxOffFilter   = 88
	VIdxOffFBlocks  = 96
	VIdxOffFShift   = 104
	VIdxSize        = 112
	VTabOffSegs     = 0
	VTabOffN        = 8
	VTabSegSize     = 40
	VTabSegOffLo    = 0
	VTabSegOffHi    = 8
	VTabSegOffRows  = 16
	VTabSegOffSeg   = 24
	VTabSegOffMask  = 32
	VSegOffCols     = 0
	VSegOffFirst    = 8
	VSegOffDense    = 16
	VSegOffRowids   = 24
	VSegColSize     = 48
	VSegColOffKind  = 0
	VSegColOffBlock = 8
	VSegColOffNulls = 16
	VSegColOffExc   = 24
	VSegColOffHeap  = 32
	VSegColOffPlain = 40
	// sliceHeaderSize is the size of a []Value header in the rows array.
	sliceHeaderSize = 24
)

// ValueLayout is where a register's fields live, which only the engine knows.
type ValueLayout struct {
	Size     int // bytes per register
	OffTyp   int // the type byte
	OffI     int // int64
	OffF     int // float64
	OffS     int // the string/blob data pointer; nil means no string or blob
	TypNull  byte
	TypInt   byte
	TypFloat byte
	TypText  byte
}

// VMFuel is how many backward jumps run between two returns to Go.
const VMFuel = 1 << 20

// VCursor.Reopen of a cursor VSeekIdx positions, which VOpen and VClose may
// open and close.
const (
	VReopenSeek       = 4
	VReopenSeekOpened = 5
)

// castConstValue is the VInt, VReal or VText that writes VCastConst in's
// value.
func castConstValue(in VInsn) VInsn {
	switch in.C {
	case 1:
		return VInsn{Op: VReal, A: in.A, Imm: in.K, Dead: in.Dead}
	case 2:
		return VInsn{Op: VText, A: in.A, B: in.B, Imm: in.Imm, Dead: in.Dead}
	}
	return VInsn{Op: VInt, A: in.A, Imm: in.K, Dead: in.Dead}
}
