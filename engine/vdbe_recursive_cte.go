// This file compiles a RECURSIVE CTE into a bytecode program and runs its queue.
// fixed-point loop instead, compiling the recursive arm AGAIN for every popped
// row (execSelect per row) -- 58% of bigsort.test's 300,000-row INSERT was that
// runtime compile -- and it had three divergences of its own: a negative LIMIT
// returned no rows (a wrong answer, where vdbe.c:7791 makes it unbounded), a
// LIMIT 0 still ran the setup query (select.c:2541 jumps past it), and the
// step after the LIMIT was reached was still expanded (select.c:2812 tests the
// LIMIT first).
//
// Here the setup query and every recursive arm are compiled ONCE, when the
// statement that references the CTE is compiled, into ordinary sub-Programs;
// the queue program sequences them with the OpRecQueue* opcodes. Nothing in the
// runtime state holds an AST node: recQueueSpec carries integers, collation
// names and plain OrderTerm direction flags (whose Expr is always nil).
package engine

import (
	"container/heap"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
)

// recQueueSpec is OpRecQueueOpen's P4: everything about one recursive CTE's
// queue that is decided at prepare time.
type recQueueSpec struct {
	name     string
	nCol     int
	unionAll bool

	// orderKeys is the CTE's ORDER BY, which selects the queue discipline
	// (select.c:2735-2738 keys the queue ephemeral on it; without one the queue
	// is a FIFO). Resolved to output-column positions and collations at compile
	// time by recursiveOrder/recursiveCTECollations, so the run time
	// compares Values and never reads an ORDER BY expression.
	orderKeys []recQueueOrderKey

	// dedupColls is the per-column collation a UNION recursion's iDistinct
	// table compares under (select.c:2743-2766, multiSelectCollSeq per
	// column). nil for UNION ALL.
	dedupColls []string

	// hasLimit/limit/offset are the LIMIT and OFFSET counters known at
	// compile time: integer literals, with the consuming reference's own exact
	// bound (cteRef.outerRowCapPlus1) folded into limit the way the consumer's
	// co-routine would have stopped pulling. An expression is evaluated per run
	// and loaded by OpRecQueueBounds.
	hasLimit bool
	limit    int64
	offset   int64
}

// recQueueOrderKey is one ORDER BY term of a recursive CTE, resolved: the
// output column it reads, its direction/NULLS placement (term.Expr is always
// nil -- only Desc and Nulls are read, by orderTermLess) and its collation.
type recQueueOrderKey struct {
	col  int
	term OrderTerm
	coll string
}

// unbounded reports whether spec alone sets no bound; see recQueue.unbounded.
func (s *recQueueSpec) unbounded() bool {
	return !s.hasLimit || s.limit < 0
}

// unbounded reports whether nothing but the recursion itself stops this
// queue: no LIMIT, or a negative one (vdbe.c:7788-7794's OP_DecrJumpZero never
// reaches zero from below). Only then do the safety caps apply -- see
// cteRecursionRowCap.
func (q *recQueue) unbounded() bool {
	return !q.hasLimit || q.limit < 0
}

// recSelfRef is the COMPILE-TIME binding of a recursive CTE's own name while
// its recursive arms are being compiled (cteBinding.selfRef): the renamed
// output columns the arm's FROM item exposes, and the spec whose current row
// that item reads at run time.
//
// expansionDepth is len(ReadOnlyPager.cteExpansion) at the point the arms are
// compiled. A reference reached from any deeper CTE expansion -- a sibling CTE's
// body naming this one -- is not the recursive step's own FROM item, so
// resolveCTESource refuses the binding there and lets the circularity guard
// answer, as it did before.
type recSelfRef struct {
	cols           []columnInfo
	spec           *recQueueSpec
	expansionDepth int
}

// recCurrentRow is the row a recursive step reads through its self-reference:
// SQLite's iCurrent pseudo-cursor over regCurrent. It travels from the queue
// machine to every machine the step runs on (execOuterTrig, execWithParent),
// exactly as a trigger's NEW/OLD row does, and it names the spec it belongs to
// so a machine can never hand one CTE's row to another CTE's reference.
type recCurrentRow struct {
	// openRecursiveSelf's reused row.
	selfBuf  []Value
	selfRows [][]Value
	selfRids []uint64

	spec *recQueueSpec
	row  []Value
}

// compileRecursiveCTE compiles reference name/b (a recursive CTE, b.recursive
// != nil) into its queue program. cols is the CTE's output schema
// (cteSchemaCols); outerCapPlus1 is the consuming reference's own exact row
// bound, 0 for none.
//
// The layout is generateWithRecursiveQuery's, instruction for instruction:
//
//	      [Goto BRK]                    LIMIT 0 (select.c:2541-2542)
//	      RecQueueOpen  spec            select.c:2733-2766
//	      RecQueueFill  0 setup         select.c:2791
//	TOP:  RecQueuePop   BRK regCur      select.c:2796-2805
//	      RecQueueOffset CONT           select.c:2809 (codeOffset)
//	      ResultRow     regCur nCol     select.c:2810 (selectInnerLoop)
//	      [RecQueueLimit BRK]           select.c:2812-2815
//	CONT: RecQueueFill  1 arm_i         select.c:2825, one per recursive arm
//	      Goto TOP                      select.c:2828
//	BRK:  Halt
//
// The setup query and each arm are compiled here with no enclosing compiler,
// the scope the old runtime path ran them in (execSelect with a nil outer), and
// through the same flattening pre-passes execSelect applied to them
// (r38cFlattenCompoundArms for a compound setup query, r37cFlattenTransparent
// otherwise) and its per-statement guards, so the plan -- and with it the order
// an arm pushes its rows in, which is the order they come out of a FIFO -- is
// the one those rows were produced in before.
//
// Every recursive arm's FROM names the CTE exactly once (detectRecursiveShape);
// while it compiles, b.selfRef makes that FROM item a one-row source over the
// current row (resolveRecursiveSelfSource). SQLite compiles it the same way:
// the recursive table is bound to iCurrent (select.c:2821-2825).
func (p *ReadOnlyPager) compileRecursiveCTE(name string, b *cteBinding, cols []columnInfo, outerCapPlus1 int64, outer *compiler) (*Program, error) {
	// The queue program's own compiler, made first so the setup query and the
	// recursive arms compile beneath it: a recursion inside a subquery may read
	// the enclosing row ("(WITH RECURSIVE r(x) AS (VALUES(1) UNION ALL SELECT
	// x+1 FROM r WHERE x < t.n) SELECT ...) FROM t"). An arm runs in a machine
	// whose parent is the queue's, and the queue's parent is the statement's
	// (execWithParent), so outer stands for the statement's frame with its own
	// FROM hidden (derivedOuterBarrier), exactly as for a correlated CTE.
	// trig: the LIMIT and OFFSET are coded here, and a trigger body's NEW/OLD
	// resolve in them as in any other scope (resolve.c:525).
	c := &compiler{pager: p, outer: outer, trig: enclosingTriggerCtx(outer)}
	rs := b.recursive
	if b.multiSelfRef {
		// select.c:5786-5792 -- see cteBinding.multiSelfRef. Checked before the
		// generic circularity guard below, which would otherwise report
		// select.c:5802's separate "circular reference" for it.
		return nil, semanticf("engine: multiple references to recursive table: %s", name)
	}
	orderCols, orderColl, err := p.recursiveOrder(name, b, cols, outer)
	if err != nil {
		return nil, err
	}
	// generateWithRecursiveQuery (select.c:2690) refuses a window function in
	// the recursive SELECT it is handed, the compound's last arm.
	if last := rs.recursiveArms[len(rs.recursiveArms)-1]; last != nil && (selectHasWindow(last) || orderByHasWindow(last)) {
		return nil, semanticf("engine: cannot use window functions in recursive queries")
	}
	for _, seen := range p.cteExpansion {
		if seen.b == b {
			return nil, fmt.Errorf("%w: circular reference: %s", errVDBESemantic, name)
		}
	}
	p.cteExpansion = append(p.cteExpansion, cteExpansionFrame{name: name, b: b})
	defer func() { p.cteExpansion = p.cteExpansion[:len(p.cteExpansion)-1] }()
	// The body resolves in the scope where the CTE was DEFINED -- the scope
	// cteSchemaCols compiled the setup query in, and the one resolveCTERows ran
	// it in; see enterCTEBodyScope.
	defer p.enterCTEBodyScope(name, b)()
	// The body's own WITH covers every arm, recursive ones included
	// (select.c:5808 hands pSel->pWith to the recursive walk).
	if len(b.core.CTEs) > 0 {
		defer p.pushCTEScope(b.core.CTEs)()
	}

	nCol := len(cols)
	spec := &recQueueSpec{name: b.name, nCol: nCol, unionAll: rs.unionAll}
	// The CTE's per-output-column collation, which both the UNION dedup and the
	// ORDER BY queue compare under -- see recursiveCTECollations.
	var colColls []string
	if !rs.unionAll || len(orderCols) > 0 {
		colColls = p.recursiveCTECollations(b, cols)
	}
	if !rs.unionAll {
		spec.dedupColls = colColls
	}
	for i, col := range orderCols {
		if col >= nCol {
			continue
		}
		coll := orderColl[i]
		if coll == "" && col < len(colColls) {
			coll = colColls[col]
		}
		spec.orderKeys = append(spec.orderKeys, recQueueOrderKey{
			col:  col,
			term: OrderTerm{Desc: rs.orderTerms[i].Desc, Nulls: rs.orderTerms[i].Nulls},
			coll: coll,
		})
	}
	if rs.limit != nil {
		spec.hasLimit, spec.limit = true, *rs.limit
	}
	if rs.offset != nil {
		spec.offset = *rs.offset
	}
	// The consuming statement's own exact bound only ever TIGHTENS: a
	// consumer that reads at most cap rows stops pulling there, which is a
	// LIMIT of cap on what the recursion emits.
	if outerCapPlus1 > 0 {
		if lim := outerCapPlus1 - 1; spec.unbounded() || spec.limit > lim {
			spec.hasLimit, spec.limit = true, lim
		}
	}

	seed, err := p.compileRecursiveCTEPart(rs.initial, c)
	if err != nil {
		return nil, err
	}
	savedSelf := b.selfRef
	b.selfRef = &recSelfRef{cols: cols, spec: spec, expansionDepth: len(p.cteExpansion)}
	p.cteSelfRefLive++
	arms := make([]*Program, 0, len(rs.recursiveArms))
	for _, arm := range rs.recursiveArms {
		prog, aerr := p.compileRecursiveCTEPart(arm, c)
		if aerr != nil {
			b.selfRef = savedSelf
			p.cteSelfRefLive--
			return nil, aerr
		}
		if len(prog.ColNames) != nCol {
			b.selfRef = savedSelf
			p.cteSelfRefLive--
			op := "UNION"
			if rs.unionAll {
				op = "UNION ALL"
			}
			return nil, semanticf("engine: SELECTs to the left and right of %s do not have the same number of result columns", op)
		}
		arms = append(arms, prog)
	}
	b.selfRef = savedSelf
	p.cteSelfRefLive--

	regCur := c.allocN(nCol)
	var toBreak []int
	if spec.hasLimit && spec.limit == 0 {
		toBreak = append(toBreak, c.emit(Instruction{Op: OpGoto}))
	}
	c.emit(Instruction{Op: OpRecQueueOpen, P4: spec})
	// computeLimitRegisters (select.c:2703) runs ahead of the setup query, so a
	// LIMIT of 0 runs nothing and a "datatype mismatch" comes first.
	limitReg, offsetReg, err := c.emitLimitOffsetRegs(&SelectStmt{LimitParam: rs.limitExpr, OffsetParam: rs.offsetExpr})
	if err != nil {
		return nil, err
	}
	if limitReg >= 0 {
		toBreak = append(toBreak, c.emit(Instruction{Op: OpIfNot, P1: limitReg}))
	}
	if limitReg >= 0 || offsetReg >= 0 {
		c.emit(Instruction{Op: OpRecQueueBounds, P1: limitReg, P2: offsetReg})
	}
	c.emit(Instruction{Op: OpRecQueueFill, P1: 0, P4: seed})
	top := c.here()
	pop, toCont := Instruction{Op: OpRecQueuePop, P3: regCur}, -1
	skips := spec.offset > 0 || offsetReg >= 0
	if !skips {
		pop.P5 = 1 // no OFFSET to skip rows: the pop counts each one out itself
	}
	toBreak = append(toBreak, c.emit(pop))
	if skips {
		toCont = c.emit(Instruction{Op: OpRecQueueOffset})
	}
	c.emit(Instruction{Op: OpResultRow, P1: regCur, P2: nCol})
	if spec.hasLimit || limitReg >= 0 {
		toBreak = append(toBreak, c.emit(Instruction{Op: OpRecQueueLimit}))
	}
	if toCont >= 0 {
		c.patch(toCont, c.here())
	}
	for _, arm := range arms {
		c.emit(Instruction{Op: OpRecQueueFill, P1: 1, P4: arm})
	}
	c.emit(Instruction{Op: OpGoto, P2: top})
	brk := c.here()
	c.emit(Instruction{Op: OpHalt})
	for _, j := range toBreak {
		c.patch(j, brk)
	}
	names := make([]string, nCol)
	for i := range cols {
		names[i] = cols[i].Name
	}
	prog := &Program{
		Correlated:       c.correlated,
		Insns:            c.insns,
		NReg:             c.nReg,
		NCursors:         c.nCursor,
		NRecRegs:         c.nRec,
		NSorters:         c.nSorter,
		NSubCache:        c.nSub,
		NDistinct:        c.nDistinct,
		NResultCol:       nCol,
		ColNames:         names,
		CTEScopeSnapshot: p.snapshotCTEScopes(),
	}
	if !recInlineOffForTest && !prog.Correlated {
		// An inlined arm would read the enclosing row one frame nearer.
		recInlinePeephole(prog)
	}
	return prog, nil
}

// recInlineOffForTest keeps every recursive step a sub-program, so a test's
// reference is the path recInlinePeephole replaces.
var recInlineOffForTest bool

// compileRecursiveCTEPart compiles the setup query or one recursive arm of a
// recursive CTE. It applies what execSelect applied to the same SELECT when the
// recursion ran it at run time -- the per-statement guards and the flattening
// pre-pass -- and nothing else, so the compiled plan is that path's plan.
func (p *ReadOnlyPager) compileRecursiveCTEPart(stmt *SelectStmt, queue *compiler) (*Program, error) {
	if err := p.validateSelectSchemaQualifiers(stmt); err != nil {
		return nil, keepCheckSchema(err, fmt.Errorf("%w: %w", errVDBESemantic, kindOnly(err)))
	}
	if err := p.schemaCatalogQueryGuard(stmt); err != nil {
		return nil, declineOrSemantic(err)
	}
	if err := p.fts5SegmentShadowQueryGuard(stmt); err != nil {
		return nil, declineOrSemantic(err)
	}
	switch {
	case len(stmt.Compound) > 0:
		stmt = p.r38cFlattenCompoundArms(stmt)
	case len(stmt.From) > 0:
		stmt = p.r37cFlattenTransparent(stmt)
	}
	outer := queue
	if queue.outer == nil {
		outer = nil
	}
	prog, err := compileSubProgram(p, stmt, outer)
	if err == nil && !segPeepholesOffForTest {
		existsInlinePeephole(prog)
		subqueryInlinePeephole(prog)
	}
	return prog, err
}

// recQueue is one execution's queue state for a recursive CTE: select.c's
// iQueue ephemeral (a FIFO, or a priority queue keyed on the ORDER BY), its
// iDistinct table, the LIMIT/OFFSET registers, and the current row.
type recQueue struct {
	spec *recQueueSpec
	enc  TextEncoding

	// fifo/head is the queue when there is no ORDER BY: rows of spec.nCol
	// values laid end to end, appended at the tail and taken from row head.
	// One slab rather than a slice per row, which was an allocation for every
	// row a step produced.
	fifo  []Value
	head  int
	nfifo int     // rows in fifo, taken or not
	tmp   []Value // a row bound for disk, with its subtypes cleared

	// pq is the queue when there is an ORDER BY. seq is select.c:1489's
	// OP_Sequence column, which makes every key unique and breaks a tie in
	// insertion order.
	pq  recPriorityQueue
	seq int64

	seen *rowKeySet // UNION's iDistinct; nil for UNION ALL

	// disk is the FIFO's tail once it has outgrown recQueueSpillBytes, as C
	// keeps its queue in an ephemeral table that spills (select.c:2740).
	disk *recQueueDisk

	hasLimit      bool
	limit, offset int64
	emitted       int64
	producedBytes int64
	queuedBytes   int64 // footprint of the rows now in the queue

	cur recCurrentRow
}

// residentBytes is what the queue itself holds in memory: its pending rows and
// a UNION's set of every row ever queued.
func (q *recQueue) residentBytes() int64 {
	n := q.queuedBytes
	if q.seen != nil {
		n += q.seen.bytes
	}
	return n
}

// newRecQueue builds OpRecQueueOpen's state.
func newRecQueue(spec *recQueueSpec, enc TextEncoding) *recQueue {
	q := &recQueue{spec: spec, enc: enc, hasLimit: spec.hasLimit, limit: spec.limit, offset: spec.offset}
	q.cur.spec = spec
	q.pq.spec, q.pq.enc = spec, enc
	if !spec.unionAll {
		q.seen = newRowKeySet(spec.dedupColls, enc)
	}
	return q
}

func (q *recQueue) len() int {
	if len(q.spec.orderKeys) > 0 {
		return len(q.pq.items)
	}
	n := q.nfifo - q.head
	if q.disk != nil {
		n += q.disk.n
	}
	return n
}

// push queues one row the setup query or a recursive step produced. The row
// reaches the queue as a record in C (OP_MakeRecord, select.c:1316/:1481), and
// a record carries no subtype, so the subtype is cleared here -- where the old
// path cleared it when the rows were opened as a derived cursor. The priority
// queue keeps row itself; the FIFO copies it, so its caller may reuse row.
func (q *recQueue) push(row []Value) {
	if q.seen != nil && !q.seen.add(row) {
		return
	}
	fp := recursiveRowFootprint(row)
	q.producedBytes += fp
	q.queuedBytes += fp
	if len(q.spec.orderKeys) > 0 {
		clearSubtypes(row)
		heap.Push(&q.pq, recPQItem{row: row, seq: q.seq})
		q.seq++
		return
	}
	// Once rows are on disk every later one follows them there, so the queue
	// stays in order: memory is its head, the file its tail.
	if q.disk == nil && q.queuedBytes > recQueueSpillBytes {
		q.disk = newRecQueueDisk() // nil when no file can be made: stays in memory
	}
	// To disk while the file holds rows (they precede this one) or memory is
	// full; back to memory once the file has drained.
	if q.disk != nil && (q.disk.n > 0 || q.queuedBytes > recQueueSpillBytes) {
		q.queuedBytes -= fp
		q.tmp = append(q.tmp[:0], row...)
		clearSubtypes(q.tmp)
		q.disk.push(q.tmp)
		return
	}
	n := len(q.fifo)
	// Value by value: append(row...) and copy are a call each, most of the
	// cost of a row of one or two values. recQueuePop and a co-routine's
	// yield do the same.
	for _, v := range row {
		q.fifo = append(q.fifo, v)
	}
	q.nfifo++
	clearSubtypes(q.fifo[n:])
}

func clearSubtypes(row []Value) {
	for i := range row {
		row[i].Subtype = 0
	}
}

// pop takes the next row off the queue: the head of the FIFO, or the least
// entry of the priority queue by (ORDER BY keys, sequence).
func (q *recQueue) pop() ([]Value, bool) {
	if len(q.spec.orderKeys) > 0 {
		if len(q.pq.items) == 0 {
			return nil, false
		}
		row := heap.Pop(&q.pq).(recPQItem).row
		q.queuedBytes -= recursiveRowFootprint(row)
		return row, true
	}
	w := q.spec.nCol
	if q.head >= q.nfifo {
		clear(q.fifo)
		q.fifo, q.head, q.nfifo = q.fifo[:0], 0, 0
		if q.disk != nil && q.disk.n > 0 {
			return q.disk.pop()
		}
		return nil, false
	}
	// Reclaim the consumed prefix once it is at least half the slab, so a
	// long-running recursion's queue stays proportional to its frontier. It
	// overwrites rows already taken, whose values the registers and the self
	// cursor hold copies of.
	if q.head >= 1024 && q.head*2 >= q.nfifo {
		n := copy(q.fifo, q.fifo[q.head*w:])
		clear(q.fifo[n:])
		q.fifo, q.nfifo, q.head = q.fifo[:n], q.nfifo-q.head, 0
	}
	row := q.fifo[q.head*w : (q.head+1)*w : (q.head+1)*w]
	q.head++
	q.queuedBytes -= recursiveRowFootprint(row)
	return row, true
}

// recPQItem is one priority-queue entry: select.c:1471-1490's key record of
// the ORDER BY terms plus the OP_Sequence column, carrying the row itself.
type recPQItem struct {
	row []Value
	seq int64
}

// recPriorityQueue is a container/heap over recPQItem, ordered by the ORDER BY
// keys under their collations and then by sequence.
type recPriorityQueue struct {
	items []recPQItem
	spec  *recQueueSpec
	enc   TextEncoding
}

func (h *recPriorityQueue) Len() int { return len(h.items) }

func (h *recPriorityQueue) Less(i, j int) bool {
	a, b := h.items[i], h.items[j]
	for _, k := range h.spec.orderKeys {
		if k.col >= len(a.row) || k.col >= len(b.row) {
			continue
		}
		less, equal := orderTermLess(k.term, a.row[k.col], b.row[k.col], k.coll, h.enc)
		if !equal {
			return less
		}
	}
	return a.seq < b.seq
}

func (h *recPriorityQueue) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }

func (h *recPriorityQueue) Push(x any) { h.items = append(h.items, x.(recPQItem)) }

func (h *recPriorityQueue) Pop() any {
	n := len(h.items) - 1
	it := h.items[n]
	h.items[n] = recPQItem{}
	h.items = h.items[:n]
	return it
}

// recQueueFill is OpRecQueueFill: run the setup query (P1 == 0) or one
// recursive step (P1 == 1) and queue what it returns.
//
// The caps are checked after a recursive step and only for an unbounded queue
// -- the placement and the messages the Go loop this replaces had. Which caps
// apply depends on whether the rows end in an armed bulk append
// (streamSink.bounded); see cteRecursionRowCap for what each bounds.
func (m *vdbe) recQueueFill(op *Instruction) error {
	q := m.recq
	prog, ok := op.P4.(*Program)
	if q == nil || !ok || prog == nil {
		return fmt.Errorf("vdbe: recursive CTE queue step with no open queue")
	}
	var rows [][]Value
	var err error
	if prog.Correlated {
		// An arm reading the enclosing row runs with this machine as its
		// parent frame (compileRecursiveCTE); the current row travels as recCur.
		rows, err = prog.execWithParentOn(m, m.pager)
	} else {
		rows, err = prog.execTrig(m.pager, m.params, m)
	}
	if err != nil {
		return err
	}
	for _, r := range rows {
		if len(r) != q.spec.nCol {
			return fmt.Errorf("engine: internal: recursive CTE %s row has %d values, expected %d", q.spec.name, len(r), q.spec.nCol)
		}
		q.push(r)
	}
	if op.P1 == 0 {
		return nil
	}
	return m.recQueueCaps(q)
}

// recQueueCaps is the check after a recursive step: for an unbounded queue,
// the caps cteRecursionRowCap and friends set, chosen by where the rows end.
// OpRecQueueFill runs it after a step's sub-program, and OpRecQueueCheck after
// an inlined step (rec_inline.go).
func (m *vdbe) recQueueCaps(q *recQueue) error {
	if !q.unbounded() {
		return nil
	}
	if m.sink != nil && m.sink.bounded {
		// The rows leave memory as the INSERT they feed stores them
		// (streamSink.bounded, row_store_spill.go), but each one's change
		// record stays until the commit, so what is produced is capped too.
		if err := q.residentCap(); err != nil {
			return err
		}
		if q.producedBytes > cteRecursionStreamByteCap {
			return fmt.Errorf("engine: unsupported: recursive CTE %s produced more than %d bytes of row content with nothing bounding it", q.spec.name, int64(cteRecursionStreamByteCap))
		}
		if q.emitted+int64(q.len()) > cteRecursionStreamRowCap {
			return fmt.Errorf("engine: unsupported: recursive CTE %s exceeded this engine's internal row limit of %d rows streamed to its consumer (possible non-terminating recursion)", q.spec.name, int64(cteRecursionStreamRowCap))
		}
		return nil
	}
	if m.holder != nil {
		// A read co-routine: its consumers drop or pass on what it yields, so
		// memory is what the queue keeps resident and what reaches the
		// holder's result rows. Nothing else grows with the rows produced,
		// and the recursion runs until it ends or is interrupted, as in C.
		if m.holder.heldBytes > cteRecursionByteCap {
			return fmt.Errorf("engine: unsupported: recursive CTE %s fed more than %d bytes of result rows with nothing bounding it", q.spec.name, int64(cteRecursionByteCap))
		}
		return q.residentCap()
	}
	if q.producedBytes > cteRecursionByteCap {
		return fmt.Errorf("engine: unsupported: recursive CTE %s produced more than %d bytes of row content with nothing bounding it (this engine materializes a recursive CTE and everything that consumes it in memory, where C SQLite spills its queue to a temp file -- select.c:2740)", q.spec.name, int64(cteRecursionByteCap))
	}
	if q.emitted+int64(q.len()) > cteRecursionRowCap {
		return fmt.Errorf("engine: unsupported: recursive CTE %s exceeded this engine's internal row limit (possible non-terminating recursion relying on an outer LIMIT, which this engine's eager evaluation cannot short-circuit)", q.spec.name)
	}
	return nil
}

// residentCap bounds what a streamed recursion's queue keeps in memory: the
// rows no file took (an ORDER BY's priority queue, or a FIFO with no temp
// file) and a UNION's set of every row queued.
func (q *recQueue) residentCap() error {
	if q.residentBytes() > cteRecursionByteCap {
		return fmt.Errorf("engine: unsupported: recursive CTE %s holds more than %d bytes of pending rows in memory", q.spec.name, int64(cteRecursionByteCap))
	}
	return nil
}

// recQueuePop is OpRecQueuePop: it reports false (jump to P2) when the queue is
// empty, and otherwise copies the next row into registers P3.. and makes it the
// current row every recursive step reads.
func (m *vdbe) recQueuePop(op *Instruction) (bool, error) {
	q := m.recq
	if q == nil {
		return false, fmt.Errorf("vdbe: recursive CTE queue read with no open queue")
	}
	row, ok := q.pop()
	if q.disk != nil && q.disk.err != nil {
		// A row that could not be written or read back is a row the answer
		// needs: an error, never a shorter result.
		return false, fmt.Errorf("engine: recursive CTE %s queue spill: %w", q.spec.name, q.disk.err)
	}
	if !ok {
		return false, nil
	}
	if op.P3 < 0 || op.P3+len(row) > len(m.regs) {
		return false, fmt.Errorf("vdbe: recursive CTE %s row register %d out of range", q.spec.name, op.P3)
	}
	for i, v := range row {
		m.regs[op.P3+i] = v
	}
	q.cur.row = row
	m.recCur = &q.cur
	if op.P5 != 0 {
		q.emitted++
	}
	return true, nil
}

// recQueuePush is OpRecQueuePush: registers P1..P1+P2-1 onto the queue.
func (m *vdbe) recQueuePush(op *Instruction) error {
	q := m.recq
	if q == nil || op.P2 != q.spec.nCol {
		return fmt.Errorf("engine: internal: recursive CTE row push with no queue or %d values", op.P2)
	}
	row := m.regs[op.P1 : op.P1+op.P2 : op.P1+op.P2]
	if len(q.spec.orderKeys) > 0 {
		row = slices.Clone(row)
	}
	q.push(row)
	return nil
}

// recSelfColumn is OpRecSelfColumn: column P2 of the current row into P3.
func (m *vdbe) recSelfColumn(op *Instruction) error {
	cur := m.recCur
	if cur == nil || op.P4 != any(cur.spec) || op.P2 >= len(cur.row) {
		return fmt.Errorf("engine: internal: recursive CTE self column %d with no current row", op.P2)
	}
	m.regs[op.P3] = cur.row[op.P2]
	m.regs[op.P3].Subtype = 0
	return nil
}

// recQueueOffset is OpRecQueueOffset: OP_IfPos on the OFFSET counter
// (select.c:883-887). A counter that is still positive is decremented and the
// row is skipped -- not output -- while its expansion still runs.
func (m *vdbe) recQueueOffset() (bool, error) {
	if m.recq == nil {
		return false, fmt.Errorf("vdbe: recursive CTE offset with no open queue")
	}
	if m.recq.offset > 0 {
		m.recq.offset--
		return true, nil
	}
	m.recq.emitted++
	return false, nil
}

// recQueueBounds is OpRecQueueBounds: the counters OpLimitCounter left in
// registers P1 (LIMIT) and P2 (OFFSET), -1 for one the CTE does not have. A
// bound the consumer set (spec.limit) only tightens the LIMIT.
func (m *vdbe) recQueueBounds(op *Instruction) error {
	q := m.recq
	if q == nil {
		return fmt.Errorf("vdbe: recursive CTE bounds with no open queue")
	}
	if op.P1 >= 0 {
		if n := m.regs[op.P1].I; !q.hasLimit || n >= 0 && n < q.limit {
			q.hasLimit, q.limit = true, n
		}
	}
	if op.P2 >= 0 {
		q.offset = m.regs[op.P2].I
	}
	return nil
}

// recQueueLimit is OpRecQueueLimit: OP_DecrJumpZero (vdbe.c:7788-7794), which
// decrements unless the counter is already the smallest int64 and jumps only
// when the result is exactly zero.
func (m *vdbe) recQueueLimit() (bool, error) {
	if m.recq == nil {
		return false, fmt.Errorf("vdbe: recursive CTE limit with no open queue")
	}
	if m.recq.limit > -1<<63 {
		m.recq.limit--
	}
	return m.recq.limit == 0, nil
}

// openRecursiveSelf opens OpOpenDerived's recSelf source: a one-row cursor over
// the current row of the recursive CTE spec names, as SQLite's OP_OpenPseudo
// over regCurrent. A machine that holds no current row for THAT spec is an
// internal error, never another CTE's row.
func (m *vdbe) openRecursiveSelf(ds *derivedSource, shell *vdbeCursor) (*vdbeCursor, error) {
	cur := m.recCur
	if cur == nil || cur.spec != ds.recSelf || cur.row == nil {
		return nil, fmt.Errorf("vdbe: recursive CTE %s self-reference has no current row", ds.recSelf.name)
	}
	// One row buffer and backing slices, reused step after step: a recursive
	// select may name its CTE only once, so at most one of these is live at a
	// time, and building them per step was a quarter of every byte a 100k-row
	// recursive INSERT allocated. The cursor itself is the machine's own shell
	// when it has one -- never a struct shared between machines: putMachine
	// keeps every cursor shell for the next machine, so a shared one would come
	// back from the pool as some other cursor (a join's table scan read the
	// self row's one column as its second: with5.test). It is rebuilt whole,
	// so nothing of the previous step survives in it.
	recSelfOpens.Add(1)
	cur.selfBuf = append(cur.selfBuf[:0], cur.row...)
	clearDerivedSubtypes(cur.selfBuf, nil) // openDerivedCursor's rule
	if cur.selfRows == nil {
		cur.selfRows, cur.selfRids = make([][]Value, 1), make([]uint64, 1)
	}
	cur.selfRows[0], cur.selfRids[0] = cur.selfBuf, 0
	if shell == nil {
		shell = new(vdbeCursor)
	}
	*shell = vdbeCursor{}
	shell.tbl, shell.rows, shell.rowids, shell.materialized, shell.colMask = ds.tbl, cur.selfRows, cur.selfRids, true, allColumns
	return shell, nil
}

// recSelfOpens counts self cursors opened, for tests.
var recSelfOpens atomic.Int64

// recQueueSpilled counts rows written to a queue file, for tests.
var recQueueSpilled int64

// recQueueSpillBytes is how much of a FIFO queue stays in memory before its
// tail goes to disk. A variable so a test can force the spill.
var recQueueSpillBytes int64 = 64 << 20

// recQueueBlockBytes is the unit a queue file is written, read back and
// reused in. A variable so a test can cross block boundaries with few rows.
var recQueueBlockBytes = 1 << 20

// recQueueDisk is a FIFO queue's tail in a temp file: records, each after its
// length as a uvarint, as one stream of bytes cut into blocks. A block read
// back is free, and the next block written takes its place before the file
// grows, so the file is as large as the queue was at its longest, not as
// everything that passed through it -- what C's queue gets from its ephemeral
// table's freelist (OP_Delete of each row it takes, select.c:2815).
type recQueueDisk struct {
	f      *spillFile
	wbuf   []byte // the stream's end, not yet a whole block
	rbuf   []byte // the stream's start, consumed up to rpos
	rpos   int
	blocks []int64 // the stream between rbuf and wbuf: file blocks, in order
	bhead  int     // blocks[:bhead] were read back
	free   []int64 // blocks read back, to write again
	nfile  int64   // blocks the file is long
	n      int     // rows not yet popped
	err    error
	rec    []byte  // one record being encoded, reused
	row    []Value // the last row popped with no TEXT or BLOB, reused
}

// rowHasPayload reports whether row holds a TEXT or a BLOB.
func rowHasPayload(row []Value) bool {
	for i := range row {
		if row[i].Typ == Text || row[i].Typ == Blob {
			return true
		}
	}
	return false
}

func newRecQueueDisk() *recQueueDisk {
	f, err := newSpillFile()
	if err != nil {
		return nil
	}
	return &recQueueDisk{f: f}
}

func (d *recQueueDisk) push(row []Value) {
	if d.err != nil {
		return
	}
	d.rec = appendRecord(d.rec[:0], row)
	rec := d.rec
	recQueueSpilled++
	var lenBuf [binary.MaxVarintLen64]byte
	d.wbuf = append(d.wbuf, lenBuf[:binary.PutUvarint(lenBuf[:], uint64(len(rec)))]...)
	d.wbuf = append(d.wbuf, rec...)
	d.n++
	bs := recQueueBlockBytes
	if len(d.wbuf) < bs {
		return
	}
	done := 0
	for ; len(d.wbuf)-done >= bs && d.err == nil; done += bs {
		d.writeBlock(d.wbuf[done : done+bs])
	}
	d.wbuf = d.wbuf[:copy(d.wbuf, d.wbuf[done:])]
}

func (d *recQueueDisk) writeBlock(b []byte) {
	var at int64
	if k := len(d.free); k > 0 {
		at, d.free = d.free[k-1], d.free[:k-1]
	} else {
		at = d.nfile
		d.nfile++
	}
	if _, err := d.f.f.WriteAt(b, at*int64(len(b))); err != nil {
		d.err = err
		return
	}
	d.blocks = append(d.blocks, at)
}

// pop reads the next record back.
func (d *recQueueDisk) pop() ([]Value, bool) {
	if d.err != nil || d.n == 0 {
		return nil, false
	}
	for {
		if l, k := binary.Uvarint(d.rbuf[d.rpos:]); k > 0 && d.rpos+k+int(l) <= len(d.rbuf) {
			rec := d.rbuf[d.rpos+k : d.rpos+k+int(l)]
			// A row of numbers and NULLs is decoded into the one buffer, as
			// the FIFO's slab holds a popped row only until the next pop.
			row, err := decodeRecordInto(rec, d.row)
			if err == nil && rowHasPayload(row) {
				// decodeRecord's TEXT and BLOB values point into the bytes it
				// is given, and rbuf is overwritten by the next refill: the
				// row gets its own copy, one allocation that owns all of its
				// payload.
				row, err = decodeRecord(append([]byte(nil), rec...))
			} else if err == nil {
				d.row = row
			}
			if err != nil {
				d.err = err
				return nil, false
			}
			d.rpos += k + int(l)
			d.n--
			if d.n == 0 {
				d.drained()
			}
			return row, true
		}
		// Not a whole record buffered: the next block, or what was never
		// written to one.
		rest := copy(d.rbuf, d.rbuf[d.rpos:])
		d.rbuf, d.rpos = d.rbuf[:rest], 0
		switch {
		case d.bhead < len(d.blocks):
			bs := recQueueBlockBytes
			at := d.blocks[d.bhead]
			d.bhead++
			if d.bhead == len(d.blocks) {
				d.blocks, d.bhead = d.blocks[:0], 0
			} else if d.bhead >= 1024 && d.bhead*2 >= len(d.blocks) {
				d.blocks, d.bhead = d.blocks[:copy(d.blocks, d.blocks[d.bhead:])], 0
			}
			d.rbuf = slices.Grow(d.rbuf, bs)[:rest+bs]
			if _, err := d.f.f.ReadAt(d.rbuf[rest:], at*int64(bs)); err != nil {
				d.err = err
				return nil, false
			}
			d.free = append(d.free, at)
		case len(d.wbuf) > 0:
			d.rbuf = append(d.rbuf, d.wbuf...)
			d.wbuf = d.wbuf[:0]
		default:
			d.err = fmt.Errorf("queue file ends with %d rows unread", d.n)
			return nil, false
		}
	}
}

// drained starts the file over once its last row is taken, and gives the disk
// back.
func (d *recQueueDisk) drained() {
	d.rbuf, d.rpos = d.rbuf[:0], 0
	d.free = d.free[:0]
	if d.nfile > 0 {
		d.nfile = 0
		d.f.f.Truncate(0) // a file that stays long is written over
	}
}

// recursiveOrder resolves each ORDER BY term of b's body to an output column
// as any compound's is (resolveCompoundOrderIndex, resolveCompoundOrderBy in
// C), its arms resolved with b.selfRef set as recursiveCTECollations does,
// and keeps the term's own COLLATE beside it.
func (p *ReadOnlyPager) recursiveOrder(name string, b *cteBinding, cols []columnInfo, outer *compiler) (idx []int, coll []string, err error) {
	terms := b.recursive.orderTerms
	if len(terms) == 0 {
		return nil, nil, nil
	}
	saved := b.selfRef
	b.selfRef = &recSelfRef{cols: cols, expansionDepth: -1}
	p.cteSelfRefLive++
	defer func() { b.selfRef = saved; p.cteSelfRefLive-- }()
	defer p.enterCTEBodyScope(name, b)()
	if len(b.core.CTEs) > 0 {
		defer p.pushCTEScope(b.core.CTEs)()
	}
	// A second resolution of the arms' FROM: the view references it counts
	// are not new ones (compileCompound restores them the same way).
	views := make(map[string]int, len(p.viewRefCount))
	maps.Copy(views, p.viewRefCount)
	arms := p.resolveAllArmOutputsOuter(b.core, outerSchemaCtx(p, outer))
	p.viewRefCount = views
	if !arms[0].ok {
		return nil, nil, fmt.Errorf("%w: %w", errVDBEUnsupported, errCompoundOrderUnsupported)
	}
	names := make([]string, len(arms[0].outCols))
	for i, oc := range arms[0].outCols {
		names[i] = oc.name
	}
	for i := range arms {
		arms[i].trig, arms[i].outer, arms[i].compiled = enclosingTriggerCtx(outer), outer, true
	}
	for k, ot := range terms {
		j, err := resolveCompoundOrderIndex(ot.Expr, names, arms, k+1)
		if err != nil {
			return nil, nil, declineOrSemantic(err)
		}
		c, _ := topExprCollation(nil, ot.Expr)
		idx, coll = append(idx, j), append(coll, c)
	}
	return idx, coll, nil
}
