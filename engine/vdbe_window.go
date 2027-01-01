// WINDOW functions ("<fn>(...) OVER (...)") in the VDBE.
//
// The compiled scan runs the ordinary join/WHERE skeleton and appends every
// surviving row to a batch (OpWindowAppend); one OpWindowFinal then resolves
// the whole batch, since a window function is defined over a partition of the
// result, which exists only after the scan (the same shape as DISTINCT over
// GROUP BY, vdbe_group_distinct.go).
//
// Per window function, windowFinal:
//
//  1. partitions the batch by PARTITION BY (compareValues equality, NULLs
//     together, as GROUP BY);
//  2. orders each partition by the spec's ORDER BY, stably, so ties keep scan
//     order (as SQLite's sorter does);
//  3. walks each partition assigning values, honoring peer groups where the
//     function's definition requires.
//
// The default frame is SQLite's: with an ORDER BY, RANGE BETWEEN UNBOUNDED
// PRECEDING AND CURRENT ROW; without, the whole partition. Explicit frames are
// in vdbe_window_frame.go.
package engine

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"sort"
)

// windowCall is one "<fn>(...) OVER (...)" call site in the select list,
// paired with the window it is computed over. idx is its position in
// windowPlan.calls, which is also its slot in evalCtx.windowVals -- what the
// windowResultExpr placeholder left behind by rewriteWindowCalls reads.
type windowCall struct {
	name     string // lower-cased function name
	written  string // the name as spelled, which diagnostics echo
	args     []Expr
	distinct bool
	star     bool // "count(*) OVER (...)" -- carried so planAggregateCall sees aggCountStar
	filter   Expr // FILTER (WHERE ...) modifier, applied per row by aggItem.step
	spec     *WindowSpec

	// The batch-entry COLUMNS holding this call's lowered OPERANDS, one per
	// spec.PartitionBy / spec.OrderBy / args entry, and -1 for an operand the
	// compiler left un-lowered. They are what makes the window machinery read
	// values instead of evaluating expressions: C SQLite appends every
	// one of these to its generated sub-select's expression list
	// (sqlite3WindowRewrite, window.c:1029-1047) and reads them back with
	// OP_Column (window.c:1681/:1952/:1975). See planWindowOperands
	// (vdbe_window_codegen.go) for what is lowered and what is not.
	partCols  []int
	orderCols []int
	argCols   []int

	// filterCol is the batch-entry column holding this call's FILTER (WHERE
	// ...) condition, or -1. SQLite appends a window function's FILTER to the
	// same sub-select expression list its arguments go into
	// (window.c:1049-1051) and reads it back with OP_Column right before the
	// step (window.c:1694), so it is an operand like any other.
	filterCol int

	// The 1-BIASED registers holding this call's frame-bound offsets, or 0
	// when the bound carries none -- SQLite's regStart/regEnd, coded once by
	// sqlite3ExprCode (window.c:2940/:2944). See planWindowFrameOffsets.
	startOffReg int
	endOffReg   int

	// stepArgs is the compiled program for a SUBTYPE aggregate's ARGUMENTS --
	// the one operand family SQLite deliberately does not buffer, re-coding it
	// at STEP time instead (pWin->bExprArgs, window.c:1041-1044 and :1728-1745).
	// nil for every other call, and for one this compiler could not lower; see
	// compileWindowStepArgs (vdbe_window_codegen.go) and windowAggregate, its
	// only caller.
	stepArgs *windowProjection
}

// funcExpr rebuilds the call's FuncExpr for isAggregateCall/planAggregateCall.
func (w windowCall) funcExpr() FuncExpr {
	return FuncExpr{Name: w.name, Args: w.args, Distinct: w.distinct, Star: w.star, Filter: w.filter}
}

// atCol is cols[j], or -1 when the compiler left that operand un-lowered (or
// never reached it at all).
func atCol(cols []int, j int) int {
	if j >= 0 && j < len(cols) {
		return cols[j]
	}
	return -1
}

func (w windowCall) partCol(j int) int  { return atCol(w.partCols, j) }
func (w windowCall) orderCol(j int) int { return atCol(w.orderCols, j) }
func (w windowCall) argCol(j int) int   { return atCol(w.argCols, j) }

// windowPlan is the OpWindowFinal P4 payload: everything needed to turn the
// collected batch into the query's result rows.
type windowPlan struct {
	// tail: the select is a co-routine of a reader that may stop before its
	// end (SelectStmt.nthTail), so an nth_value check failing on a row the
	// window code returns is the reader's error on reaching that row
	// (windowTailErr), not the select's.
	tail    bool
	rowsOut bool // SelectStmt.rowsOut
	scopes  []tableScope
	nCols   int // width of the [cols..] block in each batch entry
	nRowids int // number of trailing rowid slots (one per joined table)
	// nOps is the width of the OPERAND block that follows the rowids in each
	// batch entry: one column per lowered PARTITION BY / ORDER BY key and per
	// lowered window-function argument (planWindowOperands,
	// vdbe_window_codegen.go). This is SQLite's pMWin->nBufferCol tail -- the
	// operands sqlite3WindowRewrite appends to its sub-select's expression
	// list (window.c:1029-1047) so the window code can read them with
	// OP_Column instead of evaluating anything.
	nOps  int
	calls []windowCall
	outs  []Expr // select-list expressions, window calls already rewritten
	// Outer ORDER BY, evaluated over the same per-row context as outs (so it
	// may itself reference a window function, already rewritten).
	orderExprs []Expr
	// orderOrdinal[i] is the 0-based OUTPUT column an ORDER BY ordinal names,
	// or -1 when term i is an ordinary expression (orderExprs[i]).
	orderOrdinal []int
	// orderTerms keeps each ORDER BY term as written, for collation lookup.
	orderTerms []OrderTerm
	orderDesc  []bool
	orderNulls []NullsOrder
	limit      *int64
	offset     *int64
	distinct   bool
	// subLimit is SelectStmt.winSubLimit: the rows kept of the batch once
	// sorted by the keys of calls[subLimitCall], C's innermost window.
	subLimit     *int64
	subLimitCall int
	// subLimitStrict: the order the rows arrive in is not known to be C's,
	// and rows that tie across the cut are declined unless identical.
	subLimitStrict bool
	// distinctColls is the collation SELECT DISTINCT dedups each output column
	// under, or nil when all are BINARY (OpDistinct's and OpGroup's convention),
	// computed by distinctCollations (vdbe_scan.go).
	//
	// C builds the dedup index's KeyInfo from the outer expression list
	// (select.c:8269), after sqlite3WindowRewrite has turned each outer column into
	// a TK_COLUMN on the sub-select's ephemeral table (window.c:805-819), whose
	// columns carry the source expression's collation (select.c:2426-2429), read
	// back by sqlite3ExprCollSeq (expr.c:262). So the rewrite is
	// collation-transparent, and topExprCollation's rule applies. Over "c TEXT
	// COLLATE NOCASE" holding apple/APPLE/pear/PEAR/fig/Fig/date:
	//
	//	SELECT DISTINCT c, count(*) OVER () FROM w           -- 4 rows
	//	SELECT DISTINCT c, count(*) OVER () FROM w LIMIT 2   -- apple,pear
	//
	// (a duplicate surviving the dedup would also consume a LIMIT slot).
	distinctColls []string

	// projExprs is THE list windowFinal projects per batch row: outs, then
	// every orderExprs entry that is not nil (an ORDER BY term naming an output
	// ORDINAL or ALIAS takes its value from the projected row instead). ONE
	// list, built once, with the compiled program (proj) as its only consumer.
	// Keeping it one list is what makes "which expressions a row projects, and
	// in what order" a single fact rather than two that could disagree (an
	// expression can fail).
	//
	// projOrder[j] is where ORDER BY term j's value lands in that list, or -1
	// when orderOrdinal[j] names an output column instead.
	projExprs []Expr
	projOrder []int
	// projLifts are the column references the COMPILED projection BUFFERED as
	// batch operand columns 0..len-1, in that column order: names of a query
	// ENCLOSING this one, which no register of this query's own row can hold
	// (windowBufCols, vdbe_window_codegen.go). planWindowOperands puts them at
	// the FRONT of the operand block, so those column numbers are the ones the
	// compiled program was built against.
	//
	// A lift that fails to compile in the scan body FAILS THE STATEMENT
	// (emitWindowOperands): the compiled projection reads these columns by
	// number and there is nothing else that can compute them.
	projLifts []Expr
	// projLiftReads[i] is how the batch stores projLifts[i]'s MEM_IntReal
	// (windowBufCols.reads).
	projLiftReads []uint8
	// levelRuns is windowIntReals.runs, where the database can hold a
	// MEM_IntReal: nothing else makes a key compute differently one
	// sub-select down, and sorting by it again is then the same order.
	levelRuns []bool
	// pinRuns: C's innermost sub-select takes its ORDER BY as delivered
	// through a pinned term that converts the column (wherePathPinConverts),
	// so that window's partitions and peers are runs of the rows as they
	// arrive, which is backward where pinRev. pinSorts: it takes only the
	// PARTITION BY so, and its sorter sorts each run by the ORDER BY.
	pinRuns, pinRev, pinSorts bool
	// levelHeads, levelOf, levelAlso and levelsKnown are windowBatchLevels.
	levelHeads, levelOf, levelAlso []int
	levelsKnown                    bool
	// subSort orders the batch ahead of every window, by the ORDER BY C's
	// flattener moved onto the innermost sub-select (windowMovedOrder).
	subSort *windowCall
	// tiesArriveAsC: rows the windows leave tied arrived in C's order, where
	// only the statement's LIMIT asks (windowGroupsArriveAsC).
	tiesArriveAsC bool
	// orderDropped: sqlite3WindowRewrite dropped the statement's ORDER BY.
	orderDropped bool
	// projNQL/projNQLKnown are the nQueryLoop the projection compiles under:
	// the window query's own pre-loop value (compileScanWindow).
	projNQL      logEst
	projNQLKnown bool
	// proj is the COMPILED projection, and is never nil for a plan
	// compileScanWindow built -- compileWindowProjection is total
	// (vdbe_window_codegen.go), and windowFinal dereferences this.
	proj *windowProjection
	// orderStrict is armed by compileScanWindow when the order rows ARRIVE in
	// the batch is not provably C SQLite's -- see window_peer_order.go,
	// which owns the whole guard, and which windowPeerAmbiguous then turns
	// into an actual decline only for the rows that really did tie.
	orderStrict bool
	// loopOnlyStrict narrows that: orderStrict is set and the ONE thing left
	// unproven is which order the join loops are nested in, every source's own
	// access path having been proved. That is the case windowPeerLoopImmune
	// can still answer at run time from the rows themselves.
	loopOnlyStrict bool
	// tiesNotC is set where the rows are known to arrive in another order
	// than C's (winSubReordered): a tie the projection can tell apart
	// declines, whatever the window reads of it.
	tiesNotC bool
	// peerSlots is the batch-entry slots the guard compares two peers on, nil
	// for all of them (windowPeerSlots).
	peerSlots []int
	// srcColOfs is the prefix-sum of each source's column count within the
	// [cols..] block, len(srcs)+1 long, so srcColOfs[i]:srcColOfs[i+1] is
	// source i's own slice of a batch entry and nCols+i is its rowid slot.
	// windowPeerLoopImmune is the only reader.
	srcColOfs []int
}

// rewriteWindowCalls replaces every "... OVER ..." call in e with a
// windowResultExpr placeholder, appending each call to *calls. The returned
// tree is evaluated per row against an evalCtx whose windowVals holds the
// precomputed value for each call.
//
// Window calls are matched by IDENTITY of call site, not by structure: two
// textually identical calls get two slots. That costs one redundant
// computation and can never be wrong, whereas de-duplicating would have to
// prove the specs equivalent too.
func rewriteWindowCalls(e Expr, calls *[]windowCall) Expr {
	rw := func(x Expr) Expr { return rewriteWindowCalls(x, calls) }
	switch x := e.(type) {
	case nil:
		return nil
	case FuncExpr:
		if x.Over != nil {
			idx := len(*calls)
			*calls = append(*calls, windowCall{
				name: r33sFoldIdent(x.Name), written: x.callName(), args: x.Args, distinct: x.Distinct, star: x.Star, filter: x.Filter, spec: x.Over,
			})
			return windowResultExpr{idx: idx}
		}
		out := x
		out.Args = make([]Expr, len(x.Args))
		for i, a := range x.Args {
			out.Args[i] = rw(a)
		}
		return out
	case UnaryExpr:
		x.X = rw(x.X)
		return x
	case BinaryExpr:
		x.L, x.R = rw(x.L), rw(x.R)
		return x
	case IsNullExpr:
		x.X = rw(x.X)
		return x
	case InExpr:
		x.X = rw(x.X)
		for i, it := range x.List {
			x.List[i] = rw(it)
		}
		return x
	case BetweenExpr:
		x.X, x.Lo, x.Hi = rw(x.X), rw(x.Lo), rw(x.Hi)
		return x
	case LikeExpr:
		x.X, x.Pattern, x.Escape = rw(x.X), rw(x.Pattern), rw(x.Escape)
		return x
	case GlobExpr:
		x.X, x.Pattern = rw(x.X), rw(x.Pattern)
		return x
	case CollateExpr:
		x.X = rw(x.X)
		return x
	case CastExpr:
		x.X = rw(x.X)
		return x
	case CaseExpr:
		x.Base = rw(x.Base)
		whens := make([]WhenClause, len(x.Whens))
		for i, w := range x.Whens {
			whens[i] = WhenClause{When: rw(w.When), Then: rw(w.Then)}
		}
		x.Whens = whens
		x.Else = rw(x.Else)
		return x
	default:
		return e
	}
}

// windowOperand reads one batch row's operand (a PARTITION BY / ORDER BY key
// or a positional function's argument) from batch-entry column col, as C
// reads every buffered operand with OP_Column (window.c:1029-1047; :1681,
// :1952, :1975). Nothing in the window code evaluates an expression.
//
// An operand the compiler could not lower is declined at compile time
// (planWindowOperands, emitWindowOperands). Out of range is an error, never a
// panic: every operand column is written for every row, so a short entry is
// an internal inconsistency.
func (m *vdbe) windowOperand(plan *windowPlan, batch *windowRows, ri, col int) (Value, error) {
	i := plan.nCols + plan.nRowids + col
	if w := batch.width(ri); col < 0 || i < 0 || i >= w {
		return Value{}, fmt.Errorf("vdbe: window operand column %d is outside a %d-value batch entry", col, w)
	}
	return batch.at(ri, i), nil
}

// windowRowCtx builds the evalCtx for one batch entry, splitting it into its
// column block and per-table rowids exactly like aggRowSplit does for the
// aggregate opcodes. The operand block planWindowOperands appends after the
// rowids is deliberately outside both slices: it is read by column
// (windowOperand), never resolved by name.
func (p *windowPlan) windowRowCtx(m *vdbe, entry []Value, winVals []Value) *evalCtx {
	return &evalCtx{
		tables:     p.scopes,
		vals:       entry[:p.nCols],
		rowids:     entry[p.nCols : p.nCols+p.nRowids],
		windowVals: winVals,
		outer:      m.outer,
		pager:      m.pager,
		params:     m.params,
	}
}

// windowRowCtxs hands out the windowRowCtx acc's step of a batch row runs
// with. The only thing a step reads from its context's row is a collation
// resolved against it, once per accumulator (aggItem.rowCollationPending),
// and only a RIGHT or FULL join's USING column makes that depend on the row
// (resolveCoalesceChain). So the row's columns and rowids are decoded only
// while acc may still resolve one over such a join; otherwise the one shared
// context keeps whichever row it last held. An aggregate with an ORDER BY
// keeps the context its collations resolved against for the replay at
// finalize (aggItem.obBuffer), so that one gets a context and a row of its
// own.
type windowRowCtxs struct {
	m     *vdbe
	plan  *windowPlan
	batch *windowRows
	vals  [][]Value
	ctx   *evalCtx
	buf   []Value
	// rowFree: no scope has a coalesce fallback, so no collation depends on
	// the row it is resolved against.
	rowFree bool
}

func newWindowRowCtxs(m *vdbe, plan *windowPlan, batch *windowRows, vals [][]Value) windowRowCtxs {
	w := windowRowCtxs{m: m, plan: plan, batch: batch, vals: vals, rowFree: true}
	for _, sc := range plan.scopes {
		if sc.coalesceFallback != nil {
			w.rowFree = false
		}
	}
	return w
}

func (w *windowRowCtxs) at(ri int, acc *aggItem) *evalCtx {
	p := w.plan
	n := p.nCols + p.nRowids
	pending := acc.rowCollationPending()
	switch {
	case pending && acc.orderBy != nil:
		if w.rowFree {
			return p.windowRowCtx(w.m, w.batch.headRow(n), w.vals[ri])
		}
		var row []Value
		return p.windowRowCtx(w.m, w.batch.rangeInto(ri, 0, n, &row), w.vals[ri])
	case w.ctx == nil && w.rowFree:
		// Any row will do, and row 0 is decoded once for the whole batch.
		w.ctx = p.windowRowCtx(w.m, w.batch.headRow(n), w.vals[ri])
	case w.ctx == nil:
		w.ctx = p.windowRowCtx(w.m, w.batch.rangeInto(ri, 0, n, &w.buf), w.vals[ri])
	case pending && !w.rowFree:
		entry := w.batch.rangeInto(ri, 0, n, &w.buf)
		w.ctx.vals = entry[:p.nCols]
		w.ctx.rowids = entry[p.nCols:n]
	}
	w.ctx.windowVals = w.vals[ri]
	return w.ctx
}

// projectWindowRow computes one batch row's projection (plan.projExprs: the
// outer select list, then each ORDER BY term that is not an output ordinal) by
// running the compiled program. compileWindowProjection is total, so there is
// always one.
func (m *vdbe) projectWindowRow(plan *windowPlan, pm *vdbe, batch *windowRows, ri int, winVals []Value) ([]Value, error) {
	if plan.proj.winOnly {
		// The row is its window values, which nothing changes once they are
		// computed, so it is that row's slice of them.
		return winVals, nil
	}
	return plan.proj.run(pm, batch, ri, winVals, m.recAlloc(len(plan.proj.resultReg)))
}

// windowFinal resolves the collected batch into the query's result rows.

// windowLevels returns, for each distinct window spec, the index in calls of
// the first call using it, in first-appearance order (select list, then ORDER
// BY), the order SQLite's resolver links them in. Call indices rather than
// specs, because a level needs that call's lowered key columns
// (partCols/orderCols).
//
// sqlite3WindowLink links a window into the SELECT's list only if it is first
// or identical to the head; any other spec is lifted by
// selectWindowRewriteExprCb into the generated sub-select, which runs its own
// sqlite3WindowRewrite. So N distinct specs are N nested window queries, the
// first-written outermost (see computeWindowLevels).
func windowLevels(calls []windowCall) []int {
	var levels []int
	for ci, c := range calls {
		seen := false
		for _, li := range levels {
			// Two calls that BOTH omit a spec share the nil pointer, which the
			// identity test catches; sameWindowSpec deliberately declines a
			// nil operand.
			if s := calls[li].spec; s == c.spec || sameWindowSpec(s, c.spec) {
				seen = true
				break
			}
		}
		if !seen {
			levels = append(levels, ci)
		}
	}
	return levels
}

// windowExecLevels is windowLevels with a level per class of
// sqlite3WindowCompare, which tells two windows of the same keys apart by
// their frames (windowFrameOfC): lag() and first_value() over one ORDER BY
// are two nested sub-selects, and a window written between them runs over
// the rows as the inner one sorted them. of[ci] is call ci's level.
func windowExecLevels(calls []windowCall) (levels, of []int) {
	of = make([]int, len(calls))
	for ci := range calls {
		c := &calls[ci]
		at := -1
		for k, li := range levels {
			h := &calls[li]
			if h.spec != c.spec && !sameWindowSpec(h.spec, c.spec) {
				continue
			}
			fh, okh := windowFrameOfC(h)
			fc, okc := windowFrameOfC(c)
			if okh && okc && (fh.mode != fc.mode || fh.start.Type != fc.start.Type || fh.end.Type != fc.end.Type || fh.exclude != fc.exclude) {
				continue
			}
			at = k
			break
		}
		if at < 0 {
			at = len(levels)
			levels = append(levels, ci)
		}
		of[ci] = at
	}
	return levels, of
}

// computeWindowLevels fills vals[row][call] and returns the order rows are
// emitted in. It walks the levels innermost first: each level partitions and
// orders the rows as the level below left them, computes its calls, and
// passes its order outward. Over t(a,k,z)=(1,9,'c'),(2,9,'a'),(3,9,'b') (k
// tied):
//
//	SELECT a, sum(a) OVER (ORDER BY k ROWS 1 PRECEDING),
//	          count(*) OVER (ORDER BY z)              FROM t
//	  -> (2,2,1), (3,5,2), (1,4,3)
//
// so the outer sum() runs over the inner level's z order, which changes its
// values. Swapping the two calls gives (2,1,3), (3,2,5), (1,3,1).
//
// Each level's partitions come out in PARTITION BY key order, since the
// sub-select is ordered by PARTITION BY then ORDER BY: "SELECT b, sum(a) OVER
// (PARTITION BY a%2 ORDER BY a) FROM t" over (1,A)(2,B)(3,C)(3,D)(5,E)(7,F)
// emits B first.
//
// The levels are C's window classes where those are known
// (windowBatchLevels): two windows of the same keys whose frames differ are
// two levels, and one written between them sorts the rows the inner one
// delivered, which the outer one then sees tied in that order.
func (m *vdbe) computeWindowLevels(plan *windowPlan, batch *windowRows, vals [][]Value) ([]int, error) {
	order := make([]int, batch.len())
	for i := range order {
		order[i] = i
	}
	order, err := m.windowSubLimit(plan, batch, vals, order)
	if err != nil {
		return nil, err
	}
	levels, levelOf, also := plan.levelHeads, plan.levelOf, plan.levelAlso
	strict := plan.orderStrict || !plan.levelsKnown
	// The innermost window has no keys where the batch is sorted first
	// (windowMovedOrder): its rows come in that order, and the ones that sort
	// leaves tied are the ones whose order is the scan's.
	sortAmbiguous := false
	if plan.subSort != nil {
		parts, peers, err := m.partitionAndOrder(plan, *plan.subSort, batch, vals, order, false, false)
		if err != nil {
			return nil, err
		}
		if strict {
			if sortAmbiguous, err = m.windowPeerAmbiguous(plan, *plan.subSort, parts, peers, batch, vals); err != nil {
				return nil, err
			}
		}
		order = order[:0]
		for _, part := range parts {
			order = append(order, part...)
		}
	}
	// copies[ci] is call ci as the class of its ORDER BY copy computed it.
	var copies map[int][]Value
	for li := len(levels) - 1; li >= 0; li-- {
		lvl := plan.calls[levels[li]]
		runs := li < len(plan.levelRuns) && plan.levelRuns[li]
		if plan.pinRuns && li == len(levels)-1 {
			if plan.pinRev {
				slices.Reverse(order)
			}
			runs = true
		}
		runParts := plan.pinSorts && li == len(levels)-1
		parts, peers, err := m.partitionAndOrder(plan, lvl, batch, vals, order, runs, runParts)
		if err != nil {
			return nil, err
		}
		// The PEER-ORDER guard (window_peer_order.go). Asked per LEVEL,
		// because a level's peer groups are what its own calls read, and
		// asked only when the compiler could not prove the arrival order --
		// windowPeerEnds is O(n) per partition and an unarmed plan must not
		// pay for it.
		peerAmbiguous := false
		if strict {
			if plan.subSort != nil && li == len(levels)-1 {
				peerAmbiguous = sortAmbiguous
			} else if peerAmbiguous, err = m.windowPeerAmbiguous(plan, lvl, parts, peers, batch, vals); err != nil {
				return nil, err
			}
			if peerAmbiguous && (plan.tiesNotC || (plan.limit != nil || plan.offset != nil) && !plan.tiesArriveAsC) {
				// Which rows of a tie the LIMIT shows is their order, as is
				// the order a tie comes out in.
				return nil, errWindowPeerOrder(lvl.name)
			}
		}
		for ci, call := range plan.calls {
			copyHere := ci < len(also) && also[ci] == li
			if call.spec != nil && levelOf[ci] != li && !copyHere {
				continue
			}
			if err := m.computeWindowCall(plan, call, ci, parts, peers, batch, vals, peerAmbiguous); err != nil {
				return nil, err
			}
			clearWindowCallSubtype(call.name, ci, parts, vals)
			switch {
			case copyHere:
				col := make([]Value, len(vals))
				for ri := range vals {
					col[ri] = vals[ri][ci]
				}
				if copies == nil {
					copies = map[int][]Value{}
				}
				copies[ci] = col
			case copies[ci] != nil:
				// The ORDER BY sorts by the copy and the row shows this one.
				for ri := range vals {
					if !valueExactEqual(copies[ci][ri], vals[ri][ci]) {
						return nil, fmt.Errorf("%w: ORDER BY of a window function's result column whose copy one sub-select down computes another value", errVDBEUnsupported)
					}
				}
			}
		}
		if !runs && !runParts {
			if perr := m.sortPartitionsByKey(plan, lvl, parts, batch, vals); perr != nil {
				return nil, perr
			}
		}
		next := make([]int, 0, batch.len())
		for _, part := range parts {
			next = append(next, part...)
		}
		if len(next) != len(order) {
			return nil, fmt.Errorf("%w: window partitioning lost rows", errVDBEUnsupported) // defensive: never emit a partial batch
		}
		order = next
	}
	return order, nil
}

// windowBatchLevels is the levels computeWindowLevels runs, outermost first:
// heads[k] is a call of level k's window and of[ci] the level whose value
// call ci shows. They are C's window classes (windowLayout) where those are
// known. also[ci] is a second level computing ci, or -1: the class of the copy
// an ORDER BY term standing for its result column sorts by, where the row
// shows the statement's own. known is false where the nest is not C's for
// certain, and rows a level leaves tied then decline.
func windowBatchLevels(plan *windowPlan) (heads, of, also []int, known bool) {
	lay := windowLayoutOf(plan)
	if !lay.ok || lay.n == 0 || len(lay.headIdx) != lay.n {
		heads, of = windowExecLevels(plan.calls)
		return heads, of, nil, len(heads) <= 1
	}
	also = make([]int, len(plan.calls))
	for ci := range also {
		also[ci] = -1
		if c := lay.copyClass[ci]; c >= 0 && c != lay.class[ci] {
			also[ci] = c
		}
	}
	return lay.headIdx, lay.class, also, true
}

// sortPartitionsByKey orders whole partitions by their own PARTITION BY key,
// ascending under each key expression's collating sequence -- see
// computeWindowLevels, which is the only caller (the VALUES a window computes
// never depend on partition order, only the emitted ROW order does).
func (m *vdbe) sortPartitionsByKey(plan *windowPlan, lvl windowCall, parts [][]int, batch *windowRows, vals [][]Value) error {
	spec := lvl.spec
	if spec == nil || len(spec.PartitionBy) == 0 || len(parts) < 2 {
		return nil
	}
	colls := m.windowKeyCollations(plan, spec.PartitionBy, batch, vals)
	keys := make([][]Value, len(parts))
	for i, part := range parts {
		ri := part[0] // every row of a partition shares its key by construction
		k := make([]Value, len(spec.PartitionBy))
		for j := range spec.PartitionBy {
			v, err := m.windowOperand(plan, batch, ri, lvl.partCol(j))
			if err != nil {
				return err
			}
			k[j] = v
		}
		keys[i] = k
	}
	idx := make([]int, len(parts))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		return compareIndexRec(keys[idx[a]], keys[idx[b]], colls, nil, m.encoding()) < 0
	})
	sorted := make([][]int, len(parts))
	for i, j := range idx {
		sorted[i] = parts[j]
	}
	copy(parts, sorted)
	return nil
}

// sameWindowSpec reports whether two window specs are the SAME sort order for
// windowLevels' purposes: structurally identical PARTITION BY / ORDER BY
// expressions and directions. Frame differences do not affect the sort; the
// batch still computes two frames C tells apart at a level each
// (windowExecLevels). Structural
// equality is deliberately conservative -- two specs it cannot prove equal just
// become two levels sorting by the same keys, which a stable sort makes
// idempotent.
func sameWindowSpec(a, b *WindowSpec) bool {
	if a == nil || b == nil {
		return false
	}
	if len(a.PartitionBy) != len(b.PartitionBy) || len(a.OrderBy) != len(b.OrderBy) {
		return false
	}
	for i := range a.PartitionBy {
		if !reflect.DeepEqual(a.PartitionBy[i], b.PartitionBy[i]) {
			return false
		}
	}
	for i := range a.OrderBy {
		if a.OrderBy[i].Desc != b.OrderBy[i].Desc || a.OrderBy[i].Nulls != b.OrderBy[i].Nulls {
			return false
		}
		if !reflect.DeepEqual(a.OrderBy[i].Expr, b.OrderBy[i].Expr) {
			return false
		}
	}
	return true
}

// windowTailErr is a window select's error that its reader meets only after
// the rows before it: windowFinal returns it for a windowPlan.tail select, and
// a cursor over the select's rows raises err when asked for the row after the
// last of rows (vdbeCursor.streamErrPending). Anything else reads it as err.
type windowTailErr struct {
	rows [][]Value
	err  error
}

func (e *windowTailErr) Error() string { return e.err.Error() }
func (e *windowTailErr) Unwrap() error { return e.err }

func (m *vdbe) windowFinal(plan *windowPlan) ([][]Value, error) {
	batch := m.windowBatch
	if batch == nil {
		batch = &windowRows{}
	}
	m.windowLazyErr = nil
	n := batch.len()
	vals := make([][]Value, n) // vals[row][call]
	nc := len(plan.calls)
	flat := make([]Value, n*nc)
	for i := range vals {
		vals[i] = flat[i*nc : (i+1)*nc : (i+1)*nc]
	}

	// C SQLite emits rows in the WINDOW's own sort order -- it computes the
	// window over a sorter and reads that sorter back -- so "SELECT x, count(*)
	// OVER (ORDER BY x) FROM t1" comes out x-ascending even though the query
	// never says so. Verified directly against C SQLite (window1.test).
	// computeWindowLevels does that per NESTING LEVEL, which is also what
	// decides each level's values; a top-level ORDER BY below then re-sorts
	// STABLY on top of it, so the emit order still breaks that ORDER BY's ties
	// exactly as SQLite's sorter does.
	emitOrder, eerr := m.computeWindowLevels(plan, batch, vals)
	if eerr != nil {
		return nil, eerr
	}

	pm := plan.proj.machine(m)
	if len(plan.orderExprs) == 0 && !plan.distinct && len(m.windowLazyErr) == 0 {
		start, end := limitOffsetRange(len(emitOrder), plan.limit, plan.offset)
		out := make([][]Value, 0, end-start)
		for k, i := range emitOrder {
			proj, err := m.projectWindowRow(plan, pm, batch, i, vals[i])
			if err != nil {
				return nil, err
			}
			if k >= start && k < end {
				out = append(out, proj[:len(plan.outs):len(plan.outs)])
			}
		}
		return out, nil
	}

	// Project the select list per row, then order/dedup/slice.
	type outRow struct {
		out   []Value
		order []Value
		seq   int
	}
	rows := make([]outRow, 0, n)
	for _, i := range emitOrder {
		proj, err := m.projectWindowRow(plan, pm, batch, i, vals[i])
		if err != nil {
			return nil, err
		}
		o := proj[:len(plan.outs):len(plan.outs)]
		var ok []Value
		if len(plan.orderExprs) > 0 {
			ok = make([]Value, len(plan.orderExprs))
			for j := range plan.orderExprs {
				if plan.projOrder[j] < 0 {
					ok[j] = o[plan.orderOrdinal[j]]
					continue
				}
				ok[j] = proj[plan.projOrder[j]]
			}
		}
		rows = append(rows, outRow{out: o, order: ok, seq: i})
	}

	// windowLazyErr needs the rows in the order the window code returned
	// them, ahead of the dedup below, which compacts rows in place.
	var returned []outRow
	if len(m.windowLazyErr) > 0 {
		returned = append(returned, rows...)
	}
	if plan.distinct {
		kept := rows[:0]
		for _, r := range rows {
			dup := false
			for _, k := range kept {
				// keysEqualGrouping, not keysEqual: DISTINCT compares under
				// each output column's own collating sequence. See
				// windowPlan.distinctColls for C's KeyInfo (select.c:8269) and
				// for the wrong answers a BINARY dedup produced here.
				if keysEqualGrouping(k.out, r.out, plan.distinctColls, m.encoding()) {
					dup = true
					break
				}
			}
			if !dup {
				kept = append(kept, r)
			}
		}
		rows = kept
	}

	if len(plan.orderExprs) > 0 && !plan.orderDropped {
		// Each ORDER BY term compares under its own COLLATING SEQUENCE, the
		// same rule an ordinary (window-free) ORDER BY follows: with
		// "color TEXT COLLATE NOCASE", "... FROM fruits ORDER BY color" is
		// green, RED, yellow, YELLOW (window9.test 1.5, verified directly),
		// not the BINARY order this path used to produce.
		orderColls := m.outerOrderCollations(plan, batch, vals)
		sort.SliceStable(rows, func(i, j int) bool {
			a, b := rows[i].order, rows[j].order
			for k := range a {
				ot := OrderTerm{Desc: plan.orderDesc[k], Nulls: plan.orderNulls[k]}
				less, equal := orderTermLess(ot, a[k], b[k], atOrEmpty(orderColls, k), m.encoding())
				if equal {
					continue
				}
				return less
			}
			return false
		})
	}

	start, end := limitOffsetRange(len(rows), plan.limit, plan.offset)
	if len(m.windowLazyErr) > 0 && plan.tail && windowOuterOrderDropped(plan) {
		// A co-routine of its reader (windowPlan.tail): the rows before the
		// first one whose check fails reach the reader, and the reader meets
		// the error only when it asks for that one.
		var kept [][]Value
		var out [][]Value
		for _, r := range returned {
			if len(kept) >= end {
				return out, nil
			}
			if err := m.windowLazyErr[r.seq]; err != nil {
				return nil, &windowTailErr{rows: out, err: err}
			}
			if plan.distinct && slices.ContainsFunc(kept, func(k []Value) bool {
				return keysEqualGrouping(k, r.out, plan.distinctColls, m.encoding())
			}) {
				continue
			}
			kept = append(kept, r.out)
			if len(kept) > start {
				out = append(out, r.out)
			}
		}
		return out, nil
	}
	if len(m.windowLazyErr) > 0 {
		// The rows C's window code returned: all of them when a sorter or a
		// DISTINCT follows it, else only those up to the LIMIT (OFFSET rows
		// included -- they are returned, then skipped).
		reached := returned
		if windowOuterOrderDropped(plan) {
			// Up to the row that fills the LIMIT: under DISTINCT, the
			// end-th row the dedup kept.
			n := 0
			var kept [][]Value
			for i, r := range returned {
				if n >= end {
					reached = returned[:i]
					break
				}
				if plan.distinct && slices.ContainsFunc(kept, func(k []Value) bool {
					return keysEqualGrouping(k, r.out, plan.distinctColls, m.encoding())
				}) {
					continue
				}
				kept = append(kept, r.out)
				n++
			}
		}
		for _, r := range reached {
			if err := m.windowLazyErr[r.seq]; err != nil {
				return nil, err
			}
		}
	}
	out := make([][]Value, 0, end-start)
	for _, r := range rows[start:end] {
		out = append(out, r.out)
	}
	return out, nil
}

// windowOuterOrderDropped reports whether C runs this query without a sorter
// after the window code, so its rows leave in the window's own order and a
// LIMIT stops the window code early: there is no outer ORDER BY, or
// sqlite3WindowRewrite dropped it as a prefix of the window's PARTITION BY +
// ORDER BY (window.c:1003-1013, sqlite3ExprListCompare). Only for a single
// window: C opens more than one for specs that differ, frames included.
// Anything it cannot prove answers false, which reaches every row.
func windowOuterOrderDropped(plan *windowPlan) bool {
	if len(plan.calls) == 0 || len(plan.orderExprs) == 0 {
		return len(plan.orderExprs) == 0
	}
	spec := plan.calls[0].spec
	if spec == nil {
		return false
	}
	for _, c := range plan.calls[1:] {
		if c.spec != spec && !reflect.DeepEqual(c.spec, spec) {
			return false
		}
	}
	return windowOrderIsPrefix(plan, spec)
}

// windowOrderIsPrefix is whether the statement's ORDER BY is the beginning of
// spec's PARTITION BY and ORDER BY, the first window's, which is when
// sqlite3WindowRewrite drops it.
func windowOrderIsPrefix(plan *windowPlan, spec *WindowSpec) bool {
	if spec == nil || len(plan.orderExprs) == 0 {
		return false
	}
	type key struct {
		e     Expr
		desc  bool
		nulls NullsOrder
	}
	var sortKeys []key
	for _, e := range spec.PartitionBy {
		sortKeys = append(sortKeys, key{e: e})
	}
	for _, t := range spec.OrderBy {
		sortKeys = append(sortKeys, key{e: t.Expr, desc: t.Desc, nulls: t.Nulls})
	}
	if len(plan.orderTerms) != len(plan.orderExprs) || len(plan.orderTerms) > len(sortKeys) {
		return false
	}
	for i, t := range plan.orderTerms {
		e := t.Expr
		if plan.orderOrdinal[i] >= 0 {
			if plan.orderOrdinal[i] >= len(plan.outs) {
				return false
			}
			e = plan.outs[plan.orderOrdinal[i]]
		}
		k := sortKeys[i]
		if t.Desc != k.desc || t.Nulls != k.nulls || !plan.sameSortKey(e, k.e) {
			return false
		}
	}
	return true
}

// sameSortKey is sqlite3ExprCompare (expr.c) between an outer ORDER BY term
// and a window sort key, both resolved: two column references are the same
// when they name one column of one FROM item, however each is spelled (the
// TK_COLUMN arm compares iTable and iColumn, not the written qualifier), so
// "ORDER BY w.id" repeats "OVER (ORDER BY id)" over FROM w. Anything else is
// compared as written.
func (plan *windowPlan) sameSortKey(a, b Expr) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	ca, okA := a.(ColumnExpr)
	cb, okB := b.(ColumnExpr)
	if !okA || !okB {
		return false
	}
	sa, ia, okA := plan.columnIdentity(ca)
	sb, ib, okB := plan.columnIdentity(cb)
	return okA && okB && sa == sb && ia == ib
}

// columnIdentity resolves a plain column reference against the window
// query's FROM items: the item and the column it names. ok is false for
// anything it does not settle -- a rowid, a USING column, a name two items
// carry, a qualifier naming another database -- which answers "not the same".
func (plan *windowPlan) columnIdentity(c ColumnExpr) (scope, col int, ok bool) {
	if !reflect.DeepEqual(c, ColumnExpr{Schema: c.Schema, Qualifier: c.Qualifier, Name: c.Name}) {
		return 0, 0, false
	}
	if c.Schema != "" && (c.Qualifier == "" || !equalFoldName(c.Schema, "main")) {
		return 0, 0, false
	}
	scope = -1
	for i := range plan.scopes {
		s := &plan.scopes[i]
		if s.unqualifiedHidden || len(s.coalesced) != 0 || len(s.coalesceFallback) != 0 {
			return 0, 0, false
		}
		if c.Qualifier != "" && !equalFoldName(s.name, c.Qualifier) {
			continue
		}
		if c.Schema != "" && s.dbIdx != 0 {
			return 0, 0, false
		}
		j, has := s.colIndex[r33sFoldIdent(c.Name)]
		if !has {
			continue
		}
		if scope >= 0 {
			return 0, 0, false
		}
		scope, col = i, j
	}
	return scope, col, scope >= 0
}

// orderTermExprs pulls the expressions out of a window spec's ORDER BY terms.
func orderTermExprs(terms []OrderTerm) []Expr {
	out := make([]Expr, len(terms))
	for i, t := range terms {
		out[i] = t.Expr
	}
	return out
}

// exprHasAggregate reports whether e's tree calls an aggregate function
// (window calls of their own excluded -- those are handled as nested windows,
// which this slice declines separately).
func exprHasAggregate(e Expr) bool {
	_, ok := firstBareAggregate(e)
	return ok
}

// firstBareAggregate is exprHasAggregate with the call itself, for the one
// caller that has to NAME it: C SQLite's "misuse of aggregate: %s()"
// (disallowAggregatesInOrderByCb, window.c:942-949) reports the offending
// function's own token.
func firstBareAggregate(e Expr) (FuncExpr, bool) {
	var found FuncExpr
	ok := false
	walkExprShallow(e, func(fc FuncExpr) bool {
		if fc.Over == nil && isAggregateCall(fc) {
			found, ok = fc, true
		}
		return !ok
	})
	return found, ok
}

// outputAliasIndex returns the 0-based output column a bare ORDER BY name
// refers to by ALIAS, or -1. Only an unqualified name can be an alias, and a
// name that also resolves as a source column would have been rewritten by the
// caller's own expression path, which runs first.
func outputAliasIndex(outCols []outputColumn, e Expr) int {
	col, ok := e.(ColumnExpr)
	if !ok || col.Qualifier != "" {
		return -1
	}
	for i, oc := range outCols {
		if equalFoldName(oc.name, col.Name) {
			return i
		}
	}
	return -1
}

// outerOrderCollations returns each OUTER ORDER BY term's effective collating
// sequence. An ordinal term ("ORDER BY 2") takes the collation of the OUTPUT
// expression it names -- exactly what an ordinary ORDER BY does -- and any
// other term is resolved as written. Resolved once against any row's scope.
func (m *vdbe) outerOrderCollations(plan *windowPlan, batch *windowRows, vals [][]Value) []string {
	if len(plan.orderTerms) == 0 || batch.len() == 0 {
		return nil
	}
	ctx := plan.windowRowCtx(m, batch.headRow(plan.nCols+plan.nRowids), vals[0])
	out := make([]string, len(plan.orderTerms))
	for i, ot := range plan.orderTerms {
		e := ot.Expr
		if plan.orderOrdinal[i] >= 0 {
			// The ordinal itself carries no collation; an explicit COLLATE on
			// the term does ("ORDER BY 2 COLLATE nocase"), and otherwise the
			// named output column's own applies.
			if name, ok := topExprCollation(ctx, e); ok {
				out[i] = name
				continue
			}
			if plan.orderOrdinal[i] < len(plan.outs) {
				e = plan.outs[plan.orderOrdinal[i]]
			}
		}
		if name, ok := topExprCollation(ctx, e); ok {
			out[i] = name
		}
	}
	return out
}

// partitionAndOrder groups the row indices in `order` by the spec's PARTITION
// BY keys (first-seen partition order, which only affects nothing observable --
// each partition is written back into its own rows' slots) and orders each
// partition by the spec's ORDER BY, stably.
//
// `order` is the sequence this level SEES its rows in, which is the previous
// (inner) level's emitted order rather than the raw scan order -- see
// computeWindowLevels. Both sorts here are STABLE, so that incoming order is
// what breaks a tie under this spec's own keys, exactly as it does for real
// SQLite's nested sub-selects.
//
// With an ORDER BY it also returns each partition's peer groups, found on the
// keys it sorted by (windowLevelPeers).
//
// runs: C dropped this window's sort (windowRawSorted). A partition is then a
// run of rows with one key, and its rows stay as they arrive. runParts: a
// partition is such a run, sorted by the ORDER BY (windowPlan.pinSorts).
func (m *vdbe) partitionAndOrder(plan *windowPlan, lvl windowCall, batch *windowRows, vals [][]Value, order []int, runs, runParts bool) ([][]int, *windowLevelPeers, error) {
	spec := lvl.spec
	if spec == nil {
		spec = &WindowSpec{}
	}
	keyOf := func(i int, exprs []Expr, cols []int) ([]Value, error) {
		if len(exprs) == 0 {
			return nil, nil
		}
		k := make([]Value, len(exprs))
		for j := range exprs {
			v, err := m.windowOperand(plan, batch, i, atCol(cols, j))
			if err != nil {
				return nil, err
			}
			k[j] = v
		}
		return k, nil
	}

	// PARTITION BY and ORDER BY both compare under each key expression's own
	// COLLATING SEQUENCE, not BINARY: over "CREATE TABLE fruits(name TEXT
	// COLLATE NOCASE, ...)" holding apple/APPLE/pear/PEAR,
	// "dense_rank() OVER (ORDER BY name)" is 1,1,2,2 -- 'apple' and 'APPLE'
	// are PEERS -- and the rows come out in that NOCASE order (window9.test,
	// verified directly). Derived once from any row's scope; an empty batch
	// needs none.
	var parts [][]int
	if len(spec.PartitionBy) == 0 && len(order) > 0 {
		parts = [][]int{slices.Clone(order)}
	}
	partColls := m.windowKeyCollations(plan, spec.PartitionBy, batch, vals)
	byKey := map[string]int{}
	var buf []byte
	var last string
	for _, i := range order {
		if len(spec.PartitionBy) == 0 {
			break
		}
		pk, err := keyOf(i, spec.PartitionBy, lvl.partCols)
		if err != nil {
			return nil, nil, err
		}
		buf = appendCollatedKeyBytes(buf[:0], pk, partColls, m.encoding())
		if runs || runParts {
			if len(parts) != 0 && string(buf) == last {
				parts[len(parts)-1] = append(parts[len(parts)-1], i)
				continue
			}
			last = string(buf)
			parts = append(parts, []int{i})
			continue
		}
		if j, seen := byKey[string(buf)]; seen {
			parts[j] = append(parts[j], i)
			continue
		}
		byKey[string(buf)] = len(parts)
		parts = append(parts, []int{i})
	}

	if len(spec.OrderBy) > 0 {
		orderExprs := make([]Expr, len(spec.OrderBy))
		for i, ot := range spec.OrderBy {
			orderExprs[i] = ot.Expr
		}
		orderColls := m.windowKeyCollations(plan, orderExprs, batch, vals)
		enc := m.encoding()
		type keyed struct {
			at  int
			row int
			k   []Value
		}
		nk := len(orderExprs)
		flat := make([]Value, 0, len(order)*nk)
		ks := make([]keyed, 0, len(order))
		peers := &windowLevelPeers{cols: lvl.orderCols, ends: make([][]int, len(parts))}
		endsBuf := make([]int, len(order))
		for pi, part := range parts {
			ks = ks[:0]
			for at, i := range part {
				for j := range nk {
					v, err := m.windowOperand(plan, batch, i, atCol(lvl.orderCols, j))
					if err != nil {
						return nil, nil, err
					}
					flat = append(flat, v)
				}
				ks = append(ks, keyed{at, i, flat[len(flat)-nk:]})
			}
			// Ties keep the partition's order: at breaks them. Under runs
			// every row ties.
			slices.SortFunc(ks, func(a, b keyed) int {
				if runs {
					return a.at - b.at
				}
				for k := range a.k {
					x, y := a.k[k], b.k[k]
					if x.Typ == Float && y.Typ == Float || x.Typ == Int && y.Typ == Int {
						c := cmp.Compare(x.F, y.F)
						if x.Typ == Int {
							c = cmp.Compare(x.I, y.I)
						}
						if c == 0 {
							continue
						}
						if spec.OrderBy[k].Desc {
							return -c
						}
						return c
					}
					less, equal := orderTermLess(spec.OrderBy[k], x, y, atOrEmpty(orderColls, k), enc)
					if equal {
						continue
					}
					if less {
						return -1
					}
					return 1
				}
				return a.at - b.at
			})
			for j, e := range ks {
				part[j] = e.row
			}
			// The peer groups, as windowPeerEnds finds them, on these keys.
			ends := endsBuf[:len(ks):len(ks)]
			endsBuf = endsBuf[len(ks):]
			for i := 0; i < len(ks); {
				j := i + 1
				for j < len(ks) && keysEqualCollated(ks[i].k, ks[j].k, orderColls, enc) {
					j++
				}
				for k := i; k < j; k++ {
					ends[k] = j
				}
				i = j
			}
			peers.ends[pi] = ends
		}
		return parts, peers, nil
	}
	return parts, nil, nil
}

// windowLevelPeers is a level's peer groups (partitionAndOrder): for each
// partition, the index one past the last row tied with each position, under
// the ORDER BY read from the operand columns cols.
type windowLevelPeers struct {
	cols []int
	ends [][]int
}

// levelPeerEnds is windowPeerEnds for partition pi of a level: the ends the
// level's sort found, for a call ordering by the same operand columns.
func (m *vdbe) levelPeerEnds(peers *windowLevelPeers, pi int, plan *windowPlan, call windowCall, part []int, batch *windowRows, vals [][]Value) ([]int, error) {
	if peers != nil && pi < len(peers.ends) && call.spec != nil && len(call.spec.OrderBy) > 0 &&
		len(peers.cols) == len(call.spec.OrderBy) && slices.Equal(peers.cols, call.orderCols) {
		return peers.ends[pi], nil
	}
	return m.windowPeerEnds(plan, call, part, batch, vals)
}

// windowKeyCollations returns each key expression's effective collating
// sequence, resolved once against any row's scope (they are all the same
// scope). A nil/empty result degrades every comparison to BINARY, the previous
// behavior.
func (m *vdbe) windowKeyCollations(plan *windowPlan, exprs []Expr, batch *windowRows, vals [][]Value) []string {
	if len(exprs) == 0 || batch.len() == 0 {
		return nil
	}
	ctx := plan.windowRowCtx(m, batch.headRow(plan.nCols+plan.nRowids), vals[0])
	out := make([]string, len(exprs))
	for i, e := range exprs {
		if name, ok := topExprCollation(ctx, e); ok {
			out[i] = name
		}
	}
	return out
}

// windowPeerEnds returns, for one already-ordered partition, the index (within
// the partition) one past the last row tied with each position under the
// window's ORDER BY. With no ORDER BY every row is a peer of every other, so
// the whole partition is one group -- which is exactly what makes a frameless
// aggregate window span the entire partition.
func (m *vdbe) windowPeerEnds(plan *windowPlan, call windowCall, part []int, batch *windowRows, vals [][]Value) ([]int, error) {
	spec := call.spec
	np := len(part)
	ends := make([]int, np)
	if spec == nil || len(spec.OrderBy) == 0 {
		for i := range ends {
			ends[i] = np
		}
		return ends, nil
	}
	orderExprs := make([]Expr, len(spec.OrderBy))
	for j, ot := range spec.OrderBy {
		orderExprs[j] = ot.Expr
	}
	// Peer grouping uses the ORDER BY keys' own collations, exactly like the
	// ordering itself (see partitionAndOrder).
	colls := m.windowKeyCollations(plan, orderExprs, batch, vals)
	keys := make([][]Value, np)
	nk := len(spec.OrderBy)
	flat := make([]Value, np*nk)
	for i, ri := range part {
		k := flat[i*nk : (i+1)*nk : (i+1)*nk]
		for j := range spec.OrderBy {
			v, err := m.windowOperand(plan, batch, ri, call.orderCol(j))
			if err != nil {
				return nil, err
			}
			k[j] = v
		}
		keys[i] = k
	}
	i := 0
	for i < np {
		j := i + 1
		for j < np && keysEqualCollated(keys[i], keys[j], colls, m.encoding()) {
			j++
		}
		for k := i; k < j; k++ {
			ends[k] = j
		}
		i = j
	}
	return ends, nil
}

// windowBuiltinArity maps the built-in window functions (sqlite3WindowFunctions'
// aWindowFuncs, "built-in window functions that are not also aggregates",
// window.c:609-624, all SQLITE_FUNC_WINDOW, window.c:584/592/601) to their
// permitted argument counts. Membership also decides the word in resolve.c's
// "misuse of %s function %#T()" (resolve.c:1269-1273): these are "window"
// functions even without OVER. Keys are lower-cased (r33sFoldIdent).
var windowBuiltinArity = map[string][2]int{
	"row_number":   {0, 0},
	"rank":         {0, 0},
	"dense_rank":   {0, 0},
	"percent_rank": {0, 0},
	"cume_dist":    {0, 0},
	"ntile":        {1, 1},
	"first_value":  {1, 1},
	"last_value":   {1, 1},
	"nth_value":    {2, 2},
	"lead":         {1, 3},
	"lag":          {1, 3},
}

// checkWindowFuncArity enforces the built-in window functions' argument counts,
// which C SQLite reports as "wrong number of arguments to function <name>()"
// -- verified directly for row_number(a), rank(a), dense_rank(a,b),
// percent_rank(a) and cume_dist(a), all of which take NONE (windowerr.test).
// A function not listed here is an ordinary aggregate used as a window
// function, whose own arity check lives with the aggregate.
func checkWindowFuncArity(name, written string, nArgs int) error {
	rng, ok := windowBuiltinArity[name]
	if !ok {
		return nil
	}
	if nArgs >= rng[0] && nArgs <= rng[1] {
		return nil
	}
	if written == "" {
		written = name
	}
	return fmt.Errorf("engine: wrong number of arguments to function %s()", written)
}

// clearWindowCallSubtype drops the JSON subtype from a window call's results:
// C spills window material into an ephemeral table and reads it back with
// OP_Column, losing the subtype (record.go), so json_array(first_value(json(1))
// OVER ()) is ["1"]. json_group_array/json_group_object are exempt: their
// xValue/xFinal set JSON_SUBTYPE again (jsonArrayCompute,
// SQLITE_RESULT_SUBTYPE).
func clearWindowCallSubtype(name string, ci int, parts [][]int, vals [][]Value) {
	switch r33sFoldIdent(name) {
	case "json_group_array", "json_group_object", "jsonb_group_array", "jsonb_group_object":
		return
	}
	for _, part := range parts {
		for _, ri := range part {
			vals[ri][ci].Subtype = 0
		}
	}
}

// computeWindowCall fills vals[row][ci] for every row, per call's function.
// parts is this call's LEVEL's partitioning (computeWindowLevels): every call
// sharing one specification shares one partition/order pass.
func (m *vdbe) computeWindowCall(plan *windowPlan, call windowCall, ci int, parts [][]int, peers *windowLevelPeers, batch *windowRows, vals [][]Value, peerAmbiguous bool) error {
	if err := checkWindowFuncArity(call.name, call.written, len(call.args)); err != nil {
		return err
	}
	// The PEER-ORDER guard's decline half: this call reads a row's POSITION
	// among its peers and the level really did produce a tie this engine's
	// arrival order broke on its own authority. See window_peer_order.go.
	if peerAmbiguous && windowCallPeerSensitive(call) {
		return errWindowPeerOrder(call.name)
	}
	if call.distinct {
		// DISTINCT is never allowed in a window function, for ANY aggregate and
		// with or without an ORDER BY -- C SQLite rejects "sum(DISTINCT b)
		// OVER ()", and likewise count/avg/group_concat/max, while the same
		// aggregates WITHOUT OVER accept DISTINCT normally (all verified
		// directly). This engine used to compute an answer for every one of
		// them, which is a wrong answer rather than a gap: the statement is one
		// C SQLite refuses to run at all.
		return semanticf("DISTINCT is not supported for window functions")
	}
	for pi, part := range parts {
		ends, err := m.levelPeerEnds(peers, pi, plan, call, part, batch, vals)
		if err != nil {
			return err
		}
		// frameSpans is computed LAZILY, only for the functions that actually
		// read the frame: C SQLite does not even validate the frame's
		// offsets for one that doesn't, so "row_number() OVER (ORDER BY a ROWS
		// BETWEEN -1 PRECEDING AND CURRENT ROW)" succeeds where the same frame
		// under sum() is "frame starting offset must be a non-negative
		// integer" (verified directly).
		frameSpans := func() ([]windowFrameSpan, error) {
			return m.windowFrameSpans(plan, call, part, ends, batch, vals)
		}
		switch call.name {
		case "row_number":
			for k, ri := range part {
				vals[ri][ci] = Value{Typ: Int, I: int64(k + 1)}
			}
		case "rank":
			// Every row in a peer group takes the group's FIRST position.
			start := 0
			for k := range part {
				if k == 0 || ends[k-1] != ends[k] {
					start = k
				}
				vals[part[k]][ci] = Value{Typ: Int, I: int64(start + 1)}
			}
		case "dense_rank":
			d := 0
			for k := range part {
				if k == 0 || ends[k-1] != ends[k] {
					d++
				}
				vals[part[k]][ci] = Value{Typ: Int, I: int64(d)}
			}
		case "cume_dist":
			for k := range part {
				vals[part[k]][ci] = Value{Typ: Float, F: float64(ends[k]) / float64(len(part))}
			}
		case "percent_rank":
			start := 0
			for k := range part {
				if k == 0 || ends[k-1] != ends[k] {
					start = k
				}
				if len(part) == 1 {
					vals[part[k]][ci] = Value{Typ: Float, F: 0}
					continue
				}
				vals[part[k]][ci] = Value{Typ: Float, F: float64(start) / float64(len(part)-1)}
			}
		case "ntile":
			if err := m.windowNtile(plan, call, ci, part, batch, vals); err != nil {
				return err
			}
		case "lead", "lag":
			if err := m.windowLeadLag(plan, call, ci, part, batch, vals); err != nil {
				return err
			}
		case "first_value", "last_value", "nth_value":
			spans, serr := frameSpans()
			if serr != nil {
				return serr
			}
			if err := m.windowFrameValue(plan, call, ci, part, spans, batch, vals); err != nil {
				return err
			}
		default:
			// An ordinary aggregate used as a window function: accumulate over
			// this row's FRAME -- the explicit one if the window declared it,
			// else SQLite's default (through the current row's last peer, or
			// the whole partition when the window has no ORDER BY). See
			// vdbe_window_frame.go.
			spans, serr := frameSpans()
			if serr != nil {
				return serr
			}
			if err := m.windowAggregate(plan, call, ci, part, spans, batch, vals, peerAmbiguous); err != nil {
				return err
			}
		}
	}
	return nil
}

// windowAggregate computes an aggregate window function over each row's own
// FRAME (spans, from windowFrameSpans) for one ordered partition.
func (m *vdbe) windowAggregate(plan *windowPlan, call windowCall, ci int, part []int, spans []windowFrameSpan, batch *windowRows, vals [][]Value, peerAmbiguous bool) error {
	fc := call.funcExpr()
	if !isAggregateCall(fc) {
		return fmt.Errorf("%w: window function %s()", errVDBEUnsupported, call.name)
	}
	if len(part) == 0 {
		return nil
	}
	// The template is planned ONCE per partition rather than once per row: it
	// carries no running state (cloneAggTemplates makes that per row below), and
	// stamping it once is what lets every clone inherit the batch columns its
	// per-row expressions were compiled into -- rowRegs rides along through the
	// clone exactly as it does for a GROUP BY's per-group accumulators.
	tmpl, err := planAggregateCall(fc)
	if err != nil {
		return declineOrSemantic(err)
	}
	stampWindowAggRegs(tmpl, call)
	// The PEER-ORDER guard's ARMING half (window_peer_order.go): a peer-based
	// frame is the same set of rows in either arrival order, but the order they
	// STEP in is not, and group_concat appends in that order while sum's
	// rounding depends on it. orderStrict hands the question to the
	// accumulator's own per-value risk latch (aggItem.orderRiskErr,
	// sql_agg.go), which declines only the frames that really did depend on it
	// -- the same trade armOrderSensitive makes for a non-window aggregate.
	tmpl.orderStrict = tmpl.orderStrict || peerAmbiguous
	// See aggItem.minMaxLastWins: a window min()/max() over a frame that does
	// not start at UNBOUNDED PRECEDING reads its answer off an ephemeral
	// index whose tie-break is the LAST value added, not the first -- unless
	// an EXCLUDE clause puts the frame back on the plain accumulator.
	tmpl.minMaxLastWins = windowMinMaxLastWins(call.spec.Frame)
	// A SUBTYPE aggregate's arguments are computed HERE, per stepped row, by a
	// program of their own -- see stepArgs and windowStepArgsLowerable. The
	// machine is built once per partition (the batch can be large) exactly as
	// windowFinal builds the projection's.
	var (
		stepPM   *vdbe
		stepRegs []Value
		opBuf    []Value
		argBuf   []Value
	)
	rows := newWindowRowCtxs(m, plan, batch, vals)
	if call.stepArgs != nil {
		stepPM = call.stepArgs.machine(m)
		stampWindowStepArgRegs(tmpl, plan, call)
	}
	base := plan.nCols + plan.nRowids
	read := tmpl.operandRegsRead()
	// regsFor is one row's argument registers for a step (or an inverse), or
	// skip when its FILTER rules it out before any argument is coded. Of the
	// operand block only the cells the accumulator reads are decoded.
	regsFor := func(ri int) (regs []Value, skip bool, err error) {
		regs = batch.pickInto(ri, base, batch.width(ri)-base, read, &opBuf)
		if stepPM != nil {
			// C's windowAggStep tests the BUFFERED filter column first and
			// its OP_IfNot jumps past the whole argument coding
			// (window.c:1694-1696, landed at window.c:1758), so a
			// filtered-out row never evaluates the argument list. Skipping
			// the row entirely is the same thing: aggItem.step reads the
			// very same column and would skip it too.
			if call.filterCol >= 0 {
				fv, ferr := m.windowOperand(plan, batch, ri, call.filterCol)
				if ferr != nil {
					return nil, false, ferr
				}
				if !isTruthy(fv) {
					return nil, true, nil
				}
			}
			argBuf = growValues(&argBuf, len(call.stepArgs.resultReg))
			av, aerr := call.stepArgs.run(stepPM, batch, ri, nil, argBuf)
			if aerr != nil {
				return nil, false, aerr
			}
			stepRegs = append(append(stepRegs[:0], regs...), av...)
			regs = stepRegs
		}
		return regs, false, nil
	}
	if windowIncrementalEligible(call, tmpl, spans) {
		return m.windowIncrementalAggregate(call, ci, part, spans, &rows, vals, tmpl, regsFor)
	}
	if windowRunningEligible(call, tmpl, spans) {
		// A frame that starts at UNBOUNDED PRECEDING only ever grows: C steps
		// each row in once as the frame's end passes it and reads the
		// accumulator's value (OP_AggValue) for every row it returns
		// (window.c), so one accumulator serves the whole partition.
		acc := cloneAggTemplates([]*aggItem{tmpl})[0]
		stepped := 0
		for k := range part {
			for ; stepped < spans[k].hi; stepped++ {
				ri := part[stepped]
				regs, skip, rerr := regsFor(ri)
				if rerr != nil {
					return rerr
				}
				if skip {
					continue
				}
				if err := acc.step(rows.at(ri, acc), regs); err != nil {
					return err
				}
			}
			v, err := acc.finalize()
			if err != nil {
				return err
			}
			vals[part[k]][ci] = v
		}
		return nil
	}
	// Recomputing the accumulator per row is O(n^2) in a partition; acceptable
	// here (and always correct), since the alternative -- an incremental
	// accumulator -- cannot express every aggregate's removal step, and a frame
	// that moves BACKWARD (an EXCLUDE hole, a "<N> FOLLOWING" start) has no
	// removal step to make. The frames C inverts rows out of are the exception
	// (windowIncrementalAggregate).
	// A deliberate simplification: O(n^2) per partition, revisit if window queries get hot.
	//
	// Without EXCLUDE a frame is its span alone, and every step reads only the
	// row it steps, so a row whose span is the previous row's would step the
	// same rows in the same order: it takes that row's value. Every row of an
	// OVER () partition, or of one peer group in a RANGE frame, is such a row.
	sameRows := call.spec.Frame == nil || !call.spec.Frame.Exclude
	for k := range part {
		if sameRows && k > 0 && spans[k].lo == spans[k-1].lo && spans[k].hi == spans[k-1].hi {
			vals[part[k]][ci] = vals[part[k-1]][ci]
			continue
		}
		acc := cloneAggTemplates([]*aggItem{tmpl})[0]
		for j := spans[k].lo; j < spans[k].hi; j++ {
			if !frameRowIncluded(spans[k], call.spec.Frame, k, j) {
				continue
			}
			ri := part[j]
			regs, skip, rerr := regsFor(ri)
			if rerr != nil {
				return rerr
			}
			if skip {
				continue
			}
			if err := acc.step(rows.at(ri, acc), regs); err != nil {
				return err
			}
		}
		v, err := acc.finalize()
		if err != nil {
			return err
		}
		vals[part[k]][ci] = v
	}
	return nil
}

// windowIncrementalAggregate runs a moving-frame aggregate as C does: one
// accumulator for the partition, rows stepped in as the frame's end passes them
// and inverted out as its start does, the row read after each move.
func (m *vdbe) windowIncrementalAggregate(call windowCall, ci int, part []int, spans []windowFrameSpan, rows *windowRowCtxs, vals [][]Value, tmpl *aggItem, regsFor func(int) ([]Value, bool, error)) error {
	acc := cloneAggTemplates([]*aggItem{tmpl})[0]
	var gc groupConcatWindow
	stepRow := func(ri int) error {
		regs, skip, err := regsFor(ri)
		if err != nil || skip {
			return err
		}
		ctx := rows.at(ri, acc)
		if tmpl.kind != aggGroupConcat {
			return acc.step(ctx, regs)
		}
		txt, sep, ok, err := m.groupConcatTerm(acc, ctx, regs)
		if err != nil || !ok {
			return err
		}
		gc.step(txt, sep, tmpl.sepExpr != nil)
		return nil
	}
	inverseRow := func(ri int) error {
		regs, skip, err := regsFor(ri)
		if err != nil || skip {
			return err
		}
		ctx := rows.at(ri, acc)
		if tmpl.kind != aggGroupConcat {
			return acc.inverse(ctx, regs)
		}
		txt, _, ok, err := m.groupConcatTerm(acc, ctx, regs)
		if err != nil || !ok {
			return err
		}
		gc.inverse(txt)
		return nil
	}
	stepsFirst := windowStepsBeforeInverses(call.spec.Frame)
	stepped, inversed := 0, 0
	steps := func(upTo int) error {
		for ; stepped < upTo; stepped++ {
			if err := stepRow(part[stepped]); err != nil {
				return err
			}
		}
		return nil
	}
	// A row is inverted only after it was stepped: a frame that starts beyond
	// what has entered yet (FOLLOWING starts) waits for the step to come first.
	invs := func(upTo int) error {
		for ; inversed < upTo && inversed < stepped; inversed++ {
			if err := inverseRow(part[inversed]); err != nil {
				return err
			}
		}
		return nil
	}
	for k := range part {
		sp := spans[k]
		var err error
		if stepsFirst {
			if err = steps(sp.hi); err == nil {
				err = invs(sp.lo)
			}
		} else if err = invs(sp.lo); err == nil {
			if err = steps(sp.hi); err == nil {
				err = invs(sp.lo)
			}
		}
		if err != nil {
			return err
		}
		if tmpl.kind == aggGroupConcat {
			vals[part[k]][ci] = gc.value()
			continue
		}
		v, ferr := acc.finalize()
		if ferr != nil {
			return ferr
		}
		vals[part[k]][ci] = v
	}
	return nil
}

// groupConcatTerm is a group_concat() row's text and separator as step coerces
// them; ok is false for a row that contributes nothing.
func (m *vdbe) groupConcatTerm(acc *aggItem, ctx *evalCtx, regs []Value) (txt, sep string, ok bool, err error) {
	skip, v, sepVal, err := acc.windowOperands(ctx, regs)
	if err != nil || skip {
		return "", "", false, err
	}
	v, err = coerceUTF16BlobValue("group_concat", v, ctx.encoding())
	if err != nil {
		return "", "", false, err
	}
	sep = ","
	if acc.sepExpr != nil {
		sv, serr := coerceUTF16BlobValue("group_concat", sepVal, ctx.encoding())
		if serr != nil {
			return "", "", false, serr
		}
		sep = valueToText(sv)
	}
	return valueToText(v), sep, true, nil
}

// stampWindowAggRegs points an aggregate window call's accumulator at the batch
// columns the scan body computed its argument and FILTER into, the same seam
// the grouped path uses (planAggArgRegs/aggItem.rowRegs). C reads them with
// OP_Column (window.c:1681, 1694) before OP_AggStep (window.c:1749).
//
// The mapping is positional: windowAggArgsLowerable allows only names for which
// planAggregateCallKind sets expr=Args[0] and (group_concat/string_agg)
// sepExpr=Args[1]. A non-lowered operand is -1, which +1 makes rowRegs' "not
// lowered" zero.
//
// The JSON subtype is not stripped here: a batch entry keeps it (OpMakeRecord
// copies with copyValue), unlike a grouped row through the sorter.
func stampWindowAggRegs(tmpl *aggItem, call windowCall) {
	tmpl.rowRegs = [3]int{}
	tmpl.rowRegs[aggExprArg] = call.argCol(0) + 1
	tmpl.rowRegs[aggExprSep] = call.argCol(1) + 1
	tmpl.rowRegs[aggExprFilter] = call.filterCol + 1
}

// stampWindowStepArgRegs points a SUBTYPE aggregate's accumulator at the two
// slots windowAggregate appends AFTER the batch entry's operand block: the
// values its stepArgs program computed for the row being stepped.
//
// The mapping is the same positional one stampWindowAggRegs uses and is
// provable for the same reason (windowStepArgsLowerable's allow-list, whose two
// names planAggregateCallKind gives "expr: fc.Args[0]" and -- for
// json_group_object -- "sepExpr: fc.Args[1]", refusing any other arity). The
// registers are 1-BIASED like every other rowRegs entry, so plan.nOps+1 names
// index plan.nOps, the first slot past operandVals' own width.
func stampWindowStepArgRegs(tmpl *aggItem, plan *windowPlan, call windowCall) {
	tmpl.rowRegs[aggExprArg] = plan.nOps + 1
	if len(call.args) > 1 {
		tmpl.rowRegs[aggExprSep] = plan.nOps + 2
	}
}

// compileNoFromWindow compiles a FROM-less window SELECT ("SELECT sum(44) OVER
// ()", or the correlated inner query of "SELECT (SELECT sum(a) OVER (ORDER BY
// a)) FROM t1"): compileScanWindow over zero sources, whose body runs once, so
// the batch holds one zero-column entry, a one-row partition.
//
// That is C's answer: "SELECT sum(44) OVER ()" is 44; count(*), row_number(),
// ntile(1), rank() OVER (ORDER BY 1) and cume_dist() are 1; percent_rank() is
// 0; lead(44) is NULL; lag(7,1,99) is 99; "WHERE 0" and "LIMIT 1 OFFSET 1" give
// no rows. Per outer row through a subquery: over t1(a)=1,2,3, "SELECT (SELECT
// sum(a) OVER (ORDER BY a)) FROM t1" is 1,2,3.
//
// A bare aggregate beside the window goes to compileFromlessAggWindow.
func compileNoFromWindow(pager *ReadOnlyPager, stmt *SelectStmt, outer *compiler, trig *trigCompileCtx, rowOuter *evalCtx) (*Program, error) {
	for _, sc := range stmt.Columns {
		if sc.Star {
			return nil, fmt.Errorf("%w: SELECT *", errVDBEUnsupported)
		}
	}
	if aggs := fromlessWindowAggregates(stmt); len(aggs) > 0 {
		return compileFromlessAggWindow(pager, stmt, aggs, outer, trig, rowOuter)
	}
	for _, ot := range stmt.OrderBy {
		if containsAggregate(ot.Expr) {
			return nil, fmt.Errorf("%w: aggregate combined with a window function without FROM", errVDBEUnsupported)
		}
	}
	if containsAggregate(stmt.Where) {
		return nil, fmt.Errorf("%w: aggregate combined with a window function without FROM", errVDBEUnsupported)
	}
	// Same result-set-alias rule, and same trigger-body exception, as the
	// non-window FROM-less compiler applies (compileSelectNoFromTrig).
	if trig == nil {
		var err error
		if stmt, err = substituteResultAliases(stmt, nil, nil, pager); err != nil {
			return nil, err
		}
	}
	outCols, err := expandSelectList(stmt.Columns, nil, pager.colNameMode())
	if err != nil {
		return nil, err
	}
	c := &compiler{pager: pager, outer: outer, trig: trig, rowOuter: rowOuter}
	// A window function's codegen gathers into an ephemeral table and replays
	// it (sqlite3WindowCodeStep), not the plain "WHERE and select list share
	// one body window" shape compileScanPlain/compileScanSorted rely on -- so
	// nQueryLoop is left distrusted for anything compiled beneath this
	// compiler, exactly like an aggregate/GROUP BY compile (see
	// compiler.nQueryLoopKnown).
	c.nQueryLoopKnown = false
	return compileScanWindow(c, stmt, nil, nil, outCols)
}

// fromlessWindowAggregates collects every bare aggregate call in a FROM-less
// window statement's select list, including inside a window's own PARTITION BY
// / ORDER BY (which containsAggregate skips). Window calls are excluded
// (isAggregateCall), and so are aggregates inside subqueries (walkExprShallow).
// Under-collecting only declines; over-collecting would hoist an aggregate C
// leaves alone, so an unreferenced "WINDOW <name> AS (...)" is not walked.
func fromlessWindowAggregates(stmt *SelectStmt) []FuncExpr {
	var out []FuncExpr
	var walk func(Expr)
	walk = func(e Expr) {
		walkExprShallow(e, func(fc FuncExpr) bool {
			if fc.Over != nil {
				spec := fc.Over
				if spec.Ref != "" {
					r, err := resolveWindowSpec(spec, stmt.Windows, 0)
					if err != nil {
						// Leave the reference to compileScanWindow's own
						// resolve, which reports it with SQLite's wording.
						return true
					}
					spec = r
				}
				for _, pe := range spec.PartitionBy {
					walk(pe)
				}
				for _, ot := range spec.OrderBy {
					walk(ot.Expr)
				}
				return true
			}
			if isAggregateCall(fc) {
				out = append(out, fc)
			}
			return true
		})
	}
	for _, sc := range stmt.Columns {
		if !sc.Star {
			walk(sc.Expr)
		}
	}
	return out
}

// compileFromlessAggWindow compiles a FROM-less window SELECT that also has
// bare aggregates. With no FROM, SQLite's association rule
// (sqlite3ReferencesSrcList; checkAggregateAssociation, vdbe_agg_hoist.go)
// splits them:
//
//   - an aggregate naming no column stays here: compileScanGroupedWindow's
//     two-stage shape over the one synthetic row. Over
//     t1(x,y,z)=(1000,2000,3000),(7,8,9), "SELECT x, (SELECT sum(1) + count(*)
//     OVER ()) FROM t1" is two rows of 2.
//   - an aggregate naming a column belongs to an enclosing query, collapsing
//     it to one row: over t1(a)=(1,2,3), "SELECT (SELECT sum(a) + count(a)
//     OVER ()) FROM t1" is one row (7), and "SELECT a, (SELECT max(a) +
//     row_number() OVER ()) FROM t1" is 3|4. hoistAggregatesOutward records it
//     against the owning compile and fails this one; that compile restarts as
//     an aggregate query, rewriteExprOuterRefs substitutes the finalized
//     value, and this body comes back with no aggregate.
//
// At top level an aggregate naming a column surfaces "no such column".
//
// A subquery argument is classified by checkAggregateAssociation
// (aggArgHasFromlessSubqueryColumnRef): a column reached through a FROM-less
// subquery is outward. Over t1(x,y)=(1,10),(2,20), t2(b)=(5),(6):
//
//	SELECT x, (SELECT sum((SELECT t1.y))          FROM t2) FROM t1  -> ONE row
//	SELECT x, (SELECT sum((SELECT t1.y FROM t2))  FROM t2) FROM t1  -> ONE row
//	SELECT x, (SELECT sum((SELECT b     FROM t2)) FROM t2) FROM t1  -> two rows
//	SELECT x, (SELECT sum((SELECT t1.y + b))      FROM t2) FROM t1  -> two rows
//
// (rowvalue.test 30.1 hoists, or declines where hoisting cannot place it).
func compileFromlessAggWindow(pager *ReadOnlyPager, stmt *SelectStmt, aggs []FuncExpr, outer *compiler, trig *trigCompileCtx, rowOuter *evalCtx) (*Program, error) {
	items := make([]*aggItem, 0, len(aggs))
	for _, fc := range aggs {
		it, err := planAggregateCall(fc)
		if err != nil {
			return nil, declineOrSemantic(err)
		}
		items = append(items, it)
	}
	// scopes is nil because this query has no FROM: sqlite3ReferencesSrcList can
	// never answer 1 for it. rowOuter is passed only so the decline is phrased as
	// the correlated one when there is an enclosing row scope.
	err := checkAggregateAssociation(items, nil, rowOuter, outer)
	if err == nil {
		return compileScanGroupedWindow(pager, stmt, nil, nil, outer)
	}
	if ae, ok := asAggAssociationError(err); ok && trig == nil && hoistAggregatesOutward(outer, stmt, ae) {
		return nil, fmt.Errorf("%w: aggregate belongs to an enclosing query", errVDBEUnsupported)
	}
	return nil, declineOrSemantic(err)
}

// compileScanWindow compiles a window SELECT: the join/WHERE scan skeleton,
// whose body appends each surviving row's [cols.., rowids..] record to the
// batch (OpWindowAppend), then one OpWindowFinal (windowFinal). Frames are in
// vdbe_window_frame.go. A window call anywhere but the select list or ORDER
// BY is declined.
//
// A window with GROUP BY is compiled by compileScanGroupedWindow
// (vdbe_window_group.go), which turns the groups into a derived table and
// calls this with it as the FROM; the guard below catches the leftover
// "HAVING without GROUP BY" and a caller that skipped the rewrite.
func compileScanWindow(c *compiler, stmt *SelectStmt, srcs []joinSource, scopes []tableScope, outCols []outputColumn) (*Program, error) {
	// OpWindowFinal's batch-then-resolve shape runs the window's own result
	// computation OUTSIDE the scan's WHERE loop body (after every row has been
	// appended), the same asymmetry compileScanAggregate/compileScanGroupBy
	// guard against. See compiler.nQueryLoopKnown.
	preNQL, preNQLKnown := c.nQueryLoop, c.nQueryLoopKnown
	c.nQueryLoopKnown = false
	if len(stmt.GroupBy) > 0 || stmt.Having != nil {
		return nil, fmt.Errorf("%w: window function combined with GROUP BY", errVDBEUnsupported)
	}

	// A bare aggregate in the window query's own ORDER BY is "misuse of
	// aggregate: <name>()" (disallowAggregatesInOrderByCb, window.c:942-949),
	// run when the query is not itself aggregate:
	//
	//	if( (p->selFlags & SF_Aggregate)==0 ){
	//	  w.xExprCallback = disallowAggregatesInOrderByCb;
	//	  w.xSelectCallback = 0;
	//	  sqlite3WalkExprList(&w, p->pOrderBy);
	//	}                                        -- window.c:987-991
	//
	// Every query here qualifies: SF_Aggregate comes only from result-set
	// aggregates or GROUP BY (resolve.c:1977-1984), both routed to
	// compileScanGroupedWindow, whose rewrite leaves no aggregates here.
	//
	// walkExprShallow skips subqueries, as C does with a null xSelectCallback
	// (walker.c:209), so "ORDER BY (SELECT sum(v) FROM u)" is fine in both. Unlike
	// C (walker.c:88-89), it also stops at an OVER clause; an aggregate inside a
	// window's own spec is delegated further down, not rejected. The FROM-less
	// spelling declines earlier in compileNoFromWindow.
	for _, ot := range stmt.OrderBy {
		if fc, ok := firstBareAggregate(ot.Expr); ok {
			return nil, semanticf("misuse of aggregate: %s()", fc.Name)
		}
	}

	plan := &windowPlan{
		tail:     stmt.nthTail,
		rowsOut:  stmt.rowsOut,
		scopes:   scopes,
		nCols:    totalCols(srcs),
		nRowids:  len(srcs),
		limit:    stmt.Limit,
		offset:   stmt.Offset,
		distinct: stmt.Distinct,
		// The SAME distinctCollations (vdbe_scan.go) the ordinary row-mode
		// scan gives OpDistinct's P4, over the SAME outCols. c.scopes is
		// already this query's FROM at every one of this function's three
		// call sites (vdbe_scan.go, vdbe_window_group.go, and the
		// FROM-less compiler's nil), so a column's DECLARED collation
		// resolves here exactly as it does there.
		distinctColls: distinctCollations(c, outCols),
	}
	for _, oc := range outCols {
		plan.outs = append(plan.outs, rewriteWindowCalls(oc.expr, &plan.calls))
	}
	// A DISTINCT statement's sorter does not hand a result column back from
	// the ORDER BY term standing for it (windowLayoutOf): the term is a copy
	// with windows of its own, computed where C computes them. Only a
	// MEM_IntReal tells the two apart.
	copyTerm := func(idx int) Expr {
		if !stmt.Distinct || !stmt.rowsOut || c.pager == nil || !c.pager.mayHoldIntReal() {
			return nil
		}
		n := len(plan.calls)
		e := rewriteWindowCalls(outCols[idx].expr, &plan.calls)
		if len(plan.calls) == n {
			return nil
		}
		return e
	}
	for oi, ot := range stmt.OrderBy {
		// A bare ORDINAL ("ORDER BY 2") names an OUTPUT column, not the
		// constant 2 -- evaluating it as an expression yielded the same value
		// for every row and left the result unsorted (window1.test's
		// "SELECT a, sum(b) OVER (ORDER BY a) AS abc FROM t1 ORDER BY 2").
		if n, isOrd := orderByOrdinal(stripOrderCollate(ot.Expr)); isOrd {
			if n < 1 || int(n) > len(outCols) {
				return nil, semanticf("%s ORDER BY term out of range - should be between 1 and %d",
					sqliteOrdinalWord(oi+1), len(outCols))
			}
			plan.orderOrdinal = append(plan.orderOrdinal, int(n)-1)
			plan.orderExprs = append(plan.orderExprs, copyTerm(int(n)-1))
		} else if idx := outputAliasIndex(outCols, stripOrderCollate(ot.Expr)); idx >= 0 {
			// A bare ORDER BY name matching an output ALIAS names that output
			// column, which is the only way to sort by a window function's
			// result: "SELECT a, sum(b) OVER (ORDER BY a) AS abc FROM t1
			// ORDER BY abc" (verified directly) used to fail "no such column".
			plan.orderOrdinal = append(plan.orderOrdinal, idx)
			plan.orderExprs = append(plan.orderExprs, copyTerm(idx))
		} else {
			plan.orderOrdinal = append(plan.orderOrdinal, -1)
			plan.orderExprs = append(plan.orderExprs, rewriteWindowCalls(ot.Expr, &plan.calls))
		}
		plan.orderTerms = append(plan.orderTerms, ot)
		plan.orderDesc = append(plan.orderDesc, ot.Desc)
		plan.orderNulls = append(plan.orderNulls, ot.Nulls)
	}
	if len(plan.calls) == 0 {
		return nil, fmt.Errorf("%w: window function outside the select list / ORDER BY", errVDBEUnsupported)
	}
	for ci := range plan.calls {
		// Resolve each call's base-window REFERENCE ("OVER win", "OVER (win
		// ORDER BY ...)") against the statement's WINDOW clause FIRST, so
		// everything below -- the frame check, the emit-order spec comparison,
		// partitioning -- sees the effective spec. See resolveWindowSpec.
		spec, rerr := resolveWindowSpec(plan.calls[ci].spec, stmt.Windows, 0)
		if rerr != nil {
			return nil, semanticf("%v", rerr)
		}
		plan.calls[ci].spec = spec
	}
	for _, call := range plan.calls {
		if err := checkWindowFrame(call.spec); err != nil {
			return nil, semanticf("%v", err)
		}
		if call.filter != nil && isWindowFunctionName(call.name) {
			// sqlite3WindowUpdate (window.c:689): only an aggregate takes a FILTER.
			return nil, semanticf("engine: FILTER clause may only be used with aggregate window functions")
		}
		if a := udafs[call.name]; a != nil && a.plain {
			// resolve.c: an aggregate without xValue is no window function.
			return nil, semanticf("engine: %s() may not be used as a window function", call.name)
		}
		if !isWindowFunctionName(call.name) {
			if !isAggregateCall(call.funcExpr()) {
				// window.c:689-ish: a function that is neither is refused by name.
				if supportedFuncs[call.name] {
					return nil, semanticf("engine: %s() may not be used as a window function", call.name)
				}
				if unknownFunctionName(call.name) {
					return nil, semanticf("engine: no such function: %s", call.name)
				}
				return nil, fmt.Errorf("%w: window function %s()", errVDBEUnsupported, call.name)
			}
		}
		// An aggregate inside the window's own PARTITION BY / ORDER BY ("OVER
		// (ORDER BY sum(...))") is evaluated against the enclosing aggregate
		// query's groups first, a two-stage ordering not modelled here
		// (window1.test 42.x); declined.
		//
		// A per-row subquery there is different: exprHasAggregate does not
		// descend into it, so "ORDER BY (SELECT sum(y) FROM t2)" is a per-row
		// scalar key whose aggregate belongs to the subquery. A subquery nesting
		// another window is also a per-row scalar: sqlite3WindowRewrite appends
		// spec expressions verbatim to the sub-select (exprListAppendList,
		// pruning at nested Selects), and the inner window runs with its
		// subquery.
		//
		// What does matter is an outward aggregate inside such a subquery
		// (window1.test 42.4, t1(b, x) empty):
		//
		//	SELECT sum(b) OVER (ORDER BY (SELECT max(b) OVER (ORDER BY
		//	  sum((SELECT x AS c UNION SELECT 1234 ORDER BY c))) AS e
		//	  ORDER BY e)) FROM t1
		//
		// C answers one NULL row: the sum() names t1.x through a FROM-less
		// subquery, so it re-associates here and makes this an aggregate query,
		// which emits a row over an empty table. specOutwardAggInSubquery
		// detects that shape. compat-harness/window_r24_nested_spec_test.go
		// (mined statements, many spellings, 370 random nested-spec queries) and
		// window_r_correlated_where_test.go cover what is served, including spec
		// subqueries correlated two levels out.
		for _, e := range append(append([]Expr(nil), call.spec.PartitionBy...), orderTermExprs(call.spec.OrderBy)...) {
			if exprHasAggregate(e) {
				// A real FROM with no GROUP BY is a whole-table aggregate, the
				// single-group case of compileScanGroupedWindow's shape, so delegate:
				// "SELECT sum(b) OVER (ORDER BY sum(c)) FROM t" answers the group's
				// anchor-row sum, as sum(b) OVER () does. (The len check is defensive.)
				// Only at top level (no enclosing compiler, live outer row or trigger
				// context): the rewrite has not been verified for a correlated
				// aggregate argument reaching through this compile's outer chain
				// (compat-harness/fromless_agg_window_test.go).
				if len(stmt.GroupBy) == 0 && len(srcs) > 0 && c.outer == nil && c.rowOuter == nil && c.trig == nil {
					return compileScanGroupedWindow(c.pager, stmt, srcs, scopes, c.outer)
				}
				return nil, fmt.Errorf("%w: aggregate inside a window's own ORDER BY/PARTITION BY", errVDBEUnsupported)
			}
			if specOutwardAggInSubquery(c.pager, e, scopes) {
				// The same delegation, which also settles what specOutwardAggInSubquery
				// can only approximate: compileScanGroupedWindow lifts the spec term
				// into a derived query over this statement's own FROM/WHERE/GROUP BY/
				// HAVING (groupWindowHoist.specTerm), the sub-select C builds
				// (window.c:968-971, 1029-1030, 1068), so whether the subquery's
				// aggregate re-associates is decided by the ordinary compile, as
				// resolve.c decides it (resolve.c:1356-1360). Over an empty and a
				// two-row t1(b,x):
				//
				//	SELECT sum(b) OVER (ORDER BY (SELECT sum(x)))       FROM t1
				//	  -> 1 row (NULL / 10): the sum re-associates here
				//	SELECT sum(b) OVER (ORDER BY (SELECT sum(x) FROM t1)) FROM t1
				//	  -> 0 rows / 2 rows (30,30): the sum is the subquery's
				//
				// specOutwardAggInSubquery says yes to both; the rewrite gets both
				// right (window1.test 63.3).
				if len(stmt.GroupBy) == 0 && len(srcs) > 0 && c.outer == nil && c.rowOuter == nil && c.trig == nil {
					return compileScanGroupedWindow(c.pager, stmt, srcs, scopes, c.outer)
				}
				return nil, fmt.Errorf("%w: aggregate inside a subquery of a window's own ORDER BY/PARTITION BY that re-associates with this query", errVDBEUnsupported)
			}
		}
	}

	if stmt.winSubLimit != nil {
		at, ok := windowInnermostCall(plan)
		if !ok {
			return nil, fmt.Errorf("%w: window over a subquery whose LIMIT moves, the innermost window not known", errVDBEUnsupported)
		}
		plan.subLimit, plan.subLimitCall = stmt.winSubLimit, at
	}
	plan.levelHeads, plan.levelOf, plan.levelAlso, plan.levelsKnown = windowBatchLevels(plan)

	// bindAggOuterRefs marks this compile correlated for every outward
	// reference, so the enclosing sub-Program is not run once and cached
	// (runSubOnce has no parent frame for OpOuterColumn/OpOuterAggReg to
	// read). The projection now emits its own marking; this pass's
	// remaining job is the decline below, a clean compile-time error for a
	// reference no enclosing scope can serve.
	//
	// A failed bind declines: over o(a,b)=(1,NULL),(2,NULL), inr(x)=(1),(2),(2),
	//
	//	UPDATE o SET b = (SELECT sum(x) OVER (PARTITION BY o.a) FROM inr LIMIT 1)
	//
	// sets both rows to 5 in C, but the UPDATE holds its target row in
	// registers (compiler.regScopes), which bindOuterAggRef cannot walk, so
	// the program would fail at run time. The write path then takes a route
	// that can deliver it (TestAggFilterCorrelatedWrite). The read spelling
	// binds fine and answers 5,5.
	var refs []Expr
	refs = append(refs, plan.outs...)
	refs = append(refs, plan.orderExprs...)
	for _, call := range plan.calls {
		refs = append(refs, call.args...)
		refs = append(refs, call.filter)
		refs = append(refs, call.spec.PartitionBy...)
		refs = append(refs, orderTermExprs(call.spec.OrderBy)...)
	}
	// An AMBIGUOUS name (hardErr) is deliberately NOT a decline: C SQLite
	// rejects it too, and the run-time arm words it the way SQLite words it,
	// where a decline would reword it as a capability gap. Only a reference
	// that resolves NOWHERE this compile can reach declines -- see
	// bindAggOuterRefsReason.
	if ok, hardErr, missing := bindAggOuterRefsReason(c, nil, true, refs...); !ok && !hardErr {
		if missing != nil {
			return nil, missing
		}
		return nil, fmt.Errorf("%w: window operand correlated to an enclosing query this compiler cannot reach", errVDBEUnsupported)
	}

	// The PEER-ORDER guard's COMPILE half (window_peer_order.go): is the order
	// rows ARRIVE in the batch provably the order C SQLite feeds its own
	// window sorter? Arming here costs nothing on its own -- windowPeerAmbiguous
	// decides at run time whether the rows actually tied.
	moved, movedItem, movedHidden, movedOpen := windowMovedOrder(c, stmt, srcs, plan)
	if moved != nil && !c.pager.windowMoveBodyOrder(c, stmt, srcs, movedItem, movedHidden) {
		moved, movedOpen = nil, true
	}
	plan.subSort = moved
	c.winSubReordered = false
	// The sub-select is a FROM item of this query, coded ahead of its loop,
	// so C plans it under the nQueryLoop this query started with.
	nql, nqlKnown := c.nQueryLoop, c.nQueryLoopKnown
	c.nQueryLoop, c.nQueryLoopKnown = preNQL, preNQLKnown
	followed := moved == nil && !movedOpen && (windowFollowJoinPlan(c, stmt, srcs, plan) || windowFollowSubqueryPlan(c, stmt, srcs, plan, -1) || windowFollowScanPlan(c, stmt, srcs, plan))
	movedFollowed := moved != nil && windowFollowSubqueryPlan(c, stmt, srcs, plan, movedItem)
	c.nQueryLoop, c.nQueryLoopKnown = nql, nqlKnown
	if followed && plan.levelsKnown && plan.subLimit == nil && len(srcs) == 1 && len(plan.levelHeads) > 0 &&
		srcs[0].derived == nil && srcs[0].cteItem == nil && srcs[0].vtabItem == nil {
		s := &srcs[0]
		spec := plan.calls[plan.levelHeads[len(plan.levelHeads)-1]].spec
		switch n := s.nOBSat; {
		case s.pinConvOB != 0 && (s.orderSat || s.revSat):
			// C's walk of a rowid scan it takes backward is forward here.
			plan.pinRuns, plan.pinRev = true, s.revSat
		case n > 0 && s.pinConvOB&(1<<n-1) != 0 && spec != nil && n == len(spec.PartitionBy):
			plan.pinSorts = true
		}
	}
	calls, heads := plan.calls, plan.levelHeads
	if moved != nil {
		// The sub-select is ordered by the moved terms, as by a window's keys.
		calls = append(slices.Clone(calls), *moved)
		heads = append(slices.Clone(heads), len(calls)-1)
	}
	groupDesc, flipped := windowGroupSortDesc(stmt, plan)
	if flipped && len(srcs) == 1 && srcs[0].derived != nil {
		switch inner := stmt.From[0].Subquery; {
		case srcs[0].derived.groupsDelivered || srcs[0].derived.groupsUnsorted:
			// C opens no sorter either, and the directions sort nothing.
			flipped = false
		case groupDesc == nil || !srcs[0].derived.groupsSortedAsC:
		case inner.groupSortDesc == nil:
			stmt.winGroupDesc = groupDesc
			return nil, errWindowGroupResort
		case slices.Equal(groupDesc, inner.groupSortDesc):
			flipped = false
		}
	}
	pathProvable := !movedOpen && !flipped && (followed || movedFollowed || windowScanPathProvable(c.pager, c, srcs, scopes, stmt, calls, heads) &&
		!windowAutoIndexPossible(c, srcs, scopes, stmt) &&
		(!windowJoinBelow(c.pager, stmt) || windowJoinBodyPlanned(c, stmt, srcs, plan)))
	plan.orderStrict = !(pathProvable && anchorLoopOrderProvable(srcs, scopes, stmt.Where))
	if !followed && !movedFollowed && c.winSubReordered {
		plan.orderStrict, plan.tiesNotC = true, true
	}
	if plan.subLimit != nil {
		plan.subLimitStrict = plan.orderStrict || !followed && windowSubLimitStrict(c, plan, srcs, stmt)
	} else if plan.orderStrict && len(stmt.From) == 1 && len(plan.levelHeads) != 0 {
		// A LIMIT C's flattener may bring into a sub-select with no keys
		// counts the rows as that sub-select's scan delivers them.
		spec := plan.calls[plan.levelHeads[len(plan.levelHeads)-1]].spec
		if body, _, _, isSub := c.pager.cSubqueryBody(stmt.From[0]); isSub && body != nil &&
			(spec == nil || len(spec.PartitionBy)+len(spec.OrderBy) == 0) &&
			(body.Limit != nil || body.LimitParam != nil || c.pager.windowChainHasLimit(body, 0)) {
			return nil, fmt.Errorf("%w: window with no keys over a subquery whose LIMIT counts rows in a scan order not known to be C SQLite's", errVDBEUnsupported)
		}
	}
	plan.tiesArriveAsC = !flipped && windowGroupsArriveAsC(stmt, srcs, plan)
	if stmt.winReadByPosition && plan.levelsKnown && len(plan.levelHeads) == 1 && moved == nil && !movedOpen && plan.subLimit == nil {
		// One window numbers the rows as it delivers them: the numbers come
		// out the same whichever rows of a tie take them.
		plan.orderStrict = false
	}
	if plan.orderStrict && pathProvable && windowPlainInnerSources(srcs) {
		plan.loopOnlyStrict = true
		plan.srcColOfs = make([]int, len(srcs)+1)
		for i, s := range srcs {
			plan.srcColOfs[i+1] = plan.srcColOfs[i] + len(s.tbl.cols)
		}
	}

	// The outer projection (select list plus non-ordinal ORDER BY terms)
	// becomes one compiled program over a register block with the batch row
	// and window results (compileWindowProjection), as C codes both lists
	// against the ephemeral cursor (window.c:1021-1022) with each window node
	// being its regResult (expr.c:5358-5360). A projection that does not
	// compile is the statement's error (RULE #1).
	buildWindowProjList(plan)
	// The projection is C's selectInnerLoop, coded after window.c:3039's
	// sqlite3WhereEnd has restored the PRE-loop nQueryLoop (where.c:7881), so a
	// subquery in it is planned under this query's own starting value.
	plan.projNQL, plan.projNQLKnown = preNQL, preNQLKnown
	proj, projErr := compileWindowProjection(c, plan)
	if projErr != nil {
		return nil, projErr
	}
	if c.isExistsBody(stmt) {
		// See isExistsBody: the list is resolved (just above) and never
		// evaluated. The window functions themselves still run, in the
		// sub-select sqlite3WindowRewrite moved them into.
		for i := range plan.outs {
			plan.projExprs[i] = LiteralExpr{Val: Value{Typ: Null}}
		}
		if proj, projErr = compileWindowProjection(c, plan); projErr != nil {
			return nil, projErr
		}
	}
	plan.proj = proj

	initAddr := c.emit(Instruction{Op: OpInit})
	c.patch(initAddr, 1)

	// The frame bounds' offsets are coded ONCE, ahead of the scan: they are
	// constant expressions with no row in scope, which is exactly why real
	// SQLite codes them into registers of their own (window.c:2940/:2944)
	// rather than into the buffered row. See planWindowFrameOffsets.
	if err := planWindowFrameOffsets(c, plan); err != nil {
		return nil, err
	}

	// Every OTHER operand -- each spec's PARTITION BY / ORDER BY keys and each
	// positional function's arguments -- becomes a COLUMN of the batch entry,
	// which is sqlite3WindowRewrite's own shape (window.c:1029-1047). The
	// register block is reserved HERE, once, because emitJoinLoops emits the
	// body below more than once for a LEFT/FULL JOIN.
	windowOuterGuards(c, plan)
	opExprs, operr := planWindowOperands(c.pager, plan)
	if operr != nil {
		return nil, operr
	}
	if plan.orderStrict {
		plan.peerSlots = windowPeerSlots(plan)
	}

	colBase := c.allocN(plan.nCols)
	rowidBase := c.allocN(len(srcs))
	opBase := c.allocN(plan.nOps)

	jplan := joinPushdownPlan(c, srcs, scopes, stmt.Where)
	if len(jplan.buckets) == 1 {
		jplan.buckets[0] = consumedFirst(c, srcs, jplan.buckets[0])
	}
	annotateJoinSeeks(c, srcs, jplan)
	deferredWhere := andConjuncts(jplan.deferred)

	intReals := windowIntRealPlan(c, stmt, plan, srcs)
	if intReals.runs != nil && c.pager.mayHoldIntReal() {
		// With its ORDER BY dropped the statement's rows leave as its first
		// window left them, which sorted them by keys computed one
		// sub-select down, or took them as they came.
		plan.levelRuns = intReals.runs
		plan.orderDropped = windowOrderIsPrefix(plan, plan.calls[0].spec)
	}
	if intReals.sorted && c.pager.mayHoldIntReal() {
		return nil, errWindowIntReal
	}
	stored := windowStoredSlots(plan, srcs)
	shape := &windowAppendShape{intReals: intReals}
	if stored != nil {
		// appendRow tests a guarded column's register, so it is loaded.
		for _, i := range intReals.guard {
			stored[i] = true
		}
		for i, ok := range stored {
			if ok {
				shape.keep = append(shape.keep, i)
			}
		}
		for i := range plan.nOps {
			shape.keep = append(shape.keep, len(stored)+i)
		}
	}
	body := func() error {
		var whereJumps []int
		if deferredWhere != nil {
			// deferredWhere is andConjuncts of plan.deferred -- itself a set of
			// genuine top-level WHERE AND-conjuncts (splitTopLevelAnd, join.go)
			// recombined into one AND tree -- see compileScanAggregate's
			// identical guard (vdbe_agg_codegen.go) and
			// compiler.inWhereConjunct's doc comment. A window query's own scan
			// loop is built by emitJoinLoops exactly like a plain/aggregate
			// scan's, so the same buckets-vs-deferred split applies: a LEFT/
			// RIGHT/FULL join or parenthesized group forces a row-value/
			// subquery WHERE conjunct here instead of into a per-level bucket
			// (planJoinPushdown's mentionsSubquery forceLast rule, join.go).
			var werr error
			whereJumps, werr = c.whereFalseJumps(deferredWhere)
			if werr != nil {
				return werr
			}
		}
		for _, s := range srcs {
			for j := 0; j < len(s.tbl.cols); j++ {
				if stored == nil || stored[s.scope.offset+j] {
					c.emit(Instruction{Op: OpColumn, P1: s.scope.cursor, P2: j, P3: colBase + s.scope.offset + j})
				}
			}
		}
		for i, s := range srcs {
			if stored == nil || stored[plan.nCols+i] {
				c.emit(Instruction{Op: OpRowid, P1: s.scope.cursor, P2: rowidBase + i})
			}
		}
		if operr := emitWindowOperands(c, opBase, opExprs, plan, intReals); operr != nil {
			return operr
		}
		c.emit(Instruction{Op: OpWindowAppend, P1: colBase, P2: plan.nCols + len(srcs) + plan.nOps, P4: shape})
		for _, j := range whereJumps {
			c.patch(j, c.here())
		}
		return nil
	}
	// The body runs with every cursor positioned on the current row, so a
	// correlated subquery beneath it may read them (compiler.rowLive), as
	// compileScanPlain, compileScanSorted and compileScanAggregate also
	// declare. Without it, e.g.
	//
	//	SELECT a, sum(a) OVER () FROM tx WHERE EXISTS (SELECT 1 FROM map WHERE v=a)
	//
	// declined (window_r_correlated_where_test.go). C has no separate window
	// scan: sqlite3WindowRewrite moves the WHERE (window.c:969, 995) into the
	// generated sub-select over the same FROM,
	//
	//	pSub = sqlite3SelectNew(
	//	    pParse, pSublist, pSrc, pWhere, pGroupBy, pHaving, pSort, 0, 0
	//	);                                            -- window.c:1068-1070
	//
	// coded by ordinary select codegen. Restored afterwards: OpWindowFinal's
	// batch resolution is not row-live.
	savedRowLive := c.rowLive
	c.rowLive = true
	planBillBounds(c, srcs, stmt.Where)
	jerr := emitJoinLoops(c, srcs, jplan, body)
	c.rowLive = savedRowLive
	if jerr != nil {
		return nil, jerr
	}

	// A SUBTYPE aggregate's arguments are the one operand family that is NOT a
	// batch column, here for the same reason it is not one in C: they are
	// re-coded at STEP time (pWin->bExprArgs, window.c:1728-1745).
	//
	// Compiled AFTER the loops because it is compiled against the same scan
	// body's register block. compileWindowStepArgs REFUSES a call whose FILTER
	// has no column, since windowAggregate reproduces C's "the filter test
	// jumps past the argument coding" (window.c:1694-1696) by reading exactly
	// that column.
	for ci := range plan.calls {
		plan.calls[ci].stepArgs = compileWindowStepArgs(c, plan, &plan.calls[ci])
	}
	// ...and only now is it known whether every ordinary aggregate's operands
	// are actually SERVED. aggItem.rowValue reads a register or errors
	// (sql_agg.go), so an operand with no column is a run-time failure --
	// see windowAggOperandsServed (vdbe_window_codegen.go), which owns the
	// rule and the three ways a slot goes missing.
	for ci := range plan.calls {
		if err := windowAggOperandsServed(&plan.calls[ci]); err != nil {
			return nil, err
		}
	}

	c.emit(Instruction{Op: OpWindowFinal, P4: plan})
	c.emit(Instruction{Op: OpHalt})

	return &Program{
		Insns:      c.insns,
		NReg:       c.nReg,
		NCursors:   c.nCursor,
		NRecRegs:   c.nRec,
		NSorters:   c.nSorter,
		NSubCache:  c.nSub,
		NResultCol: len(outCols),
		ColNames:   outColNames(outCols),
		Correlated: c.correlated,
	}, nil
}

// windowAppendShape is OpWindowAppend's P4: how the row's values keep a
// MEM_IntReal (windowRows.appendRow), and which of them the batch stores, nil
// for all of them.
type windowAppendShape struct {
	intReals *windowIntReals
	keep     []int
}

// windowStoredSlots is which of a batch entry's [cols..] and rowid slots
// anything reads, or nil for all of them. C's window sub-select carries only
// the columns its outer query names (sqlite3WindowRewrite), so a join or a
// wide table should not buffer every column of every row. The projection
// reads what its instructions name (windowProjReads); every other reader of
// the batch reads only its operand block, except in the shapes kept whole:
//
//   - A coalesce chain resolves a collation against the row's values
//     (windowRowCtxs).
//   - A step-arg program reads the row's columns.
//   - The peer-loop check (windowPeerLoopImmune) tells a source's rows apart
//     by their columns and rowid, so it keeps each rowid, and the columns of
//     a source whose rowid may not tell its rows apart.
func windowStoredSlots(plan *windowPlan, srcs []joinSource) []bool {
	if plan.nRowids != len(srcs) {
		return nil
	}
	for _, sc := range plan.scopes {
		if sc.coalesceFallback != nil || sc.coalesced != nil {
			return nil
		}
	}
	for i := range plan.calls {
		if windowStepArgsLowerable(&plan.calls[i]) || windowAggFallsBackToStepArgs(&plan.calls[i]) {
			return nil
		}
	}
	for _, s := range srcs {
		if s.scope.offset+len(s.tbl.cols) > plan.nCols {
			return nil
		}
	}
	read, ok := windowProjReads(plan)
	if !ok {
		return nil
	}
	if plan.loopOnlyStrict {
		for i, s := range srcs {
			read[plan.nCols+i] = true
			if !rowidNamesRow(s) {
				for j := range s.tbl.cols {
					read[s.scope.offset+j] = true
				}
			}
		}
	}
	if !slices.Contains(read, false) {
		return nil
	}
	return read
}

// rowidNamesRow reports whether a source's rowid tells its rows apart: a
// rowid table read in place, not a view, subquery, CTE or virtual table.
func rowidNamesRow(s joinSource) bool {
	t := s.tbl
	return t != nil && t.root != 0 && t.root != schemaRootPage && !t.withoutRowid &&
		s.derived == nil && s.vtabItem == nil && s.cteItem == nil && len(s.memberScopes) == 0 && s.groupRowids == 0
}

// specOutwardAggInSubquery reports whether e, one PARTITION BY / ORDER BY key
// of a window spec, contains inside a subquery a bare aggregate whose argument
// names a column of this query's FROM (scopes). resolve.c then re-associates
// the aggregate here (sqlite3ReferencesSrcList answers 1), making the window
// query an aggregate query that emits a row even over an empty table, which
// this path does not model (window1.test 42.4).
//
// A name also in the subquery's own FROM binds there and the aggregate stays;
// aggShadow proves that for base tables, views and item-qualified references.
// For a CTE or derived table a name that merely could be this query's still
// counts (a decline where C would stay). A name not in this query's FROM
// cannot re-associate, so "ORDER BY (SELECT sum(y) FROM t2)" stays served.
//
// It fails safe: an unrecognized node answers yes. exprHasAggregate cannot be
// the leaf test since it stops at a SubqueryExpr.
func specOutwardAggInSubquery(pager *ReadOnlyPager, e Expr, scopes []tableScope) bool {
	return outwardAggExpr(e, scopes, &aggShadow{pager: pager})
}

func outwardAggExpr(e Expr, scopes []tableScope, sh *aggShadow) bool {
	switch x := e.(type) {
	case nil, LiteralExpr, ColumnExpr, ParamExpr, windowResultExpr:
		return false
	case groupAggExpr, groupKeyExpr, groupBareColExpr:
		// An aggregate-result placeholder is already associated (its owner is
		// C's pExpr->pAggInfo, expr.c:4996/5342), so it cannot re-associate
		// here. Without this arm it hit the fail-safe "yes" and declined
		// window1.test#40, "SELECT (SELECT count(a) OVER (ORDER BY sum(a)) +
		// total(a) OVER()) FROM t1", whose sum(a) is hoisted to the enclosing
		// query.
		return false
	case SubqueryExpr:
		return outwardAggSelect(x.Stmt, scopes, sh)
	case ExistsExpr:
		return outwardAggSelect(x.Stmt, scopes, sh)
	case FuncExpr:
		if x.Over == nil && isAggregateCall(x) && aggArgNamesScopeColumn(x, scopes, sh) {
			return true
		}
		for _, a := range x.Args {
			if outwardAggExpr(a, scopes, sh) {
				return true
			}
		}
		if outwardAggExpr(x.Filter, scopes, sh) {
			return true
		}
		for _, ob := range x.orderByExprs() {
			if outwardAggExpr(ob, scopes, sh) {
				return true
			}
		}
		if x.Over != nil {
			// A window's OWN spec, which walkExprShallow (and so
			// exprHasAggregate) stops at -- and which is exactly where
			// window1.test 42.4 writes the re-associating aggregate. A "OVER
			// <name>" reference's spec lives in its statement's WINDOW clause,
			// walked by outwardAggSelect.
			for _, pe := range x.Over.PartitionBy {
				if outwardAggExpr(pe, scopes, sh) {
					return true
				}
			}
			for _, ot := range x.Over.OrderBy {
				if outwardAggExpr(ot.Expr, scopes, sh) {
					return true
				}
			}
		}
		return false
	case UnaryExpr:
		return outwardAggExpr(x.X, scopes, sh)
	case BinaryExpr:
		return outwardAggExpr(x.L, scopes, sh) || outwardAggExpr(x.R, scopes, sh)
	case IsNullExpr:
		return outwardAggExpr(x.X, scopes, sh)
	case InExpr:
		if x.Sub != nil && outwardAggSelect(x.Sub, scopes, sh) {
			return true
		}
		if outwardAggExpr(x.X, scopes, sh) {
			return true
		}
		for _, a := range x.List {
			if outwardAggExpr(a, scopes, sh) {
				return true
			}
		}
		return false
	case BetweenExpr:
		return outwardAggExpr(x.X, scopes, sh) || outwardAggExpr(x.Lo, scopes, sh) || outwardAggExpr(x.Hi, scopes, sh)
	case LikeExpr:
		return outwardAggExpr(x.X, scopes, sh) || outwardAggExpr(x.Pattern, scopes, sh) || outwardAggExpr(x.Escape, scopes, sh)
	case GlobExpr:
		return outwardAggExpr(x.X, scopes, sh) || outwardAggExpr(x.Pattern, scopes, sh)
	case CollateExpr:
		return outwardAggExpr(x.X, scopes, sh)
	case CastExpr:
		return outwardAggExpr(x.X, scopes, sh)
	case CaseExpr:
		if x.Base != nil && outwardAggExpr(x.Base, scopes, sh) {
			return true
		}
		for _, w := range x.Whens {
			if outwardAggExpr(w.When, scopes, sh) || outwardAggExpr(w.Then, scopes, sh) {
				return true
			}
		}
		return x.Else != nil && outwardAggExpr(x.Else, scopes, sh)
	default:
		// Unrecognized node: assume it may hide one. See the doc comment.
		return true
	}
}

// outwardAggSelect is specOutwardAggInSubquery's statement half: it reports
// whether stmt -- a subquery of a window's own spec, or one nested inside one --
// writes a bare aggregate that re-associates with the query holding scopes.
// It walks every expression position, and recurses through nested subqueries,
// compound arms, derived tables and CTE bodies, because resolve.c's outward
// walk reaches all of them.
func outwardAggSelect(stmt *SelectStmt, scopes []tableScope, sh *aggShadow) bool {
	if stmt == nil {
		return false
	}
	sh = sh.enter(stmt)
	visit := func(e Expr) bool { return outwardAggExpr(e, scopes, sh) }
	for _, c := range stmt.Columns {
		if !c.Star && visit(c.Expr) {
			return true
		}
	}
	for _, it := range stmt.From {
		if it.Subquery != nil && outwardAggSelect(it.Subquery, scopes, sh) {
			return true
		}
		if visit(it.On) {
			return true
		}
	}
	if visit(stmt.Where) || visit(stmt.Having) {
		return true
	}
	for _, g := range stmt.GroupBy {
		if visit(g) {
			return true
		}
	}
	for _, ot := range stmt.OrderBy {
		if visit(ot.Expr) {
			return true
		}
	}
	for _, nw := range stmt.Windows {
		if nw.Spec == nil {
			continue
		}
		for _, pe := range nw.Spec.PartitionBy {
			if visit(pe) {
				return true
			}
		}
		for _, ot := range nw.Spec.OrderBy {
			if visit(ot.Expr) {
				return true
			}
		}
	}
	for _, arm := range stmt.Compound {
		if outwardAggSelect(arm.Stmt, scopes, sh) {
			return true
		}
	}
	for _, cte := range stmt.CTEs {
		if outwardAggSelect(cte.Select, scopes, sh) {
			return true
		}
	}
	return false
}

// aggShadow is the FROM clauses of the subqueries between an aggregate and the
// window query, innermost last. A column reference one of them binds never
// reaches the window query: resolve.c's lookupName stops at the first
// NameContext that answers ("if( cnt ) break;", resolve.c:703, before
// "pNC = pNC->pNext;", :704), so "max(n)" in "(SELECT max(n) FROM b b2 ...)"
// is the subquery's own aggregate whatever the window query's FROM holds.
//
// An item whose columns this cannot learn -- a derived table, a table-valued
// function, a CTE -- still binds a QUALIFIED reference to its own name, but
// shadows no unqualified one: that name then counts as possibly the window
// query's, the declining direction the doc comment above describes.
type aggShadow struct {
	pager  *ReadOnlyPager
	levels [][]aggShadowItem
}

type aggShadowItem struct {
	name  string
	cols  []columnInfo
	rowid bool
}

// enter returns sh with stmt's FROM pushed as the innermost level.
func (sh *aggShadow) enter(stmt *SelectStmt) *aggShadow {
	level := make([]aggShadowItem, 0, len(stmt.From))
	for _, it := range stmt.From {
		item := aggShadowItem{name: it.Alias}
		if item.name == "" {
			item.name = it.Table
		}
		_, isCTE := sh.pager.lookupCTE(it.Table)
		for _, cte := range stmt.CTEs {
			isCTE = isCTE || equalFoldName(cte.Name, it.Table)
		}
		if it.Subquery == nil && !it.TableFunc && it.Table != "" && it.Schema == "" && !isCTE && sh.pager != nil {
			if rt, err := sh.pager.resolveTable(it.Table); err == nil {
				item.cols, item.rowid = rt.cols, !rt.withoutRowid
			} else if pcv, ok, verr := sh.pager.resolveViewByName(it.Table); verr == nil && ok {
				// A view's columns are its body's output names; it has no
				// rowid of its own to shadow.
				if vcols, cerr := sh.pager.viewColumnInfos(it.Table, pcv); cerr == nil {
					item.cols = vcols
				}
			}
		}
		level = append(level, item)
	}
	return &aggShadow{pager: sh.pager, levels: append(slices.Clone(sh.levels), level)}
}

// binds reports whether some level of sh answers ce before the window query
// could.
func (sh *aggShadow) binds(ce ColumnExpr) bool {
	for _, level := range sh.levels {
		for _, it := range level {
			if ce.Qualifier != "" {
				if equalFoldName(ce.Qualifier, it.name) {
					return true
				}
				continue
			}
			for _, c := range it.cols {
				if equalFoldName(c.Name, ce.Name) {
					return true
				}
			}
			if it.cols != nil && it.rowid && isRowidAliasName(ce.Name) {
				return true
			}
		}
	}
	return false
}

// aggArgNamesScopeColumn reports whether any column reference anywhere in fc's
// arguments (or its FILTER), INCLUDING inside their own subqueries, resolves
// against scopes. Descending into those subqueries is the whole point: the
// statement this rule exists for writes "sum((SELECT x AS c UNION SELECT 1234
// ORDER BY c))", where x is the only reference and it lives one subquery down.
// aggArgHasLocalColumnRef (sql_agg.go) stops at a SubqueryExpr and so cannot
// see it.
func aggArgNamesScopeColumn(fc FuncExpr, scopes []tableScope, sh *aggShadow) bool {
	local := &evalCtx{tables: scopes}
	found := false
	var walkE func(Expr)
	var walkS func(*SelectStmt)
	walkE = func(e Expr) {
		if found || e == nil {
			return
		}
		switch x := e.(type) {
		case ColumnExpr:
			if sh.binds(x) {
				break
			}
			if _, _, _, _, err := resolveColumn(local, x.Qualifier, x.Name); err == nil {
				found = true
			}
		case SubqueryExpr:
			walkS(x.Stmt)
		case ExistsExpr:
			walkS(x.Stmt)
		case InExpr:
			walkS(x.Sub)
			walkE(x.X)
			for _, it := range x.List {
				walkE(it)
			}
		case FuncExpr:
			for _, a := range x.Args {
				walkE(a)
			}
			walkE(x.Filter)
			for _, ob := range x.orderByExprs() {
				walkE(ob)
			}
			if x.Over != nil {
				for _, pe := range x.Over.PartitionBy {
					walkE(pe)
				}
				for _, ot := range x.Over.OrderBy {
					walkE(ot.Expr)
				}
			}
		case UnaryExpr:
			walkE(x.X)
		case BinaryExpr:
			walkE(x.L)
			walkE(x.R)
		case IsNullExpr:
			walkE(x.X)
		case BetweenExpr:
			walkE(x.X)
			walkE(x.Lo)
			walkE(x.Hi)
		case LikeExpr:
			walkE(x.X)
			walkE(x.Pattern)
			walkE(x.Escape)
		case GlobExpr:
			walkE(x.X)
			walkE(x.Pattern)
		case MatchExpr:
			walkE(x.X)
			walkE(x.Pattern)
		case CollateExpr:
			walkE(x.X)
		case CastExpr:
			walkE(x.X)
		case CaseExpr:
			walkE(x.Base)
			for _, w := range x.Whens {
				walkE(w.When)
				walkE(w.Then)
			}
			walkE(x.Else)
		case RowExpr:
			for _, it := range x.Elems {
				walkE(it)
			}
		case LiteralExpr, ParamExpr, windowResultExpr:
		default:
			// An unrecognized node might hold a reference this rule must see.
			// Report one, exactly as specOutwardAggInSubquery's own default
			// does: over-reporting costs a decline, under-reporting is wrong.
			found = true
		}
	}
	walkS = func(stmt *SelectStmt) {
		if found || stmt == nil {
			return
		}
		for _, c := range stmt.Columns {
			if !c.Star {
				walkE(c.Expr)
			}
		}
		for _, it := range stmt.From {
			walkE(it.On)
			walkS(it.Subquery)
		}
		walkE(stmt.Where)
		walkE(stmt.Having)
		for _, g := range stmt.GroupBy {
			walkE(g)
		}
		for _, ot := range stmt.OrderBy {
			walkE(ot.Expr)
		}
		for _, arm := range stmt.Compound {
			walkS(arm.Stmt)
		}
		for _, cte := range stmt.CTEs {
			walkS(cte.Select)
		}
	}
	for _, a := range fc.Args {
		walkE(a)
	}
	walkE(fc.Filter)
	for _, ob := range fc.orderByExprs() {
		walkE(ob)
	}
	return found
}

// isWindowFunctionName reports whether name is a ranking/positional function
// that exists only as a window function (as opposed to an aggregate used with
// OVER, which isAggregateCall recognizes).
func isWindowFunctionName(name string) bool {
	switch name {
	case "row_number", "rank", "dense_rank", "cume_dist", "percent_rank",
		"ntile", "lead", "lag", "first_value", "last_value", "nth_value":
		return true
	}
	return false
}

// windowMinMaxLastWins reports whether a min()/max() over this frame resolves
// a TIE to the later value. See aggItem.minMaxLastWins for the C and the
// measurement; the two guards here are window.c's own, "pWin->eStart !=
// TK_UNBOUNDED" (window.c:1428) and "pMWin->regStartRowid==0" (window.c:1700),
// the second of which is set only by an EXCLUDE clause (window.c:1416).
func windowMinMaxLastWins(f *WindowFrame) bool {
	if f == nil {
		return false // the default frame starts at UNBOUNDED PRECEDING
	}
	if f.Exclude {
		return false
	}
	return f.Start.Type != FrameUnboundedPreceding
}
