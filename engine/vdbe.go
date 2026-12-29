// This file implements the VDBE execution loop: a register machine that runs a
// compiled Program (vdbe_op.go, produced by vdbe_codegen.go) and yields result
// rows. Opcode bodies reuse the package's value primitives (compareValues,
// applyAffinityToValue, castValueEnc, callScalarFuncEnc, likeMatch, isTruthy,
// ...) for every semantic decision; the VM only sequences them -- the split C
// keeps between vdbe.c and vdbemem.c/func.c.
package engine

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/samyfodil/musql/internal/jit"
)

// vdbe holds one execution's mutable state: the register file, the open
// table cursors (for the cursor opcodes -- vdbe_cursor.go), the record
// registers and sorter cursors (for the ORDER BY sorter opcodes --
// vdbe_sorter.go), and the bound parameters (for OpVariable). A fresh vdbe is
// used per run; registers, cursors, and sorters are not shared across
// executions.
// vdbe is a register machine. Its state is in two parts: vdbeRun, which the
// pool's scrub zeroes whole after every execution (putMachine), and vdbeKept,
// which survives it and which the scrub clears field by field. A field belongs
// in vdbeRun unless putMachineTo keeps it on purpose.
type vdbe struct {
	vdbeKept
	vdbeRun
}

// vdbeKept is the machine state putMachineTo keeps, each field cleared there
// the way it says.
type vdbeKept struct {
	// cold is the state few programs use (vdbeCold).
	cold *vdbeCold

	// jLive is the cursors native code holds (see jDefer).
	jLive []int
	// jResume is the pcs the entry now in native code was found able to go
	// on at (jResumable), jResumeN of them.
	jResume  [8]int32
	jResumeN int

	// vtKept is the streamed virtual-table scans a correlated source opens
	// again for every outer row, kept filtered across the machine's runs
	// (keptVtabStream); vtKeptBy is the program they are of.
	vtKept   []keptVtab
	vtKeptBy *Program

	regs    []Value
	jcur    []jit.VCursor // native code's view of the cursors it names, filled at each entry
	jsnap   []jitSnap     // the copies of the rows of cursors it can read but not walk
	cursors []*vdbeCursor
	recRegs [][]Value

	// colMasks is the per-cursor column mask cursorColumnMasks derived from the
	// instructions colMasksOf names (colMasksN of them, over colMasksCurs
	// cursors), memoized on first OpOpenRead. It survives the machine's return
	// to the pool, so a program run again on it skips the walk; holding the
	// instructions keeps their address from being reused by another program.
	colMasks     []columnMask
	colLists     []uint8 // listScan and listIdx, per cursor, beside colMasks
	colMasksOf   *Instruction
	colMasksN    int
	colMasksCurs int

	// aggSpare is the accumulator set the machine's last execution ended on,
	// kept through its return to the pool for the next OpAggReset to rebuild
	// (reuseAggAccs) instead of allocating.
	aggSpare *aggAccumulators

	// aggValsBuf is aggResult's finalized aggregate values, reused per call.
	aggValsBuf []Value
	// drainKeys is OpHashAggDrain's reading of each result, reused per call.
	drainKeys []hashAggDrainKey

	// aggNullRow is the row a rowFree step (aggPlan.rowFree) hands on in place
	// of a gathered one: all NULL, at least as wide as any plan's, never
	// written. The anchor copies it and nothing reads that.
	aggNullRow []Value

	// A POINTER, not the struct: an evalCtx is 304 bytes, a third of this whole
	// machine, and only the aggregate opcodes ever touch it. Inline it and every
	// point lookup pays for a field it never reads -- and a machine is allocated
	// per statement AND per nested subquery.
	aggCtx *evalCtx

	// aggVM is the register machine an aggregate item's compiled result
	// expression runs on (aggItemVM, vdbe_agg_item_codegen.go): built lazily,
	// reused across every item of every group. It carries a register file, this
	// machine's pager and its bound parameters and nothing else.
	aggVM *vdbe

	// gatherChunk is where native code gathers an UPDATE's rows
	// (gatherUpdate), every batch into the same memory: nothing is stored
	// there (applyGathered).
	gatherChunk []Value

	// aggRows is the hashed GROUP BY steps native code gathered
	// (gatherAggStep), and aggSaved the registers stepGathered borrows.
	aggRows  [][]Value
	aggSaved []Value

	// subCache holds the run-once cache slots for the subquery opcodes
	// (OpSubquery/OpExists/OpInSub/OpRowSub, vdbe_op.go): subCache[i] is filled the
	// first time a subquery opcode with slot i executes and reused thereafter.
	// len == prog.NSubCache; nil for a program with no compiled subquery.
	subCache []subCacheEntry

	// billed is, per cursor, whether its rows count as read (billedCursors),
	// computed from the instructions billedOf starts.
	billed   []bool
	billedOf *Instruction

	// bareCount is the cursor of a bare count(*)'s loop (bareCountCursor), or
	// -1, computed with billed.
	bareCount int
}

// vdbeRun is the machine state of one execution, zeroed whole by the scrub.
type vdbeRun struct {
	// intr is the run's interrupt flag (interruptFlag), read where a loop
	// turns back.
	intr *atomic.Bool

	// coldUsed says this run took cold (coldState), so the scrub clears it.
	coldUsed bool

	// segPick is set while a columnar program runs over the rows a seek
	// lists (segPKPick) in place of the table's.
	segPick *segPicked

	// jitErr is an error native code's return found taking a cursor back
	// (syncIdxSeek), which the run returns.
	jitErr error

	// jLive is the cursors native code holds, handed over. jDefer is set
	// when it stopped at an instruction that touches no cursor and resumes
	// at jDeferPC of jDeferJX: taking them back waits for that entry, which
	// keeps them as they are (vmJIT.enter), or for anything else, which takes
	// them back first (flushJIT).
	jDefer   bool
	jDeferPC int
	jDeferJX *vmJIT

	// memberSeen is the rows an IN subquery's program has returned
	// (Program.memberRows), nil on any other.
	memberSeen *memberSet

	jx *vmJIT // native code for the program run() is given, when it has some
	// jinsub is native code's view of the program's IN subquery sets
	// (vmJIT.inSets), filled at each entry.
	jinsub []jit.VInSubSet
	// jIntTexts and jIntTextBuf are the numbers and texts an entry hands
	// native code (vmJIT.intTexts): a bound parameter's text is made in its
	// slot's buffer, and kept there while the parameter stays the same.
	jIntTexts    []jit.VIntTextSlot
	jIntTextBuf  []jIntTextBuf
	jitEnters    int // entries into jx, which the fuel test counts
	jitRows      int // result rows native code copied out, which the pointer tests count
	sorters      []*vdbeSorter
	distinctSets []*vdbeDistinctSet
	pager        *ReadOnlyPager
	params       []Value

	// Rows materialized by a segment fast path that produces a row SET rather
	// than one value (OpSegOrderLimit), handed out one at a time by
	// OpSegEmitRow.
	segRows [][]Value
	segRow  int

	// outer is the enclosing query's evalCtx when this program is executing a
	// correlated subquery (threaded in by execOuter); nil for a top-level run.
	// The aggregate opcodes thread it onto every evalCtx they build so a
	// subquery inside an aggregate item still resolves an outer reference.
	outer *evalCtx

	// parent is the enclosing execution's vdbe when this program is a
	// CORRELATED subquery's body run in bytecode (set by execWithParent); nil
	// for a top-level run and for an uncorrelated subquery (which runs
	// standalone via runSubOnce). It is the frame OpOuterColumn/OpOuterRowid
	// walk outward -- P5 levels up -- to read the enclosing row's live cursors,
	// which is what makes a correlated subquery see the current outer row. See
	// the OpOuterColumn opcode doc comment (vdbe_op.go).
	parent *vdbe

	// cteRows holds the rows of each CTE body that every reference shares,
	// filled by the first one to run (runCTEOnce). Read and written on the
	// outermost machine only.
	cteRows map[*cteBinding][][]Value
	// stmtOnceRows holds the rows of each derivedSource.stmtOnce body, by
	// program, on the statement's root machine (stmtRoot).
	stmtOnceRows map[*Program][][]Value
	// rowOrders and rowSorts hold, on the statement's root machine, a built-once
	// row list as OpAutoIndexOrder ordered it and as OpSortedSeek sorted it, for
	// the next open over the same list: a correlated subquery opens its source
	// once per outer row.
	rowOrders map[rowOrderKey]rowOrder
	rowSorts  map[rowSortKey]*sortedRows
	// rowNorms is, on the statement's root machine, the built-once row lists
	// a derived source's read already took its REAL affinity and dropped its
	// subtypes on (vdbeCursor.rowsNormalized), holding each list.
	rowNorms map[rowNormKey][][]Value
	// rjMatched holds, per cursor, the rowids a correlated RIGHT/FULL JOIN
	// operand matched (derivedSource.rightJoin), across its rebuilds.
	rjMatched map[int]map[uint64]bool
	// cteRoot is the machine of the statement this uncorrelated sub-program
	// belongs to (newMachine); nil on the statement's own machine.
	cteRoot *vdbe

	// aggAccs is the live per-group accumulator state for the aggregate / GROUP
	// BY opcodes (vdbe_agg.go): (re)initialized by OpAggReset, advanced by
	// OpAggStep, read by OpAggResult. nil for a program with no aggregates.
	aggAccs *aggAccumulators

	// aggSlots is the accumulator set of each aggregate body inlined into
	// the program (aggPlan.slot), swapped in by aggSlotSwap around each of
	// its opcodes.
	aggSlots []*aggAccumulators

	// aggRowBuf/aggRowidBuf are gatherCursorRow's reusable per-row buffers --
	// see its doc comment for why reuse is safe here.
	aggRowBuf   []Value
	unpackBuf   []Value        // OpSorterData's expanded row (recUnpack)
	segJoin     *segJoinGroups // OpSegJoinGroups' groups, nil when it declined
	aggRowidBuf []Value

	// fnArgBuf is OpFunction's reusable argument vector -- sqlite3_context.argv,
	// which C allocates once per opcode (P4_FUNCCTX, vdbe.c:8866). Allocating per
	// call cost one heap allocation per row per scalar call.
	//
	// It is a copy of the registers rather than C's pointers because
	// coerceUTF16BlobArgs rewrites its arguments in place. Reuse is safe: nothing
	// retains the slice (a returned Value aliasing an argument's bytes aliases the
	// register's), and OpFunction is not re-entrant -- no scalar function runs a
	// Program.
	fnArgBuf []Value

	// aggSubCaches is each item program's run-once cache (aggItemVM), kept for
	// the machine's one run of its program (the pool's scrub drops it).
	aggSubCaches map[*Program][]subCacheEntry
	// aggConv is the group's record of the values an IN in the item program
	// running on this machine converted in place (inSubPlan.conv); nil where
	// the item runs out of C's order, which leaves such an IN to decline.
	aggConv *[]groupConvValue
	// convKeyBuf and convColBuf hold a group's key and anchor row as an IN of
	// its result converted them (convertedGroup).
	convKeyBuf, convColBuf []Value

	// aggKeyBuf is hashAggStep's reusable group-key encoding buffer -- see its
	// doc comment for why handing back the same bytes every row is safe.
	aggKeyBuf []byte

	// recChunk is the unused tail of the current record arena, and recChunkSize
	// the size the last chunk was cut to -- see recAlloc.
	recChunk     []Value
	recChunkSize int
	// recBytes and recBytesSize are the same for the bytes of the records'
	// TEXT and BLOB values (recCopy).
	recBytes     []byte
	recBytesSize int
	recBytesAll  []byte // the whole of the chunk recBytes is the tail of
	// keptChunk is keepRow's arena, for the rows that are stored as their own
	// copy.
	keptChunk []Value
	// chunkUsed is how far into gatherChunk native code has written, all the
	// pool clears.
	chunkUsed int
	// runRids and runRows are the run of rows applyGathered has written in
	// place and storeInPlace has yet to store.
	runRids []uint64
	runRows [][]Value

	// groupBatch is the collected-entries batch for a GROUP BY + DISTINCT
	// query's OpGroupBatchAppend/OpGroupBatchFinal opcodes (vdbe_group_
	// distinct.go): one entry per HAVING-passing group, appended during the
	// sorted drain and resolved all at once by OpGroupBatchFinal. nil for a
	// program with no GROUP BY + DISTINCT.
	groupBatch [][]Value

	// windowBatch is the collected [cols.., rowids..] payload of every row a
	// WINDOW-function query's scan produced (OpWindowAppend), resolved all at
	// once by OpWindowFinal (vdbe_window.go). nil for a program with no
	// window function.
	windowBatch *windowRows
	// windowLazyErr holds, per windowBatch row, an error C raises only when
	// that row is returned by the window code (an invalid nth_value N), for
	// windowFinal to raise if the row is reached.
	windowLazyErr map[int]error

	// hashAgg is the live hash-aggregate state for a GROUP BY program compiled
	// by the hash fast path (compileScanGroupByHash, vdbe_agg_codegen.go;
	// runtime in vdbe_hashagg.go): one bucket per distinct group key, built up
	// by OpHashAggStep during the scan and drained in group-key order by
	// OpHashAggSort/OpHashAggData/OpHashAggNext. nil for a program compiled by
	// the sort-based GROUP BY path (or with no GROUP BY at all).
	hashAgg *hashAggState

	// subKeyBuf is the scratch a kept subquery's key is built in.
	subKeyBuf []byte

	// wctx is the write-mode state (the *DB write handle plus the per-statement
	// mutation bookkeeping) for the WRITE opcodes (OpInsertRow/OpDeleteRow/...,
	// see vdbe_write.go). It is nil for every read execution (execOuter) -- a
	// read program never contains a write opcode -- and non-nil only for a
	// write run (runWrite). Carrying it here (rather than a separate write VM)
	// lets the write path reuse this file's entire expression/cursor opcode
	// switch verbatim for INSERT VALUES / SET / WHERE evaluation.
	wctx *writeCtx

	// stmtImage is the database as it stood when this TRIGGER BODY statement
	// began, for its WHERE's subqueries (Program.LiveStmtImage). nil unless the
	// body program needs it.
	stmtImage *ReadOnlyPager
	// firstImages is each LiveFirstImage sub-program's image, taken at its
	// first run in this frame -- OP_Once's lifetime, a trigger firing being a
	// frame of its own.
	firstImages map[*Program]*ReadOnlyPager

	// vtabWrite is the row set a compiled virtual-table UPDATE/DELETE's scan
	// has selected so far (OpVWriteRow), replayed into the module by the single
	// OpVWrite that ends the loop. It is SQLite's own ephemeral table
	// (update.c:1320-1327) / RowSet (delete.c:582) under another name -- both
	// of which likewise live only for the length of one statement, which is why
	// this is per-execution state on the machine rather than anything the
	// (cacheable) Program carries. nil for every other program.
	vtabWrite vtabWriteRowSet

	// vtabInsert is the row list a compiled "INSERT INTO <vtab> SELECT ..."
	// scan has collected so far (OpVInsertRow), replayed into the module by the
	// single OpVInsert that follows the loop. It is SQLite's srcTab ephemeral
	// table -- "OP_OpenEphemeral, srcTab, nColumn" then OP_MakeRecord/
	// OP_NewRowid/OP_Insert per yielded row (insert.c:1189-1193), read back by
	// the insertion loop's "OP_Column, srcTab, k" (insert.c:1424) -- under
	// another name, and like vtabWrite above it lives only for the length of
	// one statement. A LIST, not a map: an INSERT keeps its source's row ORDER
	// and its DUPLICATES, neither of which vtabWriteRowSet's rowid keying can
	// express. nil for every other program.
	vtabInsert [][]Value
	// schemaWrite is the same idea for a compiled DIRECT SCHEMA-CATALOG write
	// ("UPDATE/DELETE FROM sqlite_master" under PRAGMA writable_schema=ON):
	// the catalog row set its scan cursor was opened over, plus the rows
	// OpSchemaWriteRow has selected so far, replayed into the overlay by the
	// single OpSchemaWrite that ends the loop. Per-execution state on the
	// machine for vtabWrite's reason -- the Program is cacheable and this is
	// one statement's ephemeral table. nil for every other program.
	schemaWrite *schemaWriteState

	// trigOld/trigNew are the OLD/NEW row values a trigger body sub-program
	// reads via OpParam (set by OpFireTriggers before it runs the body). nil
	// outside a trigger body. The rowids are the OLD/NEW rowid pseudo-columns.
	trigOld, trigNew           []Value
	trigOldRowid, trigNewRowid int64

	// trigExcluded and trigReturn carry the other two pseudo-rows: an UPSERT's
	// "excluded" row (OpParam P1 == 2) and a RETURNING clause's affected row
	// (OpParam P1 == 3). OpPseudoRow sets them at the head of the owning block.
	//
	// They are separate from trigNew because they coexist (an upsert inside a
	// trigger body), and resolve.c gates the three on different things
	// (pParse->pTriggerTab at resolve.c:525, bReturning at :528, NC_UUpsert at
	// :547).
	trigExcluded      []Value
	trigExcludedRowid int64
	trigReturn        []Value
	trigReturnRowid   int64

	// caseSensitiveLike is the connection's "PRAGMA case_sensitive_like" for a
	// machine that has neither a pager nor a write context to read it from --
	// today only selfRowExpr.eval's pooled machine (vdbe_run.go). See
	// likeCaseSensitive below.
	caseSensitiveLike bool

	// recq is a recursive CTE's queue, for the one kind of program that has
	// one -- compileRecursiveCTE's (vdbe_recursive_cte.go), opened by
	// OpRecQueueOpen. nil for every other program.
	recq *recQueue

	// recCur is the recursive CTE row a recursive step reads through its
	// self-reference (OpOpenDerived's recSelf source). Set by OpRecQueuePop on
	// the queue's machine and copied onto every machine a step runs on, exactly
	// as trigOld/trigNew are (execOuterTrig, execWithParent).
	recCur *recCurrentRow

	// yield, resumePC and done make this machine a CO-ROUTINE: a program run
	// with yield set returns from run() at every OpResultRow, handing back that
	// one row, and the next run() call resumes at resumePC. done records that
	// the program reached its end. This is SQLite's OP_Yield between an
	// OP_InitCoroutine'd sub-select and its consumer (insert.c:1140-1156 for an
	// INSERT ... SELECT source, select.c:7266's fromClauseTermCanBeCoroutine
	// for a FROM-clause subquery), and it is what lets a source's rows reach
	// their consumer one at a time instead of all being built first. See
	// subStream (vdbe_stream.go). A machine without yield runs exactly as it
	// always has.
	yield    bool
	resumePC int
	done     bool
	// yieldReuse lets a yielding machine hand every row back in the same
	// buffers, yieldRow and yieldRows, instead of two fresh slices per row. Only
	// subStream sets it: its consumer, a cursor, copies out of the row before
	// it advances (vdbeCursor's rowVals contract), so the row is dead when the
	// next one overwrites it. ProgramStmt's caller may keep its rows, and
	// gets fresh ones.
	yieldReuse bool
	yieldRow   []Value
	yieldRows  [][]Value
	// yieldHolds is set on a co-routine whose consumer runs nothing outside
	// the statement between two of its rows: a read that does not yield, or
	// a co-routine that holds. Native code then keeps its cursors across a
	// yield (vdbe.jDefer), since nothing can change what they read.
	yieldHolds bool
	// yieldBatch, when positive, lets a co-routine hand back up to that many
	// rows a resume (subStreamBatch). batchRows is the batch so far, kept
	// where a return with an error does not drop it, and batchBuf its memory.
	yieldBatch int
	batchRows  [][]Value
	batchBuf   [][]Value
	// batchReuse carves a batch's rows from batchMem, again every resume
	// (rowArena): the consumer, a cursor, copies out of a row before it
	// advances (yieldReuse's contract), so a batch is dead once the next is
	// asked for. batchChunk is batchMem's unused tail.
	batchReuse bool
	batchMem   []Value
	batchChunk []Value

	// likePlan is the last LIKE pattern this machine analysed (likePlanFor).
	likePlan *likePlan

	// firstRow stops the run at its first result row, handing back one empty
	// row instead of a copy: all EXISTS asks is whether there is one.
	firstRow bool

	// maxRows, when positive, stops the run once it has produced that many
	// result rows: a UNION ALL arm under a LIMIT the earlier arms have nearly
	// used up (compoundProgram.execFrom).
	maxRows int

	// accumChecked/accumulates memoize whether this machine's program holds an
	// opcode that gathers every row before producing any (programAccumulates),
	// which disqualifies its outermost derived source from streaming.
	accumChecked bool
	accumulates  bool
	// keepsChecked/keepsRows memoize programKeepsRows for streamHolder.
	keepsChecked bool
	keepsRows    bool

	// sink is the INSERT a streamed source's rows ultimately feed, shared down
	// the whole chain of co-routines that produce them. nil outside such a
	// chain. See streamSink.
	sink *streamSink

	// holder is, for a read co-routine, the machine whose result rows keep
	// what this one yields (streamHolder); nil when a machine on the chain
	// gathers every row instead. heldBytes counts what this machine's result
	// rows hold, once countHeld is set by an unbounded recursive CTE beneath
	// it (recQueueCaps).
	holder    *vdbe
	countHeld bool
	heldBytes int64

	// segJoinProbes is the rows the join kernel's walk found in its later
	// levels (segJoinWalk.each), counted as read when the kernel answers.
	segJoinProbes int64
	// nRead and nWritten are the rows this run read and wrote, which run
	// adds to the statement's RowCounter when it returns (foldRows).
	nRead, nWritten int64
}

// runSub is the subquery opcodes' shared dispatcher: an uncorrelated subquery
// runs once and is cached (runSubOnce, keyed by slot), while a correlated one
// re-runs on every evaluation against the enclosing frame (execWithParent, no
// cache) so it observes the current outer row. Which of the two applies is a
// compile-time property of the sub-Program (whether it bound any outer-scope
// column -- see compileScalarSubquery, vdbe_codegen.go), carried to the opcode
// in p5Correlated / inSubPlan.correlated / rowSubPlan.correlated.
func (m *vdbe) runSub(correlated bool, slot int, prog *Program) ([][]Value, error) {
	if correlated {
		return prog.execWithParent(m)
	}
	return m.runSubOnce(slot, prog, m.pager)
}

// dbPager resolves a compile-time db index (dbIndexOf: 0 for this Program's
// pager, i+1 for an ATTACHed database) to its *ReadOnlyPager. Used by
// OpOpenRead and OpOpenDerived (a foreign-qualified view's body runs against
// its own pager).
//
// The index is baked in at compile time, while the attached set can change
// between runs. Cached programs are dropped when it does, but a stale index is
// still reported as an error rather than indexing off the slice.
func (m *vdbe) dbPager(dbIdx int) (*ReadOnlyPager, error) {
	if dbIdx == 0 {
		return m.pager, nil
	}
	if dbIdx-1 >= len(m.pager.attachedReaders) {
		return nil, fmt.Errorf("vdbe: attached database index %d is out of range (%d attached)", dbIdx, len(m.pager.attachedReaders))
	}
	return m.pager.attachedReaders[dbIdx-1].pager, nil
}

// runSubOnce runs prog (an uncorrelated subquery, derived table or view) at
// most once per execution, caching its rows in slot -- OP_Once plus
// materialize. pager is normally m.pager, but a foreign-qualified view's body
// (OpOpenDerived, derivedSource.dbIdx) runs against the attached pager it was
// compiled for (see dbPager, resolveViewSource).
func (m *vdbe) runSubOnce(slot int, prog *Program, pager *ReadOnlyPager) ([][]Value, error) {
	e := &m.subCache[slot]
	if e.done {
		return e.rows, nil
	}
	// A LIVE sub-program (a trigger's WHEN guard subquery, a trigger body
	// statement's read) is lowered again HERE, against the database as it
	// stands at this instant, rather than run against the image the firing
	// statement compiled over -- see vdbe_live_read.go. Below the cache check
	// on purpose: OP_Once's already-run bits live in the per-invocation
	// VdbeFrame (vdbe.c:7582), so the re-lowering is paid once per firing,
	// never once per row. A no-op (one nil compare) for every other program.
	prog, pager, err := m.liveLower(prog, pager)
	if err != nil {
		return nil, err
	}
	rows, err := prog.execTrig(pager, m.params, m)
	if err != nil {
		return nil, err
	}
	e.rows = rows
	e.done = true
	return rows, nil
}

// runStmtOnce is runSubOnce for a derivedSource.stmtOnce body: its rows are
// kept on the statement's root machine, so every run of the program holding
// the source reads the first one's.
func (m *vdbe) runStmtOnce(slot int, prog *Program, pager *ReadOnlyPager) ([][]Value, error) {
	root := m.stmtRoot()
	if rows, ok := root.stmtOnceRows[prog]; ok {
		return rows, nil
	}
	rows, err := m.runSubOnce(slot, prog, pager)
	if err != nil {
		return nil, err
	}
	if root.stmtOnceRows == nil {
		root.stmtOnceRows = map[*Program][][]Value{}
	}
	root.stmtOnceRows[prog] = rows
	return rows, nil
}

// runVtabOnce is runSubOnce for a virtual-table row source (resolveVtabSource):
// materializeVtab is called directly, and its rowids are cached too, since a
// vtab cursor exposes a real rowid (openMaterializedCursor). pager is ds.tbl's
// owning pager; m.params supplies the current bound parameters for a
// table-valued function's arguments and pushed-down constraints, which is why
// this runs at execution time.
//
// ds.vtabTrig (the trigger context the source was resolved under) and m (whose
// trigNew/trigOld hold the firing row) let "json_each(NEW.x)" in a trigger body
// name the firing row.
func (m *vdbe) runVtabOnce(slot int, ds *derivedSource, pager *ReadOnlyPager) ([][]Value, []int64, error) {
	e := &m.subCache[slot]
	if e.done {
		return e.rows, e.rowids, nil
	}
	_, rows, rowids, err := pager.materializeVtab(*ds.vtab, m.params, m.outer, ds.vtabTrig, m, nil)
	if err != nil {
		return nil, nil, err
	}
	e.rows = rows
	e.rowids = rowids
	e.done = true
	return rows, rowids, nil
}

// stmtRoot is the outermost machine of the statement m is part of: the one
// execution state shared by every sub-program (a CTE body's rows, for one) lives
// on.
func (m *vdbe) stmtRoot() *vdbe {
	for {
		switch {
		case m.cteRoot != nil:
			return m.cteRoot
		case m.parent != nil:
			m = m.parent
		default:
			return m
		}
	}
}

// cteShared reports whether every reference to ds's CTE reads the one run of
// its body the first made (runCTEOnce).
func (ds *derivedSource) cteShared() bool {
	return ds.cte.shared()
}

func (r *cteRef) shared() bool {
	b := r.binding
	return b.sharedBody() || b.m10d == cteM10dNo && b.uses() >= 2 && r.placement == cteRefMaterialized
}

// unplaced is runCTEOnce's refusal: references to an AS NOT MATERIALIZED CTE
// whose body is not deterministic, from a FROM clause whose coding is not known.
func (r *cteRef) unplaced() error {
	b := r.binding
	if b.m10d == cteM10dNo && b.uses() >= 2 && r.placement == cteRefUnknown && selectCallsNondeterministicFunc(b.core) {
		return fmt.Errorf("%w: CTE %s is AS NOT MATERIALIZED, not deterministic and referenced %d times from a FROM clause whose coding is not known", errVDBEUnsupported, r.name, b.uses())
	}
	return nil
}

// firingShared reports whether ds reads a CTE whose body reads the firing row
// from the one run of it its references share (runFiringCTE).
func (ds *derivedSource) firingShared() bool {
	return ds.firingCTE != nil && ds.firingCTE.shared()
}

// runFiringCTE is runSubOnce for a CTE body that reads a trigger's firing row
// (derivedSource.firingCTE). C materializes it under OP_Once in the trigger's
// own frame, so the references it shares read one run per firing; here that
// frame is the root of the firing's machines (runTriggerSub), where the rows
// are kept as runCTEOnce keeps a statement's.
func (m *vdbe) runFiringCTE(slot int, ds *derivedSource, pager *ReadOnlyPager) ([][]Value, error) {
	if err := ds.firingCTE.unplaced(); err != nil {
		return nil, err
	}
	if !ds.firingCTE.shared() {
		return m.runSubOnce(slot, ds.prog, pager)
	}
	e := &m.subCache[slot]
	if e.done {
		return e.rows, nil
	}
	b, root := ds.firingCTE.binding, m.stmtRoot()
	if rows, ok := root.cteRows[b]; ok {
		e.rows, e.done = rows, true
		return rows, nil
	}
	rows, err := m.runSubOnce(slot, ds.prog, pager)
	if err != nil {
		return nil, err
	}
	if root.cteRows == nil {
		root.cteRows = map[*cteBinding][][]Value{}
	}
	root.cteRows[b] = rows
	return rows, nil
}

// runCTEOnce is runSubOnce for an ordinary CTE row source (resolveCTESource):
// resolveCTERows is called directly, with m.params, at execution time. A
// recursive CTE never reaches here; it opens a compiled queue program. A CTE
// exposes no rowid (openDerivedCursor).
//
// A body every reference shares (cteBinding.sharedBody) runs once per statement
// execution, on the outermost machine, whichever reference reaches it first.
func (m *vdbe) runCTEOnce(slot int, ds *derivedSource, pager *ReadOnlyPager) ([][]Value, error) {
	e := &m.subCache[slot]
	if e.done {
		return e.rows, nil
	}
	b := ds.cte.binding
	// C's choice per reference (sqlite3Select, select.c:8055): a co-routine runs
	// the body afresh; otherwise the first uncorrelated materialization is
	// published in CteUse and every later non-co-routine reference reuses it.
	// AS MATERIALIZED, or two references without NOT MATERIALIZED, rule out the
	// co-routine for all of them (b.sharedBody). For AS NOT MATERIALIZED the
	// FROM list decides (cteRefPlacementOf), so "FROM t a, t b" shares one run
	// while "(SELECT r FROM t) = (SELECT r FROM t)" runs it twice. Only a body
	// that is not deterministic can tell the two apart, so only that one is
	// declined when the placement is unknown.
	shared := ds.cteShared()
	if err := ds.cte.unplaced(); err != nil {
		return nil, err
	}
	root := m.stmtRoot()
	if shared {
		if rows, ok := root.cteRows[b]; ok {
			e.rows, e.done = rows, true
			return rows, nil
		}
	}
	_, rows, err := pager.resolveCTERows(ds.cte.name, b, m.params)
	if err != nil {
		return nil, err
	}
	if shared {
		if root.cteRows == nil {
			root.cteRows = map[*cteBinding][][]Value{}
		}
		root.cteRows[b] = rows
	}
	e.rows = rows
	e.done = true
	return rows, nil
}

// gatherScopesRow builds a MATCH opcode's per-row evalCtx.vals -- one flat
// []Value spanning every table in scopes at its tableScope.offset -- from the
// current row of each backing cursor, as gatherCursorRow does for aggregates.
// A NullRow'd LEFT-join cursor contributes NULLs.
//
// colBases, when non-nil, is compileScope.colBase per scope: a member of a
// materialized parenthesized join group shares its cursor with the others, and
// cur.row is the group's full row, so colBases[i] locates this member's slice.
// Exactly len(ts.cols) values are copied, never len(cur.row), so a copy cannot
// overrun.
func (m *vdbe) gatherScopesRow(scopes []tableScope, cursors []int, colBases []int) ([]Value, error) {
	n := 0
	for _, ts := range scopes {
		if end := ts.offset + len(ts.cols); end > n {
			n = end
		}
	}
	row := make([]Value, n)
	for i, ts := range scopes {
		cur := m.cursors[cursors[i]]
		vals, err := cur.fullRow()
		if err != nil {
			return nil, err
		}
		cb := 0
		if colBases != nil {
			cb = colBases[i]
		}
		w := len(ts.cols)
		if cb+w > len(vals) {
			w = len(vals) - cb // defensive: never read past the shared row either
		}
		if w > 0 {
			copy(row[ts.offset:ts.offset+w], vals[cb:cb+w])
		}
	}
	return row, nil
}

// buildOuterEvalCtx reconstitutes the enclosing queries' evalCtx chain from
// their live frames, so an aggregate opcode's context can resolve a correlated
// column through evalCtx.outer. frames is Program.OuterFrames (index 0 = the
// immediate parent); parent is the invoking frame. The chain is built
// outermost first. A missing frame or closed cursor contributes nothing, so an
// unresolvable reference is a "no such column" error, never a wrong value.
func buildOuterEvalCtx(frames []outerFrameInfo, parent *vdbe) (*evalCtx, error) {
	if len(frames) == 0 || parent == nil {
		return nil, nil
	}
	// frames[i] belongs to the frame i steps ABOVE the sub-Program, i.e. parent
	// walked i times through .parent.
	at := make([]*vdbe, len(frames))
	fr := parent
	for i := range frames {
		at[i] = fr
		if fr == nil {
			continue
		}
		fr = fr.parent
	}
	var ctx *evalCtx
	for i := len(frames) - 1; i >= 0; i-- {
		f, m := frames[i], at[i]
		if m == nil {
			continue
		}
		vals, rowids, err := m.gatherFrameRow(f.scopes, f.cursors)
		if err != nil {
			return nil, err
		}
		ctx = &evalCtx{tables: f.scopes, vals: vals, rowids: rowids, outer: ctx, pager: m.pager, params: m.params}
	}
	return ctx, nil
}

// gatherFrameRow is gatherScopesRow plus the parallel per-scope rowid slice
// (the rowid/oid/_rowid_ pseudo-column resolveColumn reads), and tolerant of a
// cursor that is not open: buildOuterEvalCtx runs at an arbitrary point in the
// enclosing statement's execution, where gatherScopesRow's callers (a MATCH/
// fts opcode inside that statement's own scan body) can assume every cursor is
// live and this cannot.
func (m *vdbe) gatherFrameRow(scopes []tableScope, cursors []int) ([]Value, []Value, error) {
	n := 0
	for _, ts := range scopes {
		if end := ts.offset + len(ts.cols); end > n {
			n = end
		}
	}
	row := make([]Value, n)
	rowids := make([]Value, len(scopes))
	for i, ts := range scopes {
		if i >= len(cursors) || cursors[i] < 0 || cursors[i] >= len(m.cursors) {
			continue
		}
		cur := m.cursors[cursors[i]]
		if cur == nil {
			continue
		}
		vals, err := cur.fullRow()
		if err != nil {
			return nil, nil, err
		}
		end := ts.offset + len(vals)
		if end > n {
			end = n
		}
		if end > ts.offset {
			copy(row[ts.offset:end], vals)
		}
		if !cur.rowidNull {
			rowids[i] = Value{Typ: Int, I: int64(cur.rowid)}
		}
	}
	return row, rowids, nil
}

// inSubMembership is IN's three-valued logic against a materialized subquery
// result (first column only): an empty set makes IN false and NOT IN true even
// for a NULL X; otherwise matches and NULLs are tracked and combined by
// finalizeIn.
//
// aff is the combined comparison affinity (comparisonAffinity) and is applied
// to both operands, as OpEq does: TEXT x IN (SELECT intcol) compares
// numerically (subquery.test).
func inSubMembership(xs []Value, rows [][]Value, affs []affinity, colls []string, not bool, enc TextEncoding) Value {
	if len(rows) == 0 {
		// An EMPTY set is FALSE (and NOT IN TRUE) whatever the probe holds,
		// NULL components included -- verified for the row-value form too:
		// "(NULL,1) IN (SELECT 1,2 WHERE 0)" is 0 and its NOT IN is 1.
		return boolValue(not)
	}
	anyTrue, anyNull := false, false
	for _, row := range rows {
		// One row's row-value equality is "x[0]=row[0] AND x[1]=row[1] AND ...",
		// under three-valued AND: a definite FALSE on ANY column decides the
		// whole row FALSE even when another column compared NULL, so the scan
		// below stops at the first definite mismatch but keeps looking after a
		// NULL one. Confirmed against the oracle: "(1,NULL) IN (SELECT 3,4)" is
		// 0 (column 0 definitely differs), while "(1,NULL) IN (SELECT 1,2)" is
		// NULL and "(1,NULL) IN (SELECT 1,2 UNION ALL SELECT 3,4)" is NULL.
		eq, sawNull := true, false
		for i := range xs {
			lv, rv := xs[i], row[i]
			if lv.Typ == Null || rv.Typ == Null {
				sawNull = true
				continue
			}
			switch {
			case isNumericAffinity(affs[i]):
				lv = applyAffinityToValue(lv, affNumeric)
				rv = applyAffinityToValue(rv, affNumeric)
			case affs[i] == affText:
				lv = applyAffinityToValue(lv, affText)
				rv = applyAffinityToValue(rv, affText)
			}
			if compareValuesCollatedEnc(lv, rv, colls[i], enc) != 0 {
				eq = false
				break
			}
		}
		switch {
		case !eq: // a definite non-match: contributes nothing
		case sawNull:
			anyNull = true
		default:
			anyTrue = true
		}
	}
	return finalizeIn(anyTrue, anyNull, not)
}

// autoIndexOrderCursor permutes a materialized cursor's rows into the order
// SQLite's transient automatic index over the same table yields them in: key
// order, where the key is constructAutomaticIndex's (constrained columns, then
// covering columns, then rowid) and each column compares under its own
// collating sequence. See autoIndexKey (where_plan.go) for why one sort
// reproduces the seek's per-probe visit order, and OpAutoIndexOrder
// (vdbe_op.go) for the guarantee that only the ORDER changes.
//
// The rowid is the last key column, so no two rows can tie; the sort is stable
// anyway rather than relying on that.
func autoIndexOrderCursor(cur *vdbeCursor, key *autoIndexKey, enc TextEncoding) {
	autoIndexOrderCursorUntil(cur, key, enc, cur.pager.interruptFlag())
}

// autoIndexOrderCursorUntil is autoIndexOrderCursor stopping its sort when
// intr is set, the rows then left in no order (sortStop).
func autoIndexOrderCursorUntil(cur *vdbeCursor, key *autoIndexKey, enc TextEncoding, intr *atomic.Bool) {
	// Both orders below compare rows by COLUMN, so a row store's deferred
	// fix-ups (vdbeCursor.lazyNorm) have to be applied first: a stored IPK slot
	// is NULL where the key wants the rowid.
	cur.normalizeRowsNow()
	if key != nil && key.multiOr != nil {
		// A WHERE_MULTI_OR loop's order is a CONCATENATION of one sub-scan per
		// disjunct, not a single b-tree key. See multiOrOrderCursor
		// (vdbe_cursor.go) and multiOrOrder (vdbe_op.go).
		multiOrOrderCursor(cur, key.multiOr, enc)
		return
	}
	perm, _, ok := autoIndexOrderPerm(cur, key, enc, intr, nil, nil)
	if !ok {
		return
	}
	rows := make([][]Value, len(perm))
	rowids := make([]uint64, len(perm))
	for i, p := range perm {
		rows[i], rowids[i] = cur.rows[p], cur.rowids[p]
	}
	cur.rows, cur.rowids = rows, rowids
}

// autoIndexOrderPerm sorts the positions of cur's rows into key's order, in
// perm's storage and with flat's as scratch, both handed back for reuse. ok is
// false when there is nothing to sort or the order cannot be computed, and the
// rows then stay as they are. A lazyNorm cursor's stored rows are read as
// advance fixes them up.
func autoIndexOrderPerm(cur *vdbeCursor, key *autoIndexKey, enc TextEncoding, intr *atomic.Bool, perm []int, flat []int64) ([]int, []int64, bool) {
	if key == nil || len(key.cols) == 0 || len(cur.rowids) != len(cur.rows) || len(cur.rows) < 2 {
		return perm, flat, false
	}
	r, ok := autoIndexKeyReaderOf(cur, key)
	if !ok {
		return perm, flat, false
	}
	// An integer -- an INTEGER column's, and the rowid -- compares as one under
	// any collating sequence: the leading key columns every row holds as an
	// INTEGER are copied out flat once and compared as int64s, and only rows
	// they leave tied fetch the rest as Values.
	n, nk := len(cur.rows), len(key.cols)
	if last := nk - 1; key.cols[last] == xnRowid && !cur.seqIDs && (last >= len(key.desc) || !key.desc[last]) && rowidsAscend(cur.rowids) {
		// Rows already in rowid order tie on the rest of the key in it too:
		// the trailing rowid is their position, which settles every tie.
		nk = last
		if nk == 0 {
			return perm, flat, false
		}
	}
	// Column-major, flat[k*n+i] for row i: a column is copied while it holds
	// INTEGERs, and the first that does not ends the run.
	lead := 0
	flat = flat[:0]
	for lead < nk && r.at(0, lead).Typ == Int {
		at := len(flat)
		flat = slices.Grow(flat, (nk-lead)*n)
		i := 0
		for ; i < n; i++ {
			v := r.at(i, lead)
			if v.Typ != Int {
				break
			}
			flat = append(flat, v.I)
		}
		if i < n {
			flat = flat[:at]
			break
		}
		lead++
	}
	extra := 0
	if lead == nk {
		extra = n // the radix sort's scratch
	}
	buf := slices.Grow(perm[:0], n+extra)[:n+extra]
	perm = buf[:n]
	for i := range perm {
		perm[i] = i
	}
	stop := &sortStop{f: intr}
	if lead == 0 {
		autoIndexSortValues(perm, key, r.at, enc, stop)
	} else {
		isDesc := func(k int) bool { return k < len(key.desc) && key.desc[k] }
		if lead == nk {
			radixSortPerm(perm, buf[n:], flat, lead, isDesc)
			return perm, flat, true
		}
		desc := func(k, c int) int {
			if isDesc(k) {
				return -c // a DESC column, as autoIndexSortValues explains
			}
			return c
		}
		// Stable by the last comparison, on the rows' original positions,
		// which makes the order total: an unstable sort then gives exactly
		// the stable one's permutation, in O(n log n) where
		// sort.SliceStable's in-place merges took most of a 100,000-row
		// scan's time.
		slices.SortFunc(perm, func(a, b int) int {
			if stop.now() {
				return 0
			}
			for k := range lead {
				if ka, kb := flat[k*n+a], flat[k*n+b]; ka != kb {
					return desc(k, cmp.Compare(ka, kb))
				}
			}
			for k := lead; k < nk; k++ {
				if c := compareValuesCollatedEnc(r.at(a, k), r.at(b, k), key.colls[k], enc); c != 0 {
					return desc(k, c)
				}
			}
			return a - b
		})
	}
	return perm, flat, true
}

func rowidsAscend(rowids []uint64) bool {
	for i := 1; i < len(rowids); i++ {
		if int64(rowids[i-1]) >= int64(rowids[i]) {
			return false
		}
	}
	return true
}

// radixSortPerm stably sorts perm, row positions, by the lead int64 keys flat
// holds for each, column-major, descending where desc says: the comparison
// sort with nothing past the integers, in linear time. An LSD radix sort, one
// pass per byte that differs between the keys; tmp is perm's length.
func radixSortPerm(perm, tmp []int, flat []int64, lead int, desc func(int) bool) {
	out, n := perm, len(perm)
	var count [256]int
	for k := lead - 1; k >= 0; k-- {
		// The sign bit flipped orders int64s as uint64s; every other bit
		// flipped too reverses them.
		flip := uint64(1) << 63
		if desc(k) {
			flip = ^flip
		}
		col := flat[k*n : k*n+n]
		or, and := uint64(0), ^uint64(0)
		for _, v := range col {
			u := uint64(v) ^ flip
			or, and = or|u, and&u
		}
		for shift := 0; shift < 64; shift += 8 {
			if (or^and)>>shift&0xff == 0 {
				continue
			}
			count = [256]int{}
			for _, v := range col {
				count[(uint64(v)^flip)>>shift&0xff]++
			}
			sum := 0
			for b, c := range count {
				count[b], sum = sum, sum+c
			}
			for _, p := range perm {
				b := (uint64(col[p]) ^ flip) >> shift & 0xff
				tmp[count[b]] = p
				count[b]++
			}
			perm, tmp = tmp, perm
		}
	}
	if &perm[0] != &out[0] {
		copy(out, perm)
	}
}

// autoIndexKeyValues returns the value of key column k for the cursor's row i:
// the row's column, the rowid for the trailing XN_ROWID column, or for an
// XN_EXPR column the index expression computed from that row, which is what the
// index stores and so what its walk is ordered by. Expression values are
// computed once per row up front. ok is false when an expression key column has
// no program or fails on a row: the walk's order is then unknown, and the
// cursor is left as it is.
func autoIndexKeyValues(cur *vdbeCursor, key *autoIndexKey) (at func(i, k int) Value, ok bool) {
	r, ok := autoIndexKeyReaderOf(cur, key)
	if !ok {
		return nil, false
	}
	return r.at, true
}

// autoIndexKeyReader is autoIndexKeyValues' reader without the closure, which
// is an allocation.
type autoIndexKeyReader struct {
	cur      *vdbeCursor
	key      *autoIndexKey
	exprVals [][]Value // [k][row], only for xnExpr positions
}

func autoIndexKeyReaderOf(cur *vdbeCursor, key *autoIndexKey) (autoIndexKeyReader, bool) {
	var exprVals [][]Value
	for k, kc := range key.cols {
		if kc != xnExpr {
			continue
		}
		if k >= len(key.exprs) || key.exprs[k] == nil || cur.tbl == nil {
			return autoIndexKeyReader{}, false
		}
		if exprVals == nil {
			exprVals = make([][]Value, len(key.cols))
		}
		scope := tableScope{name: cur.tbl.name, cols: cur.tbl.cols, colIndex: buildColIndex(cur.tbl.cols), noRowid: cur.tbl.withoutRowid}
		vals := make([]Value, len(cur.rows))
		for i, row := range cur.rows {
			if len(row) < len(cur.tbl.cols) {
				padded := make([]Value, len(cur.tbl.cols))
				copy(padded, row)
				row = padded
			}
			ctx := &evalCtx{tables: []tableScope{scope}, vals: row, rowids: []Value{{Typ: Int, I: int64(cur.rowids[i])}}, pager: cur.pager, params: cur.params}
			v, err := key.exprs[k].eval(ctx)
			if err != nil {
				return autoIndexKeyReader{}, false
			}
			vals[i] = v
		}
		exprVals[k] = vals
	}
	return autoIndexKeyReader{cur: cur, key: key, exprVals: exprVals}, true
}

func (r *autoIndexKeyReader) at(i, k int) Value {
	cur := r.cur
	kc := r.key.cols[k]
	if kc == xnExpr {
		return r.exprVals[k][i]
	}
	if kc < 0 {
		// The trailing XN_ROWID column. Compared as the signed integer
		// OpRowid reports, which is how the b-tree orders it.
		if cur.seqIDs {
			return Value{Typ: Int, I: int64(i)}
		}
		return Value{Typ: Int, I: int64(cur.rowids[i])}
	}
	row := cur.rows[i]
	if kc >= len(row) {
		return Value{Typ: Null}
	}
	v := row[kc]
	if cur.lazyNorm {
		// normalizeStored's fix-ups, for this one column.
		switch tbl := cur.rowStore; {
		case kc == tbl.ipkIndex && v.Typ == Null:
			v = Value{Typ: Int, I: int64(cur.rowids[i])}
		case kc < len(tbl.cols) && tbl.cols[kc].Aff == affReal && v.Typ == Int:
			v = Value{Typ: Float, F: float64(v.I)}
		}
	}
	return v
}

// sweepOrderCursor is autoIndexOrderCursor for a RIGHT/FULL join operand
// before its unmatched-row sweep: the rows move into key order together with
// the matched marks the main loop left on them. false when the key cannot be
// computed.
func sweepOrderCursor(cur *vdbeCursor, key *autoIndexKey, enc TextEncoding) bool {
	cur.normalizeRowsNow()
	if len(cur.rowids) != len(cur.rows) {
		return false
	}
	if len(cur.rows) < 2 {
		return true
	}
	at, ok := autoIndexKeyValues(cur, key)
	if !ok {
		return false
	}
	perm := make([]int, len(cur.rows))
	for i := range perm {
		perm[i] = i
	}
	autoIndexSortValues(perm, key, at, enc, nil)
	rows := make([][]Value, len(perm))
	rowids := make([]uint64, len(perm))
	var matched []bool
	if cur.matched != nil {
		matched = make([]bool, len(perm))
	}
	for i, p := range perm {
		rows[i], rowids[i] = cur.rows[p], cur.rowids[p]
		if matched != nil && p < len(cur.matched) {
			matched[i] = cur.matched[p]
		}
	}
	cur.rows, cur.rowids, cur.matched = rows, rowids, matched
	return true
}

// autoIndexSortValues is autoIndexOrderCursor's sort over keys that are not
// all integers: each comparison fetches the values and compares them under
// their columns' collating sequences. Keys that are all integers or NULLs
// are copied out flat and compared as int64s, a NULL before every integer.
func autoIndexSortValues(perm []int, key *autoIndexKey, at func(i, k int) Value, enc TextEncoding, stop *sortStop) {
	if autoIndexSortInts(perm, key, at, stop) || autoIndexSortNums(perm, key, at, stop) {
		return
	}
	if !isUTF16(enc) && len(key.colls) >= len(key.cols) && !slices.ContainsFunc(key.colls[:len(key.cols)], func(c string) bool { return !binaryCollation(c) }) &&
		sortBySortKeys(perm, len(key.cols), at, func(k int) bool { return k < len(key.desc) && key.desc[k] }, stop) {
		return
	}
	// Each key read once: at may be dear (a segment join's table finds a
	// row's segment on every call), and the sort would call it n log n times.
	nk := len(key.cols)
	vals := make([]Value, len(perm)*nk)
	for i := range perm {
		for k := range nk {
			vals[i*nk+k] = at(i, k)
		}
	}
	slices.SortFunc(perm, func(a, b int) int {
		if stop.now() {
			return 0
		}
		for k := range key.cols {
			c := compareValuesCollatedEnc(vals[a*nk+k], vals[b*nk+k], key.colls[k], enc)
			if c != 0 {
				if k < len(key.desc) && key.desc[k] {
					// A DESC key column: the b-tree stores it reversed, so the
					// walk visits its values from largest to smallest. NULLs,
					// which sort first ascending, therefore come LAST here --
					// which is exactly what negating the comparison gives.
					return -c
				}
				return c
			}
		}
		return a - b
	})
}

// autoIndexSortInts is autoIndexSortValues over keys every row holds as an
// INTEGER or a NULL, reporting false, with perm untouched, when one is
// anything else. An integer compares as one under any collating sequence,
// and a NULL sorts before it, as compareValuesCollatedEnc orders them.
func autoIndexSortInts(perm []int, key *autoIndexKey, at func(i, k int) Value, stop *sortStop) bool {
	nk := len(key.cols)
	n := len(perm)
	flat := make([]int64, n*nk)
	nulls := make([]bool, n*nk)
	for i := range n {
		for k := range nk {
			switch v := at(i, k); v.Typ {
			case Int:
				flat[i*nk+k] = v.I
			case Null:
				nulls[i*nk+k] = true
			default:
				return false
			}
		}
	}
	slices.SortFunc(perm, func(a, b int) int {
		if stop.now() {
			return 0
		}
		for k := range nk {
			ia, ib := a*nk+k, b*nk+k
			c := 0
			switch {
			case nulls[ia] && nulls[ib]:
			case nulls[ia]:
				c = -1
			case nulls[ib]:
				c = 1
			default:
				c = cmp.Compare(flat[ia], flat[ib])
			}
			if c != 0 {
				if k < len(key.desc) && key.desc[k] {
					return -c // as autoIndexSortValues explains
				}
				return c
			}
		}
		return a - b
	})
	return true
}

// autoIndexSortNums is autoIndexSortInts over keys every row holds as an
// INTEGER, a REAL or a NULL, which compareValuesCollatedEnc orders a NULL
// first and the numbers by compareNumeric.
func autoIndexSortNums(perm []int, key *autoIndexKey, at func(i, k int) Value, stop *sortStop) bool {
	nk := len(key.cols)
	n := len(perm)
	bits := make([]int64, n*nk)
	typs := make([]ValueType, n*nk)
	for i := range n {
		for k := range nk {
			v := at(i, k)
			switch v.Typ {
			case Int:
				bits[i*nk+k] = v.I
			case Float:
				bits[i*nk+k] = int64(math.Float64bits(v.F))
			case Null:
			default:
				return false
			}
			typs[i*nk+k] = v.Typ
		}
	}
	num := func(j int) Value {
		if typs[j] == Float {
			return Value{Typ: Float, F: math.Float64frombits(uint64(bits[j]))}
		}
		return Value{Typ: Int, I: bits[j]}
	}
	slices.SortFunc(perm, func(a, b int) int {
		if stop.now() {
			return 0
		}
		for k := range nk {
			ia, ib := a*nk+k, b*nk+k
			c := 0
			switch na, nb := typs[ia] == Null, typs[ib] == Null; {
			case na && nb:
			case na:
				c = -1
			case nb:
				c = 1
			default:
				c = compareNumeric(num(ia), num(ib))
			}
			if c != 0 {
				if k < len(key.desc) && key.desc[k] {
					return -c // as autoIndexSortValues explains
				}
				return c
			}
		}
		return a - b
	})
	return true
}

// rowSubCmpColumn compares ONE column position of a row-value comparison under
// that position's affinity and collating sequence, exactly as the scalar
// comparison opcode at that position would (the same three lines
// inSubMembership uses above, factored out so the two can never drift). ok is
// false when either side is NULL, i.e. when the position's own comparison is
// the UNKNOWN of three-valued logic rather than a definite ordering.
func rowSubCmpColumn(lv, rv Value, aff affinity, coll string, enc TextEncoding) (int, bool) {
	if lv.Typ == Null || rv.Typ == Null {
		return 0, false
	}
	switch {
	case isNumericAffinity(aff):
		lv = applyAffinityToValue(lv, affNumeric)
		rv = applyAffinityToValue(rv, affNumeric)
	case aff == affText:
		lv = applyAffinityToValue(lv, affText)
		rv = applyAffinityToValue(rv, affText)
	}
	return compareValuesCollatedEnc(lv, rv, coll, enc), true
}

// rowSubCompare evaluates a row-value comparison against a multi-column
// subquery -- "(a,b) <op> (SELECT x,y FROM t)" or mirrored (OpRowSub). probe
// holds the row value's elements and rows the subquery's result.
//
// Only the first row is consulted, and no rows means a row of all NULLs --
// exactly as a zero-row scalar subquery is NULL:
//
//	(1,2) =      (SELECT a,b FROM e) -> NULL    ==  (1,2) =      (NULL,NULL)
//	(1,2) IS     (SELECT a,b FROM e) -> 0       ==  (1,2) IS     (NULL,NULL)
//	(1,2) IS NOT (SELECT a,b FROM e) -> 1       ==  (1,2) IS NOT (NULL,NULL)
//
// The comparison is desugarRowCompare/desugarRowLex's equivalence, evaluated
// here because the subquery must run once:
//
//   - "=" / "IS": AND of per-column comparisons; "<>" / "IS NOT": OR of their
//     negations. A definite difference anywhere decides, even with a NULL
//     elsewhere. IS / IS NOT are NULL-safe and never yield NULL.
//   - "<" "<=" ">" ">=": lexicographic. The first unequal position decides; a
//     NULL reached first makes the result NULL; all-equal falls to whether the
//     operator admits equality.
func rowSubCompare(probe []Value, rows [][]Value, plan *rowSubPlan, enc TextEncoding) Value {
	sub := make([]Value, len(probe)) // the zero Value is NULL: the no-rows case
	if len(rows) > 0 {
		copy(sub, rows[0])
	}
	lhs, rhs := probe, sub
	if plan.subOnLeft {
		lhs, rhs = sub, probe
	}
	switch plan.op {
	case "<", "<=", ">", ">=":
		for i := range lhs {
			cmp, ok := rowSubCmpColumn(lhs[i], rhs[i], plan.affs[i], plan.colls[i], enc)
			if !ok {
				return Value{Typ: Null}
			}
			if cmp != 0 {
				wantLess := plan.op == "<" || plan.op == "<="
				return boolValue((cmp < 0) == wantLess)
			}
		}
		// Every position compared equal: only "<=" and ">=" are satisfied.
		return boolValue(plan.op == "<=" || plan.op == ">=")
	}
	nullSafe := plan.op == "IS" || plan.op == "IS NOT"
	// negated is the OR family: a definite per-column difference makes it TRUE
	// where the AND family makes it FALSE.
	negated := plan.op == "!=" || plan.op == "<>" || plan.op == "IS NOT"
	anyDiff, anyNull := false, false
	for i := range lhs {
		lv, rv := lhs[i], rhs[i]
		if nullSafe {
			switch {
			case lv.Typ == Null && rv.Typ == Null: // NULL IS NULL: equal
			case lv.Typ == Null || rv.Typ == Null:
				anyDiff = true
			default:
				if cmp, _ := rowSubCmpColumn(lv, rv, plan.affs[i], plan.colls[i], enc); cmp != 0 {
					anyDiff = true
				}
			}
			continue
		}
		cmp, ok := rowSubCmpColumn(lv, rv, plan.affs[i], plan.colls[i], enc)
		switch {
		case !ok:
			anyNull = true
		case cmp != 0:
			anyDiff = true
		}
	}
	switch {
	case anyDiff:
		return boolValue(negated)
	case anyNull: // never reachable for IS / IS NOT, which are NULL-safe
		return Value{Typ: Null}
	default:
		return boolValue(!negated)
	}
}

// exec runs prog to completion and returns the rows emitted by its
// OpResultRow instructions. A FROM-less SELECT emits at most one row, but the
// loop is written generally (any number of OpResultRow executions accumulate).
// pager is only consulted by the cursor opcodes (OpOpenRead); it may be nil
// for a program that never emits one (e.g. every FROM-less program compiled
// by compileSelectNoFrom).
func (prog *Program) exec(pager *ReadOnlyPager, params []Value) (rows [][]Value, err error) {
	return prog.execOuter(pager, nil, params)
}

// execTrig is exec for a LIVE sub-program lowered inside a trigger body: it
// seeds the fresh machine with the firing row so the OpParam reads that
// lowering emitted for NEW./OLD. read the same values the enclosing body does.
//
// A sub-program runs on its own machine (execOuter builds one carrying the
// pager and the params and nothing else), which is exactly why this has to be
// threaded rather than inherited. Everything else stays unshared on purpose --
// no cursors, no write context, no frame -- so this widens what a live
// sub-program can see by precisely the one row its compile was allowed to
// name. See vdbe_live_read.go's trigOnlyOuter.
func (prog *Program) execTrig(pager *ReadOnlyPager, params []Value, from *vdbe) (rows [][]Value, err error) {
	return prog.execOuterTrig(pager, nil, params, from)
}

// execCompoundBody runs a Compound-carrying Program (see Program.Compound's
// own doc comment, vdbe_op.go) by delegating straight to the compiled
// compoundProgram's own execOuter, discarding the column names it also returns
// (the caller already has prog.ColNames, computed identically by
// compileSubProgramCompound from the same first arm). This is the
// CURSOR-FRAME-LESS entry: a compound whose arms bound an outer CURSOR runs
// through execWithParent instead, which threads the live parent frame into
// every arm (compoundProgram.execFrom). outer is the live enclosing ROW, which
// is a different channel and is threaded here -- dropping it left an arm's
// aggregate evaluation (aggResult, vdbe_agg.go) with no view of the row the
// compound was being evaluated for.
func (prog *Program) execCompoundBody(pager *ReadOnlyPager, outer *evalCtx, params []Value, from *vdbe) (rows [][]Value, err error) {
	_, rows, err = prog.Compound.execFrom(pager, params, nil, outer, from)
	return rows, err
}

// likeCaseSensitive reports the connection's "PRAGMA case_sensitive_like"
// setting for this run, read from the pager SnapshotPager stamped it onto (the
// VDBE analogue of evalCtx.likeCaseSensitive). A nil pager -- a pager-free run
// that touches no connection -- defaults to false (case-insensitive), matching
// the engine's prior unconditional LIKE behavior.
func (m *vdbe) likeCaseSensitive() bool {
	if m == nil {
		return false
	}
	if m.pager != nil {
		return m.pager.caseSensitiveLike
	}
	// A WRITE program has no pager of its own, so the flag comes from the
	// session it is writing for. Without this, "INSERT INTO t VALUES('AbC')
	// RETURNING x LIKE 'ab%'" under "PRAGMA case_sensitive_like=ON" answered 1
	// where the 3.53.3 oracle answers 0 -- the compiled RETURNING is evaluated
	// by this machine, and it was reading a nil pager. The plain SELECT
	// spelling already agreed, which is the control that pins it here.
	if m.wctx != nil && m.wctx.db != nil {
		return m.wctx.db.caseSensitiveLike
	}
	// A POOLED, session-less machine (selfRowExpr.eval, vdbe_run.go) carries
	// the flag directly, seeded from the evalCtx that drives it.
	return m.caseSensitiveLike
}

// execOuter is exec threaded with an enclosing-query evalCtx (outer), used
// when the program is a correlated subquery's body -- so an outer reference
// inside an aggregate item's subquery still resolves. Most callers use exec
// (outer == nil); tryVDBEScan/tryVDBENoFrom/tryVDBENoFromAggregate (vdbe_run.go)
// and compoundProgram.execFrom pass a non-nil one.
func (prog *Program) execOuter(pager *ReadOnlyPager, outer *evalCtx, params []Value) (rows [][]Value, err error) {
	return prog.execOuterTrig(pager, outer, params, nil)
}

// execOuterTrig is execOuter with an optional machine to take the firing
// trigger row from -- see execTrig. from is nil for every ordinary run, which
// is byte-for-byte execOuter's old behaviour.
func (prog *Program) execOuterTrig(pager *ReadOnlyPager, outer *evalCtx, params []Value, from *vdbe) (rows [][]Value, err error) {
	return prog.execOuterTrigCap(pager, outer, params, from, 0)
}

// execOuterTrigCap is execOuterTrig stopping after maxRows result rows when
// maxRows is positive (vdbe.maxRows).
func (prog *Program) execOuterTrigCap(pager *ReadOnlyPager, outer *evalCtx, params []Value, from *vdbe, maxRows int) (rows [][]Value, err error) {
	if pager != nil && pager.cookieTrace != nil && pager.cookieTrace.on {
		pager.cookieTrace.started(prog, pager, "")
	}
	if prog.Compound != nil {
		return prog.execCompoundBody(pager, outer, params, from)
	}
	m := prog.newMachine(pager, outer, params, from)
	m.maxRows = maxRows
	if prog.memberRows && maxRows == 0 && !memberRowsOffForTest {
		seen := &memberSet{}
		m.memberSeen = seen
		defer func() {
			memberRowsLeftOut.Add(int64(seen.dups))
			memberRowsLeftOutNative.Add(int64(seen.native))
		}()
	}
	// Restore the WITH-clause scope this Program was compiled under, for the
	// span of its whole run -- see Program.CTEScopeSnapshot's doc comment. A
	// no-op (nil snapshot) for every Program compiled with no WITH clause in
	// scope, the overwhelmingly common case.
	if prog.CTEScopeSnapshot != nil && pager != nil {
		saved := pager.cteScopes
		pager.cteScopes = prog.CTEScopeSnapshot
		defer func() { pager.cteScopes = saved }()
	}
	rows, err = m.run(prog.Insns)
	// BACK TO THE POOL, because this machine is finished and nobody else can
	// reach it: the rows it produced are fresh slices (OpResultRow copies out of
	// the registers rather than handing them out), and m itself is not stored
	// anywhere -- it is a local that dies here.
	//
	// UNLESS IT YIELDED. A machine that has executed OP_Yield is suspended, not
	// done: it keeps resumePC so a co-routine can step it again (vdbe_stream.go,
	// which builds and holds its own). No caller can resume THIS one, since the
	// only reference is the local above -- but releasing a suspended machine is
	// the kind of thing that becomes wrong the moment someone adds the caller,
	// so the state that says "finished" is what it is tested on.
	if !m.yield {
		prog.putMachine(m)
	}
	return rows, err
}

// newMachine builds the machine execOuterTrig runs prog on, without running
// it: the register file and cursor tables sized from prog, the pager, the
// bound parameters, the enclosing row, and the pseudo-rows taken from from (nil
// for none). A co-routine (subStream, vdbe_stream.go) is the same machine,
// resumed rather than run once.
func (prog *Program) newMachine(pager *ReadOnlyPager, outer *evalCtx, params []Value, from *vdbe) *vdbe {
	m := prog.getMachine()
	m.jx = prog.jitCodeOn(pager)
	m.sorters = make([]*vdbeSorter, prog.NSorters)
	m.distinctSets = make([]*vdbeDistinctSet, prog.NDistinct)
	m.subCache = reuseSubCache(m.subCache, prog.NSubCache)
	m.pager = pager
	m.params = params
	m.outer = outer
	if from != nil {
		m.cteRoot = from.stmtRoot()
		m.trigOld, m.trigNew = from.trigOld, from.trigNew
		m.trigOldRowid, m.trigNewRowid = from.trigOldRowid, from.trigNewRowid
		// The upsert "excluded" row and the RETURNING affected row travel the
		// same channel and for the same reason -- see vdbe.trigExcluded.
		m.trigExcluded, m.trigExcludedRowid = from.trigExcluded, from.trigExcludedRowid
		m.trigReturn, m.trigReturnRowid = from.trigReturn, from.trigReturnRowid
		// A recursive CTE's current row travels the same way: a recursive
		// step runs on its own machine, and so can anything nested inside it
		// (vdbe.recCur).
		m.recCur = from.recCur
	}
	return m
}

// execWithParent runs prog (a CORRELATED subquery's standalone body) in a fresh
// vdbe whose parent points at the enclosing execution's vdbe, so the
// sub-Program's OpOuterColumn/OpOuterRowid read the enclosing row's live
// cursors (the correlation source). Unlike runSubOnce, it is invoked afresh on
// every evaluation of the enclosing expression -- a correlated subquery's
// result depends on the current outer row, so it is never cached. The
// sub-Program runs with the SAME pager and bound-parameter array as the
// enclosing statement (a subquery shares its statement's single bind array).
func (prog *Program) execWithParent(parent *vdbe) (rows [][]Value, err error) {
	// A LIVE correlated body -- an UPDATE SET subquery that reads the table
	// being updated (vdbe_live_read.go's liveRowCtx) -- is lowered again on
	// every call, against the database as this outer row sees it. A no-op for
	// every other program.
	prog, pager, err := parent.liveLower(prog, parent.pager)
	if err != nil {
		return nil, err
	}
	return prog.execWithParentOn(parent, pager)
}

// execWithParentFirst is execWithParent for EXISTS: it stops at the first
// result row and returns it empty (see vdbe.firstRow).
func (prog *Program) execWithParentFirst(parent *vdbe) ([][]Value, error) {
	prog, pager, err := parent.liveLower(prog, parent.pager)
	if err != nil {
		return nil, err
	}
	return prog.execWithParentRun(parent, pager, true, 0)
}

// execWithParentOn is execWithParent over an explicit pager: the parent's own
// for every ordinary body, the fresh image liveLower built for a live one.
func (prog *Program) execWithParentOn(parent *vdbe, pager *ReadOnlyPager) (rows [][]Value, err error) {
	return prog.execWithParentRun(parent, pager, false, 0)
}

func (prog *Program) execWithParentRun(parent *vdbe, pager *ReadOnlyPager, firstRow bool, maxRows int) (rows [][]Value, err error) {
	if prog.Compound != nil {
		// A compound has no machine of its own -- its arms ARE the frames --
		// so the parent is handed to each arm directly rather than wrapped in
		// another level. See compoundProgram.execFrom.
		_, rows, err = prog.Compound.execFrom(pager, parent.params, parent, nil, nil)
		return rows, err
	}
	// The aggregate opcodes resolve a correlated
	// reference through evalCtx.outer, not through OpOuterColumn -- see
	// Program.OuterFrames and buildOuterEvalCtx.
	// From the machine pool, as execOuterTrig's machines are: a correlated
	// subquery runs once per outer row, and a fresh machine for every run was
	// most of what such a query allocated. See vdbe_machine_pool.go for what
	// may be reused.
	m := prog.getMachine()
	var outerCtx *evalCtx
	if v := prog.outerCtxVerdict(); !v.unread && !m.keepsAll(v.keptOnly) {
		var oerr error
		if outerCtx, oerr = buildOuterEvalCtx(prog.OuterFrames, parent); oerr != nil {
			prog.putMachine(m)
			return nil, oerr
		}
	}
	m.jx = prog.jitCodeOn(pager)
	m.sorters = make([]*vdbeSorter, prog.NSorters)
	m.distinctSets = make([]*vdbeDistinctSet, prog.NDistinct)
	m.subCache = reuseSubCache(m.subCache, prog.NSubCache)
	m.pager, m.params, m.parent, m.outer = pager, parent.params, parent, outerCtx
	m.firstRow = firstRow
	m.maxRows = maxRows
	// The four pseudo-rows travel down here exactly as they do in
	// execOuterTrig above, and for the identical reason: OpParam reads them off
	// the RUNNING machine, not off a frame, so a sub-program invoked through
	// this path -- a CORRELATED subquery's body -- sees an empty slot unless
	// the parent's is copied onto it. Without this a RETURNING subquery that is
	// both correlated to an outer cursor and reads the affected row answered
	// rowid 0 and NULL columns instead of the row: a WRONG ANSWER where the
	// gap it replaced was an honest decline.
	m.trigOld, m.trigNew = parent.trigOld, parent.trigNew
	m.trigOldRowid, m.trigNewRowid = parent.trigOldRowid, parent.trigNewRowid
	m.trigExcluded, m.trigExcludedRowid = parent.trigExcluded, parent.trigExcludedRowid
	m.trigReturn, m.trigReturnRowid = parent.trigReturn, parent.trigReturnRowid
	m.recCur = parent.recCur
	// See execOuter's identical bracket and Program.CTEScopeSnapshot's doc
	// comment -- this is the path a CORRELATED subquery's Program (an
	// aggregate with an outer reference beside its own GROUP BY, most
	// commonly) actually runs through, so the CTE scope has to be restored
	// here too, not only in execOuter.
	if prog.CTEScopeSnapshot != nil && pager != nil {
		saved := pager.cteScopes
		pager.cteScopes = prog.CTEScopeSnapshot
		defer func() { pager.cteScopes = saved }()
	}
	rows, err = m.run(prog.Insns)
	// Released only once finished, as execOuterTrig releases its own.
	if !m.yield {
		prog.putMachine(m)
	}
	return rows, err
}

// likePlanFor is pat analysed for the byte matcher, reused while the pattern
// stays the same -- which a constant pattern does for the whole run.
func (m *vdbe) likePlanFor(pat Value) *likePlan {
	if pat.Typ != Text {
		return nil
	}
	if lp := m.likePlan; lp != nil && bytes.Equal(lp.src, pat.S) {
		return lp
	}
	m.likePlan = newLikePlan(pat.S)
	return m.likePlan
}

// outerCtxUnread reports whether no instruction of prog can read the
// machine's enclosing evalCtx (m.outer), so a correlated run need not build it:
// buildOuterEvalCtx gathers the whole outer row, on every run, once per outer
// row. Only the aggregate, window, fts auxiliary, virtual-table and function
// opcodes read m.outer, so this is a WHITELIST of opcodes that do not -- an
// opcode missing from it keeps the context, which is the safe direction.
func (prog *Program) outerCtxUnread() bool {
	return prog.outerCtxVerdict().unread
}

// outerCtxVerdict is outerCtxUnread's answer, cached, and the correlated
// generate_series sources that are the only other readers when there are no
// others (keptOnly): once the machine keeps all of their scans
// (keptVtabStream), no open of theirs folds a value against the context.
func (prog *Program) outerCtxVerdict() *outerCtxVerdict {
	if len(prog.Insns) == 0 {
		return &outerCtxVerdict{}
	}
	if v := (*outerCtxVerdict)(atomic.LoadPointer(&prog.outerCtx)); v != nil && v.insns == &prog.Insns[0] && v.n == len(prog.Insns) {
		return v
	}
	v := &outerCtxVerdict{insns: &prog.Insns[0], n: len(prog.Insns), unread: true}
	others := false
	for i := range prog.Insns {
		switch prog.Insns[i].Op {
		case OpInit, OpOpenRead, OpRewind, OpNext, OpIfEmpty, OpClose, OpHalt, OpGoto,
			OpColumn, OpRowid, OpOuterColumn, OpOuterRowid,
			OpInteger, OpVariable, OpNull, OpString8, OpReal, OpSCopy, OpCopy,
			OpEq, OpNe, OpLt, OpLe, OpGt, OpGe, OpIf, OpIfNot, OpIsNull, OpNotNull,
			OpSeekRowidHint, OpSeekIndexHint, OpSeekRowidRangeHint, OpRowidReadBound, OpSeekRowidSetHint, OpAutoIndexOrder, OpSortedSeek, OpResultRow:
		case OpAggReset, OpAggStep, OpAggResult:
			var plan *aggPlan
			switch p4 := prog.Insns[i].P4.(type) {
			case *aggPlan:
				plan = p4
			case *aggResultInfo:
				plan = p4.plan
			}
			if !plan.outerFree() {
				v.unread, others = false, true
			}
		case OpOpenDerived:
			v.unread = false
			if ds, ok := prog.Insns[i].P4.(*derivedSource); ok && ds.vtabStream && len(ds.vtabCorr) > 0 && isSeriesSource(ds) {
				v.keptOnly = append(v.keptOnly, ds)
			} else {
				others = true
			}
		default:
			v.unread, others = false, true
		}
	}
	if others {
		v.keptOnly = nil
	}
	atomic.StorePointer(&prog.outerCtx, unsafe.Pointer(v))
	return v
}

// outerFree reports whether the aggregate opcodes over plan read nothing of
// the machine's enclosing evalCtx. The context reaches them three ways: the
// row context a step hands each accumulator (aggRowCtx), the anchor walks,
// and the item programs aggResult runs (aggItemVM). So every accumulator must
// step from registers alone, a min()/max() must find its argument's collation
// in its own scopes, nothing may keep an anchor, and every item program must
// itself leave the context unread.
func (plan *aggPlan) outerFree() bool {
	if plan == nil || plan.anchorCheck != nil {
		return false
	}
	reads := func(acc *aggItem) bool {
		if acc.distinct || acc.orderBy != nil {
			return true
		}
		switch acc.kind {
		case aggCountStar, aggCount, aggSum, aggTotal, aggAvg:
			return false
		case aggMin, aggMax:
			return !collationLocal(plan.scopes, acc.expr)
		}
		return true
	}
	if plan.magnet != nil && slices.ContainsFunc(plan.magnet.sites, reads) {
		return false
	}
	items := append([]*itemPlan{plan.havingPlan}, plan.outPlans...)
	for _, o := range plan.orderPlans {
		items = append(items, o.item)
	}
	for _, it := range items {
		if it == nil {
			continue
		}
		if it.prog == nil || it.prog.prog == nil || !it.prog.prog.outerCtxVerdict().unread || slices.ContainsFunc(it.aggTemplates, reads) {
			return false
		}
	}
	return true
}

// itemsReadNoFrame reports whether no result, HAVING or ORDER BY item of
// plan reads a frame above its own: neither the enclosing row (an item's
// OpOuterColumn reads the frame its aggregate's program runs beneath) nor
// anything through a subquery of its own.
func (plan *aggPlan) itemsReadNoFrame() bool {
	items := append([]*itemPlan{plan.havingPlan}, plan.outPlans...)
	for _, o := range plan.orderPlans {
		items = append(items, o.item)
	}
	for _, it := range items {
		if it == nil || it.prog == nil || it.prog.prog == nil {
			continue
		}
		for _, in := range it.prog.prog.Insns {
			switch in.Op {
			case OpOuterColumn, OpOuterRowid, OpOuterAggReg:
				return false
			}
			if len(explainSubPrograms(in)) > 0 {
				return false
			}
		}
	}
	return true
}

// collationLocal reports whether topExprCollation's answer for e cannot come
// from an enclosing scope: a column it reads is found in scopes, which
// resolveColumnEx searches before any outer level.
func collationLocal(scopes []tableScope, e Expr) bool {
	switch x := e.(type) {
	case CastExpr:
		return collationLocal(scopes, x.X)
	case UnaryExpr:
		return x.Op != "+" || collationLocal(scopes, x.X)
	case ColumnExpr:
		if x.UsingPinned {
			return true
		}
		lname := r33sFoldIdent(x.Name)
		for i := range scopes {
			ts := &scopes[i]
			if spanHidesName(ts) {
				continue
			}
			if x.Qualifier != "" {
				if !equalFoldName(ts.name, x.Qualifier) {
					continue
				}
			} else {
				if ts.unqualifiedHidden {
					continue
				}
				if _, hidden := ts.coalesced[lname]; hidden {
					continue
				}
				if _, skip := ts.usingSkip[lname]; skip {
					continue
				}
			}
			if _, ok := ts.colIndex[lname]; ok {
				return true
			}
		}
		return false
	}
	return true
}

// outerCtxVerdict is outerCtxUnread's cached answer and the instructions it is
// about.
type outerCtxVerdict struct {
	insns    *Instruction
	n        int
	unread   bool
	keptOnly []*derivedSource
}

// outerFrame returns the ancestor vdbe levels frames up (levels >= 1): the
// frame OpOuterColumn/OpOuterRowid read for a correlated column reference. The
// compiler only ever emits a level the parent chain actually reaches (it walked
// exactly that many enclosing compile scopes to resolve the reference), so this
// never dereferences a nil parent for a well-formed program.
func (m *vdbe) outerFrame(levels int) *vdbe {
	fr := m
	for i := 0; i < levels; i++ {
		fr = fr.parent
	}
	return fr
}

// cursorColumnMasks derives, per cursor, the set of columns insns reads from
// it. SQLite never decodes a column no opcode names (vdbe.c:3135's header
// loop stops at p2; the value read touches aOffset[p2]..aOffset[p2+1],
// vdbe.c:3192-3195). This engine decodes a row per cell, so the equivalent is
// stated up front over the program.
//
// Returns nil (decode everything) when any opcode consumes a cursor's whole
// row. To a decode that list is for performance, not correctness: a masked row
// read via vdbeCursor.fullRow re-decodes rather than return undecoded slots.
// segVirtualReads does rely on it: a whole-row reader missing from it lets a
// columnar answer read a VIRTUAL column's cell that is not its value.
func cursorColumnMasks(insns []Instruction, ncursors int) []columnMask {
	// opened is the one cursor an OpOpenDerived that may read the frame's
	// rows opens, which that open cannot read: no FROM item reads its own
	// rows. Every other cursor is then read whole.
	opened := -1
	for i := range insns {
		if readsWholeCursorRows(insns[i].Op) {
			if p, ok := insns[i].P4.(*aggPlan); ok && (insns[i].Op == OpAggStep || insns[i].Op == OpHashAggStep) && (p.rowFree || p.rowCols != nil) {
				continue // gathers no row, or rowCols (marked below)
			}
			if insns[i].Op == OpAggStep && insns[i].P3 != 0 {
				continue // reads a sorter record, not the cursors
			}
			if subReadsNoRow(&insns[i]) {
				continue
			}
			if in := &insns[i]; in.Op == OpOpenDerived && in.P1 >= 0 && in.P1 < ncursors && (opened < 0 || opened == in.P1) {
				opened = in.P1
				continue
			}
			return nil
		}
	}
	masks := make([]columnMask, ncursors)
	if opened >= 0 {
		for i := range insns {
			if in := &insns[i]; in.P1 == opened && in.Op != OpOpenDerived && isCursorOpen(in.Op) {
				return nil // the number names another source too
			}
		}
		for c := range masks {
			if c != opened {
				masks[c] = allColumns
			}
		}
	}
	// What reorders or searches a cursor's rows reads their key columns
	// without an OpColumn.
	keyCols := func(cur int, k *autoIndexKey) bool {
		if k == nil || k.multiOr != nil || cur < 0 || cur >= ncursors {
			return k == nil
		}
		for _, c := range k.cols {
			if c == xnExpr {
				return false
			}
			if c >= 0 {
				masks[cur] |= 1 << uint(min(c, 63))
			}
		}
		return true
	}
	for i := range insns {
		in := &insns[i]
		switch in.Op {
		case OpAutoIndexOrder, OpRightJoinSweepOrder:
			k, _ := in.P4.(*autoIndexKey)
			if !keyCols(in.P1, k) {
				return nil
			}
		case OpSortedSeek:
			if h, ok := in.P4.(*sortedSeekHint); ok && in.P1 >= 0 && in.P1 < ncursors {
				masks[in.P1] |= 1 << uint(min(h.col, 63))
				for _, mc := range h.more {
					masks[in.P1] |= 1 << uint(min(mc.col, 63))
				}
			}
		case OpSeekIndexHint:
			// A seek's rows are sorted into its index's order, by its key's
			// columns, when they are built (autoIndexOrderCursor).
			if h, ok := in.P4.(*indexSeekHint); ok && h.order != nil && !keyCols(in.P1, h.order) {
				return nil
			}
		case OpMultiOrTag, OpMultiOrSort:
			return nil
		}
	}
	for i := range insns {
		p, ok := insns[i].P4.(*aggPlan)
		if !ok || insns[i].Op != OpHashAggStep || p.rowCols == nil {
			continue
		}
		for _, c := range p.rowCols {
			for _, g := range p.gathers {
				if c >= g.offset && c < g.offset+g.n && g.cursor >= 0 && g.cursor < ncursors {
					masks[g.cursor] |= 1 << uint(min(c-g.offset, 63))
				}
			}
		}
	}
	for i := range insns {
		in := &insns[i]
		if in.Op != OpColumn || in.P1 < 0 || in.P1 >= ncursors {
			continue
		}
		c := in.P2
		if c < 0 {
			// Not a column number this engine emits; decline to narrow rather
			// than fold it onto some bit.
			return nil
		}
		if c > 63 {
			c = 63 // "column 63 or above", per columnMask's convention
		}
		masks[in.P1] |= 1 << uint(c)
	}
	return masks
}

// readsWholeCursorRows reports whether an opcode's body reads a cursor's whole
// current row (gatherCursorRow / gatherScopesRow / gatherFrameRow) or can run a
// sub-program that reaches back into this frame's cursors through
// buildOuterEvalCtx. See cursorColumnMasks for what an omission here costs.
// subReadsNoRow reports a sub-program opcode whose program reads nothing of
// this one's rows: it is not correlated and was compiled against no enclosing
// frame (buildOuterEvalCtx), or it is a CTE's body, which runs on its own
// (runCTEOnce, resolveCTERows).
func subReadsNoRow(in *Instruction) bool {
	alone := func(p *Program) bool { return p != nil && !p.Correlated && len(p.OuterFrames) == 0 }
	switch in.Op {
	case OpSubquery, OpExists, OpInSub, OpRowSub:
		p, _ := in.P4.(*Program)
		return alone(p)
	case OpOpenDerived:
		ds, ok := in.P4.(*derivedSource)
		if !ok || ds.vtab != nil || ds.recSelf != nil || ds.upfrom != nil || ds.viewUpfrom != nil ||
			ds.vtabWrite != nil || ds.sinkPlan != nil || ds.catalogScope != scopeAny {
			return false
		}
		return ds.cte != nil && ds.prog == nil || alone(ds.prog)
	}
	return false
}

func readsWholeCursorRows(op OpCode) bool {
	switch op {
	case OpAggStep, OpHashAggStep: // gatherCursorRow
		return true
	case OpMatch, OpFts3Aux, OpFts5Aux: // gatherScopesRow
		return true
	case OpSubquery, OpExists, OpInSub, OpRowSub, OpOpenDerived: // -> execWithParent -> gatherFrameRow
		return true
	case OpOuterColumn, OpOuterRowid: // this program is itself somebody's sub-program
		return true
	}
	return false
}

// cursorMask returns cursor c's column mask, deriving every cursor's mask from
// insns the first time this machine runs them.
func (m *vdbe) cursorMask(insns []Instruction, c int) columnMask {
	if len(insns) == 0 {
		return allColumns
	}
	m.cursorFacts(insns)
	if c < 0 || c >= len(m.colMasks) {
		return allColumns
	}
	return m.colMasks[c]
}

// cursorFacts derives colMasks and colLists from insns, unless they are
// insns' already.
func (m *vdbe) cursorFacts(insns []Instruction) {
	if m.colMasksOf == &insns[0] && m.colMasksN == len(insns) && m.colMasksCurs == len(m.cursors) {
		return
	}
	m.colMasks = cursorColumnMasks(insns, len(m.cursors))
	m.colLists = cursorListFacts(insns, len(m.cursors), m.colLists)
	m.colMasksOf, m.colMasksN, m.colMasksCurs = &insns[0], len(insns), len(m.cursors)
}

// cursorLists is cursor c's listScan and listIdx bits over insns.
func (m *vdbe) cursorLists(insns []Instruction, c int) uint8 {
	if len(insns) == 0 {
		return 0
	}
	m.cursorFacts(insns)
	if c < 0 || c >= len(m.colLists) {
		return 0
	}
	return m.colLists[c]
}

// run executes the instruction stream on m, returning the rows its OpResultRow
// instructions emit. It is shared by execOuter (read runs: m.wctx == nil) and
// runWrite (write runs: m.wctx set, no OpResultRow so the returned rows are
// empty and the WRITE opcodes report their outcome through m.wctx instead --
// see vdbe_write.go).
func (m *vdbe) run(insns []Instruction) ([][]Value, error) {
	rows, err := m.runLoop(insns)
	if h := m.hashAgg; h != nil && h.stream {
		m.nRead += h.streamReads()
	}
	if m.nRead != 0 || m.nWritten != 0 {
		m.foldRows()
	}
	return rows, err
}

// appendRow appends a result row, doubling a full list: past 256 rows append
// grows one by a quarter, copying it about five times over on its way to
// 100,000 rows.
func appendRow(rows [][]Value, row []Value) [][]Value {
	if n := len(rows); n >= 256 && n == cap(rows) {
		rows = slices.Grow(rows, n)
	}
	return append(rows, row)
}

func (m *vdbe) runLoop(insns []Instruction) (rows [][]Value, err error) {
	m.intr = m.interruptFlag()
	pc := 0
	if m.yield {
		pc = m.resumePC
		// Between two rows handed back, another statement may have changed
		// what a kept subquery read.
		for i := range m.subCache {
			m.subCache[i].keep = nil
		}
		if m.yieldBatch > 0 {
			if cap(m.batchBuf) < m.yieldBatch {
				m.batchBuf = make([][]Value, 0, m.yieldBatch)
			}
			rows = m.batchBuf[:0:m.yieldBatch]
			m.batchRows = rows
			m.batchChunk = m.batchMem
		}
	}
	// The program's native code, when it has some (vdbe_jit.go). Dispatch
	// then reads jx.marked, the same program with OpJIT at each pc that enters
	// it; everything else here keeps reading insns. jitSkip is the pc native
	// code just handed back, which the VDBE runs itself, once.
	code := insns
	jx := m.jx
	if jx != nil && (len(insns) != jx.n || &insns[0] != jx.insns) {
		jx = nil
	}
	if jx != nil {
		code = jx.marked
	}
	jitSkip := -1
	// The columnar answers' check that the cells they read are the columns'
	// values (segment_virtual.go).
	var virtMemo segVirtualMemo
	// A co-routine resumes holding the cursors it kept across its yield.
	if !m.yield || !m.yieldHolds || !m.jDefer {
		m.jDefer, m.jLive = false, m.jLive[:0]
	}
	if jitScore {
		native := 0
		if jx != nil {
			native = jx.native
		}
		jitScoreProgram(len(insns), native)
	}
	for pc < len(insns) {
		op := &code[pc]
	dispatch:
		if jitScore && op.Op != OpJIT {
			jitScoreStep(op.Op)
		}
		switch op.Op {
		case OpJIT:
			// Native code returns at least every so many backward jumps
			// (jit/vm.go's fuel), so this is where its loops are stopped.
			if m.intr != nil && m.intr.Load() {
				return nil, ErrInterrupted
			}
			if pc == jitSkip {
				jitSkip = -1
				// Native code that stopped here keeping its cursors (enter's
				// jDefer) takes them back where it enters again.
				if !m.jDefer && m.flushJIT() {
					return nil, m.takeJITErr()
				}
				op = &insns[pc]
				goto dispatch
			}
			// Native code that stopped at an instruction touching no cursor
			// resumes here holding them, whatever would decline the entry.
			resume := m.jDefer && m.jDeferJX == jx && m.jDeferPC == pc
			if !resume && m.jDefer && m.flushJIT() {
				return nil, m.takeJITErr()
			}
			if !resume && jx.resumeOnly != nil && jx.resumeOnly[pc] {
				op = &insns[pc]
				goto dispatch
			}
			// An entry whose first cursor native code could not use would only
			// pay for the call and exit at that instruction.
			if g := jx.gate[pc]; !resume && g >= 0 && (int(g) >= len(m.cursors) || m.cursors[g] == nil) {
				op = &insns[pc]
				goto dispatch
			}
			// Nor one starting at an OP_Rewind native code cannot make: only a
			// cursor walking its own row list rewinds natively (VRewind), and
			// a seek's or a reopened one rewinds in the VDBE either way.
			if !resume && jx.rewindsInVDBE(m, &insns[pc]) {
				op = &insns[pc]
				goto dispatch
			}
			// Nor one that would copy a row out for too little native work.
			if !resume && jx.light != nil && jx.light[pc] >= 0 && jx.copies(m, pc) > int(jx.light[pc]) {
				op = &insns[pc]
				goto dispatch
			}
			m.jitEnters++
			if vmJITCountCursorEnters && jx.gate[pc] >= 0 {
				vmJITCursorEnters.Add(1)
			}
			if jitScore {
				jitScoreEnter()
			}
			if g := jx.gatherFor(pc); g != nil {
				// Room for a batch of steps, gathered into a list of their own
				// and stepped before the VDBE runs anything (gatherAggSteps).
				const batch = 256
				m.aggRows = slices.Grow(m.aggRows[:0], batch)
				if n := batch * (g.hi - g.lo); len(m.gatherChunk) < n {
					m.gatherChunk = make([]Value, n)
				}
				if g.key >= 0 {
					m.recRegs[g.key] = m.regs[g.keyLo : g.keyLo+g.keyN : g.keyLo+g.keyN]
				}
				next, n := jx.enter(m, pc, &m.aggRows)
				pc = next
				if err := m.jitErr; err != nil {
					m.jitErr = nil
					return nil, err
				}
				gathered := m.aggRows
				if n >= 0 {
					gathered = append(gathered, m.gatherChunk[:n:n])
				}
				err := m.stepGathered(g, &insns[g.at], gathered)
				m.chunkUsed = min(len(m.gatherChunk), max(m.chunkUsed, n, len(gathered)*(g.hi-g.lo)))
				clear(gathered)
				m.aggRows = gathered[:0]
				if err != nil {
					return nil, err
				}
				if n < 0 {
					jitSkip = pc
				}
				continue
			}
			before := len(rows)
			if jx.updAt >= 0 {
				// Room for a batch of records, so native code goes on past
				// many rows before it hands them over (gatherUpdate).
				const batch = 256
				rows = slices.Grow(rows, batch)
				if n := batch * (insns[jx.updAt-1].P2 + 1); len(m.gatherChunk) < n {
					m.gatherChunk = make([]Value, n)
				}
				m.chunkUsed = len(m.gatherChunk)
			}
			next, n := jx.enter(m, pc, &rows)
			pc = next
			if m.yieldBatch > 0 {
				m.batchRows = rows
			}
			if err := m.jitErr; err != nil {
				m.jitErr = nil
				return nil, err
			}
			if m.countHeld {
				for _, r := range rows[before:] {
					m.heldBytes += recursiveRowFootprint(r)
				}
			}
			if jx.updAt >= 0 {
				// The rows are an UPDATE's records (gatherUpdate), stored now,
				// before the VDBE runs anything. A row handed over alone (n)
				// is in the chunk's head, as the case below takes it.
				gathered := rows[before:]
				if n >= 0 {
					gathered = append(gathered, m.gatherChunk[:n:n]) // handed over alone, at its head
				}
				// Nothing holds what native code gathered once it is stored
				// (applyGathered), so the next batch gathers into the same
				// memory.
				if err := m.applyGathered(&insns[jx.updAt-1], &insns[jx.updAt], gathered); err != nil {
					return nil, err
				}
				clear(rows[before:])
				rows = rows[:before]
				if n >= 0 {
					// Handed over alone, it stopped at the OpUpdateRow, which
					// it has now done: on past it, as native code jumps.
					pc = jx.updAt + 1
					continue
				}
			}
			if n < 0 {
				jitSkip = pc
				continue
			}
			// Native code ran an OpResultRow of n registers (the one before
			// pc) and copied the row where enter said; what is left of that
			// opcode's body is handing it over, as its case below does.
			m.jitRows++
			if m.yieldReuse && len(rows) == 0 {
				m.yieldRow = m.yieldRow[:n]
				m.yieldRows = append(m.yieldRows[:0], m.yieldRow)
				m.resumePC = pc
				return m.yieldRows, nil
			}
			row := []Value{}
			if n > 0 {
				row = m.rowAlloc(n) // the n Values at the head of the chunk, which hold the row
			}
			rows = appendRow(rows, row)
			if m.countHeld {
				m.heldBytes += recursiveRowFootprint(row)
			}
			if m.yield {
				if m.yieldBatch > 0 && len(rows) < m.yieldBatch {
					m.batchRows = rows
					continue
				}
				m.resumePC = pc
				return rows, nil
			}
			continue

		case OpInit:
			pc = op.P2
			continue

		case OpGoto:
			if op.P2 <= pc && m.intr != nil && m.intr.Load() {
				return nil, ErrInterrupted
			}
			pc = op.P2
			continue

		case OpGosub: // vdbe.c:1119
			m.regs[op.P1] = Value{Typ: Int, I: int64(pc)}
			pc = op.P2
			continue

		case OpReturn: // vdbe.c:1152
			if r := m.regs[op.P1]; r.Typ == Int {
				if r.I < 0 || r.I >= int64(len(insns)) {
					return nil, fmt.Errorf("engine: OP_Return to address %d, outside the program", r.I)
				}
				pc = int(r.I) + 1
				continue
			}
			if op.P3 == 0 {
				return nil, errors.New("engine: OP_Return through a register holding no return address")
			}

		case OpHalt:
			// A loop a kernel cut short for the interrupt (vdbe.interrupted)
			// is not the statement's answer.
			if m.intr != nil && m.intr.Load() {
				return nil, ErrInterrupted
			}
			m.done = true
			return rows, nil

		case OpRaise:
			if conflictAction(op.P1) == conflictIgnore {
				return nil, errRaiseIgnore
			}
			msg := "constraint failed" // SQLite's message for a NULL RAISE() argument
			if mv := m.regs[op.P2]; mv.Typ != Null {
				msg = valueToText(mv)
			}
			re := &raiseError{action: conflictAction(op.P1), msg: msg}
			return nil, conflictHalt{action: conflictAction(op.P1), err: re}

		case OpLimitCounter:
			// The same coercion the compile-time fold applies
			// (limitOffsetValueToCount), so a LIMIT/OFFSET that CAN be folded
			// and one that has to be coded cannot disagree about what a value
			// means: NUMERIC affinity, and anything that will not become an
			// INTEGER is "datatype mismatch" -- OP_MustBeInt with a zero jump
			// target (vdbe.c:2111-2113), which is how select.c:2549 and :2558
			// spell it.
			n, cerr := limitOffsetValueToCount(m.regs[op.P1])
			if cerr != nil {
				return nil, cerr
			}
			if op.P2 == 1 && n < 0 {
				// codeOffset emits "OP_IfPos iOffset" (select.c:2492), which
				// never fires on a negative, so a negative OFFSET skips
				// nothing. This engine's counter loop tests TRUTHINESS, which a
				// negative passes, so the clamp has to be stated here.
				n = 0
			}
			m.regs[op.P1] = Value{Typ: Int, I: n}

		case OpPseudoRow:
			// Snapshot a pseudo-row out of this machine's registers so a
			// sub-program compiled inside the owning block can read it (it has its
			// own register file). C needs no copy: lookupName rewrites both to a
			// TK_REGISTER (resolve.c:572-576, :587-593) in the same program.
			//
			// Registers are listed individually because a RETURNING row's are not
			// contiguous: its INTEGER PRIMARY KEY slot is the rowid register, so
			// "RETURNING <ipk>" reports the assigned rowid (see emitReturning).
			cols, _ := op.P4.([]int)
			row := make([]Value, len(cols))
			for i, r := range cols {
				row[i] = m.regs[r]
			}
			rid := int64(0)
			if op.P2 >= 0 {
				if rv := m.regs[op.P2]; rv.Typ == Int {
					rid = rv.I
				}
			}
			if op.P1 == 3 {
				m.trigReturn, m.trigReturnRowid = row, rid
			} else {
				m.trigExcluded, m.trigExcludedRowid = row, rid
			}

		case OpParam:
			var src []Value
			var rid int64
			switch op.P1 {
			case 0:
				src, rid = m.trigOld, m.trigOldRowid
			case 2:
				src, rid = m.trigExcluded, m.trigExcludedRowid
			case 3:
				src, rid = m.trigReturn, m.trigReturnRowid
			default:
				src, rid = m.trigNew, m.trigNewRowid
			}
			if src == nil {
				// No such row on this machine AT ALL. Reported for the rowid
				// spelling too, which used to answer a bare 0 and was the only
				// arm of this opcode that did not fail closed -- so a
				// sub-machine that never received the row (see execWithParent)
				// returned rowid 0 as though it were the answer. A wrong value
				// is worse than an error (AGENTS.md invariant 1), and 0 is a
				// perfectly legal rowid, so nothing downstream could tell.
				return nil, fmt.Errorf("vdbe: OpParam has no trigger row to read column %d from", op.P2)
			}
			if op.P2 < 0 {
				m.regs[op.P3] = Value{Typ: Int, I: rid}
			} else if op.P2 < len(src) {
				m.regs[op.P3] = src[op.P2]
				if m.regs[op.P3].Typ == valueGenErr {
					return nil, takeGenErr(&m.regs[op.P3])
				}
			} else {
				// A machine with no firing row cannot answer NEW./OLD.
				// Reported rather than indexed: a live sub-program that was
				// lowered under a trigger context but reached on a machine
				// that has none would otherwise read off the end of an empty
				// slice, which is AGENTS.md invariant 2's hardest failure.
				return nil, fmt.Errorf("vdbe: OpParam has no trigger row to read column %d from", op.P2)
			}

		case OpResultRow:
			if h := m.hashAgg; h != nil && h.stream && h.sorted != nil {
				h.emitted = h.pos + 1
			}
			if m.firstRow {
				return [][]Value{nil}, nil
			}
			if m.yieldReuse && len(rows) == 0 {
				m.yieldRow = m.yieldRow[:0]
				for _, v := range m.regs[op.P1 : op.P1+op.P2] {
					m.yieldRow = append(m.yieldRow, v)
				}
				m.yieldRows = append(m.yieldRows[:0], m.yieldRow)
				m.resumePC = pc + 1
				return m.yieldRows, nil
			}
			// From the record arena, not one allocation a row: a derived table or a
			// compound arm hands tens of thousands of these to its consumer, who
			// keeps them. A row's capacity ends at its last value (recAlloc), so
			// an append to it cannot reach its neighbour.
			if m.memberSeen != nil && !m.yield && m.memberSeen.seen(m.regs[op.P1:op.P1+op.P2]) {
				break
			}
			row := []Value{}
			if r, ok := op.P4.(*recResult); ok && op.P2 > 0 && m.ownsRecord(m.recRegs[r.rec]) && regsHoldRecord(m.regs[op.P1:op.P1+op.P2], m.recRegs[r.rec]) {
				row = m.recRegs[r.rec][:op.P2:op.P2]
			} else if op.P2 > 0 {
				row = m.rowAlloc(op.P2)
				copy(row, m.regs[op.P1:op.P1+op.P2])
			}
			rows = appendRow(rows, row)
			if m.countHeld {
				m.heldBytes += recursiveRowFootprint(row)
			}
			if m.maxRows > 0 && len(rows) >= m.maxRows {
				return rows, nil
			}
			if m.yield {
				if m.yieldBatch > 0 && len(rows) < m.yieldBatch {
					m.batchRows = rows
					break
				}
				// OP_Yield: hand this row to the consumer and resume after it.
				m.resumePC = pc + 1
				return rows, nil
			}

		case OpRecQueueOpen:
			spec, ok := op.P4.(*recQueueSpec)
			if !ok || spec == nil {
				return nil, fmt.Errorf("vdbe: OpRecQueueOpen without a queue spec")
			}
			m.recq = newRecQueue(spec, m.encoding())
			if m.holder != nil && spec.unbounded() {
				m.holder.countHeld = true
			}

		case OpRecQueueBounds:
			if err := m.recQueueBounds(op); err != nil {
				return nil, err
			}

		case OpRecQueueFill:
			if ferr := m.recQueueFill(op); ferr != nil {
				return nil, ferr
			}

		case OpRecQueuePush:
			if err := m.recQueuePush(op); err != nil {
				return nil, err
			}

		case OpRowidBound:
			if rid, found, served := m.pager.RowidBound(op.P4.(uint32), op.P3 == 1); served {
				if found {
					m.regs[op.P1] = Value{Typ: Int, I: int64(rid)}
				} else {
					m.regs[op.P1] = Value{Typ: Null}
				}
				pc = op.P2
				continue
			}

		case OpRecSelfColumn:
			if err := m.recSelfColumn(op); err != nil {
				return nil, err
			}

		case OpRecQueueCheck:
			if m.recq == nil {
				return nil, fmt.Errorf("engine: internal: recursive CTE check with no queue")
			}
			if cerr := m.recQueueCaps(m.recq); cerr != nil {
				return nil, cerr
			}

		case OpRecQueuePop:
			ok, perr := m.recQueuePop(op)
			if perr != nil {
				return nil, perr
			}
			if !ok {
				pc = op.P2
				continue
			}

		case OpRecQueueOffset:
			skip, oerr := m.recQueueOffset()
			if oerr != nil {
				return nil, oerr
			}
			if skip {
				pc = op.P2
				continue
			}

		case OpRecQueueLimit:
			done, lerr := m.recQueueLimit()
			if lerr != nil {
				return nil, lerr
			}
			if done {
				pc = op.P2
				continue
			}

		case OpIf:
			if m.jumpIf(op.P1, op.P3, true) {
				pc = op.P2
				continue
			}

		case OpIfNot:
			if m.jumpIf(op.P1, op.P3, false) {
				pc = op.P2
				continue
			}

		case OpIsNull:
			if m.regs[op.P1].Typ == Null {
				pc = op.P2
				continue
			}

		case OpNotNull:
			if m.regs[op.P1].Typ != Null {
				pc = op.P2
				continue
			}

		case OpInteger:
			m.regs[op.P2] = Value{Typ: Int, I: int64(op.P1)}

		case OpInt64:
			m.regs[op.P2] = Value{Typ: Int, I: op.P4.(int64)}

		case OpReal:
			m.regs[op.P2] = Value{Typ: Float, F: op.P4.(float64)}

		case OpString8:
			m.regs[op.P2] = string8Value(op.P4.(string))

		case OpNull:
			m.regs[op.P2] = Value{Typ: Null}

		case OpBlob:
			m.regs[op.P2] = Value{Typ: Blob, S: op.P4.([]byte)}

		case OpVariable:
			m.regs[op.P2] = paramAt(m.params, op.P1)

		case OpCopy:
			m.regs[op.P2] = copyValue(m.regs[op.P1])

		case OpSCopy:
			m.regs[op.P2] = m.regs[op.P1]

		case OpAdd, OpSubtract, OpMultiply, OpDivide, OpRemainder:
			// r[P3] = r[P2] OP r[P1] (left in P2, right in P1).
			if v, ok := intArith(op.Op, m.regs[op.P2], m.regs[op.P1]); ok {
				// vdbe.c:1908's integer arm, taken before any coercion.
				m.regs[op.P3] = v
				break
			}
			v, aerr := evalArith(arithOpName(op.Op), m.regs[op.P2], m.regs[op.P1])
			if aerr != nil {
				return nil, aerr
			}
			m.regs[op.P3] = v

		case OpConcat:
			m.regs[op.P3] = m.concat(m.regs[op.P2], m.regs[op.P1])

		case OpEq, OpNe, OpLt, OpLe, OpGt, OpGe:
			if jump, target := m.compareOp(op); jump {
				pc = target
				continue
			}

		case OpNot:
			v := m.regs[op.P1]
			if v.Typ == Null {
				m.regs[op.P2] = Value{Typ: Null}
			} else {
				m.regs[op.P2] = boolValue(!isTruthy(v))
			}

		case OpNegative:
			m.regs[op.P2] = negateValueUnary(m.regs[op.P1])

		case OpBitNot:
			m.regs[op.P2] = bitNotValueUnary(m.regs[op.P1])

		case OpAffinity:
			if affs, ok := op.P4.([]affinity); ok {
				// The range form: r[P1+i] takes affs[i] (P2 of them).
				for i, aff := range affs {
					if r := op.P1 + i; !affinityIsIdentity(m.regs[r].Typ, aff) {
						m.regs[r] = applyAffinityToValue(m.regs[r], aff)
					}
				}
				break
			}
			if aff := op.P4.(affinity); !affinityIsIdentity(m.regs[op.P1].Typ, aff) {
				m.regs[op.P1] = applyAffinityToValue(m.regs[op.P1], aff)
			}

		case OpRealAffinity:
			// sqlite3VdbeMemRealify: a MEM_IntReal becomes a plain REAL too.
			if v := m.regs[op.P1]; v.Typ == Int {
				m.regs[op.P1] = Value{Typ: Float, F: float64(v.I)}
			} else if v.intReal {
				m.regs[op.P1].intReal = false
			}

		case OpIntRealInt:
			if m.regs[op.P1].intReal {
				switch op.P2 {
				case 1:
					return nil, errGroupKeyIntReal
				case 2:
					return nil, errGroupKeyFlattened
				case 3:
					return nil, errSortFlattened
				case 4:
					return nil, errNullRowAggregate
				}
				m.regs[op.P1] = recordValue(m.regs[op.P1])
			}

		case OpIntRealReal:
			m.regs[op.P1].intReal = false

		case OpIntRealMark:
			if v := m.regs[op.P1]; v.Typ == Float {
				if _, ok := intRealOf(v.F); ok {
					m.regs[op.P1].intReal = true
				}
			}

		case OpCast:
			m.regs[op.P1] = castValueEnc(m.regs[op.P1], op.P4.(string), m.encoding())

		case OpFunction:
			if ferr := m.opFunction(op); ferr != nil {
				return nil, ferr
			}

		case OpConnState:
			v, cerr := m.connStateValue(op.P4.(string))
			if cerr != nil {
				return nil, cerr
			}
			m.regs[op.P3] = v

		case OpLike:
			if lerr := m.opLike(op); lerr != nil {
				return nil, lerr
			}

		case OpGlob:
			if gerr := m.opGlob(op); gerr != nil {
				return nil, gerr
			}

		case OpMatch:
			info := op.P4.(*matchCompileInfo)
			row, gerr := m.gatherScopesRow(info.scopes, info.cursors, info.colBases)
			if gerr != nil {
				return nil, gerr
			}
			ctx := &evalCtx{tables: info.scopes, vals: row, outer: m.outer, pager: m.pager, params: m.params}
			// The pattern was CODED into a register just above this
			// instruction (matchCompileInfo.patReg); read it as a value, the
			// way fts3's xFilter reads apVal[0]. BOTH compile routes code one
			// now (compileMatchExpr's fts3 arm, vdbe_codegen.go, and
			// compileFts5Match, fts5_match_placement.go), so an unset flag is
			// an internal inconsistency -- reported rather than read as
			// register 0, which is allocatable and would answer with some
			// other expression's value (a wrong answer, not a crash).
			if !info.patCompiled {
				return nil, fmt.Errorf("vdbe: OpMatch carries no compiled pattern register")
			}
			v, merr := evalMatchExprLangid(ctx, info.expr, info.langid, info.contentUnneeded, m.regs[info.patReg])
			if merr != nil {
				return nil, merr
			}
			m.regs[op.P2] = v

		case OpFts3Aux:
			info := op.P4.(*fts3AuxCompileInfo)
			row, gerr := m.gatherScopesRow(info.scopes, info.cursors, nil)
			if gerr != nil {
				return nil, gerr
			}
			ctx := &evalCtx{tables: info.scopes, vals: row, outer: m.outer, pager: m.pager, params: m.params}
			args := make([]Value, len(info.argRegs))
			for i, r := range info.argRegs {
				args[i] = m.regs[r]
			}
			// A non-literal MATCH query was coded into a register just above
			// this instruction (fts3AuxCompileInfo.patReg); read it as a
			// value, the way fts3's xFilter reads apVal[0]. A literal one
			// leaves patCompiled false and carries its string on the payload.
			var pat Value
			if info.patCompiled {
				pat = m.regs[info.patReg]
			}
			v, aerr := evalFts3Aux(ctx, info, args, pat)
			if aerr != nil {
				return nil, aerr
			}
			m.regs[op.P2] = v

		case OpFts3Optimize:
			v, oerr := evalFts3Optimize(m.pager, op.P4.(*fts3OptimizeInfo))
			if oerr != nil {
				return nil, oerr
			}
			m.regs[op.P2] = v

		case OpFts5Aux:
			info := op.P4.(*fts5AuxCompileInfo)
			row, gerr := m.gatherScopesRow(info.scopes, info.cursors, nil)
			if gerr != nil {
				return nil, gerr
			}
			ctx := &evalCtx{tables: info.scopes, vals: row, outer: m.outer, pager: m.pager, params: m.params}
			args := make([]Value, len(info.argRegs))
			for i, r := range info.argRegs {
				args[i] = m.regs[r]
			}
			v, aerr := runFts5Aux(ctx, info, args)
			if aerr != nil {
				return nil, aerr
			}
			m.regs[op.P2] = v

		case OpWindowAppend:
			shape := op.P4.(*windowAppendShape)
			if m.windowBatch == nil {
				m.windowBatch = newWindowRows(op.P2, shape.keep)
			}
			if aerr := m.windowBatch.appendRow(m.regs[op.P1:op.P1+op.P2], shape.intReals); aerr != nil {
				return nil, aerr
			}

		case OpWindowFinal:
			extra, werr := m.windowFinal(op.P4.(*windowPlan))
			if werr != nil {
				if te, ok := werr.(*windowTailErr); ok {
					return nil, &windowTailErr{rows: append(rows, te.rows...), err: te.err}
				}
				return nil, werr
			}
			if len(rows) == 0 {
				rows = extra
			} else {
				rows = append(rows, extra...)
			}
			if m.yield && len(rows) > 0 {
				m.resumePC = pc + 1
				return rows, nil
			}

		case OpComputeGenerated:
			tbl := op.P4.(*tableMeta)
			if gerr := computeGeneratedInto(tbl.name, tbl.cols, m.regs[op.P1:op.P1+len(tbl.cols)]); gerr != nil {
				return nil, gerr
			}

		case OpTypeCheck:
			// A STRICT table's datatype check over the row image in
			// r[P1..P1+ncol-1] -- checkStrictColumnTypes (insert_write.go),
			// the SAME function the row-at-a-time enforcement sites call
			// (insert_write.go, fk.go), so the two
			// cannot drift on which values a STRICT column accepts. Returned
			// as a PLAIN error, not a conflictHalt: see OpTypeCheck's own
			// doc comment (vdbe_op.go) for why an OR-clause must not soften
			// it.
			tc := op.P4.(*typeCheckPlan)
			if serr := checkStrictColumnTypes(tc.tbl, m.regs[op.P1:op.P1+len(tc.tbl.cols)]); serr != nil {
				return nil, fmt.Errorf("%s: %w", tc.prefix, serr)
			}

		case OpBitAnd, OpBitOr, OpShiftLeft, OpShiftRight:
			// r[P3] = r[P2] OP r[P1]
			m.regs[op.P3] = bitwiseBinaryValue(bitwiseOpName[op.Op], m.regs[op.P2], m.regs[op.P1])

		case OpOpenRead:
			if err := m.execOpenRead(op, insns); err != nil {
				return nil, err
			}

		case OpSeekRowidHint:
			if cursorHasNoBtree(m.cursors[op.P1]) {
				break
			}
			// A key that is no integer equals no rowid: the cursor visits
			// nothing, as C's loop does, so the WHERE never runs on rows C skips.
			key, ok := seekRowidKey(m.regs[op.P2])
			cur := m.cursors[op.P1]
			cur.seekConfigured, cur.seekNone = true, !ok
			cur.seekKey = key
			cur.seekReseek = op.P3 == 1 // correlated join seek: re-seek per rewind

		case OpSeekRowidRangeHint:
			if cursorHasNoBtree(m.cursors[op.P1]) {
				break
			}
			m.cursors[op.P1].narrowRowidRangeBy(op.P3, m.regs[op.P2])

		case OpRowidReadBound:
			if cursorHasNoBtree(m.cursors[op.P1]) {
				break
			}
			kinds := op.P4.([]int)
			cur := m.cursors[op.P1]
			cur.billLimit = int64(op.P3)
			cur.billRangeBy(kinds, m.regs[op.P2:op.P2+len(kinds)])
			cur.billLeft, cur.billCapped = min(cur.billLeft, cur.readCap()), true

		case OpInList:
			m.regs[op.P2] = m.inList(op)

		case OpSeekRowidSetHint:
			if cursorHasNoBtree(m.cursors[op.P1]) {
				break
			}
			if h, ok := op.P4.(*indexUnionHint); ok {
				m.execSeekIndexUnion(op, h)
				break
			}
			// C's IN loop over the rowid seeks each value of its ephemeral
			// index once, in order; a value no integer equals no rowid.
			cur := m.cursors[op.P1]
			keys := cur.seekSet[:0]
			for _, v := range m.regs[op.P2 : op.P2+op.P3] {
				if key, ok := seekRowidKey(v); ok {
					keys = append(keys, key)
				}
			}
			slices.Sort(keys)
			cur.seekSet, cur.seekSetConfigured = slices.Compact(keys), true
			cur.seekGroups, cur.seekChecks, cur.seekTerms = nil, nil, nil

		case OpSeekIndexHint:
			if err := m.execSeekIndexHint(op); err != nil {
				return nil, err
			}

		case OpAutoIndexOrder:
			if err := m.execAutoIndexOrder(op); err != nil {
				return nil, err
			}

		case OpSortedSeek:
			cur := m.cursors[op.P1]
			if cur != nil && cur.segSortable() && cur.segSortedSeek(op.P4.(*sortedSeekHint), m.regs[op.P2], m.regs, m.encoding()) {
				break
			}
			if cur != nil {
				cur.unserveSegSorted()
				if err := m.applyPendingOrder(cur); err != nil {
					return nil, err
				}
				if key := cur.idxSeekOrder; cur.idxListOnce {
					// A list OpAutoIndexOrder positioned holds no rows to sort
					// and search: they are built, in its key's order.
					cur.idxListOnce, cur.idxListReady, cur.idxSeekOrder = false, false, nil
					cur.segSrc, cur.segCur = nil, nil
					if err := m.orderCursor(cur, key, true); err != nil {
						return nil, err
					}
				}
			}
			if cur == nil || cur.rowStore != nil || cur.streamable || cur.seekReseek || cur.refillEach || cur.sub != nil || cur.vt != nil ||
				cursorHasNoBtree(cur) && cur.fill == nil && !cur.materialized {
				break // a cursor whose rows are not one list built once
			}
			if !cur.materialized {
				cur.params = m.params
				if rerr := cur.rewind(); rerr != nil {
					return nil, rerr
				}
			}
			h := op.P4.(*sortedSeekHint)
			var sk rowSortKey
			cache := cur.sorted == nil && runOnceRows(cur) && len(cur.rows) > 0
			if cache {
				sk = rowSortKey{hint: h, first: &cur.rows[0], n: len(cur.rows)}
				if s, ok := m.stmtRoot().rowSorts[sk]; ok {
					cp := *s // its own run position
					cur.sorted, cache = &cp, false
				}
			}
			cur.sortedSeek(h, m.regs[op.P2], m.regs, m.encoding())
			if cache && cur.sorted != nil && cur.sorted.ok {
				root := m.stmtRoot()
				if root.rowSorts == nil {
					root.rowSorts = map[rowSortKey]*sortedRows{}
				}
				cp := *cur.sorted
				root.rowSorts[sk] = &cp
			}

		case OpMultiOrTag:
			cur := m.cursors[op.P1]
			if cur == nil || cur.pos < 0 || cur.pos >= len(cur.rows) {
				return nil, fmt.Errorf("vdbe: OpMultiOrTag on a cursor with no current materialized row")
			}
			if len(cur.multiOrGrp) != len(cur.rows) {
				cur.multiOrGrp = make([]int, len(cur.rows))
			}
			cur.multiOrGrp[cur.pos] = int(m.regs[op.P2].I)

		case OpMultiOrSort:
			cur := m.cursors[op.P1]
			if cur == nil || len(cur.rows) == 0 {
				break // nothing bound, or an empty table: nothing was tagged
			}
			if err := multiOrSortTagged(cur, op.P4.(*multiOrOrder), m.encoding()); err != nil {
				return nil, err
			}

		case OpOpenDerived:
			ds := op.P4.(*derivedSource)
			dsPager, perr := m.dbPager(ds.dbIdx)
			if perr != nil {
				return nil, perr
			}
			if ds.catalogScope != scopeAny {
				// The rowids stay all-zero: a catalog row's real rowid is not
				// reproducible here (this writer densely rebuilds the schema
				// table on flush, and a temp row's rowid is the TEMP database's
				// own in C SQLite), which is exactly what
				// schemaCatalogQueryGuard declines a rowid/oid/_rowid_
				// reference for (query.go).
				crows, cerr := dsPager.schemaCatalogRows(ds.catalogScope)
				if cerr != nil {
					return nil, cerr
				}
				m.cursors[op.P1] = openMaterializedCursor(ds.tbl, crows, nil)
				break
			}
			if ds.vtabWrite != nil {
				// The WRITE-side scan of a virtual table -- SQLite's
				// sqlite3WhereBegin over the vtab itself (update.c:1273,
				// delete.c:526). Its rows come from the MODULE's own write-side
				// source rather than from dsPager, which is exactly what keeps
				// the compiled route's row set identical to the one the module
				// half then mutates (vtabWriteRows, vdbe_vtab_write.go). No
				// subCache slot: this reads live state, once, at the top of the
				// program, and caching it across executions is the very thing
				// that would make it stale.
				if m.wctx == nil || m.wctx.db == nil {
					// Emitted only into a WRITE program, so unreachable --
					// reported rather than dereferenced (AGENTS.md invariant 2).
					return nil, fmt.Errorf("vdbe: virtual-table write scan with no write session")
				}
				rowids, rows, verr := m.wctx.db.vtabWriteRows(ds.vtabWrite)
				if verr != nil {
					return nil, verr
				}
				m.cursors[op.P1] = openMaterializedCursor(ds.tbl, rows, rowids)
				break
			}
			if ds.schemaWrite {
				// The WRITE-side scan of the schema catalog -- an ORDINARY
				// table scan in C SQLite once the writable_schema flag
				// stops tabIsReadOnly (delete.c:103-107) refusing the write,
				// so its WHERE reaches the same sqlite3WhereBegin every other
				// DELETE/UPDATE's does (delete.c:526, update.c:742). Its rows
				// come from the OVERLAY's own current view of the catalog
				// rather than from dsPager, which is what keeps this scan's
				// row set identical to the one OpSchemaWrite then edits (see
				// derivedSource.schemaWrite). No subCache slot: it reads live
				// state, once, at the top of the program.
				db, derr := m.schemaWriteDB()
				if derr != nil {
					return nil, derr
				}
				crows, cerr := db.wsCurrentCatalog()
				if cerr != nil {
					return nil, cerr
				}
				vals := make([][]Value, len(crows))
				rowids := make([]int64, len(crows))
				for i, r := range crows {
					vals[i] = r.vals
					rowids[i] = r.rowid
				}
				m.schemaWrite = &schemaWriteState{rows: crows}
				m.cursors[op.P1] = openMaterializedCursor(ds.tbl, vals, rowids)
				break
			}
			if ds.vtab != nil {
				if len(ds.vtabCorr) > 0 {
					// A CORRELATED source (vtab_correlated.go): this opcode
					// sits INSIDE the join, at the top of its own level, and
					// the constraint values are in registers the outer loops
					// just wrote -- C's own "codeExprOrVector(pParse, pRight,
					// iTarget, 1)" (wherecode.c:1584) feeding the OP_VFilter
					// below it. No subCache slot: the row set differs per outer
					// row, which is the entire point.
					if vs := m.keptVtabStream(ds); vs != nil && ds.vtabStream {
						for k, ci := range vs.scan.argvFrom {
							vs.scan.argv[k] = m.regs[ds.vtabCorr[ci].reg]
						}
						cur := m.openCursorInto(op.P1, nil, ds.tbl)
						cur.pos, cur.vt = -1, vs
						vs.unread = ^m.cursorMask(insns, op.P1)
						break
					}
					corr := make([]vtabCorrValue, len(ds.vtabCorr))
					for i, t := range ds.vtabCorr {
						corr[i] = vtabCorrValue{conj: t.conj, arg: t.arg, elem: t.elem, col: t.col, op: t.op, v: m.regs[t.reg]}
					}
					if ds.vtabStream {
						vt, params, outer := *ds.vtab, m.params, m.outer
						vs := &vtabStream{
							unread: ^m.cursorMask(insns, op.P1),
							fallback: func() ([][]Value, []int64, error) {
								_, rows, rowids, err := dsPager.materializeVtab(vt, params, outer, ds.vtabTrig, m, corr)
								return rows, rowids, err
							},
						}
						vs.start = func() (*vtabScan, error) {
							sc, err := dsPager.startVtabStream(vt, params, outer, ds.vtabTrig, m, corr, 0)
							if sc != nil && err == nil {
								m.keepVtabStream(ds, vs, sc)
							}
							return sc, err
						}
						m.cursors[op.P1] = openVtabStreamCursor(ds.tbl, vs)
						break
					}
					_, rows, rowids, verr := dsPager.materializeVtab(*ds.vtab, m.params, m.outer, ds.vtabTrig, m, corr)
					if verr != nil {
						return nil, verr
					}
					m.cursors[op.P1] = openMaterializedCursor(ds.tbl, rows, rowids)
					if ds.rightJoin {
						m.cursors[op.P1].rjByRowid = true
						if m.rjMatched == nil {
							m.rjMatched = map[int]map[uint64]bool{}
						}
						if m.rjMatched[op.P1] == nil {
							m.rjMatched[op.P1] = map[uint64]bool{}
						}
					}
					break
				}
				slot := op.P2
				if ds.vtabStream && ds.lazy {
					m.cursors[op.P1] = openVtabStreamCursor(ds.tbl, &vtabStream{
						unread: ^m.cursorMask(insns, op.P1),
						start: func() (*vtabScan, error) {
							return dsPager.startVtabStream(*ds.vtab, m.params, m.outer, ds.vtabTrig, m, nil, ds.vtabOffset)
						},
						fallback: func() ([][]Value, []int64, error) {
							return m.runVtabOnce(slot, ds, dsPager)
						},
					})
					break
				}
				m.cursors[op.P1] = openFillCursor(ds.tbl, func() ([][]Value, []int64, error) {
					return m.runVtabOnce(slot, ds, dsPager)
				}, false, nil, derivedRaw)
				if !ds.lazy {
					if ferr := m.cursors[op.P1].rewind(); ferr != nil {
						return nil, ferr
					}
				}
				break
			}
			if ds.recSelf != nil {
				cur, rerr := m.openRecursiveSelf(ds, m.cursors[op.P1])
				if rerr != nil {
					return nil, rerr
				}
				m.cursors[op.P1] = cur
				break
			}
			if ds.cte != nil {
				slot := op.P2
				// A reference counted at compile time as the CTE's only one
				// may have been joined by later ones (nUse counts every
				// reference in the statement, select.c:5767): two or more
				// without AS NOT MATERIALIZED make C materialize it instead
				// (fromClauseTermCanBeCoroutine's (2b)).
				if b := ds.cte.binding; ds.rerun && (b.m10d == cteM10dNo || b.uses() < 2) {
					cur := openFillCursor(ds.tbl, func() ([][]Value, []int64, error) {
						_, rows, err := dsPager.resolveCTERows(ds.cte.name, ds.cte.binding, m.params)
						return rows, nil, err
					}, true, ds.keepSubtype, ds.record)
					cur.refillEach = true
					m.cursors[op.P1] = cur
					break
				}
				m.cursors[op.P1] = m.openSlotFillCursor(op.P1, slot, ds, dsPager, func() (func() ([][]Value, []int64, error), func() ([][]Value, bool)) {
					fill := func() ([][]Value, []int64, error) {
						rows, err := m.runCTEOnce(slot, ds, dsPager)
						return rows, nil, err
					}
					return fill, func() ([][]Value, bool) { return m.onceRows(slot) }
				})
				if !ds.lazy {
					if ferr := m.cursors[op.P1].rewind(); ferr != nil {
						return nil, ferr
					}
				}
				break
			}
			srcPager := ds.pager
			if srcPager == nil {
				srcPager = dsPager
			}
			if m.streamsDerived(ds, insns) {
				// A co-routine rather than a materialization: see subStream
				// (vdbe_stream.go) and derivedSource.stream.
				m.cursors[op.P1] = openStreamCursor(ds.tbl, m.newSubStream(ds, srcPager, insns))
				break
			}
			if ds.rerun && ds.upfrom == nil && ds.viewUpfrom == nil && srcPager == m.pager && !ds.firingShared() {
				// A co-routine in an inner loop: the body runs at every rewind,
				// never from the run-once cache (derivedSource.rerun).
				prog := ds.prog
				cur := openFillCursor(ds.tbl, func() ([][]Value, []int64, error) {
					if !prog.Correlated {
						lp, lpager, lerr := m.liveLower(prog, srcPager)
						if lerr != nil {
							return nil, nil, lerr
						}
						rows, err := lp.execTrig(lpager, m.params, m)
						return rows, nil, err
					}
					rows, err := prog.execWithParent(m)
					return rows, nil, err
				}, true, ds.keepSubtype, ds.record)
				cur.refillEach = true
				m.cursors[op.P1] = cur
				break
			}
			if ds.upfrom == nil && ds.viewUpfrom == nil && (!ds.prog.Correlated || srcPager == m.pager) {
				// Materialized on the first rewind, at the top of its own loop
				// (vdbeCursor.fill).
				slot, prog := op.P2, ds.prog
				m.cursors[op.P1] = m.openSlotFillCursor(op.P1, slot, ds, srcPager, func() (func() ([][]Value, []int64, error), func() ([][]Value, bool)) {
					fill := func() ([][]Value, []int64, error) {
						if ds.stmtOnce || ds.cteOnce && m.stmtRoot().wctx == nil {
							rows, err := m.runStmtOnce(slot, prog, srcPager)
							return rows, nil, err
						}
						if ds.firingCTE != nil && !prog.Correlated {
							rows, err := m.runFiringCTE(slot, ds, srcPager)
							return rows, nil, err
						}
						if !prog.Correlated {
							rows, err := m.runSubOnce(slot, prog, srcPager)
							return rows, nil, err
						}
						rows, err := prog.execWithParent(m)
						return rows, nil, err
					}
					peek := func() ([][]Value, bool) {
						if ds.stmtOnce || ds.cteOnce && m.stmtRoot().wctx == nil {
							if rows, ok := m.stmtRoot().stmtOnceRows[prog]; ok {
								return rows, true
							}
						} else if prog.Correlated {
							return nil, false
						} else if ds.firingShared() {
							if rows, ok := m.stmtRoot().cteRows[ds.firingCTE.binding]; ok {
								return rows, true
							}
						}
						return m.onceRows(slot)
					}
					return fill, peek
				})
				if !ds.lazy {
					if ferr := m.cursors[op.P1].rewind(); ferr != nil {
						return nil, ferr
					}
				}
				break
			}
			var rows [][]Value
			var derr error
			switch {
			case !ds.prog.Correlated:
				rows, derr = m.runSubOnce(op.P2, ds.prog, srcPager)
			case srcPager == m.pager:
				// A derived table whose body binds a column of a query
				// enclosing THIS one (resolveDerivedSource's barrier compile):
				// its rows depend on the current outer row, so it is
				// materialized against the live parent frame and never cached
				// -- exactly what runSub does for a correlated scalar/IN
				// subquery.
				rows, derr = ds.prog.execWithParent(m)
			default:
				// A correlated body over a DIFFERENT pager: execWithParent
				// would run it against the enclosing statement's pager, which
				// is not the database it was compiled against. Unreachable by
				// construction -- the only derived source carrying its own
				// pager is a foreign-qualified VIEW, whose body is compiled
				// with no enclosing scope and so is never correlated -- but
				// reported rather than answered from the wrong file.
				return nil, fmt.Errorf("vdbe: correlated derived table over a foreign database")
			}
			if derr != nil {
				return nil, derr
			}
			if ds.viewUpfrom != nil {
				// update.c:243-247's SRT_Table destination for a VIEW target:
				// the join's rows go in as they are, auto-keyed, with no
				// collapse. All that is left is the ambiguity refusal, which
				// is a property of the DATA and so belongs here rather than in
				// a compile decline -- see checkViewUpfromRows.
				if verr := checkViewUpfromRows(ds.viewUpfrom, rows); verr != nil {
					return nil, verr
				}
			}
			if ds.upfrom != nil {
				// select.c:1355's SRT_Upfrom destination: collapse the join's
				// rows onto one KEYED entry per target row. The cursor is
				// materialized rather than derived precisely because those keys
				// must read back through OpRowid (update.c:861's "OP_Rowid
				// iEph, regOldRowid"), which an ordinary derived cursor answers
				// with a zero placeholder.
				keys, vals, uerr := collapseUpfromRows(ds.upfrom, rows)
				if uerr != nil {
					return nil, uerr
				}
				m.cursors[op.P1] = openMaterializedCursor(ds.tbl, vals, keys)
				break
			}
			dcur, oerr := openDerivedCursor(ds.tbl, rows, ds.keepSubtype, ds.record)
			if oerr != nil {
				return nil, oerr
			}
			m.cursors[op.P1] = dcur

		case OpVtabOmitOffset:
			if cur := m.cursors[op.P1]; cur != nil && cur.vt != nil && cur.vt.scan != nil && cur.vt.scan.omitOffset {
				m.regs[op.P2] = Value{Typ: Int, I: 0}
			}

		case OpSegSkip:
			cur := m.cursors[op.P1]
			if r := &m.regs[max(op.P2, 0)]; op.P2 >= 0 && cur != nil && cur.segSrc != nil && r.Typ == Int && r.I > 1 {
				n := cur.segSrc.skip(r.I - 1)
				r.I -= n
				cur.pos += int(n)
				if b := min(n, cur.billLeft); b > 0 {
					cur.billLeft -= b
					m.nRead += b
				}
			}

		case OpIfEmpty:
			if op.P1 < 0 || op.P1 >= len(m.cursors) {
				break // not a cursor of this program: no answer, so no jump
			}
			if tbl, ok := op.P4.(*resolvedTable); ok && tbl != nil {
				// A table no loop of this program reads: opened here, the
				// first time (compileExistsSubquery).
				if cur := m.cursors[op.P1]; cur == nil || cur.tbl != tbl {
					rp, perr := m.dbPager(op.P3)
					if perr != nil {
						return nil, perr
					}
					m.cursors[op.P1] = m.openCursorInto(op.P1, rp, tbl)
				}
				// Nothing reads its rows: one row answers, not the whole table.
				if empty, ok := m.cursors[op.P1].tableEmpty(); ok {
					if empty {
						pc = op.P2
						continue
					}
					break
				}
			}
			cur := m.cursors[op.P1]
			if cur != nil && cur.sorted != nil && cur.sorted.ok {
				// A seek narrowed the rows; the full list answers.
				if len(cur.sorted.orig) == 0 {
					pc = op.P2
					continue
				}
				break
			}
			if cur == nil || (cur.tbl == nil && cur.fill == nil) || cur.rowStore != nil || cur.sub != nil || cur.vt != nil || cur.streamable || cur.seekConfigured ||
				cur.seekSetConfigured || cur.idxSeekConfigured || cur.seekReseek || cur.segFilter != nil {
				break
			}
			// One row answers here too: the seeks configured after this
			// rewind again, so a rewind now would copy the whole table only
			// to be thrown away. Asked afresh, as a rewind would be.
			cur.emptyKnown = false
			if empty, ok := cur.tableEmpty(); ok {
				if empty {
					pc = op.P2
					continue
				}
				break
			}
			cur.params = m.params
			if rerr := cur.rewind(); rerr != nil {
				return nil, rerr
			}
			if !cur.advance() {
				if cur.streamErrPending != nil {
					return nil, cur.streamErrPending
				}
				pc = op.P2
				continue
			}

		case OpRewind:
			cur := m.cursors[op.P1]
			if cur.pendingOrder != nil && cur.walkList {
				// An order list is read through the scan's pre-filter.
				cur.segFilter, _ = op.P4.(*segRowFilter)
			}
			if err := m.applyPendingOrder(cur); err != nil {
				return nil, err
			}
			// P4, when the row-filter recogniser attached one, is a compiled
			// candidate-set restriction for a columnar scan (see
			// segment_row_filter.go). Every other cursor ignores it.
			cur.segFilter, _ = op.P4.(*segRowFilter)
			// rewind() can reach multiOrOrderCursor, which
			// evaluates compiled WHERE disjuncts; those may carry a bound
			// parameter. See vdbeCursor.params.
			cur.params = m.params
			if rerr := cur.rewind(); rerr != nil {
				return nil, rerr
			}
			if cur.writeHint > 0 && m.wctx != nil {
				// With room to spare (within what putWriteCtx keeps): the next
				// statement of about this size then reuses it rather than
				// regrowing it for a few more rows.
				if j := m.wctx.journalSlice(); cap(j)-len(j) < cur.writeHint {
					m.wctx.journal = slices.Grow(j, min(cur.writeHint+cur.writeHint/4, max(cur.writeHint, 1<<14-len(j))))
				}
				cur.writeHint = 0
			}
			cur.billLeft = 0
			if m.billedCursor(insns, op.P1) {
				cur.billLeft = cur.readCap()
				cur.billCapped = cur.billLeft != math.MaxInt64
				if op.P1 == m.bareCount {
					cur.billLeft, cur.billCapped = 0, true
					m.nRead += cur.countReads()
				}
				if cur.segFilter != nil && cur.segSrc != nil {
					cur.segSrc.bill, cur.segSrc.billLeft = &m.nRead, &cur.billLeft
				}
				m.nRead += cur.filterPassed
			}
			cur.filterPassed = 0
			if !cur.advance() {
				if cur.streamErrPending != nil {
					return nil, cur.streamErrPending
				}
				pc = op.P2
				continue
			}
			if cur.billLeft > 0 {
				cur.billLeft--
				m.nRead++
			}

		case OpNext:
			cur := m.cursors[op.P1]
			if cur.advance() {
				if cur.billLeft > 0 {
					cur.billLeft--
					m.nRead++
				}
				if m.intr != nil && m.intr.Load() {
					return nil, ErrInterrupted
				}
				pc = op.P2
				continue
			}
			if cur.streamErrPending != nil {
				return nil, cur.streamErrPending
			}

		case OpColumn:
			if cerr := m.cursors[op.P1].readColumn(int(op.P2), &m.regs[op.P3]); cerr != nil {
				return nil, cerr
			}

		case OpRowid:
			cur := m.cursors[op.P1]
			if cur.rowidNull {
				m.regs[op.P2] = Value{Typ: Null}
			} else {
				m.regs[op.P2] = Value{Typ: Int, I: int64(cur.rowid)}
			}

		case OpOuterColumn:
			fr := m.outerFrame(int(op.P5))
			if cerr := fr.cursors[op.P1].readColumn(int(op.P2), &m.regs[op.P3]); cerr != nil {
				return nil, cerr
			}

		case OpOuterAggReg:
			// The aggregate-result register block of the frame P5 levels up --
			// see the opcode's own comment (vdbe_op.go) for why C needs no
			// equivalent and this engine does.
			m.regs[op.P3] = m.outerFrame(int(op.P5)).regs[op.P1]

		case OpOuterRowid:
			cur := m.outerFrame(int(op.P5)).cursors[op.P1]
			if cur.rowidNull {
				m.regs[op.P2] = Value{Typ: Null}
			} else {
				m.regs[op.P2] = Value{Typ: Int, I: int64(cur.rowid)}
			}

		case OpClearSubtype:
			// The subtype loss a serialized record gives C SQLite for free
			// -- see the opcode's own comment (vdbe_op.go).
			m.regs[op.P1].Subtype = 0

		case OpClose:
			if cur := m.cursors[op.P1]; cur != nil {
				cur.close()
			}

		case OpNullRow:
			m.cursors[op.P1].nullRow()

		case OpRightJoinMark:
			if cur := m.cursors[op.P1]; cur.rjByRowid {
				m.rjMatched[op.P1][cur.rowid] = true
			} else {
				cur.markMatched()
			}

		case OpRightJoinSweepOrder:
			cur := m.cursors[op.P1]
			if err := m.applyPendingOrder(cur); err != nil {
				return nil, err
			}
			cur.unsort()
			if !cur.materialized {
				if rerr := cur.rewind(); rerr != nil {
					return nil, rerr
				}
			}
			cur.params = m.params
			if !sweepOrderCursor(cur, op.P4.(*autoIndexKey), m.encoding()) {
				return nil, fmt.Errorf("vdbe: the RIGHT JOIN sweep order could not be computed")
			}

		case OpRightJoinSweepRewind:
			cur := m.cursors[op.P1]
			if err := m.applyPendingOrder(cur); err != nil {
				return nil, err
			}
			cur.unsort()
			if !cur.materialized {
				// The main pass never reached this cursor's OpRewind (e.g. an
				// empty preceding table) -- materialize it now so the sweep
				// below has rows to scan.
				if rerr := cur.rewind(); rerr != nil {
					return nil, rerr
				}
			}
			if !cur.sweepUnmatchedFrom(0, m.rjMatched[op.P1]) {
				pc = op.P2
				continue
			}
			for _, oc := range op.P4.([]int) {
				m.cursors[oc].nullRow()
			}

		case OpRightJoinSweepNext:
			cur := m.cursors[op.P1]
			if cur.sweepUnmatchedFrom(cur.pos+1, m.rjMatched[op.P1]) {
				for _, oc := range op.P4.([]int) {
					m.cursors[oc].nullRow()
				}
				pc = op.P2
				continue
			}

		case OpSorterOpen:
			s := newSorter(op.P4.(*sorterKeyInfo), m.encoding())
			if op.P5&p5RunLimit != 0 {
				var off int64
				if op.P5&p5RunOffset != 0 {
					off = m.regs[op.P3].I
				}
				s.keyInfo.bound = sorterRunBound(m.regs[op.P2].I, off)
			}
			m.sorters[op.P1] = s

		case OpMakeRecord:
			if _, view := op.P4.(recView); view {
				// The registers themselves, read before any of them is written
				// again (see recView): no copy, no allocation.
				m.recRegs[op.P3] = m.regs[op.P1 : op.P1+op.P2 : op.P1+op.P2]
				break
			}
			rec := m.recAlloc(op.P2)
			owned := m.wctx != nil && m.wctx.db.argsOwned
			borrow, _ := op.P4.(recBorrow)
			keep := op.P5&p5KeepReal != 0
			for i := 0; i < op.P2; i++ {
				v := m.regs[op.P1+i]
				if v.S == nil && !v.intReal {
					rec[i] = v
					continue
				}
				if keep && v.intReal {
					rec[i] = copyValue(v)
					continue
				}
				rec[i] = m.recordOf(v, i < len(borrow) && borrow[i], owned)
			}
			m.recRegs[op.P3] = rec

		case OpSorterCheck:
			s := m.sorters[op.P1]
			if s.loses(m.regs[op.P3 : op.P3+s.keyInfo.nKey]) {
				pc = op.P2
				continue
			}

		case OpSorterDone:
			if s := m.sorters[op.P1]; s.done(m.regs[op.P3 : op.P3+s.keyInfo.nKey]) {
				pc = op.P2
				continue
			}

		case OpSorterInsert:
			if op.P3 != 0 {
				d := m.distinctSets[op.P3-1]
				m.sorters[op.P1].insertKeyRow(m.recRegs[op.P2], d.seen[len(d.seen)-1][:op.P5])
				break
			}
			if rec := m.recRegs[op.P2]; m.sorters[op.P1].insert(rec) {
				m.recGiveBack(rec)
			}

		case OpSorterSort:
			s := m.sorters[op.P1]
			nonEmpty := s.sort(&sortStop{f: m.intr})
			if n := len(s.order); s.keyInfo.results && !m.yield {
				if m.maxRows > 0 {
					n = min(n, m.maxRows-len(rows))
				}
				rows = slices.Grow(rows, max(n, 0))
			}
			if m.intr != nil && m.intr.Load() {
				return nil, ErrInterrupted
			}
			if !nonEmpty {
				pc = op.P2
				continue
			}

		case OpSorterData:
			row := m.sorters[op.P1].data()
			if u, ok := op.P4.(*recUnpack); ok {
				row = u.expand(row, &m.unpackBuf)
			}
			if n := min(op.P3, len(row)); n > 0 {
				// P3: this record round-trip LOSES the JSON subtype on its
				// leading n values -- see OpSorterData's own doc comment.
				clearJSONSubtype(row[:n])
			}
			m.recRegs[op.P2] = row

		case OpRecordColumn:
			m.regs[op.P3] = m.recRegs[op.P1][op.P2]

		case OpSorterNext:
			if m.sorters[op.P1].next() {
				if m.intr != nil && m.intr.Load() {
					return nil, ErrInterrupted
				}
				pc = op.P2
				continue
			}

		case OpDistinctOpen:
			// P4 carries the output columns' collating sequences when at least
			// one is non-BINARY (distinctCollations); nil is every column
			// BINARY -- the same convention OpGroup uses.
			dcolls, _ := op.P4.([]string)
			m.distinctSets[op.P1] = newDistinctSet(dcolls, m.encoding())

		case OpDistinct:
			if best, ok := op.P4.(*distinctBestPlan); ok {
				// The registers are probed as they are; a row is copied only
				// when it is the one remembered.
				d, n := m.distinctSets[op.P1], int(op.P5)
				row := m.regs[op.P3 : op.P3+n+len(best.cols)]
				at, replace, h := d.probeBest(row, n, best)
				if at < 0 {
					rec := m.recAlloc(len(row))
					recordRow(rec, row, best.keepReal)
					d.add(rec, h)
					break
				}
				if replace {
					recordRow(d.seen[at], row, best.keepReal)
				}
				pc = op.P2
				continue
			}
			if m.distinctSets[op.P1].checkAndAdd(m.recRegs[op.P3]) {
				pc = op.P2
				continue
			}

		case OpAggReset:
			// The set the machine's last execution left, rebuilt, for the first
			// group; every later group gets its own, since a finished group's
			// set may still be referenced (a hash bucket keeps its own). An
			// inlined body's set is its last run's, which nothing references
			// once its one row was read.
			plan := op.P4.(*aggPlan)
			if plan.slot != 0 {
				m.aggSlotSwap(plan.slot)
				m.aggAccs = reuseAggAccs(m.aggAccs, plan)
				m.aggSlotSwap(plan.slot)
				break
			}
			m.aggAccs = reuseAggAccs(m.aggSpare, plan)
			m.aggSpare = nil

		case OpSegUnionCount:
			if m.segVirtualCellsHold(insns, &virtMemo) && m.segUnionCount(insns, op) {
				pc = op.P3
				continue
			}

		case OpSegFilterCount:
			// The JITted VDBE's filter. The cursor's table is columnar, so the
			// count comes from the segments' own blocks -- four rows per
			// compare where the loop this replaced did one per row.
			//
			// It DECLINES rather than guesses: a column that is not a
			// fixed-width block, a NULL, a value in the exception list, or a
			// machine without vectors all send it back to the loop, which is
			// still in the program because the peephole only runs when it can
			// prove the whole shape.
			plan, ok := op.P4.(*segFilterPlan)
			if !ok || m.pager == nil {
				return nil, fmt.Errorf("vdbe: OpSegFilterCount without a plan")
			}
			cur := m.cursors[op.P2]
			if cur == nil || cur.tbl == nil || cur.pager == nil {
				return nil, fmt.Errorf("vdbe: OpSegFilterCount on a closed cursor")
			}
			if !m.segVirtualCellsHold(insns, &virtMemo) {
				segFilterDeclined.Add(1)
				break
			}
			// Resolve each bound from its register now, since a parameter has
			// no value until the statement runs. A non-integer bound (TEXT,
			// REAL, NULL) declines rather than being coerced: the kernel
			// compares int64 lanes, and cross-class ordering and NULL logic are
			// what a coercion would get wrong.
			//
			// Every one of these reads the cursor's own pager, not m.pager: a
			// root page is file-local, so counting root N in main for a cursor
			// over TEMP or an attachment answers about a different table.
			//
			// A comparison on a REAL block runs fastest as the compiled
			// program, which reads the block as doubles: the kernels below
			// compare int64 lanes and leave a REAL to a slower path.
			// The rows a seek of the PRIMARY KEY lists, where they are few,
			// before any walk of the table. A count under one comparison is
			// left to the column's index, which reads no row.
			var narrow *segPicked
			if plan.prog != nil && (plan.isSum || len(plan.preds)+len(plan.semis)+len(plan.ins)+len(plan.likes) > 1) {
				if narrow = m.segPKPickAhead(insns, pc+1, cur, op.P2); narrow != nil && narrow.o != nil {
					m.segPick = narrow
					vs, served, err := m.segRunProgramAll(cur.pager, cur.tbl, plan.prog)
					m.segPick = nil
					if err != nil {
						return nil, err
					}
					if served && len(vs) == 1 {
						segPKPicksServed.Add(1)
						segFilterServed.Add(1)
						m.regs[op.P1] = vs[0]
						m.nRead += m.segFilterReads(cur, plan, insns, pc, m.regs[op.P1])
						pc = op.P3
						continue
					}
				}
			}
			// The program reads every row, and in an index's order sorts them
			// all first: a narrow seek's loop answers sooner.
			seekFirst := plan.prog != nil && m.prologueSeekNarrow(insns, pc+1, cur, op.P2)
			progFirst := plan.prog != nil && !seekFirst && cur.pager.segReadsReal(cur.tbl.root, plan.preds)
			if progFirst {
				m.segPick = narrow.unlisted()
				vs, served, err := m.segRunProgramAll(cur.pager, cur.tbl, plan.prog)
				m.segPick = nil
				if err != nil {
					return nil, err
				}
				if served && len(vs) == 1 {
					segFilterServed.Add(1)
					m.regs[op.P1] = vs[0]
					m.nRead += m.segFilterReads(cur, plan, insns, pc, m.regs[op.P1])
					pc = op.P3
					continue
				}
			}
			if preds, okBounds := m.segPlanPreds(plan, cur.tbl.cols); okBounds && (len(plan.semis) > 0 || len(plan.ins) > 0 || len(plan.likes) > 0) {
				semis, okSemi := m.segSemis(plan.semis)
				ins, okIn := m.segIns(plan.ins)
				likes, okLike := m.segLikes(plan.likes)
				if okSemi && okIn && okLike {
					if plan.isSum {
						if v, served := cur.pager.segSemiSumTable(cur.tbl.root, cur.tbl, preds, semis, ins, likes, plan.sumCol); served {
							segFilterServed.Add(1)
							m.regs[op.P1] = v
							m.nRead += m.segFilterReads(cur, plan, insns, pc, m.regs[op.P1])
							pc = op.P3
							continue
						}
					} else if total, served := cur.pager.segSemiCountTable(cur.tbl.root, cur.tbl, preds, semis, ins, likes); served {
						segFilterServed.Add(1)
						m.regs[op.P1] = Value{Typ: Int, I: int64(total)}
						m.nRead += m.segFilterReads(cur, plan, insns, pc, m.regs[op.P1])
						pc = op.P3
						continue
					}
				}
			} else if okBounds {
				if plan.isSum {
					if v, served := cur.pager.segFilterSumTable(cur.tbl.root, preds, cur.tbl.cols, plan.sumCol, cur.tbl.ipkIndex); served {
						segFilterServed.Add(1)
						m.regs[op.P1] = v
						m.nRead += m.segFilterReads(cur, plan, insns, pc, m.regs[op.P1])
						pc = op.P3
						continue
					}
				} else if total, served := cur.pager.segFilterCountTable(cur.tbl.root, preds, cur.tbl.cols, cur.tbl.ipkIndex); served {
					segFilterServed.Add(1)
					m.regs[op.P1] = Value{Typ: Int, I: int64(total)}
					m.nRead += m.segFilterReads(cur, plan, insns, pc, m.regs[op.P1])
					pc = op.P3
					continue
				}
			}
			if plan.prog != nil && !progFirst && !seekFirst {
				m.segPick = narrow.unlisted()
				vs, served, err := m.segRunProgramAll(cur.pager, cur.tbl, plan.prog)
				m.segPick = nil
				if err != nil {
					return nil, err
				}
				if served && len(vs) == 1 {
					segFilterServed.Add(1)
					m.regs[op.P1] = vs[0]
					m.nRead += m.segFilterReads(cur, plan, insns, pc, m.regs[op.P1])
					pc = op.P3
					continue
				}
			}
			segFilterDeclined.Add(1)
			// Not served: fall through to the loop, which the peephole left in
			// the program precisely so this branch has somewhere to go.

		case OpSegOrderLimit:
			// The ORDER BY ... LIMIT twin of OpSegFilterCount: same guard
			// shape, same decline-by-falling-through, but it produces a row
			// SET which OpSegEmitRow then walks.
			plan, okPlan := op.P4.(*segOrderPlan)
			if !okPlan || m.pager == nil {
				return nil, fmt.Errorf("vdbe: OpSegOrderLimit without a plan")
			}
			cur := m.cursors[op.P2]
			if cur == nil || cur.tbl == nil || cur.pager == nil {
				return nil, fmt.Errorf("vdbe: OpSegOrderLimit on a closed cursor")
			}
			if !m.segVirtualCellsHold(insns, &virtMemo) {
				segFilterDeclined.Add(1)
				break
			}
			// The int64 path first, because it is measured faster; the Value
			// path when a key or output column is not a clean int64 block --
			// a TEXT key, a BLOB column, a NULL-bearing one. Before the second
			// existed, all of those declined to the loop.
			rows, served := cur.pager.segOrderLimitTable(cur.tbl.root, plan, cur.tbl.ipkIndex)
			if !served {
				rows, served = cur.pager.segOrderLimitValues(cur.tbl.root, plan, cur.tbl.ipkIndex)
			}
			if served {
				segFilterServed.Add(1)
				m.nRead += min(guardReads(cur, false, -1), m.prologueReadBound(cur, insns, pc+1))
				segVirtualRealRows(rows, plan.outCols, cur.tbl)
				m.segRows, m.segRow = rows[min(plan.offset, len(rows)):], 0
				pc = op.P3
				continue
			}
			segFilterDeclined.Add(1)

		case OpSegVectorTopK:
			vplan, okPlan := op.P4.(*segVectorPlan)
			cur := m.cursors[op.P2]
			if !okPlan || cur == nil || cur.tbl == nil || cur.pager == nil {
				return nil, fmt.Errorf("vdbe: OpSegVectorTopK without a plan or an open cursor")
			}
			// A query whose encoder fails declines: the loop raises the error.
			if q, ok := vplan.query.value(m.params); ok && m.segVirtualCellsHold(insns, &virtMemo) {
				if rows, served := cur.pager.segVectorTopK(cur.tbl.root, vplan, cur.tbl.ipkIndex, q); served {
					segFilterServed.Add(1)
					m.nRead += min(guardReads(cur, false, -1), m.prologueReadBound(cur, insns, pc+1))
					m.segRows, m.segRow = rows[min(vplan.offset, len(rows)):], 0
					pc = op.P3
					continue
				}
			}
			segFilterDeclined.Add(1)

		case OpSegDistinct:
			dplan, okPlan := op.P4.(*segDistinctPlan)
			cur := m.cursors[op.P2]
			if !okPlan || cur == nil || cur.tbl == nil || cur.pager == nil {
				return nil, fmt.Errorf("vdbe: OpSegDistinct without a plan or an open cursor")
			}
			if !m.segVirtualCellsHold(insns, &virtMemo) {
				segFilterDeclined.Add(1)
				break
			}
			if rows, served := cur.pager.segDistinctTable(cur.tbl.root, dplan.col, cur.tbl.ipkIndex); served {
				segFilterServed.Add(1)
				m.nRead += min(guardReads(cur, false, -1), m.prologueReadBound(cur, insns, pc+1))
				m.segRows, m.segRow = rows, 0
				pc = op.P3
				continue
			}
			segFilterDeclined.Add(1)

		case OpSegProgram:
			pplan, okPlan := op.P4.(*segProgPlan)
			series := okPlan && pplan.src != nil && pplan.src.series != nil
			if !okPlan || (m.pager == nil && !series) {
				return nil, fmt.Errorf("vdbe: OpSegProgram without a plan")
			}
			cur := m.cursors[op.P2]
			if cur == nil || (!series && (cur.tbl == nil || cur.pager == nil)) {
				return nil, fmt.Errorf("vdbe: OpSegProgram on a closed cursor")
			}
			if !series && !m.segVirtualCellsHold(insns, &virtMemo) {
				segFilterDeclined.Add(1)
				break
			}
			var vs []Value
			var served bool
			var err error
			if series {
				vs, served, err = m.segRunSeries(pplan)
			} else if vs, served, err = m.segDistinctWalk(cur, pplan, insns, pc); !served && err == nil {
				// The rows a seek of the PRIMARY KEY lists, where they are
				// few; the table's otherwise, or where the program cannot
				// read a list.
				pick := cur.pager.segPKPick(cur)
				if pick != nil && pick.o != nil {
					m.segPick = pick
					vs, served, err = m.segRunProgramAll(cur.pager, cur.tbl, pplan)
					if served {
						segPKPicksServed.Add(1)
					}
				}
				if !served && err == nil {
					m.segPick = pick.unlisted()
					vs, served, err = m.segRunProgramAll(cur.pager, cur.tbl, pplan)
				}
				m.segPick = nil
			}
			if err != nil {
				return nil, err
			}
			if served {
				segFilterServed.Add(1)
				if !series {
					m.nRead += min(guardReads(cur, false, -1), m.prologueReadBound(cur, insns, pc+1))
				}
				// P1 is the FIRST destination register; the statement's N
				// aggregates land in P1..P1+N-1, which is the range the
				// recogniser's own ResultRow reads (see segProgPeephole).
				for i, v := range vs {
					m.regs[op.P1+i] = v
				}
				pc = op.P3
				continue
			}
			segFilterDeclined.Add(1)

		case OpSegJoinAgg:
			jp, okPlan := op.P4.(*segJoinPlan)
			if !okPlan {
				return nil, fmt.Errorf("vdbe: OpSegJoinAgg without a plan")
			}
			if !m.segVirtualCellsHold(insns, &virtMemo) {
				segFilterDeclined.Add(1)
				break
			}
			m.segJoinProbes = 0
			served, jerr := m.segJoinAggregate(jp)
			if jerr != nil {
				return nil, jerr
			}
			if served {
				segFilterServed.Add(1)
				m.nRead += m.segJoinReads(jp) + m.segJoinProbes
				pc = op.P2
				continue
			}
			segFilterDeclined.Add(1)

		case OpSegJoinGroups:
			jp, okPlan := op.P4.(*segJoinPlan)
			if !okPlan {
				return nil, fmt.Errorf("vdbe: OpSegJoinGroups without a plan")
			}
			m.segJoin = nil
			if !m.segVirtualCellsHold(insns, &virtMemo) {
				segFilterDeclined.Add(1)
				break
			}
			m.segJoinProbes = 0
			if gs, served := m.segJoinGroupsOf(jp); served {
				m.nRead += m.segJoinReads(jp) + m.segJoinProbes
				m.segJoin = gs
				segJoinHits.Add(1)
				segFilterServed.Add(1)
				pc = op.P2
				continue
			}
			segFilterDeclined.Add(1)

		case OpSegJoinVolatile:
			call, okCall := op.P4.(*segJoinVolatileCall)
			if !okCall {
				return nil, fmt.Errorf("vdbe: OpSegJoinVolatile without its call")
			}
			if gs := m.segJoin; gs != nil && gs.plan == call.plan && gs.next > 0 {
				if v, kept := gs.w.called(call.pc, gs.groups[gs.next-1].first); kept {
					m.regs[call.fn.P3] = v
					break
				}
			}
			if ferr := m.opFunction(&call.fn); ferr != nil {
				return nil, ferr
			}

		case OpSegJoinHash:
			jp, okPlan := op.P4.(*segJoinPlan)
			if !okPlan {
				return nil, fmt.Errorf("vdbe: OpSegJoinHash without a plan")
			}
			if !m.segVirtualCellsHold(insns, &virtMemo) {
				segFilterDeclined.Add(1)
				break
			}
			m.segJoinProbes = 0
			served, jerr := m.segJoinHashAgg(jp)
			if jerr != nil {
				return nil, jerr
			}
			if served {
				segFilterServed.Add(1)
				m.nRead += m.segJoinReads(jp) + m.segJoinProbes
				pc = op.P2
				continue
			}
			segFilterDeclined.Add(1)

		case OpSegJoinTop:
			jp, okPlan := op.P4.(*segJoinPlan)
			if !okPlan {
				return nil, fmt.Errorf("vdbe: OpSegJoinTop without a plan")
			}
			m.segJoin = nil
			if !m.segVirtualCellsHold(insns, &virtMemo) {
				segFilterDeclined.Add(1)
				break
			}
			m.segJoinProbes = 0
			if gs, served := m.segJoinTopOf(jp); served {
				m.nRead += m.segJoinReads(jp) + m.segJoinProbes
				m.segJoin = gs
				segJoinHits.Add(1)
				segFilterServed.Add(1)
				pc = op.P2
				continue
			}
			segFilterDeclined.Add(1)

		case OpSegJoinNext:
			gs := m.segJoin
			if gs == nil || gs.plan != op.P4 || gs.next >= len(gs.groups) {
				pc = op.P2
				continue
			}
			gs.load(m, &gs.groups[gs.next])
			gs.next++

		case OpSegJoinRest:
			if gs := m.segJoin; gs != nil && gs.plan == op.P4 {
				if seq := m.recRegs[op.P1][op.P2]; seq.Typ == Int && seq.I >= 0 && seq.I < int64(len(gs.groups)) {
					if rerr := gs.rest(m, &gs.groups[seq.I]); rerr != nil {
						return nil, rerr
					}
				} else {
					return nil, fmt.Errorf("vdbe: OpSegJoinRest without its group")
				}
			}

		case OpSegHashAgg:
			if !m.segVirtualCellsHold(insns, &virtMemo) {
				segFilterDeclined.Add(1)
				break
			}
			if first, ok := op.P4.(*segAggFirst); ok {
				served, ferr := m.segAggFirstRow(insns, op, first)
				if ferr != nil {
					return nil, ferr
				}
				if served {
					pc = op.P2
					continue
				}
				break
			}
			gplan, okPlan := op.P4.(*segGroupPlan)
			if !okPlan || m.pager == nil {
				return nil, fmt.Errorf("vdbe: OpSegHashAgg without a plan")
			}
			cur := m.cursors[op.P1]
			if gplan.series {
				if cur != nil && m.segHashAggSeries(cur, gplan) {
					segFilterServed.Add(1)
					pc = op.P2
					continue
				}
				segFilterDeclined.Add(1)
				break
			}
			if cur == nil || cur.tbl == nil || cur.pager == nil {
				return nil, fmt.Errorf("vdbe: OpSegHashAgg on a closed cursor")
			}
			// A seek that reads a sliver of the table answers sooner than a
			// walk of all of it: the loop below runs it.
			if cur.seekIsNarrow() {
				segGroupSeeksTaken.Add(1)
				break
			}
			if m.segHashAggTable(cur.pager, cur.tbl, gplan) {
				segFilterServed.Add(1)
				if !gplan.agg.cStreams {
					m.nRead += min(guardReads(cur, false, -1), m.prologueReadBound(cur, insns, pc+1))
				}
				pc = op.P2
				continue
			}
			segFilterDeclined.Add(1)

		case OpSegEmitRow:
			if m.segRow >= len(m.segRows) {
				pc = op.P2
				continue
			}
			row := m.segRows[m.segRow]
			m.segRow++
			for i := 0; i < op.P3 && i < len(row); i++ {
				// These rows stand in for a sorter's (OpSegOrderLimit), so
				// they read back as a record would (recordValue).
				if op.P5&p5KeepReal != 0 && row[i].intReal {
					m.regs[op.P1+i] = row[i]
					continue
				}
				m.regs[op.P1+i] = recordValue(row[i])
			}

		case OpAggStep:
			plan := op.P4.(*aggPlan)
			if plan.slot != 0 {
				m.aggSlotSwap(plan.slot)
				serr := m.execAggStep(op, plan)
				m.aggSlotSwap(plan.slot)
				if serr != nil {
					return nil, serr
				}
				break
			}
			if serr := m.execAggStep(op, plan); serr != nil {
				return nil, serr
			}

		case OpGroupSame:
			// P4 carries the GROUP BY keys' collating sequences when at least
			// one is non-BINARY (planGroupByStmt's groupColls); nil is every
			// key BINARY, which keysEqualGrouping answers with keysEqual
			// itself, byte for byte as this opcode always has.
			colls, _ := op.P4.([]string)
			if keysEqualGrouping(m.recRegs[op.P1], m.recRegs[op.P3], colls, m.encoding()) {
				// The anchor certificate's key half: a group whose rows spell
				// an equal key differently reports the first row's spelling,
				// so it must not depend on which row came first.
				if a := m.aggAccs; a != nil && a.check != nil && a.check.key && !a.anchorRisk &&
					!anchorKeysIdentical(m.recRegs[op.P1], m.recRegs[op.P3]) {
					a.anchorRisk = true
				}
				pc = op.P2
				continue
			}

		case OpRecCopy:
			src := m.recRegs[op.P1]
			dst := make([]Value, len(src))
			for i := range src {
				dst[i] = copyValue(src[i])
			}
			m.recRegs[op.P2] = dst

		case OpGroupBatchAppend:
			m.groupBatch = append(m.groupBatch, m.recRegs[op.P1])

		case OpGroupBatchFinal:
			extra := m.groupBatchFinal(op.P4.(*groupBatchPlan))
			rows = append(rows, extra...)
			if m.yield && len(rows) > 0 {
				m.resumePC = pc + 1
				return rows, nil
			}

		case OpHashAggStep:
			if herr := m.hashAggStep(op.P4.(*aggPlan), m.recRegs[op.P1], op.P2); herr != nil {
				return nil, herr
			}

		case OpHashAggSort:
			desc, _ := op.P4.([]bool)
			if !m.hashAggSort(desc, op.P3 == 1) {
				pc = op.P2
				continue
			}

		case OpHashAggData:
			m.recRegs[op.P2] = m.hashAggData()

		case OpHashAggDrain:
			d := op.P4.(*hashAggDrain)
			var yield, exhausted bool
			rows, yield, exhausted = m.hashAggDrainFast(d, rows)
			if yield {
				m.resumePC = d.next
				return rows, nil
			}
			if exhausted {
				pc = op.P3
				continue
			}
			m.recRegs[op.P2] = m.hashAggData()

		case OpHashAggClear:
			m.hashAggClear(op)

		case OpGroupCap:
			if m.groupCapPast(op) {
				pc = op.P2
				continue
			}

		case OpGroupBound:
			if m.groupsBatch(op) {
				pc = op.P2
				continue
			}

		case OpHashAggNext:
			if m.hashAggNext() {
				pc = op.P2
				continue
			}

		case OpAggResult:
			info := op.P4.(*aggResultInfo)
			var groupKey []Value
			if op.P3 >= 0 {
				groupKey = m.recRegs[op.P3]
			}
			m.aggSlotSwap(info.plan.slot)
			v, rerr := m.aggResult(info, groupKey)
			m.aggSlotSwap(info.plan.slot)
			if rerr != nil {
				return nil, rerr
			}
			m.regs[op.P1] = v

		case OpSubquery:
			sub := op.P4.(*Program)
			var rows [][]Value
			var serr error
			if op.P5&p5SubKeep != 0 {
				rows, serr = m.keptSubquery(op.P2, sub)
			} else {
				rows, serr = m.runSub(op.P5&p5Correlated != 0, op.P2, sub)
			}
			if serr != nil {
				return nil, serr
			}
			if op.P3 < 0 {
				// Every row's one value, packed (compileSubqueryRows).
				vals := make([]Value, len(rows))
				for i, r := range rows {
					vals[i] = r[0]
				}
				m.regs[op.P1] = Value{Typ: Blob, S: encodeRecord(vals)}
				break
			}
			if firstRowUnproven(sub, rows) {
				return nil, fmt.Errorf("%w: a scalar subquery's first row, over rows whose arrival order is not provably C SQLite's (see anchorPlanOrderProvable)", errVDBEUnsupported)
			}
			// P3 is the destination WIDTH: 0/1 for the ordinary scalar form,
			// >1 for a ROW-VALUE subquery operand (emitRowSubqueryProbe), which
			// lands the first row's whole tuple in a consecutive block. No rows
			// leaves every destination NULL either way.
			width := op.P3
			if width < 1 {
				width = 1
			}
			for i := 0; i < width; i++ {
				if len(rows) == 0 || i >= len(rows[0]) {
					m.regs[op.P1+i] = Value{Typ: Null}
					continue
				}
				m.regs[op.P1+i] = rows[0][i]
			}

		case OpExists:
			var rows [][]Value
			var serr error
			if sub := op.P4.(*Program); op.P5&p5Correlated != 0 && sub.Compound == nil && sub.NSorters == 0 {
				// Correlated, so run once per outer row: stop at the first row.
				// No sorter, so stopping early leaves no spilled sort behind.
				rows, serr = sub.execWithParentFirst(m)
			} else {
				rows, serr = m.runSub(op.P5&p5Correlated != 0, op.P2, sub)
			}
			if serr != nil {
				return nil, serr
			}
			exists := len(rows) > 0
			if op.P3 != 0 {
				exists = !exists
			}
			m.regs[op.P1] = boolValue(exists)

		case OpInSub:
			plan := op.P4.(*inSubPlan)
			rows, serr := m.runSub(plan.correlated, op.P3, plan.prog)
			if serr != nil {
				return nil, serr
			}
			xs := m.regs[op.P1 : op.P1+len(plan.affs)]
			if plan.shared && inSubConverts(xs[0], plan) {
				if plan.conv == nil || m.aggConv == nil {
					return nil, fmt.Errorf("%w: an IN converts a group's value that C SQLite shares with the rest of the aggregate's result", errVDBEUnsupported)
				}
				m.convertGroupValue(plan, xs[0])
			}
			if set := m.inSetFor(plan, op.P3, rows); set != nil {
				m.regs[op.P2] = set.membership(xs[0], plan.not)
			} else {
				m.regs[op.P2] = inSubMembership(xs, rows, plan.affs, plan.colls, plan.not, m.encoding())
			}

		case OpRowSub:
			plan := op.P4.(*rowSubPlan)
			rows, serr := m.runSub(plan.correlated, op.P3, plan.prog)
			if serr != nil {
				return nil, serr
			}
			m.regs[op.P2] = rowSubCompare(m.regs[op.P1:op.P1+len(plan.affs)], rows, plan, m.encoding())

		case OpSubCacheReset:
			// vdbe.c:7581-7582's per-invocation OP_Once reset, for a RETURNING
			// block that runs more than once per statement. The bounds are the
			// compiler's own allocN-style range, but they are CHECKED rather
			// than trusted: a slot index off the end of subCache would panic,
			// and AGENTS.md invariant 2 ranks a panic as the hardest failure.
			// See OpSubCacheReset's doc comment (vdbe_op.go).
			if op.P1 < 0 || op.P2 < 0 || op.P1+op.P2 > len(m.subCache) {
				return nil, fmt.Errorf("vdbe: OpSubCacheReset range [%d,%d) is outside the %d cache slots", op.P1, op.P1+op.P2, len(m.subCache))
			}
			clear(m.subCache[op.P1 : op.P1+op.P2])
			// P4, when present, is an explicit slot LIST -- the MIXED-lifetime
			// RETURNING block, whose per-row subqueries are not a contiguous
			// range because the slot allocator hands them out in the order the
			// expression list compiles, interleaved with the run-once ones. Same
			// bounds check, same reason (AGENTS.md invariant 2).
			if slots, ok := op.P4.([]int); ok {
				for _, sl := range slots {
					if sl < 0 || sl >= len(m.subCache) {
						return nil, fmt.Errorf("vdbe: OpSubCacheReset slot %d is outside the %d cache slots", sl, len(m.subCache))
					}
					m.subCache[sl] = subCacheEntry{}
				}
			}

		case OpOpenWrite:
			// See table_load.go's package doc comment: this is the single
			// choke point every VDBE-compiled table SCAN (a SELECT, a
			// subquery, a trigger body's own reads, an UPDATE/DELETE's
			// compiled WHERE scan) funnels through -- openRowStoreCursor's
			// first OpRewind lazily materializes tbl.rows into the cursor's
			// own rowids/rows slices (materializeRowStore, vdbe_cursor.go),
			// which needs tbl.rows to actually be loaded first.
			owTbl := op.P4.(*tableMeta)
			if err := m.wctx.db.ensureTableLoaded(owTbl); err != nil {
				return nil, err
			}
			m.openRowStoreCursorInto(op.P1, owTbl)

		case OpHaltError:
			return nil, conflictHalt{action: conflictAction(op.P1), err: errors.New(op.P4.(string))}

		case OpHaltIfNull:
			if m.regs[op.P3].Typ == Null {
				return nil, conflictHalt{action: conflictAction(op.P1), err: errors.New(op.P4.(string))}
			}

		case OpMustBeInt:
			// SQLite's OP_MustBeInt: coerce r[P1] to an INTEGER where that is
			// lossless (INTEGER affinity handles a numeric TEXT; an integral
			// REAL converts), else jump to P2 -- or, with P2 == 0, halt with
			// "datatype mismatch" exactly as C SQLite does for a rowid that
			// cannot be an integer.
			if m.regs[op.P1].Typ == Int {
				// Already an INTEGER: nothing to coerce.
			} else if v := applyAffinityToValue(m.regs[op.P1], affInteger); v.Typ == Int {
				m.regs[op.P1] = v
			} else if v.Typ == Float && v.F == float64(int64(v.F)) && v.F != -9223372036854775808.0 { // sqlite3VdbeIntegerAffinity: ix>SMALLEST_INT64
				m.regs[op.P1] = Value{Typ: Int, I: int64(v.F)}
			} else if op.P2 != 0 {
				pc = op.P2
				continue
			} else {
				return nil, conflictHalt{action: conflictAction(op.P3), err: errors.New("engine: datatype mismatch")}
			}

		case OpNewRowid:
			tbl := op.P4.(*tableMeta)
			var rid uint64
			var rerr error
			// Rows a bulk load holds (insert_bulk_direct.go) are not in the
			// row store every rowid rule below reads. A plain table's next
			// rowid only has to clear the last one the load took; anything
			// else -- AUTOINCREMENT, a replication rowid range, a load already
			// at the largest rowid, whose next one C picks at random among
			// the unused -- gets them back in the row store first.
			bl := tbl.bulk
			if bl != nil && bl.any && (tbl.autoIncrement || m.wctx.db.rowidLo < m.wctx.db.rowidHi || int64(bl.last) == math.MaxInt64) {
				if derr := m.bulkDrain(bl, tbl); derr != nil {
					return nil, derr
				}
				bl = nil
			}
			switch db := m.wctx.db; {
			case tbl.autoIncrement:
				rid, rerr = m.wctx.aincNewRowid(tbl)
			default:
				rid, rerr = db.autoRowid(tbl)
			}
			if rerr != nil {
				return nil, rerr
			}
			if bl != nil && bl.any && !rowidLess(bl.last, rid) {
				rid = bl.last + 1
			}
			m.regs[op.P2] = Value{Typ: Int, I: int64(rid)}

		case OpMemMax:
			if werr := m.wctx.aincStep(op.P4.(*tableMeta), m.regs[op.P1]); werr != nil {
				return nil, werr
			}

		case OpFireTriggers:
			target, werr := m.opFireTriggers(op)
			if werr != nil {
				return nil, werr
			}
			if target >= 0 {
				pc = target
				continue
			}

		case OpTriggerBodyRouted:
			if werr := m.opTriggerBodyRouted(op); werr != nil {
				return nil, werr
			}

		case OpUpsertFind:
			target, werr := m.opUpsertFind(op)
			if werr != nil {
				return nil, werr
			}
			if target >= 0 {
				pc = target
				continue
			}

		case OpUpsertStore:
			if werr := m.opUpsertStore(op); werr != nil {
				return nil, werr
			}
			if werr := m.fkDrain(); werr != nil {
				return nil, werr
			}

		case OpUpsertReload:
			m.opUpsertReload(op)

		case OpInsert:
			target, werr := m.opInsert(op)
			if werr != nil {
				return nil, werr
			}
			if werr := m.fkDrain(); werr != nil {
				return nil, werr
			}
			if target >= 0 {
				pc = target
				continue
			}

		case OpNotExists:
			// A SEEK, not a presence test. The cursor iterates a SNAPSHOT of
			// the row store (openRowStoreCursor), so it still yields a row a
			// trigger body removed underneath it AND it still yields the
			// CONTENT that row had before a trigger body rewrote it.
			// reseekRowStore answers both halves the way vdbe.c:5536/5540 does
			// -- see its doc comment, and OpNotExists' for delete.c's own
			// guard and for why the jump skips the whole row.
			if cur := m.cursors[op.P1]; cur != nil {
				if tbl, ok := op.P4.(*tableMeta); ok {
					if op.P5 != 0 {
						// P3 is the key register, as OP_NotExists takes it
						// (vdbe.c:5521/5524). The key-less form below is the case
						// where the cursor is already on the row; here it has no
						// position, because the loop is driven by the UPDATE ... FROM
						// ephemeral table (update.c:861-864). The key was loaded by
						// OpRowid from that table, so it is always an Integer.
						cur.rowid = uint64(m.regs[op.P3].I)
						cur.rowidNull = false
					}
					// A WITHOUT ROWID target is re-seeked by its PRIMARY KEY
					// record, update.c's other pass-two arm (OP_RowData +
					// OP_NotFound at :868-869, vs OP_Rowid + OP_NotExists at
					// :875-877); see reseekRowStoreByPK. Not for the
					// key-register form: that loop's keys are internal ids
					// (collapseUpfromRows), just written into the cursor above.
					//
					// m.wctx is set for every program emitting this opcode, but
					// is checked rather than trusted -- a nil dereference would
					// be a panic, and the internal-id seek is correct for every
					// shape but a keyless identity move.
					found := false
					if op.P5 == 0 && tbl.withoutRowid && m.wctx != nil {
						found = cur.reseekRowStoreByPK(m.wctx.db, tbl)
					} else {
						found = cur.reseekRowStore(tbl)
					}
					if !found {
						pc = op.P2
						continue
					}
				}
			}

		case OpDelete:
			if werr := m.opDelete(op); werr != nil {
				return nil, werr
			}
			if werr := m.fkDrain(); werr != nil {
				return nil, werr
			}

		case OpClearTable:
			tbl := op.P4.(*tableMeta)
			if perr := m.wctx.pinViolation(tbl); perr != nil { // see writeCtx.pinnedTable
				return nil, perr
			}
			n := tbl.rows.clear()
			m.wctx.rowsAffected += int(n)
			m.nWritten += int64(n)

		case OpGenErrCheck:
			if m.regs[op.P1].Typ == valueGenErr {
				return nil, genErrOf(m.regs[op.P1])
			}

		case OpSkipIfRowGone:
			tbl := op.P4.(*tableMeta)
			if _, ok := tbl.rows.get(uint64(m.regs[op.P1].I)); !ok {
				pc = op.P2
				continue
			}

		case OpUpdateRow:
			target, werr := m.opUpdateRow(op)
			if werr != nil {
				return nil, werr
			}
			if werr := m.fkDrain(); werr != nil {
				return nil, werr
			}
			if target >= 0 {
				pc = target
				continue
			}

		case OpVWriteRow:
			m.opVWriteRow(op)

		case OpVWrite:
			if werr := m.opVWrite(op); werr != nil {
				return nil, werr
			}

		case OpVInsertRow:
			m.opVInsertRow(op)

		case OpVInsert:
			if werr := m.opVInsert(op); werr != nil {
				return nil, werr
			}

		case OpSchemaWritePre:
			if werr := m.opSchemaWritePre(op); werr != nil {
				return nil, werr
			}

		case OpSchemaWriteRow:
			m.opSchemaWriteRow(op)

		case OpSchemaWrite:
			if werr := m.opSchemaWrite(op); werr != nil {
				return nil, werr
			}

		case OpDdl:
			if werr := m.opDdl(op); werr != nil {
				return nil, werr
			}

		case OpTxn:
			if werr := m.opTxn(op); werr != nil {
				return nil, werr
			}

		default:
			return nil, fmt.Errorf("engine: vdbe: unknown opcode %d", op.Op)
		}
		pc++
	}
	if m.intr != nil && m.intr.Load() {
		return nil, ErrInterrupted
	}
	m.done = true
	return rows, nil
}

// jumpIf implements OpIf (wantTrue) / OpIfNot (!wantTrue): it reports whether
// the branch is taken. A NULL register takes the branch iff jumpIfNull!=0,
// exactly like SQLite's OP_If/OP_IfNot P3 semantics; otherwise the branch is
// taken when the register's truthiness (isTruthy, the same test WHERE uses)
// equals wantTrue.
func (m *vdbe) jumpIf(reg, jumpIfNull int, wantTrue bool) bool {
	v := m.regs[reg]
	if v.Typ == Null {
		return jumpIfNull != 0
	}
	return isTruthy(v) == wantTrue
}

// compareAffinity is applyAffinityToValue for a comparison's operand. The
// last few numbers given TEXT affinity are kept with their text: a constant
// compared with every row of a TEXT column, or the bounds of a few BETWEENs,
// is rendered once, as C's register keeps the string it was given.
func (m *vdbe) compareAffinity(v Value, aff affinity) Value {
	if aff != affText || v.Typ != Int && v.Typ != Float {
		return applyAffinityToValue(v, aff)
	}
	bits := uint64(v.I)
	if v.Typ == Float {
		bits = math.Float64bits(v.F)
	}
	cs := m.coldState()
	for i := range cs.cmpText {
		if c := &cs.cmpText[i]; c.ok && c.typ == v.Typ && c.bits == bits {
			return c.text
		}
	}
	t := applyAffinityToValue(v, aff)
	cs.cmpText[cs.cmpTextNext%uint8(len(cs.cmpText))] = cmpTextMemo{typ: v.Typ, bits: bits, text: t, ok: true}
	cs.cmpTextNext++
	return t
}

// vdbeCold is the machine's state that few programs touch. It is kept out of
// vdbe because putMachine zeroes that struct after every statement, at a cost
// that grows with its size, and a prepared INSERT run once per row of a load
// paid for these bytes on every row.
type vdbeCold struct {
	// cmpText is compareAffinity's last numbers and their text, cmpTextNext
	// the entry the next replaces.
	cmpText     [8]cmpTextMemo
	cmpTextNext uint8
	// jargs is the argument block of every entry into native code: only its
	// live fields are set per entry, because zeroing a fresh one -- most of it
	// the segment JIT's -- was a measurable share of a short entry.
	jargs jit.ProgArgs
	// anchorPad is an anchor row widened to the plan's width (aggPlan.rowWidth).
	anchorPad []Value
	// anchorRowBuf is an anchor kept as its read columns, placed back at them
	// (aggAccumulators.anchorRow).
	anchorRowBuf anchorRowBuf
}

// coldState is the machine's vdbeCold, made on first use, and marks it for
// the scrub.
func (m *vdbe) coldState() *vdbeCold {
	if m.cold == nil {
		m.cold = &vdbeCold{}
	}
	m.coldUsed = true
	return m.cold
}

type cmpTextMemo struct {
	typ  ValueType
	bits uint64
	text Value
	ok   bool
}

// compareOp implements the six comparison opcodes, OP_Eq..OP_Ge at the value
// level: P5's affinity nibble is applied to local copies of both operands
// (never the registers), then compared under P4's collation. With p5NullEq
// (IS / IS NOT) NULLs compare equal and the result is definite; otherwise a
// NULL operand yields NULL in store mode, or jumps iff p5JumpIfNull. jump is
// false in store mode (the result went to r[P2]).
func (m *vdbe) compareOp(op *Instruction) (jump bool, target int) {
	l := m.regs[op.P3] // left operand
	r := m.regs[op.P1] // right operand
	nullEq := op.P5&p5NullEq != 0

	// "Common case of comparison of two integers", vdbe.c:2288-2314. C tests
	// `(flags1 & flags3 & MEM_Int)!=0` first -- before NULL handling (:2315),
	// the affinity block (:2346) and collation (:2383) -- and answers from the
	// two i64s. The order matters: with TEXT affinity, two integers would
	// otherwise be stringified and "10 < 9" become true. C's own TEXT branch is
	// guarded by `((flags1|flags3) & MEM_Str)!=0` (:2360) for the same reason.
	// p5 is irrelevant here: neither operand is NULL, and collation applies
	// only to TEXT.
	if l.Typ == Int && r.Typ == Int {
		res := 0
		switch {
		case l.I > r.I:
			res = 1
		case l.I < r.I:
			res = -1
		}
		return m.deliverCompare(op, compareResult(op.Op, res))
	}

	if l.Typ == Null || r.Typ == Null {
		if !nullEq {
			// Genuine NULL comparison: result is NULL.
			if op.P5&p5StoreP2 != 0 {
				m.regs[op.P2] = Value{Typ: Null}
				return false, 0
			}
			if op.P5&p5JumpIfNull != 0 {
				return true, op.P2
			}
			return false, 0
		}
		// p5NullEq: NULLs compare equal, one-NULL compares unequal.
		bothNull := l.Typ == Null && r.Typ == Null
		res := compareResult(op.Op, bothNullOrder(bothNull))
		return m.deliverCompare(op, res)
	}

	if aff := affinity(op.P5 & p5AffMask); aff != affNone {
		// Skipped outright when the coercion is provably the identity: this is
		// the innermost step of every filtered scan, and the call costs a
		// 48-byte Value copy in and another out even for the overwhelmingly
		// common integer-column-vs-integer-key comparison it leaves untouched.
		if !affinityIsIdentity(l.Typ, aff) {
			l = m.compareAffinity(l, aff)
		}
		if !affinityIsIdentity(r.Typ, aff) {
			r = m.compareAffinity(r, aff)
		}
	}
	// P4 carries the collating sequence (compCollation). It only matters for a
	// TEXT/TEXT pair; numeric and BLOB comparisons ignore it. Absent means
	// BINARY.
	coll, _ := op.P4.(string)
	if coll == "" {
		coll = "BINARY"
	}
	res := compareResult(op.Op, compareValuesCollatedEnc(l, r, coll, m.encoding()))
	return m.deliverCompare(op, res)
}

// deliverCompare writes a definite boolean comparison outcome either into
// r[P2] (store mode) or as a jump decision (jump mode).
func (m *vdbe) deliverCompare(op *Instruction, res bool) (jump bool, target int) {
	if op.P5&p5StoreP2 != 0 {
		m.regs[op.P2] = boolValue(res)
		return false, 0
	}
	if res {
		return true, op.P2
	}
	return false, 0
}

// bothNullOrder maps the p5NullEq "both NULL?" question onto a compareValues-
// style ordering result (0 == equal) so compareResult can decide each operator.
func bothNullOrder(bothNull bool) int {
	if bothNull {
		return 0 // equal
	}
	return 1 // unequal (order sign is irrelevant for =/<> under NULLEQ)
}

// compareResult turns a compareValues sign (-1/0/1) into the boolean outcome
// of one comparison opcode.
func compareResult(opc OpCode, c int) bool {
	switch opc {
	case OpEq:
		return c == 0
	case OpNe:
		return c != 0
	case OpLt:
		return c < 0
	case OpLe:
		return c <= 0
	case OpGt:
		return c > 0
	case OpGe:
		return c >= 0
	}
	return false
}

// arithOpName maps an arithmetic opcode back to the operator string evalArith
// expects, so the VM reuses this package's shared arithmetic verbatim.
func arithOpName(opc OpCode) string {
	switch opc {
	case OpAdd:
		return "+"
	case OpSubtract:
		return "-"
	case OpMultiply:
		return "*"
	case OpDivide:
		return "/"
	case OpRemainder:
		return "%"
	}
	return ""
}

// paramAt resolves a 1-based bound-parameter index against params, returning
// NULL for an out-of-range reference (an unbound host parameter is NULL).
func paramAt(params []Value, idx int) Value {
	if idx < 1 || idx > len(params) {
		return Value{Typ: Null}
	}
	return params[idx-1]
}

// copyValue makes a deep copy of v (its byte slice included), for OpCopy.
// fkDrain applies the foreign key work of the row the write opcode just stored,
// before anything after it in the program -- its AFTER triggers included. See
// DB.fkDrain.
func (m *vdbe) fkDrain() error {
	if m.wctx == nil || m.wctx.db == nil || m.wctx.db.fkStmt == nil {
		return nil
	}
	return m.wctx.db.fkDrain(m.wctx.db.fkStmt)
}

// isOwnedParam reports whether v's bytes are exactly one bound parameter's,
// which an ExecArgsOwned caller handed over: a record may keep them as they
// are instead of copying, as the driver's arguments are copies made for the
// call that nothing reads or writes again. Anything else -- a value computed,
// a slice of a parameter -- is copied as before.
func (m *vdbe) isOwnedParam(v Value) bool {
	if len(v.S) == 0 {
		return false
	}
	for i := range m.params {
		if p := m.params[i].S; len(p) == len(v.S) && &p[0] == &v.S[0] {
			return true
		}
	}
	return false
}

// recordOf is v as OpMakeRecord stores it: borrowed (recBorrow) as it is, a
// parameter the caller handed over (ExecArgsOwned) as it is, anything else
// deep-copied so it survives the register.
func (m *vdbe) recordOf(v Value, borrowed, owned bool) Value {
	switch {
	case borrowed:
		return recordValue(v)
	case owned && m.isOwnedParam(v):
		return v
	}
	return recordValue(m.recCopy(v))
}

// recCopy is copyValue for a record's value: bytes up to recBytesMax are
// carved from a chunk the records share, as recAlloc carves their Values,
// capped so that an append cannot spill into the next value's.
func (m *vdbe) recCopy(v Value) Value {
	n := len(v.S)
	if n == 0 || n > recBytesMax {
		return copyValue(v)
	}
	if m.inRecBytes(v.S) {
		// Carved here already (concat), and nothing writes there again.
		return v
	}
	m.recBytesRoom(n)
	s := m.recBytes[:n:n]
	m.recBytes = m.recBytes[n:]
	copy(s, v.S)
	v.S = s
	return v
}

// recBytesRoom makes room for n bytes in recCopy's chunk.
func (m *vdbe) recBytesRoom(n int) {
	if len(m.recBytes) < n {
		m.recBytesSize = min(max(2*m.recBytesSize, 64, n), recBytesChunk)
		m.recBytes = make([]byte, m.recBytesSize)
		m.recBytesAll = m.recBytes
	}
}

// inRecBytes reports whether b lies in the chunk recCopy carves from now.
func (m *vdbe) inRecBytes(b []byte) bool {
	if len(m.recBytesAll) == 0 {
		return false
	}
	at := uintptr(unsafe.Pointer(unsafe.SliceData(b)))
	start := uintptr(unsafe.Pointer(unsafe.SliceData(m.recBytesAll)))
	return at >= start && at+uintptr(len(b)) <= start+uintptr(len(m.recBytesAll))
}

// concat is OpConcat's concatValuesEnc, a short result's bytes carved from
// recCopy's chunk.
func (m *vdbe) concat(l, r Value) Value {
	enc := m.encoding()
	if l.Typ == Null || r.Typ == Null || isUTF16(enc) {
		return concatValuesEnc(l, r, enc)
	}
	n := concatTextLen(l) + concatTextLen(r)
	if n == 0 || n > recBytesMax {
		return concatValues(l, r)
	}
	m.recBytesRoom(n)
	out := appendValueText(appendValueText(m.recBytes[:0:n], l), r)
	if len(out) <= n {
		m.recBytes = m.recBytes[len(out):]
		out = out[:len(out):len(out)]
	}
	return Value{Typ: Text, S: out}
}

// recBytesChunk is the largest chunk recCopy carves, and recBytesMax the
// longest value it carves from one.
const (
	recBytesChunk = 16 << 10
	recBytesMax   = 1 << 10
)

// recordRow fills rec with row as an OpMakeRecord stores it, every value a
// copy of its own. rec's buffers are reused where they fit: it is nil-valued
// or a row this function filled, which nothing else reads until the scan
// ends.
func recordRow(rec, row []Value, keepReal bool) {
	for i := range row {
		if v := &row[i]; v.S == nil && (keepReal || !v.intReal) {
			rec[i] = *v
			continue
		}
		v := row[i]
		if !keepReal || !v.intReal {
			v = recordValue(v)
		}
		if v.S != nil {
			buf := rec[i].S
			if buf == nil || cap(buf) < len(v.S) {
				buf = make([]byte, len(v.S))
			}
			buf = buf[:len(v.S)]
			copy(buf, v.S)
			v.S = buf
		}
		rec[i] = v
	}
}

// recBorrow is an OpMakeRecord's P4 when the OpUpdateRow right after it
// replaces some of the record's values: true at each column the record takes
// from its register as is, without the deep copy, since opUpdateRow overwrites
// it from the stored row or copies it itself (the columns the UPDATE does not
// assign).
type recBorrow []bool

// recView is an OpMakeRecord's P4 when the record is the register range
// itself rather than a copy: a streamed GROUP BY row (compileScanGroupBy),
// which the drain subroutine reads before the scan loads the next row into
// those registers, and which nothing keeps past that. Anything that could
// keep the record -- a sorter, a bare column's anchor row -- takes a copy.
type recView struct{}

// recResult is an OpResultRow's P4 where its registers were read from the
// record in rec, a sorter's row that nothing reads once drained: the row is
// that record itself rather than a copy of it.
type recResult struct{ rec int }

// ownsRecord reports whether rec is a sorter's own record rather than the
// buffer OpSorterData expands one into (recUnpack), which the next row reuses.
func (m *vdbe) ownsRecord(rec []Value) bool {
	return len(rec) > 0 && unsafe.SliceData(rec) != unsafe.SliceData(m.unpackBuf)
}

// regsHoldRecord reports whether regs are the leading values of rec as they
// are, so that handing rec out answers what a copy of regs would. A register
// changed since it was read from rec fails it.
func regsHoldRecord(regs, rec []Value) bool {
	if len(rec) < len(regs) {
		return false
	}
	for i, v := range regs {
		r := rec[i]
		if v.Typ != r.Typ || v.Subtype != r.Subtype || v.intReal != r.intReal || v.I != r.I ||
			math.Float64bits(v.F) != math.Float64bits(r.F) || len(v.S) != len(r.S) || cap(v.S) != cap(r.S) ||
			unsafe.SliceData(v.S) != unsafe.SliceData(r.S) {
			return false
		}
	}
	return true
}

// recUnpack is an OpSorterData's P4 when the sorted record carries only some
// of a GROUP BY's [cols..] block, packed: at[i] is the column the record's
// i-th value belongs at. The rest of the record ([rowids.., seq, groupVals..])
// follows them. expand lays the row out in full, the columns no one reads
// NULL, in a buffer the machine reuses: like a streamed row's (recView), the
// drain reads it before the next and keeps nothing of it but copies.
type recUnpack struct {
	at    []int
	nCols int
}

func (u *recUnpack) expand(row []Value, buf *[]Value) []Value {
	n := u.nCols + len(row) - len(u.at)
	out := growValues(buf, n)
	for i, k := range u.at {
		out[k] = row[i]
	}
	copy(out[u.nCols:], row[len(u.at):])
	return out
}

func copyValue(v Value) Value {
	if v.S != nil {
		s := make([]byte, len(v.S))
		copy(s, v.S)
		v.S = s
	}
	return v
}

// recAlloc returns n Values for one OpMakeRecord result, carved from a
// bump-allocated arena.
//
// Records cannot be reused across rows: sorters, OpWindowAppend and storeRow
// retain them. But successive records can take disjoint slices of one chunk,
// with the same lifetime, for one allocation per chunk instead of per row. The
// three-index slice caps each record so an append cannot spill into the next.
//
// The chunk grows by doubling from the first record's width, because a
// single-row INSERT makes one small record (a fixed 256-Value chunk wasted
// most of it) while a scan makes hundreds of thousands (per-record allocation
// is far worse). Doubling reaches recChunkValues after a few small chunks.
func (m *vdbe) recAlloc(n int) []Value {
	const recChunkValues = 256
	if len(m.recChunk) < n {
		size := 2 * m.recChunkSize
		if size > recChunkValues {
			size = recChunkValues
		}
		if size < n {
			size = n // the first chunk, and any record wider than the cap
		}
		m.recChunkSize = size
		m.recChunk = make([]Value, size)
	}
	out := m.recChunk[:n:n]
	m.recChunk = m.recChunk[n:]
	return out
}

// rowArena is the memory a result row is carved from: a batch's own
// (batchReuse), or the record arena.
func (m *vdbe) rowArena() *[]Value {
	if m.batchReuse && m.yieldBatch > 0 {
		return &m.batchChunk
	}
	return &m.recChunk
}

// rowAlloc is recAlloc for a result row, from rowArena. A batch that outgrows
// its memory moves to more, leaving the rows already carved where they are.
func (m *vdbe) rowAlloc(n int) []Value {
	a := m.rowArena()
	if a == &m.recChunk {
		return m.recAlloc(n)
	}
	if len(*a) < n {
		m.batchMem = make([]Value, max(2*cap(m.batchMem), n*m.yieldBatch))
		*a = m.batchMem
	}
	out := (*a)[:n:n]
	*a = (*a)[n:]
	return out
}

// recGiveBack returns rec, the record recAlloc carved last, to the arena: for a
// caller that copied it and keeps no reference (a direct-path load's own
// cutter, insert_bulk_direct.go), so a load's every row reuses one record's
// memory instead of carving another. Anything but the last carve is left alone.
func (m *vdbe) recGiveBack(rec []Value) {
	n := len(rec)
	if n == 0 || cap(rec) != n || len(m.recChunk) == 0 {
		return
	}
	end := unsafe.Add(unsafe.Pointer(unsafe.SliceData(rec)), uintptr(n)*unsafe.Sizeof(Value{}))
	if end != unsafe.Pointer(unsafe.SliceData(m.recChunk)) {
		return
	}
	// recAlloc hands out zeroed Values, which recordRow relies on.
	clear(rec)
	m.recChunk = unsafe.Slice(unsafe.SliceData(rec), n+len(m.recChunk))
}

// reuseSubCache is a cleared sub-cache of n entries in s's storage when it is
// big enough: a pooled machine keeps its slice, and a recursive CTE runs its
// step program on one per row, so allocating it each time was one allocation
// per row of every recursive INSERT. Cleared, so no earlier run's cached rows
// are visible -- or kept alive.
func reuseSubCache(s []subCacheEntry, n int) []subCacheEntry {
	if n == 0 {
		return nil
	}
	if cap(s) < n {
		return make([]subCacheEntry, n)
	}
	s = s[:n]
	clear(s)
	return s
}

// execOpenRead is OpOpenRead, for the VDBE and for a cursor native code
// opened (vmJIT.syncIdxSeek).
func (m *vdbe) execOpenRead(op *Instruction, insns []Instruction) error {
	rp, perr := m.dbPager(op.P3)
	if perr != nil {
		return perr
	}
	cur := m.openCursorInto(op.P1, rp, op.P4.(*resolvedTable))
	cur.streamable = op.P5&1 != 0
	cur.streamIfOrdered = op.P5&4 != 0
	lists := m.cursorLists(insns, op.P1)
	cur.scanList = op.P5&5 == 0 && lists&listScan != 0
	cur.idxList = lists&listIdx != 0
	cur.pkList, cur.pkListOnce = cur.tbl.withoutRowid && lists&listPK != 0, lists&listScan != 0
	cur.walkList, cur.walk = cur.tbl.withoutRowid && lists&listWalk != 0, nil
	// A cursor native code seeks never rewinds here, but may step here. A
	// table's rows count (billedCursors).
	cur.billLeft = math.MaxInt64
	// A materialized scan leaves the columns nothing reads unread
	// (scanTableCols), which its reads fill in. A streamable cursor
	// materializes too where the segments cannot stream its rows: a write
	// session's own rows (ServesLiveRows), or a seek's.
	cur.scanMask = m.cursorMask(insns, op.P1).widenIfTotal(len(cur.tbl.cols))
	if cur.streamable && !cur.hasGeneratedCols() {
		// Only a streaming scan masks: a materialized cursor retains
		// every row, so a masked row would outlive its record, and it
		// decodes each row once anyway.
		//
		// A generated-column table is excluded for correctness: a
		// generated column is computed, not read. normalize() runs
		// computeGeneratedInto over the decoded row, so under a mask
		// "c AS (a+b)" would be computed from undecoded NULLs and
		// stored. expandStoredRow also inserts a slot per VIRTUAL
		// column, so record positions stop matching the mask.
		cur.colMask = cur.scanMask
	}
	m.cursors[op.P1] = cur
	return nil
}

// execSeekIndexHint is OpSeekIndexHint, for the VDBE and for a cursor native
// code seeked (vmJIT.syncIdxSeek).
func (m *vdbe) execSeekIndexHint(op *Instruction) error {
	// Coerce the key with the exact affinity the WHERE comparison
	// applies (P4.aff, pre-computed by detectIndexSeekKey), then
	// configure the cursor to seek the secondary index b-tree for
	// candidate rowids on its next OpRewind rather than full-scanning.
	// The keyed WHERE conjunct is re-evaluated on every fetched row, so
	// this only prunes the scan; see OpSeekIndexHint (vdbe_op.go) and
	// vdbeCursor.idxSeek* (vdbe_cursor.go).
	if cursorHasNoBtree(m.cursors[op.P1]) {
		return nil
	}
	cur := m.cursors[op.P1]
	switch h := op.P4.(type) {
	case *indexSeekHint:
		probe, set, rng, textKey := h.keyFrom(m.regs[op.P2:])
		if h.slot == 0 {
			cur.idxSeekConfigured, cur.idxSeekMore, cur.idxSeekNext, cur.idxSeekSet = false, cur.idxSeekMore[:0], 0, nil
			cur.idxSeekRange = nil
			cur.idxSeekOrder, cur.idxListOnce, cur.idxListReady = h.order, false, false
			cur.idxSeekRaiseFree = h.raiseFree
			cur.idxSeekDeclared = h.index != ""
		}
		// A slot out of step is dropped, as is the key of "x IS NULL" (no
		// posting list holds NULL) and a write's TEXT key in a UTF-16
		// database; the keys left each bound the rows, and with none the
		// scan decides.
		if h.slot == cur.idxSeekNext {
			cur.idxSeekNext++
			switch {
			case h.is && probe.Typ == Null:
			case cur.rowStore != nil && textKey && isUTF16(m.encoding()):
			case rng != nil && (cur.rowStore != nil || !rng.numeric()):
				// The store's own indexes answer equalities only, and only a
				// number bounds an INTEGER or REAL index.
			case !cur.idxSeekConfigured:
				cur.idxSeekConfigured = true
				cur.idxSeekProbe, cur.idxSeekColl, cur.idxSeekCol, cur.idxSeekSet = probe, h.coll, h.leadingCol, set
				cur.idxSeekRange, cur.idxSeekStrict = rng, h.aff == affNone
				// "x IS NOT NULL" over most of the rows is left to the scan
				// whatever order the rows come in; a narrower one waits for
				// the rewind, which knows.
				if rng != nil && h.order == nil && cur.notNullScanned(true) {
					cur.idxSeekConfigured, cur.idxSeekRange = false, nil
				}
			default:
				cur.idxSeekMore = append(cur.idxSeekMore, idxSeekKey{col: h.leadingCol, probe: probe, coll: h.coll, strict: h.aff == affNone, set: set, rng: rng})
			}
		}
	default:
		return fmt.Errorf("vdbe: OpSeekIndexHint without a plan")
	}
	cur.seekReseek = op.P3 == 1 // correlated join seek: re-seek per rewind
	return nil
}

// execAutoIndexOrder is OpAutoIndexOrder, for the VDBE and for a cursor
// native code seeked (vmJIT.syncIdxSeek).
func (m *vdbe) execAutoIndexOrder(op *Instruction) error {
	cur := m.cursors[op.P1]
	if cur != nil && cur.rowStore != nil {
		// A WRITE loop's cursor: the order is kept on it and applied at
		// every materialization (applyWriteOrder), never skipped -- a
		// per-row SET subquery was lowered on the promise of it.
		cur.writeOrder = op.P4.(*autoIndexKey)
		cur.applyWriteOrder()
		return nil
	}
	if cur == nil || cursorHasNoBtree(cur) && !subqueryRowsOnce(cur) || cur.streamable || cur.seekReseek {
		// Nothing to permute (no b-tree, or a lazy pull), or a correlated
		// seek that re-materializes a different row set per rewind. A
		// subquery's rows, built once, are permuted: C's automatic index on
		// one is keyed by every column and then the order they were made in.
		//
		// A non-correlated seek is permuted like any cursor: it
		// materializes once and its rows are a superset of the answer, so
		// sorting that superset and letting the loop filter keeps the same
		// relative order. Declining leaves the pre-port scan order, never a
		// different row set -- see OpAutoIndexOrder.
		return nil
	}
	// A range seek on the key's leading column walks the key's order between
	// its bounds, as C's index range does.
	rangeOnly := cur.idxSeekConfigured && cur.idxSeekRange != nil && len(cur.idxSeekMore) == 0 && cur.idxSeekSet == nil
	if cur.streamIfOrdered && !cur.materialized && !cur.hasGeneratedCols() &&
		!cur.seekConfigured && (!cur.idxSeekConfigured || rangeOnly) && !cur.seekSetConfigured {
		// Both read only key columns no row holds a NULL in.
		key := op.P4.(*autoIndexKey)
		if key.noNulls != nil {
			key = key.noNulls
		}
		// "x IS NOT NULL" over most of the rows is the walk of the key's
		// order, its NULLs tested away, where no row it skips could raise.
		var rng *idxSeekRange
		if rangeOnly && !cur.notNullScanned(true) {
			rng = cur.idxSeekRange
		} else if cur.pager.segRowsInKeyOrder(cur.tbl.root, key) {
			// The rows already run in the key's order: the outermost scan
			// streams them as it would with no key. (A seek's few rows are
			// sorted for less than asking.)
			cur.streamable, cur.colMask = true, cur.scanMask.widenIfTotal(len(cur.tbl.cols))
			return nil
		}
		// Or they are put in that order without being built: positioned
		// on the segment rows, sorted, every rewind after walking them.
		var src *segRowSource
		if rng == nil || len(key.cols) > 0 && key.cols[0] == cur.idxSeekCol {
			src = cur.pager.segKeyOrderList(cur, key, &cur.pointSrc, rng)
		}
		if src == nil && op.P2 != 0 {
			// No order can show and the stored one is gone: the rows are
			// read as the table holds them.
			cur.streamable, cur.colMask = true, cur.scanMask.widenIfTotal(len(cur.tbl.cols))
			return nil
		}
		if src != nil {
			cur.seekGen = seekGens.Add(1)
			cur.rowids, cur.rows = cur.rowids[:0], cur.rows[:0]
			cur.segSrc, cur.segCur, cur.segSrcCols = src, nil, src.cols
			cur.streamErrPending = nil
			cur.pos = -1
			cur.rowidNull = false
			cur.keyListReady = true
			return nil
		}
	}
	if op.P2 != 0 {
		return nil
	}
	if !cur.materialized && !cur.seekConfigured && !cur.seekSetConfigured {
		// C builds an automatic index under OP_Once where its loop begins, so
		// a loop never reached never builds it: the order waits for the
		// cursor's first rewind or seek (applyPendingOrder). A partial one,
		// on the rows a hint pins, waits too.
		cur.pendingOrder = op
		return nil
	}
	return m.orderCursor(cur, op.P4.(*autoIndexKey), false)
}

const (
	// listScan: nothing in the program seeks the cursor, orders its rows, or
	// marks them by position, so that its rows may be a segment list.
	listScan uint8 = 1 << iota
	// listIdx: nothing but its index seek seeks the cursor, orders its
	// rows, or marks them by position, so that the rows of a seek that runs
	// once may be a segment list, as a correlated seek's are.
	listIdx
	// listPK: nothing but an index seek seeks the cursor, and nothing orders
	// its rows or marks them by position, so that a WITHOUT ROWID table's
	// may be a segment list in PRIMARY KEY order. A bound on the rows it
	// counts as read leaves it one.
	listPK
	// listWalk: nothing but an index seek seeks the cursor, nothing marks
	// its rows by position, and nothing but OpAutoIndexOrder orders them, so
	// that a WITHOUT ROWID table's may be a segment list in that key's order.
	listWalk
)

// cursorListFacts is each of n cursors' listScan and listIdx bits over
// insns, into buf.
func cursorListFacts(insns []Instruction, n int, buf []uint8) []uint8 {
	facts := slices.Grow(buf[:0], n)[:n]
	for i := range facts {
		facts[i] = listScan | listIdx | listPK | listWalk
	}
	for i := range insns {
		c := insns[i].P1
		if c < 0 || c >= n {
			continue
		}
		switch insns[i].Op {
		case OpAutoIndexOrder:
			facts[c] &= listWalk
		case OpSeekRowidHint, OpSeekRowidRangeHint, OpSeekRowidSetHint, OpSortedSeek,
			OpMultiOrTag, OpMultiOrSort, OpRightJoinMark, OpRightJoinSweepRewind, OpRightJoinSweepNext, OpRightJoinSweepOrder:
			facts[c] = 0
		case OpSeekIndexHint:
			facts[c] &^= listScan
		case OpRowidReadBound:
			facts[c] &^= listIdx
		case OpNotExists:
			facts[c] &^= listIdx | listPK | listWalk
		}
	}
	return facts
}

// applyPendingOrder puts cur's rows in the order an OpAutoIndexOrder left
// waiting, before anything reads them.
func (m *vdbe) applyPendingOrder(cur *vdbeCursor) error {
	op := cur.pendingOrder
	if op == nil {
		return nil
	}
	cur.pendingOrder = nil
	return m.orderCursor(cur, op.P4.(*autoIndexKey), false)
}

// autoIndexOrdersBuilt counts orderCursor's calls, so a test sees which
// automatic indexes a statement built.
var autoIndexOrdersBuilt atomic.Int64

// orderKeyGenErr is the error of the first row whose VIRTUAL key column
// raises, which no order can place: C builds an automatic index by computing
// every row's key, and raises. A declared index on such a column exists only
// in a file an old build wrote (legacy_concat.go), since CREATE INDEX and
// every write raise for it.
func orderKeyGenErr(cur *vdbeCursor, key *autoIndexKey) error {
	cols := cur.columns()
	if !hasVirtualCols(cols) {
		return nil
	}
	for k, c := range key.cols {
		if k < len(key.exprs) && key.exprs[k] != nil || c < 0 || c >= len(cols) || !cols[c].IsGenerated() || cols[c].GeneratedStored {
			continue
		}
		for _, row := range cur.rows {
			if c < len(row) && row[c].Typ == valueGenErr {
				return genErrOf(row[c])
			}
		}
	}
	return nil
}

// orderCursor is execAutoIndexOrder's permutation of cur's rows by key, built
// now, or the index seek's list positioned in that order unless built is set.
func (m *vdbe) orderCursor(cur *vdbeCursor, key *autoIndexKey, built bool) error {
	autoIndexOrdersBuilt.Add(1)
	// The cursor materializes on its first rewind; force that now so the
	// permutation below is the one every later rewind re-iterates.
	cur.params = m.params // see vdbeCursor.params
	cur.unsort()
	if cur.walkList && !built && !cur.materialized && !cur.idxSeekConfigured && !cur.seekConfigured && !cur.seekSetConfigured && !cur.ranged {
		// An index of a WITHOUT ROWID table, walked whole: its order list is
		// read rather than every row built and sorted.
		if walk, rev, ok := cur.tbl.walkOf(key); ok {
			cur.walk, cur.walkRev = walk, rev
			if cur.pager.segPKOrderScan(cur) {
				segPKListsServed.Add(1)
				cur.keyListReady = cur.segSrc.list
				return nil
			}
			cur.walk = nil
		}
	}
	// An index seek's rows are positioned in the key's order instead,
	// when the segments serve it (idxListOnce): the seek keeps its
	// probe, so every rewind finds the same rows in the same order.
	once := !built && cur.idxSeekConfigured && !cur.seekConfigured && !cur.seekSetConfigured && !cur.materialized &&
		key.multiOr == nil && cur.idxSeekOrder == nil
	if once {
		cur.idxSeekOrder, cur.idxListOnce = key, true
	}
	// A WITHOUT ROWID table's rows are sorted once, by the key, which holds
	// its PRIMARY KEY columns under the PRIMARY KEY's collations and so
	// leaves no tie for their order to break.
	cur.keyOrders = key.multiOr == nil && key.exprs == nil && cur.tbl != nil && cur.tbl.keyHoldsPK(key.cols, key.colls)
	cur.ordering = true
	rerr := cur.rewind()
	cur.keyOrders, cur.ordering = false, false
	if rerr != nil {
		return rerr
	}
	if err := orderKeyGenErr(cur, key); err != nil {
		return err
	}
	if once && cur.segSrc != nil && cur.segSrc.list {
		cur.idxListReady = true
		return nil
	}
	cur.idxListOnce = false
	if !runOnceRows(cur) || len(cur.rows) == 0 {
		autoIndexOrderCursorUntil(cur, key, m.encoding(), m.interruptFlag())
		if m.interrupted() {
			return ErrInterrupted
		}
		return nil
	}
	root := m.stmtRoot()
	k := rowOrderKey{key: key, first: &cur.rows[0], n: len(cur.rows)}
	if o, ok := root.rowOrders[k]; ok {
		cur.rows, cur.rowids = o.rows, o.ids
		return nil
	}
	src := cur.rows
	autoIndexOrderCursorUntil(cur, key, m.encoding(), m.interruptFlag())
	if m.interrupted() {
		return ErrInterrupted
	}
	if root.rowOrders == nil {
		root.rowOrders = map[rowOrderKey]rowOrder{}
	}
	root.rowOrders[k] = rowOrder{src: src, rows: cur.rows, ids: cur.rowids}
	return nil
}

// rowOrderKey names a row list (its first row's place and its length) and the
// key OpAutoIndexOrder ordered it by.
type rowOrderKey struct {
	key   *autoIndexKey
	first *[]Value
	n     int
}

// rowOrder is the list src as the key ordered it. Holding src keeps its place
// from being reused by another list.
type rowOrder struct {
	src  [][]Value
	rows [][]Value
	ids  []uint64
}

// rowSortKey is rowOrderKey for OpSortedSeek's copy.
type rowSortKey struct {
	hint  *sortedSeekHint
	first *[]Value
	n     int
}

// rowNormKey names a row list a derived source read (its first row's place
// and its length), and that source.
type rowNormKey struct {
	ds    *derivedSource
	first *[]Value
	n     int
}

// runOnceRows reports a cursor over the rows a run-once slot holds for the
// whole statement (openSlotFillCursor), which no later fill changes: the rows
// rowOrders and rowSorts may key by where the list lives.
func runOnceRows(cur *vdbeCursor) bool {
	if !cur.slotFill || cur.slot == nil || !subqueryRowsOnce(cur) {
		return false
	}
	// A correlated body fills its slot again for every outer row.
	return runOnceSlot(cur.slot.ds)
}

// runOnceSlot reports a derived source whose slot is filled once for the
// whole statement.
func runOnceSlot(ds *derivedSource) bool {
	// A correlated body fills its slot again for every outer row.
	return ds.cte != nil && !ds.rerun || ds.cte == nil && ds.prog != nil && !ds.prog.Correlated
}

// subqueryRowsOnce reports a cursor over a subquery's rows that are one list,
// built at most once.
func subqueryRowsOnce(cur *vdbeCursor) bool {
	return (cur.materialized || cur.fill != nil) && !cur.refillEach && cur.sub == nil && cur.vt == nil
}

// flushJIT takes back the cursors native code still holds from a stop at an
// instruction touching none (vdbe.jDefer). It reports whether that left an
// error (takeJITErr).
func (m *vdbe) flushJIT() bool {
	if !m.jDefer {
		return false
	}
	jx, exit := m.jDeferJX, m.jDeferPC
	m.jDefer = false
	for _, c := range m.jLive {
		jx.syncCursor(m, c, exit)
	}
	m.jLive = m.jLive[:0]
	return m.jitErr != nil
}

// takeJITErr returns the error native code's return left, clearing it.
func (m *vdbe) takeJITErr() error {
	err := m.jitErr
	m.jitErr = nil
	return err
}

// string8Value is OP_String8's register: the constant's own bytes, not a copy
// per execution. A register's bytes are never written in place (SCopy and
// Column share them already, and OpBlob hands out its P4 slice the same way).
// The capacity is capped at the length, so an append can never grow into
// them; "" keeps the conversion, whose slice is never nil.
func string8Value(str string) Value {
	if str != "" {
		return Value{Typ: Text, S: unsafe.Slice(unsafe.StringData(str), len(str))[:len(str):len(str)]}
	}
	return Value{Typ: Text, S: []byte(str)}
}
