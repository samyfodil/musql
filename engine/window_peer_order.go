// The PEER-ORDER guard for window functions: the window-side twin of the
// aggregate ANCHOR guard (anchorPlanOrderProvable, vdbe_agg_codegen.go).
//
// A window function is computed over rows sorted by the window's PARTITION BY
// and ORDER BY keys. That sort does not resolve TIES: rows with equal keys are
// PEERS, and the order they end up in is the order they ARRIVED in. Real
// SQLite's arrival order is whatever plan its cost model picked --
// sqlite3WindowRewrite (window.c:1002-1013) moves the whole FROM/WHERE into a
// sub-select whose ORDER BY is the concatenation of the window's PARTITION BY
// and ORDER BY clauses, and sqlite3WhereBegin then serves that ORDER BY from
// whichever access path won, so a covering-index scan feeds the window in INDEX
// order. This engine always feeds it in ascending rowid order (even a secondary
// index seek is sorted back into it -- SeekIndexRowidsSegments, segment_seek.go).
//
// When the two differ, a peer group's internal order differs, and a window
// function that reads a row's POSITION within its peers reports different
// values. MEASURED, and the bug this file was written for:
//
//	CREATE TABLE t(a,b,c);
//	INSERT INTO t VALUES(3,'z',1),(1,'x',2),(2,'y',3),(1,'w',4),(3,'v',5);
//	SELECT lead(a) OVER (ORDER BY EXISTS(SELECT 1 FROM (SELECT 1))) FROM t
//	  ORDER BY 1;
//
// The window ORDER BY is a constant, so every row is a peer of every other and
// the arrival order is the whole answer. With no index both engines say
// NULL,1,1,2,3. After "CREATE INDEX ta ON t(a)" C SQLite says NULL,1,2,3,3
// -- a covering-index scan over ta delivers a ascending (1,1,2,3,3), so lead(a)
// is 1,2,3,3,NULL -- and this engine still said NULL,1,1,2,3. A different
// MULTISET, surviving the outer ORDER BY: a wrong answer, not a row-order
// difference.
//
// The guard is in two halves, exactly like the aggregate one:
//
//   - COMPILE time (windowPlan.orderStrict, armed in compileScanWindow): is the
//     arrival order provably C SQLite's? This asks anchorPlanOrderProvable,
//     the same question and the same proof the anchor guard asks -- the ported
//     planner decided this statement's access path and loop order, or no index
//     exists for either engine to walk.
//
//   - RUN time (windowPeerAmbiguous, below): did the rows actually PRODUCE a
//     tie? An unproven order costs nothing at all unless two rows really are
//     peers, which is a property of the stored values and cannot be decided
//     from the statement text. This is the same "arm a run-time test rather
//     than decline outright" shape armOrderSensitive uses, and for the same
//     reason: declining every window query over an indexed table at compile
//     time would cost whole common shapes that cannot diverge.
package engine

import (
	"fmt"
	"slices"
)

// windowGroupSortDesc is the direction C sorts each GROUP BY term under a
// window by: the aggregate query is the innermost window sub-select, ordered
// by that window's keys, and sqlite3Select copies the DESC bit of each ORDER
// BY term onto the GROUP BY term at its position where the two lists are as
// long ("if( sSort.pOrderBy && pGroupBy->nExpr==sSort.pOrderBy->nExpr )"),
// the same terms or not. nil is all ascending.
//
// flipped is whether that shows: groups the window's keys leave tied reach it
// in that order. A GROUP BY term that is one of the window's keys is the same
// in every row of a tie, whichever way it sorts. Where the innermost window
// is not known the directions are not either, and flipped is true.
func windowGroupSortDesc(stmt *SelectStmt, plan *windowPlan) (desc []bool, flipped bool) {
	if !stmt.winOverGroups || len(stmt.From) != 1 || stmt.From[0].Subquery == nil {
		return nil, false
	}
	inner := stmt.From[0].Subquery
	if len(inner.GroupBy) == 0 {
		return nil, false
	}
	if !plan.levelsKnown || len(plan.levelHeads) == 0 {
		return nil, true
	}
	spec := plan.calls[plan.levelHeads[len(plan.levelHeads)-1]].spec
	if spec == nil || len(spec.PartitionBy)+len(spec.OrderBy) != len(inner.GroupBy) {
		return nil, false
	}
	// A key as the aggregate query computes it, its columns being that
	// query's result columns.
	lifted := func(e Expr) Expr {
		return nfMapExpr(e, func(ce ColumnExpr) Expr {
			for _, col := range inner.Columns {
				if ce.Schema == "" && ce.Qualifier == "" && col.HasAlias && col.Alias == ce.Name {
					return col.Expr
				}
			}
			return ce
		}, func(s *SelectStmt) *SelectStmt { return s })
	}
	keys := make([]Expr, 0, len(inner.GroupBy))
	for _, e := range spec.PartitionBy {
		keys = append(keys, lifted(e))
	}
	for _, ot := range spec.OrderBy {
		keys = append(keys, lifted(ot.Expr))
	}
	for k, ot := range spec.OrderBy {
		if !ot.Desc {
			continue
		}
		at := len(spec.PartitionBy) + k
		if desc == nil {
			desc = make([]bool, len(inner.GroupBy))
		}
		desc[at] = true
		term := inner.GroupBy[at]
		if !slices.ContainsFunc(keys, func(key Expr) bool { return exprEqual(key, term) }) {
			flipped = true
		}
	}
	return desc, flipped
}

// windowGroupsArriveAsC is whether the groups of a GROUP BY reach the windows
// over them in C's order: no access path delivers the grouping, so C sorts
// the groups by its terms (Program.groupsSortedAsC), and the
// sub-select's ORDER BY, the innermost window's keys, sorts them again and
// leaves the tied ones in that order. It answers for the statement's LIMIT
// alone, whose rows are then the ones C shows.
func windowGroupsArriveAsC(stmt *SelectStmt, srcs []joinSource, plan *windowPlan) bool {
	return stmt.winOverGroups && plan.levelsKnown && len(srcs) == 1 && srcs[0].derived != nil && srcs[0].derived.groupsSortedAsC
}

// windowReadByPosition is whether body, the one FROM item of parent, is a
// window query of which parent reads only row_number() columns. With one
// window those number the rows as it delivers them, each partition from 1,
// so what parent reads is the same whichever rows of a tie take which
// number: the rest of each row, which does follow the order of the tie, is
// read by nothing. A column counts as read where parent names it anywhere,
// by name alone.
func windowReadByPosition(parent, body *SelectStmt) bool {
	if parent == nil || body == nil || len(parent.From) != 1 || parent.From[0].Subquery != body {
		return false
	}
	if len(body.Compound) != 0 || body.Distinct || len(body.OrderBy) != 0 || len(body.GroupBy) != 0 || body.Having != nil ||
		body.Limit != nil || body.Offset != nil || body.LimitParam != nil || body.OffsetParam != nil ||
		selectIsAggregateQuery(body) {
		return false
	}
	numbered := false
	for _, col := range body.Columns {
		if fc, ok := col.Expr.(FuncExpr); ok && !col.Star && fc.Over != nil && fc.Filter == nil && equalFoldName(fc.Name, "row_number") {
			numbered = true
			continue
		}
		if col.Star || !col.HasAlias || col.Alias == "" || selectTreeMentionsColumn(parent, col.Alias) {
			return false
		}
	}
	return numbered
}

// windowPeerAmbiguous reports whether this LEVEL's sorted partitions contain a
// peer group whose internal order is not forced -- two rows the window's ORDER
// BY calls equal (or, with no window ORDER BY at all, any two rows of the same
// partition, since then the whole partition is one peer group) that are not
// interchangeable.
//
// "Interchangeable" is the whole batch entry, rowid slots included, and that is
// deliberate rather than lazy: a projection may name rowid, so two rows whose
// COLUMNS agree can still produce different output rows when swapped. Peers
// that are byte-identical everywhere permute invisibly and are not a risk.
//
// parts must already be sorted by partitionAndOrder -- peers are adjacent only
// after that sort. windowPeerEnds is the same peer-boundary computation
// computeWindowCall itself uses (same keys, same collations), so the runs
// walked here are exactly the peer groups the functions will see.
func (m *vdbe) windowPeerAmbiguous(plan *windowPlan, lvl windowCall, parts [][]int, peers *windowLevelPeers, batch *windowRows, vals [][]Value) (bool, error) {
	for pi, part := range parts {
		ends, err := m.levelPeerEnds(peers, pi, plan, lvl, part, batch, vals)
		if err != nil {
			return false, err
		}
		for i := 0; i < len(part); {
			j := ends[i]
			// Identity is transitive, so comparing every member of the run
			// against its first is enough to decide the whole run.
			ambiguous := false
			for k := i + 1; k < j; k++ {
				if !batch.identicalSlots(part[i], part[k], plan.peerSlots) {
					ambiguous = true
					break
				}
			}
			// The LOOP-ORDER escape: a run whose rows differ can still be
			// immune to which nesting won. See windowPeerLoopImmune.
			if ambiguous && plan.loopOnlyStrict && m.windowPeerLoopImmune(plan, batch, part[i:j]) {
				ambiguous = false
			}
			if ambiguous {
				return true, nil
			}
			i = j
		}
	}
	return false, nil
}

// windowPeerSlots is the batch-entry slots a swap of two peers could show
// through, when they are fewer than all of them; nil means every slot. With
// one window level, an output row is what the projection reads of its entry
// and the level's results, and those read the entry's operands only. So two
// peers that agree on the operands and on what the projection reads give the
// same output rows in either order, whatever else their entries hold: over
// "SELECT row_number() OVER () FROM a, b" every peer differs in a's and b's
// columns and rowids, and none of them shows. A second level pairs its own
// results with this one's, which a swap does show, and a projection with an
// instruction whose reads are not known is read as reading everything.
func windowPeerSlots(plan *windowPlan) []int {
	p := plan.proj
	if p == nil || p.prog == nil || len(windowLevels(plan.calls)) != 1 {
		return nil
	}
	for _, call := range plan.calls {
		if call.stepArgs != nil {
			return nil
		}
	}
	read, ok := windowProjReads(plan)
	if !ok {
		return nil
	}
	slots := []int{}
	for i, r := range read {
		if r {
			slots = append(slots, i)
		}
	}
	if len(slots) == len(read) {
		return nil
	}
	for i := range plan.nOps {
		slots = append(slots, len(read)+i)
	}
	return slots
}

// windowProjReads is which of a batch entry's [cols..] and rowid slots the
// projection reads, or false when an instruction's reads are not known.
func windowProjReads(plan *windowPlan) ([]bool, bool) {
	p := plan.proj
	if p == nil || p.prog == nil {
		return nil, false
	}
	read := make([]bool, plan.nCols+plan.nRowids)
	mark := func(r int) {
		switch {
		case r >= p.colBase && r < p.colBase+plan.nCols:
			read[r-p.colBase] = true
		case r >= p.rowidReg && r < p.rowidReg+plan.nRowids:
			read[plan.nCols+r-p.rowidReg] = true
		}
	}
	for _, in := range p.prog.Insns {
		reads, _, ok := recArmOperands(in)
		if !ok {
			return nil, false
		}
		for _, r := range reads {
			mark(r)
		}
	}
	for _, r := range p.resultReg {
		mark(r)
	}
	return read, true
}

// windowEntriesIdentical reports whether two batch entries are byte-identical
// in every slot -- columns, rowids and lowered operands alike. valuesIdentical
// is the same test the aggregate order-risk latch uses (sql_agg.go): equal
// under sqlite3MemCompare is NOT enough, since INTEGER 1 and REAL 1.0 compare
// equal and report differently.
func windowEntriesIdentical(a, b []Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !valuesIdentical(a[i], b[i]) {
			return false
		}
	}
	return true
}

// windowCallPeerSensitive reports whether this call's VALUE can change when two
// peers are swapped.
//
//   - rank/dense_rank/percent_rank/cume_dist are defined on the peer GROUP --
//     every member takes the group's first position (computeWindowCall), and
//     cume_dist takes the group's end -- so a permutation inside the group
//     cannot move any of them.
//   - row_number and ntile are pure POSITION within the partition.
//   - lead/lag read the row N places away in the partition ORDER.
//   - first_value/last_value/nth_value read a POSITION within the frame, which
//     for a tied frame edge is a peer -- unless the value they read there is a
//     constant, the same at every position (window1.test 73.3's
//     "nth_value(15,2) OVER()"): then only the frame's SIZE counts, which is
//     the aggregate rule below.
//   - an ordinary aggregate used as a window function reads its FRAME, and the
//     frame is peer-based in every mode but ROWS: RANGE bounds are decided by
//     ORDER BY VALUE comparisons and GROUPS bounds by peer-group counts
//     (window.c's windowCodeRangeTest / eStart handling), so peers share a
//     frame, while a ROWS frame counts physical rows and a swap moves the
//     boundary across the pair. EXCLUDE does not change that -- CURRENT ROW,
//     GROUP and TIES all remove rows by IDENTITY or by peer group, never by
//     position.
//
// A peer-invariant AGGREGATE still has an order-sensitive ACCUMULATION over the
// frame it shares (group_concat appends in arrival order, sum's rounding is
// order-dependent). That half is not decided here: windowAggregate arms the
// accumulator's own orderStrict instead, so the existing per-value risk latch
// (aggItem.orderRiskErr, sql_agg.go) declines only the frames that really did
// depend on the order.
func windowCallPeerSensitive(call windowCall) bool {
	switch call.name {
	case "rank", "dense_rank", "percent_rank", "cume_dist":
		return false
	case "row_number", "ntile", "lead", "lag":
		return true
	case "first_value", "last_value", "nth_value":
		if len(call.args) == 0 || !exprIsConstantValue(call.args[0]) {
			return true
		}
	}
	if call.spec == nil || call.spec.Frame == nil || call.spec.Frame.Mode != FrameRows {
		return false
	}
	// "ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING" counts
	// physical rows to a boundary that is the partition's own end either way,
	// so it is the WHOLE partition for every row -- the same set a peer-based
	// frame gives, arrived at by counting rather than by comparing. EXCLUDE
	// does not change that: CURRENT ROW removes the row itself, GROUP and TIES
	// remove its peer group, and all three are identity- or peer-keyed, never
	// positional. Measured: this is windowpushd.test 2.x's
	// "max(max(z)) OVER (PARTITION BY sum(y) ROWS BETWEEN UNBOUNDED PRECEDING
	// AND UNBOUNDED FOLLOWING)", three statements that have no positional
	// dependence at all.
	f := call.spec.Frame
	return !(f.Start.Type == FrameUnboundedPreceding && f.End.Type == FrameUnboundedFollowing)
}

// errWindowPeerOrder is the decline windowCallPeerSensitive produces. It names
// the function so the decline bucket is readable per call, and keeps a leading
// phrase shared with errAnchorPlanOrder's family so a census still groups the
// two together as one root cause.
func errWindowPeerOrder(name string) error {
	return fmt.Errorf("%w: %s() OVER a peer group whose internal order is not provably C SQLite's -- the window's own ORDER BY leaves these rows tied and the scan that broke the tie may be an index one (see windowPeerAmbiguous)", errVDBEUnsupported, name)
}

// windowArrivalOrderProvable is the guard's COMPILE half: is the order rows
// reach OpWindowAppend in provably the order C SQLite feeds its own window
// sorter?
//
// It is anchorPlanOrderProvable (vdbe_agg_codegen.go) with its two PORTED-
// PLANNER disjuncts deliberately left out, because both of them model the
// pOrderBy select.c hands sqlite3WhereBegin for an ORDINARY statement, and a
// window statement's is a different list entirely: sqlite3WindowRewrite
// (window.c:1002-1013) moves the FROM/WHERE into a sub-select whose ORDER BY is
// the concatenation of the window's PARTITION BY and ORDER BY clauses --
//
//	pSort = exprListAppendList(pParse, 0, pMWin->pPartition, 1);
//	pSort = exprListAppendList(pParse, pSort, pMWin->pOrderBy, 1);
//
// -- and that is what decides which loop wins. The port says so itself:
// wherePlanSortCtlFor (where_plan_gate.go) declines "a WINDOW function,
// which routes to a different compiler here and to sqlite3WindowCodeStep
// there", so wherePlanIndexOrderDecided is false for every window statement
// anyway. wherePlanIndexesProvablyInert is the one that would be UNSOUND rather
// than merely useless: its indexMightHelpWithOrderBy half is computed only when
// the statement carries an outer ORDER BY / GROUP BY / DISTINCT / DISTINCT
// aggregate, so "SELECT lead(a) OVER (ORDER BY b) FROM t" with an index on b
// would be called inert while C walks that very index to satisfy pSort.
//
// What is left is the blunt, sound pair: no index for either engine to walk
// (anchorNoIndexInPlay), no WHERE_MULTI_OR loop whose rows arrive as a
// concatenation of sub-scans (anchorMultiOrInPlay), and a join loop order this
// engine reproduces (anchorLoopOrderProvable).
func windowArrivalOrderProvable(p *ReadOnlyPager, c *compiler, srcs []joinSource, scopes []tableScope,
	stmt *SelectStmt, calls []windowCall, levels []int) bool {
	return windowScanPathProvable(p, c, srcs, scopes, stmt, calls, levels) &&
		anchorLoopOrderProvable(srcs, scopes, stmt.Where)
}

// windowScanPathProvable is windowArrivalOrderProvable's ACCESS-PATH half on
// its own: every source is read by the path this engine reads it by, whatever
// order the loops around them end up nested in. Split out because the LOOP-ORDER
// half has a run-time escape the access-path half does not (see
// windowPeerLoopImmune), and that escape is only sound once this half holds.
//
// levels is a call of each of C's window classes, the statement's own first
// and the innermost last (windowBatchLevels).
func windowScanPathProvable(p *ReadOnlyPager, c *compiler, srcs []joinSource, scopes []tableScope,
	stmt *SelectStmt, calls []windowCall, levels []int) bool {
	if p == nil || len(levels) == 0 {
		return false
	}
	// "PRAGMA reverse_unordered_selects" makes whereReverseScanOrder
	// (where.c:6727) walk EVERY loop backwards, and it fires exactly when the
	// statement asks no ordering question -- "if( pWInfo->pOrderBy==0 &&
	// (db->flags & SQLITE_ReverseOrder)!=0 )" (where.c:7126). For a window
	// sub-select pOrderBy is pSort, so this can only bite a window with neither
	// PARTITION BY nor ORDER BY ("OVER ()") -- where the whole partition is one
	// peer group and a reversed scan is exactly the divergence this guard is
	// about. Refused outright rather than reasoned about.
	if p.ReverseUnorderedSelects() {
		return false
	}
	if anchorMultiOrInPlay(p, srcs, scopes, stmt) {
		return false
	}
	if windowUnflattenedBodyProved(p, srcs, stmt, calls[levels[len(levels)-1]].spec) {
		return true
	}
	if windowExprIndexOpen(p, windowSubSelectShape(stmt, calls[levels[len(levels)-1]].spec)) {
		return false
	}
	if windowSubSelectPlanProved(p, c, srcs, stmt, calls, levels[len(levels)-1]) {
		return true
	}
	if windowWithoutRowidUnfollowed(p, srcs, stmt, calls[levels[len(levels)-1]].spec) {
		return false
	}
	if !windowFlattenedPlansAlike(srcs, scopes, stmt, calls, levels) {
		return false
	}
	if anchorNoIndexInPlay(p, srcs, scopes, stmt) {
		return true
	}
	// An index that yields no WhereLoop at all leaves SQLite's loop set
	// identical to the no-index one, and an index whose every key column is
	// CONSTANT inside a peer group leaves rowid as the only order it can
	// impose -- which is the order this engine already produces. The first is
	// wherePlanIndexesProvablyInert's own question; the second is handed to it
	// as a per-index exemption, because the two have to be answered TOGETHER:
	// windowpushd.test's v3 carries one of each ("CREATE INDEX i1 ON t1(a)",
	// inert for a query that names neither a nor an ordering it could help;
	// "CREATE INDEX i2 ON t1(b)", not inert at all but keyed on the very column
	// the window partitions by), and a statement is provable only when every
	// index is one or the other.
	opts, ok := windowInertOpts(srcs, scopes, calls, levels)
	if !ok {
		return false
	}
	return wherePlanIndexesProvablyInert(p, c, srcs, stmt, opts)
}

// windowExprIndexOpen is whether where.c may read s through an index on an
// expression in a way the ported planner does not follow: a sort term
// (wherePathSatisfiesOrderBy's XN_EXPR arm, where.c:5375) or a term of the
// WHERE or of an ON clause (whereScanInitIndexExpr, where.c:461) may be that
// expression, once the flattener has brought the subqueries of s into it.
// Covering by one is followed (stmtCoveredByExprIndex). A term holding an
// indexed expression names every column that expression does.
func windowExprIndexOpen(p *ReadOnlyPager, s *SelectStmt) bool {
	names := map[string]bool{}
	any, known := false, true
	add := func(e Expr) {
		if e == nil {
			return
		}
		any = true
		known = known && wherePlanWalkColumns(e, func(ce ColumnExpr) bool {
			names[r33sFoldIdent(ce.Name)] = true
			return true
		})
	}
	var collect func(s *SelectStmt, depth int)
	collect = func(s *SelectStmt, depth int) {
		if depth > 8 {
			known = false
			return
		}
		add(s.Where)
		for _, ot := range s.OrderBy {
			ce, isCol := ot.Expr.(ColumnExpr)
			if !isCol {
				add(ot.Expr)
				continue
			}
			// A sort term may name a result column, and is then its
			// expression.
			for _, sc := range s.Columns {
				if _, bare := sc.Expr.(ColumnExpr); ce.Qualifier == "" && sc.HasAlias && equalFoldName(sc.Alias, ce.Name) && !bare {
					add(sc.Expr)
				}
			}
		}
		if s.Distinct {
			for _, sc := range s.Columns {
				if _, bare := sc.Expr.(ColumnExpr); !sc.Star && !bare {
					add(sc.Expr)
				}
			}
		}
		named := s.Where != nil || len(s.OrderBy) != 0
		for _, it := range s.From {
			add(it.On)
			named = named || it.On != nil || len(it.Using) != 0 || it.Natural
		}
		for _, it := range s.From {
			body, _, _, isSub := p.cSubqueryBody(it)
			if it.TableFunc || !isSub || body == nil {
				continue
			}
			arms := []*SelectStmt{body}
			for _, arm := range body.Compound {
				if arm.Stmt != nil {
					arms = append(arms, arm.Stmt)
				}
			}
			for _, arm := range arms {
				collect(arm, depth+1)
				// A term of s may name a column of the subquery.
				for _, sc := range arm.Columns {
					if _, bare := sc.Expr.(ColumnExpr); named && !sc.Star && !bare {
						add(sc.Expr)
					}
				}
			}
		}
	}
	collect(s, 0)
	if !any {
		return false
	}
	indexed, read := exprIndexColumns(p)
	if !read || !known {
		return !read || len(indexed) != 0
	}
	return slices.ContainsFunc(indexed, func(cols []string) bool {
		return !slices.ContainsFunc(cols, func(n string) bool { return !names[n] })
	})
}

// exprIndexColumns is, for each expression an index reachable from p holds,
// the columns it names. known is false where an index cannot be read.
func exprIndexColumns(p *ReadOnlyPager) (indexed [][]string, known bool) {
	if p == nil {
		return nil, false
	}
	for dbIdx := 0; dbIdx <= len(p.attachedReaders); dbIdx++ {
		owner := p.forDB(dbIdx)
		if owner == nil {
			return nil, false
		}
		rows, err := owner.Schema()
		if err != nil {
			return nil, false
		}
		for i := range rows {
			if rows[i].Type != "index" || rows[i].SQL == "" {
				continue
			}
			pci, perr := parseCreateIndexStmt(rows[i].SQL)
			if perr != nil {
				return nil, false
			}
			for _, e := range pci.exprs {
				if e == nil {
					continue
				}
				var cols []string
				if !wherePlanWalkColumns(e, func(ce ColumnExpr) bool {
					cols = append(cols, r33sFoldIdent(ce.Name))
					return true
				}) {
					return nil, false
				}
				indexed = append(indexed, cols)
			}
		}
	}
	return indexed, true
}

// windowWithoutRowidUnfollowed is whether a window query whose plan was not
// followed reads a WITHOUT ROWID table in a loop C picks under the window's
// keys: the table is an item of the FROM clause, or is under a subquery, view
// or CTE that C flattens into the sub-select. Such a table has no scan that
// is the only one: its PRIMARY KEY is an index, walked backwards for keys
// against its direction, and the rows the keys leave tied come out reversed.
// A subquery C leaves alone reads the table by a plan of its own. inner is
// the innermost window, whose keys order the sub-select.
func windowWithoutRowidUnfollowed(p *ReadOnlyPager, srcs []joinSource, stmt *SelectStmt, inner *WindowSpec) bool {
	if len(stmt.From) != len(srcs) {
		return p.reachesWithoutRowid(stmt.From, 0)
	}
	var asked *SelectStmt
	for i := range srcs {
		s := &srcs[i]
		if s.derived == nil && s.cteItem == nil {
			if s.tbl != nil && s.tbl.withoutRowid && s.vtabItem == nil {
				return true
			}
			continue
		}
		if !p.reachesWithoutRowid(stmt.From[i:i+1], 0) {
			continue
		}
		if asked == nil {
			asked = windowSubSelectShape(stmt, inner)
		}
		if flat, certain := p.cFlattens(asked, asked.From, i); flat || !certain {
			return true
		}
	}
	return false
}

// windowSubSelectShape is the sub-select a window query's FROM clause moves
// into, as flattenSubquery's restrictions see it: ordered by the keys of
// inner, the innermost window.
func windowSubSelectShape(stmt *SelectStmt, inner *WindowSpec) *SelectStmt {
	cp := *stmt
	cp.Columns, cp.OrderBy, cp.Windows = nil, nil, nil
	cp.Distinct = false
	cp.Limit, cp.LimitParam, cp.Offset, cp.OffsetParam = nil, nil, nil, nil
	cp.winSubSelect = true
	if inner != nil {
		for _, e := range inner.PartitionBy {
			cp.OrderBy = append(cp.OrderBy, OrderTerm{Expr: e})
		}
		cp.OrderBy = append(cp.OrderBy, inner.OrderBy...)
	}
	return &cp
}

// windowUnflattenedBodyProved is whether the one FROM item of a window query
// is a subquery, view or CTE that C leaves out of the sub-select and codes
// by a plan of its own, which this engine's body follows (derivedOrderAlone):
// a DISTINCT (4), an ORDER BY under a window with keys (11), an OFFSET (14),
// a MATERIALIZED CTE (28). The sub-select sorts those rows by
// the window's keys and leaves the tied ones as they came. A WHERE may be
// pushed into the body (pushDownWhereTerms) and plan it otherwise.
func windowUnflattenedBodyProved(p *ReadOnlyPager, srcs []joinSource, stmt *SelectStmt, inner *WindowSpec) bool {
	if len(srcs) != 1 || len(stmt.From) != 1 || stmt.Where != nil || stmt.winOverGroups || stmt.winSubLimit != nil ||
		len(stmt.Compound) != 0 || len(stmt.GroupBy) != 0 || stmt.Having != nil || selectIsAggregateQuery(stmt) {
		return false
	}
	s := &srcs[0]
	if !(s.derived != nil && s.derivedOrderAlone) && !(s.cteItem != nil && s.cteItem.orderAlone) {
		return false
	}
	asked := windowSubSelectShape(stmt, inner)
	flat, certain := p.cFlattens(asked, asked.From, 0)
	return certain && !flat
}

// reachesWithoutRowid is whether a WITHOUT ROWID table is among items, or in
// the FROM clause of a subquery, view or CTE among them however deep.
func (p *ReadOnlyPager) reachesWithoutRowid(items []FromItem, depth int) bool {
	for _, it := range items {
		body, _, _, ok := p.cSubqueryBody(it)
		if !ok || body == nil {
			it.On, it.Using, it.Natural = nil, nil, false
			if tbl, ok := p.r37cOrdinaryBase(it); ok && tbl != nil && tbl.withoutRowid {
				return true
			}
			continue
		}
		if depth > 8 || p.reachesWithoutRowid(body.From, depth+1) {
			return true
		}
		for _, a := range body.Compound {
			if a.Stmt != nil && p.reachesWithoutRowid(a.Stmt.From, depth+1) {
				return true
			}
		}
	}
	return false
}

// windowFlattenedPlansAlike reports whether every subquery over an indexed
// table, whose scan was planned alone (derivedOrderNeedsOuterSafety), is
// planned alike once C has flattened it into the window's sub-select
// (window.c:1070). That statement reads only the columns this one names and is
// ordered by the innermost window's keys, so an index the isolated plan found
// no use for can cover it or deliver its order. Alike only where the window
// has no keys and every column of the subquery is named.
func windowFlattenedPlansAlike(srcs []joinSource, scopes []tableScope, stmt *SelectStmt, calls []windowCall, levels []int) bool {
	var jts []joinedTable
	for i := range srcs {
		s := &srcs[i]
		if s.derived == nil || !s.derivedOrderProvable || !s.derivedOrderNeedsOuterSafety {
			continue
		}
		if len(levels) == 0 || s.tbl == nil || len(s.tbl.cols) >= 64 {
			return false
		}
		if inner := calls[levels[len(levels)-1]].spec; inner != nil && len(inner.PartitionBy)+len(inner.OrderBy) > 0 {
			return false
		}
		if jts == nil {
			jts = joinedTablesFor(srcs)
		}
		var named uint64
		for _, sc := range stmt.Columns {
			if sc.Star {
				if sc.StarQualifier == "" || equalFoldName(scopes[i].name, sc.StarQualifier) {
					named = ^uint64(0)
				}
				continue
			}
			wherePlanWalkColumns(sc.Expr, func(ce ColumnExpr) bool {
				if tab, col, ok := wherePlanColumnRef(jts, scopes, ce); ok && tab == i && col >= 0 {
					named |= uint64(1) << uint(col)
				}
				return true
			})
		}
		if all := uint64(1)<<uint(len(s.tbl.cols)) - 1; named&all != all {
			return false
		}
	}
	return true
}

// windowInertOpts builds the inertness test's inputs for a window statement:
// the REAL ordering list its base scan is planned against, and the per-index
// exemption for an index that cannot reorder a peer group.
//
// THE ORDERING LIST is the INNERMOST window level's PARTITION BY ++ ORDER BY,
// and nothing else. sqlite3WindowRewrite (window.c:1002-1013) builds pSort from
// pMWin alone and pushes every window function belonging to a DIFFERENT window
// down into the sub-select's expression list (selectWindowRewriteExprCb's
// TK_FUNCTION arm, window.c:775-786, which prunes only for a window that IS in
// pMWin's list and otherwise falls through to the append); that sub-select is
// then rewritten in its turn, so the select that finally reads the base table
// is the one for the LAST such window -- computeWindowLevels' "innermost"
// (vdbe_window.go), whose doc comment carries the direct 3.53.3 verification
// that it is the last-written spec. The statement's own ORDER BY, DISTINCT and
// LIMIT stay on OUTER selects that read an ephemeral table, never the base
// scan: sqlite3SelectNew is handed pSort as the sub-select's ORDER BY and 0,0
// for its limit/offset (window.c:1070-1072).
//
// PLUS the columns a WHERE term could be pushed down onto, because this
// statement may be a VIEW or sub-query body and the term is then not in
// stmt.Where at all. pushDownWhereTerms only pushes into a windowed sub-query
// when
//
//	if( pSubq->selFlags & (SF_Recursive|SF_MultiPart) ) return 0;  select.c:5146
//	if( pSubq->pWin && pSubq->pWin->pPartition==0 ) return 0;      select.c:5185
//
// and what it pushes is then restricted by pushDownWindowCheck to
// "sqlite3ExprIsConstantOrGroupBy(pParse, pExpr, pSubq->pWin->pPartition)"
// (select.c:5019) -- constants and copies of pMWin's OWN PARTITION BY
// expressions, nothing else. pMWin is the OUTERMOST level (the first window in
// select-list order; sqlite3WindowLink prepends, and only a window IDENTICAL to
// the head ever links, so the head's content is the first one written), and
// SF_MultiPart is set the moment a window that fails to link carries a
// DIFFERENT PARTITION BY (window.c:1342-1343). MEASURED, and it is what makes
// windowpushd.test's v2 provable: "SELECT a, c, max(c) OVER (PARTITION BY a),
// row_number() OVER () FROM t1" carries two incompatible partitions, so
// SF_MultiPart blocks push-down outright -- confirmed against 3.53.3 over a
// deliberately non-rowid-ordered t3, where "SELECT * FROM w3 WHERE a<'C'"
// reports row_number 2,3,4 (the positions among ALL five rows, in rowid order),
// which a pushed-down filter could not produce.
//
// ok == false when the shape is one this reasoning does not cover, which leaves
// the caller on anchorNoIndexInPlay alone.
func windowInertOpts(srcs []joinSource, scopes []tableScope, calls []windowCall, levels []int) (*wherePlanInertOpts, bool) {
	if len(levels) == 0 {
		return nil, false
	}
	sortExprs := []Expr{}
	if inner := calls[levels[len(levels)-1]].spec; inner != nil {
		sortExprs = append(sortExprs, inner.PartitionBy...)
		for _, ot := range inner.OrderBy {
			sortExprs = append(sortExprs, ot.Expr)
		}
	}
	if main := calls[levels[0]].spec; main != nil && len(main.PartitionBy) > 0 && !windowMultiPart(levels, calls) {
		sortExprs = append(sortExprs, main.PartitionBy...)
	}
	return &wherePlanInertOpts{
		sortExprs: sortExprs,
		exempt:    windowPeerConstantIndexFn(srcs, scopes, calls, levels),
	}, true
}

// windowMultiPart is SF_MultiPart (sqliteInt.h:3654, "Has multiple incompatible
// PARTITIONs"): sqlite3WindowLink links a window into pSel->pWin only when the
// list is empty or the new window is IDENTICAL to the head, and otherwise sets
// the flag whenever the two PARTITION BY lists differ
// ("if( sqlite3ExprListCompare(pWin->pPartition, pSel->pWin->pPartition,-1) )",
// window.c:1342-1343). levels[0] is the head (see windowInertOpts).
func windowMultiPart(levels []int, calls []windowCall) bool {
	head := calls[levels[0]].spec
	for _, li := range levels[1:] {
		s := calls[li].spec
		if sameWindowSpec(head, s) || (head == nil && s == nil) {
			continue
		}
		var hp, sp []Expr
		if head != nil {
			hp = head.PartitionBy
		}
		if s != nil {
			sp = s.PartitionBy
		}
		if !exprListEqual(hp, sp) {
			return true
		}
	}
	return false
}

// exprListEqual is sqlite3ExprListCompare's "identical" verdict over two bare
// expression lists, built on exprEqual (sql_group.go), this package's
// sqlite3ExprCompare.
func exprListEqual(a, b []Expr) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !exprEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// windowPeerConstantIndexFn builds wherePlanIndexesInert's per-index exemption:
// an index whose every key column holds ONE value throughout any peer group,
// so the only order it can still impose inside that group is the trailing
// rowid's -- ascending, which is this engine's own scan order.
//
// The peer-constant columns are the INNERMOST window level's PARTITION BY and
// ORDER BY keys. Innermost is the one that matters because it is the level
// whose sub-select reads the base table: sqlite3WindowRewrite pushes every
// OTHER window function down into that sub-select's expression list
// (selectWindowRewriteExprCb, window.c:917-948), so only the innermost spec's
// keys become the pSort sqlite3WhereBegin plans against. Every level ABOVE it
// re-partitions rows whose order is already settled by the level below, so
// proving the innermost proves them all. (computeWindowLevels walks the levels
// innermost-first for the same reason, and its doc comment carries the direct
// 3.53.3 verification that the LAST-written spec is the innermost one.)
//
// Four conditions, each closing a way the residual order could stop being
// plain ascending rowid:
//
//   - every key of the spec is a BARE COLUMN of a source this statement scans.
//     An expression key cannot be matched against an index column here.
//   - no ORDER BY term of the spec is DESC. exprListAppendList copies the
//     window ORDER BY's sort order into pSort (window.c:1006, the trailing "1"
//     is bCopySortOrder), and a DESC pSort term is what lets
//     wherePathSatisfiesOrderBy walk the index BACKWARD -- which reverses the
//     rowid tie-break inside the peer group.
//   - every key column of the index is ASCending, for the same reason from the
//     other side: an index column declared DESC is walked backward to satisfy
//     an ASC ordering.
//   - the index column's collating sequence is the column's own declared one.
//     The peer grouping compares under the key expression's collation
//     (windowKeyCollations, vdbe_window.go, which for a bare column is the
//     declared one); an index built with an explicit different COLLATE could
//     call two rows equal that the peer grouping does not, so "constant across
//     the peer group" would no longer follow.
//
// A nil result (no usable peer keys) exempts nothing, which is the same answer
// as before this existed.
func windowPeerConstantIndexFn(srcs []joinSource, scopes []tableScope,
	calls []windowCall, levels []int) func(int, *whereIndexInfo) bool {
	if len(levels) == 0 {
		return nil
	}
	spec := calls[levels[len(levels)-1]].spec
	if spec == nil || (len(spec.PartitionBy) == 0 && len(spec.OrderBy) == 0) {
		return nil
	}
	keys := append([]Expr(nil), spec.PartitionBy...)
	for _, ot := range spec.OrderBy {
		if ot.Desc {
			return nil
		}
		keys = append(keys, ot.Expr)
	}
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		jts[i] = joinedTable{tbl: srcs[i].tbl}
	}
	peerConst := make([]uint64, len(srcs))
	for _, k := range keys {
		ce, ok := k.(ColumnExpr)
		if !ok {
			return nil
		}
		tab, col, ok := wherePlanColumnRef(jts, scopes, ce)
		if !ok || tab < 0 || tab >= len(srcs) || col < 0 || col >= 63 {
			return nil
		}
		peerConst[tab] |= uint64(1) << uint(col)
	}
	return func(i int, idx *whereIndexInfo) bool {
		if i < 0 || i >= len(srcs) || peerConst[i] == 0 || idx == nil || idx.nKeyCol == 0 {
			return false
		}
		tbl := srcs[i].tbl
		if tbl == nil {
			return false
		}
		for k := 0; k < idx.nKeyCol; k++ {
			if k >= len(idx.aiColumn) || k >= len(idx.azColl) || k >= len(idx.aSortOrder) {
				return false
			}
			col := idx.aiColumn[k]
			if col < 0 || col >= 63 || col >= len(tbl.cols) {
				return false
			}
			if peerConst[i]&(uint64(1)<<uint(col)) == 0 {
				return false
			}
			if idx.aSortOrder[k] {
				return false
			}
			if !equalFoldName(idx.azColl[k], collationOrBinary(tbl.cols[col].Collation)) {
				return false
			}
		}
		return true
	}
}

// collationOrBinary is a declared collation with the empty spelling folded to
// BINARY, which is what an index entry carries for an un-COLLATEd column.
func collationOrBinary(name string) string {
	if name == "" {
		return "BINARY"
	}
	return name
}

// windowPeerLoopImmune reports whether a peer group's internal order is the
// same under EVERY loop nesting C SQLite could have chosen -- the run-time
// escape for the LOOP-ORDER half of the arrival-order proof, and the reason
// windowArrivalOrderProvable splits that half out.
//
// The theorem: a FROM clause of N sources arrives lexicographically ordered by
// (position within loop 1, position within loop 2, ...) for whatever nesting
// won, and a WHERE clause only removes rows, never reorders them. So if every
// source but ONE holds the SAME ROW throughout the peer group, the surviving
// rows differ only in that one source's position, and every nesting -- inner
// first or outer first -- orders them by that position ascending. Which nesting
// won cannot be observed. With TWO sources varying it can: over A(a1,a2) and
// B(b1,b2), [A,B] arrives a1b1, a1b2, a2b1, a2b2 and [B,A] arrives a1b1, a2b1,
// a1b2, a2b2, which differ in the middle.
//
// MEASURED: this is windowC.test 2.x, the last shape the peer-order guard cost.
// "WITH separator(x) AS (VALUES(',a,'),(',bc,')), value(y) AS (VALUES(1),
// (x'5585...')) SELECT group_concat(y,x) OVER (ORDER BY x ROWS BETWEEN 1
// PRECEDING AND 1 PRECEDING) FROM separator, value" ties both rows of each
// x-peer-group, and the ported loop-order solver declines a FROM clause of two
// CTEs outright (wherePlanMultiTableSources) -- but inside each peer group the
// separator row is FIXED and only the value row moves, so the nesting is
// immaterial and the statement is answered rather than declined.
//
// Restricted to plain inner/cross sources: a LEFT/RIGHT/FULL join's
// null-extended rows are not a row of the source at all, and its nesting is
// constrained by the prerequisite mask rather than by cost, so the model above
// does not describe it. rowids are compared alongside the columns for the same
// reason windowEntriesIdentical compares them: a projection may name one.
func (m *vdbe) windowPeerLoopImmune(plan *windowPlan, batch *windowRows, run []int) bool {
	if len(plan.srcColOfs) < 2 || len(run) < 2 {
		return false
	}
	nSrc := len(plan.srcColOfs) - 1
	varying := 0
	first := run[0]
	for i := 0; i < nSrc; i++ {
		lo, hi := plan.srcColOfs[i], plan.srcColOfs[i+1]
		same := true
		for _, ri := range run[1:] {
			if !batch.identicalRange(first, ri, lo, hi) {
				same = false
				break
			}
			if r := plan.nCols + i; r < batch.width(first) && r < batch.width(ri) && !batch.identicalRange(first, ri, r, r+1) {
				same = false
				break
			}
		}
		if !same {
			varying++
			if varying > 1 {
				return false
			}
		}
	}
	return true
}

// windowPlainInnerSources reports whether every source of this FROM clause is a
// plain inner/cross one, the shape windowPeerLoopImmune's model describes. An
// OUTER join is excluded there for the reason that function's doc comment
// gives, and is excluded HERE rather than per peer group because it is a
// property of the statement, not of the rows.
func windowPlainInnerSources(srcs []joinSource) bool {
	if len(srcs) < 2 {
		return false // one source: the loop order was never in question
	}
	for i := range srcs {
		if srcs[i].left || srcs[i].rightOuter || srcs[i].tbl == nil {
			return false
		}
	}
	return true
}
