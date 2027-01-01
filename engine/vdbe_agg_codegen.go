// Compiles the two aggregate shapes of a SELECT: a whole-table aggregate
// (compileScanAggregate) and GROUP BY (compileScanGroupBy), dispatched from
// compileSelectScan. Planning is planNoGroupAggregate / planGroupByStmt; the
// nested-loop skeleton is emitJoinLoops'; accumulation is the aggregate opcodes
// (vdbe_agg.go). Anything not handled faithfully is errVDBEUnsupported.
//
// Whole-table aggregate:
//
//	OpenRead(each); AggReset; [nested Rewind->end/Next->loop per table]
//	  WHERE?, AggStep(joined cursors); [/nested]; Close(each);
//	AggResult(out) x N; ResultRow; Halt
//
// GROUP BY via sorter (C's shape):
//
//	scan:  OpenRead(each); SorterOpen s1(key=groupExprs);
//	       [nested Rewind->scanEnd/Next->loop per table]
//	         WHERE?, compute groupExprs, read every table's columns + rowid,
//	         MakeRecord[keys..,cols..,rowids..,seq,groupVals..], SorterInsert s1;
//	       [/nested]; Close(each)
//	drain: SorterSort s1->done; loop2: SorterData->rowRec, RecordColumn x nGroup
//	       + MakeRecord->rowKeyRec,
//	       read scan-order sequence number; on a NEW group (GroupSame vs
//	       curKeyRec fails) EMIT the previous group; (re)AggReset + remember
//	       key/min-seq; AggStep(row); SorterNext->loop2; EMIT the final group;
//	       done: ...
//	EMIT: AggResult(out) x N -> outBase; HAVING? AggResult(having), skip if
//	      false/NULL; then either ResultRow (LIMIT/OFFSET-gated) for the
//	      unordered case, or MakeRecord[orderKeys..,minSeq,out..] +
//	      SorterInsert s2 for the ORDER BY case.
package engine

import (
	"fmt"
	"slices"
	"strings"
)

// compileScanAggregate compiles a whole-table (no GROUP BY) aggregate, possibly
// over a join. c already has every source's cursor and scope installed; this
// supplies emitJoinLoops' innermost body: OpAggStep over the row every source's
// cursor currently holds (gatherCursorRow).
func compileScanAggregate(c *compiler, stmt *SelectStmt, srcs []joinSource, scopes []tableScope) (*Program, error) {
	// The select list and HAVING run in the finalize phase, after sqlite3WhereEnd
	// restored nQueryLoop (where.c:7484), unlike a plain scan's select list. Since
	// WHERE and select-list positions are not tracked here, distrust nQueryLoop for
	// everything compiled beneath c (see compiler.nQueryLoopKnown). The saved values
	// keep the FROM planning's trust for withFromPlanTrust below.
	savedNQueryLoop, savedNQueryLoopKnown := c.nQueryLoop, c.nQueryLoopKnown
	c.nQueryLoopKnown = false
	// A whole-table aggregate yields exactly one row, so ORDER BY cannot reorder
	// anything, but its terms are still validated at prepare time
	// (validateNoGroupOrderByTerm). "*" cannot combine with an aggregate.
	//
	// HAVING filters the single implicit group: "SELECT count(*) FROM empty HAVING
	// count(*)=0" still answers one row, which is why this is not "GROUP BY
	// <constant>" (an empty table has zero groups).
	for _, sc := range stmt.Columns {
		if sc.Star {
			return nil, fmt.Errorf("%w: \"*\" with an aggregate", errVDBEUnsupported)
		}
	}

	// outer=nil: this is a plan-time (compile-time) call with no runtime
	// evalCtx available -- see planNoGroupAggregate's doc comment. This means
	// an aggregate argument that mixes a local column with a PURELY outer-
	// correlated one (planNoGroupAggregate's hasLocal relaxation) still
	// compiles fine as far as planNoGroupAggregate itself is concerned (that
	// check needs scopes alone, not outer) -- see bindAggOuterRefs just below
	// for which of those shapes it can reach and which it still declines.
	outCols, items, allAggs, magnet, usesGroupBare, perr := planNoGroupAggregate(stmt, scopes, nil, c.pager.colNameMode(), c.outer)
	if perr != nil {
		// An aggregate this query does not own belongs to an ENCLOSING one, and
		// is HOISTED there when that query can be found (vdbe_agg_hoist.go) --
		// the enclosing compile then restarts as an aggregate query and this one
		// is compiled again, this time with the call gone. Any error will do to
		// unwind: the retry keys off the recorded spec, not off this error.
		if ae, ok := asAggAssociationError(perr); ok && hoistAggregatesOutward(c.outer, stmt, ae) {
			return nil, fmt.Errorf("%w: aggregate belongs to an enclosing query", errVDBEUnsupported)
		}
		if err := c.aggNoSuchColumn(perr); err != nil {
			return nil, err
		}
		// A real planning error (correlated aggregate argument, unsupported/
		// wrong-arity aggregate, ...): surfaced as a compile decline, which
		// (there is no fallback) reaches the caller as an error.
		return nil, declineOrSemantic(perr)
	}
	// ...and the mirror image: aggregates SOME INNER query handed to this one
	// (see this compile's own hoisted list, installed by compileSelectScanRow's
	// retry). Each becomes an ordinary accumulator of this query, stepped over
	// this query's own rows, whose finalized value is substituted into the
	// subquery body at OpAggResult time.
	if len(c.hoisted) > 0 {
		hoistAggs, herr := planHoistedAggs(items, c.hoisted)
		if herr != nil {
			return nil, herr
		}
		allAggs = append(allAggs, hoistAggs...)
	}
	// Resolve outer references in the aggregate arguments and items. A correlated
	// sub-Program reached via execWithParent rebuilds its outer chain from the live
	// parent frames (Program.OuterFrames / buildOuterEvalCtx). What still declines
	// is what has no faithful runtime answer; see bindAggOuterRefs.
	if ok, missing := bindAggOuterRefs(c, allAggs, itemExprsOf(items)...); !ok {
		if missing != nil {
			return nil, missing
		}
		return nil, fmt.Errorf("%w: aggregate argument correlated to an enclosing query this compiler cannot reach", errVDBEUnsupported)
	}

	// A select-list subquery is served: OpAggResult anchors a correlated one to the
	// group's anchor row, the row a bare column in the same item reads. A subquery
	// inside an aggregate's argument is evaluated per scanned row, as in C.

	// ORDER BY validation (see this function's doc comment): every term must
	// resolve exactly like query.go's own ORDER BY rules (resolveOrderKeys/
	// planGroupByStmt) -- an ordinal into outCols, a select-list alias, or a
	// genuine source column -- but nothing is ever emitted for it (the single
	// result row can't be reordered). An invalid term is a real, user-visible
	// C-SQLite rejection, not a capability gap, so it is wrapped
	// errVDBESemantic to PROPAGATE as the statement's actual error.
	for oi, ot := range stmt.OrderBy {
		if err := validateNoGroupOrderByTerm(c, ot, outCols, oi+1); err != nil {
			return nil, err
		}
	}

	// Same anchor-row precondition the GROUP BY compiler applies: a whole-table
	// aggregate has exactly one group, but a bare column in it still reads the
	// anchor, and SQLite's own min/max optimization is an index seek that lands
	// on a different TIED row than a full scan does. exprHasAnchorSubquery (not
	// the wider exprContainsSubquery) so a subquery that is strictly an
	// AGGREGATE's own argument -- e.g. "max((SELECT ...))" -- does not force
	// this guard: see its doc comment for why that shape never reads the
	// anchor at all.
	selSub := false
	for _, oc := range outCols {
		if anchorSubqueryWalk(oc.expr, c.subqueryReadsOuter) {
			selSub = true
			break
		}
	}
	// A whole-table aggregate has no GROUP BY key, so anchorIdentityFixed pins
	// nothing. withFromPlanTrust asks the FROM planning's question, before this
	// function's nQueryLoop reset. Unprovable order arms the run-time anchor
	// certificate (anchor_certificate.go) instead of declining.
	needAnchorCert := false
	subRead := selSub || anchorSubqueryWalk(stmt.Having, c.subqueryReadsOuter)
	for _, ot := range stmt.OrderBy {
		subRead = subRead || anchorSubqueryWalk(ot.Expr, c.subqueryReadsOuter)
	}
	if (usesGroupBare || subRead) &&
		!withFromPlanTrust(c, savedNQueryLoop, savedNQueryLoopKnown, func() bool {
			return anchorPlanOrderProvable(c.pager, c, srcs, scopes, stmt)
		}) {
		if c.outer != nil || subRead {
			return nil, errAnchorPlanOrder(!anchorNoIndexInPlay(c.pager, srcs, scopes, stmt))
		}
		needAnchorCert = true
	}
	// An ORDER-SENSITIVE AGGREGATE needs a row order proven too, for its own
	// reason -- see armOrderSensitive, which takes the SAME proof the anchor
	// does.
	orderProvable := len(allAggs) == 0 || !anyOrderSensitive(allAggs) || !stmt.orderNotC &&
		withFromPlanTrust(c, savedNQueryLoop, savedNQueryLoopKnown, func() bool {
			return aggPlanOrderProvable(c.pager, c, srcs, scopes, stmt)
		})
	armOrderSensitive(orderProvable, allAggs)

	plan := &aggPlan{scopes: scopes, nCols: totalCols(srcs), cursors: cursorsOf(srcs), gathers: gathersOf(srcs), outPlans: items, magnet: magnet}
	plan.distinctSat = len(srcs) == 1 && (srcs[0].distinctSat || distinctArgIsRowid(stmt, srcs, scopes))
	if len(srcs) == 1 && srcs[0].pinDistinct {
		for _, it := range allAggs {
			it.distinctRuns = it.distinct && !it.obUnique
		}
	}

	// HAVING is planned exactly as compileScanGroupBy plans it (planGroupByStmt,
	// sql_group.go): the same planGroupItem call and, for a whole-table
	// aggregate, no GROUP BY key expressions to resolve against.
	// aggPlan.havingPlan / aggSetHaving / OpAggResult already work group-key-
	// less (aggResult passes groupKey == nil for a whole-table aggregate), so
	// nothing below the compiler needed a change.
	if stmt.Having != nil {
		// selectIsAggregateQuery(stmt) here is the SAME aggregateOwnedHere
		// planGroupByStmt computes: stmt is the identical AST on both this
		// compile's first attempt AND any hoistOwnerFor retry (only c.hoisted
		// differs between them), so this stays correctly false across a retry
		// too -- see checkItemSubqueries' own doc for what it gates. c.outer is
		// this compile's own enclosing compiler chain, threaded the same way
		// planGroupByStmt's own outerCompiler parameter is.
		hp, herr := planGroupItem(stmt.Having, nil, nil, nil, scopes, true, stmt.Columns, stmt.From, c.pager, selectIsAggregateQuery(stmt), c.outer)
		if herr != nil {
			return nil, declineOrSemantic(herr)
		}
		plan.havingPlan = hp
		// ...and through the same aggregate-ASSOCIATION check the select list
		// gets inside planNoGroupAggregate. HAVING is planned after that call
		// returns, so its own aggregates used to skip the check entirely and
		// bindAggOuterRefs would then happily bind one whose every column
		// belongs to the enclosing query -- a re-associated aggregate answered
		// per outer row. Verified against C SQLite over t1(a1)=(1,2,3),
		// t2(b1)=(4,5): "SELECT (SELECT sum(b1) FROM t2 HAVING sum(a1)>0) FROM
		// t1" is ONE row (9) there and was THREE here.
		if err := checkAggregateAssociation(hp.aggTemplates, scopes, nil, c.outer); err != nil {
			if nerr := c.aggNoSuchColumn(err); nerr != nil {
				return nil, nerr
			}
			return nil, declineOrSemantic(err)
		}
		// The HAVING clause's own aggregates and its rewritten expression go
		// through the same reference-binding gate the select list's do -- both,
		// exactly as groupPlanRefs feeds them for a GROUP BY query, so a
		// correlated reference in HAVING is SERVED where bindAggOuterRefs can
		// reach it and declined only where it cannot.
		if ok, missing := bindAggOuterRefs(c, hp.aggTemplates, hp.rewritten); !ok {
			if missing != nil {
				return nil, missing
			}
			return nil, fmt.Errorf("%w: HAVING aggregate argument correlated to an enclosing query", errVDBEUnsupported)
		}
		// A HAVING accumulator is stepped over the same rows the select list's
		// are, so it needs the same row-order proof (this is the shape "SELECT
		// count(*) FROM t1,t2 WHERE ... HAVING group_concat(t2.c)='...'", whose
		// select list is order-free). Planned after the arming above, so it is
		// armed here.
		armOrderSensitive(!anyOrderSensitive(hp.aggTemplates) || !stmt.orderNotC &&
			withFromPlanTrust(c, savedNQueryLoop, savedNQueryLoopKnown, func() bool {
				return aggPlanOrderProvable(c.pager, c, srcs, scopes, stmt)
			}), hp.aggTemplates)
	}
	// A hoisted min()/max() is one of THIS query's aggregates, so it is a census
	// site for the anchor row every bare column and correlated subquery reads,
	// one minMaxCensus cannot see (honoredWithHoisted).
	calls := itemHoistedCalls(append(append([]*itemPlan(nil), items...), plan.havingPlan)...)
	for _, sp := range c.hoisted {
		calls = append(calls, sp.call)
	}
	var herr error
	if plan.magnet, herr = honoredWithHoisted(stmt, calls, plan.magnet, false); herr != nil {
		return nil, herr
	}
	if needAnchorCert {
		chk, ok := anchorCheckFor(append(append([]*itemPlan(nil), items...), plan.havingPlan))
		if !ok {
			return nil, errAnchorPlanOrder(!anchorNoIndexInPlay(c.pager, srcs, scopes, stmt))
		}
		plan.anchorCheck = chk
	}
	// Every item's rewritten tree, compiled against the registers holding this
	// group's finalized accumulators and anchor row -- select.c:8905/:8909's own
	// pair, finalizeAggFunctions and then ordinary expression coding. That is
	// past sqlite3WhereEnd, so under the PRE-loop nQueryLoop.
	c.nQueryLoop, c.nQueryLoopKnown = savedNQueryLoop, savedNQueryLoopKnown
	itemErr := compileAggItemPrograms(c.pager, c, plan)
	c.nQueryLoopKnown = false
	if itemErr != nil {
		return nil, itemErr
	}

	initAddr := c.emit(Instruction{Op: OpInit})
	c.patch(initAddr, 1)
	c.emit(Instruction{Op: OpAggReset, P4: plan})

	resultBase := c.allocN(len(outCols))
	boundJump := -1
	if root, max, ok := minMaxRowidQuery(c, stmt, srcs, plan, len(outCols)); ok {
		p3 := 0
		if max {
			p3 = 1
		}
		boundJump = c.emit(Instruction{Op: OpRowidBound, P1: resultBase, P3: p3, P4: root})
	}

	// Constant-key seeks, as compileScanPlain does: without them an aggregate
	// full-scanned even when the WHERE pinned a rowid or indexed column (count(*)
	// with "sec = ?" took 23.7 ms vs 5 us for the row-returning form at 30k rows).
	// Safe because it only restricts candidates (the conjunct stays in the WHERE),
	// and the order is unchanged: a rowid key pins one row, and an equality on an
	// index's leading column visits rows in ascending rowid, their full-scan order.
	// Order matters here for group_concat and the min()/max() anchor. A join's
	// levels take rowid bounds too, which keep it as well: without them an inner
	// level read its whole table once per outer row. A range on one table's
	// index seeks too, as C's does, for the loop the kernels hand back: over
	// a column holding TEXT among its INTEGERs that loop sorted the whole
	// table.
	planConstantKeySeeks(c, srcs, stmt.Where, len(srcs) > 1, true)
	planBillMinMax(c, srcs, stmt)

	// Predicate pushdown: see compileScanPlain (vdbe_scan.go). buckets prune at
	// their join level; this body tests only the deferred residue. (The local
	// `plan` here is the aggregate plan, so the pushdown plan is jplan.)
	jplan := joinPushdownPlan(c, srcs, scopes, stmt.Where)
	if len(jplan.buckets) == 1 {
		jplan.buckets[0] = consumedFirst(c, srcs, jplan.buckets[0])
	}
	// Index-driven inner-side seeks (annotateJoinSeeks, vdbe_join_seek.go): the
	// seek preserves ascending-rowid (full-scan) inner order, so an
	// order-sensitive aggregate (e.g. group_concat) sees the same row sequence.
	annotateJoinSeeks(c, srcs, jplan)
	deferredWhere := andConjuncts(jplan.deferred)

	// Aggregate argument lowering (planAggArgRegs): the registers are reserved
	// here, ONCE, and computed into from the body below -- which a LEFT/FULL
	// JOIN emits more than once.
	plan.rowFree = !usesGroupBare && !subRead && stmt.Having == nil && plan.anchorCheck == nil && !anyAggOrderBy(allAggs)
	loweredArgs, argsErr := planAggArgRegs(c, plan, false, srcs, nil)
	if argsErr != nil {
		return nil, argsErr
	}
	planVirtualReads(c, stmt, srcs, scopes, plan)

	body := func() error {
		var whereJumps []int
		if deferredWhere != nil {
			// deferredWhere is andConjuncts of plan.deferred -- itself a set of
			// genuine top-level WHERE AND-conjuncts (splitTopLevelAnd, join.go)
			// recombined into one AND tree -- see emitJoinLevel's identical guard
			// (vdbe_join_codegen.go) and compiler.inWhereConjunct's doc comment.
			var werr error
			whereJumps, werr = c.whereFalseJumps(deferredWhere)
			if werr != nil {
				return werr
			}
		}
		if err := emitAggSteps(c, loweredArgs, func(seg int) {
			c.emit(Instruction{Op: OpAggStep, P2: seg, P3: 0, P4: plan})
		}); err != nil {
			return err
		}
		for _, j := range whereJumps {
			c.patch(j, c.here())
		}
		return nil
	}
	// The scan body runs with every cursor on the current row, so a correlated
	// subquery in the WHERE or grouping keys may read them (rowLive), as in
	// compileScanPlain (e_fkey.test). Restored afterwards: the result phase is not
	// row-live.
	savedRowLive, savedOrderFree := c.rowLive, c.rowOrderFree
	c.rowLive = true
	// A bare column in HAVING reads the anchor row as one in the select list
	// does, but usesGroupBare counts only the select list: so no HAVING at all.
	c.rowOrderFree = !usesGroupBare && !subRead && stmt.Having == nil && !anyOrderSensitive(allAggs)
	err := aggLoopNQueryLoop(c, savedNQueryLoopKnown, func() error { return emitJoinLoops(c, srcs, jplan, body) })
	c.rowLive, c.rowOrderFree = savedRowLive, savedOrderFree
	if err != nil {
		return nil, err
	}
	if len(srcs) == 1 && isSimpleCountShape(stmt) {
		// C counts this table's rows with OP_Count, never planning a loop.
		if pl, ok := simpleCountPlan(c.pager, &srcs[0], stmt); ok {
			c.scanPlan(srcs[0].scope.cursor, pl)
		} else {
			delete(c.scanPlans, srcs[0].scope.cursor)
		}
	}

	// Finalize + evaluate every output item into the result registers. This
	// always runs (even when LIMIT 0 / OFFSET>=1 will suppress the row), so any
	// evaluation error still surfaces.
	conv := plan.converts()
	outputs := func() {
		if !c.isExistsBody(stmt) {
			// See isExistsBody: the output list of an EXISTS is never evaluated.
			for i := range outCols {
				c.emit(Instruction{Op: OpAggResult, P1: resultBase + i, P3: -1, P4: &aggResultInfo{plan: plan, set: aggSetOut, idx: i, conv: conv}})
			}
		}
	}
	if !conv || plan.havingPlan == nil {
		outputs()
	}
	skipRow := (stmt.Offset != nil && *stmt.Offset >= 1) || (stmt.Limit != nil && *stmt.Limit == 0)
	// HAVING gates the one row, evaluated AFTER the outputs so an evaluation
	// error in either surfaces in the same order it always did. False or NULL
	// suppresses the row entirely ("SELECT count(*) FROM t1 HAVING NULL" and
	// "... HAVING 'abc'" both return zero rows -- verified directly), which is
	// the one way a whole-table aggregate can fail to return its single row.
	// When an IN converts a group value the items run in C's order instead:
	// every aggregate finalized, HAVING, then the select list.
	havingJump := -1
	if plan.havingPlan != nil {
		havingReg := c.alloc()
		if conv {
			c.emit(Instruction{Op: OpAggResult, P1: havingReg, P3: -1, P4: &aggResultInfo{plan: plan, set: aggSetFinal, conv: true}})
		}
		c.emit(Instruction{Op: OpAggResult, P1: havingReg, P3: -1, P4: &aggResultInfo{plan: plan, set: aggSetHaving, idx: 0, conv: conv}})
		havingJump = c.emit(Instruction{Op: OpIfNot, P1: havingReg, P3: 1})
		if conv {
			outputs()
		}
	}
	if boundJump >= 0 {
		c.patch(boundJump, c.here())
	}
	if !skipRow {
		c.emit(Instruction{Op: OpResultRow, P1: resultBase, P2: len(outCols)})
	}
	if havingJump >= 0 {
		c.patch(havingJump, c.here())
	}
	c.emit(Instruction{Op: OpHalt})

	return &Program{
		Insns:      c.insns,
		NReg:       c.nReg,
		NCursors:   c.nCursor,
		NSubCache:  c.nSub,
		NResultCol: len(outCols),
		ColNames:   outColNames(outCols),
		Correlated: c.correlated,
		scanPlans:  c.scanPlans,
	}, nil
}

// aggPlanTemplates returns every accumulator template plan's opcodes step over
// one scanned row, in the ORDER the runtime steps them (aggStep, vdbe_agg.go):
// the min()/max() census sites first -- magnetWalk runs before any item set --
// then the select list's, HAVING's and the GROUP BY ORDER BY terms'. Each
// template is returned once even when two item plans share one, so a caller
// that emits code per template does not emit it twice.
func aggPlanTemplates(plan *aggPlan) []*aggItem {
	out, _ := aggPlanStepOrder(plan)
	return out
}

// aggPlanStepOrder is aggPlanTemplates plus nMagnet, the number of leading
// templates that are min()/max() census sites. The census is indivisible:
// magnetWalk steps every site and then reads their verdict to choose the
// anchor, so no segment boundary may fall inside it. In C census sites are
// ordinary aggregates interleaved with the rest (select.c:6938); here they run
// first, and planAggArgRegs keeps them in one segment.
func aggPlanStepOrder(plan *aggPlan) (tmpls []*aggItem, nMagnet int) {
	seen := map[*aggItem]bool{}
	add := func(items []*aggItem) {
		for _, t := range items {
			if t != nil && !seen[t] {
				seen[t] = true
				tmpls = append(tmpls, t)
			}
		}
	}
	if plan.magnet != nil {
		add(plan.magnet.sites)
	}
	nMagnet = len(tmpls)
	for _, it := range plan.outPlans {
		if it != nil {
			add(it.aggTemplates)
		}
	}
	if plan.havingPlan != nil {
		add(plan.havingPlan.aggTemplates)
	}
	for _, op := range plan.orderPlans {
		if op.item != nil {
			add(op.item.aggTemplates)
		}
	}
	return tmpls, nMagnet
}

// planAggArgRegs reserves the registers for each accumulator's per-row
// expressions (FILTER, argument, group_concat separator / json_group_object
// value) and records them on the template (aggItem.rowRegs); emitAggArgRegs
// fills them before the step opcode, so aggItem.step reads values instead of
// walking expressions. This is updateAccumulator's shape (select.c:6808): the
// argument list coded into a temp range (select.c:6902) and handed to
// OP_AggStep (6942), with the FILTER a jump over both (select.c:6854).
//
// Two row sources:
//
//   - drain == nil: accumulators step from live cursors in the scan body
//     (OpAggStep, OpHashAggStep); compileExpr codes column reads as OpColumn.
//   - drain != nil: the sorted GROUP BY drain steps after the scan closed, off
//     the sorter record. aggDrainRow loads the referenced columns into a register
//     block under a regScope; the rest codes normally. That is C's split:
//     updateAccumulator inside the drain loop with useSortingIdx set
//     (select.c:8704, 8607), reading leaves from the pseudo-table over the record
//     (expr.c:4995).
//
// Rules:
//
//   - A FILTER is a jump, so an accumulator whose FILTER cannot be lowered
//     lowers nothing; a filtered-out row's argument must not be evaluated (e.g.
//     "sum(abs(y)) FILTER (WHERE 0)" must not raise overflow).
//   - A step body that can raise (aggStepBodyMayRaise) ends a step segment: C
//     codes aggregate i's arguments and step before aggregate i+1's arguments
//     (select.c:6824), so a later argument's error must not precede an earlier
//     body's. Later accumulators get the next segment (aggItem.stepSeg) and a
//     fresh step opcode (emitAggSteps). Segments coalesce wherever the boundary
//     is unobservable, so ordinary plans emit one step opcode per row. The
//     census block (aggPlanStepOrder) is never cut.
//   - grouped: the JSON subtype is dropped at the leaf (stripRowSubtype), as in
//     C, so nothing is refused for it.
//   - drain: an expression whose leaves the record cannot supply is refused
//     (aggDrainRow.lowerable); today only MATCH and fts aux calls.
//
// A refusal is the statement's error (errVDBEUnsupported); aggItem.rowValue
// reads only the register.
//
// Registers are allocated once here and filled by emitAggArgRegs, because
// emitJoinLevel emits the body more than once for LEFT/FULL/RIGHT joins; a
// register per emission made matched rows read a register only the
// NULL-extension path wrote (distinctagg.test 6.1). C reserves its range once
// per AggInfo too (select.c:6652).
func planAggArgRegs(c *compiler, plan *aggPlan, grouped bool, srcs []joinSource, drain *aggDrainRow) (aggArgPlan, error) {
	// The strip is the hash path's only: the sorted drain's record already lost the
	// subtype (OpSorterData's P3), and a row block that cannot carry one has
	// nothing to lose (aggRowCanCarrySubtype). It applies at the leaves, as in C.
	stripLeaves := grouped && drain == nil && aggRowCanCarrySubtype(srcs)
	// Likewise the REAL a sorter read gives a REAL column (aggPlan.realCols):
	// the drain applies it as it loads the record, the hash path at the leaves.
	realLeaves := grouped && drain == nil && (plan.realCols != nil || plan.intCols != nil)
	// The drain is the only row source that refuses anything, and after a
	// refusal there is nowhere else to go: RULE #1 makes an expression the
	// compiler cannot lower the STATEMENT's error, not a route to something
	// that walks it.
	refuse := func(e Expr) error {
		if drain == nil || drain.lowerable(c, e) {
			return nil
		}
		return fmt.Errorf("%w: an aggregate's per-row expression over a sorted GROUP BY drain reads something the sorter record cannot serve (%T)", errVDBEUnsupported, e)
	}
	if plan.rowFree && plan.magnet != nil && len(plan.magnet.sites) > 0 {
		// The census only picks the anchor row, and with rowFree nothing reads
		// it: its sites are neither coded nor stepped, so a min() or max()
		// evaluates its argument once a row, as C's, which is its own census.
		plan.magnet = &magnetPlan{allocS: true}
	}
	var lowered []*aggItem
	tmpls, nMagnet := aggPlanStepOrder(plan)
	seg := 0
	raised := false // a point that can raise is already coded in segment seg
	for i, it := range tmpls {
		it.rowRegs = [3]int{}
		if raised && i >= nMagnet {
			// C's boundary, taken: everything from here on is coded for the
			// NEXT step opcode, so nothing it evaluates can precede the raising
			// point above. i >= nMagnet because the census block is one unit
			// with no interior boundary to take -- see aggPlanStepOrder.
			seg++
			raised = false
		}
		it.stepSeg = seg
		if i >= nMagnet {
			if canon := aggSameRowInputs(tmpls[nMagnet:i], it); canon != nil {
				// C merges identical calls into one AggInfo slot (expr.c:7478);
				// here the second keeps its accumulator but reads the first's
				// registers, already filled this row.
				it.rowRegs = canon.rowRegs
				it.obRegs = nil
				continue
			}
		}
		stamped := false
		for _, which := range [3]int{aggExprFilter, aggExprArg, aggExprSep} {
			e := it.rowExpr(which)
			if e == nil {
				continue // count(*) has no argument; most kinds no separator
			}
			if err := refuse(e); err != nil {
				return aggArgPlan{}, err
			}
			it.rowRegs[which] = c.alloc() + 1
			stamped = true
		}
		// The call's own ORDER BY keys (aggItem.orderBy). A key that IS the
		// argument shares its register: C codes it once, as the key, with no
		// separate payload (bOBPayload==0, expr.c:7522-7526, select.c:6883-6893).
		if len(it.orderBy) == 1 && it.sepExpr == nil && it.expr != nil && !aggOBKeyIsArg(it) &&
			obKeyArgCursorZeroRisk(c, it.orderBy[0].Expr, it.expr) {
			return aggArgPlan{}, fmt.Errorf("%w: aggregate whose one ORDER BY term and one argument name the same column position of DIFFERENT tables, which 3.53.3 treats as the same expression when the ORDER BY's table is cursor 0 (see obKeyArgCursorZeroRisk)", errVDBEUnsupported)
		}
		it.obRegs = nil
		for k, t := range it.orderBy {
			if err := refuse(t.Expr); err != nil {
				return aggArgPlan{}, err
			}
			if it.obRegs == nil {
				it.obRegs = make([]int, len(it.orderBy))
			}
			if k == 0 && len(it.orderBy) == 1 && aggOBKeyIsArg(it) {
				it.obRegs[k] = it.rowRegs[aggExprArg]
				continue
			}
			it.obRegs[k] = c.alloc() + 1
			stamped = true
		}
		// min()/max() carry no orderBy -- C never codes theirs -- but C does
		// RESOLVE it (resolve.c:1326-1330): "max(x ORDER BY nosuch)" is "no
		// such column: nosuch" in 3.53.3.
		if it.orderBy == nil && (it.kind == aggMin || it.kind == aggMax) {
			for _, ob := range it.call().orderByExprs() {
				if err := validateOrderByExprResolves(c, ob); err != nil {
					return aggArgPlan{}, err
				}
			}
		}
		if stamped {
			lowered = append(lowered, it)
		}
		if aggStepBodyMayRaise(it.kind) {
			raised = true
		}
	}
	var intCursors []int
	if realLeaves && plan.intCols != nil {
		for _, s := range srcs {
			if s.derived != nil || s.cteItem != nil {
				intCursors = append(intCursors, s.scope.cursor)
			}
		}
	}
	return aggArgPlan{lowered: lowered, nSeg: seg + 1, stripLeaves: stripLeaves, realLeaves: realLeaves, intCursors: intCursors}, nil
}

// aggSameRowInputs returns the earlier template whose per-row expressions are
// it's, spelled alike and evaluated alike: same FILTER, argument and
// separator, no ORDER BY, nothing that calls a function or reads a subquery.
// Both are compiled by the same compiler in the same scope, so equal spelling
// is equal code, and code with no call gives the same value twice.
func aggSameRowInputs(earlier []*aggItem, it *aggItem) *aggItem {
	if it.orderBy != nil {
		return nil
	}
	for _, which := range [3]int{aggExprFilter, aggExprArg, aggExprSep} {
		if !aggRowExprPure(it.rowExpr(which)) {
			return nil
		}
	}
next:
	for _, t := range earlier {
		if t.orderBy != nil {
			continue
		}
		for _, which := range [3]int{aggExprFilter, aggExprArg, aggExprSep} {
			a, b := it.rowExpr(which), t.rowExpr(which)
			if (a == nil) != (b == nil) || a != nil && !exprEqual(a, b) {
				continue next
			}
		}
		return t
	}
	return nil
}

// aggRowExprPure reports whether e is built only of column reads, literals,
// parameters and operators: no function call and no subquery.
func aggRowExprPure(e Expr) bool {
	switch x := e.(type) {
	case nil, LiteralExpr, ParamExpr, ColumnExpr:
		return true
	case UnaryExpr:
		return aggRowExprPure(x.X)
	case BinaryExpr:
		return aggRowExprPure(x.L) && aggRowExprPure(x.R)
	case CastExpr:
		return aggRowExprPure(x.X)
	case CollateExpr:
		return aggRowExprPure(x.X)
	case IsNullExpr:
		return aggRowExprPure(x.X)
	case BetweenExpr:
		return aggRowExprPure(x.X) && aggRowExprPure(x.Lo) && aggRowExprPure(x.Hi)
	case CaseExpr:
		if !aggRowExprPure(x.Base) || !aggRowExprPure(x.Else) {
			return false
		}
		for _, w := range x.Whens {
			if !aggRowExprPure(w.When) || !aggRowExprPure(w.Then) {
				return false
			}
		}
		return true
	}
	return false
}

// obKeyArgCursorZeroRisk reports whether 3.53.3 could treat an aggregate's one
// ORDER BY term as its argument where exprEqual says they differ, taking the
// key-only branch (expr.c:7522). sqlite3ExprCompare with iTab 0 matches two
// column references on position alone when the ORDER BY's is on cursor 0
// (expr.c:6640), an oracle bug that depends on C's cursor numbering:
//
//	SELECT group_concat(u.x ORDER BY t.x) FROM t, u    -> '1,1,2,2'
//	SELECT group_concat(u.x ORDER BY t.x) FROM u, t    -> '10,20,10,20'
//
// So decline where it can arise: two column references at the same position in
// different tables when the ORDER BY's table can be cursor 0 (rowid and an IPK
// are both -1; a table nested under a FROM is never cursor 0), or two compound
// expressions of the same shape that read a column. COLLATE never compares
// equal (expr.c:6585).
func obKeyArgCursorZeroRisk(c *compiler, ob, arg Expr) bool {
	a, aCol := ob.(ColumnExpr)
	b, bCol := arg.(ColumnExpr)
	if aCol && bCol {
		al, as, ap, aok := obResolveColumn(c, a)
		bl, bs, bp, bok := obResolveColumn(c, b)
		if !aok || !bok {
			return true
		}
		if al == bl && as == bs || ap != bp {
			return false
		}
		for o := al.outer; o != nil; o = o.outer {
			if len(o.scopes) > 0 {
				return false // the ORDER BY's table is nested under a FROM
			}
		}
		return true
	}
	if aCol || bCol {
		return false
	}
	if !exprHasColumnRef(ob) || !exprHasColumnRef(arg) {
		return false
	}
	switch x := ob.(type) {
	case FuncExpr:
		y, ok := arg.(FuncExpr)
		return ok && equalFoldName(x.Name, y.Name) && len(x.Args) == len(y.Args)
	case BinaryExpr:
		y, ok := arg.(BinaryExpr)
		return ok && x.Op == y.Op
	}
	return fmt.Sprintf("%T", ob) == fmt.Sprintf("%T", arg)
}

// obResolveColumn is obScopeColumn walked outward from c, innermost level
// first, the way a name is looked up: the level that answered, its scope and
// the column's position.
func obResolveColumn(c *compiler, x ColumnExpr) (level *compiler, scope, pos int, ok bool) {
	for lv := c; lv != nil; lv = lv.outer {
		if s, p, found := obScopeColumn(lv.scopes, x); found {
			return lv, s, p, true
		}
	}
	return nil, 0, 0, false
}

// obScopeColumn resolves a column reference against ONE query level's scopes,
// for obKeyArgCursorZeroRisk alone: the scope index and C's iColumn (-1 for the
// rowid and its INTEGER PRIMARY KEY alias). ok is false for anything it cannot
// pin to exactly one scope of this level.
func obScopeColumn(scopes []compileScope, x ColumnExpr) (scope, pos int, ok bool) {
	lname := r33sFoldIdent(x.Name)
	scope = -1
	for i := range scopes {
		s := &scopes[i].tableScope
		if x.Qualifier != "" && !equalFoldName(s.name, x.Qualifier) {
			continue
		}
		idx, has := s.colIndex[lname]
		switch {
		case has:
			pos = idx
			if idx >= 0 && idx < len(s.cols) && s.cols[idx].IsRowidAlias {
				pos = -1
			}
		case !s.noRowid && (lname == "rowid" || lname == "oid" || lname == "_rowid_"):
			pos = -1
		default:
			continue
		}
		if scope >= 0 {
			return 0, 0, false // ambiguous at this level
		}
		scope = i
	}
	return scope, pos, scope >= 0
}

// aggArgPlan is planAggArgRegs' output: the templates emitAggArgRegs fills, and
// nSeg, the number of step opcodes per row (at least 1). Each template's
// segment is stamped on it (aggItem.stepSeg) so cloneAggTemplates carries it.
type aggArgPlan struct {
	lowered []*aggItem
	nSeg    int

	// stripLeaves is the HASH-grouped plan's subtype loss, carried from
	// planAggArgRegs to emitAggArgRegs because it is a property of the PLAN
	// (which row sources it reads) and a fact the EMISSION has to act on. See
	// compiler.stripRowSubtype.
	stripLeaves bool
	// realLeaves is the hash-grouped plan's sorter read of a REAL column
	// (compiler.realRowLeaves).
	realLeaves bool
	// intCursors is compiler.intRowCursors under realLeaves.
	intCursors []int
}

// emitDrainStepsWithoutRow is the sorted drain's path when no row block could
// be built (newAggDrainRow returned nil). A plan with nothing to lower emits its
// one step opcode as usual; a plan with per-row expressions has nowhere to
// evaluate them and declines. Stamps are cleared by hand since planAggArgRegs
// did not run, and a hoist retry compiles the same plan twice.
func emitDrainStepsWithoutRow(c *compiler, plan *aggPlan, emitDrainStep func(seg int)) error {
	for _, it := range aggPlanTemplates(plan) {
		it.rowRegs = [3]int{}
		it.stepSeg = 0
		for _, which := range [3]int{aggExprFilter, aggExprArg, aggExprSep} {
			if it.rowExpr(which) != nil {
				return fmt.Errorf("%w: a sorted GROUP BY drain over a row source whose scope and table disagree about their column count, with a per-row aggregate expression to evaluate", errVDBEUnsupported)
			}
		}
		if len(it.orderBy) > 0 || len(it.call().OrderBy) > 0 {
			return fmt.Errorf("%w: a sorted GROUP BY drain over a row source whose scope and table disagree about their column count, with an aggregate ORDER BY to evaluate", errVDBEUnsupported)
		}
	}
	emitDrainStep(0)
	return nil
}

// aggRowCanCarrySubtype reports whether any value in this query's row block can
// carry a JSON subtype, turning the grouped strip from a mode into a type
// question. Subtypes arise from JSON function results, fts5_insttoken and
// json_each/json_tree's value column, so a row value can carry one only from a
// virtual table, a derived table, or a generated column. Stored columns and
// rowids cannot (C's sorter record cannot either, vdbeaux.c:4123).
func aggRowCanCarrySubtype(srcs []joinSource) bool {
	for i := range srcs {
		if srcs[i].derived != nil || srcs[i].vtabItem != nil {
			return true
		}
		if srcs[i].tbl == nil {
			return true // unknown shape: assume it can
		}
		for _, col := range srcs[i].tbl.cols {
			if col.IsGenerated() {
				return true
			}
		}
	}
	return false
}

// aggStepBodyMayRaise reports whether this kind's step body can return an
// error: group_concat/string_agg (coerceUTF16BlobValue) and the two JSON
// aggregates (jsonGroupValueText). It decides a segment cut, not a refusal, so
// over-including costs one step opcode; omitting one would hoist a later
// argument ahead of a failing body. group_concat is listed even though its
// coercion cannot fail today, so this does not depend on another file.
func aggStepBodyMayRaise(k aggKind) bool {
	switch k {
	case aggGroupConcat, aggJSONGroupArray, aggJSONGroupObject, aggVec1Train, aggUDF:
		return true
	}
	return false
}

// emitAggArgRegs computes segment seg's lowered per-row expressions into their
// registers just before that segment's step opcode. An expression that does not
// compile is the statement's error. Per accumulator: the FILTER, a jump over
// the arguments when false or NULL (select.c:6855), then the arguments
// (select.c:6902). aggItem.step reads the same filter register to skip
// accumulation.
func emitAggArgRegs(c *compiler, ap aggArgPlan, seg int) error {
	// The grouped subtype loss, applied to the LEAVES for the length of this
	// block exactly as C's sorter applies it to the record the drain reads
	// (select.c:8601-8607 / expr.c:4995-4997). Restored on the way out so the
	// step opcode, the GROUP BY key and everything else the scan body codes
	// still see a live subtype -- C codes those BEFORE the sorter.
	defer func(prev, real bool, ints []int) {
		c.stripRowSubtype, c.realRowLeaves, c.intRowCursors = prev, real, ints
	}(c.stripRowSubtype, c.realRowLeaves, c.intRowCursors)
	c.stripRowSubtype, c.realRowLeaves, c.intRowCursors = ap.stripLeaves, ap.realLeaves, ap.intCursors
	for _, it := range ap.lowered {
		if it.stepSeg != seg {
			continue // another of this row's step opcodes owns it
		}
		filterJump := -1
		if r := it.rowRegs[aggExprFilter]; r > 0 {
			fr, err := c.compileExpr(it.filter)
			if err != nil {
				return fmt.Errorf("aggregate FILTER: %w", err)
			}
			c.emit(Instruction{Op: OpSCopy, P1: fr, P2: r - 1})
			filterJump = c.emit(Instruction{Op: OpIfNot, P1: r - 1, P3: 1})
		}
		// An ORDER BY's keys are coded BEFORE the arguments, in updateAccumulator
		// (select.c:6883 ahead of :6891): an error in a key is raised first.
		for k, t := range it.orderBy {
			if k < len(it.obRegs) && it.obRegs[k] > 0 && it.obRegs[k] != it.rowRegs[aggExprArg] {
				vr, err := c.compileExpr(t.Expr)
				if err != nil {
					return fmt.Errorf("aggregate ORDER BY term: %w", err)
				}
				c.emit(Instruction{Op: OpSCopy, P1: vr, P2: it.obRegs[k] - 1})
			}
		}
		for _, which := range [2]int{aggExprArg, aggExprSep} {
			r := it.rowRegs[which]
			if r == 0 {
				continue
			}
			vr, err := c.compileExpr(it.rowExpr(which))
			if err != nil {
				return fmt.Errorf("aggregate per-row operand: %w", err)
			}
			c.emit(Instruction{Op: OpSCopy, P1: vr, P2: r - 1})
		}
		if filterJump >= 0 {
			c.patch(filterJump, c.here())
		}
	}
	return nil
}

// emitAggSteps emits, per step segment, the segment's per-row expressions then
// its step opcode, as updateAccumulator interleaves them (select.c:6824). The
// sorted drain runs this loop itself, hoisting its record loads and checking
// for dead-cursor reads (aggDrainInsnForbidden).
func emitAggSteps(c *compiler, ap aggArgPlan, step func(seg int)) error {
	for seg := 0; seg < ap.nSeg; seg++ {
		if err := emitAggArgRegs(c, ap, seg); err != nil {
			return err
		}
		step(seg)
	}
	return nil
}

// aggDrainRow is the sorted GROUP BY drain's row source: the sorter record,
// presented as a register-backed row scope so accumulator expressions are
// lowered there. The drain steps after the scan's cursors are closed, so
// nothing can be read from them.
//
// A port of C (select.c:8601-8607): open a pseudo-table over the sorter record
// and set useSortingIdx, after which updateAccumulator, called inside the
// drain loop (select.c:8704), codes arguments as usual and only the
// TK_AGG_COLUMN leaf reads the record (expr.c:4995):
//
//	}else if( pAggInfo->useSortingIdx ){
//	  Table *pTab = pCol->pTab;
//	  sqlite3VdbeAddOp3(v, OP_Column, pAggInfo->sortingIdxPTab,
//	                        pCol->iSorterColumn, target);
//
// Differences, because records here are native []Value: no pseudo-cursor
// (OpRecordColumn reads the record register directly). OP_RealAffinity stays:
// a REAL VIRTUAL generated column's MEM_IntReal comes back from C's record an
// integer, which it makes a REAL, and so here. The block is [cols.., rowids..],
// matching the record's leading blocks (aggRowSplit); only slots the
// expressions read are loaded.
type aggDrainRow struct {
	rec    int          // record register OpSorterData fills: [cols.., rowids.., seq, groupVals..]
	base   int          // first of the nCols+len(srcs) registers holding [cols.., rowids..]
	nCols  int          // width of the record's (and the block's) leading columns block
	srcs   []joinSource // the scan's sources, for slotFor's cursor -> slot mapping
	scopes []regScope   // one per source, over base -- pushed while the drain's expressions compile
	need   []bool       // nCols+len(srcs) wide: which slots a lowered expression reads
	real   []int        // aggPlan.realCols
	ints   []int        // aggPlan.intCols
	prev   *aggDrainRow // the drain this one displaced on compiler.drain, restored by pop
}

// newAggDrainRow reserves the drain's row block and builds one register-backed
// scope per source over it. It returns nil -- lower nothing --
// when a source's scope and its table disagree about how many columns
// it has, since resolveRowReg indexes regs by the scope's own colIndex and a
// short block would be an out-of-range panic (invariant 3). srcs and scopes are
// parallel here: compileScanGroupBy is never reached with a parenthesized join
// GROUP present (groupPresent, vdbe_scan.go), which is the only thing that
// makes tableScopesOf's flattened list longer than srcs.
func newAggDrainRow(c *compiler, rec int, srcs []joinSource, scopes []tableScope, nCols int) *aggDrainRow {
	// One regScope per LEAF scope, which is one per source EXCEPT for a
	// materialized parenthesized join GROUP: that is several member scopes
	// sharing the group's single flattened row, each starting at its own
	// colBase WITHIN it (compileScope.colBase). So a member's registers begin
	// at the GROUP's offset plus that base, and the rowid block is as wide as
	// the leaf-scope count rather than the source count.
	leaves := make([]compileScope, 0, len(scopes))
	owner := make([]int, 0, len(scopes)) // leaf -> its source index
	for i := range srcs {
		for _, sc := range sourceScopes(srcs[i]) {
			leaves = append(leaves, sc)
			owner = append(owner, i)
		}
	}
	if len(leaves) != len(scopes) {
		return nil
	}
	d := &aggDrainRow{rec: rec, nCols: nCols, srcs: srcs}
	d.base = c.allocN(nCols + len(leaves))
	d.need = make([]bool, nCols+len(leaves))
	for k := range leaves {
		n := len(leaves[k].cols)
		off := srcs[owner[k]].scope.offset + leaves[k].colBase
		if len(scopes[k].cols) != n || off+n > nCols {
			return nil
		}
		d.scopes = append(d.scopes, regScope{
			scope:    &scopes[k],
			regs:     rowRegsFor(d.base+off, n),
			rowidReg: d.base + nCols + k,
			// These ARE c.scopes' own FROM items, re-published over the
			// drain's register block -- see regScope.mirrorsCursorScope
			// (vdbe_codegen.go) for the wrong answer a second schema copy
			// caused in compiler.affCtx.
			mirrorsCursorScope: true,
		})
	}
	return d
}

// push publishes the drain on the compiler as well as pushing its scopes,
// because a RIGHT/FULL JOIN coalesced column cannot be served through a
// regScope at all: resolveRowReg answers with ONE register, and both join arms
// carry the name, so it either reports the ambiguity or silently picks an arm.
// compileColumn consults c.drain for exactly that shape (compileCoalesce).
func (d *aggDrainRow) push(c *compiler) {
	for _, rs := range d.scopes {
		c.pushRegScope(rs)
	}
	d.prev, c.drain = c.drain, d
}

func (d *aggDrainRow) pop(c *compiler) {
	c.drain = d.prev
	for range d.scopes {
		c.popRegScope()
	}
}

// lowerable reports whether e may be compiled against the drain's row block. A
// whitelist, so a new expression form cannot silently read a dead cursor. Every
// ColumnExpr must name a slot the drain serves (slotFor), and nothing may read a
// whole row off a closed cursor (MATCH and fts aux are excluded;
// aggDrainOpForbidden is the backstop).
//
// Sub-programs are admitted, as in C: analyzeAggregate walks into sub-selects
// (expr.c:7570), so a column inside an argument's subquery naming the aggregate
// query's own cursor becomes an AggInfo column read from the sorter record
// (expr.c:7454, 4996). Here compileColumn emits OpOuterAggReg into this block;
// a sub-program still reading this frame's cursors is refused
// (aggDrainInsnForbidden).
func (d *aggDrainRow) lowerable(c *compiler, e Expr) bool {
	switch x := e.(type) {
	case nil:
		return true
	case ColumnExpr:
		if d.slotFor(c, x) >= 0 || d.coalesceSlots(c, x) != nil {
			return true
		}
		if c.outerRegRowOffers(x) {
			// Not in this record, and not a cursor read either: an ENCLOSING
			// compile's REGISTER-backed row answers it, so compileColumn emits
			// an OpOuterAggReg -- a read of a live parent frame's register.
			// That is the same class as the three placeholder nodes above, and
			// it is the BARE spelling of exactly what they are: an aggregate
			// item program publishes its group's anchor row as register scopes
			// (compileAggItemProgram), so a body compiled beneath it resolves a
			// bare name there rather than being handed a placeholder.
			return true
		}
		if c.outerCursorOffers(x) {
			return true
		}
		return d.keywordLiteralOnly(c, x)
	case LiteralExpr, ParamExpr, SubqueryExpr, ExistsExpr:
		return true
	case groupAggExpr, groupKeyExpr, groupBareColExpr:
		// An enclosing aggregate's value substituted by aggItemSubst compiles to a
		// register (aggResultReg), never a cursor read, and that register is live for
		// as long as the drain is.
		return true
	case InExpr:
	case FuncExpr:
		// A window function is not an aggregate argument, and an fts aux call
		// (bm25/highlight/snippet, matchinfo/offsets) reads a scopes row.
		if x.Over != nil {
			return false
		}
	case UnaryExpr, BinaryExpr, IsNullExpr, BetweenExpr, LikeExpr, GlobExpr,
		CollateExpr, CastExpr, CaseExpr, RowExpr, RaiseExpr:
	default:
		return false
	}
	ok := true
	walkExprOperands(e, func(sub Expr) {
		if ok && sub != nil && !d.lowerable(c, sub) {
			ok = false
		}
	})
	return ok
}

// keywordLiteralOnly reports whether x is a bare TRUE/FALSE that binds to no
// column, so compileColumn emits a constant and no slot is needed. The
// conditions mirror compileColumn's FallbackLiteral arm: unqualified, unquoted,
// and no column of that name found.
func (d *aggDrainRow) keywordLiteralOnly(c *compiler, x ColumnExpr) bool {
	if x.FallbackLiteral == nil || x.Qualifier != "" || x.Schema != "" {
		return false
	}
	_, _, _, found, _, hard := resolveInScopes(c.scopes, x, c.pager)
	return hard == nil && !found
}

// slotFor returns the row-block slot x is read from, or -1 if the drain cannot
// serve it. resolveInScopes (compileColumn's resolver) is the authority, and
// resolveRowReg must agree, since that is the arm compileColumn takes once the
// regScopes are pushed. They differ for flat FROM lists (innermost-first vs
// first match) and coalesced RIGHT/FULL columns; both were wrong answers (e.g.
// "t1 LEFT JOIN t2 USING(a) ... sum(a)" summed t2's NULL-extended a). Anything
// they do not agree on is refused.
func (d *aggDrainRow) slotFor(c *compiler, x ColumnExpr) int {
	cursor, colIdx, isRowid, found, fb, hard := resolveInScopes(c.scopes, x, c.pager)
	if hard != nil || !found || fb.has {
		return -1
	}
	var slot int
	if isRowid {
		src := d.srcForCursor(cursor)
		if src < 0 {
			return -1
		}
		slot = d.nCols + src // the record's rowid block, one entry per source
	} else if slot = d.slotForCursorCol(cursor, colIdx); slot < 0 {
		return -1
	}
	return slot
}

// srcForCursor returns the index of the one source behind cursor, or -1 when
// there is none (an outer/correlated scope, or a cursor this record has no
// block for) or more than one (no unique slot).
func (d *aggDrainRow) srcForCursor(cursor int) int {
	src := -1
	for i := range d.srcs {
		if d.srcs[i].scope.cursor != cursor {
			continue
		}
		if src >= 0 {
			return -1
		}
		src = i
	}
	return src
}

// slotForCursorCol maps one (cursor, column) pair to its record slot, or -1.
func (d *aggDrainRow) slotForCursorCol(cursor, colIdx int) int {
	src := d.srcForCursor(cursor)
	if src < 0 || colIdx < 0 || colIdx >= len(d.srcs[src].tbl.cols) {
		return -1
	}
	return d.srcs[src].scope.offset + colIdx
}

// coalesceSlots returns the record slots a RIGHT/FULL coalesced column reads,
// primary first then each fallback owner in resolveCoalesceChain's order, or
// nil if the record cannot serve every arm. The drain's emitColumnReadCoalesce;
// separate from slotFor because there is no single register.
// compileCoalesce reads these same slots.
func (d *aggDrainRow) coalesceSlots(c *compiler, x ColumnExpr) []int {
	cursor, colIdx, isRowid, found, fb, hard := resolveInScopes(c.scopes, x, c.pager)
	if hard != nil || !found || !fb.has || isRowid {
		return nil
	}
	slots := make([]int, 0, len(fb.owners)+1)
	for _, o := range append([]coalesceOwner{{cursor: cursor, colIdx: colIdx}}, fb.owners...) {
		slot := d.slotForCursorCol(o.cursor, o.colIdx)
		if slot < 0 {
			return nil
		}
		slots = append(slots, slot)
	}
	return slots
}

// compileCoalesce emits a coalescing column reference over the drain's row
// block: the same OpNotNull chain emitColumnReadCoalesce builds over cursors,
// with each OpColumn replaced by a copy out of the register the slot loaded
// into. Registers, not the record, because emitLoads has already copied every
// needed slot out and the arms may be read more than once.
func (d *aggDrainRow) compileCoalesce(c *compiler, x ColumnExpr) (int, bool) {
	slots := d.coalesceSlots(c, x)
	if slots == nil {
		return 0, false
	}
	r := c.alloc()
	c.emit(Instruction{Op: OpSCopy, P1: d.base + slots[0], P2: r})
	skips := make([]int, 0, len(slots)-1)
	for _, slot := range slots[1:] {
		skips = append(skips, c.emit(Instruction{Op: OpNotNull, P1: r}))
		c.emit(Instruction{Op: OpSCopy, P1: d.base + slot, P2: r})
	}
	end := c.here()
	for _, j := range skips {
		c.patch(j, end)
	}
	return r, true
}

// compileDrainColumn serves any column reference the drain's block can answer,
// resolving through resolveInScopes like the cursor path, and returns the
// register its slot was loaded into. It replaces slotFor's agreement check,
// which refused every USING/NATURAL join (resolveRowReg's innermost-wins answers
// b.k where the join rule gives a.k). Anything the block cannot serve (an outer
// reference, a cursor with no block, two sources on one cursor) falls through
// to compileColumn's other arms.
func (d *aggDrainRow) compileDrainColumn(c *compiler, x ColumnExpr) (int, bool) {
	if reg, ok := d.compileCoalesce(c, x); ok {
		return reg, true
	}
	slot := d.slotFor(c, x)
	if slot < 0 {
		return 0, false
	}
	return d.base + slot, true
}

// markNeeded records the slots the lowered expressions read, using lowerable's
// resolver. A node with a sub-program marks the whole block (needAll) rather
// than re-deriving a binding from its *SelectStmt; the sub-compile already bound
// it to a register here via OpOuterAggReg.
func (d *aggDrainRow) markNeeded(c *compiler, e Expr) {
	if e == nil {
		return
	}
	switch x := e.(type) {
	case ColumnExpr:
		if slot := d.slotFor(c, x); slot >= 0 {
			d.need[slot] = true
			return
		}
		// A coalescing reference reads EVERY arm, so every arm's slot has to
		// be loaded; marking only the primary would leave the fallbacks
		// reading whatever the register block last held.
		for _, slot := range d.coalesceSlots(c, x) {
			d.need[slot] = true
		}
		return
	case SubqueryExpr, ExistsExpr:
		d.needAll()
		return
	case InExpr:
		if x.Sub != nil {
			d.needAll()
		}
	}
	walkExprOperands(e, func(sub Expr) { d.markNeeded(c, sub) })
}

// needAll marks the whole row block as loaded -- see markNeeded.
func (d *aggDrainRow) needAll() {
	for i := range d.need {
		d.need[i] = true
	}
}

// outerSlotReg is compileDrainColumn for a program compiled beneath the drain
// (an argument's subquery), returning the register to read across the frame
// with OpOuterAggReg. It refuses an unmarked slot: emitLoads already ran, so it
// would be unfilled. markNeeded marks every slot when a sub-program is present,
// so this is a guarantee, not a filter.
func (d *aggDrainRow) outerSlotReg(c *compiler, x ColumnExpr) (int, bool) {
	slot := d.slotFor(c, x)
	if slot < 0 || !d.need[slot] {
		return 0, false
	}
	return d.base + slot, true
}

// outerCoalesceRegs is outerSlotReg for a RIGHT/FULL JOIN's USING/NATURAL
// column: the row-block registers holding each arm, primary first, in
// coalesceSlots' order -- the same slots compileCoalesce reads, so the two
// cannot pick different arms. The CHAIN itself is emitted by the caller, into
// its own frame, because that is the frame that can emit at all.
func (d *aggDrainRow) outerCoalesceRegs(c *compiler, x ColumnExpr) ([]int, bool) {
	slots := d.coalesceSlots(c, x)
	if slots == nil {
		return nil, false
	}
	regs := make([]int, len(slots))
	for i, slot := range slots {
		if !d.need[slot] { // see outerSlotReg
			return nil, false
		}
		regs[i] = d.base + slot
	}
	return regs, true
}

// emitLoads copies the needed record slots into the row block, one
// OpRecordColumn each (expr.c:4996 without the pseudo-cursor). Emitted once
// ahead of the block rather than at each leaf: a record read cannot raise or
// have side effects, so hoisting it past a FILTER jump is unobservable. The
// argument computation stays behind the jump (emitAggArgRegs).
func (d *aggDrainRow) emitLoads(c *compiler, lowered []*aggItem) {
	for _, it := range lowered {
		for _, which := range [3]int{aggExprFilter, aggExprArg, aggExprSep} {
			if it.rowRegs[which] > 0 {
				d.markNeeded(c, it.rowExpr(which))
			}
		}
		// The call's own ORDER BY keys read the record too. Missing them left
		// every key an unloaded register, so every row tied and "group_concat(a
		// ORDER BY d) ... GROUP BY b" came out in arrival order
		// (aggorderby.test 2.4).
		for _, t := range it.orderBy {
			d.markNeeded(c, t.Expr)
		}
	}
	for i, want := range d.need {
		if want {
			c.emit(Instruction{Op: OpRecordColumn, P1: d.rec, P2: i, P3: d.base + i})
			switch {
			case slices.Contains(d.real, i):
				c.emit(Instruction{Op: OpRealAffinity, P1: d.base + i})
			case slices.Contains(d.ints, i):
				c.emit(Instruction{Op: OpIntRealInt, P1: d.base + i})
			}
		}
	}
}

// aggDrainOpForbidden is the drain's correctness backstop: an opcode that reads
// a cursor row, or runs a sub-program reaching this frame's cursors, must not
// appear in drain code since every cursor is exhausted. Unlike
// readsWholeCursorRows, an omission here is a wrong answer, so it lists
// everything explicitly. Reaching it means lowerable admitted an unmodelled
// route; the caller rolls back and declines.
//
// No case reproduces it today (slotFor and the regScope subquery refusals close
// every route), but it is the one structural guard: an exhausted cursor fails
// silently with whatever row it was left on. TestAggDrainReadsNoCursor asserts
// the invariant.
func aggDrainOpForbidden(op OpCode) bool {
	switch op {
	case OpColumn, OpRowid: // a live cursor's row
		return true
	case OpOuterColumn, OpOuterRowid: // an enclosing frame's cursors
		return true
	case OpAggStep, OpHashAggStep: // gatherCursorRow
		return true
	case OpMatch, OpFts3Aux, OpFts5Aux: // gatherScopesRow
		return true
	case OpOpenDerived: // execWithParent -> gatherFrameRow
		// This function is handed an OPCODE, so it has no derivedSource to
		// inspect and refuses the whole kind. aggDrainInsnForbidden, which does
		// have the payload, looks into the body instead -- and only ever for a
		// derived table nested inside a sub-program, since an aggregate operand
		// cannot name one directly.
		return true
	}
	return false
}

// aggDrainInsnForbidden is aggDrainOpForbidden over an instruction, plus, for
// the four opcodes that run a sub-Program, a walk of that program for a read of
// the drain's frame. A sub-Program runs on a fresh vdbe whose parent is the
// drain's, so OpOuterColumn with P5==1 names the drain, 2 one level deeper. A
// compound is checked at its wrapper's level (it has no machine of its own). A
// level beyond the drain names a live outer scan and is fine.
func aggDrainInsnForbidden(in Instruction, level int) bool {
	if (in.Op == OpOuterColumn || in.Op == OpOuterRowid) && int(in.P5) >= level {
		// The block's own read of an ENCLOSING frame (level 1 is its parent):
		// the drain's own cursors are read by OpColumn/OpRowid, and an
		// enclosing query stays on its row while this one runs
		// (outerCursorOffers).
		return false
	}
	if aggDrainOpForbidden(in.Op) {
		return true
	}
	switch in.Op {
	case OpSubquery, OpExists:
		prog, _ := in.P4.(*Program)
		return aggDrainProgReadsFrame(prog, level)
	case OpInSub:
		plan, _ := in.P4.(*inSubPlan)
		return plan == nil || aggDrainProgReadsFrame(plan.prog, level)
	case OpRowSub:
		plan, _ := in.P4.(*rowSubPlan)
		return plan == nil || aggDrainProgReadsFrame(plan.prog, level)
	}
	return false
}

// aggDrainProgReadsFrame reports whether prog, or anything nested beneath it,
// reads the frame `level` parent hops out -- the drain's, whose cursors closed
// with the scan. A nil program is REFUSED rather than trusted: an unknown shape
// is exactly what this backstop exists for.
func aggDrainProgReadsFrame(prog *Program, level int) bool {
	if prog == nil {
		return true
	}
	if prog.Compound != nil {
		for _, arm := range prog.Compound.arms {
			if aggDrainProgReadsFrame(arm, level) {
				return true
			}
		}
		return false // a compound wrapper carries no instructions of its own
	}
	for i := range prog.Insns {
		in := prog.Insns[i]
		switch in.Op {
		case OpOuterColumn, OpOuterRowid:
			if int(in.P5) == level {
				return true
			}
		case OpSubquery, OpExists:
			sub, _ := in.P4.(*Program)
			if aggDrainProgReadsFrame(sub, level+1) {
				return true
			}
		case OpInSub:
			plan, _ := in.P4.(*inSubPlan)
			if plan == nil || aggDrainProgReadsFrame(plan.prog, level+1) {
				return true
			}
		case OpRowSub:
			plan, _ := in.P4.(*rowSubPlan)
			if plan == nil || aggDrainProgReadsFrame(plan.prog, level+1) {
				return true
			}
		case OpOpenDerived:
			// A derived table's body is materialised through execWithParent
			// too, so its program is checked one level further in -- the same
			// arithmetic as a subquery's. Every OTHER derivedSource kind is
			// REFUSED: a CTE runs resolveCTERows' runtime compile and a virtual
			// table / TVF runs materializeVtab, neither of which this walk can
			// inspect, and a schema/sequence catalog source carries no program
			// either. Refusing an uninspectable body is what this backstop is
			// for.
			ds, _ := in.P4.(*derivedSource)
			if ds == nil || ds.prog == nil || aggDrainProgReadsFrame(ds.prog, level+1) {
				return true
			}
		}
	}
	return false
}

// bindAggOuterRefs walks every ColumnExpr an aggregate query evaluates
// INTERPRETIVELY -- each aggregate's own argument expressions (expr/sepExpr,
// stepped per row by aggRowCtx) and each already-rewritten output/HAVING/ORDER
// BY item (evaluated once per group by aggResult) -- and reports whether every
// one of them can be resolved at run time.
//
// A reference into c's OWN scopes always can. One that resolves only in an
// ENCLOSING compile is a genuine correlated reference, and IS servable: the
// sub-Program carries its enclosing frames (Program.OuterFrames, attached by
// compileSubProgram) and execWithParent rebuilds the evalCtx chain from the
// live parent frames, so the ordinary outward walk over it finds the reference. Binding one
// here also marks every compiler up to the owning one CORRELATED -- nothing
// else would, because no OpOuterColumn is ever emitted for it, and without the
// flag the sub-Program would be run once and CACHED (runSubOnce) instead of
// re-run against each outer row.
//
// Everything else is declined: a reference that resolves nowhere, a hard
// resolution error (ambiguity), a RIGHT/FULL JOIN coalesced outer column
// (OpOuterColumn's own decline, mirrored -- gatherFrameRow reads the raw
// cursor, not the coalesced chain), and an outer scope whose cursors are not
// row-live where this sub-Program runs. The error is C's "no such column" for
// a declined reference no scope holds (noSuchColumn), the statement's error
// rather than a decline.
func bindAggOuterRefs(c *compiler, allAggs []*aggItem, items ...Expr) (bool, error) {
	// regRow TRUE: an aggregate query's references are COMPILED now, on both
	// halves. Each item's rewritten tree is a program (compileAggItemProgram),
	// and each aggregate's per-row expressions are compiled into registers by
	// planAggArgRegs/emitAggArgRegs -- including in the sorted DRAIN, whose
	// whitelist admits a reference an enclosing register row answers
	// (aggDrainRow.lowerable). So an enclosing compile's register-backed row is
	// a place the compile that follows really does find the value, and refusing
	// to see it here declines a statement the compiler goes on to build: the
	// aggnested.test shape "SELECT max(value1), (SELECT sum(value2=value1) FROM
	// t2) FROM t1 GROUP BY id1" is one, whose bare value1 lives in the item
	// program's own anchor-row register block.
	//
	// It was FALSE while aggResult walked the item's tree against
	// m.outer -- an evalCtx chain rebuilt from enclosing frames' CURSORS
	// (gatherFrameRow), which cannot see a register. Answering "bound" for a
	// register row then promised a value that walk could not find, and it does
	// not fail quietly: it keeps going, so an enclosing cursor scope offering
	// the same NAME would answer instead. That arm is deleted.
	ok, _, missing := bindAggOuterRefsReason(c, allAggs, true, items...)
	return ok, missing
}

// bindAggOuterRefsReason is bindAggOuterRefs plus whether a failure was a real
// resolution error (an ambiguous name) rather than a reference no reachable
// scope offers. compileScanWindow declines the latter but lets an ambiguity run,
// so it reports C's "ambiguous column name" rather than a decline.
//
// regRow selects the delivery mechanism: aggregate callers deliver a bound
// reference through the evalCtx chain rebuilt from enclosing frames' cursors, so
// for them "bound" must mean a cursor scope offers it; compileScanWindow's
// references are compiled and can also reach register-backed rows. Mixing them
// would let a compile succeed on a value the outward walk then finds elsewhere,
// under the same name.
func bindAggOuterRefsReason(c *compiler, allAggs []*aggItem, regRow bool, items ...Expr) (ok, hardErr bool, missing error) {
	allLocal := true
	var walk func(Expr)
	walk = func(e Expr) {
		if !allLocal {
			return
		}
		switch x := e.(type) {
		case nil, LiteralExpr, ParamExpr:
		case ColumnExpr:
			// A PSEUDO-ROW reference -- NEW./OLD. in a trigger body -- names no
			// FROM item and needs no outer binding: compileColumn answers it
			// from the compiler's own trigger context, as an OpParam read of
			// the firing row. Without this arm a FROM-less aggregate over one
			// ("INSERT INTO tlog VALUES((SELECT sum(new.a)))") found nothing to
			// resolve and declined "column reference in a FROM-less aggregate",
			// where the oracle answers.
			//
			// It is not "local" either, which is why it returns rather than
			// falling through: C never counts it, because analyzeAggregate
			// associates by matching TK_COLUMN cursor numbers and a NEW./OLD.
			// reference is TK_TRIGGER (expr.c).
			if _, ok := c.trig.pseudoRowSide(x.Qualifier); ok && x.Schema == "" {
				return
			}
			// An upsert's "excluded" is the same kind of reference, answered by
			// the same opcode: compileColumn resolves it off the enclosing
			// DO UPDATE's context as an OpParam read of the proposed row
			// (emitExcludedParam), so it names no FROM item and needs no outer
			// binding. Without this arm "DO UPDATE SET v=(SELECT sum(
			// excluded.v))" declined "column reference in a FROM-less
			// aggregate" where the oracle answers. C does not count it either,
			// for the identical reason the NEW./OLD. arm above does not:
			// lookupName rewrites it to TK_REGISTER (resolve.c:572-576), and
			// analyzeAggregate associates by TK_COLUMN cursor number.
			// x.Schema == "" is resolve.c:521's own "cnt==0 && zDb==0": a
			// three-part "main.excluded.v" never reaches the upsert arm, so it
			// must not be carved out here either -- emitExcludedParam refuses
			// it, and this predicate has to agree or the binder would report a
			// name nothing can compile.
			if ec := c.enclosingExcl(); ec != nil && !ec.shadowed && x.Schema == "" && x.Qualifier != "" && equalFoldName(x.Qualifier, "excluded") {
				return
			}
			_, _, _, found, _, hard := resolveInScopes(c.scopes, x, c.pager)
			if hard != nil {
				allLocal = false
				hardErr = true
				return
			}
			if !found && !c.bindOuterAggRef(x, regRow) {
				// A bare TRUE/FALSE is lexed as an IDENTIFIER carrying a literal
				// fallback (ColumnExpr.FallbackLiteral, sql_ast.go), because
				// SQLite resolves it as a column FIRST and only converts it to a
				// boolean when no column of that name exists
				// (sqlite3ExprIdToTrueFalse). So the fallback is consulted here
				// too, and only AFTER the local and outer lookups have both
				// failed -- an enclosing column actually named "true" still wins.
				// A plain row read applies the same fallback (columnRowValue,
				// row_scope.go),
				// so the argument evaluates to the literal exactly as it does in
				// every non-aggregate position.
				//
				// Without this, EVERY aggregate over one declined: "SELECT
				// count(TRUE) FROM t GROUP BY g", "sum(TRUE)", "max(FALSE)",
				// "count(DISTINCT TRUE)" (with or without GROUP BY) and
				// "group_concat(v, TRUE)" -- while the same literal in the select
				// list, in GROUP BY, or in a FILTER already worked.
				if x.Qualifier == "" && x.FallbackLiteral != nil {
					return
				}
				// A RETURNING clause's affected row, the third pseudo-row: a
				// subquery in the list reads it as an OpParam of the same kind
				// (emitReturningParam), reached only after every enclosing FROM
				// missed -- resolve.c:528-532 tries it after the FROM-item walk.
				// returning1.test 20.3's "(SELECT min(t2.a)+t1.a*100 FROM t1 AS
				// t2)" names t1.a there.
				if c.enclosingRetRowAnswers(x) {
					return
				}
				missing = c.noSuchColumn(x)
				allLocal = false
			}
		case FuncExpr:
			for _, a := range x.walkArgs() {
				walk(a)
			}
		case UnaryExpr:
			walk(x.X)
		case BinaryExpr:
			walk(x.L)
			walk(x.R)
		case IsNullExpr:
			walk(x.X)
		case InExpr:
			walk(x.X)
			for _, a := range x.List {
				walk(a)
			}
			if x.Sub != nil {
				markSubqueryCorrelated(c, x)
			}
		case BetweenExpr:
			walk(x.X)
			walk(x.Lo)
			walk(x.Hi)
		case LikeExpr:
			walk(x.X)
			walk(x.Pattern)
			walk(x.Escape)
		case GlobExpr:
			walk(x.X)
			walk(x.Pattern)
		case CollateExpr:
			walk(x.X)
		case CastExpr:
			walk(x.X)
		case RaiseExpr:
			walk(x.Msg)
		case CaseExpr:
			if x.Base != nil {
				walk(x.Base)
			}
			for _, w := range x.Whens {
				walk(w.When)
				walk(w.Then)
			}
			if x.Else != nil {
				walk(x.Else)
			}
		// SubqueryExpr/ExistsExpr: an independent scope, deliberately not
		// descended into (matches aggArgHasLocalColumnRef's identical
		// reasoning, sql_agg.go) -- but its BODY may still reach a query
		// enclosing c at run time, which is what markSubqueryCorrelated is for.
		case SubqueryExpr:
			markSubqueryCorrelated(c, x)
		case ExistsExpr:
			markSubqueryCorrelated(c, x)
		default:
		}
	}
	for _, agg := range allAggs {
		if agg.expr != nil {
			walk(agg.expr)
		}
		if agg.sepExpr != nil {
			walk(agg.sepExpr)
		}
		// Walk the FILTER too: it is evaluated per row against the aggregate's evalCtx,
		// so an outer reference in it must be bound and the compile marked correlated.
		// Otherwise "SELECT (SELECT count(*) FILTER (WHERE x = o.a) FROM inr) FROM o" ran
		// once with no parent ("no such table: o"). C resolves the FILTER in the same
		// NameContext walk (resolve.c:1352, setting isCorrelated at 1953) and analyses
		// it for aggregates (select.c:6544; walker.c:31).
		if agg.filter != nil {
			walk(agg.filter)
		}
		if !allLocal {
			return false, hardErr, missing
		}
	}
	for _, it := range items {
		walk(it)
		if !allLocal {
			return false, hardErr, missing
		}
	}
	return allLocal, hardErr, nil
}

// noSuchColumn is C's "no such column" (lookupName) for a reference no scope
// of c or of an enclosing compile holds; nil where one might, through a
// trigger's, an upsert's or a live enclosing row this walk cannot list.
func (c *compiler) noSuchColumn(x ColumnExpr) error {
	if x.Qualifier == "" && x.FallbackLiteral != nil || c.outerRowCtx() != nil || c.enclosingExcl() != nil || c.enclosingRetRowAnswers(x) {
		return nil
	}
	for cc := c; cc != nil; cc = cc.outer {
		if cc.trig.answers(x) {
			return nil
		}
		if _, _, _, found, _, hard := resolveInScopes(cc.scopes, x, cc.pager); found || hard != nil {
			return nil
		}
		if len(cc.regScopes) != 0 {
			if _, found, amb := cc.resolveRowReg(x); found || amb != nil {
				return nil
			}
		}
	}
	name := x.Name
	if x.Qualifier != "" {
		name = x.Qualifier + "." + name
	}
	if x.Schema != "" {
		name = x.Schema + "." + name
	}
	return checkSchema(semanticKindf(errNoSuchColumn, "engine: no such column: %s", name))
}

// aggNoSuchColumn is noSuchColumn for the arguments of the aggregates perr
// found no query for (aggAssociationError.movers), nil where every reference
// in them is held somewhere.
func (c *compiler) aggNoSuchColumn(perr error) error {
	ae, ok := asAggAssociationError(perr)
	if !ok {
		return nil
	}
	var err error
	for _, agg := range ae.movers {
		for _, e := range aggArgExprs(agg) {
			forEachColumnRef(e, func(x ColumnExpr) {
				if err == nil {
					err = c.noSuchColumn(x)
				}
			})
		}
	}
	return err
}

// markSubqueryCorrelated marks c and every enclosing compile correlated because
// an expression of c's aggregate query holds a subquery that may bind an
// enclosing column at run time. bindAggOuterRefs does not descend into
// subqueries, so nothing else sets the flag; uncorrelated, the sub-Program runs
// once with no parent and the inner reference fails (aggnested.test: "SELECT
// (SELECT sum(x+(SELECT y)) FROM bb) FROM aa"). Only taken when an enclosing
// row exists and the subquery names something outside itself, as C sets
// isCorrelated only for a name that resolves further out (resolve.c:542): a
// compile marked correlated re-runs for every outer row, so an IN over an
// aggregate query whose HAVING holds "(SELECT max(...) FROM cte)" ran its whole
// body per probe (TPC-DS q23, #376).
func markSubqueryCorrelated(c *compiler, e Expr) {
	if c == nil || (c.outer == nil && c.rowOuter == nil) {
		return
	}
	if c.subNamesOnlyItself(e) {
		return
	}
	if c.rowOuter == nil && !enclosingOffersRow(c.outer) {
		return
	}
	for p := c; p != nil; p = p.outer {
		p.correlated = true
	}
	c.poisonSubSinks()
}

// subNamesOnlyItself reports that every name in e's subqueries resolves inside
// them, so none can bind a row of c's query or one enclosing it.
func (c *compiler) subNamesOnlyItself(e Expr) bool {
	if c.pager == nil {
		return false
	}
	outside := false
	ok := wherePlanSubqueryNames(c.pager, e, func(ColumnExpr) bool {
		outside = true
		return false
	})
	return ok && !outside
}

// enclosingOffersRow reports whether any compile enclosing oc (inclusive) can
// supply a row a subquery could bind against: a FROM scope or a register row.
// trigOnlyOuter gives a trigger body an enclosing compiler holding only the
// NEW/OLD pseudo-row, read through a register (resolve.c:522-544), so there is no
// enclosing row to reach. Marking correlated there would also make
// compileLiveSubProgram refuse the program.
func enclosingOffersRow(oc *compiler) bool {
	for ; oc != nil; oc = oc.outer {
		if len(oc.scopes) != 0 || len(oc.regScopes) != 0 || oc.drain != nil || oc.bufOut != nil || oc.rowOuter != nil {
			return true
		}
	}
	return false
}

// outerRegRowOffers reports whether x -- a reference THIS compile's own scopes
// do not answer -- is answered by an ENCLOSING compile's REGISTER-backed row.
// It walks the chain the way compileColumn walks it: each compile's register
// row before its cursor scopes, stopping at the first that answers, so it
// predicts which of the two compileColumn will emit rather than guessing.
//
// A false answer for a name an enclosing CURSOR scope offers is the point: that
// read is an OpOuterColumn, which is a different class entirely.
func (c *compiler) outerRegRowOffers(x ColumnExpr) bool {
	if _, _, _, found, _, hard := resolveInScopes(c.scopes, x, c.pager); hard != nil || found {
		return false
	}
	for oc := c.outer; oc != nil; oc = oc.outer {
		if oc.rowLive && len(oc.regScopes) != 0 {
			switch _, found, amb := oc.resolveRowReg(x); {
			case amb != nil:
				return false
			case found:
				return true
			}
		}
		if _, _, _, found, _, hard := resolveInScopes(oc.scopes, x, oc.pager); hard != nil || found {
			return false
		}
	}
	return false
}

// outerCursorOffers reports whether x, which this query's own scopes do not
// resolve, is a correlated read of an ENCLOSING query's cursor. That query
// sits on its row for as long as this subquery runs, drain included -- the
// cursors a drain has lost are its own -- and C reads it there: a TK_COLUMN
// of an outer cursor becomes no AggInfo column (expr.c:7454-7469), so the
// aggregate argument codes it as the plain correlated read (indexexpr2.test
// 9.0's "max(c+abs(b))" over t1.b).
func (c *compiler) outerCursorOffers(x ColumnExpr) bool {
	if _, _, _, found, _, hard := resolveInScopes(c.scopes, x, c.pager); hard != nil || found {
		return false
	}
	for oc := c.outer; oc != nil; oc = oc.outer {
		if oc.rowLive && len(oc.regScopes) != 0 {
			if _, found, amb := oc.resolveRowReg(x); found || amb != nil {
				return false
			}
		}
		switch _, _, _, found, _, hard := resolveInScopes(oc.scopes, x, oc.pager); {
		case hard != nil:
			return false
		case found:
			return true
		}
	}
	return false
}

// bindOuterAggRef resolves x against the ENCLOSING compile chain exactly as
// compileColumn does, and on a match marks every compiler from c up to (not
// including) the owning one as correlated. See bindAggOuterRefs, its only
// caller, for why the flag has to be set here by hand.
func (c *compiler) bindOuterAggRef(x ColumnExpr, regRow bool) bool {
	for oc := c.outer; oc != nil; oc = oc.outer {
		// An enclosing compile's register row is asked before its cursor scopes, the
		// order compileColumn uses, so this answer predicts the compile. Only when
		// regRow (references are compiled); see bindAggOuterRefsReason. A window
		// projection has no cursor chain, so a window query nested in its subquery
		// reaches the enclosing row only here (window1.test 34.2;
		// compat-harness/window_r24_nested_spec_test.go). windowBufCols is not mirrored:
		// this walk never enters a SubqueryExpr, the only way a buffered reference is
		// written.
		if regRow && oc.rowLive && len(oc.regScopes) != 0 {
			switch _, found, amb := oc.resolveRowReg(x); {
			case amb != nil:
				return false
			case found:
				for p := c; p != oc; p = p.outer {
					p.correlated = true
				}
				c.poisonSubSinks()
				return true
			}
		}
		_, _, _, found, fb, hard := resolveInScopes(oc.scopes, x, oc.pager)
		if hard != nil {
			return false
		}
		if !found {
			continue
		}
		if fb.has || !oc.rowLive {
			return false
		}
		for p := c; p != oc; p = p.outer {
			p.correlated = true
		}
		c.poisonSubSinks()
		return true
	}
	// Last resort: the live enclosing row (compiler.rowOuter), for a subquery
	// compiled standalone with no enclosing compiler. It is the same evalCtx the
	// program runs with (tryVDBEScan), and for an enclosing aggregate query it is
	// the anchor row, so the answer is predictive. Only reached for an aggregate the
	// association check made this query's own (checkAggregateAssociation), so other
	// references in it are per-row constants (aggnested-3.10).
	if row := c.outerRowCtx(); row != nil {
		if _, ok, err := resolveRowCtxValue(row, x); err == nil && ok {
			c.poisonSubSinks()
			return true
		}
	}
	return false
}

// validateNoGroupOrderByTerm validates one ORDER BY term of a whole-table
// aggregate with resolveOrderKeys' rules: an integer literal is a 1-based
// ordinal (out of range is an error), a bare name matching an output alias is
// that column, anything else must resolve against the query's scopes. Nothing
// is emitted: there is one row to sort.
func validateNoGroupOrderByTerm(c *compiler, ot OrderTerm, outCols []outputColumn, term int) error {
	if n, ok := orderByOrdinal(ot.Expr); ok {
		if n < 1 || int(n) > len(outCols) {
			return semanticf("%s ORDER BY term out of range - should be between 1 and %d",
				sqliteOrdinalWord(term), len(outCols))
		}
		return nil
	}
	if colRef, ok := ot.Expr.(ColumnExpr); ok && colRef.Qualifier == "" {
		if idx := findOutputColByName(outCols, colRef.Name); idx >= 0 {
			return nil
		}
	}
	return validateOrderByExprResolves(c, ot.Expr)
}

// validateOrderByExprResolves checks that every column reference in e binds
// against c's scopes (resolveInScopes). A failure is errVDBESemantic; a shape
// outside this walk (a subquery) declines. Functions, CASE, IN, BETWEEN,
// LIKE and GLOB are walked since their value is irrelevant with one output row;
// an unknown or wrong-arity function declines, and an aggregate call is checked
// with planAggregateCall.
func validateOrderByExprResolves(c *compiler, e Expr) error {
	switch x := e.(type) {
	case nil, LiteralExpr, ParamExpr:
		return nil
	case ColumnExpr:
		_, _, _, found, _, hard := resolveInScopes(c.scopes, x, c.pager)
		if hard != nil {
			return semanticf("%v", hard)
		}
		if found {
			return nil
		}
		if x.Qualifier != "" {
			return fmt.Errorf("%w: %w", errVDBEUnsupported, resolvef(errNoSuchTable, "no such table: %s", x.Qualifier))
		}
		if x.FallbackLiteral != nil {
			return nil
		}
		return checkSchema(semanticKindf(errNoSuchColumn, "engine: no such column: %s", x.Name))
	case UnaryExpr:
		return validateOrderByExprResolves(c, x.X)
	case BinaryExpr:
		if err := validateOrderByExprResolves(c, x.L); err != nil {
			return err
		}
		return validateOrderByExprResolves(c, x.R)
	case IsNullExpr:
		return validateOrderByExprResolves(c, x.X)
	case CollateExpr:
		return validateOrderByExprResolves(c, x.X)
	case CastExpr:
		return validateOrderByExprResolves(c, x.X)
	case FuncExpr:
		return validateOrderByFuncResolves(c, x)
	case CaseExpr:
		if x.Base != nil {
			if err := validateOrderByExprResolves(c, x.Base); err != nil {
				return err
			}
		}
		for _, w := range x.Whens {
			if err := validateOrderByExprResolves(c, w.When); err != nil {
				return err
			}
			if err := validateOrderByExprResolves(c, w.Then); err != nil {
				return err
			}
		}
		if x.Else != nil {
			return validateOrderByExprResolves(c, x.Else)
		}
		return nil
	case InExpr:
		if x.Sub != nil {
			// A subquery probe: outside this narrow walk, same as a bare
			// SubqueryExpr (default case below).
			return fmt.Errorf("%w: ORDER BY term with a whole-table aggregate (expression form)", errVDBEUnsupported)
		}
		if err := validateOrderByExprResolves(c, x.X); err != nil {
			return err
		}
		for _, a := range x.List {
			if err := validateOrderByExprResolves(c, a); err != nil {
				return err
			}
		}
		return nil
	case BetweenExpr:
		if err := validateOrderByExprResolves(c, x.X); err != nil {
			return err
		}
		if err := validateOrderByExprResolves(c, x.Lo); err != nil {
			return err
		}
		return validateOrderByExprResolves(c, x.Hi)
	case LikeExpr:
		if err := validateOrderByExprResolves(c, x.X); err != nil {
			return err
		}
		if err := validateOrderByExprResolves(c, x.Pattern); err != nil {
			return err
		}
		if x.Escape == nil {
			return nil
		}
		return validateOrderByExprResolves(c, x.Escape)
	case GlobExpr:
		if err := validateOrderByExprResolves(c, x.X); err != nil {
			return err
		}
		return validateOrderByExprResolves(c, x.Pattern)
	default:
		return fmt.Errorf("%w: ORDER BY term with a whole-table aggregate (expression form)", errVDBEUnsupported)
	}
}

// validateOrderByFuncResolves is validateOrderByExprResolves' FuncExpr case: an
// aggregate is checked with planAggregateCall, a scalar must be known with a
// valid arity (else decline), and arguments and any FILTER clause are walked for
// column references.
func validateOrderByFuncResolves(c *compiler, x FuncExpr) error {
	if isAggregateCall(x) {
		if _, err := planAggregateCall(x); err != nil {
			return fmt.Errorf("%w: ORDER BY term with a whole-table aggregate (expression form)", errVDBEUnsupported)
		}
		if x.Filter != nil {
			if err := validateOrderByExprResolves(c, x.Filter); err != nil {
				return err
			}
		}
		for _, ob := range x.orderByExprs() {
			if err := validateOrderByExprResolves(c, ob); err != nil {
				return err
			}
		}
	} else {
		name := r33sFoldIdent(x.Name)
		// A connection-state function is admitted by PREDICATE, not by a
		// supportedFuncs entry -- the same carve-out checkExprSupported makes
		// (isConnStateFunc arm) and rewriteGroupExpr now makes.
		// It takes no arguments, so funcArity has nothing to say about it.
		// "SELECT count(*) FROM t ORDER BY changes()" is accepted by real
		// SQLite (verified against 3.53.3, alongside the GROUP BY spellings
		// recorded at rewriteGroupExpr's own arm) and was declined here.
		if isConnStateFunc(name) {
			if len(x.Args) != 0 {
				return fmt.Errorf("%w: ORDER BY term with a whole-table aggregate (expression form)", errVDBEUnsupported)
			}
			return nil
		}
		if !supportedFuncs[name] {
			return fmt.Errorf("%w: ORDER BY term with a whole-table aggregate (expression form)", errVDBEUnsupported)
		}
		if min, max, ok := funcArity(name); ok {
			n := len(x.Args)
			if n < min || (max >= 0 && n > max) {
				return fmt.Errorf("%w: ORDER BY term with a whole-table aggregate (expression form)", errVDBEUnsupported)
			}
		}
	}
	for _, a := range x.Args {
		if err := validateOrderByExprResolves(c, a); err != nil {
			return err
		}
	}
	return nil
}

// compileScanGroupBy compiles a GROUP BY SELECT, possibly over a join. c already
// has every source's cursor and scope; this supplies emitJoinLoops' innermost
// body (WHERE, GROUP BY keys, every source's columns and rowid into one
// [cols.., rowids..] record; see aggPlan), then the sorted drain, group
// boundary detection, emitGroup and the optional ORDER BY sorter-2 drain.
//
// A trailing ORDER BY and SELECT DISTINCT both need a first-seen tiebreak. That
// is a scan-order sequence number incremented per row reaching sorter1, stored
// as a trailing [.., seq] column; emitJoinLoops visits rows in join.go's order,
// so it is faithful for any join. DISTINCT + GROUP BY collects all groups and
// resolves them in groupBatchFinal (vdbe_group_distinct.go).
func compileScanGroupBy(p *ReadOnlyPager, c *compiler, stmt *SelectStmt, srcs []joinSource, scopes []tableScope) (*Program, error) {
	defer func(prev uint8) { c.nullRowAgg = prev }(c.nullRowAgg)
	switch {
	case cGroupBySorts(srcs):
		c.nullRowAgg = nullRowRecord
	case !cGroupsDelivered(srcs):
		c.nullRowAgg = nullRowUnknown
	}
	// Same as compileScanAggregate: the select list and HAVING run in the drain
	// after sqlite3WhereEnd restored nQueryLoop, so distrust it for children; the
	// saved values serve withFromPlanTrust below.
	savedNQueryLoop, savedNQueryLoopKnown := c.nQueryLoop, c.nQueryLoopKnown
	c.nQueryLoopKnown = false
	useDistinctBatch := stmt.Distinct

	gp, perr := p.planGroupByStmt(stmt, scopes, nil, nil, c.outer)
	if perr != nil {
		// See compileScanAggregate's identical arm: an aggregate this query does
		// not own is hoisted to the enclosing query that does.
		if ae, ok := asAggAssociationError(perr); ok && hoistAggregatesOutward(c.outer, stmt, ae) {
			return nil, fmt.Errorf("%w: aggregate belongs to an enclosing query", errVDBEUnsupported)
		}
		if err := c.aggNoSuchColumn(perr); err != nil {
			return nil, err
		}
		return nil, declineOrSemantic(perr)
	}
	// Every column reference still standing in a rewritten item must be
	// resolvable at run time -- locally, or through the enclosing frames a
	// correlated sub-Program carries. See bindAggOuterRefs, and itemExprsOf
	// for the wrong answer this check exists to prevent.
	aggs, items := groupPlanRefs(gp)
	if ok, missing := bindAggOuterRefs(c, aggs, items...); !ok {
		if missing != nil {
			return nil, missing
		}
		return nil, fmt.Errorf("%w: column reference in a GROUP BY query that resolves to no reachable scope", errVDBEUnsupported)
	}
	// A select-list subquery is served (see compileScanAggregate): a correlated one
	// reads its group's anchor row, which aggResult threads in (each group's max(b)
	// row with max(), its first row with count(*)). gp.selectHasSubquery only keeps
	// this shape off the hash path.

	// The anchor row is reproducible only when the scan order is
	// (anchorPlanOrderProvable), unless the GROUP BY key makes the choice of row
	// unobservable (anchorIdentityFixed). An order-sensitive aggregate needs a
	// proven order too, since it reads no anchor (armOrderSensitive); it is asked
	// first so a query needing no proof skips the planner.
	//
	// When order is unprovable, the run-time anchor certificate
	// (anchor_certificate.go) replaces the decline for a top-level compile with no
	// ORDER BY, no subquery reading the anchor, and a single grouping term emitted
	// ascending under every plan. ORDER BY stays declined: sorter2's tiebreak does
	// not reproduce C's emission-order ties (select.c:740). gp.anchorObservable
	// first: a subquery reading only GROUP BY key columns reads nothing the anchor
	// decides (stmtReadsAnchorRow; cursorhint.test 6.0).
	var anchorChk *anchorCheck
	if gp.anchorObservable && anchorIsRead(gp.usesGroupBare, gp.selectHasSubquery, stmt) &&
		!anchorIdentityFixed(srcs, scopes, gp, stmt) &&
		!withFromPlanTrust(c, savedNQueryLoop, savedNQueryLoopKnown, func() bool {
			return anchorPlanOrderProvable(p, c, srcs, scopes, stmt)
		}) {
		chk, ok := anchorCheckFor(groupPlanItems(gp))
		if !ok || c.outer != nil || anchorSubqueryRead(gp.selectHasSubquery, stmt) || len(gp.orderPlans) > 0 ||
			!groupEmissionAscendingEverywhere(p, srcs, len(gp.groupExprs)) {
			return nil, errAnchorPlanOrder(!anchorNoIndexInPlay(p, srcs, scopes, stmt))
		}
		anchorChk = chk
	}
	armOrderSensitive(!anyOrderSensitive(aggs) || !stmt.orderNotC &&
		withFromPlanTrust(c, savedNQueryLoop, savedNQueryLoopKnown, func() bool {
			return aggPlanOrderProvable(p, c, srcs, scopes, stmt)
		}), aggs)

	nGroup := len(gp.groupExprs)
	nCols := totalCols(srcs)
	nOut := len(gp.outCols)
	nOrder := len(gp.orderPlans)
	hasOrder := nOrder > 0

	// When the plan already delivers rows grouped (sqlite3WhereIsOrdered ==
	// nExpr), C opens no sorting index and emits groups in scan order. sorter1
	// always sorted ascending by key, wrong whenever the scan order is not
	// ascending; groupsArriveOutOfKeyOrder detects that and drops the sort. Only
	// observable without a trailing ORDER BY (sorter2 re-sorts); DISTINCT is
	// included since groupBatchFinal honours plan.scanOrder. If the planner
	// declined, there is no verdict; see groupEmissionOrderProvable.
	if !hasOrder && !withFromPlanTrust(c, savedNQueryLoop, savedNQueryLoopKnown, func() bool {
		return groupEmissionOrderProvable(p, c, srcs, scopes, gp, stmt)
	}) {
		return nil, fmt.Errorf("%w: a GROUP BY with no ORDER BY, over a table carrying an index that could deliver the grouping, in a statement the ported planner declined -- so WHICH ORDER THE GROUPS come out in (select.c's groupBySort==0 arm) is not reproducible", errVDBEUnsupported)
	}
	// Where a term the loop takes as pinned converts the column, C's groups
	// are the runs of rows equal as stored, in the loop's order, which only
	// that order reproduces: the rows are not sorted, and no hash groups them.
	runs := cGroupsByRuns(srcs)
	scanOrderGroups := runs || !hasOrder && groupsArriveOutOfKeyOrder(srcs, scopes, gp)
	// select.c drops the ORDER BY sorter of a GROUP BY whose groups come out
	// in its order (orderByGrp).
	cOrderSorts := hasOrder && (!orderIsGroupKeyOrder(stmt, gp) || cGroupOrderSorts(srcs))
	sortedAsC := !hasOrder && !scanOrderGroups && (cGroupBySorts(srcs) || !groupingCouldArriveOrdered(p, srcs, scopes, gp, stmt))
	cStreams := len(srcs) == 1 && srcs[0].tbl != nil && srcs[0].idxOrderKey != nil && srcs[0].idxOrderKey.groupsSorted
	plan := &aggPlan{
		scopes:     scopes,
		nCols:      nCols,
		cursors:    cursorsOf(srcs),
		gathers:    gathersOf(srcs),
		outPlans:   gp.outPlans,
		havingPlan: gp.havingPlan,
		orderPlans: gp.orderPlans,

		magnet:      gp.magnet,
		anchorCheck: anchorChk,
		groupExprs:  gp.groupExprs,
		cStreams:    cStreams,
	}
	plan.nullRowAgg = c.nullRowAgg
	if cGroupBySorts(srcs) {
		plan.realCols = groupRealCols(srcs, scopes, nCols)
		plan.intCols = groupIntCols(srcs, nCols)
		groupKeyReads(c.pager, stmt, srcs, scopes, gp, plan)
	}
	rowFree := !gp.usesGroupBare && !gp.selectHasSubquery && !gp.anchorObservable && anchorChk == nil &&
		!anyAggOrderBy(aggs) && !orderBySubqueryReadsRow(c.pager, stmt.OrderBy) && !subqueryReadsRow(c.pager, stmt.Having)
	// See compileScanAggregate's identical call: this is select.c:8746/:8747's
	// pair for the sorted GROUP BY drain -- finalizeAggFunctions, then HAVING
	// and the select list CODED against the registers it wrote. Done here so
	// the hash-aggregate path below inherits the same programs. Past
	// sqlite3WhereEnd too, so under the PRE-loop nQueryLoop.
	c.nQueryLoop, c.nQueryLoopKnown = savedNQueryLoop, savedNQueryLoopKnown
	itemErr := compileAggItemPrograms(c.pager, c, plan)
	c.nQueryLoopKnown = false
	if itemErr != nil {
		return nil, itemErr
	}
	// As compileScanAggregate's: when nothing reads the scanned row but the
	// steps, which read their registers, the hash path's step gathers none. A
	// result naming a GROUP BY column reads it from the group's row, so every
	// item program must leave that block alone.
	if rowFree {
		cols, rowids := aggItemsRowReads(plan)
		if plan.rowFree = len(cols) == 0 && !rowids; !plan.rowFree {
			plan.rowCols = append(make([]int, 0, len(cols)), cols...)
			if len(cols) > 0 {
				plan.rowWidth = slices.Max(cols) + 1
				if !rowids {
					plan.anchorKeep = plan.rowCols
				}
			}
			plan.keyCols = make([]int, len(gp.groupExprs))
			for i, ge := range gp.groupExprs {
				plan.keyCols[i] = -1
				if col, ok := ge.(ColumnExpr); ok {
					if idx, ok := resolveColumnIndex(plan.scopes, col); ok {
						plan.keyCols[i] = idx
					}
				}
			}
		}
	}

	// Hash-aggregate fast path (vdbe_hashagg.go): O(n) instead of sort+drain, only
	// when byte-identical (see compileScanGroupByHash). Excluded: DISTINCT,
	// ORDER BY other than the group keys, non-BINARY key collations,
	// scan-ordered groups (hashAggSort drains ascending), select-list subqueries
	// and bare columns reading the anchor through state only the sorter path has,
	// and RIGHT/FULL coalesced columns in aggregate arguments, which only the drain
	// can serve. Scan-ordered groups are drained in the order they were made, the
	// order they arrive in, unless a LIMIT or OFFSET would stop the streamed scan
	// early. A reference to a GROUP BY key column is allowed: each bucket holds
	// a full aggAccumulators and magnetWalk runs per bucket in scan order.
	//
	// Under any other ORDER BY the groups go on to the same ORDER BY sorter
	// this path's drain would feed: the hash drain emits them in sorter1's
	// key order, descending in the keys the ORDER BY pushed DESC onto
	// (groupDesc), so the emission ordinals that break its ties are the same.
	ordered := hasOrder && (!orderIsGroupKeyOrder(stmt, gp) || cGroupOrderSorts(srcs) && c.pager.mayHoldIntReal())
	hashed := !useDistinctBatch && !gp.selectHasSubquery && !runs &&
		!joinHasCoalescedColumns(plan.scopes) &&
		!anyNonBinaryCollation(gp.groupColls) && (!scanOrderGroups || !hasLimitOrOffset(stmt))
	// A LIMIT that stops the loop before rows that may raise: the hash path
	// takes its groups a batch at a time, stopping where C's loop does, and
	// any other shape runs C's loop itself.
	stops := anchorChk == nil && groupsStreamToLimit(stmt, srcs, gp, hasOrder && cOrderSorts) && (stmt.Distinct || groupRowsMayRaise(stmt, gp, scopes))
	if stops && (!hashed || ordered) {
		planVirtualReads(c, stmt, srcs, scopes, plan)
		prog, err := compileScanGroupByStream(c, stmt, srcs, gp, plan, savedNQueryLoopKnown)
		if prog != nil {
			prog.groupsDelivered = scanOrderGroups
			prog.groupsSortedAsC = sortedAsC
			prog.groupsUnsorted = !hasOrder
		}
		return prog, err
	}
	if hashed {
		planVirtualReads(c, stmt, srcs, scopes, plan)
		prog, err := compileScanGroupByHash(c, stmt, srcs, gp, plan, aggs, savedNQueryLoopKnown, ordered, scanOrderGroups, rowFree, stops)
		if prog != nil {
			prog.groupsSortedAsC = sortedAsC
			prog.groupsUnsorted = !hasOrder && cGroupsDelivered(srcs)
		}
		return prog, err
	}

	sorter1 := c.allocSorter()

	initAddr := c.emit(Instruction{Op: OpInit})
	c.patch(initAddr, 1)
	// nSortKey is select.c's groupBySort. nGroup: sorter1's key is the GROUP BY
	// tuple (groups adjacent, emitted in collated key order). 0: no key, so the
	// sorter's insertion-order tiebreak keeps scan order (scanOrderGroups proved
	// the grouping is already there). The payload is identical either way.
	// gp.groupColls is the grouping equality, on the comparator that groups and
	// orders; the stable tiebreak keeps each group's scan-first row.
	nSortKey := nGroup
	if scanOrderGroups {
		nSortKey = 0
	}
	// The grouping sort is ASCENDING unless the ORDER BY pushed its own DESC
	// bits onto the GROUP BY keys -- see groupPlan.groupDesc for
	// sqlite3CopySortOrder, the side effect that does it. gp.groupDesc is nil
	// for every statement where that did not happen, including all of the
	// scanOrderGroups and hash-aggregate ones (both require no ORDER BY at
	// all, and the copy requires one).
	desc1 := make([]bool, nSortKey)
	for i, d := range groupDescOf(gp, srcs) {
		if i < nSortKey {
			desc1[i] = d
		}
	}
	nulls1 := make([]NullsOrder, nSortKey)
	var coll1 []string
	if nSortKey > 0 {
		coll1 = collationNames(gp.groupColls)
	}
	ki := &sorterKeyInfo{nKey: nSortKey, desc: desc1, nulls: nulls1, coll: coll1}
	if nSortKey > 0 && !cGroupsDelivered(srcs) {
		ki.explain = "GROUP BY"
	}
	c.emit(Instruction{Op: OpSorterOpen, P1: sorter1, P4: ki})
	sorter2 := -1
	if hasOrder && !useDistinctBatch {
		sorter2 = c.openGroupOrderSorter(gp, cOrderSorts)
	}

	// seqCounterReg is the scan-order sequence counter (see this function's
	// doc comment): 0 before the scan starts, incremented by seqOneReg once
	// per row that passes WHERE and reaches sorter1, regardless of how many
	// tables are joined -- a faithful first-seen-scan-order tiebreak because
	// emitJoinLoops visits joined-row combinations in exactly the tree-
	// walker's own physical order (vdbe_join_codegen.go). Only ever READ
	// (via seqDrainReg/curEmitSeqReg below) when hasOrder or useDistinctBatch.
	seqCounterReg := c.alloc()
	seqOneReg := c.alloc()
	c.emit(Instruction{Op: OpInteger, P1: 0, P2: seqCounterReg})
	c.emit(Instruction{Op: OpInteger, P1: 1, P2: seqOneReg})

	// Scan-phase record registers, kept contiguous so OpMakeRecord packs them
	// as one range [groupKeys.., cols.., rowids.., seq]: the sorter's key is
	// the leading nGroup group-key columns, its payload the rest ([cols..,
	// rowids.., seq], one rowid slot per joined table plus the trailing scan-
	// order sequence number). On the groupBySort==0 arm (nSortKey 0) the record
	// STARTS at colBase instead, so the payload is again the whole of it and the
	// drain's own offsets are untouched; the group keys are then neither stored
	// nor computed, exactly as select.c leaves them out of the un-sorted arm.
	stream := scanOrderGroups && !hasOrder && !useDistinctBatch

	// Which table columns the record has to carry: what the drain, a bare
	// column or a subquery reading the anchor can read. The rest are not
	// loaded, and their registers, written by nothing else, stay NULL.
	needCols := groupByNeededCols(c, stmt, srcs, scopes, nCols)

	// A sorted record carries only those columns, packed (colSlot), and
	// OpSorterData puts each back at its place in a row of nCols (recUnpack):
	// every row of the scan is copied into the sorter and the sort moves it,
	// so a join's record, as wide as all its tables, was most of the cost.
	colSlot := func(k int) int { return k }
	nColSlots := nCols
	var unpack *recUnpack
	if !stream && !useDistinctBatch && needCols != nil {
		var at []int
		for k, need := range needCols {
			if need {
				at = append(at, k)
			}
		}
		if len(at) < nCols {
			slot := make([]int, nCols)
			for i, k := range at {
				slot[k] = i
			}
			colSlot = func(k int) int { return slot[k] }
			nColSlots = len(at)
			unpack = &recUnpack{at: at, nCols: nCols}
		}
	}

	keyBase := c.allocN(nSortKey)
	colBase := c.allocN(nColSlots)
	rowidBase := c.allocN(len(srcs))
	seqSlot := c.alloc()
	// groupValBase stores the group key again as trailing payload so the drain reads
	// it from the record instead of recomputing it, as C does (select.c:8581,
	// 8657). Needed because this engine's sorter returns only the payload from
	// data(), not the key columns. Written on both nSortKey arms so the payload
	// layout ([cols.., rowids.., seq, groupVals..]) is the same.
	groupValBase := c.allocN(nGroup)
	recReg := c.allocRec()
	recBase, recWidth := keyBase, nSortKey+nColSlots+len(srcs)+1+nGroup
	if nSortKey == 0 {
		recBase = colBase
		recWidth = nColSlots + len(srcs) + 1 + nGroup
	}
	// Where groupValBase's columns land in the PAYLOAD the drain reads
	// (aggRowSplit's [cols.., rowids..] block, then the sequence number).
	groupValPayloadOff := nCols + len(srcs) + 1

	// STREAMED: when the groups arrive in scan order (scanOrderGroups) and
	// nothing sorts the finished groups, sorter1 only buffers rows to hand them
	// back in the order they went in. C's groupBySort==0 arm runs the group
	// logic in the loop instead (select.c:8560): so does this, calling the drain
	// body below as a subroutine on each row's record, with no sorter at all.
	// The drain's setup runs before the scan (jumped to and back), since the
	// subroutine runs inside it.
	// A streamed record is read by the subroutine before the scan loads the
	// next row, and nothing keeps it: the group's anchor row, which bare
	// columns and select-list subqueries read, is a copy magnetWalk takes
	// when the anchor moves (cloneValues), and the group key is its own
	// record. So it is the registers themselves (recView), with nothing
	// copied or allocated per row.
	viewRec := stream
	var gosubs []int
	subRet := -1
	if stream {
		subRet = c.alloc()
	}

	// Constant-key seeks keep the scan's rowid order, which grouping and
	// group_concat see; the columnar walk weighs them at run time
	// (seekIsNarrow), ranges included. A join plans none: a once-only seek
	// turns the join kernel away (openSegJoin).
	if len(srcs) == 1 {
		planConstantKeySeeks(c, srcs, stmt.Where, false, true)
	}

	// Predicate pushdown: see compileScanPlain (vdbe_scan.go). buckets prune at
	// their join level; this body tests only the deferred residue. (`plan` is
	// the aggregate plan here, so the pushdown plan is jplan.)
	jplan := joinPushdownPlan(c, srcs, scopes, stmt.Where)
	if len(jplan.buckets) == 1 {
		jplan.buckets[0] = consumedFirst(c, srcs, jplan.buckets[0])
	}
	// Index-driven inner-side seeks (annotateJoinSeeks, vdbe_join_seek.go): order-
	// preserving, so GROUP BY grouping and order-sensitive aggregates are
	// unaffected.
	annotateJoinSeeks(c, srcs, jplan)
	deferredWhere := andConjuncts(jplan.deferred)

	loneFlat := flatLoneAgain(c.pager, stmt, srcs)

	body := func() error {
		var whereJumps []int
		if deferredWhere != nil {
			// See compileScanAggregate's identical guard just above and
			// compiler.inWhereConjunct's doc comment: deferredWhere is real
			// top-level WHERE AND-conjuncts, so tag-20220128a's WHERE-position
			// rule applies here too.
			var werr error
			whereJumps, werr = c.whereFalseJumps(deferredWhere)
			if werr != nil {
				return werr
			}
		}
		// Each GROUP BY term is compiled ONCE and copied to both destinations:
		// the sorter's key columns (only on the groupBySort==1 arm, where they
		// are the sort key) and the payload block the drain reads back. One
		// evaluation, one value -- so the order the rows are grouped in and the
		// key they are grouped BY can never come from two different evaluators.
		for i, ge := range gp.groupExprs {
			r, gerr := compileGroupKey(c, plan, srcs, ge)
			if gerr != nil {
				return gerr
			}
			if nSortKey > 0 {
				c.emit(Instruction{Op: OpSCopy, P1: r, P2: keyBase + i})
			}
			c.emit(Instruction{Op: OpSCopy, P1: r, P2: groupValBase + i})
		}
		for _, s := range srcs {
			for j := 0; j < len(s.tbl.cols); j++ {
				if needCols != nil && !needCols[s.scope.offset+j] {
					continue
				}
				c.emit(Instruction{Op: OpColumn, P1: s.scope.cursor, P2: j, P3: colBase + colSlot(s.scope.offset+j)})
				if loneFlat != nil && !loneFlat[j] {
					c.emit(Instruction{Op: OpIntRealInt, P1: colBase + colSlot(s.scope.offset+j), P2: 3})
				}
			}
		}
		if loneFlat != nil {
			for i := range gp.groupExprs {
				c.emit(Instruction{Op: OpIntRealInt, P1: groupValBase + i, P2: 3})
			}
		}
		for i, s := range srcs {
			c.emit(Instruction{Op: OpRowid, P1: s.scope.cursor, P2: rowidBase + i})
		}
		// This row's current scan-order sequence number, then advance the
		// counter for the next row that reaches here.
		c.emit(Instruction{Op: OpSCopy, P1: seqCounterReg, P2: seqSlot})
		c.emit(Instruction{Op: OpAdd, P1: seqOneReg, P2: seqCounterReg, P3: seqCounterReg})
		if stream && aggRowCanCarrySubtype(srcs) {
			// What OpSorterData's P3 does on the way out of the sorter: the
			// [cols..] block loses its JSON subtype, as a grouped row does in C.
			for i := 0; i < nCols; i++ {
				c.emit(Instruction{Op: OpClearSubtype, P1: colBase + i})
			}
		}
		if viewRec {
			c.emit(Instruction{Op: OpMakeRecord, P1: recBase, P2: recWidth, P3: recReg, P4: recView{}})
		} else {
			// Where C's loop delivers the groups it sorts nothing, and reads
			// each row off the cursor.
			var keep uint16
			if srcs[0].groupsKnown && srcs[0].groupsSorted || plan.keySrcs != nil {
				keep = p5KeepReal
			} else if loneFlat != nil {
				keep = p5KeepReal
			}
			c.emit(Instruction{Op: OpMakeRecord, P1: recBase, P2: recWidth, P3: recReg, P5: keep})
		}
		if stream {
			gosubs = append(gosubs, c.emit(Instruction{Op: OpGosub, P1: subRet}))
		} else {
			c.emit(Instruction{Op: OpSorterInsert, P1: sorter1, P2: recReg})
		}

		for _, j := range whereJumps {
			c.patch(j, c.here())
		}
		return nil
	}
	// The scan body runs with every cursor on the current row, so a correlated
	// subquery in the WHERE or grouping keys may read them (rowLive), as in
	// compileScanPlain (e_fkey.test). Restored afterwards: the result phase is not
	// row-live.
	savedRowLive, savedOrderFree := c.rowLive, c.rowOrderFree
	c.rowLive = true
	// As compileScanAggregate's, with two more conditions: every grouping term
	// reads only the outermost loop's table, and that loop carries no order of
	// its own (an index walk delivering the groups together). The groups then
	// arrive, and finish, exactly as before; only the order of rows within one,
	// which nothing here reads, moves.
	c.rowOrderFree = !runs && rowOrderFreeGroups(c, stmt, srcs, jplan, aggs, rowFree)
	gotoSetup, scanStart := -1, -1
	if stream {
		gotoSetup = c.emit(Instruction{Op: OpGoto})
		scanStart = c.here()
	}
	err := aggLoopNQueryLoop(c, savedNQueryLoopKnown, func() error { return emitJoinLoops(c, srcs, jplan, body) })
	c.rowLive, c.rowOrderFree = savedRowLive, savedOrderFree
	if err != nil {
		return nil, err
	}
	afterScan := -1
	if stream {
		afterScan = c.emit(Instruction{Op: OpGoto}) // the scan is done: the final group
		c.patch(gotoSetup, c.here())
	}

	// Drain-phase registers.
	rowRec := c.allocRec() // sorter1 payload: [cols.., rowids.., seq, groupVals..]
	if stream {
		rowRec = recReg // the scan's own record: the subroutine reads it in place
	}
	rowKeyRec := c.allocRec() // this row's group key, read back out of rowRec
	drainKeyBase := c.allocN(nGroup)
	curKeyRec := c.allocRec() // the current group's key
	seqDrainReg := c.alloc()  // this row's scan-order sequence number; only ever read when hasOrder or useDistinctBatch
	// curEmitSeqReg is the group's emission ordinal (1, 2, ...), the ORDER BY
	// tiebreak: C's ORDER BY sorter is stable over emission order. A minimum
	// scan-sequence tiebreak got "GROUP BY g ORDER BY 'x'" over (2),(1) wrong.
	// sorter1 still carries the scan sequence, which keeps each group's anchor the
	// scan-first row.
	curEmitSeqReg := c.alloc()
	emitSeqOneReg := c.alloc()
	c.emit(Instruction{Op: OpInteger, P1: 0, P2: curEmitSeqReg})
	c.emit(Instruction{Op: OpInteger, P1: 1, P2: emitSeqOneReg})
	haveGroupReg := c.alloc() // 0 until the first group starts
	havingReg := -1
	if gp.havingPlan != nil {
		havingReg = c.alloc()
	}

	// Output/sort registers. For the ORDER BY case (non-DISTINCT) the sorter-2
	// record must be contiguous [orderKeys.., minSeq, out..], so outBase
	// lives inside that block. For useDistinctBatch, outBase is always its own
	// standalone block (the batch entry is assembled separately -- see
	// batchBase below -- since it also needs the group's OWN key columns,
	// which live in a record register, copied out via OpRecordColumn, not a
	// plain register range).
	var outBase, sort2Base, rec2Reg, finalRec, finalBase int
	var orderKeyBase, batchBase, batchWidth, batchRecReg int
	switch {
	case useDistinctBatch:
		outBase = c.allocN(nOut)
		if hasOrder {
			orderKeyBase = c.allocN(nOrder)
		}
		batchWidth = 1 + nGroup + nOut
		if hasOrder {
			batchWidth += nOrder
		}
		batchBase = c.allocN(batchWidth)
		batchRecReg = c.allocRec()
	case hasOrder:
		sort2Base = c.allocN(nOrder + 1 + nOut)
		outBase = sort2Base + nOrder + 1
		rec2Reg = c.allocRec()
		finalRec = c.allocRec()
		finalBase = c.allocN(nOut)
	default:
		outBase = c.allocN(nOut)
	}

	// LIMIT/OFFSET counters. For the unordered, non-DISTINCT case they gate the
	// group loop's ResultRow directly (groups already drain in group-key order
	// == keyTupleLess order). For the ORDER BY case they gate
	// the sorter-2 drain instead (LIMIT/OFFSET apply after ordering); set up
	// there. useDistinctBatch needs neither: groupBatchFinal applies LIMIT/
	// OFFSET itself, directly from stmt, in its single Go-side pass.
	var offsetReg, limitReg, oneReg int
	haveOffset, haveLimit := false, false
	var offsetGate func() []int
	var exhausted []int
	if !hasOrder && !useDistinctBatch {
		offsetReg, limitReg, oneReg, haveOffset, haveLimit = c.emitLimitOffsetCounters(streamLimit(stmt), stmt.Offset)
		if haveLimit {
			exhausted = append(exhausted, c.emit(Instruction{Op: OpIfNot, P1: limitReg}))
		}
		offsetGate = func() []int { return c.emitOffsetGate(offsetReg, oneReg, haveOffset) }
	}

	// emitGroup emits one group's finalize+output, using curKeyRec as the group
	// key and curEmitSeqReg as its emission ordinal (the ORDER BY tiebreak).
	// It is emitted twice (at a boundary, and for the final group),
	// self-contained each time.
	omit, byMade, conv := aggConvOrder(plan, gp, hasOrder && !useDistinctBatch)
	// Runs C does not sort come out as they are made.
	byMade = byMade || runs && hasOrder && !cOrderSorts
	emitGroup := func() {
		skipJumps := c.emitGroupOutputs(stmt, plan, gp, nOut, outBase, havingReg, curKeyRec, omit, conv, offsetGate)
		switch {
		case useDistinctBatch:
			// Collect this group's entry -- [minSeq, groupKey.., out..,
			// orderKeys..] -- into the batch groupBatchFinal resolves once the
			// whole drain is done (see this function's doc comment and
			// vdbe_group_distinct.go). Order-key values, if any, are computed
			// fresh here (mirroring the hasOrder branch below) into their own
			// register block rather than sort2Base/rec2Reg, which this branch
			// never allocates.
			if hasOrder {
				for i, op := range gp.orderPlans {
					if byMade {
						c.emit(Instruction{Op: OpNull, P2: orderKeyBase + i})
						continue
					}
					if op.ordinal > 0 {
						c.emit(Instruction{Op: OpSCopy, P1: outBase + (op.ordinal - 1), P2: orderKeyBase + i})
					} else {
						c.emit(Instruction{Op: OpAggResult, P1: orderKeyBase + i, P3: curKeyRec, P4: &aggResultInfo{plan: plan, set: aggSetOrder, idx: i, conv: conv}})
					}
				}
			}
			c.emit(Instruction{Op: OpSCopy, P1: curEmitSeqReg, P2: batchBase})
			for i := 0; i < nGroup; i++ {
				c.emit(Instruction{Op: OpRecordColumn, P1: curKeyRec, P2: i, P3: batchBase + 1 + i})
			}
			for i := 0; i < nOut; i++ {
				c.emit(Instruction{Op: OpSCopy, P1: outBase + i, P2: batchBase + 1 + nGroup + i})
			}
			if hasOrder {
				for i := 0; i < nOrder; i++ {
					c.emit(Instruction{Op: OpSCopy, P1: orderKeyBase + i, P2: batchBase + 1 + nGroup + nOut + i})
				}
			}
			c.emit(Instruction{Op: OpMakeRecord, P1: batchBase, P2: batchWidth, P3: batchRecReg})
			c.emit(Instruction{Op: OpGroupBatchAppend, P1: batchRecReg})
		case hasOrder:
			c.emitGroupOrderInsert(plan, gp, sorter2, sort2Base, nOut, curEmitSeqReg, curKeyRec, rec2Reg, omit, byMade, conv, groupOrderKeep(srcs))
		default:
			if j := c.emitGroupRow(limitReg, oneReg, haveLimit, outBase, nOut); j >= 0 {
				exhausted = append(exhausted, j)
			}
		}
		skip := c.here()
		for _, j := range skipJumps {
			c.patch(j, skip)
		}
	}

	sortJump, drainLoop := -1, -1
	if stream {
		// The rest of the setup, then back to the scan; the subroutine follows.
		c.emit(Instruction{Op: OpInteger, P1: 0, P2: haveGroupReg})
		c.emit(Instruction{Op: OpGoto, P2: scanStart})
		subStart := c.here()
		for _, g := range gosubs {
			c.insns[g].P2 = subStart
		}
	} else {
		sortJump = c.emit(Instruction{Op: OpSorterSort, P1: sorter1})
		c.emit(Instruction{Op: OpInteger, P1: 0, P2: haveGroupReg})
		drainLoop = c.here()
		// P3 == nCols: the [cols..] block drops its JSON subtype on the way out, as a
		// grouped row does in C (serialized sorter record). Done once per row at the
		// leaves, so drain-lowered expressions may generate or consume subtypes freely.
		// The hash path does the same per register (OpClearSubtype).
		data := Instruction{Op: OpSorterData, P1: sorter1, P2: rowRec, P3: nCols}
		if unpack != nil {
			data.P4 = unpack
		}
		c.emit(data)
	}
	// This row's group key, READ from the record the scan body already put it
	// in -- select.c:8657's "OP_Column sortPTab, j, iBMem+j", one column read
	// per GROUP BY term, then packed into the record OpGroupSame/OpRecCopy
	// compare and keep. There is no re-evaluation here and no aggPlan payload:
	// the opcode that used to walk gp.groupExprs per drained row is gone.
	for i := 0; i < nGroup; i++ {
		c.emit(Instruction{Op: OpRecordColumn, P1: rowRec, P2: groupValPayloadOff + i, P3: drainKeyBase + i})
	}
	var keyKeep uint16
	if plan.keySrcs != nil || srcs[0].groupsKnown && srcs[0].groupsSorted {
		keyKeep = p5KeepReal
	}
	c.emit(Instruction{Op: OpMakeRecord, P1: drainKeyBase, P2: nGroup, P3: rowKeyRec, P5: keyKeep})
	c.emit(Instruction{Op: OpRecordColumn, P1: rowRec, P2: nCols + len(srcs), P3: seqDrainReg})
	jFirst := c.emit(Instruction{Op: OpIfNot, P1: haveGroupReg}) // first row -> start group, no emit
	jSame := c.emit(Instruction{Op: OpGroupSame, P1: rowKeyRec, P3: curKeyRec, P4: collationNames(gp.groupColls)})
	// Boundary: emit the group that just ended.
	emitGroup()
	// Start a new group (also the target of jFirst).
	startGroup := c.here()
	c.patch(jFirst, startGroup)
	c.emit(Instruction{Op: OpAggReset, P4: plan})
	c.emit(Instruction{Op: OpRecCopy, P1: rowKeyRec, P2: curKeyRec})
	c.emit(Instruction{Op: OpAdd, P1: emitSeqOneReg, P2: curEmitSeqReg, P3: curEmitSeqReg})
	c.emit(Instruction{Op: OpInteger, P1: 1, P2: haveGroupReg})
	sameGroup := c.here()
	c.patch(jSame, sameGroup)
	// Lower this row's per-row expressions off the sorter record, so
	// aggItem.step reads VALUES here too. This is select.c:8704 --
	// updateAccumulator called from INSIDE the drain loop, with
	// pAggInfo->useSortingIdx set (select.c:8607) so each column leaf comes
	// from the record rather than from a cursor that closed with the scan. See
	// aggDrainRow, which owns the whole rule; grouped is true because a sorted
	// GROUP BY's rows are exactly the ones clearJSONSubtype describes.
	emitDrainStep := func(seg int) {
		c.emit(Instruction{Op: OpAggStep, P1: rowRec, P2: seg, P3: 1, P4: plan})
	}
	if drain := newAggDrainRow(c, rowRec, srcs, scopes, nCols); drain != nil {
		drain.real, drain.ints = plan.realCols, plan.intCols
		mark := len(c.insns)
		drain.push(c)
		ap, apErr := planAggArgRegs(c, plan, true, srcs, drain)
		if apErr != nil {
			drain.pop(c)
			return nil, apErr
		}
		drain.emitLoads(c, ap.lowered)
		// The step opcodes are emitted INSIDE the checked region -- that is
		// what interleaving means -- and OpAggStep is on aggDrainOpForbidden's
		// list for the routes that are not this one, so the ones emitted here
		// are recorded and skipped by the scan below. They are record-mode
		// (P3==1) reads of the sorter payload, which is the drain's whole point.
		steps := map[int]bool{}
		stepErr := emitAggSteps(c, ap, func(seg int) {
			steps[len(c.insns)] = true
			emitDrainStep(seg)
		})
		drain.pop(c)
		if stepErr != nil {
			return nil, stepErr
		}
		for i := mark; i < len(c.insns); i++ {
			if steps[i] {
				continue
			}
			// level 1: a sub-Program launched from this block runs on a machine
			// whose PARENT is this one (see aggDrainInsnForbidden).
			if aggDrainInsnForbidden(c.insns[i], 1) {
				// The block reads a cursor the scan closed. There is no
				// rollback to a second evaluator any more, so this is the
				// statement's error: emitting it anyway would read whatever
				// row the exhausted cursor was left on, which invariant 2
				// ranks below an honest failure.
				return nil, fmt.Errorf("%w: a sorted GROUP BY drain's aggregate operand reads a cursor the scan closed (%v)", errVDBEUnsupported, c.insns[i].Op)
			}
		}
	} else if err := emitDrainStepsWithoutRow(c, plan, emitDrainStep); err != nil {
		return nil, err
	}
	if stream {
		c.emit(Instruction{Op: OpReturn, P1: subRet})
		c.patch(afterScan, c.here())
	} else {
		c.emit(Instruction{Op: OpSorterNext, P1: sorter1, P2: drainLoop})
	}

	// After the drain: emit the final group (unless there were no rows at all).
	jNoLast := c.emit(Instruction{Op: OpIfNot, P1: haveGroupReg})
	emitGroup()
	afterGroups := c.here()
	c.patch(jNoLast, afterGroups)
	if sortJump >= 0 {
		c.patch(sortJump, afterGroups) // empty sorter1 -> zero groups -> here
	}
	for _, j := range exhausted {
		c.patch(j, afterGroups)
	}

	switch {
	case useDistinctBatch:
		var orderDesc []bool
		var orderNulls []NullsOrder
		var orderColl []string
		if hasOrder {
			orderDesc = make([]bool, nOrder)
			orderNulls = make([]NullsOrder, nOrder)
			orderColl = make([]string, nOrder)
			for i, op := range gp.orderPlans {
				orderDesc[i] = op.desc
				orderNulls[i] = op.nulls
				orderColl[i] = op.coll
			}
		}
		c.emit(Instruction{Op: OpGroupBatchFinal, P4: &groupBatchPlan{
			nGroup:     nGroup,
			nOut:       nOut,
			nOrder:     nOrder,
			hasOrder:   hasOrder,
			orderDesc:  orderDesc,
			orderNulls: orderNulls,
			orderColl:  orderColl,
			outColl:    gp.outColls,
			scanOrder:  scanOrderGroups,
			limit:      stmt.Limit,
			offset:     stmt.Offset,

			cOrderSorts: cOrderSorts,
		}})
	case hasOrder:
		c.emitOrderedDrain(stmt, sorter2, finalRec, finalBase, nOut)
	}
	c.emit(Instruction{Op: OpHalt})

	return &Program{
		Insns:      c.insns,
		NReg:       c.nReg,
		NCursors:   c.nCursor,
		NRecRegs:   c.nRec,
		NSorters:   c.nSorter,
		NSubCache:  c.nSub,
		NResultCol: nOut,
		ColNames:   outColNames(gp.outCols),
		Correlated: c.correlated,

		groupsDelivered: scanOrderGroups && srcs[0].groupsKnown && srcs[0].groupsSorted,
		groupsSortedAsC: sortedAsC,
		groupsUnsorted:  !hasOrder && cGroupsDelivered(srcs),
		scanPlans:       c.scanPlans,
	}, nil
}

// groupsStreamToLimit is whether a LIMIT stops select.c's groupBySort==0 loop
// before the rows it would not read: one table whose loop delivers the groups
// in the order they go out, with no ORDER BY sorter after them.
func groupsStreamToLimit(stmt *SelectStmt, srcs []joinSource, gp *groupByPlan, orderSorts bool) bool {
	if lim := streamLimit(stmt); gp.selectHasSubquery || orderSorts || lim == nil || *lim < 0 ||
		len(srcs) != 1 || !cGroupsDelivered(srcs) {
		return false
	}
	s := &srcs[0]
	if s.tbl == nil || s.derived != nil || s.cteItem != nil || s.vtabItem != nil {
		return false
	}
	// A rowid scan walked forward where C walks it backward
	// (wherePlanSingleTableSolve) does not deliver its groups in their order.
	return s.idxOrderKey != nil || !slices.Contains(groupDescOf(gp, srcs), true)
}

// groupCutOf is the OpGroupBound of a hashed GROUP BY over srcs' one table
// whose loop walks, whole, one column's order or, with the rowid among the
// keys, the rowid's: nil where it walks another or seeks, which OpGroupBound
// cannot weigh, and where a WHERE, a HAVING or a DISTINCT can leave the cap
// unmet up to the last row. The batched loop would then read every row at a
// key compare a row more than the plain loop (0.5% more instructions,
// measured), so the plain loop reads them.
func groupCutOf(c *compiler, stmt *SelectStmt, srcs []joinSource, gp *groupByPlan) *groupCut {
	if stmt.Where != nil || stmt.Having != nil || stmt.Distinct || len(srcs) != 1 || srcs[0].tbl == nil {
		return nil
	}
	s := &srcs[0]
	k, tbl := s.idxOrderKey, s.tbl
	if s.seekKeyExpr != nil || s.seekSet != nil || s.rowidRange != nil || s.idxSeek != nil || s.orSeek != nil ||
		s.joinSeekKeyExpr != nil || s.joinIdxSeek != nil || s.joinSortedSeek != nil ||
		k != nil && (k.multiOr != nil || k.scanOrder || k.nEq != 0 || len(k.exprs) > 0 && k.exprs[0] != nil) {
		return nil
	}
	if k == nil || len(k.cols) == 1 && k.cols[0] == xnRowid && len(k.desc) == 1 {
		if tbl.withoutRowid || !slices.ContainsFunc(gp.groupExprs, func(e Expr) bool { return isScopeRowidRef(c, *s, e) }) {
			return nil
		}
		return &groupCut{col: xnRowid, desc: k != nil && k.desc[0]}
	}
	// An order on more columns than the first is weighed by the first: its
	// groups are at least those of the first's values.
	n := len(k.cols) - 1
	if n < 1 || len(k.desc) != n+1 || k.cols[n] != xnRowid || slices.ContainsFunc(k.desc, func(d bool) bool { return d != k.desc[0] }) {
		return nil
	}
	col := k.cols[0]
	if col < 0 || col >= len(tbl.cols) || col == tbl.ipkIndex || tbl.cols[col].IsGenerated() {
		return nil
	}
	return &groupCut{col: col, desc: k.desc[0]}
}

// stepSafeAggs never raise while they step. sum() raises at its finalize, which
// the drain reaches only for groups its LIMIT lets out.
var stepSafeAggs = map[string]bool{
	"count": true, "sum": true, "total": true, "avg": true, "min": true, "max": true,
	"group_concat": true, "string_agg": true,
}

// groupRowsMayRaise is whether reading a row past the LIMIT can raise: a WHERE
// term, a key or an aggregate's argument whose expression can, an aggregate
// whose step can, or a VIRTUAL column read outside an aggregate, on the row
// that becomes the anchor. Where none can, the drain stopping at the LIMIT
// answers what C's loop does, and the groups stay on the hash path. So does a
// VIRTUAL column only the WHERE, a key or an aggregate reads: the columnar
// answer reads its cells where every one is the column's value
// (segVirtualCellsHold), where no row raises; where one is not, the loop
// raises even for a row past the LIMIT. A DISTINCT's batch computes every
// group's outputs before its LIMIT, so it streams regardless.
func groupRowsMayRaise(stmt *SelectStmt, gp *groupByPlan, scopes []tableScope) bool {
	if exprMayRaise(stmt.Where) {
		return true
	}
	for _, g := range gp.groupExprs {
		if exprMayRaise(g) {
			return true
		}
	}
	may := false
	var walk func(e Expr)
	walk = func(e Expr) {
		switch x := e.(type) {
		case ColumnExpr:
			for _, ts := range scopes {
				if x.Qualifier != "" && !equalFoldName(ts.name, x.Qualifier) {
					continue
				}
				if k, ok := ts.colIndex[r33sFoldIdent(x.Name)]; ok && virtualMayRaise(ts, k) {
					may = true
				}
			}
			return
		case FuncExpr:
			if name := strings.ToLower(x.Name); x.Over == nil && isAggregateFuncName(name) {
				may = may || !stepSafeAggs[name]
				walkExprOperands(x, func(op Expr) { may = may || exprMayRaise(op) })
				return
			}
		}
		walkExprOperands(e, walk)
	}
	walk(stmt.Having)
	for _, col := range stmt.Columns {
		if col.Star {
			for _, ts := range scopes {
				for k := range ts.cols {
					may = may || virtualMayRaise(ts, k)
				}
			}
		}
		walk(col.Expr)
	}
	for _, o := range stmt.OrderBy {
		walk(o.Expr)
	}
	return may
}

// virtualMayRaise is whether computing column k of ts can raise.
func virtualMayRaise(ts tableScope, k int) bool {
	if k >= len(ts.cols) || !ts.cols[k].IsGenerated() || ts.cols[k].GeneratedStored {
		return false
	}
	e, err := cachedGeneratedExpr(ts.cols[k].GeneratedExpr)
	if err != nil || exprMayRaise(e) {
		return true
	}
	gen := false
	forEachColumnRef(e, func(ce ColumnExpr) {
		if j, ok := ts.colIndex[r33sFoldIdent(ce.Name)]; ok && j < len(ts.cols) && ts.cols[j].IsGenerated() {
			gen = true
		}
	})
	return gen
}

// streamLimit is the LIMIT a GROUP BY body stops at: its own, or, for the
// body of a scalar subquery or an EXISTS, the one sqlite3CodeSubselect gives
// it: 1, or X<>0 over a LIMIT X of its own.
func streamLimit(stmt *SelectStmt) *int64 {
	if !stmt.cLimitOne || stmt.LimitParam != nil {
		return stmt.Limit
	}
	n := int64(1)
	if stmt.Limit != nil && *stmt.Limit == 0 {
		n = 0
	}
	return &n
}

// compileScanGroupByStream is select.c's groupBySort==0 arm under a LIMIT
// (groupsStreamToLimit). Each row's key is compared with the group's, a group
// goes out when the next one starts, and the LIMIT, used up, leaves the loop:
// no row past it is read, so no WHERE term, key, argument or VIRTUAL column of
// one is computed. The steps read the row off the cursor, as C's directMode
// updateAccumulator does.
func compileScanGroupByStream(c *compiler, stmt *SelectStmt, srcs []joinSource, gp *groupByPlan, plan *aggPlan, preNQLKnown bool) (*Program, error) {
	nGroup := len(gp.groupExprs)
	nOut := len(gp.outCols)

	initAddr := c.emit(Instruction{Op: OpInit})
	c.patch(initAddr, 1)

	offsetReg, limitReg, oneReg, haveOffset, haveLimit := c.emitLimitOffsetCounters(streamLimit(stmt), stmt.Offset)
	var exhausted []int
	if haveLimit {
		exhausted = append(exhausted, c.emit(Instruction{Op: OpIfNot, P1: limitReg}))
	}
	keyBase := c.allocN(nGroup)
	keyRec := c.allocRec()
	curKeyRec := c.allocRec()
	haveGroup := c.alloc()
	outBase := c.allocN(nOut)
	havingReg := -1
	if gp.havingPlan != nil {
		havingReg = c.alloc()
	}
	c.emit(Instruction{Op: OpInteger, P1: 0, P2: haveGroup})
	// SELECT DISTINCT over the groups: an unordered set of the rows already
	// out, tested after the select list and before the OFFSET (selectInnerLoop).
	distinctNum, distinctRec := -1, -1
	if stmt.Distinct {
		distinctNum, distinctRec = c.allocDistinct(), c.allocRec()
		var colls []string
		if slices.ContainsFunc(gp.outColls, func(s string) bool { return s != "" }) {
			colls = gp.outColls
		}
		c.emit(Instruction{Op: OpDistinctOpen, P1: distinctNum, P4: colls, P5: p5TempBTree})
	}

	planConstantKeySeeks(c, srcs, stmt.Where, false, true)
	jplan := joinPushdownPlan(c, srcs, plan.scopes, stmt.Where)
	if len(jplan.buckets) == 1 {
		jplan.buckets[0] = consumedFirst(c, srcs, jplan.buckets[0])
	}
	annotateJoinSeeks(c, srcs, jplan)
	deferredWhere := andConjuncts(jplan.deferred)

	loweredArgs, argsErr := planAggArgRegs(c, plan, true, srcs, nil)
	if argsErr != nil {
		return nil, argsErr
	}

	omit, _, conv := aggConvOrder(plan, gp, false)
	emitGroup := func() {
		offset := func() []int { return c.emitOffsetGate(offsetReg, oneReg, haveOffset) }
		if stmt.Distinct {
			offset = nil
		}
		skips := c.emitGroupOutputs(stmt, plan, gp, nOut, outBase, havingReg, curKeyRec, omit, conv, offset)
		if stmt.Distinct {
			c.emit(Instruction{Op: OpMakeRecord, P1: outBase, P2: nOut, P3: distinctRec})
			skips = append(skips, c.emit(Instruction{Op: OpDistinct, P1: distinctNum, P3: distinctRec}))
			skips = append(skips, c.emitOffsetGate(offsetReg, oneReg, haveOffset)...)
		}
		if j := c.emitGroupRow(limitReg, oneReg, haveLimit, outBase, nOut); j >= 0 {
			exhausted = append(exhausted, j)
		}
		for _, j := range skips {
			c.patch(j, c.here())
		}
	}

	body := func() error {
		var whereJumps []int
		if deferredWhere != nil {
			var werr error
			whereJumps, werr = c.whereFalseJumps(deferredWhere)
			if werr != nil {
				return werr
			}
		}
		for i, ge := range gp.groupExprs {
			r, gerr := compileGroupKey(c, plan, srcs, ge)
			if gerr != nil {
				return gerr
			}
			c.emit(Instruction{Op: OpSCopy, P1: r, P2: keyBase + i})
		}
		c.emit(Instruction{Op: OpMakeRecord, P1: keyBase, P2: nGroup, P3: keyRec, P4: recView{}})
		first := c.emit(Instruction{Op: OpIfNot, P1: haveGroup})
		same := c.emit(Instruction{Op: OpGroupSame, P1: keyRec, P3: curKeyRec, P4: collationNames(gp.groupColls)})
		emitGroup()
		c.patch(first, c.here())
		c.emit(Instruction{Op: OpAggReset, P4: plan})
		c.emit(Instruction{Op: OpRecCopy, P1: keyRec, P2: curKeyRec})
		c.emit(Instruction{Op: OpInteger, P1: 1, P2: haveGroup})
		c.patch(same, c.here())
		if err := emitAggSteps(c, loweredArgs, func(seg int) {
			c.emit(Instruction{Op: OpAggStep, P2: seg, P4: plan})
		}); err != nil {
			return err
		}
		for _, j := range whereJumps {
			c.patch(j, c.here())
		}
		return nil
	}
	savedRowLive, savedOrderFree := c.rowLive, c.rowOrderFree
	c.rowLive, c.rowOrderFree = true, false
	err := aggLoopNQueryLoop(c, preNQLKnown, func() error { return emitJoinLoops(c, srcs, jplan, body) })
	c.rowLive, c.rowOrderFree = savedRowLive, savedOrderFree
	if err != nil {
		return nil, err
	}
	noGroup := c.emit(Instruction{Op: OpIfNot, P1: haveGroup})
	emitGroup()
	end := c.here()
	c.patch(noGroup, end)
	for _, j := range exhausted {
		c.patch(j, end)
	}
	c.emit(Instruction{Op: OpHalt})

	return &Program{
		Insns:      c.insns,
		NReg:       c.nReg,
		NCursors:   c.nCursor,
		NRecRegs:   c.nRec,
		NSubCache:  c.nSub,
		NDistinct:  c.nDistinct,
		NResultCol: nOut,
		ColNames:   outColNames(gp.outCols),
		Correlated: c.correlated,
		scanPlans:  c.scanPlans,
	}, nil
}

// compileScanGroupByHash compiles the GROUP BY hash fast path (vdbe_hashagg.go),
// taken only when byte-identical to the sorter path: no DISTINCT, no trailing
// ORDER BY (it needs sorter2's tiebreak), BINARY key collations, and no
// select-list subquery. Then hashAggKeyBytes groups exactly as GROUP BY's
// equality does, rows step into buckets in scan order (so order-sensitive
// aggregates match), and hashAggSort drains in sorter1's key order.
//
// The body is WHERE, the GROUP BY keys packed into one record for the bucket
// lookup, then OpHashAggStep, which reads the row from the positioned cursors
// like OpAggStep's P3==0 mode, so no payload record is built.
// aggItemsRowReads is the columns of the group's row block plan's item
// programs may read, and whether they may read its rowid block: any operand,
// or the result register, that falls in one counts.
func aggItemsRowReads(plan *aggPlan) (cols []int, rowids bool) {
	seen := map[int]bool{}
	read := func(it *itemPlan) {
		if it == nil || it.prog == nil || it.prog.prog == nil {
			return
		}
		p := it.prog
		// The result register counts too: an item that is just a column is a
		// program of no instructions whose result IS that column's register.
		regs := [][]int{{p.resultReg}}
		for _, ins := range p.prog.Insns {
			// The registers it reads where segInsnRegs knows them, else all
			// three operands: a constant operand is not a read of the row.
			switch ins.Op {
			case OpInit, OpHalt, OpGoto:
				continue
			}
			if reads, _, _, ok := segInsnRegs(ins); ok {
				regs = append(regs, reads)
				continue
			}
			regs = append(regs, []int{ins.P1, ins.P2, ins.P3})
		}
		for _, rs := range regs {
			for _, r := range rs {
				switch {
				case r >= p.colBase && r < p.colBase+p.nCols && !seen[r-p.colBase]:
					seen[r-p.colBase] = true
					cols = append(cols, r-p.colBase)
				case r >= p.rowidBase && r < p.rowidBase+p.nRowid:
					rowids = true
				}
			}
		}
	}
	for _, it := range plan.outPlans {
		read(it)
	}
	read(plan.havingPlan)
	for _, op := range plan.orderPlans {
		read(op.item)
	}
	slices.Sort(cols)
	return cols, rowids
}

// orderBySubqueryReadsRow is subqueryReadsRow over the ORDER BY's terms.
func orderBySubqueryReadsRow(p *ReadOnlyPager, terms []OrderTerm) bool {
	for _, ot := range terms {
		if subqueryReadsRow(p, ot.Expr) {
			return true
		}
	}
	return false
}

// hasLimitOrOffset is whether stmt has a LIMIT or an OFFSET, as written or as
// a parameter.
func hasLimitOrOffset(stmt *SelectStmt) bool {
	return stmt.Limit != nil || stmt.Offset != nil || stmt.LimitParam != nil || stmt.OffsetParam != nil
}

// rowOrderFreeGroups is compileScanGroupBy's compiler.rowOrderFree: nothing
// reads the order of rows within a group (rowFree: no anchor; no HAVING, no
// order-sensitive aggregate), every grouping term reads only the outermost
// loop's table, and that loop carries no order of its own. The groups then
// arrive, and finish, as before.
func rowOrderFreeGroups(c *compiler, stmt *SelectStmt, srcs []joinSource, jplan joinPlan, aggs []*aggItem, rowFree bool) bool {
	return rowFree && stmt.Having == nil && !anyOrderSensitive(aggs) && len(jplan.execOrder) > 0 &&
		(len(jplan.autoIdxKeys) == 0 || jplan.autoIdxKeys[0] == nil) &&
		!slices.ContainsFunc(stmt.GroupBy, func(e Expr) bool {
			return !keyRefsOnlyCursors(c, e, map[int]bool{srcs[jplan.execOrder[0]].scope.cursor: true})
		})
}

func compileScanGroupByHash(c *compiler, stmt *SelectStmt, srcs []joinSource, gp *groupByPlan, plan *aggPlan, aggs []*aggItem, preNQLKnown, ordered, scanOrder, rowFree, stops bool) (*Program, error) {
	nGroup := len(gp.groupExprs)
	nOut := len(gp.outCols)

	initAddr := c.emit(Instruction{Op: OpInit})
	c.patch(initAddr, 1)
	// ordered: the groups go through the ORDER BY sorter (compileScanGroupBy).
	sorter2 := -1
	if ordered {
		sorter2 = c.openGroupOrderSorter(gp, true)
	}

	// Scan-phase registers: the group-key columns, packed into their own
	// small record (keyRec) purely so OpHashAggStep can key its bucket
	// lookup/creation from one register rather than a P1..P1+nGroup-1 range.
	keyBase := c.allocN(nGroup)
	keyRec := c.allocRec()

	// Constant-key seeks, predicate pushdown and index-driven seeks: identical
	// to compileScanGroupBy's own setup (see there for the doc comment on all).
	if len(srcs) == 1 {
		planConstantKeySeeks(c, srcs, stmt.Where, false, true)
	}
	jplan := joinPushdownPlan(c, srcs, plan.scopes, stmt.Where)
	if len(jplan.buckets) == 1 {
		jplan.buckets[0] = consumedFirst(c, srcs, jplan.buckets[0])
	}
	annotateJoinSeeks(c, srcs, jplan)
	deferredWhere := andConjuncts(jplan.deferred)

	// See compileScanAggregate's identical pair: reserved once here, computed
	// into from a body a LEFT/FULL JOIN emits more than once.
	loweredArgs, argsErr := planAggArgRegs(c, plan, true, srcs, nil)
	if argsErr != nil {
		return nil, argsErr
	}

	// stops: the groups arrive in the order they go out, and a LIMIT stops
	// C's loop (groupsStreamToLimit). Where that leaves rows unread
	// (OpGroupBound), a second loop over the table takes the groups a batch
	// at a time: it leaves at the first row of the group past the cap, the
	// LIMIT and OFFSET still to meet, having computed that row's key, as C
	// does to see its last group end, and no more of it. The drain, a
	// subroutine, lets those groups out and drops them; where they leave the
	// LIMIT unmet, the loop goes on from that row. A row of the last
	// row's group falls through the key's register compare, in the place of
	// the plain loop's OpMakeRecord; any other jumps out of the loop to
	// OpGroupCap, which native code leaves to the VDBE, so no native run
	// reaches the jumps back into the loop and the JIT enters it where it
	// enters the plain hash loop. Elsewhere the plain loop reads every row,
	// as it does without a LIMIT, and the same drain lets its groups out. The
	// drain sits past the program's Halt and only a Gosub to its sort crosses
	// it, so native code still gathers the steps (gatherAggStep).
	//
	// The cut is weighed once the seeks are planned, and its registers come
	// after the arguments', which native code gathers with the key's from
	// the lowest to the highest (gatherRegs).
	var bound *groupCut
	if stops {
		bound = groupCutOf(c, stmt, srcs, gp)
	}
	batched := bound != nil
	var offsetReg, limitReg, oneReg int
	var haveOffset, haveLimit bool
	var lastBase, retReg, sameAt int
	var endJumps, capJumps, sortCalls []int
	if batched {
		offsetReg, limitReg, oneReg, haveOffset, haveLimit = c.emitLimitOffsetCounters(streamLimit(stmt), stmt.Offset)
		if !haveLimit {
			return nil, fmt.Errorf("%w: a batched GROUP BY without a LIMIT", errVDBEUnsupported)
		}
		endJumps = append(endJumps, c.emit(Instruction{Op: OpIfNot, P1: limitReg}))
		lastBase, retReg = c.allocN(nGroup+1), c.alloc()
		for i := range nGroup {
			c.emit(Instruction{Op: OpNull, P2: lastBase + i})
		}
		// A first key of NULLs compares equal to these: its group is counted
		// before it starts, and a first key of anything else starts a batch
		// one group short, which only stops it sooner.
		c.emit(Instruction{Op: OpInteger, P1: 1, P2: lastBase + nGroup})
		// The record is a view of the key's registers, the same on every row:
		// made once, where the plain loop makes it a row.
		c.emit(Instruction{Op: OpMakeRecord, P1: keyBase, P2: nGroup, P3: keyRec, P4: recView{}})
	}

	// inBatch: the body is the second loop's.
	inBatch := false
	body := func() error {
		var whereJumps []int
		if deferredWhere != nil {
			// See compileScanGroupBy's identical guard and
			// compiler.inWhereConjunct's doc comment: deferredWhere is real
			// top-level WHERE AND-conjuncts, so tag-20220128a's WHERE-position
			// rule applies here too.
			var werr error
			whereJumps, werr = c.whereFalseJumps(deferredWhere)
			if werr != nil {
				return werr
			}
		}
		for i, ge := range gp.groupExprs {
			r, gerr := compileGroupKey(c, plan, srcs, ge)
			if gerr != nil {
				return gerr
			}
			c.emit(Instruction{Op: OpSCopy, P1: r, P2: keyBase + i})
		}
		if inBatch {
			if capJumps != nil {
				// One table's loop emits its body once (groupsStreamToLimit).
				return fmt.Errorf("%w: a batched GROUP BY body emitted twice", errVDBEUnsupported)
			}
			for i := range nGroup {
				capJumps = append(capJumps, c.emit(Instruction{Op: OpNe, P1: keyBase + i, P3: lastBase + i, P5: p5NullEq}))
			}
			sameAt = c.here()
		} else {
			// A view: the steps read the key before anything writes those
			// registers, and a new group copies it (aggSlab.cloneValues).
			c.emit(Instruction{Op: OpMakeRecord, P1: keyBase, P2: nGroup, P3: keyRec, P4: recView{}})
		}
		if err := emitAggSteps(c, loweredArgs, func(seg int) {
			c.emit(Instruction{Op: OpHashAggStep, P1: keyRec, P2: seg, P4: plan})
		}); err != nil {
			return err
		}

		for _, j := range whereJumps {
			c.patch(j, c.here())
		}
		return nil
	}
	// The scan body runs with every cursor on the current row, so a correlated
	// subquery in the WHERE or grouping keys may read them (rowLive), as in
	// compileScanPlain (e_fkey.test). Restored afterwards: the result phase is not
	// row-live.
	savedRowLive, savedOrderFree := c.rowLive, c.rowOrderFree
	c.rowLive = true
	c.rowOrderFree = !batched && rowOrderFreeGroups(c, stmt, srcs, jplan, aggs, rowFree)
	var cap groupCap
	if batched {
		cap = groupCap{limit: limitReg, offset: -1}
		if haveOffset {
			cap.offset = offsetReg
		}
		b := *bound
		b.cap = cap
		c.joinAlt = &joinAltLoop{decide: Instruction{Op: OpGroupBound, P1: srcs[0].scope.cursor, P4: &b}, body: func() error {
			inBatch = true
			defer func() { inBatch = false }()
			return body()
		}}
	}
	err := aggLoopNQueryLoop(c, preNQLKnown, func() error { return emitJoinLoops(c, srcs, jplan, body) })
	c.rowLive, c.rowOrderFree, c.joinAlt = savedRowLive, savedOrderFree, nil
	if err != nil {
		return nil, err
	}
	if batched {
		// The last batch, or the plain loop's groups; then a row unlike the
		// last: counted, or, past the cap, its batch drained and the loop
		// gone on from it while the LIMIT is unmet.
		sortCalls = append(sortCalls, c.emit(Instruction{Op: OpGosub, P1: retReg}))
		endJumps = append(endJumps, c.emit(Instruction{Op: OpGoto}))
		capAt := c.emit(Instruction{Op: OpGroupCap, P1: keyBase, P3: lastBase, P4: cap, P5: uint16(nGroup)})
		for _, j := range capJumps {
			c.patch(j, capAt)
		}
		c.emit(Instruction{Op: OpGoto, P2: sameAt})
		c.patch(capAt, c.here())
		sortCalls = append(sortCalls, c.emit(Instruction{Op: OpGosub, P1: retReg}))
		c.emit(Instruction{Op: OpGoto, P2: capAt})
		end := c.here()
		for _, j := range endJumps {
			c.patch(j, end)
		}
		c.emit(Instruction{Op: OpHalt})
	}

	// Drain phase: one bucket at a time, in group-key-ascending order.
	curKeyRec := c.allocRec()
	havingReg := -1
	if gp.havingPlan != nil {
		havingReg = c.alloc()
	}
	// Ordered, a group's output is the tail of its ORDER BY sorter record
	// [orderKeys.., ordinal, out..], as compileScanGroupBy lays it out.
	nOrder := len(gp.orderPlans)
	var outBase, sort2Base, seqReg, oneSeq, rec2Reg, finalRec, finalBase int
	if ordered {
		sort2Base = c.allocN(nOrder + 1 + nOut)
		outBase = sort2Base + nOrder + 1
		seqReg, oneSeq = c.alloc(), c.alloc()
		rec2Reg, finalRec, finalBase = c.allocRec(), c.allocRec(), c.allocN(nOut)
		c.emit(Instruction{Op: OpInteger, P1: 0, P2: seqReg})
		c.emit(Instruction{Op: OpInteger, P1: 1, P2: oneSeq})
	} else {
		outBase = c.allocN(nOut)
		if !batched {
			offsetReg, limitReg, oneReg, haveOffset, haveLimit = c.emitLimitOffsetCounters(streamLimit(stmt), stmt.Offset)
		}
	}

	var desc any
	if gd := groupDescOf(gp, srcs); slices.Contains(gd, true) {
		desc = gd
	}
	// P3: the groups arrive in scan order (scanOrderGroups), which is the
	// order they were made.
	madeOrder := 0
	if scanOrder {
		madeOrder = 1
	}
	var tempBTree uint16
	if !scanOrder && !cGroupsDelivered(srcs) {
		tempBTree = p5TempBTree
	}
	sortAt := c.here()
	for _, j := range sortCalls {
		c.patch(j, sortAt)
	}
	sortJump := c.emit(Instruction{Op: OpHashAggSort, P3: madeOrder, P4: desc, P5: tempBTree})
	// The counters stay next to the sort, where segGroupPeephole looks for them.
	var exhausted []int
	if haveLimit && !batched {
		exhausted = append(exhausted, c.emit(Instruction{Op: OpIfNot, P1: limitReg}))
	}
	drainLoop := c.here()
	c.emit(Instruction{Op: OpHashAggData, P2: curKeyRec})
	if ordered {
		c.emit(Instruction{Op: OpAdd, P1: oneSeq, P2: seqReg, P3: seqReg})
	}
	omit, byMade, conv := aggConvOrder(plan, gp, ordered)
	var offsetGate func() []int
	if !ordered {
		offsetGate = func() []int { return c.emitOffsetGate(offsetReg, oneReg, haveOffset) }
	}
	skipJumps := c.emitGroupOutputs(stmt, plan, gp, nOut, outBase, havingReg, curKeyRec, omit, conv, offsetGate)
	if ordered {
		c.emitGroupOrderInsert(plan, gp, sorter2, sort2Base, nOut, seqReg, curKeyRec, rec2Reg, omit, byMade, conv, groupOrderKeep(srcs))
	} else if j := c.emitGroupRow(limitReg, oneReg, haveLimit, outBase, nOut); j >= 0 {
		exhausted = append(exhausted, j)
	}
	skip := c.here()
	for _, j := range skipJumps {
		c.patch(j, skip)
	}
	c.emit(Instruction{Op: OpHashAggNext, P2: drainLoop})
	afterDrain := c.here()
	c.patch(sortJump, afterDrain)
	for _, j := range exhausted {
		c.patch(j, afterDrain)
	}
	if ordered {
		c.emitOrderedDrain(stmt, sorter2, finalRec, finalBase, nOut)
	}

	if batched {
		// A met LIMIT halts here: a jump back across the sort would keep
		// native code from gathering the steps.
		met := c.emit(Instruction{Op: OpIfNot, P1: limitReg})
		c.emit(Instruction{Op: OpHashAggClear})
		c.emit(Instruction{Op: OpReturn, P1: retReg})
		c.patch(met, c.here())
		c.emit(Instruction{Op: OpHashAggClear, P3: 1})
	}
	c.emit(Instruction{Op: OpHalt})

	return &Program{
		Insns:      c.insns,
		NReg:       c.nReg,
		NCursors:   c.nCursor,
		NSorters:   c.nSorter,
		NRecRegs:   c.nRec,
		NSubCache:  c.nSub,
		NResultCol: nOut,
		ColNames:   outColNames(gp.outCols),
		Correlated: c.correlated,

		groupsDelivered: scanOrder && srcs[0].groupsKnown && srcs[0].groupsSorted,
		scanPlans:       c.scanPlans,
	}, nil
}

// emitLimitOffsetCounters loads the LIMIT/OFFSET running counters (a positive
// OFFSET, a non-negative LIMIT, and a shared constant 1) into fresh registers,
// exactly like compileScanPlain/compileScanSorted. It returns the register
// numbers and which counters are live.
func (c *compiler) emitLimitOffsetCounters(limit, offset *int64) (offsetReg, limitReg, oneReg int, haveOffset, haveLimit bool) {
	if offset != nil && *offset > 0 {
		haveOffset = true
		offsetReg = c.alloc()
		c.emit(literalIntInstr(*offset, offsetReg))
	}
	if limit != nil && *limit >= 0 {
		haveLimit = true
		limitReg = c.alloc()
		c.emit(literalIntInstr(*limit, limitReg))
	}
	if haveOffset || haveLimit {
		oneReg = c.alloc()
		c.emit(literalIntInstr(1, oneReg))
	}
	return
}

// emitOffsetGate is codeOffset for a group that passed HAVING: while the
// OFFSET is positive it is decremented and the group skipped (the returned
// jumps), before its select list is evaluated.
func (c *compiler) emitOffsetGate(offsetReg, oneReg int, haveOffset bool) []int {
	if !haveOffset {
		return nil
	}
	offHas := c.emit(Instruction{Op: OpIf, P1: offsetReg}) // offset!=0 -> skip this row
	offPast := c.emit(Instruction{Op: OpGoto})             // offset==0 -> output
	c.patch(offHas, c.here())
	c.emit(Instruction{Op: OpSubtract, P1: oneReg, P2: offsetReg, P3: offsetReg})
	skip := c.emit(Instruction{Op: OpGoto})
	c.patch(offPast, c.here())
	return []int{skip}
}

// emitGroupRow emits a group's result row and, under a LIMIT, the
// OP_DecrJumpZero after it (selectInnerLoop): the returned jump, taken once the
// LIMIT is used up, is to leave every group still to come unfinished, as C's
// abort flag does. -1 without a LIMIT. A LIMIT of 0 is the caller's to test
// before the first group.
func (c *compiler) emitGroupRow(limitReg, oneReg int, haveLimit bool, outBase, nOut int) int {
	c.emit(Instruction{Op: OpResultRow, P1: outBase, P2: nOut})
	if !haveLimit {
		return -1
	}
	c.emit(Instruction{Op: OpSubtract, P1: oneReg, P2: limitReg, P3: limitReg})
	return c.emit(Instruction{Op: OpIfNot, P1: limitReg})
}

// openGroupOrderSorter opens the sorter a GROUP BY's finished groups are put
// in their ORDER BY's order by: its keys, then the group's emission ordinal
// as a final ascending tiebreak (C pushes groups into the ORDER BY sorter in
// emission order, so its sort is stable over that order).
// explain is whether C SQLite keeps an ORDER BY sorter here.
func (c *compiler) openGroupOrderSorter(gp *groupByPlan, explain bool) int {
	nOrder := len(gp.orderPlans)
	desc := make([]bool, nOrder+1)
	nulls := make([]NullsOrder, nOrder+1)
	// coll's trailing entry is the sequence-number tiebreak, always BINARY.
	coll := make([]string, nOrder+1)
	for i, op := range gp.orderPlans {
		desc[i], nulls[i], coll[i] = op.desc, op.nulls, op.coll
	}
	sorter := c.allocSorter()
	ki := &sorterKeyInfo{nKey: nOrder + 1, desc: desc, nulls: nulls, coll: coll}
	if explain {
		ki.explain = "ORDER BY"
	}
	c.emit(Instruction{Op: OpSorterOpen, P1: sorter, P4: ki})
	return sorter
}

// emitGroupOrderInsert puts a group into its ORDER BY sorter: the record
// [orderKeys.., ordinal, out..] at sort2Base, the outputs already in place at
// its tail, each key a copy of the output it names or computed for the group.
func (c *compiler) emitGroupOrderInsert(plan *aggPlan, gp *groupByPlan, sorter2, sort2Base, nOut, seqReg, curKeyRec, rec2Reg int, omit []bool, byMade, conv bool, keep uint16) {
	nOrder := len(gp.orderPlans)
	outBase := sort2Base + nOrder + 1
	for i, op := range gp.orderPlans {
		if byMade {
			// The groups in the order they were made: the sequence decides.
			c.emit(Instruction{Op: OpNull, P2: sort2Base + i})
			continue
		}
		if op.ordinal > 0 {
			if omit != nil && omit[op.ordinal-1] {
				// The column this term names, coded at the term's place.
				c.emit(Instruction{Op: OpAggResult, P1: outBase + (op.ordinal - 1), P3: curKeyRec, P4: &aggResultInfo{plan: plan, set: aggSetOut, idx: op.ordinal - 1, conv: conv}})
			}
			c.emit(Instruction{Op: OpSCopy, P1: outBase + (op.ordinal - 1), P2: sort2Base + i})
		} else {
			c.emit(Instruction{Op: OpAggResult, P1: sort2Base + i, P3: curKeyRec, P4: &aggResultInfo{plan: plan, set: aggSetOrder, idx: i, conv: conv}})
		}
	}
	c.emit(Instruction{Op: OpSCopy, P1: seqReg, P2: sort2Base + nOrder})
	c.emit(Instruction{Op: OpMakeRecord, P1: sort2Base, P2: nOrder + 1 + nOut, P3: rec2Reg, P5: keep})
	c.emit(Instruction{Op: OpSorterInsert, P1: sorter2, P2: rec2Reg})
}

// emitOrderedDrain emits the sorter-2 drain for a GROUP BY + ORDER BY query:
// sort the group outputs by their ORDER BY keys (with the group's min-rowid as
// a final tiebreak column, reproducing a stable sort over first-seen order),
// then emit each as a result row, LIMIT/OFFSET-gated exactly
// like compileScanSorted's drain (here an early stop on LIMIT is fine -- this
// is the final ordering).
func (c *compiler) emitOrderedDrain(stmt *SelectStmt, sorter2, finalRec, finalBase, nOut int) {
	offsetReg, limitReg, oneReg, haveOffset, haveLimit := c.emitLimitOffsetCounters(streamLimit(stmt), stmt.Offset)

	sortJump := c.emit(Instruction{Op: OpSorterSort, P1: sorter2})
	drainLoop := c.here()

	offGotoNext := -1
	if haveOffset {
		offHas := c.emit(Instruction{Op: OpIf, P1: offsetReg})
		offPast := c.emit(Instruction{Op: OpGoto})
		c.patch(offHas, c.here())
		c.emit(Instruction{Op: OpSubtract, P1: oneReg, P2: offsetReg, P3: offsetReg})
		offGotoNext = c.emit(Instruction{Op: OpGoto})
		c.patch(offPast, c.here())
	}
	limExhausted := -1
	if haveLimit {
		limHas := c.emit(Instruction{Op: OpIf, P1: limitReg})
		limExhausted = c.emit(Instruction{Op: OpGoto})
		c.patch(limHas, c.here())
	}

	c.emit(Instruction{Op: OpSorterData, P1: sorter2, P2: finalRec})
	for i := 0; i < nOut; i++ {
		c.emit(Instruction{Op: OpRecordColumn, P1: finalRec, P2: i, P3: finalBase + i})
	}
	c.emit(Instruction{Op: OpResultRow, P1: finalBase, P2: nOut})
	if haveLimit {
		c.emit(Instruction{Op: OpSubtract, P1: oneReg, P2: limitReg, P3: limitReg})
	}
	sorterNext := c.emit(Instruction{Op: OpSorterNext, P1: sorter2, P2: drainLoop})
	if offGotoNext >= 0 {
		c.patch(offGotoNext, sorterNext)
	}
	drainEnd := c.here()
	c.patch(sortJump, drainEnd)
	if limExhausted >= 0 {
		c.patch(limExhausted, drainEnd)
	}
}

// outColNames extracts the result column names from an expanded select list.
func outColNames(outCols []outputColumn) []string {
	names := make([]string, len(outCols))
	for i, oc := range outCols {
		names[i] = oc.name
	}
	return names
}

// compileNoFromAggregate compiles a FROM-less SELECT with an aggregate
// ("SELECT count(*)", "SELECT sum(5)+1"). outer is the enclosing compile for a
// subquery body, nil at top level. It behaves as a whole-table aggregate over
// one implicit row with no columns: a false WHERE leaves every aggregate with
// zero rows ("SELECT count(*) WHERE 1=0" is 0), and there is always exactly one
// output row. Items are planned with planNoGroupAggregate and nil scopes, so a
// bare column is rejected. Its ORDER BY is resolved and dropped, as C drops it
// for an aggregate without GROUP BY; a term holding an aggregate or a window
// function, which C still computes, declines.
func compileNoFromAggregate(pager *ReadOnlyPager, stmt *SelectStmt, outer *compiler) (*Program, error) {
	if len(stmt.OrderBy) != 0 {
		for i, ot := range stmt.OrderBy {
			if n, ok := orderByOrdinal(stripOrderCollate(ot.Expr)); ok && (n < 1 || int(n) > len(stmt.Columns)) {
				return nil, semanticf("%s ORDER BY term out of range - should be between 1 and %d",
					sqliteOrdinalWord(i+1), len(stmt.Columns))
			}
		}
		orderBy, err := substituteResultAliases(stmt, nil, nil, pager)
		if err != nil {
			return nil, err
		}
		for _, ot := range orderBy.OrderBy {
			if e, ok := stripOrderCollate(ot.Expr).(ColumnExpr); ok && e.Qualifier == "" && e.Schema == "" && hasAliasNamed(stmt.Columns, e.Name) {
				continue
			}
			if containsAggregate(ot.Expr) || exprHasWindow(ot.Expr) {
				return nil, fmt.Errorf("%w: ORDER BY with a FROM-less aggregate", errVDBEUnsupported)
			}
		}
		checked, err := probeSingleRowOrderBy(pager, orderBy, outer, nil, nil)
		if err != nil {
			return nil, err
		}
		if !checked {
			return nil, fmt.Errorf("%w: ORDER BY with a FROM-less aggregate", errVDBEUnsupported)
		}
	}
	if stmt.Having != nil {
		return nil, fmt.Errorf("%w: HAVING without FROM", errVDBEUnsupported)
	}
	for _, sc := range stmt.Columns {
		if sc.Star {
			return nil, fmt.Errorf("%w: \"*\" with a FROM-less aggregate", errVDBEUnsupported)
		}
	}

	outCols, items, allAggs, _, usesGroupBare, perr := planNoGroupAggregate(stmt, nil, nil, pager.colNameMode(), outer)
	if perr != nil {
		// A FROM-less body has no FROM at all, so sqlite3ReferencesSrcList can
		// never answer 1 here: every aggregate in one either names nothing (its
		// -1, which planNoGroupAggregate accepts) or belongs to an ENCLOSING
		// query. The latter is hoisted there when that query can be found --
		// "SELECT (SELECT y FROM (SELECT sum(x) AS y)) FROM t1" is one row of
		// sum(x) over t1 in C SQLite. See vdbe_agg_hoist.go.
		if ae, ok := asAggAssociationError(perr); ok && hoistAggregatesOutward(outer, stmt, ae) {
			return nil, fmt.Errorf("%w: aggregate belongs to an enclosing query", errVDBEUnsupported)
		}
		probe := &compiler{pager: pager, outer: outer, trig: enclosingTriggerCtx(outer)}
		if err := probe.aggNoSuchColumn(perr); err != nil {
			return nil, err
		}
		// A real planning error (bare column reference -- there is no FROM
		// clause for one to name a column of -- wrong-arity aggregate, ...):
		// a genuine rejection, never silently guessed at.
		return nil, declineOrSemantic(perr)
	}
	if usesGroupBare {
		// See compileScanAggregate's identical decline. In practice this
		// never fires here (the bare-column anchor extension still needs a
		// real column to resolve against, which nil scopes can never
		// provide), but declined defensively rather than assumed impossible.
		return nil, fmt.Errorf("%w: bare column resolved via the aggregate anchor row", errVDBEUnsupported)
	}
	// A subquery in the select list is not declined here either (see
	// compileScanAggregate): with no FROM clause there is nothing local for
	// one to correlate to, so it is evaluated exactly like any other
	// row-independent expression at OpAggResult time -- "SELECT count(*),
	// (SELECT 5)" is (1, 5), verified directly against C SQLite.

	// scopes/cursors both nil, nCols 0: the single synthetic row contributes
	// no columns of its own -- see this function's doc comment.
	plan := &aggPlan{outPlans: items}
	// trig from the enclosing chain: a FROM-less aggregate inside a trigger
	// body may name NEW./OLD. ("INSERT INTO tlog2 VALUES((SELECT sum(new.a)))"),
	// and with no trigger context compileColumn has nothing to resolve it
	// against. Same inheritance compileScanAttempt does.
	c := &compiler{pager: pager, outer: outer, trig: enclosingTriggerCtx(outer)}
	if err := compileAggItemPrograms(pager, c, plan); err != nil {
		return nil, err
	}

	// A FROM-less aggregate's select list IS its whole body (no separate WHERE
	// loop at all), evaluated at OpAggResult time -- there is no loop for a
	// nested subquery here to see the contribution of, so nQueryLoop starts
	// distrusted unconditionally rather than inherited from outer. See
	// compiler.nQueryLoopKnown.
	c.nQueryLoopKnown = false
	// With no FROM, a remaining column reference must come from an enclosing
	// compile: rejected at top level, bound to the enclosing cursor in a subquery
	// ("SELECT (SELECT count(*)+a1) FROM t1" is 2,3,4 over a1=1,2,3; count(*) stays
	// in the subquery by C's association rule).
	if ok, missing := bindAggOuterRefs(c, allAggs, itemExprsOf(items)...); !ok {
		if missing != nil {
			return nil, missing
		}
		return nil, fmt.Errorf("%w: column reference in a FROM-less aggregate", errVDBEUnsupported)
	}
	initAddr := c.emit(Instruction{Op: OpInit})
	c.patch(initAddr, 1)
	c.emit(Instruction{Op: OpAggReset, P4: plan})

	resultBase := c.allocN(len(outCols))

	// WHERE gates whether the one synthetic row is stepped into the
	// accumulators at all (a false/NULL WHERE steps zero rows -- e.g.
	// "SELECT count(*) WHERE 1=0" is 0, not zero output rows) -- it never
	// skips the AggResult finalize/eval below, exactly like
	// compileScanAggregate: the query still always yields exactly one
	// output row.
	var whereJumps []int
	if stmt.Where != nil {
		// A FROM-less WHERE still gets the vector-equality split (where.c:6941, 6990);
		// see compiler.inWhereConjunct.
		var werr error
		whereJumps, werr = c.whereFalseJumps(stmt.Where)
		if werr != nil {
			return nil, werr
		}
	}
	// The one synthetic row's per-row expressions are computed into registers
	// here, exactly as compileScanAggregate's scan body does it (planAggArgRegs
	// / emitAggArgRegs), and INSIDE the WHERE gate for the same reason: a row
	// the WHERE rejected is never stepped, so its arguments are never
	// evaluated. Only one body is emitted here -- there is no join, so none of
	// the LEFT/RIGHT re-emission planAggArgRegs' doc comment is about -- but
	// the split is kept so both shapes go through one pair of functions.
	loweredArgs, argsErr := planAggArgRegs(c, plan, false, nil, nil)
	if argsErr != nil {
		return nil, argsErr
	}
	if err := emitAggSteps(c, loweredArgs, func(seg int) {
		c.emit(Instruction{Op: OpAggStep, P2: seg, P3: 0, P4: plan})
	}); err != nil {
		return nil, err
	}
	for _, j := range whereJumps {
		c.patch(j, c.here())
	}

	if !c.isExistsBody(stmt) {
		// See isExistsBody: the output list of an EXISTS is never evaluated.
		for i := range outCols {
			c.emit(Instruction{Op: OpAggResult, P1: resultBase + i, P3: -1, P4: &aggResultInfo{plan: plan, set: aggSetOut, idx: i}})
		}
	}
	skipRow := (stmt.Offset != nil && *stmt.Offset >= 1) || (stmt.Limit != nil && *stmt.Limit == 0)
	if !skipRow {
		c.emit(Instruction{Op: OpResultRow, P1: resultBase, P2: len(outCols)})
	}
	c.emit(Instruction{Op: OpHalt})

	return &Program{
		Insns:      c.insns,
		NReg:       c.nReg,
		NSubCache:  c.nSub,
		NResultCol: len(outCols),
		ColNames:   outColNames(outCols),
		Correlated: c.correlated,
	}, nil
}

// itemExprsOf flattens the planned items' rewritten expressions for
// bindAggOuterRefs. What remains as ColumnExpr is what planGroupByStmt passed
// through as correlated or bad, so walking them is required: otherwise "HAVING
// count(*)<z" with no z anywhere answered zero rows instead of "no such column"
// (select5.test).
func itemExprsOf(items []*itemPlan) []Expr {
	out := make([]Expr, 0, len(items))
	for _, it := range items {
		if it != nil {
			out = append(out, it.rewritten)
		}
	}
	return out
}

// groupPlanItems is every itemPlan a GROUP BY query planned, in one slice: the
// select list, then HAVING, then the non-ordinal ORDER BY terms. All three read
// the same anchor row, so anything that reasons about the anchor has to see all
// three (anchorIdentityFixed) -- as does bindAggOuterRefs, through groupPlanRefs.
func groupPlanItems(gp *groupByPlan) []*itemPlan {
	items := make([]*itemPlan, 0, len(gp.outPlans)+1+len(gp.orderPlans))
	for _, it := range gp.outPlans {
		if it != nil {
			items = append(items, it)
		}
	}
	if gp.havingPlan != nil {
		items = append(items, gp.havingPlan)
	}
	for _, op := range gp.orderPlans {
		if op.item != nil {
			items = append(items, op.item)
		}
	}
	return items
}

// groupsArriveOutOfKeyOrder reports whether the chosen access path (the
// outermost level's idxOrderKey) already delivers the GROUP BY grouping in an
// order other than ascending key, select.c's groupBySort==0 arm. For a GROUP BY,
// wherePathSatisfiesOrderBy matches terms in any order and ignores direction,
// so a DESC index or a permuted one groups and emits non-ascending (with
// "CREATE INDEX i ON t(a DESC)", "GROUP BY a" emits 3,2,1 in C).
//
// A join reaches the same arm: the outer loop alone can satisfy the GROUP BY
// (where.c:5216). The verdict is the one wherePlanOrder stamped on every level,
// and the ascending test reads the outermost key.
func groupsArriveOutOfKeyOrder(srcs []joinSource, scopes []tableScope, gp *groupByPlan) bool {
	if len(srcs) == 0 {
		return false
	}
	outer := 0
	if len(srcs) > 1 {
		jts := joinedTablesFor(srcs)
		if hasRightOuter(jts) {
			return false // computeExecOrder answers FROM order and never asks the port
		}
		order, _, ok := sqliteExecOrder(jts, scopes, nil)
		if !ok {
			return false
		}
		outer = order[0]
	}
	src := &srcs[outer]
	if src.tbl == nil {
		return false
	}
	key := src.idxOrderKey
	n := len(gp.groupExprs)
	// A nil key is the rowid scan, ascending. key.groupsSorted is
	// wherePathSatisfiesOrderBy's own answer for the winning loop
	// (where_plan_index.go), including the pre-loop pinned terms and the nEq skip;
	// an earlier re-derivation here got many eq-pinned shapes wrong.
	if key == nil && len(srcs) == 1 && n > 1 && src.groupsKnown && src.groupsSorted {
		// The rowid scan delivers the groups of several terms, one of them
		// the rowid: they come out in its order, whichever term it is.
		return true
	}
	if key == nil || n == 0 || !key.groupsSorted {
		return false
	}
	// Each GROUP BY term must resolve to a column of the outer table;
	// resolveColumnIndex gives an absolute index (rebased for a join), and a rowid
	// or IPK maps to xnRowid.
	gcol := make([]int, n)
	// An expression key column stands for itself: one id per key position.
	keyCol := func(j int) int {
		if key.cols[j] == xnExpr {
			return xnExpr - 1 - j
		}
		return keyColumnOf(src.tbl, key.cols[j])
	}
	var cv *pcxConv
	for i, ge := range gp.groupExprs {
		// The planner matched the term under its COLLATE (whereSortTerm.coll).
		ce, ok := whereSkipCollate(ge).(ColumnExpr)
		if !ok {
			// A term the walked index holds as an expression (where.c:5396).
			if cv == nil {
				cv = wherePlanTermConv(joinedTablesFor(srcs), scopes)
			}
			px := cv.conv(wherePlanSkipCollateAndLikely(ge))
			at := -1
			for j := range key.exprPcx {
				if key.exprPcx[j] != nil && pcxCompareParse(px, key.exprPcx[j], outer, false) == 0 {
					at = j
					break
				}
			}
			if at < 0 {
				return false
			}
			gcol[i] = keyCol(at)
			continue
		}
		idx, ok := resolveColumnIndex(scopes, ce)
		if !ok {
			return false
		}
		switch {
		case idx <= rowidIdentityBase:
			if len(srcs) > 1 && rowidIdentityBase-idx != outer {
				return true
			}
			idx = xnRowid
		case idx < src.scope.offset || idx >= src.scope.offset+len(src.tbl.cols):
			return true
		default:
			idx -= src.scope.offset
			if idx == src.tbl.ipkIndex {
				idx = xnRowid
			}
		}
		gcol[i] = idx
	}
	// Only which order the satisfied plan delivers is computed here, and that is an
	// optimization: once groupsSorted holds, dropping the sort is correct either way.
	// The walk delivers ascending-key order only when key columns from nEq on carry
	// the remaining GROUP BY terms left to right, all ascending.
	nEq := key.nEq
	if nEq > len(key.cols) {
		nEq = len(key.cols)
	}
	pinned := make(map[int]bool, nEq)
	for j := 0; j < nEq; j++ {
		pinned[keyCol(j)] = true
	}
	inKeyOrder := true
	next := 0 // the next unpinned GROUP BY term the ascending order expects
	for _, c := range gcol {
		if pinned[c] {
			continue
		}
		j := nEq + next
		next++
		// The rowid follows the key's columns, ascending, and is unique: the
		// whole key of a rowid walk, and the end of the grouping either way.
		if j == len(key.cols) && c == xnRowid && !src.tbl.withoutRowid {
			break
		}
		if j >= len(key.cols) || j >= len(key.desc) || key.desc[j] ||
			keyCol(j) != c {
			inKeyOrder = false
			break
		}
	}
	// The plan groups. It is only worth dropping the sort when the order it
	// delivers differs from the ascending-key one sorter1 (and the hash path's
	// keyTupleLess drain) would have produced anyway.
	return !inKeyOrder
}

// groupEmissionOrderProvable reports whether which group comes out first is
// reproducible, separate from the anchor row and the order rows reach step().
// groupsArriveOutOfKeyOrder answers from the planner's verdict; when the planner
// declined there is none, and the sorter1 fallback is right only if C sorted
// too, i.e. no access path could deliver the grouping
// (groupingCouldArriveOrdered). Example: a DISTINCT aggregate argument adds
// WHERE_WANT_DISTINCT (select.c:8483) which the port does not model, and with
// an index on t(a DESC) C emits groups descending.
func groupEmissionOrderProvable(p *ReadOnlyPager, c *compiler, srcs []joinSource,
	scopes []tableScope, gp *groupByPlan, stmt *SelectStmt) bool {
	if len(gp.groupExprs) == 0 {
		return true
	}
	// Scoped to the family the port declines for a DISTINCT aggregate argument,
	// for aggPlanOrderProvable's reason: everywhere else the port decides the
	// scan and groupsArriveOutOfKeyOrder reads its verdict. A statement the port
	// declines for one of its OTHER reasons -- a correlated compile context,
	// sqlite_stat1 present, a generated column -- has the same hazard and is
	// still served ascending; no wrong answer has been MEASURED for one, so it is
	// reported rather than declined blind. One has for a LIMIT or OFFSET, which
	// keeps the groups that come out first: over a WITHOUT ROWID table whose
	// probe chain the port does not build, indexed on (a DESC), C keeps the
	// last ones.
	limited := stmt.Limit != nil || stmt.Offset != nil || stmt.LimitParam != nil || stmt.OffsetParam != nil
	distinctAgg := wherePlanHasDistinctAgg(stmt)
	if !distinctAgg && !(limited && len(srcs) == 1 && !srcs[0].groupsKnown) {
		return true
	}
	if anchorPlanOrderProvable(p, c, srcs, scopes, stmt) {
		return true
	}
	// A single ascending-everywhere grouping is emitted in key order by every
	// plan (groupEmissionAscendingEverywhere), which is the order the sorted
	// drain produces.
	if c != nil && c.outer == nil && groupEmissionAscendingEverywhere(p, srcs, len(gp.groupExprs)) {
		return true
	}
	if !distinctAgg && !groupKeyMayWalkDescending(p, srcs, scopes, gp) {
		return true
	}
	return !groupingCouldArriveOrdered(p, srcs, scopes, gp, stmt)
}

// groupKeyMayWalkDescending is groupEmissionAscendingEverywhere's question
// asked of one table's own indexes: could a loop deliver the single GROUP BY
// column in descending order? Only a DESC key on that column does (the table's
// own text is searched for the word, for a PRIMARY KEY or UNIQUE constraint's
// index); anything this cannot read answers true.
func groupKeyMayWalkDescending(p *ReadOnlyPager, srcs []joinSource, scopes []tableScope, gp *groupByPlan) bool {
	if p == nil || len(srcs) != 1 || srcs[0].tbl == nil || len(gp.groupExprs) != 1 || p.ReverseUnorderedSelects() {
		return true
	}
	tbl := srcs[0].tbl
	ce, ok := gp.groupExprs[0].(ColumnExpr)
	if !ok {
		return true
	}
	idx, ok := resolveColumnIndex(scopes, ce)
	if !ok || idx < 0 || idx >= len(tbl.cols) {
		return true
	}
	owner := p.forDB(srcs[0].dbIdx)
	if owner == nil {
		return true
	}
	rows, err := owner.Schema()
	if err != nil {
		return true
	}
	for i := range rows {
		r := &rows[i]
		switch {
		case r.Type == "table" && equalFoldName(r.Name, tbl.name):
			if groupEmissionOrderWordRe().MatchString(r.SQL) {
				return true
			}
		case r.Type == "index" && equalFoldName(r.TblName, tbl.name) && r.SQL != "":
			ix, err := parseCreateIndexStmt(r.SQL)
			if err != nil || len(ix.desc) != len(ix.cols) {
				return true
			}
			for k := range ix.cols {
				if ix.desc[k] && equalFoldName(ix.cols[k], tbl.cols[idx].Name) {
					return true
				}
			}
		}
	}
	return false
}

// groupingCouldArriveOrdered: could any access path deliver the grouping without
// a sort (select.c's groupBySort==0)? A superset, used only to decline: it
// ignores pinned columns, direction and key column order (a GROUP BY match is
// "not as strict", where.c:5138), and asks only whether some index holds every
// GROUP BY column.
func groupingCouldArriveOrdered(p *ReadOnlyPager, srcs []joinSource, scopes []tableScope, gp *groupByPlan, stmt *SelectStmt) bool {
	if p != nil && len(srcs) > 1 {
		return !groupTermUnorderable(p, srcs, scopes, gp, stmt) && !groupJoinNeverOrdered(p, srcs, scopes, gp, stmt)
	}
	if p == nil || len(srcs) != 1 || srcs[0].tbl == nil {
		return true
	}
	tbl := srcs[0].tbl
	cols := make([]int, 0, len(gp.groupExprs))
	for _, ge := range gp.groupExprs {
		ce, ok := ge.(ColumnExpr)
		if !ok {
			return true
		}
		idx, ok := resolveColumnIndex(scopes, ce)
		if !ok {
			return true
		}
		if idx <= rowidIdentityBase || idx == tbl.ipkIndex {
			// A rowid term is delivered grouped by EVERY access path -- the
			// rowid full scan trivially, an index because its key carries the
			// rowid as a trailing column.
			return true
		}
		cols = append(cols, idx)
	}
	// Asked of the source's OWN catalog, for the reason anchorNoIndexInPlay
	// gives: an index on a table read through "aux.t" is not in the COMPILING
	// pager's schema, and missing it here would answer false and serve.
	owner := p.forDB(srcs[0].dbIdx)
	if owner == nil {
		return true
	}
	// tbl.name, not the FROM item's scope name: wherePlanIndexList matches it
	// against SchemaRow.TblName, which an ALIAS would never equal.
	idxs, _, ok := wherePlanIndexList(owner, tbl, tbl.name, "", false, nil) // groupingCouldArriveOrdered: not yet proven safe here, see where_plan_exprindex_skip.go
	if !ok {
		return true
	}
	for _, ix := range idxs {
		if ix.ipk {
			continue // the fake sPk: its one key column is the rowid, handled above
		}
		covered := true
		for _, gc := range cols {
			found := false
			for _, ac := range ix.aiColumn {
				if ac == gc {
					found = true
					break
				}
			}
			if !found {
				covered = false
				break
			}
		}
		if covered {
			return true
		}
	}
	return false
}

// groupJoinNeverOrdered reports that no join order delivers the grouping
// unsorted. wherePathSatisfiesOrderBy walks the loops outermost first and stops
// at the first that is not order-distinct, so a GROUP BY column satisfied
// neither by an equality term nor by an index of its own table can only be
// satisfied through a run of order-distinct loops -- and that run cannot start
// when no table could be order-distinct as the outermost loop: no one-row
// lookup on constants, no unique index (or rowid) whose key columns are all
// GROUP BY columns or pinned to constants. Every test errs toward "could": an
// OR term pins every column it names, an equality between two columns pins
// both once either is pinned, and any index holding the column disqualifies it.
func groupJoinNeverOrdered(p *ReadOnlyPager, srcs []joinSource, scopes []tableScope, gp *groupByPlan, stmt *SelectStmt) bool {
	if stmt == nil || len(scopes) != len(srcs) || len(stmt.From) != len(srcs) || r37cExprMayReferenceRowid(stmt.Where) {
		return false
	}
	jts := make([]joinedTable, len(srcs))
	for i, s := range srcs {
		if s.tbl == nil || s.derived != nil || s.cteItem != nil || s.vtabItem != nil || s.tbl.withoutRowid || p.forDB(s.dbIdx) == nil {
			return false
		}
		jts[i] = joinedTable{tbl: s.tbl}
	}
	terms := whereSplitAnd(stmt.Where)
	for _, it := range stmt.From {
		if len(it.Using) != 0 || it.Natural || r37cExprMayReferenceRowid(it.On) {
			return false
		}
		terms = append(terms, whereSplitAnd(it.On)...)
	}
	type tc struct{ tab, col int }
	local := func(e Expr) (tc, bool) {
		e, _, _ = whereSkipCollateAndLikely(e)
		tab, col, ok := wherePlanColumnRef(jts, scopes, e)
		return tc{tab, col}, ok
	}
	// each calls f on every column of this FROM clause that e names.
	each := func(e Expr, f func(tc)) {
		var walk func(Expr)
		walk = func(x Expr) {
			if x == nil {
				return
			}
			if _, ok := x.(ColumnExpr); ok {
				if k, ok := local(x); ok {
					f(k)
				}
				return
			}
			wherePlanWalkChildren(x, walk)
		}
		walk(e)
	}
	hasLocal := func(e Expr) bool {
		found := false
		each(e, func(tc) { found = true })
		return found
	}
	eq, pinned := map[tc]bool{}, map[tc]bool{}
	var links [][2]tc
	for _, t := range terms {
		inner, _, _ := whereSkipCollateAndLikely(t)
		var l, r Expr
		switch x := inner.(type) {
		case BinaryExpr:
			switch {
			case x.Op == "=" || x.Op == "==" || equalFoldName(x.Op, "IS"):
				l, r = x.L, x.R
			case equalFoldName(x.Op, "OR"):
				each(x, func(k tc) { eq[k], pinned[k] = true, true })
			}
		case IsNullExpr:
			if k, ok := local(x.X); ok && !x.Not {
				eq[k], pinned[k] = true, true
			}
		case InExpr:
			if !x.Not && x.Sub == nil && len(x.List) == 1 {
				l, r = x.X, x.List[0]
			}
		}
		if l == nil {
			continue
		}
		lk, lok := local(l)
		rk, rok := local(r)
		if lok {
			eq[lk] = true
			if !hasLocal(r) {
				pinned[lk] = true
			}
		}
		if rok {
			eq[rk] = true
			if !hasLocal(l) {
				pinned[rk] = true
			}
		}
		if lok && rok {
			links = append(links, [2]tc{lk, rk})
		}
	}
	for changed := true; changed; {
		changed = false
		for _, lk := range links {
			if pinned[lk[0]] != pinned[lk[1]] {
				pinned[lk[0]], pinned[lk[1]], changed = true, true, true
			}
		}
	}
	groupCols := map[tc]bool{}
	for _, ge := range gp.groupExprs {
		if k, ok := local(ge); ok {
			groupCols[k] = true
		}
	}
	indexes := make([][]whereIndexInfo, len(srcs))
	for i, s := range srcs {
		idxs, _, ok := wherePlanIndexList(p.forDB(s.dbIdx), s.tbl, s.tbl.name, "", false, nil)
		if !ok {
			return false
		}
		indexes[i] = idxs
	}
	for i := range srcs {
		if rowid := (tc{i, -1}); pinned[rowid] || groupCols[rowid] {
			return false
		}
		for _, ix := range indexes[i] {
			if ix.ipk || !ix.onError {
				continue
			}
			all := true
			for _, c := range ix.aiColumn[:ix.nKeyCol] {
				if k := (tc{i, c}); c < 0 || !pinned[k] && !groupCols[k] {
					all = false
					break
				}
			}
			if all {
				return false
			}
		}
	}
	for k := range groupCols {
		if k.col < 0 || eq[k] {
			continue
		}
		inIndex := false
		for _, ix := range indexes[k.tab] {
			if !ix.ipk && slices.Contains(ix.aiColumn, k.col) {
				inIndex = true
			}
		}
		if !inIndex {
			return true
		}
	}
	return false
}

// groupTermUnorderable reports, for a join, a GROUP BY term no plan can
// deliver in order, so C codes the sorter (groupBySort==1) whatever the loop
// nesting. wherePathSatisfiesOrderBy satisfies a term only through a loop's
// index or rowid order, an == or IS constraint on it (also one against an
// outer loop's column), or a loop returning one row (where.c:5160-5340). A
// plain column of an ordinary rowid table with no INTEGER PRIMARY KEY and no
// index at all, named by no WHERE or ON term and with no rowid named there
// either, has none of those: the table has no index, automatic or declared,
// that holds the column, and no one-row loop. Every other shape answers false.
func groupTermUnorderable(p *ReadOnlyPager, srcs []joinSource, scopes []tableScope, gp *groupByPlan, stmt *SelectStmt) bool {
	if stmt == nil || len(scopes) != len(srcs) || len(stmt.From) != len(srcs) {
		return false
	}
	if r37cExprMayReferenceRowid(stmt.Where) {
		return false
	}
	for _, it := range stmt.From {
		if r37cExprMayReferenceRowid(it.On) || len(it.Using) != 0 || it.Natural {
			return false
		}
	}
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		jts[i] = joinedTable{tbl: srcs[i].tbl}
	}
	for _, ge := range gp.groupExprs {
		ce, ok := ge.(ColumnExpr)
		if !ok {
			continue
		}
		tab, col, ok := wherePlanColumnRef(jts, scopes, ce)
		if !ok {
			continue
		}
		s := srcs[tab]
		tbl := s.tbl
		if tbl == nil || tbl.name == "" || s.derived != nil || s.cteItem != nil || s.vtabItem != nil ||
			tbl.withoutRowid || tbl.ipkIndex >= 0 || col < 0 || col >= len(tbl.cols) {
			continue
		}
		owner := p.forDB(s.dbIdx)
		if owner == nil {
			continue
		}
		idxs, _, ok := wherePlanIndexList(owner, tbl, tbl.name, "", false, nil) // groupTermUnorderable: only asks whether any index exists
		if !ok {
			continue
		}
		indexed := false
		for _, ix := range idxs {
			if !ix.ipk {
				indexed = true
			}
		}
		if indexed {
			continue
		}
		name := tbl.cols[col].Name
		probe := &SelectStmt{Where: stmt.Where}
		for _, it := range stmt.From {
			probe.From = append(probe.From, FromItem{On: it.On})
		}
		if !r41WalkStmt(probe, func(x ColumnExpr) bool { return !equalFoldName(x.Name, name) }, func(string) bool { return true }) {
			continue
		}
		return true
	}
	return false
}

// keyColumnOf is build.c's "if( iColumn==pTable->iPKey ) iColumn = XN_ROWID"
// applied to one index-key column number, so an INTEGER PRIMARY KEY column and
// an explicit rowid reference compare as the same thing.
func keyColumnOf(tbl *resolvedTable, col int) int {
	if tbl != nil && col == tbl.ipkIndex {
		return xnRowid
	}
	return col
}

// groupPlanRefs collects everything bindAggOuterRefs must walk for a GROUP BY
// query: every item's rewritten expression (select list, HAVING and ORDER BY
// alike) and every aggregate accumulator template any of them planned.
func groupPlanRefs(gp *groupByPlan) ([]*aggItem, []Expr) {
	items := groupPlanItems(gp)
	var aggs []*aggItem
	for _, it := range items {
		aggs = append(aggs, it.aggTemplates...)
	}
	return aggs, itemExprsOf(items)
}

// anchorPlanOrderProvable reports whether the row order fed to the aggregates is
// provably C's, the precondition for a reproducible anchor row (the group's
// first row without min()/max()). This engine visits a base table in ascending
// rowid (index seeks are sorted back, SeekIndexRowidsSegments) while C may walk
// an index or nest joins differently. Checked: the access path per table
// (anchorNoIndexInPlay) and the join nesting (anchorLoopOrderProvable).
func anchorPlanOrderProvable(p *ReadOnlyPager, c *compiler, srcs []joinSource, scopes []tableScope, stmt *SelectStmt) bool {
	if cPlanDecidedAll(srcs) || wherePlanIndexOrderDecided(p, c, srcs, stmt) || anchorBodyAloneProved(p, c, srcs, scopes, stmt) {
		return true
	}
	// The proofs below are of the forward walk. With no ORDER BY or GROUP BY
	// for sqlite3WhereBegin to keep, whereReverseScanOrder (where.c:7126) walks
	// C's loops backwards under reverse_unordered_selects, and the plain tables
	// here are walked forwards.
	if p.ReverseUnorderedSelects() && len(stmt.OrderBy) == 0 && len(stmt.GroupBy) == 0 && aggSourcesArePlainTables(srcs) {
		return false
	}
	// anchorNoIndexInPlay is a proxy; an index that yields no WhereLoop leaves the
	// plan identical, which wherePlanIndexesProvablyInert proves. A WHERE_MULTI_OR
	// loop comes from an OR term, not an index, and returns rows as concatenated
	// sub-scans; anchorMultiOrInPlay covers it.
	if anchorMultiOrInPlay(p, srcs, scopes, stmt) {
		return false
	}
	// Both proxies speak for REAL indexes only; an automatic index needs none.
	if anchorAutoIndexPossible(p, c, srcs, scopes, stmt) {
		return false
	}
	return (anchorNoIndexInPlay(p, srcs, scopes, stmt) || wherePlanIndexesProvablyInert(p, c, srcs, stmt, nil)) &&
		anchorLoopOrderProvable(srcs, scopes, stmt.Where)
}

// anchorBodyAloneProved is whether the one FROM item of an aggregate query is
// a subquery, view or CTE that C codes by a plan of its own, as a co-routine
// or a table, and that this engine's body follows (derivedOrderAlone): the
// rows reach the aggregate in the order the body makes them. A WHERE may be
// pushed into the body and plan it otherwise, except into a MATERIALIZED CTE
// (tag-select-0420). A body with an ORDER BY may hand its order to the loop
// reading it (wherePathMatchSubqueryOB), which then walks it backwards for a
// max() or stops at its first row, and a nested compile's body plan is not
// followed.
func anchorBodyAloneProved(p *ReadOnlyPager, c *compiler, srcs []joinSource, scopes []tableScope, stmt *SelectStmt) bool {
	if p == nil || c == nil || c.outer != nil || c.rowOuter != nil || len(srcs) != 1 || len(stmt.From) != 1 || len(stmt.Compound) != 0 {
		return false
	}
	s := &srcs[0]
	m10d := s.cteItem != nil && s.cteItem.binding != nil && s.cteItem.binding.m10d == cteM10dYes
	if !(s.derived != nil && s.derivedOrderAlone) && !(s.cteItem != nil && s.cteItem.orderAlone) ||
		stmt.Where != nil && !m10d || anchorAutoIndexPossible(p, c, srcs, scopes, stmt) {
		return false
	}
	body, _, _, ok := p.cSubqueryBody(stmt.From[0])
	if !ok || body == nil || len(body.OrderBy) != 0 || len(body.Compound) != 0 {
		return false
	}
	flat, certain := p.cFlattens(stmt, stmt.From, 0)
	return certain && !flat
}

// anchorAutoIndexPossible reports whether C could walk a table through an
// automatic index, which the no-index proxies miss. Requires automatic_index, a
// non-outermost loop (seed nRow 0 skips it, where.c:5950), and a term
// termCanDriveIndex accepts (where.c:901). Later tests are not modelled;
// "possible" is the safe side.
func anchorAutoIndexPossible(p *ReadOnlyPager, c *compiler, srcs []joinSource, scopes []tableScope, stmt *SelectStmt) bool {
	// A subquery compiled for one live outer row (rowOuter) runs once per row
	// of that loop just as one compiled under an outer compiler does.
	if p == nil || !p.AutomaticIndex() || len(srcs) == 1 && (c == nil || c.outer == nil && c.rowOuter == nil) {
		return false
	}
	conjuncts := splitTopLevelAnd(stmt.Where)
	rightJoin := false
	for i := range srcs {
		conjuncts = append(conjuncts, splitTopLevelAnd(srcs[i].on)...)
		rightJoin = rightJoin || srcs[i].rightOuter
	}
	drives := func(col, other Expr) bool {
		ce, ok := whereSkipCollate(col).(ColumnExpr)
		if !ok {
			return false
		}
		refs := map[int]bool{}
		collectTableRefs(ce, scopes, refs)
		if len(refs) != 1 {
			return false
		}
		for i := range refs {
			if i >= len(srcs) || srcs[i].tbl == nil || isRowidName(r33sFoldIdent(ce.Name)) {
				return false
			}
			// A RIGHT or FULL join is not reordered, so its first item is the
			// outermost loop, at seed 0; its right operand never takes one
			// (termCanDriveIndex's JT_RIGHT assertion, where.c:911).
			if rightJoin && (i == 0 || srcs[i].rightOuter) {
				return false
			}
			if ci, hit := scopes[i].colIndex[r33sFoldIdent(ce.Name)]; !hit || srcs[i].tbl.cols[ci].IsRowidAlias {
				return false
			}
			orefs := map[int]bool{}
			collectTableRefs(other, scopes, orefs)
			return !orefs[i]
		}
		return false
	}
	for _, cj := range conjuncts {
		be, ok := cj.(BinaryExpr)
		if !ok || !(be.Op == "=" || be.Op == "==" || equalFoldName(be.Op, "IS")) {
			continue
		}
		if drives(be.L, be.R) || drives(be.R, be.L) {
			return true
		}
	}
	return false
}

// anchorMultiOrInPlay reports whether an OR term in WHERE or ON can produce a
// WHERE_MULTI_OR loop (exprAnalyzeOrTerm case 3, whereexpr.c:788; where.c:4838),
// which emits rows as concatenated per-disjunct sub-scans (OP_RowSetTest,
// wherecode.c:2404). That order is ported (where_plan_multior_r37a.go) only on
// the path wherePlanIndexOrderDecided answers, checked first; reaching here
// means the planner did not decide, so a possible loop is enough to refuse.
func anchorMultiOrInPlay(p *ReadOnlyPager, srcs []joinSource, scopes []tableScope, stmt *SelectStmt) bool {
	conjuncts := splitTopLevelAnd(stmt.Where)
	for i := range srcs {
		conjuncts = append(conjuncts, splitTopLevelAnd(srcs[i].on)...)
	}
	var ors []Expr
	for _, cj := range conjuncts {
		if b, ok := cj.(BinaryExpr); ok && equalFoldName(b.Op, "OR") {
			ors = append(ors, cj)
		}
	}
	if len(ors) == 0 {
		return false // exprAnalyzeOrTerm never runs, so no case-3 term exists
	}
	allInert := true
	for _, or := range ors {
		if !anchorOrTermProvablyInert(or) {
			allInert = false
			break
		}
	}
	if allInert {
		return false
	}
	if anchorSingleTableOrsCannotYieldLTerm(p, srcs, scopes, ors) {
		return false
	}
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		jts[i] = joinedTable{
			tbl: srcs[i].tbl, on: srcs[i].on,
			left: srcs[i].left, rightOuter: srcs[i].rightOuter,
		}
	}
	terms, ok := wherePlanTermsFrom(jts, scopes, stmt.Where)
	if !ok {
		return true
	}
	return wherePlanTermsHaveOr(terms)
}

// anchorOrTermProvablyInert reports whether OR term or's case-3 indexable mask
// (exprAnalyzeOrTerm, whereexpr.c:707-793) is provably zero, so whereLoopAddOr
// (where.c:4838) builds no WHERE_MULTI_OR loop from it:
//
//   - the OR contains a COLLATE anywhere (whereexpr.c:1319): exprAnalyzeOrTerm
//     never runs;
//   - a direct disjunct is [NOT] EXISTS: allowedOp (whereexpr.c:99) rejects
//     TK_EXISTS, so that disjunct contributes an empty mask (whereexpr.c:733) and
//     "indexable &= b" (whereexpr.c:775) zeroes the whole term.
//
// Any other shape is left unknown, so this only narrows anchorMultiOrInPlay's
// default.
func anchorOrTermProvablyInert(or Expr) bool {
	if wherePlanOrTermIsInert(or) {
		return true
	}
	var disjuncts []Expr
	var split func(Expr)
	split = func(x Expr) {
		if b, ok := x.(BinaryExpr); ok && equalFoldName(b.Op, "OR") {
			split(b.L)
			split(b.R)
			return
		}
		disjuncts = append(disjuncts, x)
	}
	split(or)
	for _, d := range disjuncts {
		if _, ok := d.(ExistsExpr); ok {
			return true
		}
	}
	return false
}

// anchorSingleTableOrsCannotYieldLTerm is a third inertness proof for
// anchorMultiOrInPlay: on a single unindexed rowid table, whereLoopAddOr probes
// each disjunct against the fake rowid key only (where.c:4033; automatic
// indexes are excluded, where.c:4066). A disjunct that references no rowid/IPK
// column contributes no lterm (where.c:2851, 4134), which empties the OR set
// (where.c:4882), so no WHERE_MULTI_OR loop is built and rowid scan order is
// C's. Single source only: resolveColumnIndex's offset equals tbl.ipkIndex only
// then.
func anchorSingleTableOrsCannotYieldLTerm(p *ReadOnlyPager, srcs []joinSource, scopes []tableScope, ors []Expr) bool {
	if len(srcs) != 1 {
		return false
	}
	s := srcs[0]
	if s.tbl == nil || s.tbl.withoutRowid || s.derived != nil || s.vtabItem != nil || s.cteItem != nil {
		return false
	}
	// srcs[0].derived == nil is already guaranteed above, so
	// anchorNoIndexInPlay's derived-source branch (the only one that reads
	// scopes/stmt) can never trigger here -- nil is safe.
	if !anchorNoIndexInPlay(p, srcs, nil, nil) {
		return false
	}
	for _, or := range ors {
		if exprReferencesRowidColumn(or, scopes, s.tbl) {
			return false
		}
	}
	return true
}

// exprReferencesRowidColumn conservatively reports whether e's tree could
// possibly evaluate a ROWID/INTEGER PRIMARY KEY alias column of tbl -- used
// only by anchorSingleTableOrsCannotYieldLTerm above to PROVE an OR clause
// inert, so like exprMightReference (where_plan_exprindex_skip.go) the two
// failure directions are not symmetric: an unmodelled node shape answers
// true ("might reference"), never false. Modelled on that function's own
// traversal.
func exprReferencesRowidColumn(e Expr, scopes []tableScope, tbl *resolvedTable) bool {
	if e == nil {
		return false
	}
	switch x := e.(type) {
	case ColumnExpr:
		idx, ok := resolveColumnIndex(scopes, x)
		if !ok {
			return true
		}
		return idx <= rowidIdentityBase || idx == tbl.ipkIndex
	case LiteralExpr, ParamExpr:
		return false
	case UnaryExpr:
		return exprReferencesRowidColumn(x.X, scopes, tbl)
	case BinaryExpr:
		return exprReferencesRowidColumn(x.L, scopes, tbl) || exprReferencesRowidColumn(x.R, scopes, tbl)
	case IsNullExpr:
		return exprReferencesRowidColumn(x.X, scopes, tbl)
	case InExpr:
		// x.Sub's CONTENTS never matter here, whatever they correlate to:
		// exprMightBeIndexed (whereexpr.c:1198-1220) identifies a term's
		// leftColumn from pLeft (x.X, this InExpr's own tested operand)
		// alone, never from pExpr->x.pSelect. A subquery is not itself a
		// TK_COLUMN node, so it can never BE the rowid match either --
		// only x.X (or a list/vector element) can.
		if exprReferencesRowidColumn(x.X, scopes, tbl) {
			return true
		}
		for _, it := range x.List {
			if exprReferencesRowidColumn(it, scopes, tbl) {
				return true
			}
		}
		return false
	case SubqueryExpr, ExistsExpr:
		// Neither is a TK_COLUMN, and as a whole term both fall outside allowedOp
		// (whereexpr.c:99), so neither can contribute an lterm.
		return false
	case BetweenExpr:
		return exprReferencesRowidColumn(x.X, scopes, tbl) ||
			exprReferencesRowidColumn(x.Lo, scopes, tbl) ||
			exprReferencesRowidColumn(x.Hi, scopes, tbl)
	case LikeExpr:
		return exprReferencesRowidColumn(x.X, scopes, tbl) ||
			exprReferencesRowidColumn(x.Pattern, scopes, tbl) ||
			exprReferencesRowidColumn(x.Escape, scopes, tbl)
	case GlobExpr:
		return exprReferencesRowidColumn(x.X, scopes, tbl) || exprReferencesRowidColumn(x.Pattern, scopes, tbl)
	case CollateExpr:
		return exprReferencesRowidColumn(x.X, scopes, tbl)
	case FuncExpr:
		for _, a := range x.walkArgs() {
			if exprReferencesRowidColumn(a, scopes, tbl) {
				return true
			}
		}
		return false
	case CastExpr:
		return exprReferencesRowidColumn(x.X, scopes, tbl)
	case CaseExpr:
		if x.Base != nil && exprReferencesRowidColumn(x.Base, scopes, tbl) {
			return true
		}
		for _, w := range x.Whens {
			if exprReferencesRowidColumn(w.When, scopes, tbl) || exprReferencesRowidColumn(w.Then, scopes, tbl) {
				return true
			}
		}
		return x.Else != nil && exprReferencesRowidColumn(x.Else, scopes, tbl)
	case RowExpr:
		for _, el := range x.Elems {
			if exprReferencesRowidColumn(el, scopes, tbl) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

// anchorNoIndexInPlay is the access-path half: no scanned table carries an
// index, so C's only option is the rowid scan, which is this engine's order.
// Measured (agg_r26_planorder_test.go), divergence appears only where C has an
// index it chose to use. A superset of the divergent cases; serving them would
// need walking the index C chose, but a secondary-index read here is sorted
// back into rowid order (SeekIndexRowidsSegments). Indexes that can produce no
// loop (neither covering, nor useful for ORDER BY, nor partial, nor INDEXED BY)
// are handled by wherePlanIndexesProvablyInert.
func anchorNoIndexInPlay(p *ReadOnlyPager, srcs []joinSource, scopes []tableScope, stmt *SelectStmt) bool {
	byDB := map[int][]SchemaRow{}
	opaque := false
	for i, s := range srcs {
		// A source of at most one row is no order at all, and what its body walks
		// orders only its own aggregate, which its own compile proves.
		if s.derivedOneRow {
			continue
		}
		// A derived table, vtab or CTE hides its FROM from this walk, and C flattens a
		// simple subquery before planning, so an index can be reached through one
		// ("SELECT group_concat(x) FROM (SELECT x FROM t)" walks a covering index in
		// C). Such an opaque source is provable only when no reachable catalog holds an
		// index at all.
		//
		// A derived table resolveDerivedSource proved simple (derivedOrderProvable: one
		// plain base table) has exactly the order wherePlanSingleTableIndexOrder decided
		// for it, so it is excluded from opaque, provided no outer clause could fold a
		// predicate into it when flattened (select.c:4572-4704):
		// derivedSourceOuterSafe, or the narrower derivedExprOnlyOuterSafe.
		if s.derived != nil && s.derivedOrderProvable &&
			(!s.derivedOrderNeedsOuterSafety || derivedSourceOuterSafe(i, srcs, scopes, stmt) ||
				derivedExprOnlyOuterSafe(p, i, srcs)) {
			continue
		}
		// An fts3/4/5 vtab is excluded from opaque too: vtab items are never flattened
		// (select.c:7781, pSub==0), so no b-tree index can affect them, and both fts
		// modules always deliver rowid/docid order (fts3.c:1612; fts5_main.c:614,
		// FTS5_BI_ORDER_ROWID). Other modules stay opaque. Loop nesting is still
		// checked separately by anchorLoopOrderProvable: a vtab whose MATCH correlates
		// to another table is forced inner in C (where.c:4390; fts3.c:1636;
		// fts5_main.c:657), which the join executor does not reproduce.
		if isFtsVtabSource(p, s) {
			continue
		}
		// A non-materialized CTE flattens on the same terms as a derived table
		// (withExpand, select.c:5722; only restriction 28, select.c:7797), so one whose
		// body cteOrderProvable accepts is excluded from opaque too. Otherwise an
		// unrelated index elsewhere made with3.test's "WITH t1(a) AS (VALUES(1)) ...
		// GROUP BY 1" decline.
		if s.cteItem != nil && s.cteItem.orderProvable {
			continue
		}
		// A RECURSIVE CTE is excluded on a DIFFERENT proof from the one just
		// above -- cteOrderProvable answers false for every one of them, by
		// design -- see recursiveCTEIndexUnreachable (anchor_recursive_cte.go)
		// for the C that makes an index unreachable from inside one
		// (select.c:4354's flattenSubquery restriction (22), select.c:5146's
		// pushDownWhereTerms restriction (2)) and for the 42-answer oracle
		// battery that measured it.
		if s.cteItem != nil && recursiveCTEIndexUnreachable(s.cteItem.binding) {
			continue
		}
		if s.derived != nil || s.vtabItem != nil || s.cteItem != nil {
			opaque = true
			continue
		}
		// A schema-catalog / sqlite_sequence source is this engine's own b-tree,
		// which carries no index either way.
		if s.tbl == nil || s.tbl.name == "" {
			continue
		}
		// An attached table's indexes are not in p.Schema(); forDB returns the owning
		// reader, so each source is checked in its own catalog. A multi-table
		// cross-database FROM is still declined by markWherePlanEligibility.
		rows, ok := byDB[s.dbIdx]
		if !ok {
			owner := p.forDB(s.dbIdx)
			if owner == nil {
				return false // no schema to consult: cannot prove anything
			}
			var err error
			if rows, err = owner.Schema(); err != nil {
				return false
			}
			byDB[s.dbIdx] = rows
		}
		for i := range rows {
			if rows[i].Type == "index" && equalFoldName(rows[i].TblName, s.tbl.name) {
				return false
			}
		}
	}
	if opaque {
		return noIndexAnywhere(p)
	}
	return true
}

// isFtsVtabSource reports whether s is a persisted fts3/fts4/fts5 table, never a
// table-valued function or another module (see anchorNoIndexInPlay). Checked in
// the source's own catalog (p.forDB).
func isFtsVtabSource(p *ReadOnlyPager, s joinSource) bool {
	if s.vtabItem == nil || s.vtabItem.TableFunc {
		return false
	}
	owner := p.forDB(s.dbIdx)
	if owner == nil {
		return false
	}
	name := s.vtabItem.Table
	if _, ok := owner.fts3TableInfo(name); ok {
		return true
	}
	return owner.isFts5Table(name)
}

// derivedSourceOuterSafe reports whether nothing outside srcs[i]'s own body
// could fold a predicate into it when C flattens it (select.c:4572-4704), which
// could change the access path the isolated verdict picked. Over-inclusive by
// design: any reference to index i in WHERE, HAVING, GROUP BY, ORDER BY or any
// join condition (including its own) refuses.
func derivedSourceOuterSafe(i int, srcs []joinSource, scopes []tableScope, stmt *SelectStmt) bool {
	if stmt == nil {
		return false
	}
	refs := map[int]bool{}
	collectTableRefs(stmt.Where, scopes, refs)
	collectTableRefs(stmt.Having, scopes, refs)
	for _, g := range stmt.GroupBy {
		collectTableRefs(g, scopes, refs)
	}
	for _, ot := range stmt.OrderBy {
		collectTableRefs(ot.Expr, scopes, refs)
	}
	for _, s := range srcs {
		collectTableRefs(s.on, scopes, refs)
	}
	return !refs[i]
}

// derivedExprOnlyOuterSafe is the alternative proof for an outer reference to
// derived source i. A flattened predicate can only drive or re-cost an index
// through exprMightBeIndexed (whereexpr.c:1066): a bare TK_COLUMN, or a match
// against an expression index key. If every column source i exposes is a
// computed expression (columnInfo.NoAffinity), substitution never yields a bare
// column, and noExprIndexAnywhere rules out the second arm, so the isolated
// verdict survives (join.test join-14.5).
func derivedExprOnlyOuterSafe(p *ReadOnlyPager, i int, srcs []joinSource) bool {
	if i < 0 || i >= len(srcs) || srcs[i].tbl == nil || len(srcs[i].tbl.cols) == 0 {
		return false
	}
	for _, c := range srcs[i].tbl.cols {
		if !c.NoAffinity {
			return false // a plain passthrough column: the bare-TK_COLUMN arm could still fire on it
		}
	}
	return noExprIndexAnywhere(p)
}

// noExprIndexAnywhere reports whether no reachable index (main, temp,
// attachments) has an expression key column: the precondition of
// exprMightBeIndexed's second arm, without reproducing its match. Autoindexes
// (empty SQL) are plain-column and skipped.
func noExprIndexAnywhere(p *ReadOnlyPager) bool {
	if p == nil {
		return false
	}
	for dbIdx := 0; dbIdx <= len(p.attachedReaders); dbIdx++ {
		owner := p.forDB(dbIdx)
		if owner == nil {
			return false
		}
		rows, err := owner.Schema()
		if err != nil {
			return false
		}
		for i := range rows {
			if rows[i].Type != "index" || rows[i].SQL == "" {
				continue
			}
			pci, perr := parseCreateIndexStmt(rows[i].SQL)
			if perr != nil {
				return false // cannot prove: conservatively assume it might be expression-keyed
			}
			for _, e := range pci.exprs {
				if e != nil {
					return false
				}
			}
		}
	}
	return true
}

// noIndexAnywhere reports whether NO catalog this pager can reach -- its own
// (main plus temp) and every attached database's -- holds an index at all. It is
// what anchorNoIndexInPlay falls back to for a row source whose own FROM clause
// it cannot see; see there.
func noIndexAnywhere(p *ReadOnlyPager) bool {
	if p == nil {
		return false
	}
	for dbIdx := 0; dbIdx <= len(p.attachedReaders); dbIdx++ {
		owner := p.forDB(dbIdx)
		if owner == nil {
			return false
		}
		rows, err := owner.Schema()
		if err != nil {
			return false
		}
		for i := range rows {
			if rows[i].Type == "index" {
				return false
			}
		}
	}
	return true
}

// anchorLoopOrderProvable is the join-nesting half: the anchor is the first row
// of the nesting, and C nests by cost (wherePathSolver), possibly with an
// automatic index. It asks computeExecOrder's own two questions in its order:
// a RIGHT/FULL join pins literal FROM order (hasRightOuter), else the ported
// planner's verdict (sqliteExecOrder). Where the port decides it is right
// (anchor_r28_holes_test.go's control); the heuristic fallback is not C's
// order.
func anchorLoopOrderProvable(srcs []joinSource, scopes []tableScope, where Expr) bool {
	// A source of at most one row orders nothing, wherever it nests.
	if len(srcs)-countOneRowSources(srcs) < 2 {
		// One source: this engine full-scans it in ascending rowid order, which
		// is what SQLite's only remaining access path does too once
		// anchorNoIndexInPlay has established there is no index to walk.
		return true
	}
	// joinedTablesFor (vdbe_join_codegen.go) is the same conversion
	// joinPushdownPlan hands planJoinPushdown, so this cannot drift from the
	// fields the ported planner actually reads -- it used to be duplicated here.
	// hasRightOuter is still asked FIRST: wherePlanDecidedOrder answers false for
	// it (the port never sees such a FROM clause), but computeExecOrder answers
	// literal FROM order outright, which is provable without the port.
	jts := joinedTablesFor(srcs)
	if hasRightOuter(jts) {
		return true
	}
	// Two items with the second LEFT JOINed: whereLoopAddAll forces item 1 after
	// item 0 (where.c:4968, 4990), so the nesting is fixed regardless of cost. Same
	// as computeExecOrder's fallback for this shape. Does not generalize to three
	// items.
	if leftJoinPinsOrder(srcs, scopes, where) {
		return true
	}
	// Two items where one is an fts vtab whose MATCH correlates to the other:
	// computeExecOrder uses this same ftsMatchForcedOrder for the physical nesting,
	// so the answer cannot drift (see where_plan_fts_forced_order.go).
	if _, ok := ftsMatchForcedOrder(jts, scopes, where); ok {
		return true
	}
	return wherePlanDecidedOrder(jts, scopes, where)
}

// anchorIdentityFixed reports whether which row of a group supplies the anchor
// is unobservable, so no order proof is needed. The anchor is read by bare
// columns or, through a subquery, any column of any item (anchorIsRead). If
// the GROUP BY key pins an item to one row per group, every column of it is
// constant within the group: bare columns need their own items pinned, a
// subquery needs all of them. This is where.c's isDistinctRedundant; see
// anchorPinnedTables. An order-sensitive aggregate over an unpinned side is a
// separate question (armOrderSensitive).
func anchorIdentityFixed(srcs []joinSource, scopes []tableScope, gp *groupByPlan, stmt *SelectStmt) bool {
	if len(gp.groupExprs) == 0 || len(srcs) > 64 || len(scopes) != len(srcs) {
		// No GROUP BY key pins anything: a whole-table aggregate's single group
		// is every row the scan produced, so which one is the anchor always
		// shows.
		return false
	}
	pinned := anchorPinnedTables(srcs, scopes, gp.groupExprs)
	if anchorSubqueryRead(gp.selectHasSubquery, stmt) {
		all := uint64(1)<<uint(len(srcs)) - 1
		return pinned&all == all
	}
	need := uint64(0)
	for _, it := range groupPlanItems(gp) {
		if it.bareWide {
			return false
		}
		need |= it.bareTables
	}
	return pinned&need == need
}

// anchorPinnedTables reports, per FROM item, whether the GROUP BY key pins it to
// one row per group. Ported from isDistinctRedundant (where.c), first test only:
// a rowid/IPK in the key, which is unique and non-null without index metadata.
// The UNIQUE-index test is not reproduced (only costs declines). An outer join's
// NULL rowid means the whole item is NULL-extended, still uniform. Only a plain
// column reference counts (not COLLATE or CAST).
func anchorPinnedTables(srcs []joinSource, scopes []tableScope, groupExprs []Expr) uint64 {
	ctx := &evalCtx{tables: scopes}
	var pinned uint64
	pin := func(i int) {
		if i < 0 || i >= len(srcs) {
			return
		}
		// A DERIVED table, CTE, vtab or schema-catalog item is not a base table:
		// its rows are whatever the inner query/module/catalog produced, so no
		// column of it identifies one (a subquery may repeat an INTEGER PRIMARY
		// KEY value freely), and a WITHOUT ROWID table has no rowid to pin with.
		s := &srcs[i]
		if s.derived != nil || s.vtabItem != nil || s.cteItem != nil ||
			s.catalogScope != scopeAny ||
			s.tbl == nil || s.tbl.name == "" || s.tbl.withoutRowid {
			return
		}
		pinned |= uint64(1) << uint(i)
	}
	for _, ge := range groupExprs {
		ce, ok := ge.(ColumnExpr)
		if !ok {
			continue
		}
		_, idx, col, rowidTab, err := resolveColumn(ctx, ce.Qualifier, ce.Name)
		if err != nil {
			continue
		}
		switch {
		case rowidTab >= 0:
			pin(rowidTab)
		case col != nil && col.IsRowidAlias:
			pin(scopeOfValueIndex(scopes, idx))
		}
	}
	return pinned
}

// aggPlanOrderProvable is armOrderSensitive's precondition: the loop-order half
// always, plus the access-path half for statements the planner did not decide
// (wherePlanHasDistinctAgg, LIKE/GLOB/likelihood terms, subquery terms,
// row-value ranges). Where the planner decides the scan, this engine walks the
// index it chose, so non-DISTINCT order-sensitive aggregates are right and
// arming them would only decline. A DISTINCT aggregate argument gives C's
// planner WHERE_WANT_DISTINCT (select.c:8483, 8861), which the port does not
// model.
func aggPlanOrderProvable(p *ReadOnlyPager, c *compiler, srcs []joinSource,
	scopes []tableScope, stmt *SelectStmt) bool {
	if cPlanDecidedAll(srcs) {
		return true
	}
	if !anchorLoopOrderProvable(srcs, scopes, stmt.Where) {
		return false
	}
	if !wherePlanHasDistinctAgg(stmt) && (!aggSourcesArePlainTables(srcs) || wherePlanIndexOrderDecided(p, c, srcs, stmt)) {
		return true
	}
	return anchorPlanOrderProvable(p, c, srcs, scopes, stmt)
}

// cPlanDecidedAll reports a FROM clause whose whole plan markCoroutineReruns
// handed to the executor (joinSource.cPlanDecided).
func cPlanDecidedAll(srcs []joinSource) bool {
	for i := range srcs {
		if !srcs[i].cPlanDecided {
			return false
		}
	}
	return len(srcs) > 1
}

// aggSourcesArePlainTables reports a FROM clause of base tables only -- the
// ported planner's domain, where its declining leaves an index C may walk.
// A derived table, CTE or virtual table arrives in an order of its own making
// (a derived table's ORDER BY, say), which the planner is never asked about.
func aggSourcesArePlainTables(srcs []joinSource) bool {
	for i := range srcs {
		s := &srcs[i]
		if s.derivedOneRow {
			continue
		}
		if s.derived != nil || s.vtabItem != nil || s.cteItem != nil || s.tbl == nil {
			return false
		}
	}
	return len(srcs) > countOneRowSources(srcs)
}

// countOneRowSources counts the sources of at most one row (derivedOneRow).
func countOneRowSources(srcs []joinSource) int {
	n := 0
	for i := range srcs {
		if srcs[i].derivedOneRow {
			n++
		}
	}
	return n
}

// armOrderSensitive marks every order-sensitive accumulator
// (aggItem.orderSensitive) when this query's row order is not provably C's, so
// it declines at finalize only if its accumulation actually depended on order
// (aggItem.orderRiskErr). Separate from the anchor guard: it is step order, not
// a row read, so anchorIdentityFixed cannot excuse it. Arming instead of
// declining keeps order-free results (an integer sum over a join) answering.
func armOrderSensitive(orderProvable bool, aggs []*aggItem) {
	if orderProvable {
		return
	}
	for _, a := range aggs {
		if a != nil && a.orderSensitive() {
			a.orderStrict = true
		}
	}
}

// anyOrderSensitive is armOrderSensitive's question on its own, asked BEFORE the
// proof is computed so a query that needs no proof does not pay for one.
// planVirtualReads sets plan.virtReads where the step gathers whole rows
// (neither rowFree nor rowCols) of a table with a VIRTUAL column, and
// virtAnchor where C reads them only on the anchor row: a whole-table
// aggregate, or a GROUP BY whose loop delivers its groups so that C opens
// no sorter for them.
func planVirtualReads(c *compiler, stmt *SelectStmt, srcs []joinSource, scopes []tableScope, plan *aggPlan) {
	if plan.rowFree || plan.rowCols != nil {
		return
	}
	if !slices.ContainsFunc(srcs, func(s joinSource) bool { return s.tbl != nil && hasVirtualCols(s.tbl.cols) }) {
		return
	}
	plan.virtReads = groupByNeededCols(c, stmt, srcs, scopes, plan.nCols)
	plan.virtAnchor = len(stmt.GroupBy) == 0 || cGroupsDelivered(srcs)
}

// groupByNeededCols is the [cols..] slots of a GROUP BY's row record that
// anything after the scan can read: every column named in the select list,
// HAVING and ORDER BY -- aggregate arguments and bare columns alike, the
// latter read from the group's anchor row -- resolved as the drain resolves
// them (aggDrainRow.slotFor). nil, meaning every column, for "*", any
// subquery (which may read any column through the anchor), and any reference
// it cannot place.
func groupByNeededCols(c *compiler, stmt *SelectStmt, srcs []joinSource, scopes []tableScope, nCols int) []bool {
	d := newAggDrainRow(c, -1, srcs, scopes, nCols)
	if d == nil {
		return nil
	}
	ok := true
	// A select-list alias an ORDER BY or HAVING names is that item, whose
	// columns the select list's own walk marks.
	alias := func(x ColumnExpr) bool {
		if x.Qualifier != "" || x.Schema != "" {
			return false
		}
		for _, sc := range stmt.Columns {
			if sc.HasAlias && equalFoldName(sc.Alias, x.Name) {
				return true
			}
		}
		return false
	}
	var walk func(e Expr)
	walk = func(e Expr) {
		if !ok || e == nil {
			return
		}
		switch x := e.(type) {
		case ColumnExpr:
			if slot := d.slotFor(c, x); slot >= 0 {
				d.need[slot] = true
				return
			}
			if alias(x) {
				return
			}
			slots := d.coalesceSlots(c, x)
			if slots == nil {
				ok = false
				return
			}
			for _, sl := range slots {
				d.need[sl] = true
			}
			return
		case SubqueryExpr, ExistsExpr:
			ok = false
			return
		case InExpr:
			if x.Sub != nil {
				ok = false
				return
			}
		}
		walkExprOperands(e, walk)
	}
	for _, sc := range stmt.Columns {
		if sc.Star {
			return nil
		}
		walk(sc.Expr)
	}
	walk(stmt.Having)
	for _, ot := range stmt.OrderBy {
		walk(ot.Expr)
	}
	if !ok {
		return nil
	}
	return d.need[:nCols]
}

// anyAggOrderBy reports whether any aggregate has its own ORDER BY, whose
// buffering reads the step's evaluation context.
func anyAggOrderBy(aggs []*aggItem) bool {
	for _, a := range aggs {
		if a != nil && a.orderBy != nil {
			return true
		}
	}
	return false
}

func anyOrderSensitive(aggs []*aggItem) bool {
	for _, a := range aggs {
		if a != nil && a.orderSensitive() {
			return true
		}
	}
	return false
}

// aggLoopNQueryLoop runs fn (the aggregate's scan loop, WHERE and arguments)
// under the nQueryLoop C uses for that loop body: the pre-loop value plus this
// FROM clause's nRowOut (where.c:7198). updateAccumulator runs inside the loop,
// so an argument subquery plans with the bumped value; the output phase uses
// the pre-loop one. c.nQueryLoop holds the pre-loop value on entry.
func aggLoopNQueryLoop(c *compiler, preKnown bool, fn func() error) error {
	pre := c.nQueryLoop
	c.nQueryLoop, c.nQueryLoopKnown = pre+c.planNRow, preKnown && c.planNRowOK
	err := fn()
	c.nQueryLoop, c.nQueryLoopKnown = pre, false
	return err
}

// withFromPlanTrust runs fn (anchorPlanOrderProvable or aggPlanOrderProvable)
// with the nQueryLoop trust c had when its FROM clause was planned, before
// compileScanAggregate/GroupBy reset it for children. Without it, a nested
// aggregate re-asking the planner got a different answer than the planner had
// already given (in.test's view over an indexed GROUP BY). The values are
// restored right after fn.
func withFromPlanTrust(c *compiler, savedNQL logEst, savedNQLKnown bool, fn func() bool) bool {
	c.nQueryLoop, c.nQueryLoopKnown = savedNQL, savedNQLKnown
	ok := fn()
	c.nQueryLoopKnown = false
	return ok
}

// errAnchorPlanOrder is the decline anchorPlanOrderProvable produces, shared by
// the GROUP BY and whole-table compilers. It names WHICH half failed, because
// the two are different pieces of work: the first waits on
// whereLoopAddBtreeIndex plus an index-ordered scan cursor, the second on
// whatever markWherePlanEligibility currently refuses. Both keep the same
// leading phrase so one bucket still counts them together. The order-sensitive
// AGGREGATE's own decline is a different message and a different backlog --
// aggItem.orderRiskErr, raised at finalize rather than here.
func errAnchorPlanOrder(indexInPlay bool) error {
	if indexInPlay {
		return fmt.Errorf("%w: a bare column (or correlated select-list subquery) in an aggregate query over an INDEXED table, whose anchor row C SQLite may take from an index scan instead of a rowid-order one", errVDBEUnsupported)
	}
	return fmt.Errorf("%w: a bare column (or correlated select-list subquery) in an aggregate query over a multi-table FROM clause whose JOIN LOOP ORDER the ported planner declined, so which row of a group is its anchor is not reproducible", errVDBEUnsupported)
}

// anchorIsRead reports whether anything reads the group's anchor row: a bare
// column (usesGroupBare) or a subquery in the select list, HAVING or ORDER BY
// (aggResult hands it the anchor). A GROUP BY key column reference reads the
// anchor too but is not counted: its value is equal across the group and only
// its representation (1 vs 1.0) can vary, which already depended on scan order.
// Counting it declined plain "GROUP BY k ... min() ... ORDER BY k" shapes.
func anchorIsRead(usesGroupBare, selectSub bool, stmt *SelectStmt) bool {
	return usesGroupBare || anchorSubqueryRead(selectSub, stmt)
}

// anchorSubqueryRead is anchorIsRead's SUBQUERY half on its own: a subquery in
// any of the three item sets, which unlike a bare column can name any column of
// any FROM item and so cannot be attributed to one (anchorIdentityFixed).
func anchorSubqueryRead(selectSub bool, stmt *SelectStmt) bool {
	if selectSub || exprHasAnchorSubquery(stmt.Having) {
		return true
	}
	for _, ot := range stmt.OrderBy {
		if exprHasAnchorSubquery(ot.Expr) {
			return true
		}
	}
	return false
}

// exprHasAnchorSubquery is exprContainsSubquery minus subqueries inside an
// aggregate's own arguments, which are evaluated per scanned row, never against
// the anchor (e.g. "max((SELECT count(a) OVER (ORDER BY 1)))"). A window call is
// not an aggregate call and is walked normally.
func exprHasAnchorSubquery(e Expr) bool { return anchorSubqueryWalk(e, nil) }

// subqueryReadsOuter reports whether sub can read anything of the query it
// sits in -- the anchor row included. A subquery that compiles ON ITS OWN, with
// no outer scope, resolved every name inside itself, and it resolves them the
// same way with the outer scope present: the innermost scope wins
// (lookupName walks its NameContexts inner to outer, resolve.c). So it reads
// no row of the outer query, and which row is the anchor cannot change it.
// Anything that does not compile alone counts as reading the outer query.
func (c *compiler) subqueryReadsOuter(sub *SelectStmt) bool {
	prog, err := compileSubProgram(c.pager, sub, nil)
	return err != nil || prog.Correlated
}

// anchorSubqueryWalk is exprHasAnchorSubquery with a say in which subqueries
// count: reads, when given, decides for each one; nil counts every one.
func anchorSubqueryWalk(e Expr, reads func(*SelectStmt) bool) bool {
	counts := func(sub *SelectStmt) bool { return reads == nil || reads(sub) }
	// Shadowed so the walk below recurses with reads kept.
	exprHasAnchorSubquery := func(e Expr) bool { return anchorSubqueryWalk(e, reads) }
	switch x := e.(type) {
	case SubqueryExpr:
		return counts(x.Stmt)
	case ExistsExpr:
		return counts(x.Stmt)
	case UnaryExpr:
		return exprHasAnchorSubquery(x.X)
	case BinaryExpr:
		return exprHasAnchorSubquery(x.L) || exprHasAnchorSubquery(x.R)
	case IsNullExpr:
		return exprHasAnchorSubquery(x.X)
	case InExpr:
		if x.Sub != nil && counts(x.Sub) {
			return true
		}
		if exprHasAnchorSubquery(x.X) {
			return true
		}
		for _, it := range x.List {
			if exprHasAnchorSubquery(it) {
				return true
			}
		}
		return false
	case BetweenExpr:
		return exprHasAnchorSubquery(x.X) || exprHasAnchorSubquery(x.Lo) || exprHasAnchorSubquery(x.Hi)
	case LikeExpr:
		return exprHasAnchorSubquery(x.X) || exprHasAnchorSubquery(x.Pattern)
	case GlobExpr:
		return exprHasAnchorSubquery(x.X) || exprHasAnchorSubquery(x.Pattern)
	case MatchExpr:
		return exprHasAnchorSubquery(x.X) || exprHasAnchorSubquery(x.Pattern)
	case CollateExpr:
		return exprHasAnchorSubquery(x.X)
	case FuncExpr:
		if isAggregateCall(x) {
			// The whole argument list -- including any subquery in it -- is
			// evaluated per scanned row by aggItem.step, never against the
			// anchor. See the doc comment above.
			return false
		}
		for _, a := range x.walkArgs() {
			if exprHasAnchorSubquery(a) {
				return true
			}
		}
		return false
	case CastExpr:
		return exprHasAnchorSubquery(x.X)
	case RowExpr:
		for _, el := range x.Elems {
			if exprHasAnchorSubquery(el) {
				return true
			}
		}
		return false
	case CaseExpr:
		if x.Base != nil && exprHasAnchorSubquery(x.Base) {
			return true
		}
		for _, w := range x.Whens {
			if exprHasAnchorSubquery(w.When) || exprHasAnchorSubquery(w.Then) {
				return true
			}
		}
		return x.Else != nil && exprHasAnchorSubquery(x.Else)
	default:
		return false
	}
}

// orderIsGroupKeyOrder reports whether ORDER BY asks for exactly what
// compileScanGroupByHash emits (group keys in sorter1's order, descending where
// the ORDER BY pushed DESC onto them, NULLs smallest, BINARY), so the sort can
// be skipped, as select.c drops it on orderByGrp. Without it "GROUP BY k ORDER
// BY k" sorted every row, and under DESC the sorter's record turned a REAL
// generated column's integer value into an integer where C hands it on as a
// REAL. Narrow on purpose: the group keys positionally and completely, matched
// by expression equality (not ordinals or aliases). Collation is excluded by
// the caller; LIMIT/OFFSET are applied by the hash path.
func orderIsGroupKeyOrder(stmt *SelectStmt, gp *groupByPlan) bool {
	if stmt == nil || gp == nil || len(gp.groupExprs) == 0 {
		return false
	}
	if len(stmt.OrderBy) != len(gp.groupExprs) {
		return false
	}
	for i, ot := range stmt.OrderBy {
		if ot.Expr == nil || ot.Desc != (i < len(gp.groupDesc) && gp.groupDesc[i]) {
			return false
		}
		if ot.Nulls != NullsDefault && (ot.Nulls == NullsFirst) == ot.Desc {
			return false
		}
		if !exprEqual(ot.Expr, gp.groupExprs[i]) {
			return false
		}
		// A bare name that is a result alias sorts by the aliased column
		// (resolveAsName), not by the group key of the same spelling.
		if colRef, ok := ot.Expr.(ColumnExpr); ok && colRef.Qualifier == "" && findOutputColByName(gp.outCols, colRef.Name) >= 0 {
			return false
		}
	}
	return true
}

// minMaxRowidQuery recognises C's min/max-optimized shape (select.c
// minMaxQuery): "SELECT min(x) FROM t" or max(x), where x is t's rowid or its
// INTEGER PRIMARY KEY, over one ordinary rowid table of the main database, with
// no WHERE, HAVING, LIMIT or OFFSET. Its answer is the table's first or last
// rowid, which OpRowidBound reads without visiting the rows between: the scan
// it falls back to was 20-35 ms at 100k rows, and a DELETE ... WHERE id =
// (SELECT max(id) FROM t) ran it once per statement.
func minMaxRowidQuery(c *compiler, stmt *SelectStmt, srcs []joinSource, plan *aggPlan, nOut int) (root uint32, max, ok bool) {
	if nOut != 1 || len(stmt.Columns) != 1 || len(srcs) != 1 || stmt.Where != nil || stmt.Having != nil ||
		len(stmt.GroupBy) != 0 || stmt.Limit != nil || stmt.Offset != nil || stmt.LimitParam != nil || stmt.OffsetParam != nil ||
		plan.havingPlan != nil {
		return 0, false, false
	}
	fe, isFunc := stmt.Columns[0].Expr.(FuncExpr)
	if !isFunc || fe.Star || fe.Over != nil || fe.Filter != nil || len(fe.OrderBy) != 0 || len(fe.Args) != 1 {
		return 0, false, false
	}
	switch strings.ToLower(fe.Name) {
	case "max":
		max = true
	case "min":
	default:
		return 0, false, false
	}
	s := srcs[0]
	if s.tbl == nil || s.tbl.withoutRowid || s.derived != nil || s.vtabItem != nil || s.cteItem != nil ||
		s.catalogScope != scopeAny || s.dbIdx != 0 || len(s.memberScopes) != 0 || s.rightOuter || s.left {
		return 0, false, false
	}
	if !isScopeRowidRef(c, s, fe.Args[0]) {
		return 0, false, false
	}
	return s.tbl.root, max, true
}

// emitGroupOutputs emits a GROUP BY group's select list and its HAVING, which
// jumps (the returned jumps, to be patched past the group's output) when false
// or NULL. C finalizes every aggregate, then tests HAVING, then evaluates the
// select list (select.c, finalizeAggFunctions before sqlite3ExprIfFalse before
// selectInnerLoop). An item here finalizes its own aggregates, so where any
// item names one the select list is evaluated first, its finalizing raising
// for every group as C's does; where none does, HAVING comes first, and a
// group it drops evaluates nothing more, as in C. offset, when not nil, codes
// the OFFSET's test where selectInnerLoop codes it (codeOffset): after HAVING,
// before the select list where HAVING lets it.
func (c *compiler) emitGroupOutputs(stmt *SelectStmt, plan *aggPlan, gp *groupByPlan, nOut, outBase, havingReg, curKeyRec int, omit []bool, conv bool, offset func() []int) []int {
	var skips []int
	gate := func() {
		if offset != nil {
			skips = append(skips, offset()...)
		}
	}
	outputs := func() {
		if !c.isExistsBody(stmt) {
			// See isExistsBody: the output list of an EXISTS is never evaluated.
			for i := 0; i < nOut; i++ {
				if omit != nil && omit[i] {
					continue
				}
				c.emit(Instruction{Op: OpAggResult, P1: outBase + i, P3: curKeyRec, P4: &aggResultInfo{plan: plan, set: aggSetOut, idx: i, conv: conv}})
			}
		}
	}
	if gp.havingPlan == nil {
		gate()
		outputs()
		return skips
	}
	havingFirst := true
	for _, op := range plan.outPlans {
		if len(op.aggTemplates) > 0 {
			havingFirst = false
		}
	}
	if !havingFirst && conv {
		// An IN converts a group value, so the items run in C's order: every
		// aggregate finalized, HAVING, then the select list.
		c.emit(Instruction{Op: OpAggResult, P1: havingReg, P3: curKeyRec, P4: &aggResultInfo{plan: plan, set: aggSetFinal, conv: true}})
		havingFirst = true
	}
	if !havingFirst {
		outputs()
	}
	c.emit(Instruction{Op: OpAggResult, P1: havingReg, P3: curKeyRec, P4: &aggResultInfo{plan: plan, set: aggSetHaving, idx: 0, conv: conv}})
	// HAVING false or NULL -> skip this group's output.
	skips = append(skips, c.emit(Instruction{Op: OpIfNot, P1: havingReg, P3: 1}))
	gate()
	if havingFirst {
		outputs()
	}
	return skips
}

// aggConvOrder is how plan's result runs in C's order when an IN in it
// converts a group value (aggPlan.converts), or ok false. With an ORDER BY
// sorter and no DISTINCT, selectInnerLoop codes a select-list column an ORDER
// BY term names at that term's place, after the other columns, once for each
// term naming it (SQLITE_ECEL_OMITREF): omit marks those columns. C drops the
// sorter when the ORDER BY is the GROUP BY's own list (sqlite3ExprListCompare,
// select.c): the groups come out as they are made (byMade), and keys the
// conversion changed must not sort them. A term written as a column's
// expression is not followed here.
func aggConvOrder(plan *aggPlan, gp *groupByPlan, sorted bool) (omit []bool, byMade, ok bool) {
	if !plan.converts() {
		return nil, false, false
	}
	byMade = orderIsGroupList(plan, gp)
	sorted = sorted && !byMade
	omit = make([]bool, len(plan.outPlans))
	for _, op := range gp.orderPlans {
		switch {
		case op.ordinal > 0:
			if sorted {
				omit[op.ordinal-1] = true
			}
		case op.item != nil:
			for _, out := range plan.outPlans {
				if exprEqual(op.item.rewritten, out.rewritten) {
					return nil, false, false
				}
			}
		}
	}
	return omit, byMade, true
}

// orderIsGroupList reports whether the ORDER BY is the GROUP BY's list,
// term for term: each term the key at its own position, or the column it is.
func orderIsGroupList(plan *aggPlan, gp *groupByPlan) bool {
	if len(gp.orderPlans) != len(gp.groupExprs) {
		return false
	}
	for i, op := range gp.orderPlans {
		e := Expr(nil)
		switch {
		case op.ordinal > 0:
			e = plan.outPlans[op.ordinal-1].rewritten
		case op.item != nil:
			e = op.item.rewritten
		}
		switch k := e.(type) {
		case groupKeyExpr:
			if k.idx != i {
				return false
			}
		case groupBareColExpr:
			if k.isRowid || k.idx != plan.keyColumn(i) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// converts reports whether an IN in plan's result converts a group value in
// place (inSubPlan.conv).
func (plan *aggPlan) converts() bool {
	items := append([]*itemPlan{plan.havingPlan}, plan.outPlans...)
	for _, op := range plan.orderPlans {
		items = append(items, op.item)
	}
	for _, it := range items {
		if it == nil || it.prog == nil || it.prog.prog == nil {
			continue
		}
		for _, in := range it.prog.prog.Insns {
			if p, ok := in.P4.(*inSubPlan); ok && in.Op == OpInSub && p.conv != nil {
				return true
			}
		}
	}
	return false
}

// distinctArgIsRowid is isDistinctRedundant's first test (where.c) for a
// whole-table aggregate over one table whose one call is DISTINCT: its
// argument is the table's rowid, so the values are distinct already.
func distinctArgIsRowid(stmt *SelectStmt, srcs []joinSource, scopes []tableScope) bool {
	arg, single, ok := wherePlanWholeTableDistinctArg(stmt)
	col, isCol := arg.(ColumnExpr)
	if !ok || !single || !isCol || len(srcs) != 1 || srcs[0].tbl == nil {
		return false
	}
	if isRowidRefIn(scopes, col) {
		return true
	}
	i, found := resolveColumnIndex(scopes, col)
	return found && srcs[0].tbl.ipkIndex >= 0 && i == srcs[0].tbl.ipkIndex
}

// cGroupBySorts is select.c's groupBySort: the planner decided the loop and it
// does not deliver the GROUP BY's groups, so C reads every row back from its
// sorter. Where the planner did not decide, it is false.
func cGroupBySorts(srcs []joinSource) bool {
	return len(srcs) > 0 && srcs[0].groupsKnown && !srcs[0].groupsSorted
}

// cGroupsDelivered is the other verdict: the loop the planner decided delivers
// the groups, and C opens no sorter for them.
func cGroupsDelivered(srcs []joinSource) bool {
	return len(srcs) > 0 && srcs[0].groupsKnown && srcs[0].groupsSorted
}

// cGroupsByRuns is cGroupsDelivered where a GROUP BY term the loop takes as
// pinned converts the column (joinSource.pinConverts): C, comparing each row
// with the one before as stored, opens a group wherever the value changes.
func cGroupsByRuns(srcs []joinSource) bool {
	return cGroupsDelivered(srcs) && srcs[0].pinConverts
}

// Where a GROUP BY key can take a MEM_IntReal from, on a GROUP BY C reads back
// from its sorter: a table's REAL VIRTUAL generated column, a subquery's
// column that is not REAL, a scalar subquery. A subquery's REAL column is read
// as a REAL to begin with (compiler.realKeyCursors).
const (
	keySrcTable uint8 = 1 << iota
	keySrcInt
	keySrcSub
)

// What an item's read makes of such a key. The record of C's sorter holds the
// integer, which the select-list entry C points at the key's register reads
// (sqlite3ExprToRegister). Every other reference C codes again from the
// columns it read out of the record: a table's REAL column is then a REAL,
// a subquery's other column the integer, a scalar subquery its own value.
const (
	keyOpNone uint8 = iota
	keyOpInt
	keyOpReal
	keyOpDecline
)

var errGroupKeyIntReal = fmt.Errorf("%w: a GROUP BY key holding a REAL generated column's integer value from more than one kind of source", errVDBEUnsupported)

// keySrcsOf is plan.keySrcs' entry for the GROUP BY term ge; derived marks the
// row block's columns of a subquery.
func keySrcsOf(plan *aggPlan, derived []bool, ge Expr) uint8 {
	var srcs uint8
	var walk func(Expr)
	walk = func(x Expr) {
		if ce, ok := x.(ColumnExpr); ok {
			idx, ok := resolveColumnIndex(plan.scopes, ce)
			switch {
			case !ok || idx < 0 || idx >= len(derived):
			case slices.Contains(plan.intCols, idx):
				srcs |= keySrcInt
			case !derived[idx] && slices.Contains(plan.realCols, idx):
				srcs |= keySrcTable
			}
			return
		}
		walkExprOperands(x, walk)
	}
	walk(ge)
	if exprContainsSubquery(ge) {
		srcs |= keySrcSub
	}
	return srcs
}

// keyOpOf is what a reference C codes again makes of a key from srcs.
func keyOpOf(srcs uint8) uint8 {
	switch {
	case srcs == 0 || srcs == keySrcSub:
		return keyOpNone
	case srcs == keySrcTable:
		return keyOpReal
	case srcs == keySrcInt:
		return keyOpInt
	}
	return keyOpDecline
}

// groupKeyReads sets plan.keySrcs and every item's keyOps.
//
// The select-list entry C points at a key's register is the one a GROUP BY
// term's iOrderByCol names (an ordinal's, else the last one equal to the
// term), when it is not a column, and no ORDER BY sorter reads it from its
// own key (selectInnerLoop's SQLITE_ECEL_OMITREF).
//
// A HAVING term made of GROUP BY terms alone C moves into the WHERE
// (havingToWhere), where it reads the key as the row has it.
func groupKeyReads(p *ReadOnlyPager, stmt *SelectStmt, srcs []joinSource, scopes []tableScope, gp *groupByPlan, plan *aggPlan) {
	n := 0
	for i := range srcs {
		n += len(sourceScopes(srcs[i]))
	}
	if n != len(scopes) || len(stmt.GroupBy) != len(gp.groupExprs) {
		return
	}
	derived := make([]bool, plan.nCols)
	for i := range srcs {
		if srcs[i].derived == nil && srcs[i].cteItem == nil {
			continue
		}
		for j := range srcs[i].tbl.cols {
			if k := srcs[i].scope.offset + j; k < len(derived) {
				derived[k] = true
			}
		}
	}
	keySrcs := make([]uint8, len(gp.groupExprs))
	any := false
	for j, ge := range gp.groupExprs {
		keySrcs[j] = keySrcsOf(plan, derived, ge)
		any = any || keySrcs[j] != 0
	}
	if !any || !p.mayHoldIntReal() {
		return
	}
	plan.keySrcs = keySrcs

	sorted := len(gp.orderPlans) > 0 && !srcs[0].groupSorter
	again := make([]uint8, len(keySrcs))
	for j := range keySrcs {
		again[j] = keyOpOf(keySrcs[j])
	}
	for _, out := range plan.outPlans {
		out.keyOps = again
	}
	for _, op := range gp.orderPlans {
		if op.item != nil {
			op.item.keyOps = again
		}
	}

	keyOf := func(e Expr) (int, bool) {
		k, ok := e.(groupKeyExpr)
		return k.idx, ok && k.owner == nil && k.idx >= 0 && k.idx < len(keySrcs)
	}
	reg := make([]bool, len(plan.outPlans))
	for j, ge := range stmt.GroupBy {
		at := -1
		if n, ok := orderByOrdinal(stripOrderCollate(ge)); ok {
			at = int(n) - 1
		} else if !exprContainsSubquery(ge) {
			// One holding a subquery equals no entry (sqlite3ExprCompare).
			for i, out := range plan.outPlans {
				if k, ok := keyOf(out.rewritten); ok && exprEqual(gp.groupExprs[k], gp.groupExprs[j]) {
					at = i
				}
			}
		}
		if at >= 0 && at < len(reg) {
			k, ok := skipCollateAndLikely(plan.outPlans[at].rewritten).(groupKeyExpr)
			_, isKey := keyOf(k)
			reg[at] = ok && isKey && !k.col
		}
	}
	if sorted && !stmt.Distinct {
		for _, op := range gp.orderPlans {
			switch {
			case op.ordinal > 0 && op.ordinal <= len(reg):
				reg[op.ordinal-1] = false
			case op.item != nil:
				at := -1
				for i, out := range plan.outPlans {
					if exprEqual(op.item.rewritten, out.rewritten) {
						at = i
					}
				}
				if at >= 0 {
					reg[at] = false
				}
			}
		}
	}
	for i, out := range plan.outPlans {
		if k, ok := keyOf(skipCollateAndLikely(out.rewritten)); ok && reg[i] {
			ops := slices.Clone(again)
			if keySrcs[k] != 0 {
				ops[k] = keyOpInt
			}
			out.keyOps = ops
		}
	}

	if plan.havingPlan == nil {
		return
	}
	// Only the integer differs from the key as the row has it, inside one
	// expression: a REAL and a MEM_IntReal compute alike.
	// moved and kept are the keys a term C moves, and one it keeps, reads;
	// through its column (a subquery's that is not REAL) where col is set.
	moved, kept := make([]bool, len(keySrcs)), make([]bool, len(keySrcs))
	col := make([]bool, len(keySrcs))
	keyCol := func(idx int) int {
		for k := range keySrcs {
			if plan.keyColumn(k) == idx {
				return k
			}
		}
		return -1
	}
	for _, cj := range splitTopLevelAnd(plan.havingPlan.rewritten) {
		isKept := exprContainsSubquery(cj) || exprCallsNondeterministicFunc(cj)
		var refs []int
		var walk func(Expr)
		walk = func(x Expr) {
			switch t := x.(type) {
			case groupKeyExpr:
				if k, ok := keyOf(t); ok {
					refs = append(refs, k)
				}
			case groupAggExpr:
				isKept = true
			case groupBareColExpr:
				k := keyCol(t.idx)
				if t.isRowid || t.owner != nil || k < 0 {
					isKept = true
				} else if slices.Contains(plan.intCols, t.idx) {
					refs = append(refs, k)
					col[k] = true
				}
			}
			walkExprOperands(x, walk)
		}
		walk(cj)
		if exprContainsSubquery(cj) {
			for k := range kept {
				kept[k] = true
			}
		}
		for _, k := range refs {
			if isKept {
				kept[k] = true
			} else {
				moved[k] = true
			}
		}
	}
	ops := make([]uint8, len(keySrcs))
	colKeys := map[int]int{}
	for k := range ops {
		switch op := again[k]; {
		case keySrcs[k]&keySrcInt == 0:
		case moved[k] && kept[k]:
			ops[k] = keyOpDecline
		case col[k] && moved[k]:
			colKeys[plan.keyColumn(k)] = k
		case !col[k] && kept[k]:
			ops[k] = op
		}
	}
	plan.havingPlan.keyOps = ops
	if len(colKeys) > 0 {
		plan.havingPlan.colKeys = colKeys
	}
}

var errGroupKeyFlattened = fmt.Errorf("%w: a GROUP BY key holding a REAL generated column's integer value from a subquery C flattens into a join", errVDBEUnsupported)

var errSortFlattened = fmt.Errorf("%w: a sorted row holding a REAL generated column's integer value from a subquery C flattens", errVDBEUnsupported)

// flatLoneAgain is non-nil for a GROUP BY over one subquery that C flattens
// and this engine did not, where the planner gave no verdict on C's sorter:
// that sorter stores the columns of the tables the subquery reads, and the
// subquery's expressions are evaluated again from them. again[j]: column j
// reads none of them outside a subquery of its own, so its value is the same
// either way and keeps its MEM_IntReal. Any other column, and a GROUP BY
// key, declines on one: what it is then is C's plan of another FROM clause.
func flatLoneAgain(p *ReadOnlyPager, stmt *SelectStmt, srcs []joinSource) []bool {
	if p == nil || len(srcs) != 1 || len(stmt.From) != 1 || srcs[0].groupsKnown || srcs[0].tbl == nil ||
		!srcs[0].cFlatLone && !srcs[0].cFlatLoneOpen || !p.mayHoldIntReal() {
		return nil
	}
	again := make([]bool, len(srcs[0].tbl.cols))
	body, _, _, ok := p.cSubqueryBody(stmt.From[0])
	if !ok || srcs[0].cFlatLoneOpen || len(body.Compound) != 0 || len(body.Columns) != len(again) {
		return again
	}
	for j, col := range body.Columns {
		if col.Star {
			return make([]bool, len(again))
		}
		again[j] = wherePlanWalkColumnsSub(col.Expr, func(ColumnExpr) bool { return false }, func(*SelectStmt) bool { return true })
	}
	return again
}

// compileGroupKey compiles the GROUP BY term ge in the scan body, under
// compiler.realKeyCursors where plan follows its keys' MEM_IntReals.
//
// A term reading a column that is not REAL of a subquery C flattened into the
// join (joinSource.cFlattened) declines on such a value: C's sorter would
// store it as an integer, and whether C sorts is its plan of another FROM
// clause.
func compileGroupKey(c *compiler, plan *aggPlan, srcs []joinSource, ge Expr) (int, error) {
	r, err := compileGroupKeyExpr(c, plan, srcs, ge)
	if err == nil && rightJoinItem(srcs) == -1 && c.pager.mayHoldIntReal() && groupKeyReadsFlattened(plan, srcs, ge) {
		c.emit(Instruction{Op: OpIntRealInt, P1: r, P2: 2})
	}
	return r, err
}

func compileGroupKeyExpr(c *compiler, plan *aggPlan, srcs []joinSource, ge Expr) (int, error) {
	if plan.keySrcs == nil {
		return c.compileExpr(ge)
	}
	defer func(prev []int) { c.realKeyCursors = prev }(c.realKeyCursors)
	c.realKeyCursors = nil
	for i := range srcs {
		if srcs[i].derived != nil || srcs[i].cteItem != nil {
			c.realKeyCursors = append(c.realKeyCursors, srcs[i].scope.cursor)
		}
	}
	return c.compileExpr(ge)
}

// groupKeyReadsFlattened reports whether the GROUP BY term ge reads a column
// that is not REAL of a source with cFlattened set.
func groupKeyReadsFlattened(plan *aggPlan, srcs []joinSource, ge Expr) bool {
	found := false
	var walk func(Expr)
	walk = func(x Expr) {
		ce, ok := x.(ColumnExpr)
		if !ok {
			walkExprOperands(x, walk)
			return
		}
		idx, ok := resolveColumnIndex(plan.scopes, ce)
		if !ok {
			return
		}
		for i := range srcs {
			if j := idx - srcs[i].scope.offset; srcs[i].cFlattened && srcs[i].tbl != nil && j >= 0 && j < len(srcs[i].tbl.cols) {
				found = found || !srcs[i].tbl.cols[j].readsIntRealAsReal(true)
			}
		}
	}
	walk(ge)
	return found
}

// groupDescOf is the direction each GROUP BY key's groups come out in:
// gp.groupDesc where C sorts them, and the loop's own order where its outer
// loop delivers them, since the direction of a GROUP BY term is not read
// there (wherePathSatisfiesOrderBy under WHERE_GROUPBY). That order is
// ascending for a table, whose descending or permuted walks
// groupsArriveOutOfKeyOrder answers, and a subquery's own ORDER BY, term for
// term (where.c:5098). A table's loop is reversed only for an ORDER BY it
// satisfies too (groupOrderSat).
func groupDescOf(gp *groupByPlan, srcs []joinSource) []bool {
	if len(srcs) == 0 || !srcs[0].groupsKnown || !srcs[0].groupsSorted {
		return gp.groupDesc
	}
	sat := srcs[0].groupOrderSat
	outer := &srcs[0]
	if len(srcs) > 1 {
		outer = nil
		for i := range srcs {
			if k := srcs[i].idxOrderKey; k != nil && k.level == 0 && srcs[i].wherePlanOK {
				if outer != nil {
					return gp.groupDesc
				}
				outer = &srcs[i]
			}
		}
		if outer == nil {
			return gp.groupDesc
		}
	}
	switch {
	case outer.derived == nil && outer.cteItem == nil:
		if sat {
			return gp.groupDesc
		}
		return nil
	case outer.subOrdered && len(outer.subDesc) >= len(gp.groupExprs):
		// The ORDER BY's direction is not read here either: the pass that
		// finds the loop sorted (where.c:6239) runs under the same
		// WHERE_GROUPBY (wherePathMatchSubqueryOB, where.c:5103).
		return outer.subDesc[:len(gp.groupExprs)]
	}
	return gp.groupDesc
}

// cGroupOrderSorts is whether C keeps the ORDER BY sorter of a GROUP BY whose
// groups its loop delivers: the ORDER BY is not the GROUP BY's list, or the
// loop is not known to deliver its order (sqlite3WhereIsSorted, which a
// one-row loop never sets). The finished groups then pass through a record.
func cGroupOrderSorts(srcs []joinSource) bool {
	return len(srcs) > 0 && srcs[0].groupsKnown && srcs[0].groupsSorted && !srcs[0].groupOrderSat
}

// groupOrderKeep is the ORDER BY record's p5KeepReal where C drops the ORDER
// BY of a GROUP BY that its loop delivers sorted (joinSource.groupOrderSat)
// or that it reads back from its GROUP BY sorter (groupSorter): no record
// stores the finished groups there.
func groupOrderKeep(srcs []joinSource) uint16 {
	if len(srcs) > 0 && (srcs[0].groupOrderSat || srcs[0].groupSorter) {
		return p5KeepReal
	}
	return 0
}

// groupIntCols is the [cols..] block's columns of a subquery that are not
// REAL: one can hold a MEM_IntReal, which only a record makes an integer.
func groupIntCols(srcs []joinSource, nCols int) []int {
	var ints []int
	for i := range srcs {
		if srcs[i].derived == nil && srcs[i].cteItem == nil {
			continue
		}
		for j, col := range srcs[i].tbl.cols {
			if k := srcs[i].scope.offset + j; k < nCols && !col.readsIntRealAsReal(true) {
				ints = append(ints, k)
			}
		}
	}
	return ints
}

// groupRealCols is the [cols..] block's columns of REAL affinity that can hold
// a MEM_IntReal, as newAggDrainRow lays the block out, or nil for none.
func groupRealCols(srcs []joinSource, scopes []tableScope, nCols int) []int {
	var real []int
	k := 0
	for i := range srcs {
		for _, sc := range sourceScopes(srcs[i]) {
			if k >= len(scopes) {
				return nil
			}
			off := srcs[i].scope.offset + sc.colBase
			for j, col := range sc.cols {
				if off+j < nCols && col.readsIntRealAsReal(sc.noRowid) {
					real = append(real, off+j)
				}
			}
			k++
		}
	}
	return real
}
