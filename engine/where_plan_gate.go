package engine

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync/atomic"
)

// markWherePlanEligibility decides, once per resolved FROM clause, whether the
// ported SQLite planner (wherePlanOrder) chooses the loop order and each level's
// access path. It is the only place joinSource.wherePlanOK is set; paths that
// skip it keep this package's own order. It also runs the planner and stashes
// the verdict on each source as an autoIndexKey, because the planner needs the
// statement's ORDER BY / GROUP BY / DISTINCT choice (wherePlanSortCtlFor), which
// computeExecOrder cannot see.
//
// Each decline names a part of where.c not reproduced:
//
//   - a nested compile (nQueryLoop is not 0, so the seed path differs);
//   - anything but a plain local rowid base table (subqueries, CTEs, views,
//     vtabs and WITHOUT ROWID take other arms, and subqueries may be flattened);
//   - a RIGHT/FULL join (pinned to FROM order anyway);
//   - a table of 63+ columns (colUsed folds them onto one bit);
//   - a compound SELECT (its ORDER BY belongs to the compound);
//   - whatever wherePlanTermsFrom, wherePlanHasRangeRewrite or
//     wherePlanSortCtlFor refuse.
//
// sqlite_stat1 is loaded and priced as C does (where_plan_stat1.go); stat4 is not
// compiled into the oracle. More than three FROM items, tables declaring
// generated columns (colUsedBitsFor floods only for a reference to one), indexes
// on joined tables, and rowid references are all handled.
func markWherePlanEligibility(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) {
	if p == nil || c == nil || stmt == nil {
		return
	}
	reduceRightJoin(srcs, stmt)
	defer func() {
		if len(srcs) > 1 && stmt.Distinct {
			srcs[0].groupOrderSat, srcs[0].distinctGroupSorter = wherePlanDistinctGroup(p, c, srcs, stmt)
		}
	}()
	// sqlite3ProcessJoin folds every ON clause into the WHERE during name resolution
	// (select.c:655-658), and name lookup walks the whole FROM list (resolve.c:346),
	// so an INNER join's ON may name a later item (distinct2.test: "... JOIN t102 AS
	// t4 ON (t2.i0 IN t102) ... JOIN t102 AS t2 ..."). So onToWhere is set for plain
	// INNER joins here, before and regardless of the solver gate below;
	// planJoinPushdown buckets the conjunct at the depth binding its tables. Outer
	// joins keep their ON at their own level (NULL-extension semantics).
	//
	// Not when a join group or RIGHT/FULL join is in the FROM: buildJoinPlan and
	// planJoinPushdown then stop moving ON clauses, and emitJoinLevel would skip
	// testing an ON it believes moved, dropping a join condition.
	groupOrRightOuter := groupPresent(srcs)
	if !groupOrRightOuter {
		for _, s := range srcs {
			if s.rightOuter {
				groupOrRightOuter = true
				break
			}
		}
	}
	if !groupOrRightOuter {
		// An ON referencing the UPDATE ... FROM target (joinSource.updateTarget) must
		// never resolve: C detaches the target before resolving (update.c:222-230). So it
		// keeps the narrow position-scoped compileOn path, which cannot see the target
		// (TestOnClauseUpdateFromTargetRefStaysDeclined).
		var scopes []tableScope
		for i := range srcs {
			if srcs[i].on == nil || srcs[i].left || srcs[i].rightOuter {
				continue
			}
			if scopes == nil {
				scopes = tableScopesOf(srcs)
			}
			refs := map[int]bool{}
			collectTableRefs(srcs[i].on, scopes, refs)
			refsTarget := false
			for r := range refs {
				if r >= 0 && r < len(srcs) && srcs[r].updateTarget {
					refsTarget = true
					break
				}
			}
			if !refsTarget {
				srcs[i].onToWhere = true
			}
		}
	}
	if ej, applies, ok := wherePlanExistsToJoin(p, c, srcs, stmt); applies {
		if ok {
			markWherePlanExistsEligibility(p, c, srcs, stmt, ej)
		}
		return
	}
	if len(srcs) == 1 {
		markWherePlanIndexEligibility(p, c, srcs, stmt)
		return
	}
	markWherePlanJoin(p, c, srcs, stmt)
}

// markWherePlanJoin is markWherePlanEligibility's verdict for a FROM clause of
// several items, under the ORDER BY, GROUP BY and DISTINCT of stmt: the
// statement itself, or the sub-select a window query's FROM clause moves into
// (windowSubSelectStmt). It reports whether the planner decided.
func markWherePlanJoin(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) bool {
	markRightJoinGroupVerdict(srcs, stmt)
	if !wherePlanMultiTableSources(p, c, srcs, stmt) {
		return false
	}

	scopes := tableScopesOf(srcs)
	wherePlanBindOuter(c, scopes)
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		jts[i] = joinedTable{tbl: srcs[i].tbl}
	}

	// colUsed is stashed on every source BEFORE the plan is attempted, not only
	// on the path that reaches wherePlanOK: it is what findJoinIndexSeek
	// (vdbe_join_seek.go) needs to price rival indexes leading with the same
	// column -- a question that arises precisely on the FROM clauses this
	// function goes on to decline.
	colUsed, colUsedOK := wherePlanColUsed(p, c, jts, scopes, srcs, stmt)
	for i := range srcs {
		srcs[i].colUsedOK = colUsedOK
		if colUsedOK {
			srcs[i].colUsed = colUsed[i]
		}
	}

	order, keys, planNRow, ok := wherePlanMultiTableOrder(p, c, srcs, stmt)
	if !ok {
		order, keys, planNRow, ok = wherePlanDistinctGroupPinned(p, c, srcs, stmt)
	}
	var g *SelectStmt
	if !ok {
		g = distinctGroupStmt(p, srcs, stmt)
	}
	if g != nil {
		// The join runs as it would unplanned; only the survivor is the
		// loop's.
		if gOrder, gKeys, _, gok := wherePlanMultiTableOrder(p, c, srcs, g); gok {
			srcs[0].distinctBest = distinctJoinRank(p, srcs, g, gOrder, gKeys)
			srcs[0].distinctUndecided = srcs[0].distinctBest == nil && !g.distinctNearAlike
		}
	}
	if !ok {
		return false
	}
	for level, iTab := range order {
		if keys[level] != nil && keys[level].multiOr != nil && srcs[iTab].updateTarget {
			// UPDATE ... FROM's own target is scanned through a WRITE cursor,
			// whose rows OpMultiOrSort does not own. Declined rather than
			// reordered by a path that has never seen one.
			return false
		}
	}
	// See markWherePlanIndexEligibility's identical stash: compileScanPlain/
	// compileScanSorted read this to bump c.nQueryLoop around their own body.
	c.planNRow, c.planNRowOK = planNRow, c.outer == nil || c.nQueryLoopKnown
	// OUTER JOIN STRENGTH REDUCTION (select.c tag-select-0220). The PLAN was
	// already computed under it -- wherePlanMultiTableOrder applies it to its own
	// local view, since which items are JT_OUTER is an input to whereLoopAddAll's
	// barrier accumulator -- and it is applied to the SOURCES only now, on the
	// path that actually accepts. Doing it earlier would rewrite the FROM clause
	// of statements the port then declined, which is not this gate's to do:
	// applyRiskyCollationOrPlan (collation_or_plan.go) reads srcs[1].left and
	// serves a shape it would otherwise decline.
	wherePlanReduceOuterJoins(jts, scopes, srcs, stmt.Where)

	// PRAGMA automatic_index (whereLoopAddBtree's SQLITE_AutoIndex guard), read here
	// where the pager is and carried on every item. With it off the solver is still
	// exact, with one fewer access method.
	noAutoIdx := !p.AutomaticIndex()
	for level, iTab := range order {
		k := keys[level]
		if k == nil {
			// "This level is the plain ascending-rowid table scan" -- the order
			// this engine already produces, so there is nothing to permute. It
			// still has to be a non-nil verdict, because that is the channel the
			// LEVEL travels on.
			k = &autoIndexKey{}
		}
		k.level = level
		srcs[iTab].idxOrderKey = k
		srcs[iTab].groupsKnown, srcs[iTab].groupsSorted = true, k.groupsSorted
		srcs[iTab].groupOrderSat, srcs[iTab].pathOrderSat = k.groupOrderSat, k.pathOrderSat
		srcs[iTab].nOBSat = k.nOBSat
		srcs[iTab].groupSorter = k.groupSorter
		srcs[iTab].pinConverts, srcs[iTab].pinConvOB, srcs[iTab].pinDistinct = k.pinConverts, k.pinConvOB, k.pinDistinct
	}
	for level, iTab := range order {
		if keys[level] != nil && keys[level].rjSweep != nil {
			srcs[iTab].rjSweepKey = keys[level].rjSweep
		}
	}
	for i := range srcs {
		srcs[i].wherePlanOK = true
		srcs[i].noAutoIndex = noAutoIdx
		// sqlite3ProcessJoin's move: an INNER join's ON clause becomes an
		// ordinary WHERE term, tested wherever every table it names is bound, so
		// the planner may bind this item before a table its own ON references.
		// An OUTER join's ON is deliberately NOT moved here -- see
		// joinSource.onToWhere and this file's outer-join note.
		if srcs[i].on != nil && !srcs[i].left && !srcs[i].rightOuter {
			srcs[i].onToWhere = true
		}
	}
	return true
}

// wherePlanMultiTableSources is the per-SOURCE half of the gate above: the
// statement-shape declines that do not depend on the WHERE clause. Split out so
// markWherePlanEligibility can stash colUsed after them and before the plan.
func wherePlanMultiTableSources(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) bool {
	return wherePlanMultiTableSourcesWith(p, c, srcs, stmt, nil)
}

// wherePlanDerivedItem is what the planner knows of a FROM-clause subquery it
// is allowed to place (markCoroutineReruns): the row estimate sqlite3Select
// leaves in pItem->pSTab->nRowLogEst (select.c:8068, :8127) and whether the
// subquery is correlated.
type wherePlanDerivedItem struct {
	nRow       logEst
	correlated bool
	subOB      []whereSubOB
	coroutine  bool
}

func wherePlanMultiTableSourcesWith(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt, der map[int]wherePlanDerivedItem) bool {
	if r := rightJoinItem(srcs); r == -2 || (r >= 0 && !rightJoinPlannable(srcs, stmt)) {
		return false
	}
	if len(srcs) < 2 || len(srcs) > 64 {
		// 64 is BMS: sqlite3WhereBegin refuses a longer FROM clause outright.
		// See wherePlanOrder.
		return false
	}
	// A trigger body's or a register-backed row's names plan as constants
	// (wherePlanBoundOuter); a live enclosing ROW (rowOuter) is a compile done
	// fresh for one row, whose nQueryLoop nothing here knows.
	if c.rowOuter != nil {
		return false
	}
	if len(stmt.Compound) > 0 || len(stmt.From) != len(srcs) {
		return false
	}
	for i := range stmt.From {
		// A parenthesized join GROUP is an atomic relation to computeExecOrder
		// (join.go), which answers literal FROM order for one and never consults
		// this port at all -- so claiming to have decided the order would be a
		// claim about an order nothing here produced. It also breaks the
		// positional stmt.From[i] <-> srcs[i] alignment the INDEXED BY / NOT
		// INDEXED lookup below depends on.
		if stmt.From[i].GroupLen > 0 {
			return false
		}
	}
	for i := range srcs {
		s := &srcs[i]
		if _, ok := der[i]; ok {
			if (s.derived == nil && s.cteItem == nil) || s.rightOuter || s.tbl == nil || len(s.tbl.cols) >= 63 {
				return false
			}
			continue
		}
		if s.vtabItem != nil {
			// A module whose xBestIndex is ported (wherePlanVtabItem):
			// generate_series in any plan, json_each and json_tree in a
			// subquery-admitting one (markCoroutineReruns).
			if vt, ok := wherePlanVtabItem(p, *s); ok && (der != nil || vt.series) {
				continue
			}
			return false
		}
		// Every other virtual-table source is excluded from this solver. For an fts MATCH
		// correlated to another item, C forces the vtab after that item through costs
		// (where.c:4390; fts3.c:1636's 1e50; fts5_main.c:657's SQLITE_CONSTRAINT). With
		// exactly two items that is the whole question, handled outside this solver by
		// ftsMatchForcedOrder (used by computeExecOrder and anchorLoopOrderProvable).
		// With three or more, the other items' order is a cost tie this does not model.
		//
		// WITHOUT ROWID tables are allowed: their probe chain is their own indexes and
		// the PRIMARY KEY index (where.c:4034, wherePlanWithoutRowidIndexList), and the
		// winner's key orders the rows this engine scans.
		if s.derived != nil || s.vtabItem != nil || s.cteItem != nil ||
			s.catalogScope != scopeAny ||
			s.tbl == nil || (s.dbIdx != 0 && !p.dbIdxIsTemp(s.dbIdx)) {
			return false
		}
		// colUsed folds every column at or past bit 63 onto that one bit
		// (resolve.c:196-198's "if(n>=BMS) n=BMS-1"), which this port does not
		// reproduce -- see wherePlanColUsed. A table merely DECLARING a
		// generated column is no longer excluded here: colUsedBitsFor
		// (wherePlanColUsed) reproduces sqlite3ExprColUsed's actual gate,
		// which floods colUsed only when a reference NAMES that specific
		// generated column (resolve.c:176-198), not for every table that
		// happens to have one.
		if len(s.tbl.cols) >= 63 {
			return false
		}
	}
	return true
}

// wherePlanMultiTableOrder runs the ported planner over a resolved multi-table
// FROM clause and answers the nesting order plus the b-tree each level is walked
// through. It never mutates srcs, so wherePlanIndexOrderDecided can ask the
// SAME question the codegen answers without side effects.
// nRow is wherePlanResult.nRow for the whole multi-table plan, meaningless
// when ok is false. See wherePlanOrder's identical return.
func wherePlanMultiTableOrder(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) ([]int, []*autoIndexKey, logEst, bool) {
	return wherePlanMultiTableOrderIn(p, c, srcs, stmt, nil, nil, nil)
}

// wherePlanMultiTableOrderWith is wherePlanMultiTableOrder with the subqueries
// in der admitted as items, and autoLevels (when non-nil) told which levels an
// automatic index won.
func wherePlanMultiTableOrderWith(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt,
	der map[int]wherePlanDerivedItem, autoLevels *[]bool) ([]int, []*autoIndexKey, logEst, bool) {
	return wherePlanMultiTableOrderIn(p, c, srcs, stmt, der, autoLevels, nil)
}

// wherePlanMultiTableOrderIn is wherePlanMultiTableOrderWith that also tells
// orIn (when non-nil) which ORs the plan seeks through their virtual IN. With
// C's nQueryLoop unknown that is not asked, and the plan is declined.
func wherePlanMultiTableOrderIn(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt,
	der map[int]wherePlanDerivedItem, autoLevels *[]bool, orIn *[]whereOrInDriven) ([]int, []*autoIndexKey, logEst, bool) {
	if p == nil || c == nil || stmt == nil {
		return nil, nil, 0, false
	}
	if !wherePlanMultiTableSourcesWith(p, c, srcs, stmt, der) {
		return nil, nil, 0, false
	}
	scopes := tableScopesOf(srcs)
	stmt = wherePlanAliasWhere(stmt, scopes)
	// The IN shapes sqlite3FindInIndex resolves to something other than an
	// ephemeral sorted set -- see wherePlanHasRangeRewrite.
	conjuncts := splitTopLevelAnd(stmt.Where)
	for i := range srcs {
		conjuncts = append(conjuncts, splitTopLevelAnd(srcs[i].on)...)
	}
	for _, cj := range conjuncts {
		if wherePlanHasRangeRewrite(cj) {
			return nil, nil, 0, false
		}
	}

	wherePlanBindOuter(c, scopes)
	// An ON naming a later FROM item is rejected by C (selectCheckOnClausesExpr,
	// select.c:7409-7455) only when that ON is an outer join's, or an inner join's
	// while the FROM has a RIGHT/FULL join anywhere (select.c:7403). Otherwise it is
	// valid ("SELECT * FROM t0 JOIN t1 ON (t2.x NOTNULL) LEFT JOIN t2 ON 0"), and
	// onToWhere makes it safe by evaluating it once the referenced table is bound.
	//
	// A reference to the UPDATE ... FROM target is declined unconditionally, as C
	// detaches the target before resolving (update.c:222-230). hasRightJoin is always
	// false here today (rightOuter sources are excluded earlier) but is computed to
	// match C's rule.
	hasRightJoin := false
	for i := range srcs {
		if srcs[i].rightOuter {
			hasRightJoin = true
			break
		}
	}
	for i := range srcs {
		if srcs[i].on == nil {
			continue
		}
		refs := map[int]bool{}
		collectTableRefs(srcs[i].on, scopes, refs)
		for r := range refs {
			if r <= i {
				continue
			}
			if srcs[r].updateTarget || srcs[i].left || srcs[i].rightOuter || hasRightJoin {
				return nil, nil, 0, false
			}
		}
	}
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		jts[i] = joinedTable{tbl: srcs[i].tbl}
	}
	// select.c runs its OUTER JOIN STRENGTH REDUCTION before the planner, so the
	// plan is computed over the REDUCED join types. Only the local view is
	// reduced here; markWherePlanEligibility applies it to the sources once the
	// plan has succeeded.
	reduced := wherePlanOuterJoinsReduced(jts, scopes, srcs, stmt.Where)
	for i := range srcs {
		left := srcs[i].left && !reduced[i]
		jts[i] = joinedTable{
			tbl: srcs[i].tbl, on: srcs[i].on,
			left: left, rightOuter: srcs[i].rightOuter,
			onToWhere: srcs[i].on != nil && !left && !srcs[i].rightOuter,
		}
	}
	// colUsed. An INEXACT one is not automatically a decline: colUsed decides
	// whether a REAL index is covering (whereLoopAddBtree's "m = pSrc->colUsed &
	// pProbe->colNotIdxed"), and it decides the extra key columns
	// constructAutomaticIndex appends -- but with no real index anywhere the
	// first use is unreachable, and the second costs only the automatic index's
	// KEY, which wherePlanAutoIndexKey then declines to reproduce, leaving that
	// level's pre-port scan order. That is exactly what this gate did before it
	// planned anything.
	colUsed, colUsedOK := wherePlanColUsed(p, c, jts, scopes, srcs, stmt)
	pWhere, pJts, ok := wherePlanPropagateConstants(jts, scopes, stmt.Where)
	if !ok {
		return nil, nil, 0, false
	}
	terms, ok := wherePlanTermsFrom(pJts, scopes, pWhere)
	if !ok {
		return nil, nil, 0, false
	}
	sortCtl, ok := wherePlanSortCtlForOpt(jts, scopes, stmt, true)
	if !ok {
		return nil, nil, 0, false
	}

	items := make([]whereItem, len(srcs))
	for i := range srcs {
		if srcs[i].vtabItem != nil {
			vt, ok := wherePlanVtabItem(p, srcs[i])
			if !ok || srcs[i].left || srcs[i].rightOuter {
				return nil, nil, 0, false
			}
			mask := whereMask(1) << uint(i)
			for ti := range terms {
				t := &terms[ti]
				if t.orInfo != nil && t.orInfo.indexable&mask != 0 {
					// whereLoopAddOr over a virtual table is not followed.
					return nil, nil, 0, false
				}
				if t.cursor == i && (slices.Contains(vt.hidden, t.column) || vt.series && t.op&woIn != 0) {
					// A WHERE constraint on the module's hidden input is one
					// more xBestIndex constraint; not followed. seriesBestIndex
					// also takes one on its value, at no change of cost, so
					// the loop without it (no more prerequisites, the same
					// cost) is the one whereLoopFindLesser keeps; but an IN
					// it takes clears orderByConsumed and has
					// whereLoopAddVirtual call it again, not followed.
					return nil, nil, 0, false
				}
			}
			// sqlite3WhereTabFuncArgs: "hidden = +argument" for each argument,
			// in order (whereexpr.c). The module's plan uses all of them
			// (jsonEachBestIndex: argvIndex 1 and 2). An argument naming a
			// column of another item has that item in its prereqRight (the
			// unary plus keeps exprAnalyze from making a commuted copy), and
			// jsonEachBestIndex rejects a plan where it is not usable, so
			// whereLoopAddVirtual's only loop requires it.
			for k, a := range srcs[i].vtabItem.TableFuncArgs {
				refs := map[int]bool{}
				collectTableRefs(a, scopes, refs)
				var right whereMask
				for r := range refs {
					if r == i {
						return nil, nil, 0, false
					}
					right |= whereMask(1) << uint(r)
				}
				terms = append(terms, whereIdxTerm{op: woEq, cursor: i, column: vt.hidden[k], rCursor: -1, rColumn: -1,
					prereqAll: mask | right, prereqRight: right, parent: -1, virt: true, vtabArg: true, truthProb: 1})
			}
			// jsonEachBestIndex with the JSON argument: estimatedCost 1.0
			// (sqlite3LogEstFromDouble: 0), estimatedRows left at 25
			// (whereLoopAddVirtualOne's default, sqlite3LogEst(25) = 46).
			items[i] = whereItem{
				cross: srcs[i].cross, fromExists: scopes[i].fromExists,
				cols: srcs[i].tbl.cols, tabName: "\x00vtab" + itoaSmall(i),
				colUsedOK: colUsedOK, ipkIndex: -1, szTabRow: 1,
				vtab: true, vtabRun: 0, vtabOut: 46,
			}
			if vt.series {
				ordered, ok := seriesOrderConsumed(sortCtl, i, len(srcs[i].vtabItem.TableFuncArgs))
				if !ok {
					return nil, nil, 0, false
				}
				it := &items[i]
				it.vtabRun, it.vtabOut = seriesBestIndexCost(len(srcs[i].vtabItem.TableFuncArgs))
				it.vtabSeries, it.vtabOrdered = true, ordered
			}
			continue
		}
		if d, ok := der[i]; ok {
			// A subquery's table (sqlite3ResultSetOfSelect): no index but the
			// fake sPk, szTabRow 1 ("any non-zero value works", select.c:2432),
			// nRowLogEst the subquery's nSelectRow.
			items[i] = whereItem{
				outer: jts[i].left || jts[i].rightOuter, cross: srcs[i].cross, fromExists: scopes[i].fromExists,
				cols: srcs[i].tbl.cols, tabName: "\x00subquery" + itoaSmall(i),
				colUsedOK: colUsedOK, ipkIndex: -1, szTabRow: 1,
				idxs: []whereIndexInfo{{
					name: "sqlite_rowid", aiColumn: wherePkColumn, azColl: wherePkColl,
					aSortOrder: wherePkSortOrder, nKeyCol: 1, aiRowLogEst: []logEst{d.nRow, 0},
					szIdxRow: 3, onError: true, ipk: true,
				}},
				nRowLogEst: d.nRow, nRowLogEstSet: true,
				ephemeral: true, correlated: d.correlated,
				subOB: d.subOB, coroutine: d.coroutine,
			}
			if colUsedOK {
				items[i].colUsed = colUsed[i]
			}
			continue
		}
		// stmt, not nil: a pure expression index is source-generic, and a partial index
		// is chained with its condition, whereUsablePartialIndex checking it against the
		// terms (ON clauses included), as in C (where_plan_partial.go).
		idxs, szTabRow, iok := wherePlanPartialIndexList(p, srcs[i].tbl, srcs[i].scope.tableName,
			stmt.From[i].IndexedBy, stmt.From[i].NotIndexed, stmt)
		if !iok || len(idxs) == 0 {
			return nil, nil, 0, false
		}
		if !wherePlanExprIndexCover(jts, scopes, stmt, i, idxs, c.onePassPlan) {
			return nil, nil, 0, false
		}
		nRowLogEst, szTabRow := wherePlanItemStats(p.forDB(srcs[i].dbIdx), srcs[i].tbl, idxs, szTabRow)
		if !colUsedOK && len(idxs) > 1 {
			// idxs[0] is the fake sPk, so len > 1 means this item has a REAL
			// index whose covering test colUsed answers. Then an inexact one is
			// a decline after all. So does a WITHOUT ROWID table's second
			// index (wherePlanWithoutRowidIndexList); its PRIMARY KEY index
			// alone is unconditionally covering (build.c:2435), so
			// whereLoopAddBtree's "m = pSrc->colUsed & pProbe->colNotIdxed"
			// (where.c:4194) never reads colUsed for it.
			return nil, nil, 0, false
		}
		items[i] = whereItem{
			outer: jts[i].left || jts[i].rightOuter, cross: srcs[i].cross, fromExists: scopes[i].fromExists,
			right: srcs[i].rightOuter, ltorj: i < rightJoinItem(srcs),
			cols: srcs[i].tbl.cols, tabName: r33sFoldIdent(srcs[i].tbl.name),
			colUsedOK: colUsedOK, noRowid: srcs[i].tbl.withoutRowid,
			ipkIndex: srcs[i].tbl.ipkIndex, szTabRow: szTabRow, idxs: idxs,
			nRowLogEst: nRowLogEst, nRowLogEstSet: true,
			indexedBy: stmt.From[i].IndexedBy != "", notIndexed: stmt.From[i].NotIndexed,
		}
		if colUsedOK {
			items[i].colUsed = colUsed[i]
		}
	}

	in := wherePlanInput{
		items: items, terms: terms, sort: sortCtl,
		noAutoIndex: !p.AutomaticIndex(), nQueryLoop: c.nQueryLoop,
		reverseOrder: p.ReverseUnorderedSelects(), autoLevels: autoLevels, orIn: orIn,
	}
	var order []int
	var keys []*autoIndexKey
	var planNRow logEst
	if c.outer != nil && !c.nQueryLoopKnown {
		if orIn != nil {
			return nil, nil, 0, false
		}
		// C's nQueryLoop here is not known -- see wherePlanSeedInvariant, which
		// the single-table path shares: the join is taken only if every seed
		// orders and walks it the same way.
		order, keys, ok = wherePlanSeedInvariantOrder(in)
	} else {
		order, keys, planNRow, ok = wherePlanOrder(in)
	}
	if !ok || !onClausesStayInScope(jts, scopes, order) {
		return nil, nil, 0, false
	}
	// PRAGMA reverse_unordered_selects: whereReverseScanOrder (where.c:6727) flips
	// every item's direction when there is no pOrderBy (where.c:7126), after the
	// solver, so only directions change. sortCtl is read after plan() settles
	// pOrderBy. Its exception, a MATERIALIZED CTE whose body is ordered, clears
	// the bit of the CTE's place in the FROM clause, which wherecode.c reads as
	// the loop at that level ("bRev = (pWInfo->revMask>>iLevel)&1"). A
	// co-routine's rows come as its body makes them, unless an automatic
	// index holds them.
	if p.ReverseUnorderedSelects() && sortCtl.nOrderBy() == 0 {
		for i := range keys {
			if keys[i] != nil && keys[i].multiOr != nil {
				// The case-5 arm reads no bRev of its own; its sub-scans were
				// reversed where they were planned (wherePlanJoinMultiOrKey).
				continue
			}
			if whereReverseKeepsM10d(&srcs[i]) || der[order[i]].coroutine && (keys[i] == nil || len(keys[i].cols) == 0) {
				continue
			}
			keys[i] = whereReversedScanKey(keys[i])
		}
	}
	// A RIGHT/FULL join's unmatched rows come from a sweep with a plan of its
	// own, carried on its level's key; without it the order is not decided.
	if rj := rightJoinItem(srcs); rj >= 0 {
		for level, iTab := range order {
			if iTab != level {
				return nil, nil, 0, false // C keeps FROM order across the join
			}
			if iTab == rj && keys[level] != nil && keys[level].multiOr != nil {
				// A WHERE_MULTI_OR loop re-sorts the operand per outer row,
				// which the matched marks the sweep reads do not follow.
				return nil, nil, 0, false
			}
		}
		sweep, sok := rightJoinSweepKey(p, srcs, stmt, rj, items[rj].colUsed, colUsedOK)
		if !sok {
			return nil, nil, 0, false
		}
		if sweep == nil {
			// The rowid scan, spelled out: the main loop may have put the rows
			// in another order.
			sweep = &autoIndexKey{cols: []int{xnRowid}, colls: []string{"BINARY"}, desc: []bool{false}}
		}
		if keys[rj] == nil {
			keys[rj] = &autoIndexKey{}
		}
		keys[rj].rjSweep = sweep
	}
	return order, keys, planNRow, true
}

// reverseKeepsFlattened is whether a subquery, view or CTE of srcs is one C
// flattens, or might, though it is a source of its own here.
func reverseKeepsFlattened(p *ReadOnlyPager, srcs []joinSource, stmt *SelectStmt) bool {
	for i, s := range srcs {
		if s.derived == nil && s.cteItem == nil {
			continue
		}
		if len(stmt.From) != len(srcs) {
			return true
		}
		if flat, certain := p.cFlattens(stmt, stmt.From, i); flat || !certain {
			return true
		}
	}
	return false
}

// wherePlanDerivedReverse is whereReverseScanOrder (where.c:6727) for a FROM
// clause of one subquery or CTE the port does not plan: the table C
// materializes it into is walked backwards, a co-routine's rows come as its
// body makes them. decided is false where which of the two C codes, or
// whether the statement asks an order of its own (pOrderBy), is not known.
func wherePlanDerivedReverse(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) (key *autoIndexKey, decided bool) {
	s := &srcs[0]
	if !p.ReverseUnorderedSelects() || s.derived == nil && s.cteItem == nil || whereReverseKeepsM10d(s) {
		return nil, true
	}
	if len(stmt.From) != 1 || len(stmt.Compound) != 0 || s.tbl == nil {
		return nil, false
	}
	if flat, certain := p.cFlattens(stmt, stmt.From, 0); !certain {
		return nil, false
	} else if flat {
		return nil, true
	}
	if co, certain := p.cCoroutineVerdict(stmt, stmt.From, 0, cPushDownFree(stmt, srcs)); !certain {
		return nil, false
	} else if co {
		return nil, true
	}
	if !stmt.winSubSelect && cHasWindow(stmt) {
		// The sub-select sqlite3WindowRewrite moves a CTE C materializes
		// into is ordered by the keys of a window (window.c:1011): that order
		// is pOrderBy wherever every window has keys, and the table is walked
		// forwards. Where no window has keys the sub-select asks no order and
		// walks it backwards. Windows of several classes nest a sub-select
		// per class (windowLayout), and only the innermost reads the table.
		all, none := windowsKeyed(stmt)
		var inner *WindowSpec
		if !all && !none {
			var known bool
			if inner, known = windowInnermostSpec(stmt, srcs); !known {
				return nil, false
			}
			k := len(inner.PartitionBy)+len(inner.OrderBy) != 0
			all, none = k, !k
		}
		if s.cteItem == nil || s.cteItem.binding == nil || s.cteItem.binding.m10d != cteM10dYes && !p.windowCTEMaterialized(stmt, srcs, inner) {
			return nil, false
		}
		if none {
			return whereReversedScanKey(nil), true
		}
		return nil, all
	}
	scopes := tableScopesOf(srcs)
	wherePlanBindOuter(c, scopes)
	sort, ok := wherePlanSortCtlFor([]joinedTable{{tbl: s.tbl}}, scopes, stmt)
	if !ok {
		return nil, false
	}
	if sort.nOrderBy() != 0 {
		return nil, true
	}
	return whereReversedScanKey(nil), true
}

// distinctSumWalk reports a whole-table sum, total or avg of DISTINCT values
// whose loop walks an index, which WHERE_DISTINCTBY makes it do to meet the
// values in order. Following the walk sorts the rows, so where the file does
// not store that order (segKeyCoverReady) the loop is left unplanned, the
// rowid scan it was before the planner followed a DISTINCT aggregate, where
// the order can rarely choose which of two equal values survives: the argument is an INTEGER or NUMERIC column, which stores a value
// equal to an INTEGER as that INTEGER, compared under BINARY. Elsewhere C's
// walk decides between 1 and 1.0, or 'a' and 'A' under NOCASE, and is
// followed. The unplanned order is not C's (wherePlanIndexOrderDecided), so
// the accumulator is armed and declines where the order changed its rounding
// or its survivor (orderRiskErr): the affinity keeps -9223372036854775808.0 a
// REAL (sqlite3VdbeIntegerAffinity), beside the equal INTEGER. A MULTI-INDEX
// OR's union is planned.
func distinctSumWalk(srcs []joinSource, stmt *SelectStmt, key *autoIndexKey) bool {
	if key == nil || key.multiOr != nil || len(stmt.GroupBy) != 0 || !wherePlanSingleDistinctAgg(stmt) {
		return false
	}
	call := loneDistinctCall(stmt)
	if call == nil || len(call.Args) != 1 {
		return false
	}
	switch r33sFoldIdent(call.Name) {
	case "sum", "total", "avg":
	default:
		return false
	}
	ce, ok := call.Args[0].(ColumnExpr)
	if !ok || ce.Schema != "" || len(srcs) != 1 || srcs[0].tbl == nil {
		return false
	}
	name := r33sFoldIdent(ce.Name)
	ci, hit := tableScopesOf(srcs)[0].colIndex[name]
	if !hit {
		return isRowidName(name)
	}
	col := srcs[0].tbl.cols[ci]
	return (col.Aff == affInteger || col.Aff == affNumeric) && !col.IsGenerated() &&
		(col.Collation == "" || strings.EqualFold(col.Collation, "BINARY"))
}

// loneDistinctCall is the first DISTINCT call in stmt's select list or
// HAVING, nil for none.
func loneDistinctCall(stmt *SelectStmt) *FuncExpr {
	var call *FuncExpr
	var walk func(Expr)
	walk = func(e Expr) {
		if f, ok := e.(FuncExpr); ok && f.Distinct && call == nil {
			call = &f
		}
		if e != nil && call == nil {
			wherePlanWalkChildren(e, walk)
		}
	}
	for _, sc := range stmt.Columns {
		if !sc.Star {
			walk(sc.Expr)
		}
	}
	walk(stmt.Having)
	return call
}

// distinctArgLeads reports a lone DISTINCT aggregate whose argument, under
// whatever COLLATE, is the column key's walk leads with: the walk meets each
// BINARY value's rows together, so a value identical to the one before is a
// duplicate under any collation, and the accumulator settles the rest
// (segDistinctWalk).
func distinctArgLeads(srcs []joinSource, stmt *SelectStmt, key *autoIndexKey) bool {
	if len(srcs) != 1 || srcs[0].tbl == nil || len(key.cols) == 0 || key.cols[0] < 0 || len(stmt.GroupBy) != 0 || !wherePlanSingleDistinctAgg(stmt) {
		return false
	}
	call := loneDistinctCall(stmt)
	if call == nil || len(call.Args) != 1 {
		return false
	}
	arg, _ := skipCollateOnly(call.Args[0])
	ce, ok := arg.(ColumnExpr)
	if !ok || ce.Schema != "" {
		return false
	}
	sc := tableScopesOf(srcs)[0]
	if ce.Qualifier != "" && !equalFoldName(ce.Qualifier, sc.name) {
		return false
	}
	ci, hit := sc.colIndex[r33sFoldIdent(ce.Name)]
	return hit && ci == key.cols[0]
}

// windowInnermostSpec is the window of the innermost sub-select
// sqlite3WindowRewrite nests for stmt, the one that scans the FROM clause.
// known is false where the nest is not known: an ORDER BY of the statement's
// own, which may copy a window into the sub-select, is not followed.
func windowInnermostSpec(stmt *SelectStmt, srcs []joinSource) (spec *WindowSpec, known bool) {
	if len(stmt.OrderBy) != 0 {
		return nil, false
	}
	plan := &windowPlan{scopes: tableScopesOf(srcs)}
	for _, sc := range stmt.Columns {
		if !sc.Star {
			plan.outs = append(plan.outs, rewriteWindowCalls(sc.Expr, &plan.calls))
		}
	}
	for ci := range plan.calls {
		spec, err := resolveWindowSpec(plan.calls[ci].spec, stmt.Windows, 0)
		if err != nil || spec == nil {
			return nil, false
		}
		plan.calls[ci].spec = spec
	}
	lay := windowLayoutOf(plan)
	if !lay.ok || lay.n == 0 || len(lay.heads) != lay.n {
		return nil, false
	}
	return lay.heads[lay.n-1].spec, true
}

// windowCTEMaterialized is whether C codes the one FROM item of window query
// stmt, a CTE, as a table of its own: it is flattened into neither the
// innermost sub-select, ordered by inner's keys, nor coded as a co-routine
// there, which leaves a CTE read more than once.
func (p *ReadOnlyPager) windowCTEMaterialized(stmt *SelectStmt, srcs []joinSource, inner *WindowSpec) bool {
	asked := windowSubSelectShape(stmt, inner)
	if flat, certain := p.cFlattens(asked, asked.From, 0); flat || !certain {
		return false
	}
	co, certain := p.cCoroutineVerdict(asked, asked.From, 0, cPushDownFree(asked, srcs))
	return !co && certain
}

// windowsKeyed is whether every window function of stmt has a PARTITION BY
// or an ORDER BY, and whether none has. A window it cannot resolve is
// neither.
func windowsKeyed(stmt *SelectStmt) (all, none bool) {
	all, none = true, true
	visit := func(fc FuncExpr) bool {
		if fc.Over == nil {
			return true
		}
		spec, err := resolveWindowSpec(fc.Over, stmt.Windows, 0)
		switch {
		case err != nil || spec == nil:
			all, none = false, false
		case len(spec.PartitionBy)+len(spec.OrderBy) != 0:
			none = false
		default:
			all = false
		}
		return all || none
	}
	for _, c := range stmt.Columns {
		if !c.Star && (all || none) {
			walkExprShallow(c.Expr, visit)
		}
	}
	for _, ot := range stmt.OrderBy {
		if all || none {
			walkExprShallow(ot.Expr, visit)
		}
	}
	return all, none
}

// whereReverseKeepsM10d is whereReverseScanOrder's exception (where.c:6731):
// a MATERIALIZED CTE whose body has an ORDER BY of its own, or is a compound
// whose last operator is not UNION ALL, which multiSelect gives one before
// the statement reading it is planned (select.c:2993).
func whereReverseKeepsM10d(s *joinSource) bool {
	ci := s.cteItem
	if ci == nil || ci.binding == nil || ci.binding.m10d != cteM10dYes || ci.binding.core == nil {
		return false
	}
	body := ci.binding.core
	if ci.binding.recursive != nil {
		// generateWithRecursiveQuery gives it no ORDER BY but its own.
		return len(body.OrderBy) != 0
	}
	return len(body.OrderBy) != 0 || len(body.Compound) != 0 && body.Compound[len(body.Compound)-1].Op != "UNION ALL"
}

// whereReversedScanKey returns the key of one level's rows walked backwards
// (whereReverseScanOrder). Flipping each column's direction is safe here because
// a reversal from an ORDER BY (path.rev) and from the pragma are mutually
// exclusive, so the key was built unreversed. nil (the rowid scan) becomes the
// descending-rowid key. desc is grown to len(cols), since an automatic index's
// key leaves desc nil (all ascending); flipping only existing entries left it
// forward ("join auto index" in pragma_reverse_r33q_test.go).
func whereReversedScanKey(k *autoIndexKey) *autoIndexKey {
	if k == nil {
		return &autoIndexKey{cols: []int{xnRowid}, colls: []string{"BINARY"}, desc: []bool{true}}
	}
	for len(k.desc) < len(k.cols) {
		k.desc = append(k.desc, false)
	}
	for i := range k.desc {
		k.desc[i] = !k.desc[i]
	}
	k.scanOrder = false
	return k
}

// reversedRowidScan is whether k is whereReversedScanKey's walk of a table
// backwards by rowid.
func (k *autoIndexKey) reversedRowidScan() bool {
	return k != nil && len(k.cols) == 1 && k.cols[0] == xnRowid && len(k.desc) == 1 && k.desc[0] && !k.scanOrder
}

// distinctUniqueOffForTest keeps the DISTINCT test of a statement whose rows
// cannot repeat, so a test compares the two.
var distinctUniqueOffForTest bool

// markWherePlanIndexEligibility is the one-table arm: whether the port of
// whereLoopAddBtree / whereLoopAddBtreeIndex decides which index the single scan
// walks, and so the row order (OpAutoIndexOrder permutes the materialized
// cursor; the row set never changes). Declined:
//
//   - a nested compile (the seed path's nRow is not 0);
//   - anything but a plain local rowid base table, or 63+ columns;
//   - a window function, a parameter LIMIT/OFFSET, the DISTINCT-to-GROUP-BY
//     rewrite, or an ORDER BY / GROUP BY term not resolvable as resolve.c does (otherwise ORDER BY, GROUP BY and
//     DISTINCT are served);
//   - an IN over an empty list (see wherePlanHasRangeRewrite);
//   - a WHERE conjunct wherePlanTermsFrom cannot use;
//   - an index not rebuildable exactly (wherePlanIndexList).
func markWherePlanIndexEligibility(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) {
	if srcs[0].vtabItem == nil {
		srcs[0].groupOrderSat, srcs[0].distinctGroupSorter = wherePlanDistinctGroup(p, c, srcs, stmt)
	}
	// The winning loop's EXPLAIN line rides on the source's seek; a write
	// compile brings its own winner (compiler.planWinner).
	if srcs[0].vtabItem != nil {
		srcs[0].orderSat = wherePlanSeriesOrderSat(p, c, srcs, stmt, false)
		srcs[0].distinctOrdered = stmt.Distinct && len(stmt.OrderBy) == 0 && wherePlanSeriesOrderSat(p, c, srcs, stmt, true)
		return
	}
	var won wherePlanWinner
	if c.planWinner == nil {
		c.planWinner = &won
		defer func() { c.planWinner = nil }()
	}
	key, nRow, ok := wherePlanSingleTableIndexOrder(p, c, srcs, stmt)
	if ok && distinctSumWalk(srcs, stmt, key) && !p.segKeyCoverReady(srcs[0].tbl, key) {
		ok, srcs[0].sumWalkLeft = false, true
	}
	var g *SelectStmt
	if !ok {
		g = distinctGroupStmt(p, srcs, stmt)
	}
	// Whether the first of a DISTINCT's duplicates that C's GROUP BY loop
	// meets survives, or any may (distinctGroupStmt found them alike).
	survivorFirst := g == nil
	var gKey *autoIndexKey
	if g != nil {
		into, w := c.planWinner, wherePlanWinner{}
		c.planWinner = &w
		var gok bool
		gKey, _, gok = wherePlanSingleTableIndexOrder(p, c, srcs, g)
		c.planWinner = into
		if !gok {
			gKey = nil
		}
		if gok {
			switch best, sv := distinctSurvivorOf(p, srcs, g, gKey); sv {
			case distinctSurvivorFirst:
				survivorFirst = true
			case distinctSurvivorBest:
				srcs[0].distinctBest = best
			default:
				srcs[0].distinctBest = distinctJoinRank(p, srcs, g, []int{0}, []*autoIndexKey{gKey})
				srcs[0].distinctUndecided = srcs[0].distinctBest == nil && !g.distinctNearAlike
			}
		}
	}
	walked := false
	if !ok && (survivorFirst || gKey != nil) && srcs[0].groupOrderSat && !stmt.distinctAsGroup && len(stmt.GroupBy) == 0 &&
		!selectIsAggregateQuery(stmt) && !selectHasWindow(stmt) {
		// C runs the DISTINCT as the GROUP BY it rewrites it into, whose loop
		// delivers the ORDER BY: no sorter, and the duplicate that loop meets
		// first survives. That loop is then this statement's too, where it
		// walks the order C's does, or any duplicate may survive.
		cp := *stmt
		cp.distinctAsGroup = true
		saved := *c.planWinner
		key, nRow, ok = wherePlanSingleTableIndexOrder(p, c, srcs, &cp)
		if ok && !survivorFirst && !sameWalkOrder(key, gKey) {
			ok = false
		}
		if !ok {
			*c.planWinner = saved
		}
		walked = ok
		if walked {
			srcs[0].distinctBest, srcs[0].distinctUndecided = nil, false
		}
	}
	if !ok {
		s := &srcs[0]
		w := wherePlanWinner{flagsOnly: true}
		saved := c.planWinner
		c.planWinner = &w
		if c.outer == nil && len(stmt.GroupBy) != 0 && len(stmt.From) == 1 && (s.derived != nil || s.cteItem != nil) {
			// Whether C's GROUP BY over a lone subquery reads its rows back
			// from a sorter. Only the verdict is taken.
			if _, _, dok := wherePlanSingleDerivedOrder(p, c, srcs, stmt); dok {
				srcs[0].groupsKnown, srcs[0].groupsSorted = w.groupsKnown, w.groupsSorted
				srcs[0].groupSorter = w.groupSorter
			}
		}
		c.planWinner = saved
		if rk, decided := wherePlanDerivedReverse(p, c, srcs, stmt); !decided {
			srcs[0].reverseUndecided = true
		} else if rk != nil {
			srcs[0].idxOrderKey = rk
		}
		return
	}
	srcs[0].singlePlanOK = true
	srcs[0].orderSat, srcs[0].revSat = c.planWinner.orderSat || walked, c.planWinner.revSat
	srcs[0].distinctOrdered = walked && (key != nil || c.planWinner.pinConverts)
	srcs[0].groupsKnown, srcs[0].groupsSorted = c.planWinner.groupsKnown, c.planWinner.groupsSorted
	srcs[0].groupOrderSat = srcs[0].groupOrderSat || c.planWinner.groupOrderSat
	srcs[0].groupSorter = c.planWinner.groupSorter
	srcs[0].distinctSat = c.planWinner.distinctSat
	srcs[0].distinctUnique = !distinctUniqueOffForTest && c.planWinner.distinctUnique && stmt.Distinct && !walked && !stmt.distinctAsGroup &&
		!srcs[0].groupOrderSat && !srcs[0].distinctGroupSorter
	srcs[0].nOBSat = c.planWinner.nOBSat
	srcs[0].pinConverts, srcs[0].pinConvOB = c.planWinner.pinConverts, c.planWinner.pinConvOB
	srcs[0].pinDistinct = c.planWinner.pinConverts && c.planWinner.distinctSat
	srcs[0].planAccess = c.planWinner.access
	srcs[0].planExplain = won.explain
	if len(stmt.From) > 0 {
		srcs[0].planExplain.name = explainItemName(stmt.From[0])
	}
	// Stashed even when key == nil ("this level is the plain ascending-rowid
	// scan, which is the order this engine already produces" -- see this
	// function's doc comment): the port still fully DECIDED the plan and its
	// row estimate in that case, and compileScanPlain/compileScanSorted need
	// that estimate to bump nQueryLoop around their own body regardless of
	// whether an index-order key was also installed.
	// ...except where the seed was unknown (wherePlanSeedInvariant): the ORDER
	// is decided, the estimate still carries C's unknown nQueryLoop.
	c.planNRow, c.planNRowOK = nRow, c.outer == nil || c.nQueryLoopKnown
	if key == nil {
		return
	}
	if a := c.planWinner.access; key.index != "" && len(a.eq) == 0 && !a.hasRange {
		key.plan = srcs[0].planExplain
		key.distinctWalk = c.planWinner.distinctSat && len(stmt.GroupBy) == 0 && wherePlanSingleDistinctAgg(stmt) ||
			distinctArgLeads(srcs, stmt, key)
	}
	srcs[0].idxOrderKey = key
}

// wherePlanSeriesOrderSat reports a lone generate_series that consumes the
// ORDER BY (seriesOrderConsumed): its one loop satisfies all of it
// (WHERE_VIRTUALTABLE), so C codes no sorter, and the module, offered the
// ORDER BY (vtabOrderOffer), walks the series that way. An IN the module loops
// over makes C clear orderByConsumed.
//
// distinct asks the same of a DISTINCT with no ORDER BY, whose result set C
// hands the module as its ORDER BY (WHERE_DISTINCTBY, where.c:7048): consumed,
// the loop delivers the result set in order and C tests each row against the
// one before (WHERE_DISTINCT_ORDERED, where.c:6201).
func wherePlanSeriesOrderSat(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt, distinct bool) bool {
	s := &srcs[0]
	if c.rowOuter != nil || len(stmt.From) != 1 || len(stmt.Compound) > 0 {
		return false
	}
	if vt, ok := wherePlanVtabItem(p, *s); !ok || !vt.series {
		return false
	}
	for _, e := range s.vtabItem.tvfWhere {
		if f, ok := e.(FuncExpr); ok && f.Name == vtabInLoopFn {
			return false
		}
	}
	if ob, ok := vtabOrderOffer(*s.vtabItem, s.tbl.cols); !ok || ob[0].Column != seriesColValue {
		return false
	}
	scopes := tableScopesOf(srcs)
	wherePlanBindOuter(c, scopes)
	sort, ok := wherePlanSortCtlForOpt([]joinedTable{{tbl: s.tbl}}, scopes, stmt, true)
	if !ok {
		return false
	}
	if distinct {
		if !sort.distinctCandidate || sort.nOrderBy() != len(stmt.Columns) {
			return false
		}
	} else if !sort.plainOrderBy() {
		return false
	}
	ordered, ok := seriesOrderConsumed(sort, 0, len(s.vtabItem.TableFuncArgs))
	return ok && ordered
}

// markWherePlanExistsEligibility is markWherePlanEligibility's verdict for a
// statement existsToJoin rewrites (where_plan_exists.go): planned as the
// rewritten join, recorded on the original sources alone. One source takes the
// single-table channel (idxOrderKey, nil for the rowid scan); more take the
// join channel, levels renumbered with the EXISTS items dropped.
func markWherePlanExistsEligibility(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt, ej *wherePlanExistsJoin) {
	scopes := tableScopesOf(srcs)
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		jts[i] = joinedTable{tbl: srcs[i].tbl}
	}
	if len(srcs) > 1 {
		// Stashed before the plan, as the join path does: findJoinIndexSeek
		// needs it on a FROM clause the plan then declines.
		colUsed, colUsedOK := wherePlanColUsed(p, c, jts, scopes, srcs, stmt)
		for i := range srcs {
			srcs[i].colUsedOK = colUsedOK
			if colUsedOK {
				srcs[i].colUsed = colUsed[i]
			}
		}
	}
	keys, levels, nRow, ok := wherePlanExistsOrder(p, c, stmt, ej)
	if !ok {
		return
	}
	if ej.distinctGroup {
		// As a join's: run unplanned, the survivor the loop's. An EXISTS
		// item nested outside a source orders that source's rows by a row
		// this statement never reads.
		order, lkeys := make([]int, len(srcs)), make([]*autoIndexKey, len(srcs))
		inner := true
		for i := range srcs {
			order[levels[i]], lkeys[levels[i]] = i, keys[i]
			inner = inner && ej.order[i] < ej.nOrig
		}
		if inner {
			srcs[0].distinctBest = distinctJoinRank(p, srcs, stmt, order, lkeys)
		}
		srcs[0].distinctUndecided = srcs[0].distinctBest == nil && !ej.distinctNear
		return
	}
	c.existsJoinPlan = ej
	c.planNRow, c.planNRowOK = nRow, c.outer == nil || c.nQueryLoopKnown
	if len(srcs) == 1 {
		srcs[0].idxOrderKey = keys[0]
		return
	}
	wherePlanReduceOuterJoins(jts, scopes, srcs, stmt.Where)
	noAutoIdx := !p.AutomaticIndex()
	for i := range srcs {
		k := keys[i]
		if k == nil {
			k = &autoIndexKey{}
		}
		k.level = levels[i]
		srcs[i].idxOrderKey = k
		srcs[i].groupsKnown, srcs[i].groupsSorted = true, k.groupsSorted
		srcs[i].groupOrderSat, srcs[i].pathOrderSat = k.groupOrderSat, k.pathOrderSat
		srcs[i].nOBSat = k.nOBSat
		srcs[i].groupSorter = k.groupSorter
		srcs[i].pinConverts, srcs[i].pinConvOB, srcs[i].pinDistinct = k.pinConverts, k.pinConvOB, k.pinDistinct
		srcs[i].wherePlanOK = true
		srcs[i].noAutoIndex = noAutoIdx
		if srcs[i].on != nil && !srcs[i].left && !srcs[i].rightOuter {
			srcs[i].onToWhere = true
		}
	}
}

// wherePlanHandOffCheckForTest has wherePlanIndexOrderDecided plan again
// every source set it answers from the hand-off, counting the answers and the
// plans that disagree.
var wherePlanHandOffCheckForTest handOffCheck

type handOffCheck struct {
	on           bool
	hits, differ int
}

// wherePlanIndexOrderDecided reports whether the port decided this statement's
// row order (often the rowid scan, needing no key). Used by the aggregate anchor
// guard (anchorPlanOrderProvable) instead of the "any index at all" proxy; it
// makes the same call the codegen makes. For a multi-table FROM, true covers
// both access paths and loop nesting. A descending key under GROUP BY is fine now
// that groupsArriveOutOfKeyOrder handles group emission order.
func wherePlanIndexOrderDecided(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) bool {
	if p == nil || c == nil || stmt == nil {
		return false
	}
	if ej, applies, ok := wherePlanExistsToJoin(p, c, srcs, stmt); applies {
		if !ok {
			return false
		}
		_, _, _, ok = wherePlanExistsOrder(p, c, stmt, ej)
		return ok && !ej.distinctGroup
	}
	if len(srcs) == 1 {
		if srcs[0].sumWalkLeft {
			return false
		}
		if srcs[0].singlePlanOK && !srcs[0].cPlanDecided {
			if wherePlanHandOffCheckForTest.on {
				wherePlanHandOffCheckForTest.hits++
				if _, _, ok := wherePlanSingleTableIndexOrder(p, c, srcs, stmt); !ok {
					wherePlanHandOffCheckForTest.differ++
				}
			}
			return true
		}
		_, _, ok := wherePlanSingleTableIndexOrder(p, c, srcs, stmt)
		return ok
	}
	// Sources markWherePlanEligibility handed the planner's order to
	// (wherePlanOK) were decided by it: planning them again only to be told so
	// cost as much as the plan. markCoroutineReruns' hand-off (cPlanDecided)
	// takes sources the gate below declines, so those are asked again.
	planned := true
	for i := range srcs {
		planned = planned && srcs[i].wherePlanOK && srcs[i].idxOrderKey != nil && !srcs[i].cPlanDecided
	}
	if planned {
		if wherePlanHandOffCheckForTest.on {
			wherePlanHandOffCheckForTest.hits++
			if _, _, _, ok := wherePlanMultiTableOrder(p, c, srcs, stmt); !ok {
				wherePlanHandOffCheckForTest.differ++
			}
		}
		return true
	}
	_, _, _, ok := wherePlanMultiTableOrder(p, c, srcs, stmt)
	return ok
}

// wherePlanSingleTableIndexOrder is markWherePlanIndexEligibility's body,
// factored out so wherePlanIndexOrderDecided above asks EXACTLY the question the
// codegen answers. It never mutates srcs. ok == true means the port decided the
// scan; a nil key with ok == true means it decided on the rowid full scan, which
// is the order this engine already produces. nRow is wherePlanResult.nRow for
// the winning plan -- see that field's own doc comment -- meaningless when ok
// is false.
func wherePlanSingleTableIndexOrder(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) (key *autoIndexKey, nRow logEst, ok bool) {
	if p == nil || c == nil || stmt == nil || len(srcs) != 1 {
		return nil, 0, false
	}
	if c.rowOuter != nil { // see wherePlanMultiTableSources' identical guard
		return nil, 0, false
	}
	if len(stmt.From) != 1 {
		return nil, 0, false
	}
	s := &srcs[0]
	if (s.derived != nil || s.cteItem != nil) && c.outer != nil {
		return wherePlanSingleDerivedOrder(p, c, srcs, stmt)
	}
	// A WITHOUT ROWID table's loop is followed as any other: the PRIMARY KEY
	// walked forward is the scan's own order, and another index, or the
	// PRIMARY KEY backwards, is its rows in that order (walkOf).
	if s.derived != nil || s.vtabItem != nil || s.cteItem != nil ||
		s.catalogScope != scopeAny ||
		s.left || s.rightOuter || s.tbl == nil ||
		(s.dbIdx != 0 && !p.dbIdxIsTemp(s.dbIdx)) {
		return nil, 0, false
	}
	// See wherePlanMultiTableSources' matching check: colUsed's 64-bit fold is
	// still a real limit at 63+ columns, but merely DECLARING a generated
	// column no longer is -- colUsedBitsFor floods only on an actual
	// reference (resolve.c:176-198), which wherePlanColUsed below already
	// applies correctly.
	if len(s.tbl.cols) >= 63 {
		return nil, 0, false
	}
	if len(stmt.Compound) > 0 {
		return nil, 0, false
	}
	scopes := tableScopesOf(srcs)
	stmt = wherePlanAliasWhere(stmt, scopes)
	for _, cj := range splitTopLevelAnd(stmt.Where) {
		if wherePlanHasRangeRewrite(cj) {
			return nil, 0, false
		}
	}

	wherePlanBindOuter(c, scopes)
	jts := []joinedTable{{tbl: s.tbl}}
	where := stmt.Where
	if !c.onePassPlan {
		// select.c tag-select-0330; an UPDATE or DELETE never reaches it.
		pw, _, pok := wherePlanPropagateConstants(jts, scopes, where)
		if !pok {
			return nil, 0, false
		}
		where = pw
	}
	terms, ok := wherePlanTermsFrom(jts, scopes, where)
	if !ok {
		return nil, 0, false
	}
	colUsed, colUsedOK := wherePlanColUsed(p, c, jts, scopes, srcs, stmt)
	// whereLoopAddBtree chains a table's real indexes onto its fake sPk only
	// when "pSrc->fg.notIndexed==0", so NOT INDEXED leaves the rowid scan as the
	// only candidate -- which is still a CHOICE once there is an ORDER BY, since
	// wherePathSatisfiesOrderBy can decide to walk it backwards.
	idxs, szTabRow, ok := wherePlanPartialIndexList(p, s.tbl, s.scope.tableName,
		stmt.From[0].IndexedBy, stmt.From[0].NotIndexed, stmt)
	if !ok || len(idxs) == 0 {
		return nil, 0, false
	}
	if !wherePlanExprIndexCover(jts, scopes, stmt, 0, idxs, c.onePassPlan) {
		return nil, 0, false
	}
	// colUsed is read only to ask whether a REAL index covers the statement
	// (whereLoopAddBtree's "m = pSrc->colUsed & pProbe->colNotIdxed"); a table
	// whose chain is the fake sPk alone never asks, so an inexact colUsed is
	// no reason to decline it.
	if !colUsedOK && (len(idxs) != 1 || !idxs[0].ipk) {
		return nil, 0, false
	}
	usedBits := uint64(0)
	if colUsedOK {
		usedBits = colUsed[0]
	}
	nRowLogEst, szTabRow := wherePlanItemStats(p, s.tbl, idxs, szTabRow)
	sortCtl, ok := wherePlanSortCtlForOpt(jts, scopes, stmt, true)
	if !ok {
		return nil, 0, false
	}
	// PRAGMA reverse_unordered_selects: sqlite3WhereBegin's last act
	//
	//	if( pWInfo->pOrderBy==0 && (db->flags & SQLITE_ReverseOrder)!=0 ){
	//	  whereReverseScanOrder(pWInfo);
	//	}
	//
	// (where.c:7126) flips every item's direction after the solver.
	// wherePlanSingleIndexKey applies it once pOrderBy is settled.
	reverseOrder := p.ReverseUnorderedSelects()
	// Built once, shared by the "sPk only" fast path below (which still needs
	// an authoritative row estimate even though it skips the ORDER-deciding
	// call to wherePlanSingleIndexKey) and the general case.
	in := wherePlanInput{
		items: []whereItem{{
			cols: s.tbl.cols, tabName: r33sFoldIdent(s.tbl.name),
			colUsed: usedBits, colUsedOK: true, noRowid: s.tbl.withoutRowid,
			ipkIndex: s.tbl.ipkIndex, szTabRow: szTabRow, idxs: idxs,
			nRowLogEst: nRowLogEst, nRowLogEstSet: true,
			indexedBy: stmt.From[0].IndexedBy != "", notIndexed: stmt.From[0].NotIndexed,
			onePass: c.onePassPlan,
		}},
		terms: terms, sort: sortCtl, noAutoIndex: !p.AutomaticIndex(),
		winner: c.planWinner,
	}
	if c.outer != nil && !c.nQueryLoopKnown {
		// A NESTED compile whose enclosing context could not prove its
		// nQueryLoop (compiler.nQueryLoopKnown) -- an aggregate's HAVING or
		// select list, or anything under a scan the port did not plan. C's
		// value there reaches the solver ONLY as the seed path's row count,
		// MIN(nQueryLoop, 48) (where.c:5921), so the order is decided if it is
		// the same for every seed that can be: see wherePlanSeedInvariant. The
		// row estimate is not, and the callers leave planNRowOK clear.
		return wherePlanSeedInvariant(in, func(in wherePlanInput) (*autoIndexKey, logEst, bool) {
			return wherePlanSingleTableSolve(in, stmt, idxs, terms, sortCtl, reverseOrder)
		})
	}
	if c.outer != nil {
		// A true top level has c.outer == nil and in.nQueryLoop stays its zero
		// value, reproducing pre-existing behavior exactly.
		in.nQueryLoop = c.nQueryLoop
	}
	return wherePlanSingleTableSolve(in, stmt, idxs, terms, sortCtl, reverseOrder)
}

// wherePlanAliasWhere is stmt as the resolver leaves its WHERE: a name there
// that no FROM item has and a result column's alias gives is a copy of that
// result expression (lookupName under NC_UEList, resolve.c), which is the
// term the planner then prices and may drive an index by.
func wherePlanAliasWhere(stmt *SelectStmt, scopes []tableScope) *SelectStmt {
	if stmt.Where == nil || !slices.ContainsFunc(stmt.Columns, func(sc SelectColumn) bool { return sc.HasAlias }) {
		return stmt
	}
	aliased := false
	where, ok := r41Rewrite(stmt.Where, func(ce ColumnExpr) (Expr, bool) {
		if ce.Qualifier != "" || ce.Schema != "" || isRowidName(r33sFoldIdent(ce.Name)) || anyScopeHasColumn(scopes, ce.Name) {
			return ce, true
		}
		j := slices.IndexFunc(stmt.Columns, func(sc SelectColumn) bool { return sc.HasAlias && equalFoldName(sc.Alias, ce.Name) })
		if j < 0 {
			return ce, true
		}
		if e := stmt.Columns[j].Expr; containsAggregate(e) || exprHasWindow(e) || exprContainsSubquery(e) {
			return nil, false
		}
		aliased = true
		return stmt.Columns[j].Expr, true
	})
	if !ok || !aliased {
		return stmt
	}
	cp := *stmt
	cp.Where = where
	return &cp
}

// wherePlanSeedInvariant runs solve for every seed-path row count C could plan
// with (MIN(nQueryLoop, 48), down to where costs saturate below -600) and returns
// the key only if every run agrees, including winner flags and the absence of a
// multi-OR winner. nRow is 0. One table's choice is replayed rather than solved
// at every seed (seedSingleLoopInvariant); where the replay finds a seed that
// picks another loop, that seed is solved first, as any disagreement declines.
// A join still solves all 649, about 0.3ms per scan, once per prepared
// statement; bound the range by the loops' own costs if that shows up.
func wherePlanSeedInvariant(in wherePlanInput, solve func(wherePlanInput) (*autoIndexKey, logEst, bool)) (*autoIndexKey, logEst, bool) {
	var w wherePlanWinner
	winner := in.winner
	in.loops = &whereLoopCache{}
	in.winner = &w
	solveAt := func(seed logEst) (*autoIndexKey, bool) {
		w = wherePlanWinner{flagsOnly: seed != 48}
		in.nQueryLoop = seed
		k, _, ok := solve(in)
		return k, ok && (k == nil || k.multiOr == nil)
	}
	first, ok := solveAt(48)
	if !ok {
		return nil, 0, false
	}
	firstWin := w
	// The EXPLAIN line is not asked to agree: it is printed for a top-level
	// statement only, which never comes here.
	agrees := func(seed logEst) bool {
		k, ok := solveAt(seed)
		return ok && w.auto == firstWin.auto && w.oneRow == firstWin.oneRow && w.orderSat == firstWin.orderSat &&
			w.revSat == firstWin.revSat && w.groupOrderSat == firstWin.groupOrderSat && w.groupSorter == firstWin.groupSorter && sameAutoIndexKey(k, first)
	}
	verified, done := false, false
	if c := in.loops; c.populated && len(c.loops) == 1 && !c.loops[0].autoIdx && !c.loops[0].multiOr {
		// One way to scan and no automatic index, the one loop a seed can add
		// or take away (solve's "pFrom->nRow < 3"): every seed solves the same
		// single path.
		done = true
	} else if same, other := seedSingleLoopInvariant(in); same {
		seedInvariantReplays.Add(1)
		done, verified = !seedInvariantVerify, true
	} else if other <= 47 && !agrees(other) {
		return nil, 0, false
	}
	for seed := logEst(47); !done && seed >= -600; seed-- {
		if !agrees(seed) {
			if verified {
				panic(fmt.Sprintf("engine: seedSingleLoopInvariant said seed %d plans as seed 48 does, and it does not", seed))
			}
			return nil, 0, false
		}
	}
	if winner != nil {
		*winner = firstWin
	}
	return first, 0, true
}

// seedInvariantVerify has wherePlanSeedInvariant solve every seed even where
// seedSingleLoopInvariant answers, and panic where the two disagree. The
// engine's tests set it.
var seedInvariantVerify bool

// seedInvariantReplays counts the solves seedSingleLoopInvariant answered for.
var seedInvariantReplays atomic.Int64

// seedSingleLoopInvariant reports whether in, one table, picks one loop at
// every seed wherePlanSeedInvariant tries, from the loops the seed-48 solve
// left in in.loops, and otherwise the first seed that picks another (49 if
// none can be named). That loop is all the outcome depends on, so every seed
// would solve as seed 48 did. It replays plan's choice for one table: mxChoice
// 1, the seed entering as the starting row count, and under an ORDER BY a
// second pass after whereInterstageHeuristic whose sort costs take the first
// pass's row count. How many ORDER BY terms each loop satisfies does not
// depend on the seed, and the seed-48 solve recorded it.
func seedSingleLoopInvariant(in wherePlanInput) (bool, logEst) {
	if len(in.items) != 1 || in.sort != nil && in.sort.distinctCandidate && !in.sort.distinctBy ||
		in.loops == nil || !in.loops.populated {
		return false, 49
	}
	loops := in.loops.loops
	nOrderBy := in.sort.nOrderBy()
	if nOrderBy > 0 && len(in.loops.ordered) != len(loops) {
		return false, 49
	}
	disabled := make([]bool, len(loops))
	// pick is solve for one table: nRowEst 0 is the first pass, which prices
	// no sort. It answers -2 for a loop whose order no solve recorded.
	pick := func(seed, nRowEst logEst) int {
		best := -1
		var bCost, bRow, bUnsort logEst
		for li := range loops {
			w := &loops[li]
			if w.disabled || w.prereq != 0 || w.autoIdx && seed < 3 || nRowEst != 0 && disabled[li] {
				continue
			}
			rUnsort := w.rRun + seed
			if w.rSetup != 0 {
				rUnsort = logEstAdd(w.rSetup, rUnsort)
			}
			rUnsort = logEstAdd(rUnsort, 0)
			rCost := rUnsort
			if nRowEst != 0 {
				o := in.loops.ordered[li]
				if o == orderedUnknown {
					return -2
				}
				if o >= 0 && int(o) < nOrderBy {
					rCost = logEstAdd(rUnsort, whereSortingCost(in.sort, nRowEst, nOrderBy, int(o))) + 3
				} else {
					rUnsort -= 2
				}
			} else {
				rUnsort -= 2
			}
			nOut := seed + w.nOut
			if best >= 0 && (bCost < rCost || bCost == rCost && bRow < nOut ||
				bCost == rCost && bRow == nOut && bUnsort < rUnsort ||
				bCost == rCost && bRow == nOut && bUnsort == rUnsort && whereLoopIsNoBetter(w, &loops[best])) {
				continue
			}
			best, bCost, bRow, bUnsort = li, rCost, nOut, rUnsort
		}
		return best
	}
	win := func(seed logEst) int {
		first := pick(seed, 0)
		if first < 0 || nOrderBy == 0 {
			return first
		}
		p := &loops[first]
		for i := range loops {
			l := &loops[i]
			disabled[i] = (p.colEq || p.colNull || p.colIn) && l.iTab == p.iTab &&
				!(l.colEq || l.colNull || l.colRange || l.colIn || l.autoIdx)
		}
		nRowEst := seed + p.nOut + 1
		if seed+p.nOut < 0 {
			nRowEst = 1
		}
		if second := pick(seed, nRowEst); second != -1 {
			return second
		}
		return first
	}
	want := win(48)
	if want < 0 {
		return false, 49
	}
	for seed := logEst(47); seed >= -600; seed-- {
		if win(seed) != want {
			return false, seed
		}
	}
	return true, 49
}

// wherePlanSeedInvariantOrder is wherePlanSeedInvariant for a join: every
// seed must give the same nesting order and the same key at every level.
func wherePlanSeedInvariantOrder(in wherePlanInput) ([]int, []*autoIndexKey, bool) {
	var order []int
	var keys []*autoIndexKey
	var auto []bool
	in.loops = &whereLoopCache{}
	for seed := logEst(48); seed >= -600; seed-- {
		in.nQueryLoop = seed
		o, k, _, ok := wherePlanOrder(in)
		if !ok {
			return nil, nil, false
		}
		if seed == 48 {
			order, keys = o, k
			if in.autoLevels != nil {
				auto = *in.autoLevels
			}
			continue
		}
		if !slices.Equal(o, order) || len(k) != len(keys) {
			return nil, nil, false
		}
		if in.autoLevels != nil && !slices.Equal(*in.autoLevels, auto) {
			return nil, nil, false
		}
		for i := range k {
			if !sameAutoIndexKey(k[i], keys[i]) {
				return nil, nil, false
			}
		}
	}
	return order, keys, true
}

// sameAutoIndexKey reports two keys that order rows identically and answer the
// GROUP BY codegen's two questions identically.
func sameAutoIndexKey(a, b *autoIndexKey) bool {
	if a == nil || b == nil {
		return a == b
	}
	return slices.Equal(a.cols, b.cols) && slices.Equal(a.colls, b.colls) && slices.Equal(a.desc, b.desc) &&
		a.multiOr == nil && b.multiOr == nil && a.level == b.level && a.root == b.root &&
		a.nEq == b.nEq && a.groupsSorted == b.groupsSorted &&
		a.groupOrderSat == b.groupOrderSat && a.pathOrderSat == b.pathOrderSat && a.groupSorter == b.groupSorter && a.nOBSat == b.nOBSat
}

// wherePlanSingleTableSolve is wherePlanSingleTableIndexOrder's solver half, for
// an input whose nQueryLoop is settled.
func wherePlanSingleTableSolve(in wherePlanInput, stmt *SelectStmt, idxs []whereIndexInfo, terms []whereIdxTerm, sortCtl *whereSortCtl, reverseOrder bool) (*autoIndexKey, logEst, bool) {
	if stmt.From[0].IndexedBy == "" && len(idxs) < 2 && !in.items[0].noRowid && !wherePlanTermsHaveOr(terms) &&
		!(reverseOrder && (sortCtl.nOrderBy() == 0 || sortCtl.distinctCandidate)) {
		// Only the rowid scan to choose: its order is this engine's own. Except an OR
		// term: whereLoopAddOr can build a WHERE_MULTI_OR loop over sub-scans even with no
		// index, returning their concatenation ("WHERE rowid>2 OR rowid<2" returns the
		// rowid>2 run first).
		//
		// A WITHOUT ROWID table's PRIMARY KEY walk has a direction to choose, and
		// an ORDER BY on part of its key leaves it observable.
		//
		// A reverse rowid scan requested by ORDER BY is not followed: an ORDER BY on the
		// rowid is total, so the direction is unobservable, and a key would force
		// materializing every "ORDER BY rowid DESC" scan. Under reverse_unordered_selects
		// with no settled pOrderBy the direction is observable (with LIMIT it picks
		// rows), so that case goes to the solver, as does a distinctCandidate (unknown
		// until plan() runs isDistinctRedundant). The solver is run here anyway to read
		// nRowOut, as C computes it even for one candidate.
		fb := &wherePlanIdxBuild{
			items: in.items, terms: in.terms,
			sort: in.sort, noAutoIndex: in.noAutoIndex, nQueryLoop: in.nQueryLoop,
			cache: in.loops,
		}
		res, fok := fb.plan()
		if !fok {
			return nil, 0, false
		}
		if in.winner != nil && len(res.loops) == 1 {
			w := &fb.loops[res.loops[0]]
			in.winner.auto, in.winner.oneRow = w.autoIdx, w.oneRow
			// The rowid scan is walked forward here whatever revMask says.
			in.winner.orderSat = !w.autoIdx && !res.rev[0] && res.orderBySatisfied(in.sort)
			in.winner.revSat = !w.autoIdx && res.rev[0] && res.orderBySatisfied(in.sort)
			if n := res.isOrdered; !w.autoIdx && !res.rev[0] && in.sort.plainOrderBy() && n > 0 && int(n) < in.sort.nOrderBy() &&
				res.pinConvOB&(1<<n-1) != 0 {
				// Where a leading term is pinned by a comparison that converts
				// the column, C's runs (pushOntoSorter's nOBSat) are not the
				// sort's; elsewhere a whole sort orders the rows as they do.
				in.winner.nOBSat = int(n)
			}
			in.winner.groupsKnown, in.winner.groupsSorted = true, res.groupsSorted(in.sort)
			in.winner.groupOrderSat, in.winner.groupSorter = res.groupOrderSat(in.sort), res.groupSorter(in.sort)
			in.winner.distinctSat, in.winner.distinctUnique = res.distinctSat, res.distinctUnique
			in.winner.pinConverts, in.winner.pinConvOB = res.pinConverts, res.pinConvOB
			if !in.winner.flagsOnly {
				in.winner.explain = fb.explainLoop(w)
				in.winner.access = fb.accessOf(w)
			}
		}
		if len(res.loops) == 1 && fb.loops[res.loops[0]].autoIdx {
			// Not the rowid scan after all: see wherePlanSingleIndexKey's
			// automatic-index arm, which this one mirrors.
			k := wherePlanAutoIndexKey(in, []int{0}, 0)
			if k == nil {
				return nil, 0, false
			}
			if in.winner != nil && !in.winner.flagsOnly {
				in.winner.access.eq = append([]int(nil), k.cols[:k.autoEq]...)
			}
			if reverseOrder && in.sort.nOrderBy() == 0 {
				k = whereReversedScanKey(k)
			}
			return k, res.nRow, true
		}
		if res.rev[0] && in.sort != nil && res.groupOrderSat(in.sort) &&
			(!in.sort.groupBy || streamLimit(stmt) != nil) {
			// A DISTINCT run as its GROUP BY under an ORDER BY its loop
			// delivers walked backward: no sorter follows, so the walk is the
			// order. So is a GROUP BY's whose LIMIT stops the walk.
			return whereReversedScanKey(nil), res.nRow, true
		}
		return nil, res.nRow, true
	}
	return wherePlanSingleIndexKey(in, reverseOrder)
}

// wherePlanSortCtlFor reproduces select.c's choice of which list it hands
// sqlite3WhereBegin as pOrderBy, and with which wctrlFlags. ok == false declines.
//
//   - tag-select-0700 (non-aggregate): pOrderBy is the ORDER BY, plus
//     WHERE_WANT_DISTINCT for DISTINCT and WHERE_USE_LIMIT for an integer LIMIT.
//     With DISTINCT and no ORDER BY, sqlite3WhereBegin uses the result set
//     (WHERE_DISTINCTBY) unless isDistinctRedundant, so that is carried as
//     distinctCandidate.
//   - GROUP BY: pOrderBy is the GROUP BY with WHERE_GROUPBY, plus
//     WHERE_SORTBYGROUP when ORDER BY matches it term for term (which also copies
//     ORDER BY's DESC onto it).
//   - tag-select-0822 (whole-table aggregate): the lone min()/max() argument
//     (minMaxQuery), else nothing.
//
// Declined: window functions; a DISTINCT aggregate argument (WHERE_AGG_DISTINCT
// and pDistinct); a parameter LIMIT/OFFSET; the DISTINCT-to-GROUP-BY rewrite
// (select.c:8180); an ORDER BY / GROUP BY term not resolvable as resolve.c does.
func wherePlanSortCtlFor(jts []joinedTable, scopes []tableScope, stmt *SelectStmt) (*whereSortCtl, bool) {
	return wherePlanSortCtlForOpt(jts, scopes, stmt, false)
}

// wherePlanSortCtlForOpt is wherePlanSortCtlFor; aggDistinct additionally
// follows a DISTINCT aggregate (the planners of one table and of a join): in
// the whole-table arm (select.c:8851-8865) one aggregate call that is DISTINCT,
// with no column showing through (nAccumulator 0), hands sqlite3WhereBegin its
// argument as pResultSet with WHERE_WANT_DISTINCT, which becomes pOrderBy under
// WHERE_DISTINCTBY (where.c:7045-7051); any other shape hands it nothing. In
// the GROUP BY arm pOrderBy is the GROUP BY whatever the DISTINCT.
func wherePlanSortCtlForOpt(jts []joinedTable, scopes []tableScope, stmt *SelectStmt, aggDistinct bool) (*whereSortCtl, bool) {
	// A window's sub-select is ordered by the window's keys and computes no
	// window function of its own (window.c:1002-1013).
	if !stmt.winSubSelect && (selectHasWindow(stmt) || orderByHasWindow(stmt)) {
		return nil, false
	}
	outExprs, outAlias, ok := wherePlanSelectListExprs(stmt, jts, scopes)
	if !ok {
		return nil, false
	}
	ctl := &whereSortCtl{nEList: len(outExprs)}

	// select.c's own "isAgg = (p->selFlags & SF_Aggregate)!=0", which the
	// resolver sets for an aggregate call ANYWHERE the NameContext reaches --
	// the select list, HAVING and ORDER BY alike -- not just the select list.
	// "SELECT a FROM t ORDER BY count(*)" is an aggregate query with no GROUP BY
	// and takes tag-select-0822's arm, not tag-select-0700's.
	isAgg := len(stmt.GroupBy) > 0 || containsAggregate(stmt.Having)
	for _, sc := range stmt.Columns {
		if !sc.Star && containsAggregate(sc.Expr) {
			isAgg = true
		}
	}
	for _, ot := range stmt.OrderBy {
		if containsAggregate(ot.Expr) {
			isAgg = true
		}
	}
	// In the GROUP BY arm the flags come only with ONE aggregate call that is
	// DISTINCT (select.c:8482); beside any other call each DISTINCT one keeps
	// its own ephemeral table and the planner sees a plain GROUP BY.
	if isAgg && wherePlanHasDistinctAgg(stmt) && (len(stmt.GroupBy) == 0 || wherePlanSingleDistinctAgg(stmt)) {
		// A DISTINCT aggregate argument adds WHERE_WANT_DISTINCT|WHERE_AGG_DISTINCT and a
		// pDistinct (select.c:8492, 8864). With one FROM item and a real GROUP BY it does
		// not affect path selection: pOrderBy is the GROUP BY (select.c:8531), so the
		// pOrderBy==0 substitution (where.c:7048) cannot fire; the solver reads only
		// pOrderBy (where.c:5971); and WHERE_AGG_DISTINCT's effect needs two or more
		// levels (where.c:7172). So that case proceeds (distinctagg.test stmt17). The
		// whole-table arm and joins are followed only under aggDistinct.
		if !aggDistinct && (len(stmt.GroupBy) == 0 || len(jts) != 1) {
			return nil, false
		}
		if aggDistinct && len(stmt.GroupBy) == 0 {
			arg, single, ok := wherePlanWholeTableDistinctArg(stmt)
			if !ok {
				return nil, false
			}
			if single {
				t, ok := wherePlanSortTermFromResolved(jts, scopes, arg, false, false)
				if !ok {
					return nil, false
				}
				ctl.ob = append(ctl.ob, t)
				ctl.wantDistinct = true
				ctl.distinctCandidate = true
			}
			return ctl, true
		}
	}

	term := func(e Expr, desc, bigNull bool) (whereSortTerm, bool) {
		return wherePlanSortTermOf(jts, scopes, e, outExprs, outAlias, desc, bigNull)
	}

	switch {
	case isAgg && len(stmt.GroupBy) > 0:
		ctl.groupBy = true
		// wantDistinct is select.c:8492's distFlag; its remaining effect is
		// whereSortingCost's -10 LogEst (where.c:5579), which changes which loop wins, so
		// it is set on the exact precondition (wherePlanSingleDistinctAgg).
		ctl.wantDistinct = wherePlanSingleDistinctAgg(stmt)
		// sqlite3CopySortOrder copies the ORDER BY's DESC bits onto the GROUP BY
		// terms whenever the two lists are the same LENGTH -- a side effect that
		// happens even when the comparison afterwards fails. BIGNULL is masked
		// off, so a GROUP BY term never carries it.
		sameLen := len(stmt.OrderBy) == len(stmt.GroupBy)
		for i, ge := range stmt.GroupBy {
			desc := sameLen && stmt.OrderBy[i].Desc
			t, ok := term(ge, desc, false)
			if !ok {
				return nil, false
			}
			ctl.ob = append(ctl.ob, t)
		}
		// orderByGrp: the lists must also compare equal term for term, sortFlags
		// included -- so an ORDER BY term carrying NULLS FIRST/LAST against the
		// direction (KEYINFO_ORDER_BIGNULL, which CopySortOrder does not copy)
		// defeats it.
		if sameLen && len(stmt.OrderBy) > 0 {
			ctl.sortByGroup = true
			for i := range stmt.OrderBy {
				// Both sides are compared AFTER resolve.c has replaced an
				// ordinal or an alias by the select-list expression it names,
				// which is what makes "GROUP BY a ORDER BY 1" the identical
				// pair sqlite3ExprListCompare sees. exprEqual (sql_group.go) is
				// this package's own sqlite3ExprCompare: structurally identical
				// trees, identifiers case-insensitive, literals exactly equal.
				g, gok := wherePlanResolveSortExpr(jts, scopes, stmt.GroupBy[i], outExprs, outAlias)
				o, ook := wherePlanResolveSortExpr(jts, scopes, stmt.OrderBy[i].Expr, outExprs, outAlias)
				// A term holding a subquery compares unequal to any other
				// (sqlite3ExprCompare's EP_xIsSelect).
				if !gok || !ook || wherePlanSortBigNull(stmt.OrderBy[i]) || !exprEqual(g, o) || exprContainsSubquery(g) {
					ctl.sortByGroup = false
					break
				}
			}
		}

	case isAgg:
		// A whole-table aggregate. minMaxQuery fires only for a LONE aggregate
		// call that is min(X) or max(X) with one argument and no HAVING; every
		// other whole-table aggregate hands the planner no ORDER BY at all.
		mm, name, arg := wherePlanMinMaxQuery(stmt)
		if mm {
			// pMinMaxOrderBy is a DUPLICATE of an already-resolved argument
			// list, never an ORDER BY the parser handed to resolve.c -- so it
			// gets NO ordinal or alias substitution ("SELECT min(1) FROM t" does
			// not order by result column 1).
			t, ok := wherePlanSortTermFromResolved(jts, scopes, arg, false, false)
			if !ok {
				return nil, false
			}
			// WHERE_ORDERBY_MAX sorts DESC; WHERE_ORDERBY_MIN sorts ASC and
			// carries KEYINFO_ORDER_BIGNULL when the argument can be NULL.
			isMax := equalFoldName(name, "max")
			t.desc = isMax
			t.bigNull = !isMax && wherePlanExprCanBeNull(jts, scopes, arg)
			ctl.ob = append(ctl.ob, t)
			ctl.minMax = true
		}

	default:
		// A term placing NULLs against its direction keeps C from the rewrite:
		// sqlite3CopySortOrder copies the DESC bit alone, so the lists differ.
		bigNull := slices.ContainsFunc(stmt.OrderBy, wherePlanSortBigNull)
		if stmt.Distinct && len(stmt.OrderBy) == len(outExprs) && len(stmt.OrderBy) > 0 && (!bigNull || stmt.distinctAsGroup) {
			// The DISTINCT-to-GROUP-BY rewrite (select.c ~8180) needs the lists to match in
			// length and term by term. It is planned only when asked for
			// (distinctAsGroup); a statement C does not rewrite, its lists
			// provably differing, is the plain DISTINCT below.
			if !stmt.distinctAsGroup && !wherePlanDistinctKeepsOrderBy(jts, scopes, stmt, outExprs, outAlias) {
				return nil, false
			}
		}
		if stmt.Distinct && stmt.distinctAsGroup && len(stmt.OrderBy) == len(outExprs) && len(stmt.OrderBy) > 0 {
			// The rewrite as C plans it: the result set is the GROUP BY under
			// WHERE_DISTINCTBY, carrying the ORDER BY's DESC bits
			// (sqlite3CopySortOrder), and the two lists compare equal.
			for i, ot := range stmt.OrderBy {
				o, ook := wherePlanResolveSortExpr(jts, scopes, ot.Expr, outExprs, outAlias)
				if !ook || wherePlanSortBigNull(ot) || !wherePlanSameSortExpr(jts, scopes, outExprs[i], o) || exprContainsSubquery(o) {
					return nil, false
				}
				t, ok := wherePlanSortTermFromResolved(jts, scopes, outExprs[i], ot.Desc, false)
				if !ok {
					return nil, false
				}
				ctl.ob = append(ctl.ob, t)
			}
			ctl.distinctBy, ctl.sortByGroup = true, true
			return ctl, true
		}
		ctl.wantDistinct = stmt.Distinct
		for _, ot := range stmt.OrderBy {
			t, ok := term(ot.Expr, ot.Desc, wherePlanSortBigNull(ot))
			if !ok {
				return nil, false
			}
			ctl.ob = append(ctl.ob, t)
		}
		if ctl.wantDistinct && len(ctl.ob) == 0 {
			// "Try to ORDER BY the result set to make distinct processing
			// easier" -- pOrderBy becomes pResultSet, whose terms carry no sort
			// flags at all.
			for _, e := range outExprs {
				t, ok := term(e, false, false)
				if !ok {
					return nil, false
				}
				ctl.ob = append(ctl.ob, t)
			}
			ctl.distinctCandidate = true
		} else if ctl.wantDistinct {
			rs := make([]whereSortTerm, 0, len(outExprs))
			for _, e := range outExprs {
				t, ok := term(e, false, false)
				if !ok {
					rs = nil
					break
				}
				rs = append(rs, t)
			}
			ctl.resultSet = rs
		}
		// computeLimitRegisters (select.c:2538): an integer LIMIT n sets
		// SF_FixedLimit and drops nSelectRow -- which sqlite3WhereBegin then
		// stores as pWInfo->iLimit -- to sqlite3LogEst(n). n == 0 short-
		// circuits the whole query instead, and a negative one does nothing.
		// Only whereSortingCost reads it, so a LIMIT known only when the
		// statement runs changes no plan without a sort. Of those, C fixes a
		// bare parameter bound to a 31-bit integer, read when the bind makes it
		// re-prepare (sqlite3ExprIsInteger, expr.c:2926). That value is read
		// for a DISTINCT, which without an ORDER BY cannot be answered
		// otherwise; the plan then is not kept (noteRunFold).
		var n int64
		var fixed bool
		switch pe, bare := stmt.LimitParam.(ParamExpr); {
		case stmt.Limit != nil:
			n, fixed = *stmt.Limit, !stmt.limitUnfixed
		case bare && len(ctl.ob) > 0:
			p, known := whereLikeArgs(scopes)
			if !known || !ctl.distinctCandidate {
				return nil, false
			}
			p.noteRunFold()
			v := paramAt(p.planArgs, pe.Index)
			if pe.shapeLit != nil {
				v = *pe.shapeLit
			}
			n, fixed = v.I, v.Typ == Int && v.I <= math.MaxInt32
		}
		if fixed && n > 0 {
			ctl.useLimit = true
			ctl.iLimit = logEstFromInt(uint64(n))
		}
	}
	return ctl, true
}

// wherePlanSortBigNull is ExprList_item.fg.sortFlags & KEYINFO_ORDER_BIGNULL:
// sqlite3ExprListSetSortOrder (expr.c) sets it exactly when an EXPLICIT NULLS
// clause disagrees with the term's own ASC/DESC direction.
func wherePlanSortBigNull(ot OrderTerm) bool {
	return ot.Nulls != NullsDefault && ot.NullsFirst() == ot.Desc
}

// wherePlanDistinctKeepsOrderBy reports that select.c does not rewrite this
// DISTINCT into a GROUP BY (tag-select-0500) although its ORDER BY is as long
// as its result set: sqlite3ExprListCompare finds a pair of terms that differ.
// Only a pair that provably differs counts: two columns that resolve to
// different ones, or a column against any other expression.
func wherePlanDistinctKeepsOrderBy(jts []joinedTable, scopes []tableScope, stmt *SelectStmt, outExprs []Expr, outAlias []string) bool {
	differs := false
	for i, ot := range stmt.OrderBy {
		o, ok := wherePlanResolveSortExpr(jts, scopes, ot.Expr, outExprs, outAlias)
		if !ok {
			return false
		}
		oc, oIsCol := o.(ColumnExpr)
		ec, eIsCol := outExprs[i].(ColumnExpr)
		switch {
		case exprTopDiffers(o, outExprs[i]):
			differs = true
		case exprTopDiffers(o, outExprs[i]):
			differs = true
		case oIsCol && eIsCol:
			ot, ocol, ok1 := wherePlanColumnRef(jts, scopes, oc)
			et, ecol, ok2 := wherePlanColumnRef(jts, scopes, ec)
			if !ok1 || !ok2 {
				return false
			}
			differs = differs || ot != et || ocol != ecol
		case oIsCol != eIsCol:
			differs = true
		}
	}
	return differs
}

// wherePlanSameSortExpr is exprEqual, with two column references equal where
// they resolve to one column, however each is qualified.
func wherePlanSameSortExpr(jts []joinedTable, scopes []tableScope, a, b Expr) bool {
	ac, aok := a.(ColumnExpr)
	bc, bok := b.(ColumnExpr)
	if aok && bok {
		at, acol, ok1 := wherePlanColumnRef(jts, scopes, ac)
		bt, bcol, ok2 := wherePlanColumnRef(jts, scopes, bc)
		if ok1 && ok2 {
			return at == bt && acol == bcol
		}
	}
	return exprEqual(a, b)
}

// wherePlanSortTermOf reduces one ORDER BY / GROUP BY / result-set expression to
// a whereSortTerm, resolving it the way resolve.c does first: an ORDINAL and an
// explicit result-column ALIAS are both replaced by the select-list expression
// itself (sqlite3ResolveOrderGroupBy -> resolveAlias). ok == false for a name
// this cannot resolve at all, which would otherwise be silently mistaken for a
// non-column term and give the planner a different answer than SQLite's.
func wherePlanSortTermOf(jts []joinedTable, scopes []tableScope, e Expr, outExprs []Expr,
	outAlias []string, desc, bigNull bool) (whereSortTerm, bool) {
	t := whereSortTerm{tab: -1, col: xnNoColumn, coll: "BINARY", desc: desc, bigNull: bigNull}
	if e == nil {
		return t, false
	}
	resolved, ok := wherePlanResolveSortExpr(jts, scopes, e, outExprs, outAlias)
	if !ok {
		return t, false
	}
	return wherePlanSortTermFromResolved(jts, scopes, resolved, desc, bigNull)
}

// wherePlanSortTermFromResolved is wherePlanSortTermOf's tail, on an expression
// resolve.c has already finished with.
func wherePlanSortTermFromResolved(jts []joinedTable, scopes []tableScope, resolved Expr,
	desc, bigNull bool) (whereSortTerm, bool) {
	t := whereSortTerm{tab: -1, col: xnNoColumn, coll: "BINARY", desc: desc, bigNull: bigNull}
	if resolved == nil {
		return t, false
	}
	resolved = wherePlanRightJoinColumn(scopes, resolved)
	refs := map[int]bool{}
	collectTableRefs(resolved, scopes, refs)
	for i := range refs {
		if i >= 63 {
			return t, false
		}
		t.uses |= whereMask(1) << uint(i)
	}
	if ce, ok := whereSkipCollate(resolved).(ColumnExpr); ok {
		// The rowid pseudo-column, which no scope lists, is still its table's.
		if tab, col, found := wherePlanColumnRef(jts, scopes, ce); found && col == -1 && tab < 63 {
			t.uses |= whereMask(1) << uint(tab)
		}
	}
	hasSub := containsSubquery(resolved)
	if hasSub {
		// sqlite3WhereExprUsage reaches into a subquery for the names it
		// takes from this FROM clause (exprSelectUsage), and
		// sqlite3ExprIsConstant refuses any subquery outright
		// (sqlite3SelectWalkFail, expr.c:2623).
		sm, ok := wherePlanSubqueryUsage(jts, scopes, resolved)
		if !ok {
			return t, false
		}
		t.uses |= sm
	}
	t.isConst = !hasSub && t.uses == 0 && wherePlanExprIsConstant(resolved)

	if t.uses == 0 && !t.isConst && !exprCallsNondeterministicFunc(resolved) && !hasSub {
		// A call to random() or randomblob() is what sqlite3ExprIsConstant
		// certainly refuses (they carry no SQLITE_FUNC_CONSTANT), so such a
		// term is exactly the non-constant one this leaves it as.
		//
		// A term that names no table and that this cannot PROVE constant --
		// a function call, chiefly. sqlite3ExprIsConstant may well accept it
		// (EP_ConstFunc), in which case the last block of
		// wherePathSatisfiesOrderBy marks it satisfied and this would not:
		// a LOWER isOrdered, a different winning loop, a different row order.
		// Decline rather than answer with the smaller number.
		return t, false
	}

	_, t.bare = resolved.(ColumnExpr)
	bare := whereSkipCollate(resolved)
	if ce, ok := bare.(ColumnExpr); ok {
		tab, col, found := wherePlanColumnRef(jts, scopes, ce)
		if !found {
			return t, false
		}
		t.tab, t.col = tab, col
	} else if _, fixed := bare.(whereFixedCol); !fixed && !hasSub {
		// A term some index holds as a key column (where.c:5396).
		xTab, xpr, ok := newWhereIdxExprs(jts, scopes).match(bare)
		if !ok {
			return t, false
		}
		t.xTab, t.xpr = xTab, xpr
	}
	// sqlite3ExprNNCollSeq: an explicit COLLATE on the term (the ORIGINAL, not
	// the stripped one), else the column's declared collation, else BINARY.
	if n, ok := exprCollation(resolved); ok {
		t.coll = effectiveCollation(n)
	} else if n, ok := wherePlanDeclaredCollation(jts, scopes, bare); ok {
		t.coll = effectiveCollation(n)
	}
	return t, true
}

// wherePlanRightJoinColumn spells a sort term that is an unqualified USING
// column of a plain RIGHT JOIN as the right-hand table's column, which is
// what lookupName resolves it to ("Use the right-most table", resolve.c).
func wherePlanRightJoinColumn(scopes []tableScope, e Expr) Expr {
	pin := func(ce ColumnExpr) (ColumnExpr, bool) {
		if ce.Qualifier != "" || ce.UsingPinned || !refIsRightJoinCoalesced(scopes, ce) || !rightJoinColumnInC(scopes, ce) {
			return ce, false
		}
		lname := r33sFoldIdent(ce.Name)
		for i := range scopes {
			if chain := scopes[i].coalesceFallback[lname]; len(chain) > 0 {
				ce.UsingPinned, ce.UsingPinnedItem = true, chain[len(chain)-1]
				return ce, true
			}
		}
		return ce, false
	}
	switch x := e.(type) {
	case ColumnExpr:
		if ce, ok := pin(x); ok {
			return ce
		}
	case CollateExpr:
		if in, isCol := x.X.(ColumnExpr); isCol {
			if ce, ok := pin(in); ok {
				x.X = ce
				return x
			}
		}
	}
	return e
}

// wherePlanResolveSortExpr is sqlite3ResolveOrderGroupBy (resolve.c): an ORDER
// BY / GROUP BY term that is an ORDINAL, or an explicit result-column ALIAS, is
// REPLACED by the select-list expression itself (resolveAlias) before the
// planner -- or orderByGrp's own sqlite3ExprListCompare -- ever sees it. ok ==
// false for a name this cannot resolve at all, which would otherwise be
// silently mistaken for a non-column term.
func wherePlanResolveSortExpr(jts []joinedTable, scopes []tableScope, e Expr,
	outExprs []Expr, outAlias []string) (Expr, bool) {
	if e == nil {
		return nil, false
	}
	// resolveAlias keeps the term's own COLLATE around the select-list
	// expression it substitutes: "SELECT * ... ORDER BY b COLLATE binary"
	// sorts by BINARY whatever b's declared collation.
	alias := func(x Expr) Expr {
		if c, ok := e.(CollateExpr); ok {
			return CollateExpr{X: x, Name: c.Name}
		}
		return x
	}
	if n, ok := orderByOrdinal(whereSkipCollate(e)); ok {
		if n < 1 || int(n) > len(outExprs) {
			return nil, false
		}
		return alias(outExprs[n-1]), true
	}
	if ce, ok := whereSkipCollate(e).(ColumnExpr); ok && ce.Qualifier == "" {
		// resolveAsName is tried FIRST and matches only an EXPLICIT result-column
		// alias; a bare name matching neither an alias nor a column of this table
		// is an outer reference or an error, and either way not this table's
		// ordering.
		if j := wherePlanAliasIndex(ce.Name, outAlias); j >= 0 {
			return alias(outExprs[j]), true
		}
		if _, _, found := wherePlanColumnRef(jts, scopes, ce); !found {
			return nil, false
		}
		return e, true
	}
	// Inside a term a name is a column of the FROM clause first, and a
	// result column's alias where no FROM item has it (lookupName,
	// resolve.c): resolveAlias puts a copy of that result expression there.
	aliased := false
	out, ok := r41Rewrite(e, func(ce ColumnExpr) (Expr, bool) {
		if ce.Qualifier != "" || ce.Schema != "" || isRowidName(r33sFoldIdent(ce.Name)) || anyScopeHasColumn(scopes, ce.Name) {
			return ce, true
		}
		j := wherePlanAliasIndex(ce.Name, outAlias)
		if j < 0 {
			return ce, true
		}
		if containsAggregate(outExprs[j]) || exprHasWindow(outExprs[j]) || exprContainsSubquery(outExprs[j]) {
			return nil, false
		}
		aliased = true
		return outExprs[j], true
	})
	if ok && aliased {
		return out, true
	}
	return e, true
}

// wherePlanSelectListExprs expands "*"/"t.*" into one expression per column, as
// sqlite3SelectExpand leaves p->pEList: its length is what whereSortingCost
// prices, its entries are what ordinals resolve to, its aliases what
// resolveAsName matches. Each expanded reference is qualified by its FROM item.
func wherePlanSelectListExprs(stmt *SelectStmt, jts []joinedTable, scopes []tableScope) ([]Expr, []string, bool) {
	var exprs []Expr
	var alias []string
	for _, sc := range stmt.Columns {
		if !sc.Star {
			exprs = append(exprs, sc.Expr)
			if sc.HasAlias {
				alias = append(alias, sc.Alias)
			} else {
				alias = append(alias, "")
			}
			continue
		}
		for j := range jts {
			if jts[j].tbl == nil || j >= len(scopes) {
				return nil, nil, false
			}
			if sc.StarQualifier != "" && !equalFoldName(scopes[j].name, sc.StarQualifier) || scopes[j].fromExists {
				continue // "*" was expanded before existsToJoin added that item
			}
			for i := range jts[j].tbl.cols {
				if jts[j].tbl.cols[i].Hidden {
					continue
				}
				// "*" expands to a plain reference per column, the INTEGER
				// PRIMARY KEY included -- expandSelectList's own set.
				exprs = append(exprs, ColumnExpr{
					Qualifier: scopes[j].name, Name: jts[j].tbl.cols[i].Name,
				})
				// selectExpander gives each expanded column ENAME_NAME, so
				// resolveAsName matches it like an AS alias (outputColumn.aliased).
				alias = append(alias, jts[j].tbl.cols[i].Name)
			}
		}
	}
	if len(exprs) == 0 {
		return nil, nil, false
	}
	return exprs, alias, true
}

// wherePlanAliasIndex is resolveAsName (resolve.c): the position of the result
// column whose EXPLICIT alias is zName, or -1. Only an explicit "AS x" counts --
// ENAME_NAME is set by sqlite3ExprListSetName, which the grammar calls only for
// a written alias.
func wherePlanAliasIndex(name string, outAlias []string) int {
	if name == "" {
		return -1
	}
	for i, a := range outAlias {
		if a != "" && equalFoldName(a, name) {
			return i
		}
	}
	return -1
}

// wherePlanHasDistinctAgg reports whether any aggregate call in the select list
// or HAVING is a DISTINCT one -- select.c's pDistinct, which adds
// WHERE_WANT_DISTINCT|WHERE_AGG_DISTINCT to wctrlFlags and a second result set
// this port does not model.
func wherePlanHasDistinctAgg(stmt *SelectStmt) bool {
	found := false
	var walk func(Expr)
	walk = func(e Expr) {
		if found || e == nil {
			return
		}
		if f, ok := e.(FuncExpr); ok && f.Distinct {
			found = true
			return
		}
		wherePlanWalkChildren(e, walk)
	}
	for _, sc := range stmt.Columns {
		if !sc.Star {
			walk(sc.Expr)
		}
	}
	walk(stmt.Having)
	return found
}

// wherePlanWholeTableDistinctArg is tag-select-0822's pDistinct: single is
// true, with the argument, when the statement's one aggregate call (after
// analyzeAggregate's deduplication) is DISTINCT with one argument and no column
// is referenced outside an aggregate call. ok is false for a shape this does
// not follow: a DISTINCT min()/max(), or an argument list not of one term.
func wherePlanWholeTableDistinctArg(stmt *SelectStmt) (arg Expr, single, ok bool) {
	if !wherePlanSingleDistinctAgg(stmt) {
		return nil, false, true
	}
	var call *FuncExpr
	bare := false
	var walk func(Expr, bool)
	walk = func(e Expr, inAgg bool) {
		if e == nil {
			return
		}
		switch x := e.(type) {
		case FuncExpr:
			if isAggregateCall(x) {
				if call == nil {
					cp := x
					call = &cp
				}
				inAgg = true
			}
		case ColumnExpr:
			if !inAgg {
				bare = true
			}
		case SubqueryExpr, ExistsExpr:
			return
		}
		wherePlanWalkChildren(e, func(ch Expr) { walk(ch, inAgg) })
	}
	for _, sc := range stmt.Columns {
		if sc.Star {
			bare = true
			continue
		}
		walk(sc.Expr, false)
	}
	walk(stmt.Having, false)
	for _, ot := range stmt.OrderBy {
		walk(ot.Expr, false)
	}
	if call == nil {
		return nil, false, false
	}
	switch r33sFoldIdent(call.Name) {
	case "min", "max":
		return nil, false, false
	}
	args := call.walkArgs()
	if len(args) != 1 || call.Filter != nil {
		return nil, false, false
	}
	if bare {
		return nil, false, true
	}
	return args[0], true, true
}

// wherePlanSingleDistinctAgg reports C's exact precondition for the GROUP BY
// arm's distFlag (select.c:8483-8492): one aggregate call site after
// deduplication, and it is DISTINCT. It feeds wantDistinct, so it must match C
// exactly (wherePlanHasDistinctAgg is the deliberately wider decline test). The
// walk covers select list, HAVING and ORDER BY and dedups identical calls as
// analyzeAggregate does (expr.c:7484).
func wherePlanSingleDistinctAgg(stmt *SelectStmt) bool {
	var calls []FuncExpr
	var walk func(Expr)
	walk = func(e Expr) {
		if e == nil {
			return
		}
		if f, ok := e.(FuncExpr); ok && isAggregateCall(f) {
			calls = append(calls, f)
		}
		wherePlanWalkChildren(e, walk)
	}
	for _, sc := range stmt.Columns {
		if !sc.Star {
			walk(sc.Expr)
		}
	}
	walk(stmt.Having)
	for _, ot := range stmt.OrderBy {
		walk(ot.Expr)
	}
	calls = dedupMinMaxCalls(calls)
	return len(calls) == 1 && calls[0].Distinct
}

// wherePlanMinMaxQuery ports minMaxQuery (select.c): a whole-table aggregate
// whose ONE aggregate call is min(X) or max(X) with a single argument, no
// FILTER and no window, hands sqlite3WhereBegin "ORDER BY X" (descending for
// max) as its pOrderBy. Anything else hands it nothing.
//
// The C's precondition is "p->pGroupBy==0 && p->pHaving==0 && pAggInfo->nFunc==1",
// i.e. exactly one aggregate CALL anywhere in the statement.
func wherePlanMinMaxQuery(stmt *SelectStmt) (bool, string, Expr) {
	if len(stmt.GroupBy) > 0 || stmt.Having != nil {
		return false, "", nil
	}
	var calls []FuncExpr
	var walk func(Expr)
	walk = func(e Expr) {
		if e == nil {
			return
		}
		if f, ok := e.(FuncExpr); ok && isAggregateCall(f) {
			calls = append(calls, f)
		}
		wherePlanWalkChildren(e, walk)
	}
	for _, sc := range stmt.Columns {
		if !sc.Star {
			walk(sc.Expr)
		}
	}
	// pAggInfo->nFunc counts every aggregate call the resolver reached, ORDER BY
	// included: "SELECT min(a) FROM t ORDER BY count(*)" has nFunc 2 and is not a
	// min/max query.
	for _, ot := range stmt.OrderBy {
		walk(ot.Expr)
	}
	// ...and it counts DISTINCT sites: analyzeAggregate looks each
	// TK_AGG_FUNCTION up in pAggInfo->aFunc[] with sqlite3ExprCompare
	// (expr.c:7484-7488) and reuses the entry it finds, so
	// "SELECT max(x), typeof(max(x))" is nFunc 1 and IS a min/max query.
	// Without this, that shape lost the seek and answered from the rowid scan --
	// cgo 1.0/real against this engine's 1/integer over a byte-distinct tie.
	calls = dedupMinMaxCalls(calls)
	if len(calls) != 1 {
		return false, "", nil
	}
	f := calls[0]
	if len(f.Args) != 1 || f.Star || f.Over != nil || f.Filter != nil || len(f.OrderBy) > 0 {
		return false, "", nil
	}
	if !equalFoldName(f.Name, "min") && !equalFoldName(f.Name, "max") {
		return false, "", nil
	}
	return true, f.Name, f.Args[0]
}

// wherePlanExprCanBeNull is sqlite3ExprCanBeNull (expr.c) over the shapes a
// min()/max() argument can take here: a NOT NULL column and a non-NULL literal
// cannot, everything else conservatively can.
func wherePlanExprCanBeNull(jts []joinedTable, scopes []tableScope, e Expr) bool {
	switch x := e.(type) {
	case ColumnExpr:
		tab, col, ok := wherePlanColumnRef(jts, scopes, e)
		if !ok || tab != 0 {
			return true
		}
		if col < 0 {
			return false // the rowid is never NULL
		}
		return col >= len(jts[0].tbl.cols) || !jts[0].tbl.cols[col].NotNull
	case LiteralExpr:
		return x.Val.Typ == Null
	}
	return true
}

// wherePlanExprIsConstant ports sqlite3ExprIsConstant(0, p) (exprNodeIsConstant,
// eCode 1) for ORDER BY terms that reference no table. Bound parameters are
// constant; columns, aggregates, subqueries and RAISE are not; every function
// answers false (C needs EP_ConstFunc), which the caller turns into a decline.
func wherePlanExprIsConstant(e Expr) bool {
	ok := true
	var walk func(Expr)
	walk = func(x Expr) {
		if !ok || x == nil {
			return
		}
		switch x.(type) {
		case LiteralExpr, ParamExpr:
			return
		case ColumnExpr, SubqueryExpr, ExistsExpr, FuncExpr:
			ok = false
			return
		}
		wherePlanWalkChildren(x, walk)
	}
	walk(e)
	return ok
}

// wherePlanWalkChildren visits every direct sub-expression of e. It is
// deliberately TOTAL over the node kinds this package builds; a node it does not
// recognise simply has no children walked, which every caller above treats as
// "cannot classify" through its own default.
func wherePlanWalkChildren(e Expr, visit func(Expr)) {
	switch x := e.(type) {
	case UnaryExpr:
		visit(x.X)
	case BinaryExpr:
		visit(x.L)
		visit(x.R)
	case IsNullExpr:
		visit(x.X)
	case CollateExpr:
		visit(x.X)
	case CastExpr:
		visit(x.X)
	case BetweenExpr:
		visit(x.X)
		visit(x.Lo)
		visit(x.Hi)
	case LikeExpr:
		visit(x.X)
		visit(x.Pattern)
		visit(x.Escape)
	case GlobExpr:
		visit(x.X)
		visit(x.Pattern)
	case InExpr:
		visit(x.X)
		for _, a := range x.List {
			visit(a)
		}
	case CaseExpr:
		visit(x.Base)
		for _, w := range x.Whens {
			visit(w.When)
			visit(w.Then)
		}
		visit(x.Else)
	case FuncExpr:
		for _, a := range x.Args {
			visit(a)
		}
		visit(x.Filter)
		for _, ob := range x.orderByExprs() {
			visit(ob)
		}
	case RowExpr:
		for _, a := range x.Elems {
			visit(a)
		}
	}
}

// wherePlanHasRangeRewrite reports whether an expression anywhere (nested ANDs
// included, as exprAnalyze walks them) contains an IN this port does not
// reproduce: only the empty list remains, which C's parser folds to a constant so
// there is no WhereTerm at all. BETWEEN, the value-list IN, the OR converted to
// an IN, and the subquery IN are all ported (wherePlanInShape,
// wherePlanInRhsRefuse).
func wherePlanHasRangeRewrite(e Expr) bool {
	found := false
	var walk func(Expr)
	walk = func(x Expr) {
		if found || x == nil {
			return
		}
		switch v := x.(type) {
		case InExpr:
			if len(v.List) == 0 && v.Sub == nil {
				found = true
				return
			}
			walk(v.X)
			for _, a := range v.List {
				walk(a)
			}
		case BetweenExpr:
			walk(v.X)
			walk(v.Lo)
			walk(v.Hi)
		case BinaryExpr:
			walk(v.L)
			walk(v.R)
		case UnaryExpr:
			walk(v.X)
		case IsNullExpr:
			walk(v.X)
		case CollateExpr:
			walk(v.X)
		case CastExpr:
			walk(v.X)
		case CaseExpr:
			walk(v.Base)
			for _, w := range v.Whens {
				walk(w.When)
				walk(w.Then)
			}
			walk(v.Else)
		case FuncExpr:
			for _, a := range v.walkArgs() {
				walk(a)
			}
		}
	}
	walk(e)
	return found
}

// wherePlanReduceOuterJoins ports outer join strength reduction (select.c
// tag-select-0220): if WHERE requires a column of a LEFT-joined item to be
// non-NULL, no NULL-extended row survives, so the join becomes inner before
// planning, removing its reorder barrier. The whole rewrite is done, since
// reordering without stopping NULL-extension would be wrong here:
//
//   - jointype &= ~(JT_LEFT|JT_OUTER): srcs[i].left = false, so emitJoinLevel
//     takes its inner branch and the item stops being a barrier;
//   - unsetJoinExpr re-tags its ON terms EP_InnerON: outerON becomes false for
//     them in wherePlanTermsFrom;
//   - its ON is already in WHERE in C: srcs[i].onToWhere = true.
//
// Cascading and ascending, as in C. RIGHT/FULL arms are unreachable (declined).
// Known divergence: C skips this for a compound arm after the first (!p->pPrior),
// which this cannot tell apart; it only affects loop order, never the row set.
func wherePlanReduceOuterJoins(jts []joinedTable, scopes []tableScope, srcs []joinSource, where Expr) {
	for i, r := range wherePlanOuterJoinsReduced(jts, scopes, srcs, where) {
		if !r {
			continue
		}
		srcs[i].left = false
		if srcs[i].on != nil {
			srcs[i].onToWhere = true
		}
	}
}

// wherePlanOuterJoinsReduced is that rewrite's DECISION, with no side effect:
// reduced[i] reports whether item i's LEFT join becomes an INNER one. It is
// separate from the application above because the ported planner has to plan
// UNDER the rewrite (whereItem.outer is an input to whereLoopAddAll's barrier
// accumulator) while the sources must only be rewritten once the plan succeeds
// -- srcs[i].left is read by other compilers too.
func wherePlanOuterJoinsReduced(jts []joinedTable, scopes []tableScope, srcs []joinSource, where Expr) []bool {
	return cOuterJoinsReduced(jts, scopes, srcs, where, false)
}

// cOuterJoinsReduced is tag-select-0220's loop over p->pWhere as C holds it:
// the WHERE with every ON clause ANDed onto the end in FROM order
// (sqlite3ProcessJoin), or, with onsFirst, the ON clauses ahead of the WHERE,
// where flattening a nested FROM puts them (flattenSubquery). The test is on
// the whole tree, not each conjunct: sqlite3ExprImpliesNonNullRow strips a
// TK_NOTNULL only where it recurses, so "X IS NOT NULL" as the right operand
// of an AND implies nothing. impliesNotNullRow prunes an EP_OuterON node, so
// an outer join's ON implies nothing but keeps its place; once its join is
// reduced (unsetJoinExpr) it counts in full for the items after it.
func cOuterJoinsReduced(jts []joinedTable, scopes []tableScope, srcs []joinSource, where Expr, onsFirst bool) []bool {
	reduced := make([]bool, len(srcs))
	tree := func() Expr {
		var e Expr
		if !onsFirst {
			e = where
		}
		for i := range srcs {
			on := srcs[i].on
			if on == nil {
				continue
			}
			if (srcs[i].left || srcs[i].rightOuter) && !reduced[i] {
				on = LiteralExpr{}
			}
			e = cExprAnd(e, on)
		}
		if onsFirst {
			e = cExprAnd(e, where)
		}
		return e
	}
	w := wherePlanNonNullWalk{jts: jts, scopes: scopes}
	var e Expr
	for i := range srcs {
		if !srcs[i].left || srcs[i].rightOuter {
			continue
		}
		if e == nil {
			e = tree()
		}
		w.iTab = i
		if wherePlanImpliesNonNullRow(e, w) {
			reduced[i] = true
			if srcs[i].on != nil {
				e = nil
			}
		}
	}
	return reduced
}

// cExprAnd is sqlite3ExprAnd: either side alone where the other is absent.
func cExprAnd(l, r Expr) Expr {
	switch {
	case l == nil:
		return r
	case r == nil:
		return l
	}
	return BinaryExpr{Op: "AND", L: l, R: r}
}

// leftJoinPinsOrder is whether the second of two FROM items is a LEFT JOIN
// where.c nests inside the first whatever the cost (whereLoopAddAll's
// mPrereq). Not one a WHERE term turns into an inner join before the plan
// (tag-select-0220): that one is nested by cost like any other.
func leftJoinPinsOrder(srcs []joinSource, scopes []tableScope, where Expr) bool {
	if len(srcs) != 2 || srcs[0].left || !srcs[1].left || srcs[0].rightOuter || srcs[1].rightOuter {
		return false
	}
	return !wherePlanOuterJoinsReduced(joinedTablesFor(srcs), scopes, srcs, where)[1]
}

// wherePlanImpliesNonNullRow ports sqlite3ExprImpliesNonNullRow (expr.c) for one
// top-level WHERE conjunct: e can be true only if some column of FROM item w.iTab
// is non-NULL. At the top, "A AND B" qualifies if either side does; inside the
// walk AND needs both (it may be under NOT or OR). "X IS NOT NULL" at the top
// walks X. A false negative only misses a reduction; a false positive would drop
// NULL-extended rows, so unknown nodes prune.
func wherePlanImpliesNonNullRow(e Expr, w wherePlanNonNullWalk) bool {
	e = wherePlanSkipCollateAndLikely(e)
	if e == nil {
		return false
	}
	if x, ok := e.(IsNullExpr); ok && x.Not { // TK_NOTNULL
		return w.walk(x.X)
	}
	for {
		b, ok := e.(BinaryExpr)
		if !ok || !equalFoldName(b.Op, "AND") || b.row != nil {
			break
		}
		if wherePlanImpliesNonNullRow(b.L, w) {
			return true
		}
		e = b.R
	}
	return w.walk(e)
}

// wherePlanSkipCollateAndLikely ports sqlite3ExprSkipCollateAndLikely (expr.c):
// EP_Skip is TK_COLLATE and EP_Unlikely is a likelihood()/likely()/unlikely()
// call, whose first argument replaces it.
func wherePlanSkipCollateAndLikely(e Expr) Expr {
	for {
		switch x := e.(type) {
		case CollateExpr:
			e = x.X
		case FuncExpr:
			switch r33sFoldIdent(x.Name) {
			case "likelihood", "likely", "unlikely":
				if len(x.Args) == 0 {
					return e
				}
				e = x.Args[0]
			default:
				return e
			}
		default:
			return e
		}
	}
}

// wherePlanNonNullWalk is impliesNotNullRow's Walker (expr.c), driven by walk
// below in place of sqlite3WalkExpr. The EP_OuterON prune is reproduced by the
// CALLER, which simply never passes an OUTER join's ON conjuncts in; the
// EP_InnerON prune only fires for isRJ, which the gate makes unreachable.
type wherePlanNonNullWalk struct {
	jts    []joinedTable
	scopes []tableScope
	iTab   int
	// coalesceIsFunc makes an unqualified name a RIGHT/FULL JOIN coalesces
	// prune, as the coalesce() lookupName builds for it does (TK_FUNCTION).
	coalesceIsFunc bool
}

// walk reports whether the walk sets eCode -- i.e. whether e forces some column
// of w.iTab to be non-NULL. "Prune" in the C becomes a plain false here (a
// pruned subtree can never set eCode); "Continue" becomes a walk of every child.
func (w wherePlanNonNullWalk) walk(e Expr) bool {
	// bothImplyNotNullRow: eCode is set only if BOTH arms separately imply it,
	// because "NOT (x AND y)" and "x OR y" can each be true on one arm alone.
	both := func(a, b Expr) bool { return w.walk(a) && w.walk(b) }
	switch x := e.(type) {
	case ColumnExpr:
		if w.coalesceIsFunc && x.Qualifier == "" && refIsRightJoinCoalesced(w.scopes, x) {
			return false
		}
		tab, _, ok := wherePlanColumnRef(w.jts, w.scopes, x)
		return ok && tab == w.iTab

	case IsNullExpr:
		return false // TK_ISNULL / TK_NOTNULL
	case FuncExpr, CaseExpr, RowExpr, LikeExpr, GlobExpr, MatchExpr:
		// TK_FUNCTION (LIKE/GLOB/MATCH are function calls in the C), TK_CASE and
		// TK_VECTOR. TK_TRUTH ("X IS TRUE") reaches here too: this package
		// desugars it into a CaseExpr, optionally under a NOT whose own arm
		// continues straight into that CaseExpr, so either spelling prunes.
		return false
	case SubqueryExpr, ExistsExpr:
		// sqlite3WalkSelect returns immediately when xSelectCallback is 0, and
		// these nodes have no other children, so the C never descends either.
		return false

	case BinaryExpr:
		if x.row != nil {
			// A desugared row value implies nothing, whatever its tree does:
			// every operand of it is a TK_VECTOR, which prunes (expr.c:6917),
			// and a vector IN's right-hand side is a SELECT, "(a,b) IN (VALUES
			// ...)", whose left the TK_IN arm never walks (expr.c:6957).
			return false
		}
		switch strings.ToUpper(x.Op) {
		case "IS", "IS NOT":
			return false // TK_IS / TK_ISNOT
		case "AND", "OR":
			return both(x.L, x.R)
		}
		// Every remaining operator -- the comparisons TK_EQ..TK_GE and the
		// arithmetic/concat/bitwise ones -- takes the C's default WRC_Continue.
		// (The virtual-table exception inside the comparison arm is unreachable:
		// the gate declines a virtual table.)
		return w.walk(x.L) || w.walk(x.R)

	case InExpr:
		// "x NOT IN ()" can be true of a NULL x, so only a NON-EMPTY value LIST
		// lets the walk descend; a subquery RHS (ExprUseXList false) never does.
		if x.Sub == nil && len(x.List) > 0 {
			return w.walk(x.X)
		}
		return false
	case BetweenExpr:
		// Either x implies it, or both bounds do -- the same for BETWEEN and NOT
		// BETWEEN, which the C reaches through a TK_NOT wrapper.
		return w.walk(x.X) || both(x.Lo, x.Hi)

	case UnaryExpr:
		return w.walk(x.X) // TK_NOT / TK_UMINUS / TK_UPLUS / TK_BITNOT: Continue
	case CastExpr:
		return w.walk(x.X)
	case CollateExpr:
		return w.walk(x.X)
	}
	// nil, a literal, a parameter (no children) -- and anything unrecognised,
	// which prunes because a false positive here is a wrong answer.
	return false
}

// wherePlanInertOpts lets a caller that knows more than the AST shows adjust the
// inertness test; used by the window peer-order guard (window_peer_order.go):
//
//   - sortExprs replaces the ORDER BY / GROUP BY / select-list walk standing in
//     for pWInfo->pOrderBy: sqlite3WindowRewrite hands the scan the innermost
//     window's PARTITION BY ++ ORDER BY (window.c:1002). An empty non-nil list
//     means no ordering question ("OVER ()").
//   - exempt declares one index harmless for the caller's question
//     (windowPeerConstantIndexFn).
//
// nil is the plain behavior.
type wherePlanInertOpts struct {
	sortExprs []Expr
	exempt    func(srcIdx int, idx *whereIndexInfo) bool
}

func (o *wherePlanInertOpts) sortOverride() ([]Expr, bool) {
	if o == nil || o.sortExprs == nil {
		return nil, false
	}
	return o.sortExprs, true
}

func (o *wherePlanInertOpts) isExempt(i int, idx *whereIndexInfo) bool {
	return o != nil && o.exempt != nil && o.exempt(i, idx)
}

// wherePlanIndexesInert reports whether every index on these tables yields no
// WhereLoop in whereLoopAddBtree, so SQLite's plan is the same as with no
// indexes. An index can produce a loop three ways, each closed here:
//
//   - whereLoopAddBtreeIndex: it only matches terms on the index's leading
//     column, so no index's leading column may appear anywhere in WHERE or ON
//     (wider than C, which only declines more). Skip-scan needs stat1, which
//     the caller declines.
//   - the full scan via index: needs indexMightHelpWithOrderBy (no key column
//     or rowid in any ordering term, over a superset of pOrderBy) or a
//     covering index narrower than the table (colUsed & colNotIdxed == 0 and
//     szIdxRow < szTabRow).
//   - the automatic index: columnIsGoodIndexCandidate rejects any column that
//     leads another index, which the first rule already excludes.
//
// NOT INDEXED makes a source inert outright (where.c:4054, 4070).
// wherePlanIndexList declines indexes it cannot rebuild exactly. pagerOf gives
// the pager owning srcs[i]'s indexes (never nil). Callers check that every
// source is a plain local rowid table under 63 columns with no generated column
// and that no catalog holds sqlite_stat1/stat4.
func wherePlanIndexesInert(pagerOf func(int) *ReadOnlyPager, c *compiler, jts []joinedTable, scopes []tableScope,
	srcs []joinSource, stmt *SelectStmt, colUsed []uint64, colUsedOK bool,
	opts *wherePlanInertOpts) bool {
	if !colUsedOK {
		// colUsed answers the covering test, and colUsedOK is also what
		// guarantees every node of the WHERE/ON walk below is one
		// wherePlanWalkColumns actually recognises -- an unrecognised node
		// reports an empty ColumnExpr, which would silently hide a constrained
		// leading column.
		return false
	}
	// The index walk below reads srcs[i]'s qualifier off stmt.From[i], which
	// holds only while resolveJoinSources maps FROM items to sources one for
	// one. Its one exception is a parenthesized join GROUP, which collapses a
	// whole span into a single source -- and that source carries a derived
	// program, which the caller's prerequisite walk already refuses. Assert the
	// correspondence here rather than rest a per-source read on that at a
	// distance: a misattributed NOT INDEXED would call a genuinely indexed
	// table inert, which is a WRONG ANSWER, not a gap.
	if len(srcs) != len(stmt.From) {
		return false
	}
	for i := range stmt.From {
		// INDEXED BY makes pProbe that one index and drops sPk entirely, so the
		// named index IS the scan -- never inert. NOT INDEXED is the opposite
		// and is handled per source in the index walk below.
		if stmt.From[i].IndexedBy != "" {
			return false
		}
	}

	// Every (table, column) pair the WHERE clause and the ON clauses mention.
	used := make([]uint64, len(srcs))
	resolved := true
	terms := splitTopLevelAnd(stmt.Where)
	for i := range srcs {
		terms = append(terms, splitTopLevelAnd(srcs[i].on)...)
	}
	for _, t := range terms {
		wherePlanWalkColumns(t, func(ce ColumnExpr) bool {
			tab, col, ok := wherePlanColumnRef(jts, scopes, ce)
			if !ok {
				// A QUALIFIED correlated reference into an enclosing query is not
				// "unresolved" the way an ambiguous or genuinely unknown name is
				// -- see wherePlanOuterRef's own doc comment. It constrains none
				// of THIS statement's own sources (the term is a constant as far
				// as this query's own WHERE-solving is concerned), so it drives
				// no index and is simply skipped rather than declined.
				if wherePlanOuterRef(c, ce) {
					return true
				}
				resolved = false
				return false
			}
			if col >= 0 && col < 63 {
				used[tab] |= uint64(1) << uint(col)
			}
			return true
		})
	}
	if !resolved {
		return false
	}

	// indexMightHelpWithOrderBy's input is pWInfo->pOrderBy: the ORDER BY, GROUP BY
	// or (for DISTINCT) the result set. Use the union of all three, a superset that
	// can only refuse more. The select list is included even with an ORDER BY
	// because an ordinal names a select-list expression.
	//
	// Two more sources: a lone DISTINCT aggregate argument, which select.c:8492 makes
	// pDistinct and sqlite3WhereBegin substitutes for a missing pOrderBy
	// (where.c:7048), so "SELECT group_concat(DISTINCT x) FROM t1" walks an index on
	// x; and a window's PARTITION BY ++ ORDER BY, which sqlite3WindowRewrite makes the
	// inner pOrderBy (window.c:1002), reached because wherePlanWalkColumns descends
	// into a self-contained OVER(...).
	sortCols := make([]uint64, len(srcs))
	sortRowid := make([]bool, len(srcs))
	overrideExprs, haveOverride := opts.sortOverride()
	if haveOverride || len(stmt.OrderBy) > 0 || len(stmt.GroupBy) > 0 || stmt.Distinct ||
		wherePlanHasDistinctAgg(stmt) || selectHasWindow(stmt) || orderByHasWindow(stmt) {
		markSort := func(ce ColumnExpr) bool {
			tab, col, ok := wherePlanColumnRef(jts, scopes, ce)
			if !ok {
				// See the identical carve-out on the WHERE/ON walk above: a
				// qualified correlated reference names no local source, so it is
				// no more a sort-order candidate here than an index-driving term
				// there.
				if wherePlanOuterRef(c, ce) {
					return true
				}
				resolved = false
				return false
			}
			if col < 0 {
				// "if( pExpr->iColumn<0 ) return 1": a rowid term is satisfied
				// by ANY index of a rowid table, every one of which ends in
				// XN_ROWID.
				sortRowid[tab] = true
			} else if col < 63 {
				sortCols[tab] |= uint64(1) << uint(col)
			}
			return true
		}
		if haveOverride {
			// The caller supplied the REAL ordering list; the three walks below
			// would only widen it back into the superset it is replacing.
			for _, e := range overrideExprs {
				wherePlanWalkColumns(e, markSort)
			}
		} else {
			for _, ot := range stmt.OrderBy {
				wherePlanWalkColumns(ot.Expr, markSort)
			}
			for _, e := range stmt.GroupBy {
				wherePlanWalkColumns(e, markSort)
			}
			for _, sc := range stmt.Columns {
				if sc.Star {
					// "*" names every column, so no index of a table it covers
					// can be shown inert this way.
					for i := range srcs {
						if sc.StarQualifier == "" || equalFoldName(scopes[i].name, sc.StarQualifier) {
							sortCols[i] = ^uint64(0)
						}
					}
					continue
				}
				wherePlanWalkColumns(sc.Expr, markSort)
			}
		}
		if !resolved {
			return false
		}
	}

	// exprIndexStmt is stmt only for a single-table statement: an
	// expression/partial index proven irrelevant to stmt.Where/Having/
	// GroupBy/OrderBy/Columns (where_plan_exprindex_skip.go) says nothing
	// about a JOIN's own ON clause, which this function does not inspect for
	// it -- so with more than one source, stay exactly as conservative as
	// before.
	var exprIndexStmt *SelectStmt
	if len(srcs) == 1 {
		exprIndexStmt = stmt
	}
	for i := range srcs {
		// NOT INDEXED is passed through, so this walks the chain whereLoopAddBtree walks:
		// just the fake sPk (where.c:4054), and the automatic-index block is skipped too
		// (where.c:4070), so the source is inert.
		idxs, szTabRow, ok := wherePlanIndexList(pagerOf(i), srcs[i].tbl, srcs[i].scope.tableName, "", stmt.From[i].NotIndexed, exprIndexStmt)
		if !ok {
			return false
		}
		for j := range idxs {
			idx := &idxs[j]
			if idx.ipk {
				continue // the fake sPk, which is the rowid scan the port already builds
			}
			// A caller that can show THIS index harmless for the question it is
			// asking -- not that it builds no loop, but that the loop it builds
			// delivers the rows in an order the caller does not care about --
			// says so here. See windowPeerConstantIndexFn (window_peer_order.go),
			// the only such caller: an index whose every key column is constant
			// inside a window peer group leaves rowid as the only surviving
			// order, which is the order this engine already produces.
			if opts.isExempt(i, idx) {
				continue
			}
			lead := idx.aiColumn[0]
			if lead < 0 || lead >= 63 {
				return false
			}
			if used[i]&(uint64(1)<<uint(lead)) != 0 {
				return false
			}
			if colUsed[i]&idx.colNotIdxed == 0 && idx.szIdxRow < szTabRow {
				return false
			}
			if sortRowid[i] {
				return false
			}
			for k := 0; k < idx.nKeyCol && k < len(idx.aiColumn); k++ {
				if c := idx.aiColumn[k]; c >= 0 && c < 63 && sortCols[i]&(uint64(1)<<uint(c)) != 0 {
					return false
				}
			}
		}
	}
	return true
}

// wherePlanIndexesProvablyInert is wherePlanIndexesInert with its prerequisites
// checked here: every index on every scanned table yields no WhereLoop, so SQLite
// plans as if none existed. For the aggregate anchor guard's access-path half,
// alongside anchorNoIndexInPlay, which rests on the same premise.
func wherePlanIndexesProvablyInert(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt,
	opts *wherePlanInertOpts) bool {
	if p == nil || stmt == nil || len(srcs) == 0 {
		return false
	}
	for i := range srcs {
		s := &srcs[i]
		// A DERIVED table, vtab or CTE hides its own FROM clause: which base
		// tables it reads -- and therefore which indexes are in play -- is not
		// visible from here. Everything else is whereLoopAddBtree's plain rowid
		// base-table arm, which is the only one whose loops this reasons about.
		if s.derived != nil || s.vtabItem != nil || s.cteItem != nil ||
			s.catalogScope != scopeAny ||
			s.tbl == nil || s.tbl.name == "" || s.tbl.withoutRowid {
			return false
		}
		// colUsed folds every column at or past bit 63 onto that one bit,
		// which this port does not reproduce -- see wherePlanColUsed. A
		// generated column no longer disqualifies the table outright: a
		// REFERENCE to one still floods every bit (colUsedBitsFor,
		// resolve.c:176-198), and wherePlanColUsed below applies that
		// correctly, so the covering test it feeds stays exact.
		if len(s.tbl.cols) >= 63 {
			return false
		}
	}
	// Index.hasStat1 gates both the skip-scan block and columnIsGoodIndexCandidate's
	// second rule, so any stat table anywhere a source could read from is a decline.
	pagers := make([]*ReadOnlyPager, len(srcs))
	for i := range srcs {
		owner := p.forDB(srcs[i].dbIdx)
		if owner == nil {
			return false
		}
		pagers[i] = owner
		rows, err := owner.Schema()
		if err != nil {
			return false
		}
		for j := range rows {
			if rows[j].Type == "table" && strings.HasPrefix(r33sFoldIdent(rows[j].Name), "sqlite_stat") {
				return false
			}
		}
	}

	scopes := tableScopesOf(srcs)
	wherePlanBindOuter(c, scopes)
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		jts[i] = joinedTable{tbl: srcs[i].tbl}
	}
	colUsed, colUsedOK := wherePlanColUsed(p, c, jts, scopes, srcs, stmt)
	return wherePlanIndexesInert(func(i int) *ReadOnlyPager { return pagers[i] },
		c, jts, scopes, srcs, stmt, colUsed, colUsedOK, opts)
}

// wherePlanRowidConstrained used to live here: it declined any WHERE or ON
// clause mentioning a ROWID, "the shape whose sPk loops whereLoopAddBtreeIndex
// prices and this port does not build". whereLoopAddBtreeIndex IS built now --
// it prices the fake sPk exactly as it does any other index -- so the decline
// went with it.

// colUsedBitsFor is sqlite3ExprColUsed (resolve.c:176-198): the colUsed bits for
// one reference to column col. An ordinary column gives its own bit; a generated
// column floods every bit of the table (resolve.c:171-174), keyed on the column
// referenced, not on the table having one. Callers guarantee fewer than 63
// columns, so no ALLBITS fallback is needed.
func colUsedBitsFor(cols []columnInfo, col int) uint64 {
	if col >= 0 && col < len(cols) && cols[col].IsGenerated() {
		return uint64(1)<<uint(len(cols)) - 1
	}
	return uint64(1) << uint(col)
}

// wherePlanBoundOuter resolves a name the planned FROM does not supply against
// the statement's context (tableScope.planOuter): an enclosing row, a trigger's
// NEW/OLD, an upsert's "excluded" or conflicting row. To where.c each is a
// constant for the scan, so it plans as one, carrying the column's affinity and
// declared collation into its comparison. ok false: not resolvable there.
func wherePlanBoundOuter(scopes []tableScope, ce ColumnExpr) (aff affinity, hasAff bool, coll string, hasColl bool, ok bool) {
	if len(scopes) == 0 || scopes[0].planOuter == nil {
		return
	}
	// Only a name the FROM clause does not supply at all: one it supplies but
	// the planner declined for its own reasons (ambiguous, a coalesced USING
	// column, a hidden one) is not an outer name, whatever an enclosing scope
	// also calls a column.
	own := scopes
	if ce.Qualifier == "" {
		// See wherePlanColumnRef: existsToJoin's items answer no unqualified name.
		own = nil
		for i := range scopes {
			if !scopes[i].fromExists {
				own = append(own, scopes[i])
			}
		}
	}
	if _, _, _, _, ferr := resolveColumnEx(&evalCtx{tables: own}, ce); ferr == nil ||
		strings.Contains(ferr.Error(), "ambiguous") {
		return
	}
	found, _, col, rowidIdx, err := resolveColumnEx(scopes[0].planOuter, ce)
	if err != nil || found == nil {
		return
	}
	if col == nil {
		if rowidIdx < 0 {
			return
		}
		return affInteger, true, "", false, true // a rowid: INTEGER, and no collation of its own
	}
	return col.Aff, !col.NoAffinity, col.Collation, !col.NoCollation, true
}

// wherePlanBindOuter sets the enclosing context wherePlanBoundOuter resolves
// against onto the planner's own copy of the statement's scopes.
func wherePlanBindOuter(c *compiler, scopes []tableScope) {
	if len(scopes) > 0 && c != nil {
		scopes[0].planOuter = c.enclosingAffCtx()
		scopes[0].planSelectWhere = c.outer == nil && c.rowOuter == nil && !c.onePassPlan
		if c.pager != nil {
			scopes[0].planCaseSensitiveLike = c.pager.caseSensitiveLike
			scopes[0].planUTF16LE = c.pager.encoding() == UTF16LE
			scopes[0].planPager = c.pager
		}
	}
}

// wherePlanOuterRef reports whether ce is a qualified reference resolving
// against an enclosing compile's scopes (c.outer, as compileColumn walks), i.e.
// a correlated reference. lookupName credits it to the outer item's colUsed
// (resolve.c:827), so it uses no local column. Unqualified names (possibly a
// select-list alias) and outer rowid references answer false.
func wherePlanOuterRef(c *compiler, ce ColumnExpr) bool {
	if c == nil || ce.Qualifier == "" {
		return false
	}
	lname := r33sFoldIdent(ce.Name)
	for oc := c.outer; oc != nil; oc = oc.outer {
		for i := range oc.scopes {
			if !equalFoldName(oc.scopes[i].name, ce.Qualifier) {
				continue
			}
			if _, hit := oc.scopes[i].colIndex[lname]; hit {
				return true
			}
		}
	}
	return false
}

// wherePlanColUsed computes SrcItem.colUsed for every source: bit N set when
// column N of that item is referenced anywhere in the statement. A rowid
// reference, the IPK included, sets no bit, which the automatic-index key is
// sensitive to ("... FROM a,b WHERE a.k=b.k" keys b's index (k, rowid)).
// Desugared USING/NATURAL conditions contribute bits like any reference, as
// sqlite3CreateColumnExpr does (resolve.c:864-889). A correlated name inside a
// subquery credits the enclosing item (r36dSubColUsed). ok is false for anything
// not reproducible: a compound arm, a window function, a schema-qualified
// column, an ambiguous name, or an unknown node.
func wherePlanColUsed(p *ReadOnlyPager, c *compiler, jts []joinedTable, scopes []tableScope, srcs []joinSource, stmt *SelectStmt) ([]uint64, bool) {
	if len(stmt.Compound) > 0 {
		return nil, false
	}
	out := make([]uint64, len(srcs))
	ok := true
	mark := func(ce ColumnExpr) bool {
		if ce.Schema != "" {
			ok = false
			return false
		}
		tab, col, found := wherePlanColumnRef(jts, scopes, ce)
		if !found {
			// Either a name this FROM clause does not supply (a select-list
			// alias or an outer reference, which SQLite resolves in another
			// NameContext and which therefore sets no bit here) or an ambiguous
			// one. wherePlanOuterRef distinguishes a QUALIFIED outer reference
			// from the genuinely unclassifiable rest (see its own doc comment);
			// everything else stays declined.
			if wherePlanOuterRef(c, ce) {
				return true
			}
			if _, _, _, _, bound := wherePlanBoundOuter(scopes, ce); bound {
				return true
			}
			// A bare TRUE/FALSE (or a double-quoted name under the legacy misfeature) naming
			// no column sets no colUsed bit: resolve.c:718-747 rewrites it to a literal
			// before colUsed accumulates. Only when c.outer == nil, since an unqualified
			// name could still resolve to a live outer column named true, which
			// wherePlanOuterRef does not recognize.
			if c.outer == nil && ce.Qualifier == "" && ce.FallbackLiteral != nil {
				return true
			}
			// A result-column alias no FROM item has a column for: lookupName
			// takes it from the select list (resolveAlias, resolve.c:688), a
			// copy of what the select list already credited.
			if ce.Qualifier == "" && selectAliasIndex(stmt, ce.Name) >= 0 && !anyScopeHasColumn(scopes, ce.Name) {
				return true
			}
			ok = false
			return false
		}
		if col >= 0 {
			out[tab] |= colUsedBitsFor(jts[tab].tbl.cols, col)
		}
		return true
	}
	// "*" and "t.*" expand to one name per column, each resolved through lookupName
	// (expandStar builds plain names, select.c:6216), so every column but the IPK
	// gets its bit, or the flood for a generated one. Columns hidden by USING still
	// get bits through the ON walk below.
	markStar := func(qual string) {
		for i := range srcs {
			if qual != "" && !equalFoldName(scopes[i].name, qual) || scopes[i].fromExists {
				continue // "*" was expanded before existsToJoin added that item
			}
			for c, ci := range srcs[i].tbl.cols {
				if ci.IsRowidAlias || ci.Hidden {
					continue
				}
				out[i] |= colUsedBitsFor(srcs[i].tbl.cols, c)
			}
		}
	}
	var sub func(*SelectStmt) bool
	crossDB := false
	for i := range srcs {
		if srcs[i].dbIdx != 0 {
			// r36dShadowOf resolves a nested FROM name against THIS pager's
			// schema; with a source read out of an ATTACHed file, an unqualified
			// name inside the subquery need not mean the same table. Page numbers
			// are file-local and so are names -- keep the old decline.
			crossDB = true
		}
	}
	if !crossDB {
		cteDefs := r36dWithCTEDefs(p.r36dScopeCTEDefs(), stmt.CTEs)
		sub = func(inner *SelectStmt) bool {
			if !r36dSubColUsed(p, inner, nil, cteDefs, 0, mark, nil) {
				ok = false
				return false
			}
			return true
		}
	}
	walk := func(e Expr) {
		if e != nil {
			wherePlanWalkColumnsSub(e, mark, sub)
		}
	}
	for _, sc := range stmt.Columns {
		if sc.Star {
			markStar(sc.StarQualifier)
			continue
		}
		walk(sc.Expr)
		walk(sc.blanked)
	}
	walk(stmt.Where)
	walk(stmt.Having)
	for _, e := range stmt.GroupBy {
		walk(e)
	}
	for _, ot := range stmt.OrderBy {
		// An ORDER BY that is a bare alias names that result column before any
		// FROM column (resolveAsName, resolve.c:1816), and credits nothing.
		if ce, isCol := ot.Expr.(ColumnExpr); isCol && ce.Qualifier == "" && ce.Schema == "" && selectAliasIndex(stmt, ce.Name) >= 0 {
			continue
		}
		walk(ot.Expr)
	}
	for i := range srcs {
		walk(srcs[i].on)
		out[i] |= scopes[i].existsColUsed
	}
	if !ok {
		return nil, false
	}
	return out, true
}

// selectAliasIndex is the position of the first result column stmt names
// name with AS, or -1.
func selectAliasIndex(stmt *SelectStmt, name string) int {
	for i, sc := range stmt.Columns {
		if sc.HasAlias && !sc.Star && equalFoldName(sc.Alias, name) {
			return i
		}
	}
	return -1
}

// anyScopeHasColumn reports whether some FROM item has a column called name.
func anyScopeHasColumn(scopes []tableScope, name string) bool {
	lname := r33sFoldIdent(name)
	for i := range scopes {
		if _, hit := scopes[i].colIndex[lname]; hit {
			return true
		}
	}
	return false
}

// wherePlanWalkColumns calls visit for every plain column reference in e,
// stopping early once visit answers false. It is TOTAL by construction: any
// node it does not recognise -- a subquery, EXISTS, IN-over-subquery, MATCH, a
// row value, a window or post-rewrite internal node -- reports itself through
// visit(ColumnExpr{}) with an empty name, which no scope can resolve, so the
// caller's own "did not resolve" decline covers it. That is deliberate: a leaf
// silently treated as column-free is exactly how a colUsed bit goes missing.
func wherePlanWalkColumns(e Expr, visit func(ColumnExpr) bool) bool {
	return wherePlanWalkColumnsSub(e, visit, nil)
}

// wherePlanWalkColumnsSub is wherePlanWalkColumns with a hook for nodes carrying
// a nested SELECT. With sub nil they report as unresolvable and the caller
// declines; wherePlanColUsed passes a hook to credit a subquery's outward names
// to enclosing items (where_plan_subcolused_r36d.go). wherePlanTermsFrom's
// colMask walk must not: a term with a subquery is refused by
// whereTermAnalyzable first.
func wherePlanWalkColumnsSub(e Expr, visit func(ColumnExpr) bool, sub func(*SelectStmt) bool) bool {
	switch x := e.(type) {
	case nil, LiteralExpr, ParamExpr:
		return true
	case groupKeyExpr, groupBareColExpr, groupAggExpr:
		// An ENCLOSING aggregate's per-group value, substituted into a nested
		// statement (sql_group.go): C's TK_AGG_COLUMN/TK_AGG_FUNCTION against an
		// outer AggInfo, which credits no column of this FROM clause.
		return true
	case whereFixedCol:
		return visit(x.col) // still a column to sqlite3ExprCoveredByIndex
	case ColumnExpr:
		return visit(x)
	case UnaryExpr:
		return wherePlanWalkColumnsSub(x.X, visit, sub)
	case BinaryExpr:
		return wherePlanWalkColumnsSub(x.L, visit, sub) && wherePlanWalkColumnsSub(x.R, visit, sub)
	case IsNullExpr:
		return wherePlanWalkColumnsSub(x.X, visit, sub)
	case CollateExpr:
		return wherePlanWalkColumnsSub(x.X, visit, sub)
	case CastExpr:
		return wherePlanWalkColumnsSub(x.X, visit, sub)
	case BetweenExpr:
		return wherePlanWalkColumnsSub(x.X, visit, sub) &&
			wherePlanWalkColumnsSub(x.Lo, visit, sub) && wherePlanWalkColumnsSub(x.Hi, visit, sub)
	case LikeExpr:
		return wherePlanWalkColumnsSub(x.X, visit, sub) &&
			wherePlanWalkColumnsSub(x.Pattern, visit, sub) && wherePlanWalkColumnsSub(x.Escape, visit, sub)
	case GlobExpr:
		return wherePlanWalkColumnsSub(x.X, visit, sub) && wherePlanWalkColumnsSub(x.Pattern, visit, sub)
	case SubqueryExpr:
		if sub == nil {
			return visit(ColumnExpr{})
		}
		return sub(x.Stmt)
	case ExistsExpr:
		if sub == nil {
			return visit(ColumnExpr{})
		}
		return sub(x.Stmt)
	case InExpr:
		if x.Sub != nil {
			if sub == nil {
				return visit(ColumnExpr{})
			}
			return wherePlanWalkColumnsSub(x.X, visit, sub) && sub(x.Sub)
		}
		if !wherePlanWalkColumnsSub(x.X, visit, sub) {
			return false
		}
		for _, a := range x.List {
			if !wherePlanWalkColumnsSub(a, visit, sub) {
				return false
			}
		}
		return true
	case CaseExpr:
		if x.Base != nil && !wherePlanWalkColumnsSub(x.Base, visit, sub) {
			return false
		}
		for _, w := range x.Whens {
			if !wherePlanWalkColumnsSub(w.When, visit, sub) || !wherePlanWalkColumnsSub(w.Then, visit, sub) {
				return false
			}
		}
		return x.Else == nil || wherePlanWalkColumnsSub(x.Else, visit, sub)
	case FuncExpr:
		if x.Over != nil {
			// A window call's arguments, PARTITION BY, ORDER BY and FILTER set colUsed bits
			// like any expression (resolve.c:1324, 1332-1341). Only a self-contained
			// "OVER (...)" is walked; a named window inherits from the WINDOW clause, not
			// visible here, so it stays opaque.
			if x.Over.Ref != "" {
				return visit(ColumnExpr{})
			}
			// A FILTER on a non-aggregate window function is invalid in C ("FILTER may not be
			// used with non-aggregate lead()"), but only the aggregate+window path here checks
			// it. Walking it would let such a statement be answered instead of rejected, so
			// stay opaque when a FILTER is present.
			if x.Filter != nil {
				return visit(ColumnExpr{})
			}
			for _, a := range x.Args {
				if !wherePlanWalkColumnsSub(a, visit, sub) {
					return false
				}
			}
			for _, e := range x.Over.PartitionBy {
				if !wherePlanWalkColumnsSub(e, visit, sub) {
					return false
				}
			}
			for _, ot := range x.Over.OrderBy {
				if !wherePlanWalkColumnsSub(ot.Expr, visit, sub) {
					return false
				}
			}
			if fr := x.Over.Frame; fr != nil {
				if fr.Start.Offset != nil && !wherePlanWalkColumnsSub(fr.Start.Offset, visit, sub) {
					return false
				}
				if fr.End.Offset != nil && !wherePlanWalkColumnsSub(fr.End.Offset, visit, sub) {
					return false
				}
			}
			return true
		}
		// A FILTER clause goes through the SAME NameContext walk every argument
		// does -- resolve.c:1352, "if( ExprHasProperty(pExpr, EP_WinFunc) ){
		// sqlite3WalkExpr(pWalker, pExpr->y.pWin->pFilter); }" on the
		// TK_AGG_FUNCTION arm -- so lookupName sets a colUsed bit for every
		// column in it, exactly like an argument's.
		if x.Filter != nil && !wherePlanWalkColumnsSub(x.Filter, visit, sub) {
			return false
		}
		for _, ob := range x.orderByExprs() {
			if !wherePlanWalkColumnsSub(ob, visit, sub) {
				return false
			}
		}
		for _, a := range x.Args {
			if !wherePlanWalkColumnsSub(a, visit, sub) {
				return false
			}
		}
		// A bare "count(*)" names no column at all, which is exactly why
		// select.c's tag-select-0410 has a "pItem->colUsed==0" case.
		return true
	default:
		return visit(ColumnExpr{})
	}
}

// sqliteExecOrder reads back the verdict markWherePlanEligibility stashed on each
// FROM item, or returns ok == false to leave the order to computeExecOrder. It
// reads rather than plans because planning needs the statement (which list
// becomes pOrderBy), and computeExecOrder only has []joinedTable.
//
// keys[level], when non-nil, is the b-tree the winning plan walks at that level
// (an automatic or real index), whose key decides that level's visit order. The
// plain rowid scan is a nil key, so emitJoinLoops leaves the cursor alone and can
// stream the outermost level. See OpAutoIndexOrder.
func sqliteExecOrder(jts []joinedTable, scopes []tableScope, where Expr) ([]int, []*autoIndexKey, bool) {
	if len(jts) < 1 || len(scopes) < len(jts) {
		return nil, nil, false
	}
	if len(jts) == 1 {
		// One FROM item: there is no loop ORDER to decide, only which index
		// SQLite scans it through -- which decides the order its rows arrive
		// in just as surely. markWherePlanIndexEligibility already priced it.
		if jts[0].idxOrderKey == nil {
			return nil, nil, false
		}
		return []int{0}, []*autoIndexKey{jts[0].idxOrderKey}, true
	}
	order := make([]int, len(jts))
	keys := make([]*autoIndexKey, len(jts))
	seen := make([]bool, len(jts))
	for i := range jts {
		k := jts[i].idxOrderKey
		if !jts[i].wherePlanOK || jts[i].tbl == nil || k == nil {
			return nil, nil, false
		}
		if k.level < 0 || k.level >= len(jts) || seen[k.level] {
			return nil, nil, false
		}
		seen[k.level] = true
		order[k.level] = i
		if len(k.cols) > 0 || k.multiOr != nil {
			keys[k.level] = k
		}
	}
	return order, keys, true
}

// wherePlanDecidedOrder reports whether the ported planner decided this FROM
// clause's row order: wherePlanOrder for several tables, the index-order winner
// for one. False means the fallback order, which matches C only by accident.
// Used by the aggregate anchor guard; it makes the same call as the codegen.
// Build jts with joinedTablesFor so the question is about the compiled FROM.
func wherePlanDecidedOrder(jts []joinedTable, scopes []tableScope, where Expr) bool {
	if hasRightOuter(jts) || hasGroups(jts) {
		// computeExecOrder answers FROM order outright for these and never
		// consults the port at all.
		return false
	}
	_, _, ok := sqliteExecOrder(jts, scopes, where)
	return ok
}

// onClausesStayInScope rejects an order this codegen cannot emit, which now
// concerns only an outer join's ON, still pinned to its own FROM item. An INNER
// item's ON is moved to the WHERE (onToWhere) and imposes no order constraint.
//
// An outer ON is not moved on purpose: C can move it only because the term is
// tagged EP_OuterON with the NULL-extended item's cursor, which keeps it from
// being tested early, makes it decide match versus NULL-extension, and feeds
// constraintCompatibleWithOuterJoin. Here the match flag lives at the item's
// nesting depth, so a moved outer ON would filter NULL-extended rows away,
// turning a LEFT JOIN into an inner one.
func onClausesStayInScope(jts []joinedTable, scopes []tableScope, order []int) bool {
	pos := make([]int, len(jts))
	for p, orig := range order {
		pos[orig] = p
	}
	for i, jt := range jts {
		if jt.on == nil || jt.onToWhere {
			continue
		}
		refs := map[int]bool{}
		collectTableRefs(jt.on, scopes, refs)
		for r := range refs {
			if r < len(pos) && pos[r] > pos[i] {
				return false
			}
		}
	}
	return true
}

// rightJoinItem is the index of the one RIGHT or FULL join item in srcs, -1
// for none, -2 for several.
func rightJoinItem(srcs []joinSource) int {
	r := -1
	for i := range srcs {
		if srcs[i].rightOuter {
			if r >= 0 {
				return -2
			}
			r = i
		}
	}
	return r
}

// reduceRightJoin makes the one RIGHT JOIN of srcs an INNER join where the
// WHERE cannot hold on a row that NULL-extends an item to its left (select.c
// tag-select-0220, the JT_LTORJ arm): the rows are the same, and C plans and
// runs the join as the inner one. Under JT_LTORJ every ON term is pruned
// (impliesNotNullRow), so only the WHERE's own terms are asked; an unqualified
// USING column is the right-hand table's, or a coalesce(), never the item's.
func reduceRightJoin(srcs []joinSource, stmt *SelectStmt) {
	r := rightJoinItem(srcs)
	if r < 1 || srcs[r].left || stmt.Where == nil || groupPresent(srcs) {
		return
	}
	w := wherePlanNonNullWalk{jts: joinedTablesFor(srcs), scopes: tableScopesOf(srcs), coalesceIsFunc: true}
	for _, t := range whereSplitTopAnd(stmt.Where) {
		for w.iTab = 0; w.iTab < r; w.iTab++ {
			if wherePlanImpliesNonNullRow(t, w) {
				srcs[r].rightOuter = false
				return
			}
		}
	}
}

// rightJoinMayReduce reports whether where could make C drop every RIGHT
// join of srcs, the first of them at f (select.c tag-select-0220): only an
// item left of f that the WHERE forces to be non-NULL does, and
// impliesNotNullRow finds one in a term that reads it, in both arms of an OR.
// The ON terms count for nothing there (EP_OuterON, and EP_InnerON under
// JT_LTORJ, are pruned). An unqualified USING column a RIGHT or FULL join
// coalesces is the right-hand table's or a coalesce(), neither left of f.
func rightJoinMayReduce(srcs []joinSource, f int, where Expr) bool {
	scopes := tableScopesOf(srcs)
	var reads func(Expr) map[int]bool
	reads = func(e Expr) map[int]bool {
		refs := map[int]bool{}
		if b, ok := e.(BinaryExpr); ok && b.row == nil && (equalFoldName(b.Op, "AND") || equalFoldName(b.Op, "OR")) {
			l, r := reads(b.L), reads(b.R)
			for i := range l {
				if r[i] || equalFoldName(b.Op, "AND") {
					refs[i] = true
				}
			}
			if equalFoldName(b.Op, "AND") {
				maps.Copy(refs, r)
			}
			return refs
		}
		var walk func(Expr)
		walk = func(x Expr) {
			switch t := x.(type) {
			case nil, LiteralExpr, ParamExpr, SubqueryExpr, ExistsExpr:
				// A subquery is never walked (sqlite3WalkSelect with no
				// xSelectCallback).
			case ColumnExpr:
				if t.Qualifier != "" || !refIsRightJoinCoalesced(scopes, t) {
					collectTableRefs(t, scopes, refs)
				}
			case InExpr:
				// TK_IN over a SELECT prunes.
				if t.Sub == nil {
					walkExprOperands(x, walk)
				}
			case FuncExpr, UnaryExpr, IsNullExpr, CollateExpr, CastExpr, BinaryExpr, BetweenExpr, LikeExpr, GlobExpr, RowExpr, CaseExpr:
				walkExprOperands(x, walk)
			default:
				collectTableRefs(e, scopes, refs)
			}
		}
		walk(e)
		return refs
	}
	for i := range reads(where) {
		if i < f {
			return true
		}
	}
	return false
}

// markRightJoinGroupVerdict stamps the GROUP BY verdicts of a FROM clause
// that keeps a RIGHT or FULL join, which no plan changes: "We need to do an
// actual sort for RIGHT JOIN" (where.c, nOBSat = 0), so C reads the groups
// back from its sorter and drops an ORDER BY that is the GROUP BY's list.
// One is kept where the WHERE cannot reduce them all (rightJoinMayReduce).
func markRightJoinGroupVerdict(srcs []joinSource, stmt *SelectStmt) {
	f := slices.IndexFunc(srcs, func(s joinSource) bool { return s.rightOuter })
	if len(stmt.GroupBy) == 0 || f == -1 || rightJoinMayReduce(srcs, f, stmt.Where) {
		return
	}
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		if srcs[i].tbl == nil {
			return
		}
		jts[i] = joinedTable{tbl: srcs[i].tbl}
	}
	ctl, ok := wherePlanSortCtlFor(jts, tableScopesOf(srcs), stmt)
	if !ok || !ctl.groupBy {
		return
	}
	for i := range srcs {
		srcs[i].groupsKnown, srcs[i].groupsSorted = true, false
		srcs[i].groupSorter = ctl.sortByGroup
	}
}

// rightJoinPlannable reports whether the ported planner may decide a FROM
// clause holding a RIGHT or FULL join. The shape is the one whose plan this
// port follows end to end: one RIGHT/FULL item, no WHERE and no INNER join ON
// (so select.c's outer-join simplification has nothing to reduce, and the
// unmatched-row sweep plans its table with no terms -- see
// rightJoinSweepKey).
func rightJoinPlannable(srcs []joinSource, stmt *SelectStmt) bool {
	r := rightJoinItem(srcs)
	if r < 0 || stmt == nil || stmt.Where != nil {
		return false
	}
	for i := range srcs {
		if srcs[i].on != nil && !srcs[i].left && !srcs[i].rightOuter {
			return false
		}
		if srcs[i].tbl == nil || srcs[i].tbl.withoutRowid {
			return false
		}
		// Base tables only: a subquery item (markCoroutineReruns) has no
		// index chain for the sweep's own plan to walk.
		if srcs[i].derived != nil || srcs[i].cteItem != nil || srcs[i].vtabItem != nil {
			return false
		}
	}
	return true
}

// rightJoinSweepKey plans the unmatched-row sweep of srcs[r], the RIGHT/FULL
// join item: sqlite3WhereRightJoinLoop runs a WhereBegin of its own over that
// table alone, with WHERE_RIGHT_JOIN (no automatic index) and the WHERE terms
// reading only tables already NULL-extended, of which rightJoinPlannable
// admits none. The key is the order its loop visits the table in; nil is the
// rowid scan.
func rightJoinSweepKey(p *ReadOnlyPager, srcs []joinSource, stmt *SelectStmt, r int, colUsed uint64, colUsedOK bool) (*autoIndexKey, bool) {
	s := &srcs[r]
	idxs, szTabRow, iok := wherePlanPartialIndexList(p, s.tbl, s.scope.tableName,
		stmt.From[r].IndexedBy, stmt.From[r].NotIndexed, stmt)
	if !iok || len(idxs) == 0 || (!colUsedOK && len(idxs) > 1) {
		return nil, false
	}
	nRowLogEst, szTabRow := wherePlanItemStats(p.forDB(s.dbIdx), s.tbl, idxs, szTabRow)
	it := whereItem{
		cols: s.tbl.cols, tabName: r33sFoldIdent(s.tbl.name),
		colUsedOK: colUsedOK, colUsed: colUsed, noRowid: s.tbl.withoutRowid,
		ipkIndex: s.tbl.ipkIndex, szTabRow: szTabRow, idxs: idxs,
		nRowLogEst: nRowLogEst, nRowLogEstSet: true,
		indexedBy: stmt.From[r].IndexedBy != "", notIndexed: stmt.From[r].NotIndexed,
		right: true,
	}
	key, _, ok := wherePlanSingleIndexKey(wherePlanInput{
		items: []whereItem{it}, sort: &whereSortCtl{}, noAutoIndex: true,
	}, false)
	return key, ok
}

// wherePlanVtab is a virtual-table item the ported solver takes: the hidden
// column each table-function argument binds (sqlite3WhereTabFuncArgs), and
// whether its module is generate_series.
type wherePlanVtab struct {
	hidden []int
	series bool
}

// wherePlanVtabItem admits a virtual-table source to the ported solver when its
// module's xBestIndex is ported: json_each and json_tree with one or two
// arguments, and generate_series with one to three. Each argument binds the
// module's next input column, its JSON and ROOT, or its START, STOP and STEP.
// An argument naming a column of another item makes that item a prerequisite of
// the module's only plan (vtabArgPrereq); a subquery or a node the walk does
// not know is not followed.
func wherePlanVtabItem(p *ReadOnlyPager, s joinSource) (vt wherePlanVtab, ok bool) {
	it := s.vtabItem
	if p == nil || it == nil || s.tbl == nil || !it.TableFunc || len(it.TableFuncArgs) == 0 || len(s.tbl.cols) >= 63 {
		return vt, false
	}
	mod, _, err := p.resolveVtabModuleForItem(*it)
	if err != nil {
		return vt, false
	}
	var inputs []string
	switch m := mod.(type) {
	case jsonEachModule:
		if m.name != "json_each" && m.name != "json_tree" {
			return vt, false
		}
		inputs = []string{"json", "root"}
	case seriesModule:
		inputs, vt.series = []string{"start", "stop", "step"}, true
	default:
		return vt, false
	}
	if len(it.TableFuncArgs) > len(inputs) {
		return vt, false
	}
	for _, name := range inputs {
		ci := slices.IndexFunc(s.tbl.cols, func(c columnInfo) bool { return c.Hidden && equalFoldName(c.Name, name) })
		if ci < 0 {
			return vt, false
		}
		vt.hidden = append(vt.hidden, ci)
	}
	for _, a := range it.TableFuncArgs {
		if !r41Walk(a, func(Expr) {}) {
			return vt, false
		}
	}
	return vt, true
}

// seriesBestIndexCost is seriesBestIndex's estimatedCost and estimatedRows
// for a call with nArgs arguments, as whereLoopAddVirtualOne takes them
// (rRun, nOut): with START and STOP, 2.0 (1.0 with STEP too) and 1000 rows;
// with START alone the default cost (SQLITE_BIG_DBL/2) and 2147483647 rows.
func seriesBestIndexCost(nArgs int) (rRun, nOut logEst) {
	if nArgs >= 2 {
		cost := 2.0
		if nArgs == 3 {
			cost = 1.0
		}
		return logEstFromDouble(cost), logEstFromInt(1000)
	}
	return logEstFromDouble(1e99 / 2), logEstFromInt(2147483647)
}

// seriesOrderConsumed is seriesBestIndex's orderByConsumed for item i called
// with nArgs arguments. allocateIndexInfo hands a module the ORDER BY only when
// every term but a constant is a bare column of it, none NULLS FIRST; the
// module consumes it when START and STOP are given and the first is its VALUE,
// in either direction, and walks the series that way (idxNum 0x08 or 0x10),
// as this engine's does where it is offered the ORDER BY (vtabOrderOffer).
// ok is false for a COLLATE on the item's column, not modelled.
func seriesOrderConsumed(sort *whereSortCtl, i, nArgs int) (ordered, ok bool) {
	if sort == nil || nArgs < 2 {
		return false, true
	}
	var first *whereSortTerm
	for k := range sort.ob {
		t := &sort.ob[k]
		if t.isConst {
			continue
		}
		if t.bigNull || t.tab != i || t.col == xnNoColumn {
			return false, true
		}
		if !t.bare {
			return false, false
		}
		if first == nil {
			first = t
		}
	}
	if first == nil || first.col != 0 {
		return false, true
	}
	return true, true
}

// wherePlanDistinctGroupPinned is the plan of the GROUP BY select.c rewrites
// a DISTINCT into (tag-select-0500), where its loops deliver the groups
// through a pinned term that converts the column: C's groups are then runs of
// that walk, so the join must walk it.
func wherePlanDistinctGroupPinned(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) ([]int, []*autoIndexKey, logEst, bool) {
	if !stmt.Distinct || len(stmt.OrderBy) == 0 || len(stmt.GroupBy) != 0 || stmt.distinctAsGroup ||
		selectIsAggregateQuery(stmt) || selectHasWindow(stmt) {
		return nil, nil, 0, false
	}
	cp := *stmt
	cp.distinctAsGroup = true
	order, keys, nRow, ok := wherePlanMultiTableOrder(p, c, srcs, &cp)
	if !ok || len(keys) == 0 || keys[0] == nil || !keys[0].groupOrderSat || !keys[0].pinConverts {
		return nil, nil, 0, false
	}
	return order, keys, nRow, true
}

// distinctGroupStmt is stmt as the GROUP BY select.c rewrites a DISTINCT into
// when its ORDER BY is the result set (tag-select-0500), or nil for any other
// statement. The row that GROUP BY's loop meets first is the one a DISTINCT
// keeps, so where the statement is not planned as written this one's plan
// says which duplicate that is; the statement still runs unplanned. The
// planner declines a statement C does not rewrite, an aggregate
// is never one, and where the duplicates cannot be told apart any loop
// answers alike.
func distinctGroupStmt(p *ReadOnlyPager, srcs []joinSource, stmt *SelectStmt) *SelectStmt {
	if !stmt.Distinct || len(stmt.OrderBy) == 0 || len(stmt.GroupBy) != 0 || stmt.distinctAsGroup ||
		selectIsAggregateQuery(stmt) {
		return nil
	}
	alike, near := distinctDuplicatesAlike(p, srcs, stmt)
	if alike || distinctLoopUnmodeled(p, srcs, stmt) {
		return nil
	}
	cp := *stmt
	cp.distinctAsGroup, cp.distinctNearAlike = true, near
	return &cp
}

// distinctLoopUnmodeled reports a join that reads an expression one of its
// tables has an index on. C may then walk that index, for its order
// (indexMightHelpWithOrderBy) or as covering (whereIsCoveringIndex); neither
// is modeled past a lone table, so the loop planned here need not be C's.
func distinctLoopUnmodeled(p *ReadOnlyPager, srcs []joinSource, stmt *SelectStmt) bool {
	if len(srcs) < 2 {
		return false
	}
	roots := []Expr{stmt.Where}
	for i := range srcs {
		roots = append(roots, srcs[i].on)
	}
	for _, sc := range stmt.Columns {
		roots = append(roots, sc.Expr)
	}
	for _, ot := range stmt.OrderBy {
		roots = append(roots, ot.Expr)
	}
	for i := range srcs {
		s := &srcs[i]
		if s.tbl == nil || s.derived != nil || s.cteItem != nil || s.vtabItem != nil {
			continue
		}
		idxs, _, ok := wherePlanIndexList(p, s.tbl, s.scope.tableName, "", false, stmt)
		if !ok {
			return true
		}
		for _, ix := range idxs {
			if !slices.ContainsFunc(ix.exprs, func(e Expr) bool { return e != nil }) {
				continue
			}
			for _, root := range roots {
				read := false
				if root != nil && !r41Walk(root, func(n Expr) {
					if _, isCol := n.(ColumnExpr); !isCol && exprCoveredByIndexExprs(n, ix.exprs) {
						read = true
					}
				}) || read {
					return true
				}
			}
		}
	}
	return false
}

// distinctDuplicatesAlike reports a result set whose equal rows are the same
// values, or which holds no two equal rows at all: either way the row a
// DISTINCT keeps shows nowhere in the answer. near is one whose equal rows
// differ only where a column holds both the integer -2^63 and the REAL equal
// to it.
func distinctDuplicatesAlike(p *ReadOnlyPager, srcs []joinSource, stmt *SelectStmt) (alike, near bool) {
	scopes := tableScopesOf(srcs)
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		jts[i] = joinedTable{tbl: srcs[i].tbl}
	}
	outExprs, _, ok := wherePlanSelectListExprs(stmt, jts, scopes)
	if !ok {
		return false, false
	}
	alike = true
	for _, e := range outExprs {
		// A COLLATE anywhere may be what the term compares by.
		if exprHasCollate(e) || !distinctTermAlike(srcs, jts, scopes, e, &near) {
			alike = false
			break
		}
	}
	if alike && !near || distinctRowsUnique(p, srcs, stmt, jts, scopes, outExprs) {
		return true, false
	}
	return false, alike
}

// distinctTermAlike reports an expression whose equal values are the same
// value: compared BINARY, and never both an integer and the REAL equal to it,
// nor both zeros of a REAL. A base table's column is one under an affinity
// that stores equal values one way (a REAL column holds 0.0 and -0.0, a
// typeless one 1 and 1.0); so is anything that answers only integers, text,
// blobs and NULL. An INTEGER or NUMERIC column keeps one REAL that equals an
// integer, -2^63 (sqlite3VdbeIntegerAffinity converts only what lies strictly
// inside the int64 range): *near is set where the expression reads one.
func distinctTermAlike(srcs []joinSource, jts []joinedTable, scopes []tableScope, e Expr, near *bool) bool {
	all := func(es ...Expr) bool {
		for _, x := range es {
			if x != nil && !distinctTermAlike(srcs, jts, scopes, x, near) {
				return false
			}
		}
		return true
	}
	switch e := e.(type) {
	case ColumnExpr, whereFixedCol:
		tab, col, ok := wherePlanColumnRef(jts, scopes, e)
		if !ok {
			return false
		}
		s := &srcs[tab]
		if s.tbl == nil || s.derived != nil || s.cteItem != nil || s.vtabItem != nil {
			return false
		}
		if col < 0 {
			return true
		}
		if col >= len(s.tbl.cols) {
			return false
		}
		ci := &s.tbl.cols[col]
		if ci.Collation != "" && !equalFoldName(ci.Collation, "BINARY") || ci.GeneratedExpr != "" {
			return false
		}
		if (ci.Aff == affNumeric || ci.Aff == affInteger) && col != s.tbl.ipkIndex {
			*near = true
		}
		return ci.Aff == affText || ci.Aff == affNumeric || ci.Aff == affInteger
	case LiteralExpr:
		return e.Val.Typ != Float && (e.coll == "" || equalFoldName(e.coll, "BINARY"))
	case IsNullExpr, InExpr, BetweenExpr, ExistsExpr:
		return true
	case UnaryExpr:
		switch e.Op {
		case "NOT":
			return true
		case "+":
			return all(e.X)
		}
	case BinaryExpr:
		switch e.Op {
		case "=", "==", "!=", "<>", "<", "<=", ">", ">=", "IS", "IS NOT", "AND", "OR", "||":
			return true
		}
	case CastExpr:
		// A CAST, like a unary plus, compares by its operand's collation.
		x := e.X
		for {
			if c, ok := x.(CastExpr); ok {
				x = c.X
			} else if u, ok := x.(UnaryExpr); ok && u.Op == "+" {
				x = u.X
			} else {
				break
			}
		}
		if tab, col, ok := wherePlanColumnRef(jts, scopes, x); ok {
			t := srcs[tab].tbl
			if t == nil || col >= len(t.cols) || col >= 0 && !equalFoldName(effectiveCollation(t.cols[col].Collation), "BINARY") {
				return false
			}
		} else if _, isCol := x.(ColumnExpr); isCol {
			return false
		}
		aff := typeAffinity(e.Type)
		return aff == affText || aff == affInteger || aff == affNone
	case CaseExpr:
		for _, w := range e.Whens {
			if !all(w.Then) {
				return false
			}
		}
		return all(e.Else)
	case FuncExpr:
		if e.Over != nil || e.Star || e.Distinct {
			return false
		}
		// Built-ins only: a registered function cannot take their names.
		switch r33sFoldIdent(e.Name) {
		case "ifnull", "coalesce":
			return all(e.Args...)
		case "nullif":
			return len(e.Args) == 2 && all(e.Args[0])
		case "typeof", "length", "octet_length", "instr", "unicode", "lower", "upper", "hex", "quote",
			"trim", "ltrim", "rtrim", "replace", "substr", "substring":
			return true
		}
	}
	return false
}

// distinctRowsUnique reports a result set no two rows of which are equal:
// every source is a base table with its rowid, or each column of a key no two
// of its rows share, among the terms under the key's collation. An outer
// join's NULL row comes once for each row of the other side.
func distinctRowsUnique(p *ReadOnlyPager, srcs []joinSource, stmt *SelectStmt, jts []joinedTable, scopes []tableScope, outExprs []Expr) bool {
	type term struct {
		col  int
		coll string
	}
	terms := make([][]term, len(srcs))
	for _, e := range outExprs {
		tab, col, ok := wherePlanColumnRef(jts, scopes, e)
		if !ok || srcs[tab].tbl == nil {
			continue
		}
		t := srcs[tab].tbl
		coll := "BINARY"
		if col >= 0 && col < len(t.cols) {
			coll = effectiveCollation(t.cols[col].Collation)
		}
		if col < 0 || !t.withoutRowid && col == t.ipkIndex {
			col = xnRowid
		}
		terms[tab] = append(terms[tab], term{col, coll})
	}
	for i := range srcs {
		s := &srcs[i]
		if s.tbl == nil || s.derived != nil || s.cteItem != nil || s.vtabItem != nil || len(terms[i]) == 0 {
			return false
		}
		has := func(col int, coll string) bool {
			if !s.tbl.withoutRowid && col == s.tbl.ipkIndex && col >= 0 {
				col = xnRowid
			}
			return slices.ContainsFunc(terms[i], func(t term) bool {
				return t.col == col && (col == xnRowid || equalFoldName(t.coll, effectiveCollation(coll)))
			})
		}
		if !s.tbl.withoutRowid && has(xnRowid, "") {
			continue
		}
		idxs, _, ok := wherePlanIndexList(p, s.tbl, s.scope.tableName, "", false, stmt)
		if !ok {
			return false
		}
		if !slices.ContainsFunc(idxs, func(ix whereIndexInfo) bool {
			if !ix.uniqNotNull && !ix.primaryKey || ix.partial != nil || ix.nKeyCol == 0 ||
				ix.nKeyCol > len(ix.aiColumn) || ix.nKeyCol > len(ix.azColl) {
				return false
			}
			for j, col := range ix.aiColumn[:ix.nKeyCol] {
				if col == xnExpr || !has(col, ix.azColl[j]) {
					return false
				}
			}
			return true
		}) {
			return false
		}
	}
	return true
}

// distinctSurvivor is how the row the loop C runs meets first in each group
// of duplicates is found from the scan this engine runs when it follows no
// plan: rowid order, or a WITHOUT ROWID table's PRIMARY KEY order.
type distinctSurvivor int

const (
	distinctSurvivorByLoop distinctSurvivor = iota // not by the scan's order: distinctJoinRank
	distinctSurvivorFirst                          // the scan's first
	distinctSurvivorBest                           // the first by a distinctBestPlan
)

// distinctBestPlan orders the duplicates of one group as the loop meets them:
// by the columns cols (xnRowid for a rowid, xnExpr for the index expression
// in exprs) of the FROM items src, each under colls and desc, and then as the
// scan reads them, or backward with last. keepReal is the sorter record's
// p5KeepReal, set where the plan is coded.
type distinctBestPlan struct {
	src      []int
	cols     []int
	exprs    []Expr
	colls    []string
	desc     []bool
	last     bool
	keepReal bool
	// sweep marks a RIGHT/FULL join's rank: its first value is NULL on the
	// rows the unmatched sweep reads, which the loop meets after every
	// other, and only says which of the two each later value orders (+1 the
	// sweep's rows, -1 the others, 0 both).
	sweep bool
	only  []int8
}

type distinctOrderCol struct {
	col  int
	coll string
	desc bool
}

// sameWalkOrder reports whether a and b walk a table's rows in one order:
// the same columns, each under the same collation and direction.
func sameWalkOrder(a, b *autoIndexKey) bool {
	if a == nil || b == nil || a.scanOrder != b.scanOrder || a.multiOr != nil || b.multiOr != nil || a.exprs != nil || b.exprs != nil || a.noNulls != nil || b.noNulls != nil ||
		!slices.Equal(a.cols, b.cols) || !slices.Equal(a.desc, b.desc) || len(a.colls) != len(b.colls) {
		return false
	}
	for i := range a.colls {
		if !equalFoldName(a.colls[i], b.colls[i]) {
			return false
		}
	}
	return true
}

// distinctSurvivorOf compares the order key walks the rows of one group in
// with the scan's. A key column the DISTINCT compares, under the collation it
// compares by, is equal across a group and orders nothing, as is one the
// WHERE pins. What is left of the key is the group's order: columns of the
// row, then the table's own key, which, likewise reduced, is the scan's order
// or its reverse.
func distinctSurvivorOf(p *ReadOnlyPager, srcs []joinSource, stmt *SelectStmt, key *autoIndexKey) (*distinctBestPlan, distinctSurvivor) {
	if key == nil {
		return nil, distinctSurvivorFirst
	}
	s := &srcs[0]
	if key.multiOr != nil || key.noNulls != nil || len(key.cols) == 0 ||
		len(key.colls) != len(key.cols) || len(key.desc) != len(key.cols) {
		return nil, distinctSurvivorByLoop
	}
	scopes := tableScopesOf(srcs)
	jts := []joinedTable{{tbl: s.tbl}}
	outExprs, _, ok := wherePlanSelectListExprs(stmt, jts, scopes)
	if !ok {
		return nil, distinctSurvivorByLoop
	}
	var terms []distinctOrderCol
	for _, e := range outExprs {
		if _, col, ok := wherePlanColumnRef(jts, scopes, e); ok {
			coll := "BINARY"
			if col >= 0 && col < len(s.tbl.cols) {
				coll = effectiveCollation(s.tbl.cols[col].Collation)
			}
			if !s.tbl.withoutRowid && col == s.tbl.ipkIndex {
				col = xnRowid
			}
			terms = append(terms, distinctOrderCol{col: col, coll: coll})
		}
	}
	reduce := func(cols []int, colls []string, desc []bool, from int) ([]distinctOrderCol, bool) {
		var out []distinctOrderCol
		for j := from; j < len(cols); j++ {
			if cols[j] == xnExpr {
				return nil, false
			}
			if !slices.ContainsFunc(terms, func(t distinctOrderCol) bool {
				return t.col == cols[j] && equalFoldName(t.coll, colls[j])
			}) {
				out = append(out, distinctOrderCol{col: cols[j], coll: colls[j], desc: desc[j]})
			}
		}
		return out, true
	}
	walk, ok := reduce(key.cols, key.colls, key.desc, key.nEq)
	if !ok {
		return nil, distinctSurvivorByLoop
	}
	scan := []distinctOrderCol{{col: xnRowid, coll: "BINARY"}}
	if s.tbl.withoutRowid {
		idxs, _, ok := wherePlanWithoutRowidIndexList(p, s.tbl, s.scope.tableName, "", 0, nil, false)
		if !ok || len(idxs) == 0 {
			return nil, distinctSurvivorByLoop
		}
		pk := &idxs[len(idxs)-1]
		if !pk.primaryKey || pk.nKeyCol > len(pk.aiColumn) {
			return nil, distinctSurvivorByLoop
		}
		n := pk.nKeyCol
		for j, ci := range pk.aiColumn[:n] {
			// The scan orders a key column by its declared collation.
			if ci < 0 || ci >= len(s.tbl.cols) || !equalFoldName(pk.azColl[j], effectiveCollation(s.tbl.cols[ci].Collation)) {
				return nil, distinctSurvivorByLoop
			}
		}
		if scan, ok = reduce(pk.aiColumn[:n], pk.azColl[:n], pk.aSortOrder[:n], 0); !ok {
			return nil, distinctSurvivorByLoop
		}
	} else if scan, ok = reduce([]int{xnRowid}, []string{"BINARY"}, []bool{false}, 0); !ok {
		return nil, distinctSurvivorByLoop
	}
	// The table's key is unique, so what the walk holds past it orders nothing.
	for at := 0; at+len(scan) <= len(walk); at++ {
		same, opposite := true, true
		for j, sc := range scan {
			w := walk[at+j]
			if w.col != sc.col || !equalFoldName(w.coll, sc.coll) {
				same, opposite = false, false
				break
			}
			same = same && w.desc == sc.desc
			opposite = opposite && w.desc != sc.desc
		}
		if !same && !opposite {
			continue
		}
		if at == 0 && same {
			return nil, distinctSurvivorFirst
		}
		best := &distinctBestPlan{last: !same}
		for _, w := range walk[:at] {
			// Read as a column of the row a rowid table's scan is on.
			if w.col < 0 || w.col >= len(s.tbl.cols) || !s.tbl.withoutRowid && w.col == s.tbl.ipkIndex || s.tbl.cols[w.col].IsGenerated() {
				return nil, distinctSurvivorByLoop
			}
			best.src = append(best.src, 0)
			best.cols = append(best.cols, w.col)
			best.exprs = append(best.exprs, nil)
			best.colls = append(best.colls, w.coll)
			best.desc = append(best.desc, w.desc)
		}
		return best, distinctSurvivorBest
	}
	return nil, distinctSurvivorByLoop
}

// distinctJoinRank is the order a join's loop meets rows in, as a
// distinctBestPlan: each level's key in nesting order, a table's own key
// ending its level since no two of its rows share one. The rank is total
// over the joined rows, so it finds the first whatever loop reads them. nil
// where a level's order is not columns of its row.
func distinctJoinRank(p *ReadOnlyPager, srcs []joinSource, stmt *SelectStmt, order []int, keys []*autoIndexKey) *distinctBestPlan {
	if len(order) != len(srcs) || len(keys) != len(order) {
		return nil
	}
	scopes := tableScopesOf(srcs)
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		s := &srcs[i]
		if s.tbl == nil || s.derived != nil || s.cteItem != nil || s.vtabItem != nil {
			return nil
		}
		jts[i] = joinedTable{tbl: s.tbl}
	}
	rj := -1
	for i := range srcs {
		if !srcs[i].rightOuter {
			continue
		}
		// The planner keeps FROM order across the one RIGHT/FULL join it
		// plans, and says how its sweep walks the operand.
		if rj >= 0 || i == 0 || !slices.Equal(order, identityOrder(len(order))) || keys[i] == nil || keys[i].rjSweep == nil {
			return nil
		}
		rj = i
	}
	outExprs, _, ok := wherePlanSelectListExprs(stmt, jts, scopes)
	if !ok {
		return nil
	}
	// A column the DISTINCT compares, under the collation it compares by,
	// is equal across a group and orders nothing.
	type term struct {
		tab, col int
		coll     string
	}
	var terms []term
	for _, e := range outExprs {
		if tab, col, ok := wherePlanColumnRef(jts, scopes, e); ok {
			t := srcs[tab].tbl
			coll := "BINARY"
			if col >= 0 && col < len(t.cols) {
				coll = effectiveCollation(t.cols[col].Collation)
			}
			if !t.withoutRowid && col == t.ipkIndex {
				col = xnRowid
			}
			terms = append(terms, term{tab, col, coll})
		}
	}
	levelOf := make([]int, len(srcs))
	for level, iTab := range order {
		levelOf[iTab] = level
	}
	// A rowid an outer level's column pins holds one value for each row of
	// the levels outside it.
	rowidOf := func(e Expr) (int, bool) {
		tab, col, ok := wherePlanColumnRef(jts, scopes, e)
		return tab, ok && !srcs[tab].tbl.withoutRowid && (col < 0 || col == srcs[tab].tbl.ipkIndex)
	}
	pinned := make([]bool, len(srcs))
	pin := func(conjuncts []Expr, only int) {
		for _, cj := range conjuncts {
			b, ok := cj.(BinaryExpr)
			if !ok || b.Op != "=" && b.Op != "==" {
				continue
			}
			for _, side := range [2][2]Expr{{b.L, b.R}, {b.R, b.L}} {
				tab, ok := rowidOf(side[0])
				other, _, isCol := wherePlanColumnRef(jts, scopes, side[1])
				if ok && isCol && (only < 0 || tab == only) && levelOf[other] < levelOf[tab] {
					pinned[tab] = true
				}
			}
		}
	}
	pin(splitTopLevelAnd(stmt.Where), -1)
	for i := range srcs {
		if srcs[i].left {
			pin(splitTopLevelAnd(srcs[i].on), i)
		} else {
			pin(splitTopLevelAnd(srcs[i].on), -1)
		}
	}
	best := &distinctBestPlan{}
	ownKey := func(s *joinSource) (own []int, colls []string, desc []bool, ok bool) {
		if !s.tbl.withoutRowid {
			return []int{xnRowid}, []string{"BINARY"}, []bool{false}, true
		}
		idxs, _, ok := wherePlanWithoutRowidIndexList(p, s.tbl, s.scope.tableName, "", 0, nil, false)
		if !ok || len(idxs) == 0 {
			return nil, nil, nil, false
		}
		pk := &idxs[len(idxs)-1]
		if !pk.primaryKey || pk.nKeyCol > len(pk.aiColumn) || pk.nKeyCol == 0 {
			return nil, nil, nil, false
		}
		return pk.aiColumn[:pk.nKeyCol], pk.azColl[:pk.nKeyCol], pk.aSortOrder[:pk.nKeyCol], true
	}
	if rj >= 0 {
		// The first table's key is NULL on the sweep's rows alone.
		own, colls, desc, ok := ownKey(&srcs[0])
		if !ok {
			return nil
		}
		best.sweep = true
		best.src, best.cols, best.exprs = []int{0}, []int{own[0]}, []Expr{nil}
		best.colls, best.desc, best.only = []string{colls[0]}, []bool{desc[0]}, []int8{0}
	}
	// level adds the order key walks iTab's rows in, nil for its own.
	level := func(iTab int, k *autoIndexKey, only int8) bool {
		s := &srcs[iTab]
		// The table's own key: no two rows share it, so it ends the level.
		own, pkColls, pkDesc, ok := ownKey(s)
		if !ok {
			return false
		}
		cols, colls, desc := own, pkColls, pkDesc
		var exprs []*selfRowExpr
		if k != nil && (len(k.cols) != 0 || k.multiOr != nil) {
			if k.multiOr != nil || k.noNulls != nil || len(k.colls) != len(k.cols) {
				return false
			}
			cols, colls, desc, exprs = k.cols, k.colls, k.desc, k.exprs
			if len(desc) == 0 {
				// An automatic index, ascending.
				desc = make([]bool, len(cols))
			}
			if len(desc) != len(cols) {
				return false
			}
			if at := slices.Index(cols, xnRowid); at >= 0 && s.tbl.withoutRowid {
				// An automatic index ends in the table's own key.
				cols = append(slices.Clone(cols[:at]), own...)
				colls = append(slices.Clone(colls[:at]), pkColls...)
				desc = append(slices.Clone(desc[:at]), pkDesc...)
			}
		}
		left := len(own)
		for j, col := range cols {
			if !s.tbl.withoutRowid && col == s.tbl.ipkIndex && col >= 0 {
				col = xnRowid
			}
			var expr Expr
			if col == xnExpr {
				if j >= len(exprs) || exprs[j] == nil || exprs[j].expr == nil {
					return false
				}
				expr = exprs[j].expr
			} else if col != xnRowid && (col < 0 || col >= len(s.tbl.cols) || s.tbl.cols[col].IsGenerated()) {
				return false
			}
			if expr != nil || !slices.ContainsFunc(terms, func(t term) bool {
				return t.tab == iTab && t.col == col && equalFoldName(t.coll, colls[j])
			}) {
				best.src = append(best.src, iTab)
				best.cols = append(best.cols, col)
				best.exprs = append(best.exprs, expr)
				best.colls = append(best.colls, colls[j])
				best.desc = append(best.desc, desc[j])
				if best.sweep {
					best.only = append(best.only, only)
				}
			}
			if slices.Contains(own, col) && !slices.Contains(cols[:j], cols[j]) {
				left--
			}
			if left == 0 {
				break
			}
		}
		return left == 0
	}
	for lv, iTab := range order {
		only := int8(0)
		if iTab == rj {
			if !level(iTab, keys[lv].rjSweep, 1) {
				return nil
			}
			only = -1
		}
		if !pinned[iTab] && !level(iTab, keys[lv], only) {
			return nil
		}
	}
	return best
}

// wherePlanDistinctGroup is the planner's verdict on a DISTINCT whose ORDER BY
// is its result set, which select.c rewrites into a GROUP BY
// (tag-select-0500): sat where the loop delivers the groups in that order, so
// C codes no sorter at all, and sorter where it reads the rows back from the
// GROUP BY sorter and drops the ORDER BY. Neither where the ORDER BY keeps
// its own sorter, or the planner does not decide. Only the verdict is taken;
// the statement is planned as before.
func wherePlanDistinctGroup(p *ReadOnlyPager, c *compiler, srcs []joinSource, stmt *SelectStmt) (sat, sorter bool) {
	if stmt == nil || c == nil || !stmt.Distinct || len(stmt.OrderBy) == 0 || len(stmt.GroupBy) != 0 || stmt.distinctAsGroup {
		return false, false
	}
	cp := *stmt
	cp.distinctAsGroup = true
	if len(srcs) == 1 {
		w := wherePlanWinner{flagsOnly: true}
		saved := c.planWinner
		c.planWinner = &w
		defer func() { c.planWinner = saved }()
		if _, _, ok := wherePlanSingleTableIndexOrder(p, c, srcs, &cp); !ok {
			return false, false
		}
		return w.groupOrderSat, w.groupSorter
	}
	_, keys, _, ok := wherePlanMultiTableOrder(p, c, srcs, &cp)
	if !ok || len(keys) == 0 || keys[0] == nil {
		return false, false
	}
	return keys[0].groupOrderSat, keys[0].groupSorter
}
