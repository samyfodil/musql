// This file compiles the ORDER BY half of a single-table scan
// (compileSelectScan, vdbe_scan.go, dispatches here whenever stmt.OrderBy is
// non-empty) into a two-phase VDBE program built on the sorter opcodes
// (vdbe_op.go/vdbe_sorter.go): SQLite's own canonical ORDER BY shape
// (src/vdbe.c) --
//
//	scan phase:  OpenRead; SorterOpen; Rewind->end; loop: WHERE check,
//	             compute output columns, compute ORDER BY key columns
//	             (reusing an already-computed output column for an
//	             ordinal/alias-resolved term -- see resolveOrderKeys),
//	             MakeRecord(key..,output..), SorterInsert; Next->loop;
//	             end: Close. A LIMIT on rows C defers computes the key
//	             first and the output columns only past the limit test
//	             (see deferLoad).
//	drain phase: SorterSort->end2; loop2: OFFSET/LIMIT checks, SorterData,
//	             RecordColumn per output column, ResultRow; SorterNext->
//	             loop2; end2: Halt.
//
// LIMIT/OFFSET are counted in the DRAIN phase ONLY -- never the scan -- since
// which rows survive LIMIT/OFFSET isn't knowable until every matching row has
// been seen, keyed, and sorted. That is a real semantic requirement here, not
// merely compileScanPlain's "evaluate then skip" optimization for a
// LIMIT-truncated unordered scan.
package engine

import (
	"slices"
	"strconv"
)

// orderKeySrc is one resolved ORDER BY term, decided ONCE, at compile time,
// rather than per row:
//
//   - outColIdx >= 0: an ordinal ("ORDER BY 2") or output-alias ("ORDER BY
//     b" where b names a select-list alias) reference -- the codegen loop
//     below reuses outCols[outColIdx]'s ALREADY-COMPUTED register rather
//     than re-evaluating the expression. That matters observably for a
//     non-deterministic or side-effecting output expression: it must be
//     evaluated exactly once per row, and the ORDER BY key must see that
//     SAME value.
//   - outColIdx == -1: a general expression (expr), which may reference the
//     table's own columns even when they aren't in the select list, and is
//     compiled fresh.
type orderKeySrc struct {
	outColIdx int
	expr      Expr
	desc      bool
	nulls     NullsOrder
}

// resolveOrderKeys statically resolves stmt.OrderBy against outCols: a bare
// (optionally signed) integer literal is a 1-based ordinal into outCols --
// out of range is a real ("ORDER BY term out of range") error, not merely
// "unsupported" (verified against C SQLite, tkt2822.test); a bare unqualified
// identifier matching an output column's name/alias resolves AS THAT OUTPUT
// COLUMN, taking precedence over resolving it as an ordinary expression
// against the table (so "SELECT a AS b FROM t ORDER BY b" sorts by a's
// values even if t also has an unrelated real column literally named "b");
// anything else is a general expression, checked with checkExprSupported
// up front (wrapped as errVDBEUnsupported, matching every other pre-flight
// check in vdbe_scan.go) -- actual compilation, which may still reference the
// table's own columns via compileColumn against the scan's scope, happens
// later, in compileScanSorted's codegen loop.
func resolveOrderKeys(stmt *SelectStmt, outCols []outputColumn) ([]orderKeySrc, error) {
	keys := make([]orderKeySrc, len(stmt.OrderBy))
	for i, ot := range stmt.OrderBy {
		// stripOrderCollate (query.go) lets an attached "COLLATE name" (or a
		// stack of them) pass through the ordinal/alias special-form checks
		// below unchanged -- verified directly against C SQLite that
		// "ORDER BY 1 COLLATE NOCASE"/"ORDER BY b COLLATE NOCASE" (b an
		// output alias) still resolve to that output column, with the
		// COLLATE governing its sort collation, exactly like sql_group.go's
		// GROUP BY-mode ORDER BY and sql_compound.go's compound ORDER BY
		// already do for the identical special forms. Without this, an
		// ordinal/alias term wrapped in COLLATE fell through to the general-
		// expression branch below instead, compiling as a CONSTANT (the
		// literal ordinal, or an unresolved bare name) rather than a
		// reference to the target output column -- silently sorting wrong
		// (effectively a no-op key) once compileExpr could compile a
		// CollateExpr at all. The collation itself is still recovered from
		// the ORIGINAL (unstripped) ot.Expr, by compileScanSorted's own
		// exprCollation call just after this function returns -- unaffected
		// by stripping here.
		stripped := stripOrderCollate(ot.Expr)
		if n, ok := orderByOrdinal(stripped); ok {
			if n < 1 || int(n) > len(outCols) {
				return nil, semanticf("%s ORDER BY term out of range - should be between 1 and %d",
					sqliteOrdinalWord(i+1), len(outCols))
			}
			keys[i] = orderKeySrc{outColIdx: int(n - 1), desc: ot.Desc, nulls: ot.Nulls}
			continue
		}
		if colRef, ok := stripped.(ColumnExpr); ok && colRef.Qualifier == "" {
			if idx := findOutputColByName(outCols, colRef.Name); idx >= 0 {
				keys[i] = orderKeySrc{outColIdx: idx, desc: ot.Desc, nulls: ot.Nulls}
				continue
			}
		}
		// This is the non-aggregate scan: an aggregate call in its ORDER BY is
		// coded by expr.c:5340 as "misuse of aggregate: f()".
		var misuse error
		walkExprShallow(ot.Expr, func(fc FuncExpr) bool {
			if isAggregateCall(fc) {
				misuse = misuseOfFuncErrAt(fc.callName(), false, true)
			}
			return misuse == nil
		})
		if misuse != nil {
			return nil, misuse
		}
		if err := checkExprSupported(ot.Expr); err != nil {
			return nil, declineOrSemantic(err)
		}
		keys[i] = orderKeySrc{outColIdx: -1, expr: ot.Expr, desc: ot.Desc, nulls: ot.Nulls}
	}
	return keys, nil
}

// compileScanSorted compiles the ORDER BY shape described in this file's
// package-level doc comment. c already has every source's cursor/scope
// installed (compileSelectScan); srcs/outCols are the shared setup it already
// computed; orderKeys is resolveOrderKeys' output. The scan phase's nested-
// loop skeleton (OpenRead/Rewind/Next/Close for every source, ON/LEFT/
// NullRow handling) is emitJoinLoops' (vdbe_join_codegen.go) concern -- this
// function supplies its innermost body (WHERE, output columns, ORDER BY key
// columns, MakeRecord, SorterInsert), now simply nested N levels deep instead
// of one; the drain phase below is unaffected by joins (it only ever touches
// the sorter, never a table cursor).
//
// DISTINCT dedups on the select-list OUTPUT columns only (never the ORDER BY
// key -- an ORDER BY term may reference an expression outside the select
// list, e.g. "SELECT DISTINCT a FROM t ORDER BY b"), and -- critically --
// which row's key SURVIVES for a group of output-duplicates is the FIRST one
// scanned (the first row's output and keys are kept together, then the kept
// keys sorted). This function reproduces that by evaluating the output AND the
// order-by key columns for every WHERE-matching row UNCONDITIONALLY (so any
// evaluation error surfaces identically regardless of eventual duplicate
// status), then gating only the MakeRecord[key..,output..]+SorterInsert step
// on distinctness: a duplicate's already-computed (and now discarded) key
// never reaches the sorter, so the first occurrence's key is the one that
// gets sorted.
func compileScanSorted(c *compiler, stmt *SelectStmt, srcs []joinSource, outCols []outputColumn, orderKeys []orderKeySrc) (*Program, error) {
	// The planned scan already walks the rows in this order, and the plain
	// scan walks it as planned: C codes no sorter, and its LIMIT stops the
	// scan.
	if len(srcs) == 1 && srcs[0].orderSat && (c.planNRowOK || srcs[0].vtabItem != nil) {
		return compileScanPlain(c, stmt, srcs, outCols)
	}
	// Same bump/restore as compileScanPlain's identical guard, for the same
	// reason: every compileExpr call in this function (WHERE, the select
	// list, the ORDER BY keys) happens during the SCAN phase, which is inside
	// this query's own WHERE loop body -- the drain phase past the sort only
	// replays already-computed sorter records (this file's own doc comment:
	// "unaffected by joins... only ever touches the sorter"), so it compiles
	// no further expressions and needs no separate treatment. See
	// compiler.nQueryLoop/nQueryLoopKnown/planNRow.
	savedNQueryLoop, savedNQueryLoopKnown := c.nQueryLoop, c.nQueryLoopKnown
	if c.planNRowOK {
		c.nQueryLoop += c.planNRow
	} else {
		c.nQueryLoopKnown = false
	}
	defer func() { c.nQueryLoop, c.nQueryLoopKnown = savedNQueryLoop, savedNQueryLoopKnown }()

	// The select list and ORDER BY keys are evaluated during the scan, with
	// cursors positioned at the current row (the output phase past the sort only
	// reads materialized records), so a correlated subquery beneath this body
	// may read these cursors as its live outer source -- see compiler.rowLive.
	c.rowLive = true
	// A DISTINCT whose rows cannot repeat tests nothing, as in C.
	distinct := stmt.Distinct && !srcs[0].distinctUnique
	sorterNum := c.allocSorter()
	// C codes no sorter: a rowid scan walked backward, a join whose path
	// delivers the ORDER BY, or a DISTINCT it rewrote into a GROUP BY whose
	// groups arrive in it.
	revSat := len(srcs) == 1 && srcs[0].revSat || len(srcs) > 1 && srcs[0].pathOrderSat ||
		distinct && srcs[0].groupOrderSat
	defers := c.pager != nil && c.pager.sortDefers == stmt
	// A backward rowid walk sorts nothing in C, whatever the rows' destination:
	// it computes a row's result columns only once the row is past the OFFSET
	// (codeOffset precedes them when there is no sorter) and the LIMIT has not
	// stopped the walk, and it never computes an ORDER BY term after the
	// rowid. Here the rowid alone is sorted, and the drain reads each row it
	// lets out again, through a cursor of its own (reload). Only a program run
	// whole before anything else reads its rows: not a FROM item's, which may
	// be a co-routine, nor a trigger's.
	reload := -1
	if !stmt.Distinct && (stmt.Limit != nil || stmt.LimitParam != nil) && c.trig == nil && c.pager != nil &&
		c.pager.fromBodyDepth == 0 && reloadsSortedRows(srcs, outCols, orderKeys) {
		reload = c.allocCursor()
		orderKeys = orderKeys[:1]
	}

	// The seeks a constant key allows, as compileScanPlain plans them: they
	// only narrow the rows the loops read, and the sort below orders them.
	planConstantKeySeeks(c, srcs, stmt.Where, true, true)
	planBillLimit(c, srcs, stmt)

	initAddr := c.emit(Instruction{Op: OpInit})
	c.patch(initAddr, 1)

	// Predicate pushdown: see compileScanPlain (vdbe_scan.go). buckets are
	// pruned at their join level; this body tests only the deferred residue.
	plan := buildJoinPlan(c, srcs, stmt.Where)
	if len(plan.buckets) == 1 {
		plan.buckets[0] = consumedFirst(c, srcs, plan.buckets[0])
	}
	// Index-driven inner-side seeks (see annotateJoinSeeks, vdbe_join_seek.go).
	// Safe here for the same reason as the plain scan -- and the final ORDER BY
	// sort re-imposes output order regardless -- so it only prunes the inner scan.
	annotateJoinSeeks(c, srcs, plan)
	deferredWhere := andConjuncts(plan.deferred)

	desc := make([]bool, len(orderKeys))
	nulls := make([]NullsOrder, len(orderKeys))
	coll := make([]string, len(orderKeys))
	for i, ok := range orderKeys {
		desc[i] = ok.desc
		nulls[i] = ok.nulls
		// Mirrors orderTermEffectiveCollation (query.go): an explicit COLLATE
		// on the ORIGINAL ORDER BY term always wins (though in practice one
		// never reaches here -- an explicit CollateExpr anywhere in a term's
		// own AST fails to compile at all, see compCollation's doc comment);
		// otherwise a bare column's own DECLARED collation, resolved through
		// the SAME ordinal/output-alias shortcut resolveOrderKeys itself
		// already applied to ok (outColIdx>=0 reuses that output column's own
		// expression, so the collation comes from the alias TARGET), else
		// BINARY.
		var target Expr
		if ok.outColIdx >= 0 {
			target = outCols[ok.outColIdx].expr
		} else {
			target = ok.expr
		}
		if n, exOk := exprCollation(stmt.OrderBy[i].Expr); exOk {
			coll[i] = n
		} else if n, declOk := topExprCollation(c.affCtx(), target); declOk {
			coll[i] = n
		} else {
			coll[i] = "BINARY"
		}
	}
	// Bounded top-N: when LIMIT is a literal, the drain below consumes only the
	// first OFFSET+LIMIT sorted rows, so the sorter need keep only that many (a
	// max-heap in insert) instead of every scanned row -- a large win for
	// ORDER BY ... LIMIT n over a big table. Left 0 (unbounded, full sort) when
	// there is no literal LIMIT, or the bound would overflow / isn't smaller than
	// a plausible row count. DISTINCT is fine: duplicates are dropped before
	// OpSorterInsert (below), so the sorter only ever sees rows that count toward
	// the bound. A clause that remains non-literal (stmt.LimitParam or
	// stmt.OffsetParam, already resolved to a literal by the caller when
	// possible) bounds the sorter at run time instead (see counters below).
	bound := 0
	if stmt.Limit != nil && *stmt.Limit > 0 && stmt.OffsetParam == nil {
		// stmt.OffsetParam != nil is the case that must not be bounded here
		// even though the LIMIT is a literal: the drain consumes OFFSET+LIMIT
		// rows and the OFFSET is not known until the program runs, so sizing
		// the sorter from the LIMIT alone throws away the rows the offset was
		// going to skip past. Measured against 3.53.3 with a trigger body
		// "INSERT INTO dst SELECT b FROM u ORDER BY b LIMIT 2 OFFSET new.c" over
		// u = 1,2,3,4 and new.c = 1: the oracle writes 2,3 and a sorter bounded
		// at 2 kept only 1,2 and wrote 2.
		off := int64(0)
		if stmt.Offset != nil && *stmt.Offset > 0 {
			off = *stmt.Offset
		}
		if sum := off + *stmt.Limit; sum > 0 && sum <= int64(^uint(0)>>1) {
			bound = int(sum)
		}
	}
	// LIMIT/OFFSET counters, coded in the drain below unless a clause only the
	// run knows (LimitParam, OffsetParam) bounds the sorter: then they are
	// coded here, ahead of the scan, where computeLimitRegisters codes them,
	// and OpSorterOpen takes OP_OffsetLimit's sum of them.
	var offsetReg, limitReg, oneReg int
	haveOffset, haveLimit := false, false
	limitZeroJump := -1
	vtabOffsetReg := -1
	// An UNRESOLVED clause (LimitParam/OffsetParam) is CODED into the same
	// counter register a literal would have gone into -- computeLimitRegisters'
	// only treatment of a non-integer-literal clause (select.c:2547-2558), and
	// what this engine already does on the unsorted path (compileScanPlain).
	// LIMIT is coded before OFFSET, matching C's order, so two expressions
	// evaluate in the order 3.53.3 evaluates them, and OpLimitCounter applies
	// OP_MustBeInt to each. A LIMIT of 0 leaves before the OFFSET is coded
	// (select.c:2551).
	//
	// "LIMIT ?" is the reason this arm is here at all: execSelect deliberately
	// does NOT fold a clause holding a bound parameter, because the plan cache is
	// keyed on SQL TEXT and a folded value would make the second execution of a
	// prepared statement reuse the first one's limit (see query.go's own comment
	// for the measured wrong answer). A paginating application's statement is
	// ORDER BY ... LIMIT ? OFFSET ?, so it lands here rather than on the plain
	// scan.
	counters := func(early bool) error {
		if stmt.LimitParam != nil {
			r, lerr := c.emitLimitOffsetReg(stmt.LimitParam, false)
			if lerr != nil {
				return lerr
			}
			haveLimit, limitReg = true, r
		} else if early && stmt.Limit != nil && *stmt.Limit >= 0 {
			haveLimit = true
			limitReg = c.alloc()
			c.emit(literalIntInstr(*stmt.Limit, limitReg))
		}
		if early && haveLimit {
			limitZeroJump = c.emit(Instruction{Op: OpIfNot, P1: limitReg})
		}
		if stmt.OffsetParam != nil {
			r, oerr := c.emitLimitOffsetReg(stmt.OffsetParam, true)
			if oerr != nil {
				return oerr
			}
			haveOffset, offsetReg = true, r
		}
		if !haveOffset && vtabOffsetReg >= 0 {
			haveOffset, offsetReg = true, vtabOffsetReg
		}
		if !haveOffset && stmt.Offset != nil {
			off := *stmt.Offset
			if off > 0 {
				haveOffset = true
				offsetReg = c.alloc()
				c.emit(literalIntInstr(off, offsetReg))
			}
		}
		if !haveLimit && stmt.Limit != nil && *stmt.Limit >= 0 {
			haveLimit = true
			limitReg = c.alloc()
			c.emit(literalIntInstr(*stmt.Limit, limitReg))
		}
		if haveOffset || haveLimit {
			oneReg = c.alloc()
			c.emit(literalIntInstr(1, oneReg))
		}
		return nil
	}
	early := stmt.LimitParam != nil || stmt.OffsetParam != nil
	if early {
		if err := counters(true); err != nil {
			return nil, err
		}
	}
	ki := &sorterKeyInfo{nKey: len(orderKeys), desc: desc, nulls: nulls, coll: coll, results: true}
	// The terms the loop delivers through a pinned term that converts the
	// column (wherePathPinConverts), which C does not sort on.
	var pinned uint64
	if !revSat && !(distinct && srcs[0].distinctGroupSorter) {
		ki.explain = "ORDER BY"
		n := 0
		for _, s := range srcs {
			n = max(n, s.nOBSat)
		}
		if n > 0 && n < len(orderKeys) {
			ki.nOBSat = n
			ki.explain = "LAST TERM OF ORDER BY"
			if len(orderKeys)-n > 1 {
				ki.explain = "LAST " + strconv.Itoa(len(orderKeys)-n) + " TERMS OF ORDER BY"
			}
			ki.cut = srcs[0].pinConvOB&(1<<n-1) != 0
		}
	} else if reload < 0 {
		pinned = srcs[0].pinConvOB
	}
	if ki.cut {
		// Each run is sorted whole and the drain counts the LIMIT.
		bound = 0
	}
	ki.bound = bound
	bounded := bound > 0 || early && haveLimit && !ki.cut
	open := Instruction{Op: OpSorterOpen, P1: sorterNum, P4: ki}
	if bounded && early && haveLimit {
		open.P2, open.P5 = limitReg, p5RunLimit
		if haveOffset {
			open.P3, open.P5 = offsetReg, p5RunLimit|p5RunOffset
		}
	}
	c.emit(open)

	// Key registers (keyBase..keyBase+len(orderKeys)-1), then the output/
	// payload registers (resultBase..resultBase+len(outCols)-1) reserved
	// IMMEDIATELY afterward -- nothing else is allocated in between -- so
	// the two blocks are contiguous and OpMakeRecord can pack them as one
	// range starting at keyBase: SQLite's own canonical ORDER BY record
	// layout (sort key columns first, then the row's output columns).
	keyBase := c.allocN(len(orderKeys))
	resultBase := c.allocN(len(outCols))
	recReg := c.allocRec()

	// A DISTINCT the loops deliver through a pinned term that converts the
	// column, or the GROUP BY C rewrote it into: C tests each row against the
	// one before (WHERE_DISTINCT_ORDERED, or the GROUP BY's comparison).
	distinctRuns := distinct && (srcs[0].pinDistinct || srcs[0].pinConverts && srcs[0].groupOrderSat)
	var best *distinctBestPlan
	if distinct && !distinctRuns {
		best = srcs[0].distinctBest
	}
	var bestBase int
	if best != nil {
		// Right after the output registers: OpDistinct reads both as one row.
		bestBase = c.allocN(len(best.cols))
	}
	var distinctNum, distinctRecReg, distinctPrev, distinctHaveReg int
	if distinctRuns {
		distinctPrev, distinctHaveReg = c.allocN(len(outCols)), c.alloc()
		c.emit(literalIntInstr(0, distinctHaveReg))
	} else if distinct {
		distinctNum = c.allocDistinct()
		distinctRecReg = c.allocRec()
		// A DISTINCT C rewrote into a GROUP BY dedups in its GROUP BY sorter,
		// which C names for the DISTINCT, or in the loop that delivers it.
		// One C finds redundant, or whose loop delivers it ordered, has none.
		var tempBTree uint16
		if !srcs[0].groupOrderSat && !srcs[0].distinctSat {
			tempBTree = p5TempBTree
		}
		c.emit(Instruction{Op: OpDistinctOpen, P1: distinctNum, P4: distinctCollations(c, outCols), P5: tempBTree})
	}

	// C's deferred row load (selectInnerLoop, SortCtx.pDeferredRowLoad): a
	// SELECT whose rows are the statement's output, with a LIMIT and no
	// DISTINCT, codes the sort key first and the result columns only in
	// makeSorterRecord, past the limit test, so a row that cannot enter the
	// top N never evaluates them. A result column that is an ORDER BY term
	// past the nOBSat prefix is not coded at all (SQLITE_ECEL_OMITREF): it is
	// that term's key value, the last such term's.
	//
	// Any DISTINCT counts, even one whose rows cannot repeat: C tests
	// eTnctType, which is then WHERE_DISTINCT_UNIQUE, not NOOP. The rows are
	// the statement's own, or go where C defers them too (deferDest); a
	// scalar subquery's (SRT_Mem, coded into a register named up front) and a
	// materialized FROM item's (SRT_EphemTab) load eagerly.
	deferLoad := (stmt.rowsOut || stmt.deferDest) && !stmt.Distinct && (stmt.Limit != nil || stmt.LimitParam != nil)
	loadRow := func() error {
		for i, oc := range outCols {
			ref := -1
			if deferLoad {
				for k := ki.nOBSat; k < len(orderKeys); k++ {
					if orderKeys[k].outColIdx == i && pinned&(1<<k) == 0 {
						ref = k
					}
				}
			}
			if ref >= 0 {
				c.emit(Instruction{Op: OpSCopy, P1: keyBase + ref, P2: resultBase + i})
				continue
			}
			reg, cerr := c.compileExpr(oc.expr)
			if cerr != nil {
				return cerr
			}
			c.emit(Instruction{Op: OpSCopy, P1: reg, P2: resultBase + i})
		}
		return nil
	}

	var doneJumps []int
	body := func() error {
		// WHERE: a false/NULL result skips this combination entirely,
		// exactly like compileScanPlain -- jumping straight past the rest of
		// this body (patched in once that address is known), before either
		// the output columns or the ORDER BY keys are computed.
		var whereJumps []int
		if deferredWhere != nil {
			// See compileScanPlain's identical guard (vdbe_scan.go) and
			// compiler.inWhereConjunct's doc comment: deferredWhere is real
			// top-level WHERE AND-conjuncts, so tag-20220128a's WHERE-position
			// rule applies here too.
			var werr error
			whereJumps, werr = c.whereFalseJumps(deferredWhere)
			if werr != nil {
				return werr
			}
		}

		if deferLoad || reload >= 0 {
			// The key alone, each term coded from its own expression, as
			// pushOntoSorter codes pOrderBy with regOrigData 0.
			for i, ok := range orderKeys {
				e := ok.expr
				if ok.outColIdx >= 0 {
					e = outCols[ok.outColIdx].expr
				}
				reg, cerr := c.compileExpr(e)
				if cerr != nil {
					return cerr
				}
				c.emit(Instruction{Op: OpSCopy, P1: reg, P2: keyBase + i})
			}
		} else {
			// Output columns FIRST -- every ordinal/alias-resolved key below
			// reuses the value just computed here (see orderKeySrc's doc
			// comment) instead of re-evaluating the expression.
			if err := loadRow(); err != nil {
				return err
			}
			for i, ok := range orderKeys {
				if ok.outColIdx >= 0 {
					c.emit(Instruction{Op: OpSCopy, P1: resultBase + ok.outColIdx, P2: keyBase + i})
					continue
				}
				reg, cerr := c.compileExpr(ok.expr)
				if cerr != nil {
					return cerr
				}
				c.emit(Instruction{Op: OpSCopy, P1: reg, P2: keyBase + i})
			}
		}
		for i := range orderKeys {
			if pinned&(1<<i) != 0 {
				c.emit(Instruction{Op: OpNull, P2: keyBase + i})
			}
		}

		// DISTINCT: test the just-computed output columns against every row
		// already inserted; a duplicate skips straight to bodyEnd (see this
		// function's doc comment) -- its key, computed above, is simply
		// discarded, never reaching the sorter.
		// The row a distinctBestPlan remembers is what the drain returns, so
		// it holds what the sorter's record would.
		var keep uint16
		recorded := func() {
			if revSat || defers {
				keep = p5KeepReal
			} else if c.pager != nil && slices.ContainsFunc(srcs, func(s joinSource) bool { return s.cFlattened && !(s.cFlatPlain && s.cPlanDecided) }) && c.pager.mayHoldIntReal() {
				// Whether C sorts is its plan of the FROM clause it flattened
				// the subquery into.
				for i := range len(orderKeys) + len(outCols) {
					c.emit(Instruction{Op: OpIntRealInt, P1: keyBase + i, P2: 3})
				}
			}
		}
		distinctJump := -1
		if best != nil {
			recorded()
			best.keepReal = keep != 0
			for i, col := range best.cols {
				// Only compared, so read as stored.
				if cur := srcs[best.src[i]].scope.cursor; col == xnExpr {
					// An index's expression names its own table's columns bare.
					saved := c.scopes
					c.scopes = []compileScope{srcs[best.src[i]].scope}
					reg, cerr := c.compileExpr(best.exprs[i])
					c.scopes = saved
					if cerr != nil {
						return cerr
					}
					c.emit(Instruction{Op: OpSCopy, P1: reg, P2: bestBase + i})
				} else if col == xnRowid {
					c.emit(Instruction{Op: OpRowid, P1: cur, P2: bestBase + i})
				} else {
					c.emit(Instruction{Op: OpColumn, P1: cur, P2: col, P3: bestBase + i})
				}
			}
			distinctJump = c.emit(Instruction{Op: OpDistinct, P1: distinctNum, P3: resultBase, P4: best, P5: uint16(len(outCols))})
		} else if distinctRuns {
			distinctJump = emitDistinctRun(c, outCols, resultBase, distinctPrev, distinctHaveReg)
		} else if distinct {
			c.emit(Instruction{Op: OpMakeRecord, P1: resultBase, P2: len(outCols), P3: distinctRecReg})
			distinctJump = c.emit(Instruction{Op: OpDistinct, P1: distinctNum, P3: distinctRecReg})
		}

		// Bounded top-N only: a row whose key cannot make the cut is rejected
		// HERE, before its record is built, exactly as pushOntoSorter tests the
		// LIMIT counter and the largest held key before reaching
		// makeSorterRecord (select.c:832-859). The record is the expensive half
		// -- OpMakeRecord deep-copies every key and payload value into the
		// record arena -- and for "SELECT id, v FROM t ORDER BY v DESC LIMIT 20"
		// over 100k rows it was ~99% of the query's allocated bytes, spent
		// building 100,000 records to keep 20. Measured engine-direct
		// (BenchmarkOrderByLimit20): 16.39 MB/op and 1,346 allocs/op became
		// 0.46 MB/op and 172. Placed AFTER the DISTINCT probe, never before: OpDistinct
		// REMEMBERS the row it just tested, so skipping it for a losing row
		// would let a later duplicate -- with a different ORDER BY key, since a
		// key may reference a non-output column -- reach the sorter in its place.
		// A deferred row is loaded where makeSorterRecord runs: ahead of the
		// nOBSat batch test when there is one, else past the limit test.
		if deferLoad && ki.nOBSat > 0 {
			if err := loadRow(); err != nil {
				return err
			}
		}
		if bounded && ki.nOBSat > 0 {
			doneJumps = append(doneJumps, c.emit(Instruction{Op: OpSorterDone, P1: sorterNum, P3: keyBase}))
		}
		sorterCheckJump := -1
		if bounded {
			sorterCheckJump = c.emit(Instruction{Op: OpSorterCheck, P1: sorterNum, P3: keyBase})
		}
		if deferLoad && ki.nOBSat == 0 && reload < 0 {
			if err := loadRow(); err != nil {
				return err
			}
		}
		if best == nil {
			recorded()
		}
		if best != nil {
			// The payload is the row OpDistinct just remembered, which a
			// later duplicate may replace.
			c.emit(Instruction{Op: OpMakeRecord, P1: keyBase, P2: len(orderKeys), P3: recReg, P5: keep})
			c.emit(Instruction{Op: OpSorterInsert, P1: sorterNum, P2: recReg, P3: distinctNum + 1, P5: uint16(len(outCols))})
		} else {
			n := len(orderKeys) + len(outCols)
			if reload >= 0 {
				// The payload is the rowid, the first key.
				c.emit(Instruction{Op: OpSCopy, P1: keyBase, P2: resultBase})
				n = len(orderKeys) + 1
			}
			c.emit(Instruction{Op: OpMakeRecord, P1: keyBase, P2: n, P3: recReg, P5: keep})
			c.emit(Instruction{Op: OpSorterInsert, P1: sorterNum, P2: recReg})
		}

		bodyEnd := c.here()
		nextRow := c.emitFirstMatchLeave()
		for _, j := range whereJumps {
			c.patch(j, nextRow)
		}
		if distinctJump >= 0 {
			c.patch(distinctJump, bodyEnd)
		}
		if sorterCheckJump >= 0 {
			c.patch(sorterCheckJump, bodyEnd)
		}
		return nil
	}
	firstMatchExprs := make([]Expr, 0, len(outCols)+len(orderKeys))
	for _, oc := range outCols {
		firstMatchExprs = append(firstMatchExprs, oc.expr)
	}
	for _, ok := range orderKeys {
		if ok.outColIdx < 0 {
			firstMatchExprs = append(firstMatchExprs, ok.expr)
		}
	}
	c.firstMatch = c.distinctFirstMatch(stmt, srcs, plan, deferredWhere, firstMatchExprs)
	defer func() { c.firstMatch = nil }()

	// A virtual table offered the OFFSET zeroes its counter once filtered,
	// so that counter is set before the loop, where computeLimitRegisters
	// sets it.
	if stmt.LimitParam == nil && stmt.OffsetParam == nil && stmt.Offset != nil && *stmt.Offset > 0 && oneVtabSource(srcs) {
		vtabOffsetReg = c.alloc()
		c.emit(literalIntInstr(*stmt.Offset, vtabOffsetReg))
		srcs[0].vtabOffset = &vtabOffsetPush{n: *stmt.Offset, reg: vtabOffsetReg}
	}
	if err := emitJoinLoops(c, srcs, plan, body); err != nil {
		return nil, err
	}
	for _, j := range doneJumps {
		c.patch(j, c.here())
	}

	// Drain phase. LIMIT/OFFSET counters not coded ahead of the scan are
	// established here, and all are counted against the SORTED output, never
	// the scan above (see this file's package-level doc comment).
	if !early {
		if err := counters(false); err != nil {
			return nil, err
		}
	}

	drainRecReg := c.allocRec()
	outBase := c.allocN(len(outCols))
	if reload >= 0 {
		s := srcs[0]
		c.emit(Instruction{Op: OpOpenRead, P1: reload, P2: int(s.tbl.root), P3: s.dbIdx, P4: s.tbl, P5: p5Reload})
		c.emit(Instruction{Op: OpRowidReadBound, P1: reload, P3: 1, P4: []int{}})
	}

	sortJump := c.emit(Instruction{Op: OpSorterSort, P1: sorterNum})
	drainLoop := c.here()

	// OFFSET: skip this (sorted) row while offsetReg is still positive --
	// decrement and jump straight to OpSorterNext, the same shape as
	// compileScanPlain's OFFSET skip, just over the drained (sorted) order
	// instead of raw scan order.
	offGotoNext := -1
	if haveOffset {
		offHas := c.emit(Instruction{Op: OpIf, P1: offsetReg}) // offsetReg != 0 -> skip block
		offPast := c.emit(Instruction{Op: OpGoto})             // offsetReg == 0 -> past the skip, to LIMIT/output
		c.patch(offHas, c.here())
		c.emit(Instruction{Op: OpSubtract, P1: oneReg, P2: offsetReg, P3: offsetReg})
		offGotoNext = c.emit(Instruction{Op: OpGoto}) // -> OpSorterNext, patched below
		c.patch(offPast, c.here())
	}

	// LIMIT: once limitReg has reached 0, every remaining (sorted) row is
	// beyond the requested count -- stop draining immediately by jumping to
	// `drainEnd`, patched in once known.
	limExhausted := -1
	if haveLimit {
		limHas := c.emit(Instruction{Op: OpIf, P1: limitReg}) // limitReg != 0 -> continue to output
		limExhausted = c.emit(Instruction{Op: OpGoto})        // limitReg == 0 -> drainEnd, patched below
		c.patch(limHas, c.here())
	}

	c.emit(Instruction{Op: OpSorterData, P1: sorterNum, P2: drainRecReg})
	if reload >= 0 {
		if err := reloadSortedRow(c, srcs[0], reload, drainRecReg, outCols, outBase); err != nil {
			return nil, err
		}
	} else {
		groupRead := distinct && srcs[0].distinctGroupSorter
		var fromRec any = &recResult{rec: drainRecReg}
		for i := range outCols {
			c.emit(Instruction{Op: OpRecordColumn, P1: drainRecReg, P2: i, P3: outBase + i})
			if groupRead && readsRealFromGroupSorter(srcs, outCols[i].expr) {
				c.emit(Instruction{Op: OpRealAffinity, P1: outBase + i})
				fromRec = nil
			}
		}
		c.emit(Instruction{Op: OpResultRow, P1: outBase, P2: len(outCols), P4: fromRec})
	}
	if haveLimit {
		c.emit(Instruction{Op: OpSubtract, P1: oneReg, P2: limitReg, P3: limitReg})
	}

	sorterNextAddr := c.emit(Instruction{Op: OpSorterNext, P1: sorterNum, P2: drainLoop})
	if offGotoNext >= 0 {
		c.patch(offGotoNext, sorterNextAddr)
	}

	drainEnd := c.here()
	c.patch(sortJump, drainEnd)
	if limitZeroJump >= 0 {
		c.patch(limitZeroJump, drainEnd)
	}
	if limExhausted >= 0 {
		c.patch(limExhausted, drainEnd)
	}
	c.emit(Instruction{Op: OpHalt})

	cols := make([]string, len(outCols))
	for i, oc := range outCols {
		cols[i] = oc.name
	}
	return &Program{
		Insns:      c.insns,
		NReg:       c.nReg,
		NCursors:   c.nCursor,
		NRecRegs:   c.nRec,
		NSorters:   c.nSorter,
		NSubCache:  c.nSub,
		NDistinct:  c.nDistinct,
		NResultCol: len(outCols),
		ColNames:   cols,
		Correlated: c.correlated,
		// A backward rowid walk sorts nothing in C, so nothing is owed.
		sortDeferred: defers && !revSat,
		sortRecorded: !defers && !revSat,
	}, nil
}

// reloadsSortedRows reports a sort C codes no sorter for, a rowid walked
// backward, whose rows the drain can read again by their rowid: a rowid
// table read alone and ordered by its rowid first, with a result column that
// is not a stored column's value, which a row C never lets out could raise
// in computing.
func reloadsSortedRows(srcs []joinSource, outCols []outputColumn, orderKeys []orderKeySrc) bool {
	if len(srcs) != 1 || !srcs[0].revSat || len(orderKeys) == 0 || len(outCols) == 0 {
		return false
	}
	s := &srcs[0]
	if s.tbl == nil || s.tbl.withoutRowid || s.derived != nil || s.cteItem != nil || s.vtabItem != nil ||
		s.catalogScope != scopeAny || len(s.memberScopes) > 0 || s.dbIdx != 0 {
		return false
	}
	jts, scopes := joinedTablesFor(srcs), tableScopesOf(srcs)
	if len(scopes) != 1 {
		return false
	}
	e := orderKeys[0].expr
	if orderKeys[0].outColIdx >= 0 {
		e = outCols[orderKeys[0].outColIdx].expr
	}
	if _, col, isCol := wherePlanColumnRef(jts, scopes, e); !isCol || col >= 0 {
		return false
	}
	for _, oc := range outCols {
		if _, col, isCol := wherePlanColumnRef(jts, scopes, oc.expr); !isCol || col >= 0 && s.tbl.cols[col].IsGenerated() {
			return true
		}
	}
	return false
}

// reloadSortedRow emits the drain's read of the row whose rowid is the
// sorted record's payload, through cursor cur over s's table, and its
// result row. The cursor is no FROM item (p5Reload), and its rows were
// counted when the scan read them.
func reloadSortedRow(c *compiler, s joinSource, cur, rec int, outCols []outputColumn, outBase int) error {
	key := c.alloc()
	c.emit(Instruction{Op: OpRecordColumn, P1: rec, P2: 0, P3: key})
	c.emit(Instruction{Op: OpSeekRowidHint, P1: cur, P2: key, P3: 1})
	rewind := c.emit(Instruction{Op: OpRewind, P1: cur})
	top := c.here()
	got := c.alloc()
	c.emit(Instruction{Op: OpRowid, P1: cur, P2: got})
	other := c.emit(Instruction{Op: OpNe, P1: got, P3: key})
	saved := c.scopes
	c.scopes = slices.Clone(saved)
	for i := range c.scopes {
		if c.scopes[i].cursor == s.scope.cursor {
			c.scopes[i].cursor = cur
		}
	}
	for i, oc := range outCols {
		reg, err := c.compileExpr(oc.expr)
		if err != nil {
			c.scopes = saved
			return err
		}
		c.emit(Instruction{Op: OpSCopy, P1: reg, P2: outBase + i})
	}
	c.scopes = saved
	c.emit(Instruction{Op: OpResultRow, P1: outBase, P2: len(outCols)})
	done := c.emit(Instruction{Op: OpGoto})
	next := c.emit(Instruction{Op: OpNext, P1: cur, P2: top})
	c.patch(other, next)
	c.patch(rewind, c.here())
	c.patch(done, c.here())
	return nil
}

// readsRealFromGroupSorter reports a result column that is a REAL column
// able to hold a MEM_IntReal: read back from C's GROUP BY sorter it is a
// REAL (OP_RealAffinity on a TK_AGG_COLUMN), where any other expression is
// what the record holds.
func readsRealFromGroupSorter(srcs []joinSource, e Expr) bool {
	scopes := tableScopesOf(srcs)
	if len(scopes) != len(srcs) {
		return false
	}
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		if srcs[i].tbl == nil {
			return false
		}
		jts[i] = joinedTable{tbl: srcs[i].tbl}
	}
	e, _ = skipCollateOnly(e)
	iTab, iCol, ok := wherePlanColumnRef(jts, scopes, e)
	return ok && iCol >= 0 && iCol < len(srcs[iTab].tbl.cols) && srcs[iTab].tbl.cols[iCol].readsIntRealAsReal(false)
}
