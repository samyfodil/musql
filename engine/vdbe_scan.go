// Compilation of a SELECT with a FROM clause into a cursor-driven Program:
// joins of any kind (N nested cursor loops, emitJoinLoops,
// vdbe_join_codegen.go; NATURAL/USING desugared by desugarJoinItem;
// RIGHT/FULL via OpRightJoinMark and an appended sweep, emitRightOuterSweep),
// derived tables, views, CTEs, DISTINCT, ORDER BY (compileScanSorted,
// vdbe_sort_codegen.go), aggregates and GROUP BY (vdbe_agg_codegen.go) and
// windows (vdbe_window.go). A shape the compiler cannot lower is an error
// (errVDBEUnsupported); there is no fallback.
//
// Without ORDER BY the program is SQLite's full-scan skeleton generalized to N
// loops: OpenRead (every cursor); Rewind->end (per level); WHERE/OFFSET/LIMIT
// checks, select list, ResultRow (innermost); Next->loop (per level); end:
// Close; Halt. LIMIT/OFFSET are counter registers, and the scan stops once
// LIMIT is satisfied, as C does. With ORDER BY that early stop no longer
// holds, so compileScanSorted emits a two-phase skeleton.
package engine

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

// distinctCollations returns the collation DISTINCT dedups each output column
// under, or nil when all are BINARY (OpGroup's P4 convention; keysEqualGrouping
// then uses keysEqual). The rule is topExprCollation's; over a NOCASE column
// holding one/ONE/One/two/TWO:
//
//	SELECT DISTINCT a                 -> 2 rows   (the declared collation)
//	SELECT DISTINCT a COLLATE BINARY  -> 5 rows   (an explicit one overrides)
//	SELECT DISTINCT a||''             -> 5 rows   (an expression loses it)
//	SELECT DISTINCT upper(a)          -> 2 rows   (upper() folds, BINARY dedup)
//
// per column independently. The first row seen is kept (checkAndAdd).
func distinctCollations(c *compiler, outCols []outputColumn) []string {
	colls := make([]string, len(outCols))
	any := false
	for i, oc := range outCols {
		if n, ok := topExprCollation(c.affCtx(), oc.expr); ok && !equalFoldName(n, "BINARY") {
			colls[i] = n
			any = true
		}
	}
	if !any {
		return nil
	}
	return colls
}

// compileSelectScan compiles stmt against p's schema: it resolves every FROM
// item into a joinSource (vdbe_join_codegen.go), builds the compiler with its
// scopes, and dispatches to the GROUP BY, whole-table aggregate, window, plain
// or sorted compiler (GROUP BY wins over plain aggregate mode).
func compileSelectScan(p *ReadOnlyPager, stmt *SelectStmt, outer *compiler) (*Program, error) {
	return compileSelectScanRow(p, stmt, outer, nil)
}

// compileSelectScanRow is compileSelectScan with a live enclosing-row evalCtx
// as a last resort (compiler.rowOuter, as compileSelectNoFromRow has), so an
// unqualified correlated reference resolves: "SELECT a, (SELECT d FROM tb
// WHERE a=c) FROM ta GROUP BY a". C's lookupName walks out through the
// NameContext chain whether or not a qualifier is written.
//
// compileColumn consults rowOuter only after this compile's own scopes
// (derived tables, views, CTEs) fail, so a name the subquery's FROM provides
// binds there first. The value is baked in as a literal, which is sound only
// because such a compile is never cached: pass rowOuter only for a fresh
// per-enclosing-row compile.
func compileSelectScanRow(p *ReadOnlyPager, stmt *SelectStmt, outer *compiler, rowOuter *evalCtx) (*Program, error) {
	// Taken before anything below compiles a statement of its own.
	armOrdered := p != nil && p.armOrdered
	if armOrdered {
		p.armOrdered = false
	}
	// SQLite's count-of-view optimization runs BEFORE anything else looks at
	// the FROM clause (sqlite3Select, select.c:7938), and it is not optional
	// here: it DELETES each compound arm's own select list, which is the only
	// reason "SELECT count(*) FROM (SELECT 1 UNION ALL SELECT sum(DISTINCT
	// c1))" answers in C SQLite rather than raising "misuse of aggregate".
	// See count_of_view.go. It yields a FROM-LESS statement, so the dispatch
	// this function is the entry to no longer applies and the FROM-less
	// compiler takes it -- exactly as compileSubProgram routes one.
	if rw := countOfViewRewrite(p, stmt, outer, rowOuter); rw != stmt {
		return compileSelectNoFromTrig(p, rw, outer, enclosingTriggerCtx(outer), rowOuter, nil)
	}
	stmt = minMaxSubqueryLimit(stmt)
	// Attempt 1 compiles the statement as written. If a subquery inside holds an
	// aggregate C associates with this query (vdbe_agg_hoist.go), that compile
	// records it in the box and fails; attempt 2 compiles the same statement as
	// an aggregate query owning those calls, so "SELECT (SELECT count(a1) FROM
	// t2) FROM t1" is one row. The retry keys off the box rather than an error
	// (errors are rewrapped with %v on the way out), and only after a failed
	// attempt.
	box := &hoistBox{}
	prog, err := compileScanAttempt(p, stmt, outer, rowOuter, box, nil, armOrdered)
	if err != nil && len(box.specs) > 0 {
		prog, err = compileScanAttempt(p, stmt, outer, rowOuter, &hoistBox{}, box.specs, armOrdered)
	}
	if err != nil {
		if nerr := p.resultListNameError(stmt, outer, rowOuter); nerr != nil {
			err = nerr
		}
	}
	if err == nil {
		// The JIT peepholes over the finished program (segment_peephole.go), each
		// leaving it untouched when it does not match. They read different
		// skeletons (one loop with a result register; a sorter filled by one loop
		// and drained by another). The vector kernel goes first since it is
		// fastest for its one shape; the compiled program covers the rest built
		// from comparisons. (segPeepholesOffForTest: a differential test's
		// reference is the plain loop.)
		// A correlated EXISTS or scalar subquery becomes a subroutine first
		// (exists_inline.go, subquery_inline.go), so the count recogniser
		// below can see an EXISTS as a semi-join.
		if !segPeepholesOffForTest {
			existsInlinePeephole(prog)
			subqueryInlinePeephole(prog)
		}
		if !segPeepholesOffForTest && !segUnionCountPeephole(prog) && !segPeephole(prog) && !segVectorPeephole(prog) && !segOrderPeephole(prog) &&
			!segGroupPeephole(prog) && !segDistinctPeephole(prog) && !segJoinPeephole(prog) && !segJoinGroupPeephole(prog) && !segJoinHashPeephole(prog) && !segJoinTopPeephole(prog) {
			if !segProgPeephole(prog) && !segAggFirstPeephole(prog) {
				segSeriesPairPeephole(prog)
			}
		}
		// And the ROW recogniser, which is not one of the alternatives above:
		// those four REPLACE a loop with a guarded fast path that answers the
		// statement, so at most one can apply. This one replaces nothing. It
		// hangs a candidate-set restriction on an OpRewind that stays exactly
		// where it was, driving the loop the compiler already emitted, so it
		// composes with whatever did or did not match (segment_row_filter.go).
		if !segPeepholesOffForTest {
			segRowFilterPeephole(prog)
			hashAggDrainPeephole(prog)
		}
		skipLimitZeroBody(stmt, prog)
	}
	return prog, err
}

// resultListNameError is the error C reports for stmt when its result list
// names a column that does not resolve: resolveSelectStep resolves the result
// list before HAVING, WHERE, GROUP BY and ORDER BY, so that name is the one
// reported, wherever else another one fails. It compiles the result list over
// the same FROM on its own, as a throwaway, and returns its name error, or nil.
// Called only once the statement has failed.
func (p *ReadOnlyPager) resultListNameError(stmt *SelectStmt, outer *compiler, rowOuter *evalCtx) error {
	if p == nil || len(stmt.Compound) > 0 || len(stmt.From) == 0 ||
		(stmt.Where == nil && len(stmt.GroupBy) == 0 && stmt.Having == nil && len(stmt.OrderBy) == 0) {
		return nil
	}
	s := *stmt
	s.Where, s.GroupBy, s.Having, s.OrderBy = nil, nil, nil, nil
	restore := p.nfSnapshotCounts()
	_, err := compileScanAttempt(p, &s, outer, rowOuter, &hoistBox{}, nil, false)
	restore()
	if err == nil || errors.Is(err, errVDBEUnsupported) {
		return nil
	}
	if msg := err.Error(); strings.Contains(msg, "no such column:") || strings.Contains(msg, "ambiguous column name:") {
		return err
	}
	return nil
}

// skipLimitZeroBody makes a select with a literal LIMIT 0 do nothing at run
// time. computeLimitRegisters (select.c:2531) jumps to the end of the select
// before sqlite3WhereBegin, so no WHERE term, aggregate or sorter is ever run:
// an error one of them would raise is not raised. Names are resolved by now,
// so every compile-time error was already reported. A compound select, whose
// program is its arms', is left alone.
func skipLimitZeroBody(stmt *SelectStmt, prog *Program) {
	if stmt.Limit == nil || *stmt.Limit != 0 || prog == nil || prog.Compound != nil || len(prog.Insns) < 2 ||
		prog.Insns[0].Op != OpInit || prog.Insns[len(prog.Insns)-1].Op != OpHalt {
		return
	}
	prog.Insns[0].P2 = len(prog.Insns) - 1
}

// compileScanAttempt is one pass of the above: box collects the aggregates an
// inner compile decides THIS query owns, and hoisted is what a previous pass
// collected (empty on the first). armOrdered is compiler.armOrdered. Everything
// else is compileSelectScanRow's own documented behavior.
func compileScanAttempt(p *ReadOnlyPager, stmt *SelectStmt, outer *compiler, rowOuter *evalCtx, box *hoistBox, hoisted []hoistSpec, armOrdered bool) (prog *Program, err error) {
	// noSolution is where.c's "no query solution" for this statement
	// (selectIndexedByNoSolution below). C raises it from sqlite3WhereBegin,
	// AFTER sqlite3SelectPrep has resolved every name, so any error the rest
	// of this compile finds first is the one C reports -- "SELECT nosuch FROM
	// t INDEXED BY px WHERE a=1" is "no such column: nosuch" there.
	var noSolution error
	defer func() {
		if err == nil && noSolution != nil {
			prog, err = nil, noSolution
		}
	}()
	if len(stmt.Compound) != 0 {
		return nil, fmt.Errorf("%w: compound SELECT", errVDBEUnsupported)
	}
	if len(stmt.From) == 0 {
		return nil, fmt.Errorf("%w: FROM-less SELECT", errVDBEUnsupported)
	}
	// SQLite's query flattener moves a FROM-clause subquery's LIMIT onto the
	// query that reads it (select.c:4695), so the bound lands AFTER the outer
	// ORDER BY rather than before it: "SELECT * FROM (SELECT a FROM t LIMIT 2)
	// ORDER BY 1 DESC" over 1..5 answers 5,4 there and answered 2,1 here. Done
	// FIRST, so every dispatch below plans the already-transferred shape. It is
	// a no-op outside that one rewritable shape -- see flatten_limit_r35c.go.
	stmt = r35cFlattenSubqueryLimit(stmt)
	if len(hoisted) == 0 {
		lifted, lerr := p.windowSubSelectLimit(inlineNamedWindows(stmt))
		if lerr != nil {
			return nil, lerr
		}
		stmt = lifted
		if stmt.winSubLimit != nil {
			// The join the LIMIT came off is flattened as any other, and
			// so is a WITHOUT ROWID table and a "SELECT * FROM" the LIMIT
			// leaves around the subquery under it.
			stmt = p.windowFlattenScan(p.windowFlattenJoin(p.windowPassThrough(stmt)))
		}
	}
	pushed, perr := p.windowWherePushDown(stmt)
	if perr != nil {
		return nil, perr
	}
	stmt = pushed
	// "HAVING clause on a non-aggregate query" -- checked here, before any
	// path that would otherwise IGNORE a GROUP-BY-less HAVING outright (the
	// plain/sorted/window row-mode compilers below never look at it). See
	// requireAggregateForHaving, sql_agg.go.
	if err := requireAggregateForHaving(stmt); err != nil {
		return nil, err
	}
	// maxJoinTables caps the FROM items this compiler accepts. emitJoinLoops does
	// per-conjunct WHERE/ON pushdown (planJoinPushdown: reordering, per-level
	// buckets, deferred residue), so a wide join prunes deeper loops instead of
	// building the cross product. select5.test's 4..64-table joins (chains of
	// column=column links plus one anchoring equality) run in the same time class
	// as before (TestVDBEWideJoinTiming), hence 64. A genuinely unfilterable wide
	// join is slow at any cap. Register allocation and emitJoinLevel are general
	// in N; this is a performance cap. Re-measure against select4/select5 before
	// raising it.
	const maxJoinTables = 64
	if len(stmt.From) > maxJoinTables {
		return nil, fmt.Errorf("%w: join over more than %d tables", errVDBEUnsupported, maxJoinTables)
	}

	c := &compiler{pager: p, outer: outer, rowOuter: rowOuter, hoist: box, hoisted: hoisted,
		trig: enclosingTriggerCtx(outer), armOrdered: armOrdered}
	c.nQueryLoop, c.nQueryLoopKnown = inheritedNQueryLoop(outer)
	defer func() {
		if prog != nil {
			prog.planNRow, prog.planNRowOK = c.planNRow, c.planNRowOK
		}
	}()
	c.fts3Conjuncts, c.fts3Elsewhere = fts3LangidContext(stmt)
	// A recursive CTE consumed only through a LIMIT can stop early. SQLite runs
	// it as a co-routine feeding the outer query (generateWithRecursiveQuery,
	// fromClauseTermCanBeCoroutine, select.c), so "WITH RECURSIVE i(x) AS
	// (VALUES(1) UNION ALL SELECT x+1 FROM i) SELECT x FROM i LIMIT 10" ends
	// when the LIMIT does. This engine materializes the CTE, so the consumer's
	// bound is published on the reference (resolveCTESource ->
	// compileRecursiveCTE) and the queue program stops at that row; rows come
	// in output order and the consumer takes a prefix, so the answer is the
	// same.
	//
	// It is done here, not per statement, because derived tables and
	// scalar/IN/EXISTS subqueries are sub-Programs resolving their FROM through
	// resolveJoinSources.
	//
	// recursiveCTEOuterCap is conservative: anything that could read past the
	// first limit+offset rows (WHERE, ORDER BY, GROUP BY, DISTINCT, a join, a
	// compound, a select-list item that might read the CTE again) leaves the
	// bound unset. Over-capping would be a wrong answer.
	if name, capRows, ok := recursiveCTEOuterCap(stmt); ok {
		c.cteOuterCapName, c.cteOuterCapPlus1 = name, capRows+1
	}
	// withVtabWhere (vtab.go) copies the WHERE's top-level conjuncts onto
	// every FROM item's tvfWhere, for buildVtabConstraints
	// (resolveVtabSource) to push hidden-column equalities, an fts5 MATCH or
	// rtree constraints into the module's BestIndex/Filter. Applied before
	// resolveJoinSources, which may recurse into a group's span
	// (resolveGroupSource) and must find tvfWhere already set; a no-op with
	// no WHERE or no FROM.
	from := withVtabWhere(p, stmt)
	c.flatOuter = stmt
	srcs, serr := resolveJoinSources(p, c, from)
	c.flatOuter = nil
	if serr != nil {
		return nil, serr
	}
	// A module that CONSUMES a WHERE conjunct and guarantees it -- C's
	// aConstraintUsage[].omit -- gets it removed from the residual WHERE here,
	// before anything else reads stmt.Where: the planner, the seek detectors and
	// every dispatch below must all see the same clause. Returns stmt itself
	// (no copy, no work) unless a source actually claims one, which today is
	// only fts3tokenize. See vtab_omit.go for the mechanism and why it fails
	// safe; the item's own tvfWhere is left whole, since the constraint still
	// has to be OFFERED to BestIndex.
	stmt = vtabOmitConjuncts(stmt, srcs)
	// The bounds a generate_series consumes, read as C's reads them, in the
	// WHERE and in the module's own copy alike (vtab_series_bounds.go).
	stmt, err = seriesBoundConjuncts(p, c, stmt, srcs)
	if err != nil {
		return nil, err
	}
	// checkFromSupported (join.go) checks every FROM item's effective join
	// condition, which for USING/NATURAL exists only after
	// resolveJoinSources desugared it.
	if err := checkFromSupported(onsOfSources(srcs)); err != nil {
		return nil, declineOrSemantic(err)
	}
	// Whether the PORTED SQLite query planner may choose this statement's loop
	// order (where_plan.go). Decided once, here, because this is the only
	// place that has the pager, the compiler and the whole statement at the
	// same time; every dispatch below reaches the planner through these same
	// srcs. See markWherePlanEligibility for what it rules out and why.
	markWherePlanEligibility(p, c, srcs, stmt)
	if len(srcs) != 0 && srcs[0].distinctUndecided {
		return nil, fmt.Errorf("%w: DISTINCT keeps a duplicate only C's loop order tells apart", errVDBEUnsupported)
	}
	if len(srcs) != 0 && srcs[0].reverseUndecided {
		return nil, fmt.Errorf("%w: reverse_unordered_selects over a subquery whose coding is not followed", errVDBEUnsupported)
	}
	shareSelfJoinViews(p, c, srcs, stmt)
	if err := markCoroutineReruns(p, c, srcs, stmt); err != nil {
		return nil, err
	}
	if p.ReverseUnorderedSelects() && len(srcs) > 1 && !srcs[0].wherePlanOK && len(stmt.OrderBy) == 0 &&
		len(stmt.GroupBy) == 0 && !stmt.Distinct && !selectHasWindow(stmt) && slices.ContainsFunc(srcs, func(s joinSource) bool { return s.derived != nil || s.cteItem != nil }) {
		// whereReverseScanOrder walks C's loops backwards, and which loops
		// those are is not known here.
		return nil, fmt.Errorf("%w: reverse_unordered_selects over a join whose plan is not followed", errVDBEUnsupported)
	}
	if p.ReverseUnorderedSelects() && len(srcs) > 1 && !srcs[0].wherePlanOK && reverseKeepsFlattened(p, srcs, stmt) {
		// C walks a body it flattens as one of the statement's own loops,
		// forwards under an ORDER BY or GROUP BY; kept apart, the body walks
		// itself backwards.
		return nil, fmt.Errorf("%w: reverse_unordered_selects over a subquery C flattens into a join", errVDBEUnsupported)
	}
	markRecordRows(p, srcs, stmt)
	if len(stmt.GroupBy) == 0 && !stmt.Distinct && len(stmt.OrderBy) == 0 && stmt.Having == nil &&
		!selectIsAggregateQuery(stmt) && !selectHasWindow(stmt) && wherePlanIndexOrderDecided(p, c, srcs, stmt) {
		defer func() {
			if err == nil && prog != nil {
				prog.orderDecided = true
			}
		}()
	}
	if joinArrivesPlanned(p, c, srcs, stmt) {
		defer func() {
			if err == nil && prog != nil {
				prog.joinPlanned = true
			}
		}()
	}
	planExistsJoinTerms(p, c, srcs, stmt)
	markCTECoroutine(stmt, srcs)
	// An INDEXED BY partial index this WHERE does not imply leaves the table
	// no loop, and C refuses the statement (where_plan_indexed_by.go). A
	// decline is returned now; the error waits for the compile to finish.
	if nerr := selectIndexedByNoSolution(p, c, srcs, stmt); errors.Is(nerr, errVDBEUnsupported) {
		return nil, nerr
	} else if nerr != nil {
		noSolution = nerr
	}
	c.scopes = joinScopes(srcs)
	scopes := tableScopesOf(srcs)
	// joinedTablesFor(srcs) hands fts3MatchBindings the .left/.on/.rightOuter
	// facts ftsMatchLeftJoinUnusable needs (where_plan_fts_forced_order.go) --
	// srcs is already fully resolved here (resolveJoinSources, above), the
	// same projection computeExecOrder/planJoinPushdown themselves consume.
	c.fts3MatchGood = fts3MatchBindings(p, stmt, scopes, joinedTablesFor(srcs))
	c.fts5MatchGood = fts5MatchBindings(p, stmt, scopes)
	// fts3ContentUnneeded's OTHER call site (see FromItem.fts3ContentUnneeded,
	// sql_ast.go, and withVtabWhere, vtab.go): one MatchExpr's scope index
	// bound above only ever needs the strict %_content existence check
	// skipped when fts3StmtContentUnneeded proves the WHOLE statement never
	// reads a real column of it -- see that function's own doc comment
	// (fts3_search.go) for the rule and its C citations.
	c.fts3ContentUnneeded = map[int]bool{}
	for idx := range c.fts3MatchGood {
		if idx < 0 || idx >= len(scopes) {
			continue
		}
		t := &scopes[idx]
		name := t.tableName
		if name == "" {
			name = t.name
		}
		c.fts3ContentUnneeded[idx], _ = fts3StmtContentUnneeded(p, stmt, name, t.name)
	}

	// SQLite's result-set-alias rule: a WHERE / ON / GROUP BY / HAVING name that
	// binds to no FROM column may name a select-list alias and is compiled as
	// its expression (sql_alias.go). Done here, once c.scopes exists, so every
	// downstream compiler inherits it. Skipped inside a register-backed row
	// scope, where compileColumn binds a bare name against the registers first.
	//
	// A trigger body is not skipped: lookupName's trigger arm needs an explicit
	// qualifier,
	//
	//	}else if( op!=TK_DELETE && zTab && sqlite3StrICmp("new",zTab) == 0 ){
	//	  pExpr->iTable = 1;
	//	  pTab = pParse->pTriggerTab;
	//	}else if( op!=TK_INSERT && zTab && sqlite3StrICmp("old",zTab)==0 ){
	//	                                              -- resolve.c:539-543
	//
	// (only RETURNING's NC_UBaseReg arm, resolve.c:528-536, admits an
	// unqualified one, and that is register-backed), and resolveTriggerParam
	// likewise requires a qualifier. The body's SELECT reaches the alias branch
	// like any other (NC_UEList, resolve.c:1997; resolve.c:657-698). Skipping it
	// broke e.g. a trigger body's "INSERT ... SELECT b AS z, count(*) FROM t1
	// GROUP BY z HAVING z IS NOT NULL".
	if len(c.regScopes) == 0 {
		stmt = substituteResultAliases(stmt, srcs, c.scopes, c.pager)
	}
	// The select list an inner compile may hoist an aggregate INTO -- recorded
	// after the alias substitution above, so it is the same tree planning will
	// see. See hoistBox.cols (vdbe_agg_hoist.go).
	if box != nil {
		box.cols = stmt.Columns
	}

	// The cross-table declared-collation OR shape is resolved HERE, before
	// any dispatch, so every downstream path (GROUP BY, aggregate, window,
	// plain, sorted -- and UPDATE ... FROM through them) inherits one
	// decision; it used to live only on the plain/sorted path below and only
	// read stmt.Where, which let the GROUP BY/aggregate paths and every JOIN
	// ON spelling of the same shape run per-term -- a measured WRONG. See
	// collation_or_plan.go for the classification and its oracle evidence.
	if nw, nons, cerr := applyRiskyCollationOrPlan(p, c, stmt, srcs); cerr != nil {
		return nil, cerr
	} else if nw != nil || nons != nil {
		if nw != nil {
			s2 := *stmt
			s2.Where = nw
			stmt = &s2
			if box != nil {
				box.cols = stmt.Columns
			}
		}
		for i := range nons {
			if nons[i] != nil {
				srcs[i].on = nons[i]
			}
		}
	}

	// A retry compile owns aggregates written inside its select list's
	// subqueries (vdbe_agg_hoist.go), so it is an AGGREGATE query even though
	// nothing at the top level of its select list says so -- that is precisely
	// what SQLite's outward association walk decided. Everything the aggregate
	// compilers already decline (a parenthesized join group, a window function)
	// declines here too rather than being answered by the row-mode path, which
	// would silently drop the hoist and answer the wrong ROW COUNT.
	if len(c.hoisted) > 0 {
		if groupPresent(srcs) {
			return nil, fmt.Errorf("%w: hoisted aggregate over a parenthesized join group", errVDBEUnsupported)
		}
		if selectHasWindow(stmt) || orderByHasWindow(stmt) {
			return nil, fmt.Errorf("%w: hoisted aggregate combined with a window function", errVDBEUnsupported)
		}
		if len(stmt.GroupBy) != 0 {
			// Unreachable today and deliberately a decline rather than a
			// dispatch: nothing inside a GROUP BY query's select-list
			// subqueries fills this box in the first
			// place. Should some future path fill it, declining keeps the row
			// count honest instead of planning a hoist nothing delivers.
			return nil, fmt.Errorf("%w: hoisted aggregate into a GROUP BY query", errVDBEUnsupported)
		}
		return compileScanAggregate(c, stmt, srcs, scopes)
	}

	// GROUP BY routes to a GROUP BY compiler; an aggregate in the select list
	// with no GROUP BY routes to the whole-table aggregate compiler
	// (vdbe_agg_codegen.go). Either one combined with a window function goes to
	// compileScanGroupedWindow (vdbe_window_group.go), since the aggregate
	// planner has no window opcode and compileScanWindow's batch is fed by the
	// scan, not the groups.
	//
	// A materialized parenthesized join group is supported: the row gather
	// reads one entry per physical cursor (aggPlan.gathers), since a group is
	// several scopes over one cursor. count(*), sums and max() over "u JOIN (t
	// JOIN w USING(a))" and the ON, comma, LEFT-inner and leading-group
	// spellings match C.
	if err := windowMisuseErr(stmt); err != nil {
		return nil, err
	}
	hasWindow := selectHasWindow(stmt) || orderByHasWindow(stmt)
	if len(stmt.GroupBy) != 0 {
		// GROUP BY over a materialized join group works: resolveJoinSources
		// rebases members' scopes into the join's flat row space, so a group
		// not placed first no longer overwrites earlier sources' slots. A key
		// naming a column a RIGHT/FULL JOIN inside the group coalesces is read
		// as the coalesce (refIsRightJoinCoalesced): "SELECT id FROM (t4 RIGHT
		// JOIN t5 USING(id)) LEFT JOIN t1 USING(id) GROUP BY id" (C: 0,3,4,5,9;
		// joink_r27_coalesce_chain_test.go).
		if hasWindow {
			return compileScanGroupedWindow(p, stmt, srcs, scopes, outer)
		}
		return compileScanGroupBy(p, c, stmt, srcs, scopes)
	}
	for _, sc := range stmt.Columns {
		if !sc.Star && containsAggregate(sc.Expr) {
			if hasWindow {
				// The COMPOSED window+aggregate path over a group is not
				// covered by the gather change and is not measured, so it
				// keeps the decline rather than being assumed to work.
				if groupPresent(srcs) {
					return nil, fmt.Errorf("%w: aggregate combined with a window function over a parenthesized join group", errVDBEUnsupported)
				}
				return compileScanGroupedWindow(p, stmt, srcs, scopes, outer)
			}
			return compileScanAggregate(c, stmt, srcs, scopes)
		}
	}

	// "*" expansion and result-column naming (including a rowid alias's
	// real IPK-column name), schema-only.
	outCols, oerr := expandSelectList(stmt.Columns, scopes, p.colNameMode())
	if oerr != nil {
		return nil, oerr
	}
	// A parenthesized/derived FROM producing duplicate output column names is
	// declined here too, rather than answered with the wrong ":N"-less column
	// names -- see errIfDuplicateOutputNames (query.go), which raises it.
	if err := errIfDuplicateOutputNames(stmt, outCols, scopes); err != nil {
		return nil, declineOrSemantic(err)
	}
	// A window function needs the WHOLE result set materialized before any
	// value can be assigned to any row (see vdbe_window.go), so it takes its
	// own compile path -- which also owns this query's DISTINCT / ORDER BY /
	// LIMIT, since all three apply AFTER the window values exist.
	if selectHasWindow(stmt) || orderByHasWindow(stmt) {
		return compileScanWindow(c, stmt, srcs, scopes, outCols)
	}

	// fts5's "rank" hidden column and its bm25()/highlight()/snippet()
	// auxiliary functions need a per-query corpus scan done ONCE, here,
	// rather than per row -- see fts5_vdbe_aux.go's package comment. A no-op
	// (c.fts5Aux stays nil) unless the select list or ORDER BY actually
	// references one of them. Deliberately placed AFTER the GROUP BY/
	// aggregate/window returns above, never before: c.fts5Aux's own opcode
	// (compileFts5Rank/compileFts5Aux) gathers the CURRENT ROW from this
	// compile's live cursors (gatherRowScopes), which only holds during a
	// plain/sorted row-mode scan body -- not those other paths' post-scan
	// result phase, which was never analyzed against this and could read the
	// wrong row if it were reachable there.
	fts5Aux, aerr := c.buildFts5AuxState(stmt, scopes)
	if aerr != nil {
		return nil, aerr
	}
	c.fts5Aux = fts5Aux

	// declineOrSemantic, not a blanket errVDBEUnsupported wrap: this gate runs
	// BEFORE any of these expressions is compiled, so it -- not compileFunc --
	// is where an unknown function name in a select list or WHERE is found,
	// and folding C SQLite's own prepare-time rejection into "the VDBE
	// cannot lower this" is what routed "INSERT INTO t SELECT nosuchfn(a) FROM
	// s" into a decline rather than the error it is -- and a decline clobbered
	// changes(). See unknownOrUnsupportedFuncErr (vdbe_codegen.go).
	for _, oc := range outCols {
		if err := checkExprSupported(oc.expr); err != nil {
			return nil, declineOrSemantic(err)
		}
	}
	if err := checkExprSupported(stmt.Where); err != nil {
		return nil, declineOrSemantic(err)
	}
	if len(stmt.OrderBy) == 0 {
		return compileScanPlain(c, stmt, srcs, outCols)
	}
	orderKeys, kerr := resolveOrderKeys(stmt, outCols)
	if kerr != nil {
		return nil, kerr
	}
	return compileScanSorted(c, stmt, srcs, outCols, orderKeys)
}

// compileScanPlain compiles the ORDER-BY-less shape: one scan whose body
// evaluates WHERE, counts LIMIT/OFFSET and emits each surviving row. c has
// every source installed (compileSelectScan); emitJoinLoops owns the loop
// skeleton, and this supplies the innermost body, plus a dedup gate with
// DISTINCT.
//
// DISTINCT reorders the body: whether a row counts toward OFFSET/LIMIT
// depends on its distinctness, so the select list is evaluated first and
// checked against the distinct set (OpDistinct), a duplicate jumping past
// OFFSET/LIMIT/ResultRow like a WHERE miss. The early LIMIT stop stays
// valid: once LIMIT distinct rows are out, every further row is discarded
// anyway.
func compileScanPlain(c *compiler, stmt *SelectStmt, srcs []joinSource, outCols []outputColumn) (prog *Program, err error) {
	// WHICH ROWS a LIMIT or OFFSET keeps, with no ORDER BY, is decided by the
	// order they arrive in -- as is a subquery's first row -- so where the
	// ported planner could not decide the scan (a WHERE term it does not
	// price, say, beside an index C walks) the answer is not provably C's.
	// Measured over t(a,b,c,d) indexed on c: "SELECT a FROM t WHERE c > 3 AND
	// b LIKE 'x1%' LIMIT 2" is 25,21 in C and 1,5 in a rowid scan. Asked before
	// the nQueryLoop bump below, with the trust the FROM clause was planned
	// under. Plain tables only, as for the aggregates (aggPlanOrderProvable): a
	// derived table or CTE arrives in an order its own compile settled. A
	// compound's arm coded under the compound's LIMIT/OFFSET (armOrdered) is
	// held to the same proof, when the compound's rows are cut
	// (compoundProgram.armCutUnproven).
	limited := stmt.Limit != nil || stmt.Offset != nil || stmt.LimitParam != nil || stmt.OffsetParam != nil
	unproven := !c.planNRowOK && aggSourcesArePlainTables(srcs) && !joinHasRightOuter(srcs) && (limited || c.armOrdered || c.outer != nil) &&
		!anchorPlanOrderProvable(c.pager, c, srcs, tableScopesOf(srcs), stmt)
	// LIMIT 0 keeps no row whatever order they arrive in.
	limitZero := stmt.Limit != nil && *stmt.Limit == 0
	// A DISTINCT whose rows cannot repeat tests nothing, as in C.
	distinct := stmt.Distinct && !srcs[0].distinctUnique
	if unproven && !limitZero && limited {
		return nil, fmt.Errorf("%w: LIMIT/OFFSET with no ORDER BY over rows whose arrival order is not provably C SQLite's (see anchorPlanOrderProvable)", errVDBEUnsupported)
	}
	defer func() {
		if prog != nil && unproven {
			prog.OrderUnproven = true
		}
	}()
	// Bump nQueryLoop for this whole body (WHERE and select list compile in
	// the same loop window), as sqlite3WhereBegin does after planning
	// ("pWInfo->pParse->nQueryLoop += pWInfo->nRowOut", where.c:7198) and
	// sqlite3WhereEnd restores (where.c:7484/7881).
	//
	// markWherePlanEligibility (run in resolveJoinSources) stashed
	// c.planNRow/planNRowOK when the ported planner decided the plan,
	// including a plain rowid scan. Otherwise C would still have some
	// estimate this package cannot reconstruct, so nQueryLoop is marked
	// unknown for nested compiles rather than left too low.
	savedNQueryLoop, savedNQueryLoopKnown := c.nQueryLoop, c.nQueryLoopKnown
	if c.planNRowOK {
		c.nQueryLoop += c.planNRow
	} else {
		c.nQueryLoopKnown = false
	}
	defer func() { c.nQueryLoop, c.nQueryLoopKnown = savedNQueryLoop, savedNQueryLoopKnown }()

	// Rowid point lookup: if WHERE pins some ordinary rowid source's rowid
	// (or INTEGER PRIMARY KEY) to a constant or parameter, that cursor
	// seeks the one row (OpSeekRowidHint). The full WHERE is still
	// evaluated, so this only restricts candidates, at any FROM position
	// (the key needs no other cursor). One source per query (the first
	// eligible conjunct); others may still get a correlated seek
	// (annotateJoinSeeks).
	planConstantKeySeeks(c, srcs, stmt.Where, true, true)
	planBillLimit(c, srcs, stmt)

	// A row-mode scan evaluates WHERE and the select list with every cursor
	// positioned at the current row, so a correlated subquery compiled beneath
	// this body may read these cursors as its live outer source (see
	// compiler.rowLive, vdbe_codegen.go).
	c.rowLive = true
	initAddr := c.emit(Instruction{Op: OpInit})
	c.patch(initAddr, 1)

	// Predicate pushdown: split WHERE into conjuncts and place each at the
	// deepest join level that binds all its tables (plan.buckets, emitted by
	// emitJoinLevel), leaving only the conjuncts that must wait for the fully-
	// assembled innermost row (plan.deferred -- LEFT-join-dependent or
	// subquery-carrying) for this body. The two are a complete partition of
	// WHERE, so the row set and order are identical to testing all of WHERE
	// here; only pruning happens earlier. See joinPushdownPlan/buildJoinPlan.
	plan := buildJoinPlan(c, srcs, stmt.Where)
	if len(plan.buckets) == 1 {
		plan.buckets[0] = consumedFirst(c, srcs, plan.buckets[0])
	}
	// Index-driven joins: seek each INNER source's rowid/index by its join key
	// instead of full-scanning it per outer row. Pure candidate-set restriction
	// (the join condition is still re-evaluated on every fetched inner row) --
	// result- and order-neutral. See annotateJoinSeeks (vdbe_join_seek.go).
	planPropagatedKeySeek(c, srcs, plan.execOrder, stmt.Where)
	annotateJoinSeeks(c, srcs, plan)
	deferredWhere := andConjuncts(plan.deferred)

	// LIMIT/OFFSET counters: a positive OFFSET gets a register counting down
	// to 0 (each matching row is skipped -- not output, not counted against
	// LIMIT -- while it's still positive); a non-negative LIMIT (nil or
	// negative means unlimited, matching every other LIMIT handling in this
	// package -- see limitOffsetRange) gets its own register, checked BEFORE
	// each candidate row's select-list is evaluated (or, with DISTINCT,
	// immediately after -- see this function's doc comment) and decremented
	// AFTER that row is output, so the scan stops as soon as it reaches 0
	// (see the loop body below).
	var offsetReg, limitReg, oneReg int
	haveOffset, haveLimit := false, false
	var skip *offsetSkip
	// An unresolved LIMIT/OFFSET (SelectStmt.LimitParam/OffsetParam, e.g. a
	// trigger body's "LIMIT new.a") is coded into the counter register a
	// constant would use, as computeLimitRegisters does (select.c:2547-2557),
	// LIMIT before OFFSET. A run-time LIMIT 0 gives no rows (select.c:2531);
	// a negative one is unlimited (select.c:2528); a negative OFFSET is
	// clamped to 0 by OpLimitCounter (OP_IfPos never fires on one).
	if stmt.LimitParam != nil {
		r, lerr := c.emitLimitOffsetReg(stmt.LimitParam, false)
		if lerr != nil {
			return nil, lerr
		}
		haveLimit, limitReg = true, r
	}
	if stmt.OffsetParam != nil {
		r, oerr := c.emitLimitOffsetReg(stmt.OffsetParam, true)
		if oerr != nil {
			return nil, oerr
		}
		haveOffset, offsetReg = true, r
	}
	if !haveOffset && stmt.Offset != nil {
		off := *stmt.Offset
		if off > 0 {
			haveOffset = true
			offsetReg = c.alloc()
			c.emit(literalIntInstr(off, offsetReg))
			if stmt.LimitParam == nil && oneVtabSource(srcs) {
				srcs[0].vtabOffset = &vtabOffsetPush{n: off, reg: offsetReg}
			} else if len(srcs) == 1 && stmt.Where == nil && !distinct {
				skip = &offsetSkip{reg: offsetReg, at: -1}
				srcs[0].skipOffset = skip
			}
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

	resultBase := c.allocN(len(outCols))

	var distinctNum, distinctRecReg, distinctPrev, distinctHaveReg int
	distinctOrdered := distinct && len(srcs) == 1 && srcs[0].distinctOrdered
	if distinctOrdered {
		distinctPrev, distinctHaveReg = c.allocN(len(outCols)), c.alloc()
		c.emit(literalIntInstr(0, distinctHaveReg))
	} else if distinct {
		distinctNum = c.allocDistinct()
		distinctRecReg = c.allocRec()
		var tempBTree uint16
		if !srcs[0].distinctSat {
			tempBTree = p5TempBTree
		}
		c.emit(Instruction{Op: OpDistinctOpen, P1: distinctNum, P4: distinctCollations(c, outCols), P5: tempBTree})
	}

	// limExhausted collects every LIMIT-reached jump the body emits; each must
	// leave every loop level (progEnd, patched after emitJoinLoops). The early
	// exit skips OpClose, which only frees materialized rows for GC.
	//
	// It is a slice because the body is emitted more than once for outer joins
	// (the LEFT NULL-extension continuation, each RIGHT/FULL sweep). Keeping
	// only the last address left the others jumping to instruction 0, an
	// infinite restart:
	//
	//	CREATE TABLE ja(a1,a2); INSERT INTO ja VALUES('a1',1),('a2',2);
	//	CREATE TABLE jb(b1,b2); INSERT INTO jb VALUES(2,'b0'),(1,'b1'),(2,'b4'),(1,'b5');
	//	SELECT ja.a1, jb.b2 FROM ja LEFT JOIN jb ON ja.a2=jb.b1 LIMIT 3;
	//
	// hung (C: a1|b1, a1|b5, a2|b0).
	var limExhausted []int
	if haveLimit {
		// computeLimitRegisters (select.c:2531) leaves for the end of the select
		// at once on a LIMIT of 0, before any WHERE term or table is touched.
		limExhausted = append(limExhausted, c.emit(Instruction{Op: OpIfNot, P1: limitReg}))
	}

	body := func() error {
		// WHERE: a false/NULL result skips this combination entirely --
		// jumping straight past the rest of this body (patched in once that
		// address is known), exactly like a non-matching row never reaching
		// OFFSET/LIMIT/the select-list in an ordinary per-row scan.
		var whereJumps []int
		if deferredWhere != nil {
			// deferredWhere is andConjuncts of plan.deferred -- itself a set of
			// genuine top-level WHERE AND-conjuncts (splitTopLevelAnd, join.go)
			// recombined into one AND tree, so this IS the query's own WHERE
			// clause membership whereexpr.c's tag-20220128a guards on
			// ("pWC->op==TK_AND"); compileAndOr's re-arming (if deferredWhere is
			// itself an AND) recurses this down to each real leaf conjunct. See
			// compiler.inWhereConjunct's doc comment.
			var werr error
			whereJumps, werr = c.whereFalseJumps(deferredWhere)
			if werr != nil {
				return werr
			}
		}

		// DISTINCT: compute the select list now (needed to test distinctness
		// -- see this function's doc comment) and skip straight to bodyEnd
		// on a duplicate, before OFFSET/LIMIT are ever consulted.
		distinctJump := -1
		if distinct {
			for i, oc := range outCols {
				reg, cerr := c.compileExpr(oc.expr)
				if cerr != nil {
					return cerr
				}
				c.emit(Instruction{Op: OpSCopy, P1: reg, P2: resultBase + i})
			}
			if distinctOrdered {
				// where.c's WHERE_DISTINCT_ORDERED: a row equal to the one
				// before, column by column under its collation, is a duplicate.
				differs := []int{c.emit(Instruction{Op: OpIfNot, P1: distinctHaveReg})}
				colls := distinctCollations(c, outCols)
				for i := range outCols {
					differs = append(differs, c.emit(Instruction{Op: OpNe, P1: distinctPrev + i, P3: resultBase + i, P4: atOrEmpty(colls, i), P5: p5NullEq}))
				}
				distinctJump = c.emit(Instruction{Op: OpGoto})
				for _, j := range differs {
					c.patch(j, c.here())
				}
				for i := range outCols {
					c.emit(Instruction{Op: OpCopy, P1: resultBase + i, P2: distinctPrev + i})
				}
				c.emit(literalIntInstr(1, distinctHaveReg))
			} else {
				c.emit(Instruction{Op: OpMakeRecord, P1: resultBase, P2: len(outCols), P3: distinctRecReg})
				distinctJump = c.emit(Instruction{Op: OpDistinct, P1: distinctNum, P3: distinctRecReg})
			}
		}

		// OFFSET: while offsetReg is still positive, this (WHERE-matching,
		// and -- with DISTINCT -- newly distinct) combination is skipped --
		// decrement and jump straight past the rest of this body, same
		// target as a WHERE miss/duplicate.
		offGotoNext := -1
		if haveOffset {
			offHas := c.emit(Instruction{Op: OpIf, P1: offsetReg}) // offsetReg != 0 -> skip block
			offPast := c.emit(Instruction{Op: OpGoto})             // offsetReg == 0 -> past the skip, to LIMIT/output
			c.patch(offHas, c.here())
			c.emit(Instruction{Op: OpSubtract, P1: oneReg, P2: offsetReg, P3: offsetReg})
			offGotoNext = c.emit(Instruction{Op: OpGoto}) // patched below
			c.patch(offPast, c.here())
		}

		// LIMIT: once limitReg has reached 0, every remaining combination
		// (this one included) is beyond the requested count -- stop scanning
		// immediately (see limExhausted's doc comment above) rather than
		// continuing to loop and re-checking. This is what makes LIMIT 0
		// emit zero rows without ever evaluating a single select-list
		// expression (except, with DISTINCT, which must evaluate it anyway
		// to test distinctness -- see this function's doc comment).
		if haveLimit {
			limHas := c.emit(Instruction{Op: OpIf, P1: limitReg})                // limitReg != 0 -> continue to output
			limExhausted = append(limExhausted, c.emit(Instruction{Op: OpGoto})) // limitReg == 0 -> progEnd, patched below
			c.patch(limHas, c.here())
		}

		if !distinct {
			// The body of an EXISTS only asks whether a row arrives: C resolves the
			// result list (a bad name is still an error) and never evaluates it.
			skipList := c.outer != nil && c.outer.existsStmt == stmt
			for i, oc := range outCols {
				mark := c.here()
				reg, cerr := c.compileExpr(oc.expr)
				if cerr != nil {
					return cerr
				}
				if skipList {
					c.insns = c.insns[:mark]
					continue
				}
				c.emit(Instruction{Op: OpSCopy, P1: reg, P2: resultBase + i})
			}
		}
		c.emit(Instruction{Op: OpResultRow, P1: resultBase, P2: len(outCols)})
		if haveLimit {
			c.emit(Instruction{Op: OpSubtract, P1: oneReg, P2: limitReg, P3: limitReg})
			// OP_DecrJumpZero (selectInnerLoop): the row that uses the LIMIT
			// up leaves at once, before the loops step to another -- a
			// co-routine FROM item is not asked for a row it would then fail
			// to make.
			limExhausted = append(limExhausted, c.emit(Instruction{Op: OpIfNot, P1: limitReg}))
		}

		bodyEnd := c.here()
		nextRow := c.emitFirstMatchLeave()
		for _, j := range whereJumps {
			c.patch(j, nextRow)
		}
		if distinctJump >= 0 {
			c.patch(distinctJump, bodyEnd)
		}
		if offGotoNext >= 0 {
			c.patch(offGotoNext, bodyEnd)
		}
		return nil
	}

	firstMatchExprs := make([]Expr, len(outCols))
	for i, oc := range outCols {
		firstMatchExprs[i] = oc.expr
	}
	c.firstMatch = c.distinctFirstMatch(stmt, srcs, plan, deferredWhere, firstMatchExprs)
	err = emitJoinLoops(c, srcs, plan, body)
	c.firstMatch = nil
	if err != nil {
		return nil, err
	}
	// The cursor passes over rows only where the OFFSET test is the very next
	// thing its loop does with each of them.
	if skip != nil && skip.at >= 0 {
		if next := c.insns[skip.at+1]; next.Op != OpIf || next.P1 != offsetReg {
			c.insns[skip.at].P2 = -1
		}
	}

	progEnd := c.here()
	for _, j := range limExhausted {
		c.patch(j, progEnd)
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
		NSubCache:  c.nSub,
		NDistinct:  c.nDistinct,
		NResultCol: len(outCols),
		ColNames:   cols,
		Correlated: c.correlated,
	}, nil
}

// detectRowidSeekKey looks for a WHERE conjunct pinning some source's rowid to
// a constant, enabling a point lookup instead of a scan. It returns the source
// index i and key expression E when:
//
//   - srcs[i] is an ordinary rowid base table (not derived, WITHOUT ROWID, or
//     an outer join target);
//   - a top-level AND conjunct is "="/"==" between srcs[i]'s rowid
//     (rowid/_rowid_/oid) or INTEGER PRIMARY KEY and a column-free E (a
//     literal or bound parameter), or a column of an ENCLOSING query
//     (isOuterSeekKey), which is as constant for one run of a correlated
//     subquery as a literal. Collation cannot matter: the key takes the
//     numeric affinity the comparison gives it, and one that is then no
//     integer equals no rowid.
//
// E needs no cursor, so it is evaluated once after srcs[i]'s OpOpenRead,
// before any Rewind, at any FROM or execution position. Outer join targets
// are excluded because pruning would happen before the level's
// match/NULL-extension bookkeeping (annotateJoinSeeks excludes them too).
//
// The conjunct stays in WHERE, so the seek only restricts candidates; a K that
// is no integer under numeric affinity matches no row, as in C's OP_SeekRowid.
func detectRowidSeekKey(c *compiler, srcs []joinSource, where Expr) (int, Expr, bool) {
	if where == nil {
		return 0, nil, false
	}
	conjuncts := seekConjuncts(where)
	for i, s := range srcs {
		if s.derived != nil || s.tbl == nil || s.tbl.withoutRowid || s.left || s.rightOuter {
			continue
		}
		for _, cj := range conjuncts {
			be, ok := cj.(BinaryExpr)
			if !ok || (be.Op != "=" && be.Op != "==") {
				continue
			}
			if isScopeRowidRef(c, s, be.L) && (isSeekKeyCandidate(be.R) || isOuterSeekKey(c, be.R)) {
				return i, be.R, true
			}
			if isScopeRowidRef(c, s, be.R) && (isSeekKeyCandidate(be.L) || isOuterSeekKey(c, be.L)) {
				return i, be.L, true
			}
		}
	}
	return 0, nil, false
}

// detectRowidInKeys is detectRowidSeekKey for "rowid IN (list)" over literals
// and parameters. C loops over the IN's ephemeral index (WHERE_IPK with
// WHERE_COLUMN_IN), visiting the named rows in ascending rowid order, each
// once. Declined where seekGuard says C would read other rows.
func detectRowidInKeys(c *compiler, srcs []joinSource, where Expr) (int, []Expr, bool) {
	if where == nil || rowidInOffForTest {
		return 0, nil, false
	}
	conjuncts, at := seekConjunctsAt(where)
	for i, s := range srcs {
		if s.derived != nil || s.tbl == nil || s.tbl.withoutRowid || s.left || s.rightOuter {
			continue
		}
		for n, cj := range conjuncts {
			in, ok := cj.(InExpr)
			if !ok || !isSeekInList(in) || !isScopeRowidRef(c, s, in.X) {
				continue
			}
			if !newSeekGuard(c, srcs, i, splitTopLevelAnd(where)).keep(xnRowid, at[n], true) {
				continue
			}
			return i, in.List, true
		}
	}
	return 0, nil, false
}

// isSeekInList reports an IN a seek can answer: a list, not negated, of
// literals, signs over them and bound parameters, none of which can raise.
func isSeekInList(in InExpr) bool {
	if in.Not || in.Sub != nil || len(in.List) == 0 {
		return false
	}
	for _, e := range in.List {
		_, param := e.(ParamExpr)
		if _, lit := inListConst(e); !param && !lit {
			return false
		}
	}
	return true
}

// rowidInOffForTest turns the rowid IN seek off, for a differential test's
// reference.
var rowidInOffForTest bool

// rowidRangeOffForTest turns detectRowidRangeKey off, for a differential
// test's reference.
var rowidRangeOffForTest bool

// rowidRangeKey is detectRowidRangeKey's result: the bound expression and its
// kind (rowidRangeGT, GE, LT, LE) with the rowid on the left.
type rowidRangeKey struct {
	expr Expr
	kind int
}

// detectRowidRangeKey looks for a WHERE conjunct bounding the rowid (or the
// INTEGER PRIMARY KEY) of source i by a column-free constant: "rowid > E", ">=", "<", "<=", either way round. C plans the same
// conjunct as a rowid range (WHERE_IPK with WHERE_COLUMN_RANGE, where.c) and
// starts its scan with OP_SeekGT/GE. Here it narrows each segment to its span
// (OpSeekRowidRangeHint). The conjunct stays in WHERE, so a bound of any class
// other than INTEGER, whose comparison with a rowid follows affinity rules,
// simply leaves the scan whole at run time.
func detectRowidRangeKey(c *compiler, srcs []joinSource, i int, where Expr) (*rowidRangeKey, bool) {
	if where == nil || rowidRangeOffForTest {
		return nil, false
	}
	s := srcs[i]
	if s.derived != nil || s.tbl == nil || s.tbl.withoutRowid || s.left || s.rightOuter {
		return nil, false
	}
	kinds := map[string]int{">": rowidRangeGT, ">=": rowidRangeGE, "<": rowidRangeLT, "<=": rowidRangeLE}
	flip := []int{rowidRangeLT, rowidRangeLE, rowidRangeGT, rowidRangeGE}
	conjuncts, at := seekConjunctsAt(where)
	for n, cj := range conjuncts {
		be, ok := cj.(BinaryExpr)
		if !ok {
			continue
		}
		kind, ok := kinds[be.Op]
		if !ok {
			continue
		}
		var key *rowidRangeKey
		switch {
		case isScopeRowidRef(c, s, be.L) && isSeekKeyCandidate(be.R):
			key = &rowidRangeKey{expr: be.R, kind: kind}
		case isScopeRowidRef(c, s, be.R) && isSeekKeyCandidate(be.L):
			key = &rowidRangeKey{expr: be.L, kind: flip[kind]}
		default:
			continue
		}
		if !newSeekGuard(c, srcs, i, splitTopLevelAnd(where)).keepRange(xnRowid, at[n]) {
			return nil, false
		}
		return key, true
	}
	return nil, false
}

// seekConjuncts is the WHERE's top-level conjuncts as the seek planners read
// them: each one with an always-false OR arm or an always-true AND arm removed
// (C's ExprAlwaysFalse/ExprAlwaysTrue over a literal 0/1 or FALSE/TRUE token),
// and split again if what remains is itself an AND. "(b.id = t.bid OR 0)"
// then offers b.id = t.bid as a seek key. Only the PLANNERS read this: the
// WHERE still evaluates every conjunct as written, so a seek found here only
// narrows the rows it is evaluated on. An OR also offers the conjuncts it
// implies (orImpliedConjuncts).
func seekConjuncts(where Expr) []Expr {
	var out []Expr
	for _, cj := range splitTopLevelAnd(where) {
		if s, changed := simplifyConstAndOr(cj); changed {
			out = append(out, seekConjuncts(s)...)
			continue
		}
		out = append(out, cj)
		out = append(out, orImpliedConjuncts(cj)...)
	}
	return out
}

// orImpliedConjuncts is what exprAnalyzeOrTerm adds to the clause for an OR
// as a virtual term (whereexpr.c): "x IN (A, B)" for "x=A OR x=B" (case 1),
// and for a two-way OR, whereCombineDisjuncts' single comparison of each two
// subterms that compare the same operands ("x=A OR x>A" is "x>=A", case 2).
// Each holds wherever the OR does, so a seek on it only prunes rows the OR
// rejects. Operands are a column and a literal or a bound parameter; two are
// the same only when equal in kind and value, which is how a plan shape tells
// its literals apart (shapeEqualLiterals).
func orImpliedConjuncts(e Expr) []Expr {
	b, ok := e.(BinaryExpr)
	if !ok || b.Op != "OR" {
		return nil
	}
	arms := splitTopLevelOr(e)
	var out []Expr
	if in, ok := orEqualitiesToIn(arms); ok {
		out = append(out, in)
	}
	if len(arms) != 2 {
		return out
	}
	// whereNthSubterm: an AND disjunct offers each of its conjuncts.
	for _, x := range splitTopLevelAnd(arms[0]) {
		for _, y := range splitTopLevelAnd(arms[1]) {
			if c, ok := combineDisjuncts(x, y); ok {
				out = append(out, c)
			}
		}
	}
	return out
}

// combineDisjuncts is whereCombineDisjuncts: "x=A" and "x>A" make "x>=A".
func combineDisjuncts(x, y Expr) (Expr, bool) {
	const eq, lt, le, gt, ge = 1, 2, 4, 8, 16
	ops := map[string]int{"=": eq, "==": eq, "<": lt, "<=": le, ">": gt, ">=": ge}
	one, ok1 := x.(BinaryExpr)
	two, ok2 := y.(BinaryExpr)
	if !ok1 || !ok2 {
		return nil, false
	}
	one, two = commuteToColumn(one), commuteToColumn(two)
	if one.row != nil || two.row != nil || ops[one.Op] == 0 || ops[two.Op] == 0 ||
		!sameSeekOperand(one.L, two.L) || !sameSeekOperand(one.R, two.R) {
		return nil, false
	}
	eOp := ops[one.Op] | ops[two.Op]
	if eOp&(eq|lt|le) != eOp && eOp&(eq|gt|ge) != eOp {
		return nil, false
	}
	if eOp&(eOp-1) != 0 {
		if eOp&(lt|le) != 0 {
			eOp = le
		} else {
			eOp = ge
		}
	}
	op := map[int]string{eq: "=", lt: "<", le: "<=", gt: ">", ge: ">="}[eOp]
	return BinaryExpr{Op: op, L: one.L, R: one.R}, true
}

// commuteToColumn is exprAnalyze's in-place exprCommute of a comparison whose
// right side alone is a column: "2=b" is analysed as "b=2", and "2<b" as
// "b>2".
func commuteToColumn(b BinaryExpr) BinaryExpr {
	_, lcol := b.L.(ColumnExpr)
	_, rcol := b.R.(ColumnExpr)
	flip := map[string]string{"=": "=", "==": "==", "<": ">", "<=": ">=", ">": "<", ">=": "<="}
	if op, ok := flip[b.Op]; ok && !lcol && rcol {
		b.Op, b.L, b.R = op, b.R, b.L
	}
	return b
}

// orEqualitiesToIn is "x IN (A, B, ...)" for disjuncts that are all "x = key"
// on one column, each key a literal or a bound parameter, which the IN tests
// under the same affinity and collation the equalities do.
func orEqualitiesToIn(arms []Expr) (Expr, bool) {
	var col Expr
	keys := make([]Expr, 0, len(arms))
	for _, a := range arms {
		be, ok := a.(BinaryExpr)
		if !ok || be.row != nil || be.Op != "=" && be.Op != "==" {
			return nil, false
		}
		c, k := be.L, be.R
		if _, isCol := c.(ColumnExpr); !isCol {
			c, k = k, c
		}
		ce, isCol := c.(ColumnExpr)
		if !isCol || ce.FallbackLiteral != nil || !plainSeekKey(k) {
			return nil, false
		}
		if col == nil {
			col = c
		} else if !sameSeekOperand(col, c) {
			return nil, false
		}
		keys = append(keys, k)
	}
	if col == nil {
		return nil, false
	}
	return InExpr{X: col, List: keys}, true
}

// plainSeekKey is a literal or bound parameter that brings no affinity or
// collation of its own to a comparison.
func plainSeekKey(e Expr) bool {
	switch x := e.(type) {
	case ParamExpr:
		return true
	case LiteralExpr:
		return x.aff == affNone && !x.materialized && x.coll == ""
	}
	return false
}

// sameSeekOperand reports two operands sqlite3ExprCompare calls the same:
// one column, or literals (a plan shape's hidden parameter as the literal it
// stands for) of one storage class and value, or one bound parameter.
func sameSeekOperand(a, b Expr) bool {
	a, b = shapeOperand(a), shapeOperand(b)
	switch x := a.(type) {
	case ColumnExpr:
		y, ok := b.(ColumnExpr)
		return ok && x.FallbackLiteral == nil && y.FallbackLiteral == nil && !x.UsingRepr && !y.UsingRepr &&
			equalFoldName(x.Name, y.Name) && equalFoldName(x.Qualifier, y.Qualifier) && equalFoldName(x.Schema, y.Schema)
	case LiteralExpr:
		y, ok := b.(LiteralExpr)
		if !ok || !plainSeekKey(x) || !plainSeekKey(y) || x.Val.Typ != y.Val.Typ {
			return false
		}
		switch x.Val.Typ {
		case Int:
			return x.Val.I == y.Val.I
		case Float:
			return math.Float64bits(x.Val.F) == math.Float64bits(y.Val.F)
		case Text, Blob:
			return bytes.Equal(x.Val.S, y.Val.S)
		}
	case ParamExpr:
		y, ok := b.(ParamExpr)
		return ok && x.Index == y.Index && x.Name == y.Name
	}
	return false
}

// seekConjunctsAt is seekConjuncts with the position, among the WHERE's
// top-level conjuncts, of the one each came from.
func seekConjunctsAt(where Expr) ([]Expr, []int) {
	var out []Expr
	var at []int
	for pos, cj := range splitTopLevelAnd(where) {
		for _, e := range seekConjuncts(cj) {
			out = append(out, e)
			at = append(at, pos)
		}
	}
	return out, at
}

// simplifyConstAndOr drops an arm that cannot change the truth of an AND or
// OR: "x OR 0" is x and "x AND 1" is x, for a WHERE (NULL OR 0 is NULL, which
// is not true, exactly as NULL is not). changed reports whether it did.
func simplifyConstAndOr(e Expr) (Expr, bool) {
	b, ok := e.(BinaryExpr)
	if !ok || (b.Op != "OR" && b.Op != "AND") {
		return e, false
	}
	l, lc := simplifyConstAndOr(b.L)
	r, rc := simplifyConstAndOr(b.R)
	switch {
	case b.Op == "OR" && literalTruth(r) == 0:
		return l, true
	case b.Op == "OR" && literalTruth(l) == 0:
		return r, true
	case b.Op == "AND" && literalTruth(r) == 1:
		return l, true
	case b.Op == "AND" && literalTruth(l) == 1:
		return r, true
	}
	if lc || rc {
		b.L, b.R = l, r
		return b, true
	}
	return e, false
}

// literalTruth is 1 for a literal integer that is non-zero, 0 for the literal
// integer 0, and -1 for anything else -- a literal of another class, a value
// substituted from a row, any expression. TRUE and FALSE parse to 1 and 0.
func literalTruth(e Expr) int {
	lit, ok := e.(LiteralExpr)
	if !ok || lit.materialized || lit.Val.Typ != Int {
		return -1
	}
	if lit.Val.I == 0 {
		return 0
	}
	return 1
}

// isScopeRowidRef reports whether e is a reference to s's rowid: either the
// rowid/_rowid_/oid pseudo-column, or s's INTEGER PRIMARY KEY column (whose
// stored value normalizeRow substitutes with the rowid). Resolution reuses the
// compiler's own resolveInScopes so the rowid-vs-real-column and IPK rules match
// the rest of the compile exactly (a real column literally named "rowid" that is
// NOT the IPK correctly does not qualify -- it resolves to that column, not the
// pseudo-rowid). A three-part schema-qualified reference is conservatively
// declined (resolveInScopes does not resolve a schema qualifier).
func isScopeRowidRef(c *compiler, s joinSource, e Expr) bool {
	ce, ok := e.(ColumnExpr)
	if !ok || ce.UsingRepr || ce.Schema != "" {
		return false
	}
	cursor, colIdx, isRowid, found, _, hard := resolveInScopes(c.scopes, ce, c.pager)
	if hard != nil || !found || cursor != s.scope.cursor {
		return false
	}
	if isRowid {
		return true
	}
	return s.tbl.ipkIndex >= 0 && colIdx == s.tbl.ipkIndex
}

// planConstantKeySeeks installs the seek a column-free key allows on one
// source: a rowid point lookup, else a rowid IN list, else index equalities
// (which carry the planner's EXPLAIN line). With rowidRange, every source
// left without one takes a rowid bound. Each only restricts candidates and
// keeps the scan's order. An index range is planned for one table's scan of
// rows, groups or a whole-table aggregate (scanRanges): a join's is the
// segment kernels', whose shapes a seek's hint would hide. An aggregate's
// kernels look past the hint (segAggRewindAt) and leave the seek to the loop
// they hand back.
func planConstantKeySeeks(c *compiler, srcs []joinSource, where Expr, rowidRange, scanRanges bool) {
	seeked := -1
	if idx, key, ok := detectRowidSeekKey(c, srcs, where); ok {
		srcs[idx].seekKeyExpr, seeked = key, idx
	} else if idx, keys, ok := detectRowidInKeys(c, srcs, where); ok {
		srcs[idx].seekSet, seeked = keys, idx
	} else if ms := planMultiOrSeek(c, srcs, where); ms != nil {
		srcs[0].orSeek, seeked = ms, 0
	} else if idx, plan, ok := detectIndexSeekKey(c, srcs, where, scanRanges && len(srcs) == 1, -1); ok {
		plan.plan = srcs[idx].planExplain
		srcs[idx].idxSeek, seeked = plan, idx
	}
	for i := range srcs {
		if rowidRange && i != seeked {
			if key, ok := detectRowidRangeKey(c, srcs, i, where); ok {
				srcs[i].rowidRange = key
			}
		}
	}
	planBillBounds(c, srcs, where)
}

// planPropagatedKeySeek gives the outermost loop, where no constant names one
// of its columns, the seek of a constant the join's equalities carry to it:
// "a.x = b.y AND a.x = 5" leaves b only the rows whose y is 5. C's planner reads
// "b.y = 5" there too (propagateConstants, select.c), and the plan was made on
// it. As with planConstantKeySeeks the seek only restricts the rows: the WHERE
// is tested as it is written.
//
// An equality carries a constant between two columns of numbers, two of TEXT
// or two of no type, whose values are then the same number or the same bytes:
// compared under BINARY, or, into the outermost table's own column, under that column's
// collation, which the seek compares by. An INT and a TEXT column are compared
// as numbers, so '5.0' passes there and is not "= 5" as a text.
func planPropagatedKeySeek(c *compiler, srcs []joinSource, order []int, where Expr) {
	if len(srcs) < 2 || len(order) != len(srcs) {
		return
	}
	at := order[0]
	s := &srcs[at]
	if s.seekKeyExpr != nil || s.seekSet != nil || s.orSeek != nil || s.idxSeek != nil {
		return
	}
	type equality struct {
		cols  [2]ColumnExpr
		exact bool // compared under BINARY
	}
	var equal []equality
	var known []BinaryExpr // "column = constant", the column's value the constant's own
	plain := func(e Expr) (ColumnExpr, bool) {
		ce, ok := e.(ColumnExpr)
		return ce, ok && !ce.UsingRepr && !ce.UsingPinned && ce.Schema == ""
	}
	conjuncts := seekConjuncts(where)
	for _, o := range srcs {
		if o.rightOuter {
			return
		}
		if !o.left {
			conjuncts = append(conjuncts[:len(conjuncts):len(conjuncts)], seekConjuncts(o.on)...)
		}
	}
	for _, cj := range plainUsingRefs(srcs, conjuncts) {
		be, ok := cj.(BinaryExpr)
		if !ok || be.Op != "=" && be.Op != "==" {
			continue
		}
		coll := effectiveCollation(resolveCompareCollation(c.affCtx(), be.L, be.R))
		l, lok := plain(be.L)
		r, rok := plain(be.R)
		switch {
		case lok && rok:
			equal = append(equal, equality{[2]ColumnExpr{l, r}, equalFoldName(coll, "BINARY")})
		case lok && isSeekKeyCandidate(be.R) && equalFoldName(coll, "BINARY"):
			known = append(known, BinaryExpr{Op: "=", L: l, R: be.R})
		case rok && isSeekKeyCandidate(be.L) && equalFoldName(coll, "BINARY"):
			known = append(known, BinaryExpr{Op: "=", L: r, R: be.L})
		}
	}
	class := func(e ColumnExpr) affinity {
		aff := exprAffinity(c.affCtx(), e)
		if isNumericAffinity(aff) {
			return affNumeric
		}
		return aff
	}
	same := func(a, b ColumnExpr) bool {
		ac, ai, ar, aok, _, aerr := resolveInScopes(c.scopes, a, c.pager)
		bc, bi, br, bok, _, berr := resolveInScopes(c.scopes, b, c.pager)
		return aok && bok && aerr == nil && berr == nil && ac == bc && ai == bi && ar == br
	}
	var reached []Expr
	for i := 0; i < len(known); i++ {
		for n := 0; n < len(equal); n++ {
			e := equal[n]
			from := 0
			if !same(e.cols[0], known[i].L.(ColumnExpr)) {
				from = 1
				if !same(e.cols[1], known[i].L.(ColumnExpr)) {
					continue
				}
			}
			to := e.cols[1-from]
			if class(to) != class(e.cols[from]) {
				continue
			}
			_, column := scopeColumnIndex(c, *s, to)
			if column || isScopeRowidRef(c, *s, to) {
				if e.exact || equalFoldName(effectiveCollation(resolveCompareCollation(c.affCtx(), e.cols[0], e.cols[1])),
					effectiveCollation(resolveCompareCollation(c.affCtx(), to, known[i].R))) {
					reached = append(reached, BinaryExpr{Op: "=", L: to, R: known[i].R})
				}
			} else if e.exact {
				known = append(known, BinaryExpr{Op: "=", L: to, R: known[i].R})
			}
			equal = append(equal[:n:n], equal[n+1:]...)
			n--
		}
	}
	if len(reached) == 0 {
		return
	}
	if _, key, ok := detectRowidSeekKey(c, srcs, andConjuncts(reached)); ok {
		s.seekKeyExpr, s.rowidRange, s.billKeys, s.billKinds = key, nil, nil, nil
		return
	}
	if where != nil {
		reached = append([]Expr{where}, reached...)
	}
	if _, plan, ok := detectIndexSeekKey(c, srcs, andConjuncts(reached), false, at); ok {
		plan.plan = s.planExplain
		s.idxSeek, s.rowidRange = plan, nil
	}
}

// isSeekKeyCandidate reports whether e is a column-free constant seek key: a
// literal or a bound parameter. Restricting to these two forms keeps the key
// trivially evaluable before the scan starts (no cursor row is positioned yet)
// and independent of the row being sought -- "rowid = othercol" (a per-row
// value, never a single seek key) is thereby excluded. The literal's/parameter's
// actual storage class is read at runtime by the seek opcodes. A signed number,
// "-5", is a literal too, as it is to C SQLite.
func isSeekKeyCandidate(e Expr) bool {
	switch x := e.(type) {
	case LiteralExpr, ParamExpr:
		return true
	case UnaryExpr:
		lit, ok := x.X.(LiteralExpr)
		return (x.Op == "-" || x.Op == "+") && ok && (lit.Val.Typ == Int || lit.Val.Typ == Float)
	}
	return false
}

// indexSeekPlan is detectIndexSeekKey's result: everything compileScanPlain/
// emitJoinLoops need to emit an OpSeekIndexHint for a secondary-index
// leading-column equality seek -- the index b-tree root page, the column-free
// constant/parameter key expression, the affinity the WHERE comparison applies
// to that key (so the runtime probe reproduces the comparison exactly), and the
// index's leading-column collation (verified equal to the WHERE comparison's
// collation, so the b-tree's ordering and the equality's collation agree).
type indexSeekPlan struct {
	root    uint32
	keyExpr Expr
	aff     affinity
	coll    string

	// leadingCol is the TABLE column the index leads on, which a b-tree seek does
	// not need (the index's own record carries it) and a SEGMENT seek does: there
	// is no index b-tree on our format, so the seek is answered from that column's
	// posting list. See segment_seek.go.
	leadingCol int
	// index is the index's name (indexSeekCandidate.name).
	index string

	// is marks "x IS key", whose NULL key matches x's NULLs rather than nothing.
	is bool
	// keySet, when not nil, is "x IN (keySet)": the key is each of them, and
	// keyExpr is unused.
	keySet []Expr
	// rng, when not nil, is a range of x's values: its bounds are the key, and
	// keyExpr is unused.
	rng *indexRangePlan

	// order is indexSeekHint.order.
	order *autoIndexKey
	// more are the other equalities a seek can be answered from
	// (OpSeekIndexHint's later slots); the cursor asks the smallest.
	more []*indexSeekPlan
	// plan is the loop the ported planner chose for the table, for EXPLAIN
	// QUERY PLAN (markWherePlanIndexEligibility); empty when it did not decide.
	plan wherePlanExplain
	// raiseFree is indexSeekHint.raiseFree.
	raiseFree bool
}

// detectIndexSeekKey looks for a WHERE conjunct "<indexed-col> = <const>" a
// secondary index can serve on some source, returning its index i and the seek
// plan when:
//
//   - srcs[i] is an ordinary rowid base table (see detectRowidSeekKey);
//   - a materialized secondary index on it has, as its leading column, a plain
//     column whose index collation equals the column's declared collation
//     (secondaryIndexSeekCandidates declines expression/partial indexes and
//     collation mismatches);
//   - a top-level AND conjunct is "="/"==" between that column and a
//     column-free key (isSeekKeyCandidate).
//
// Every such conjunct is kept, the first as the plan and the rest in more, so
// a key whose leading column is constant is answered from a later column's
// posting list. A key is dropped where seekGuard says skipping its rows would
// skip a row C raises on.
//
// As with detectRowidSeekKey the key is evaluated once after OpOpenRead, and
// the conjunct stays in WHERE, so the seek only restricts. The probe
// reproduces the equality exactly: the key is coerced with comparisonAffinity
// and compared under the index's leading collation, which equals
// resolveCompareCollation's. SeekIndexRowidsSegments returns rows in rowid
// order, matching a full scan.
//
// only, unless it is -1, is the one source to look at.
func detectIndexSeekKey(c *compiler, srcs []joinSource, where Expr, ranges bool, only int) (int, *indexSeekPlan, bool) {
	if c == nil || c.pager == nil || where == nil || indexSeeksOffForTest {
		return 0, nil, false
	}
	conjuncts, at := seekConjunctsAt(where)
	cjs := splitTopLevelAnd(where)
	for i, s := range srcs {
		if s.derived != nil || s.tbl == nil || s.left || s.rightOuter || only >= 0 && i != only {
			continue
		}
		if s.notIndexed {
			continue // NOT INDEXED takes every secondary index away (where.c:4070)
		}
		// An index's root is a PAGE NUMBER, meaningful only in the file it came
		// from. A cross-database FROM item's cursor is opened on the ATTACHED
		// reader, so its indexes must be looked up there too -- resolving them
		// on the compiling pager and then seeking in the attached file reads
		// whatever b-tree occupies that page number there. Over a main holding
		// "CREATE INDEX i2 ON t2(k,v)" and an attached unindexed t2 of the same
		// shape, "SELECT k, v FROM a.t2 WHERE k = 1" answered from main's index
		// root (TestR30CrossDatabaseSingleTableSeekReadsTheRightFile). This is
		// the single-table twin of the correlated join seek's defect, fixed the
		// same way in annotateJoinSeeks (vdbe_join_seek.go). A dbIdx naming no
		// attached reader declines to the full scan rather than guessing.
		sp := c.pager
		if s.dbIdx != 0 {
			if s.dbIdx-1 >= len(c.pager.attachedReaders) {
				continue
			}
			sp = c.pager.attachedReaders[s.dbIdx-1].pager
		}
		cands, err := sp.secondaryIndexSeekCandidates(s.scope.tableName, s.tbl.root, s.tbl.cols)
		if err != nil {
			continue
		}
		if !automaticSeeksOffForTest {
			cands = append(cands, automaticSeekCandidates(s.tbl.cols, cands)...)
		}
		var first *indexSeekPlan
		var guard *seekGuard
		for n, cj := range conjuncts {
			// "x IS ?" is "x = ?" for every key but NULL, which no posting list
			// holds: a NULL probe is never served, and the scan decides.
			var plan *indexSeekPlan
			var ok bool
			switch e := cj.(type) {
			case BinaryExpr:
				if e.Op != "=" && e.Op != "==" && e.Op != "IS" {
					continue
				}
				plan, ok = columnSeekPlan(c, s, cands, e, e.L, e.R)
				if !ok {
					plan, ok = columnSeekPlan(c, s, cands, e, e.R, e.L)
				}
			case InExpr:
				plan, ok = columnInSeekPlan(c, s, cands, e)
			default:
				continue
			}
			if ok {
				if guard == nil {
					g := newSeekGuard(c, srcs, i, cjs)
					guard = &g
				}
				ok = guard.keep(plan.leadingCol, at[n], plan.root != 0 || plan.index != "")
			}
			switch {
			case !ok:
			case first == nil:
				first = plan
			case len(first.more) < maxSeekKeys-1:
				first.more = append(first.more, plan)
			}
		}
		var declared []indexSeekCandidate
		if ranges {
			// C walks a range of a declared index only: its automatic index
			// is built for equalities.
			// A WITHOUT ROWID table's PRIMARY KEY is one, though its leading
			// column's candidate here is the column's own index.
			pk := -1
			if s.tbl.withoutRowid && len(s.tbl.pkColIdx) > 0 {
				pk = s.tbl.pkColIdx[0]
			}
			for _, cd := range cands {
				if cd.name != "" || cd.leadingCol == pk {
					declared = append(declared, cd)
				}
			}
		}
		for _, plan := range rangeSeekPlans(c, s, declared, conjuncts, at, func(col, pos int) bool {
			if guard == nil {
				g := newSeekGuard(c, srcs, i, cjs)
				guard = &g
			}
			return guard.keepIndexRange(col, pos)
		}) {
			switch {
			case first == nil:
				first = plan
			case len(first.more) < maxSeekKeys-1:
				first.more = append(first.more, plan)
			}
		}
		if first != nil {
			if guard == nil {
				g := newSeekGuard(c, srcs, i, cjs)
				guard = &g
			}
			first.raiseFree = guard.raiseFree()
			return i, first, true
		}
	}
	return 0, nil, false
}

// indexRangePlan is a range seek's bounds: each a column-free key, inclusive
// or not, with the affinity its comparison applies; a nil bound is none.
type indexRangePlan struct {
	lo, hi         Expr
	loIncl, hiIncl bool
	loAff, hiAff   affinity
	// loNotNull marks lo as "x IS NOT NULL"'s bound, which any other lower
	// bound on the column replaces.
	loNotNull bool
}

// notNullBound is the lower bound "x IS NOT NULL" seeks from, C's "x > NULL"
// (TERM_VNULL, whereexpr.c): no number is below it, a TEXT or BLOB is above
// every number, and a NULL is in no range.
var notNullBound = LiteralExpr{Val: Value{Typ: Float, F: math.Inf(-1)}}

// rangeSeekPlans is a seek for each column of s the conjuncts bound -- "x >
// k", "k >= x", "x BETWEEN lo AND hi", a key a literal or a parameter, and
// "x IS NOT NULL" -- taking each column's first lower and first upper bound.
// Either alone, or both, bound the rows; the conjuncts stay in WHERE, so the
// seek only prunes. keep says whether a bound at a WHERE position may prune
// (seekGuard).
func rangeSeekPlans(c *compiler, s joinSource, cands []indexSeekCandidate, conjuncts []Expr, at []int, keep func(col, pos int) bool) []*indexSeekPlan {
	var plans []*indexSeekPlan
	byCol := map[int]*indexSeekPlan{}
	bound := func(colExpr, key Expr, lower, incl, notNull bool, pos int) {
		colIdx, ok := scopeColumnIndex(c, s, colExpr)
		if !ok || colIdx == s.tbl.ipkIndex || !isSeekKeyCandidate(key) {
			return
		}
		plan := byCol[colIdx]
		if plan == nil {
			p, ok := planForColumn(c, cands, colIdx, colExpr, key)
			if !ok || !keep(colIdx, pos) {
				return
			}
			p.keyExpr, p.rng = nil, &indexRangePlan{}
			plan = p
			byCol[colIdx] = plan
			plans = append(plans, plan)
		} else if !keep(colIdx, pos) {
			return
		}
		aff := affNone
		if !notNull {
			aff = comparisonAffinity(c.affCtx(), colExpr, key)
		}
		switch r := plan.rng; {
		case lower && (r.lo == nil || r.loNotNull && !notNull):
			r.lo, r.loIncl, r.loAff, r.loNotNull = key, incl, aff, notNull
		case !lower && r.hi == nil:
			r.hi, r.hiIncl, r.hiAff = key, incl, aff
		}
	}
	for n, cj := range conjuncts {
		switch e := cj.(type) {
		case BinaryExpr:
			switch e.Op {
			case ">", ">=":
				bound(e.L, e.R, true, e.Op == ">=", false, at[n])
				bound(e.R, e.L, false, e.Op == ">=", false, at[n])
			case "<", "<=":
				bound(e.L, e.R, false, e.Op == "<=", false, at[n])
				bound(e.R, e.L, true, e.Op == "<=", false, at[n])
			}
		case BetweenExpr:
			if !e.Not {
				bound(e.X, e.Lo, true, true, false, at[n])
				bound(e.X, e.Hi, false, true, false, at[n])
			}
		case IsNullExpr:
			if e.Not {
				bound(e.X, notNullBound, true, true, true, at[n])
			}
		}
	}
	return plans
}

// maxSeekKeys bounds how many equalities one seek weighs against each other.
const maxSeekKeys = 8

// columnSeekPlan is the seek on "colExpr = keyExpr" over a column some
// candidate leads on, keyExpr constant for the scan. The INTEGER PRIMARY KEY is
// the rowid's: stored NULL, no column index holds it.
func columnSeekPlan(c *compiler, s joinSource, cands []indexSeekCandidate, be BinaryExpr, colExpr, keyExpr Expr) (*indexSeekPlan, bool) {
	colIdx, ok := scopeColumnIndex(c, s, colExpr)
	if !ok || colIdx == s.tbl.ipkIndex || !isSeekKeyCandidate(keyExpr) && !isOuterSeekExpr(c, keyExpr) {
		return nil, false
	}
	plan, ok := planForColumn(c, cands, colIdx, colExpr, keyExpr)
	if !ok || !outerSeekCollationAgrees(c, be, plan) {
		return nil, false
	}
	plan.is = be.Op == "IS"
	return plan, true
}

// columnInSeekPlan is columnSeekPlan for "colExpr IN (list)" over literals
// and bound parameters (isSeekInList): the key is the list, each value taking
// the IN's affinity, which is the column's own, and its rows each value's.
func columnInSeekPlan(c *compiler, s joinSource, cands []indexSeekCandidate, in InExpr) (*indexSeekPlan, bool) {
	colIdx, ok := scopeColumnIndex(c, s, in.X)
	if !ok || colIdx == s.tbl.ipkIndex || !isSeekInList(in) {
		return nil, false
	}
	plan, ok := planForColumn(c, cands, colIdx, in.X, in.List[0])
	if !ok {
		return nil, false
	}
	plan.aff, plan.keySet = c.inAffinity(in.X), in.List
	return plan, true
}

// isOuterSeekKey reports a seek key that is a column of an ENCLOSING query --
// "SELECT 1 FROM u WHERE u.y = t.b" inside a correlated subquery -- which is as
// constant for one run of this program as a literal: C codes it before the
// loop from the outer cursor and seeks the index with it (codeEqualityTerm,
// wherecode.c). The key is evaluated before the Rewind, when that outer row is
// the current one. A name this FROM clause resolves is a join, not a key.
func isOuterSeekKey(c *compiler, e Expr) bool {
	ce, ok := e.(ColumnExpr)
	if !ok || ce.Schema != "" || ce.UsingRepr || ce.UsingPinned || ce.FallbackLiteral != nil {
		return false
	}
	if c.outer == nil && c.rowOuter == nil && len(c.regScopes) == 0 {
		return false
	}
	_, _, _, found, _, hard := resolveInScopes(c.scopes, ce, c.pager)
	return hard == nil && !found
}

// isOuterSeekExpr reports a seek key built from literals, bound parameters and
// enclosing-query columns (isOuterSeekKey) by operators that cannot raise --
// "t.s = CAST(u.w AS TEXT)", "t.s = 's' || u.w" -- which is as constant for one
// run of this program as a bare one: C codes any term whose right side reads
// no table of this loop as the index key (codeEqualityTerm, wherecode.c).
// Arithmetic gives NULL on a zero divisor and REAL on overflow, so evaluating
// it once ahead of the scan raises nothing the scan would not.
func isOuterSeekExpr(c *compiler, e Expr) bool {
	switch x := e.(type) {
	case LiteralExpr, ParamExpr:
		return true
	case ColumnExpr:
		return isOuterSeekKey(c, x)
	case CastExpr:
		return isOuterSeekExpr(c, x.X)
	case CollateExpr:
		return isOuterSeekExpr(c, x.X)
	case UnaryExpr:
		return x.Op != "NOT" && isOuterSeekExpr(c, x.X)
	case BinaryExpr:
		switch x.Op {
		case "||", "+", "-", "*", "/", "%":
			return x.row == nil && isOuterSeekExpr(c, x.L) && isOuterSeekExpr(c, x.R)
		}
	}
	return false
}

// outerSeekCollationAgrees: a literal key contributes no collation, so the
// equality compares under the column's own, which secondaryIndexSeekCandidates
// matched to the index. A column key can bring its own: "t.b = u.y" compares
// under t.b's declared sequence (sqlite3BinaryCompareCollSeq takes the left
// operand's, expr.c:424), and a seek of u.y's BINARY index under a NOCASE
// comparison would miss rows. Such a seek is not taken.
func outerSeekCollationAgrees(c *compiler, be BinaryExpr, plan *indexSeekPlan) bool {
	if isSeekKeyCandidate(be.L) || isSeekKeyCandidate(be.R) {
		return true
	}
	return equalFoldName(effectiveCollation(resolveCompareCollation(c.affCtx(), be.L, be.R)), effectiveCollation(plan.coll))
}

// automaticSeeksOffForTest turns automaticSeekCandidates off, so a test can
// run the same SQL with and without them. indexSeeksOffForTest turns every
// constant-key index seek off.
var automaticSeeksOffForTest, indexSeeksOffForTest bool

// automaticSeekCandidates is C's automatic index (where.c's AUTOINDEX), for
// free: every plain column with no SQL index of its own already has one, the
// equality index each segment keeps per column, which SeekIndexRowidsSegments
// answers the seek from. C builds a transient b-tree to get the same lookup;
// this offers the column as a candidate with no index root, which the segment
// seek never reads. The collation is the column's declared one, as for an
// indexed column, so the same checks hold; a column the segments cannot index
// declines at run time to the scan.
func automaticSeekCandidates(cols []columnInfo, have []indexSeekCandidate) []indexSeekCandidate {
	var out []indexSeekCandidate
	for i, c := range cols {
		if c.IsGenerated() || c.Hidden || c.IsRowidAlias {
			continue
		}
		indexed := false
		for _, h := range have {
			if h.leadingCol == i {
				indexed = true
				break
			}
		}
		if !indexed {
			out = append(out, indexSeekCandidate{leadingCol: i, coll: effectiveCollation(c.Collation)})
		}
	}
	return out
}

// planForColumn builds an indexSeekPlan if some candidate index leads with
// table column colIdx. colExpr/keyExpr are the equality's column and key
// operands (in that logical role, regardless of textual order); the affinity is
// computed from them exactly as the comparison opcode would (comparisonAffinity),
// so the runtime
// probe coercion reproduces the comparison. The candidate's collation was
// already verified (in secondaryIndexSeekCandidates) to equal the column's
// declared collation, which is the collation resolveCompareCollation gives this
// equality (the key is a bare literal/parameter, contributing no collation of
// its own), so the b-tree ordering and the equality agree.
func planForColumn(c *compiler, cands []indexSeekCandidate, colIdx int, colExpr, keyExpr Expr) (*indexSeekPlan, bool) {
	for _, cd := range cands {
		if cd.leadingCol != colIdx {
			continue
		}
		return &indexSeekPlan{
			root:       cd.root,
			keyExpr:    keyExpr,
			aff:        comparisonAffinity(c.affCtx(), colExpr, keyExpr),
			coll:       cd.coll,
			leadingCol: cd.leadingCol,
			index:      cd.name,
		}, true
	}
	return nil, false
}

// scopeColumnIndex reports whether e is a bare reference to a REAL column of
// source s (not its rowid pseudo-column, not an expression), returning that
// column's index into s.tbl.cols. Resolution reuses the compiler's own
// resolveInScopes so the column-vs-rowid and qualifier rules match the rest of
// the compile exactly; a rowid reference (isRowid), an ambiguous/failed
// resolution, a USING-representative reference, a schema-qualified reference, or
// a column resolving to a DIFFERENT cursor is declined. A coalesce-fallback
// reference is likewise declined (single-table plain scans never produce one,
// but guarding keeps this from ever mis-seeking a RIGHT/FULL-join column).
func scopeColumnIndex(c *compiler, s joinSource, e Expr) (int, bool) {
	ce, ok := e.(ColumnExpr)
	if !ok || ce.UsingRepr || ce.Schema != "" {
		return 0, false
	}
	cursor, colIdx, isRowid, found, fb, hard := resolveInScopes(c.scopes, ce, c.pager)
	if hard != nil || !found || isRowid || fb.has || cursor != s.scope.cursor {
		return 0, false
	}
	return colIdx, true
}

// literalIntInstr builds the instruction that loads the int64 constant v into
// reg, using the same small-vs-wide encoding compileLiteral uses for an
// INTEGER literal (OpInteger for anything fitting a signed 32-bit immediate,
// OpInt64 otherwise).
func literalIntInstr(v int64, reg int) Instruction {
	if v >= math.MinInt32 && v <= math.MaxInt32 {
		return Instruction{Op: OpInteger, P1: int(v), P2: reg}
	}
	return Instruction{Op: OpInt64, P2: reg, P4: v}
}

// firstRowDependsOnOrder reports whether another arrival order of rows could
// put a different row first: some row is not byte-identical to the first.
// joinHasRightOuter: a RIGHT or FULL join runs in literal FROM order, which
// the ported planner does not plan and the join executor already reproduces.
func joinHasRightOuter(srcs []joinSource) bool {
	for i := range srcs {
		if srcs[i].rightOuter {
			return true
		}
	}
	return false
}

// firstRowUnproven is whether the first of rows, sub's result, could be
// another row in C's order (Program.OrderUnproven). A scalar compound checked
// its arms as it ran them (compoundProgram.firstRow).
func firstRowUnproven(sub *Program, rows [][]Value) bool {
	return sub.OrderUnproven && (sub.Compound == nil || !sub.Compound.firstRow) && firstRowDependsOnOrder(rows)
}

func firstRowDependsOnOrder(rows [][]Value) bool {
	for _, r := range rows[min(1, len(rows)):] {
		if len(r) != len(rows[0]) {
			return true
		}
		for i := range r {
			if !valuesIdentical(r[i], rows[0][i]) {
				return true
			}
		}
	}
	return false
}

// segPeepholesOffForTest compiles every scan as the plain VDBE loop, with no
// segment fast path recognised -- the reference a differential test compares
// the fast paths against, over the same rows. A session's plan cache
// keeps what it compiled, so a test sets this before opening the session it
// wants the reference from.
var segPeepholesOffForTest bool
