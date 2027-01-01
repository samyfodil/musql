// This file compiles a compound SELECT ("SELECT ... (UNION [ALL] | INTERSECT |
// EXCEPT) SELECT ...") into a compoundProgram. Each arm compiles to its own
// Program through compileSubProgram -- the entry point any subquery body
// uses, so arms get scans, joins, aggregates and subqueries for free. The arms'
// rows are combined left to right by combineCompound, the one implementation
// of compound dedup and NULL-equal row equality. Only the compound-level ORDER
// BY/LIMIT/OFFSET lives here.
//
// stmt's own Columns/From/Where/... describe its first arm; each CompoundArm is
// an independent select-core. If any arm is outside compileSubProgram's scope,
// the whole compound declines (errVDBEUnsupported) -- no partial compilation.
//
// A compound used as a subquery body or nested in FROM arrives through
// compileSubProgramCompound, which threads the enclosing compile into every
// arm, so an arm may bind a correlated reference and the wrapper's Correlated
// is the OR over the arms. The top-level entry (tryVDBECompound) has no
// enclosing compile; when it is given an enclosing row it wraps it as a
// one-level compiler (rowOuterCompile) so an arm's unqualified correlated
// reference still resolves.
package engine

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
)

// compoundProgram is a compiled compound SELECT: one standalone Program per
// arm (arms[0] is stmt's own first arm; arms[1:] are stmt.Compound, in
// order), the connective operator joining each arm to the accumulated result
// of the arms before it (ops[i] joins arms[i+1] onto arms[0..i] already
// combined -- len(ops) == len(arms)-1), and the compound-level ORDER BY/
// LIMIT/OFFSET, which apply to the COMBINED result only, never to an
// individual arm (SelectStmt.Compound's doc comment, sql_ast.go).
type compoundProgram struct {
	arms    []*Program
	ops     []CompoundOp
	orderBy []OrderTerm
	// orderByIdx[i] is the 0-based combined-result-column index orderBy[i]
	// sorts by, resolved once at compile time (compileCompound) against the
	// first arm's own columns/expressions so exec never has to re-resolve
	// (and so an expression term matching an arm expression, which needs
	// those expressions, is resolved where the pager/stmt are still in hand).
	orderByIdx []int
	// orderByColl[i] is the collating sequence orderBy[i] sorts by (see
	// resolveCompoundOrderCollation, sql_compound.go), resolved once here
	// for the same reason orderByIdx is: exec has no pager/stmt/arm-scope
	// left to re-derive it from.
	orderByColl []string
	// collations[i] is the collating sequence combineCompound's own
	// UNION/INTERSECT/EXCEPT dedup row-equality consults for output column
	// i (see compoundColumnCollations, sql_compound.go) -- resolved once
	// here (against the first arm's own output, still in hand) and reused
	// for every operator in the chain.
	collations []string
	limit      *int64
	offset     *int64
	// seqFrom is the first arm of the UNION ALL run that ends the chain with
	// no ORDER BY: multiSelect (select.c) codes those arms one after another,
	// each under the LIMIT counter the earlier ones left, so an arm is never
	// started once the LIMIT is used up. The arms before it are one merge
	// (multiSelectByMerge), which this port runs in full. len(arms) when an
	// ORDER BY makes the whole compound a merge.
	seqFrom int
	// asMerged[i] is set where arm i ran as C codes it: under the ORDER BY
	// multiSelectByMerge gives a merged arm, whose rows pass through a
	// sorter's record only if C's arm needs a sorter. An arm that did not
	// declines a row holding a MEM_IntReal.
	asMerged []bool
	// viaSubquery is a compound C codes as "SELECT * FROM (compound) ORDER
	// BY ..." (convertCompoundSelectToSubquery): the ORDER BY's SELECT reads
	// each column of the compound as a subquery's, a REAL one through
	// OP_RealAffinity (realCols), whatever the arms' sorters stored.
	// rowsOut: the rows are the statement's result, which that SELECT's
	// sorter stores on the way.
	viaSubquery bool
	realCols    []bool
	rowsOut     bool
	// cut is a compound whose LIMIT/OFFSET keeps some of the rows the arms
	// coded one after another deliver, and firstRow one whose first row alone
	// is read (a scalar subquery): which rows those are depends on each arm's
	// order (armCutUnproven).
	cut, firstRow bool
	// correlated is true when any ARM bound a column of a query enclosing the
	// compound (compileCompound threads its caller's compile scope into every
	// arm). It becomes the wrapper Program's Correlated flag, which is what
	// makes the caller re-run the whole compound per enclosing row instead of
	// caching one materialization -- see compileSubProgramCompound.
	correlated bool
	// bounds, when set, returns one row: the LIMIT and OFFSET counters of a
	// clause that is only known at run time (compoundBounds). boundLimit and
	// boundOffset say which of the two it codes; the other is limit/offset.
	bounds                  *Program
	boundLimit, boundOffset bool
}

// compoundBounds codes stmt's LIMIT/OFFSET expressions into cp.bounds, which
// execFrom runs ahead of the arms as computeLimitRegisters (select.c:2517) runs
// ahead of multiSelect's: a LIMIT naming a trigger's NEW/OLD, or a bound
// parameter, has no value until then.
func compoundBounds(pager *ReadOnlyPager, cp *compoundProgram, stmt *SelectStmt, outer *compiler) error {
	c := &compiler{pager: pager, outer: outer, trig: enclosingTriggerCtx(outer)}
	limitReg, offsetReg, err := c.emitLimitOffsetRegs(stmt)
	if err != nil {
		return err
	}
	out := c.allocN(2)
	for i, r := range [2]int{limitReg, offsetReg} {
		if r >= 0 {
			c.emit(Instruction{Op: OpSCopy, P1: r, P2: out + i})
		}
	}
	c.emit(Instruction{Op: OpResultRow, P1: out, P2: 2})
	c.emit(Instruction{Op: OpHalt})
	cp.bounds = &Program{Insns: c.insns, NReg: c.nReg, NCursors: c.nCursor, NRecRegs: c.nRec, NSorters: c.nSorter,
		NSubCache: c.nSub, NDistinct: c.nDistinct, NResultCol: 2, ColNames: []string{"limit", "offset"}}
	cp.boundLimit, cp.boundOffset = limitReg >= 0, offsetReg >= 0
	return nil
}

// compoundSeqFrom is compoundProgram.seqFrom for stmt: the first arm after the
// last operator other than UNION ALL, or every arm with none, or no arm at all
// under an ORDER BY.
func compoundSeqFrom(stmt *SelectStmt) int {
	if len(stmt.OrderBy) != 0 {
		return len(stmt.Compound) + 1
	}
	for j := len(stmt.Compound) - 1; j >= 0; j-- {
		if stmt.Compound[j].Op != "UNION ALL" {
			return j + 2
		}
	}
	return 0
}

// streamable reports whether the compound is a plain UNION ALL chain that can
// run as consecutive co-routines (streamsDerived): every operator UNION ALL, no
// compound-level ORDER BY/LIMIT/OFFSET, and arms that are uncorrelated,
// ordinary programs.
func (cp *compoundProgram) streamable() bool {
	if cp.correlated || len(cp.orderBy) != 0 || cp.limit != nil || cp.offset != nil || cp.bounds != nil {
		return false
	}
	for _, op := range cp.ops {
		if op != "UNION ALL" {
			return false
		}
	}
	for _, arm := range cp.arms {
		if arm == nil || arm.Compound != nil || arm.Correlated || arm.LiveSource != nil {
			return false
		}
	}
	return true
}

// compileCompound compiles stmt (non-empty Compound) into a compoundProgram.
// Arms are grouped left to right -- stmt's own arm with
// Compound/OrderBy/Limit/Offset stripped, then each CompoundArm -- as SQLite
// parses them ("the individual selects always group from left to right",
// select.c:2932-2933), each compiled via compileSubProgram. Every arm must
// yield the same column count, checked at compile time. The compound ORDER BY
// is resolved here too (resolveCompoundOrderIndex) so an unsupported term
// errors at compile time. Dedup and ORDER BY are collation-aware
// (compoundColumnCollations, resolveCompoundOrderCollation).
//
// outer is the enclosing compile, threaded into every arm so a correlated
// reference binds, as C resolves a compound arm outward like any subquery
// body (select7.test: "... NOT EXISTS (SELECT t2.pk ... WHERE t2.fk = p.pk
// EXCEPT SELECT t3.pk ... WHERE t3.fk = p.pk ...)"). Each arm is a frame
// directly below outer's (the wrapper has no machine of its own), so an
// arm's OpOuterColumn level counts the same hops the runtime walks. nil outer
// leaves every arm uncorrelated.
func compileCompound(pager *ReadOnlyPager, stmt *SelectStmt, outer *compiler) (*compoundProgram, error) {
	// Taken before anything below compiles a statement of its own: this
	// compound is itself an arm under an enclosing compound's LIMIT.
	armOrdered := pager != nil && pager.armOrderArmed
	if armOrdered {
		pager.armOrderArmed = false
	}
	firstCore := *stmt
	firstCore.Compound = nil
	firstCore.OrderBy = nil
	firstCore.Limit = nil
	firstCore.Offset = nil
	firstCore.LimitParam = nil
	firstCore.OffsetParam = nil
	// The compound's WITH is in scope already (execSelect, compileSubProgram):
	// pushed again for the first arm, its references there would bind to
	// bindings of their own, counted and run apart from the other arms'.
	firstCore.CTEs = nil
	// See SelectStmt.r35dCompoundOf: this copy is private to the compile, so an
	// aggregate the arm's planner hands OUTWARD has to be recorded against the
	// node the enclosing select list actually holds -- the compound itself.
	firstCore.r35dCompoundOf = stmt

	// An arm's own plan decides its rows' arrival order, and only the
	// sequential UNION ALL keeps that order the way SQLite's multiSelect does
	// (select.c:2989-3003); see r38cFlattenCompoundArms. Any other compound keeps
	// its arms unflattened, as it did before the flattener reached arms.
	if pager != nil && !r41SequentialCompound(stmt) {
		pager.r41ArmsHeld++
		defer func() { pager.r41ArmsHeld-- }()
	}
	if pager != nil {
		pager.r41LimitHeld++
		defer func() { pager.r41LimitHeld-- }()
	}

	seqFrom := compoundSeqFrom(stmt)
	// The body of an EXISTS: sqlite3CodeSubselect hands sqlite3Select an
	// SRT_Exists destination, which multiSelect passes on to each arm it codes
	// one after another, so selectInnerLoop evaluates none of their result
	// lists and IgnorableDistinct drops their DISTINCT. A merged arm writes to a
	// co-routine and is evaluated as usual.
	existsBody := outer != nil && outer.existsStmt == stmt
	// The arms multiSelect codes one after another under the LIMIT counter
	// keep the first rows they deliver, as does a scalar subquery, which C
	// codes with a LIMIT of 1: their order must be C's (compiler.armOrdered,
	// armCutUnproven). An EXISTS asks only whether a row is left.
	firstRow := stmt.cLimitOne && !existsBody
	cut := firstRow || !existsBody && (stmt.Limit != nil && *stmt.Limit != 0 || stmt.Offset != nil ||
		stmt.LimitParam != nil || stmt.OffsetParam != nil)

	// resolveAllArmOutputsOuter is a second, throwaway resolution of every
	// arm's FROM, run only for its facts: the collations, and the result
	// positions ORDER BY terms resolve to. For an arm naming a view it would
	// bump pager.viewRefCount (countViewReference, C's nTabRef++,
	// select.c:6036-6044) a second time per reference, so the counter is
	// snapshotted and restored around it, as resolveGroupSource does for its
	// columns-only walk: view3.test's "SELECT * FROM v32768" (32768
	// references) stays under the 65535 cap while the doubled UNION form
	// still exceeds it.
	//
	// pager can be nil: a write-path subquery with no snapshot reaches here
	// that way. Any arm with a FROM would already have declined in
	// resolveJoinSources, so every arm is FROM-less and no view is involved;
	// the snapshot/restore is skipped rather than dereferencing nil (a
	// generated column "y AS ((SELECT 1 UNION SELECT 2))" crashed here
	// before).
	var savedViewRefCount map[string]int
	if pager != nil {
		savedViewRefCount = make(map[string]int, len(pager.viewRefCount))
		for k, v := range pager.viewRefCount {
			savedViewRefCount[k] = v
		}
	}
	arms := pager.resolveAllArmOutputsOuter(stmt, outerSchemaCtx(pager, outer))
	for i := range arms {
		arms[i].trig, arms[i].outer, arms[i].compiled = enclosingTriggerCtx(outer), outer, true
	}
	if pager != nil {
		pager.viewRefCount = savedViewRefCount
	}
	asMerged := make([]bool, len(stmt.Compound)+1)
	// C codes such a compound as a subquery of a SELECT that takes the ORDER
	// BY and the LIMIT (convertCompoundSelectToSubquery): its arms merge
	// under no ORDER BY of the compound's (viaSubquery). Where the columns'
	// affinities are not folded that is not followed, and a "*" arm takes no
	// collating sequence.
	orderCollates := compoundHasNonUnionAllOp(stmt) && slices.ContainsFunc(stmt.OrderBy, func(ot OrderTerm) bool {
		_, explicit := topExprCollation(nil, ot.Expr)
		return explicit
	})
	converted := orderCollates
	var realCols []bool
	mergeStmt := stmt
	if orderCollates && pager != nil && len(arms) != 0 && arms[0].ok {
		inner := *stmt
		inner.OrderBy, inner.Limit, inner.Offset, inner.LimitParam, inner.OffsetParam = nil, nil, nil, nil, nil
		if types, ok := pager.compoundColumnTypes(&inner, false); ok && len(types) == len(arms[0].outCols) {
			mergeStmt, orderCollates = &inner, false
			realCols = make([]bool, len(types))
			for i, t := range types {
				realCols[i] = t.aff == affReal && !t.flexnum
			}
		}
	}
	mergeOrder := compoundMergeOrderOf(mergeStmt, arms)

	compileArm := func(i int, arm *SelectStmt) (*Program, error) {
		if pager != nil {
			defer func(was codingArm) { pager.codingArm = was }(pager.codingArm)
			pager.codingArm = codingArm{arms: stmt.Compound, idx: i}
		}
		// An arm coded on its own, after the merge, runs as written.
		asMerged[i] = i >= seqFrom
		if i < seqFrom && mergeOrder != nil {
			keys := mergeOrder.of(stmt, i)
			if a, ok := mergeArmOrdered(arm, arms, i, keys, orderCollates); ok {
				// Ordered by every result column, the arm's rows arrive in
				// one order under any plan: it flattens as C's arm does,
				// which decides whether its rows pass through a sorter. So
				// does any arm that may hold a MEM_IntReal, in C's own plan.
				held := 0
				var restore func()
				if pager != nil && (len(keys) == len(arms[0].outCols) || pager.mayHoldIntReal()) {
					held, pager.r41ArmsHeld = pager.r41ArmsHeld, 0
					restore = pager.nfSnapshotCounts()
				}
				prog, err := compileSubProgram(pager, a, outer)
				if pager != nil {
					pager.r41ArmsHeld += held
				}
				if !errors.Is(err, errVDBEUnsupported) {
					asMerged[i] = true
					return prog, err
				}
				if restore != nil {
					restore()
				}
			}
		}
		if !existsBody || i < seqFrom {
			if (armOrdered || cut) && i >= seqFrom && pager != nil {
				pager.armOrderArmed = true
			}
			return compileSubProgram(pager, arm, outer)
		}
		cp := *arm
		cp.Distinct = false
		saved := outer.existsStmt
		outer.existsStmt = &cp
		defer func() { outer.existsStmt = saved }()
		return compileSubProgram(pager, &cp, outer)
	}

	// C resolves every arm and then the ORDER BY before it codes any, so an
	// arm's error it raises only in coding waits for the later arms' own
	// errors, their column counts and the ORDER BY. An arm that declines
	// leaves that unknown.
	resolvedFirst := func(i int, err error) error {
		if !errors.Is(err, errCodedLate) {
			return err
		}
		for j := i + 1; j <= len(stmt.Compound); j++ {
			if _, aerr := compileArm(j, stmt.Compound[j-1].Stmt); aerr != nil && !errors.Is(aerr, errCodedLate) {
				if errors.Is(aerr, errVDBEUnsupported) {
					return err
				}
				return aerr
			}
		}
		for _, a := range arms {
			if !a.ok {
				return err
			}
		}
		for j := range stmt.Compound {
			if len(arms[j+1].outCols) != len(arms[0].outCols) {
				return compoundWidthErr(stmt, j)
			}
		}
		if _, oerr := resolveCompoundOrder(stmt.OrderBy, arms[0].names(), arms); errors.Is(oerr, errVDBESemantic) {
			return oerr
		}
		return err
	}

	firstProg, err := compileArm(0, &firstCore)
	if err != nil {
		return nil, resolvedFirst(0, err)
	}

	// compoundOrderByCollateNameQuirk is a column-name-only C quirk that fires
	// only when the chain has a non-UNION-ALL operator: select.c:5534's
	// convertCompoundSelectToSubquery trigger ("p->op!=TK_ALL &&
	// p->op!=TK_SELECT"). When it fires, every unaliased item shaped "x
	// COLLATE y" is renamed through subqueryColumnNames -- the
	// sqlite3ColumnsFromExprList rule the synthetic "SELECT * FROM
	// (compound)" applies (select.c:5563-5579, 5902, 2262-2286). A pure
	// UNION ALL chain keeps its names and needs nothing. The same rule gives
	// a repeated name its ":N", as a derived table's columns take
	// (derivedColumnInfos).
	if compoundOrderByCollateNameQuirk(stmt, firstProg.ColNames) && compoundHasNonUnionAllOp(stmt) {
		firstProg.ColNames = pager.subqueryColumnNames(&firstCore, firstProg.ColNames)
	}
	if converted {
		firstProg.ColNames = r32mFinishUniqueColumnNames(firstProg.ColNames)
	}

	cp := &compoundProgram{
		correlated: firstProg.Correlated,
		arms:       make([]*Program, 0, len(stmt.Compound)+1),
		ops:        make([]CompoundOp, 0, len(stmt.Compound)),
		orderBy:    stmt.OrderBy,
		limit:      stmt.Limit,
		offset:     stmt.Offset,
		seqFrom:    seqFrom,
		asMerged:   asMerged,
		cut:        cut,
		firstRow:   firstRow,
	}
	if realCols != nil {
		if len(realCols) != firstProg.NResultCol {
			return nil, errCompoundIntReal
		}
		cp.viaSubquery, cp.realCols, cp.rowsOut = true, realCols, stmt.rowsOut
	}
	if existsBody && stmt.LimitParam == nil {
		// sqlite3CodeSubselect's LIMIT for an EXISTS: 1 when there is none,
		// else "X<>0", which is 0 for a LIMIT 0 and 1 for any other.
		one := int64(1)
		if stmt.Limit != nil && *stmt.Limit == 0 {
			one = 0
		}
		cp.limit = &one
	}
	cp.arms = append(cp.arms, firstProg)

	for i, arm := range stmt.Compound {
		armProg, aerr := compileArm(i+1, arm.Stmt)
		if aerr != nil {
			return nil, resolvedFirst(i+1, aerr)
		}
		if armProg.NResultCol != firstProg.NResultCol {
			return nil, compoundWidthErr(stmt, i)
		}
		cp.arms = append(cp.arms, armProg)
		cp.ops = append(cp.ops, arm.Op)
		cp.correlated = cp.correlated || armProg.Correlated
	}

	// arms carries every arm's select-list expressions and names so ORDER BY
	// terms resolve to result positions here, at compile time (exec keeps
	// only cp.orderByIdx), and so compoundColumnCollations/
	// resolveCompoundOrderCollation can find each position's collation.
	cp.collations = compoundColumnCollations(arms, firstProg.NResultCol)

	cp.orderByIdx, err = resolveCompoundOrder(stmt.OrderBy, firstProg.ColNames, arms)
	if err != nil {
		return nil, err
	}
	cp.orderByColl = make([]string, len(stmt.OrderBy))
	for i, ot := range stmt.OrderBy {
		cp.orderByColl[i] = resolveCompoundOrderCollation(arms, cp.orderByIdx[i], ot)
	}

	return cp, nil
}

// compoundWidthErr is sqlite3SelectWrongNumTermsError for arm i of
// stmt.Compound, C's wording: a row of a multi-row VALUES has its own
// (select.c:3076-3078), and neither names the column counts.
func compoundWidthErr(stmt *SelectStmt, i int) error {
	if i < stmt.ValuesArms {
		return semanticf("all VALUES must have the same number of terms")
	}
	return semanticf("SELECTs to the left and right of %s do not have the same number of result columns", stmt.Compound[i].Op)
}

// outerSchemaCtx rebuilds the enclosing compile chain's FROM scopes as a
// schema-only evalCtx chain, so a compound arm's correlated column resolves
// for the collation rule exactly where compileColumn resolves it for the
// read. Without it, "SELECT a,(SELECT a EXCEPT SELECT 'ABC') FROM c1" over
// c1(a TEXT COLLATE NOCASE) deduped BINARY, where C's multiSelectCollSeq uses
// the arm expression's own sqlite3ExprCollSeq.
//
// The walk stops at the first enclosing compiler that resolves names through
// something a schema-only chain cannot model -- a register-backed row scope
// (regScopes: an upsert's "excluded", a CHECK/RETURNING row), which
// compileColumn consults before its cursor scopes. Stopping only loses an
// opinion (BINARY); continuing could attach the wrong collation.
//
// A trigger body's NEW/OLD are modelled: they are ordinary tableScopes over
// the trigger table (trigPseudoRowScopes), and a "new.a" is a TK_COLUMN that
// carries its declared collation into multiSelectCollSeq (select.c:2574-2589).
// So over s3(a TEXT COLLATE NOCASE) holding 'abc', "(SELECT new.a INTERSECT
// SELECT 'ABC')" in a trigger body is 'abc'. They follow each level's FROM, as
// in affCtx, reachable only by their qualifier, and the walk goes on: a FROM
// column of the trigger body's query carries its collation too.
//
// The aggregate item compiler's register scopes are the exception that can be
// modelled: they are the aggregate query's own FROM items over the anchor row
// (compileAggItemProgram), with the same tableScopes and collations a cursor
// level contributes. Stopping there would drop every enclosing opinion for an
// arm inside an aggregate item's subquery.
func outerSchemaCtx(pager *ReadOnlyPager, outer *compiler) *evalCtx {
	var head, tail *evalCtx
	for oc := outer; oc != nil; oc = oc.outer {
		// hasOpaqueRegScope, not any register scope: the sorted GROUP BY
		// drain publishes only mirrors of its own cursor scopes, and stopping
		// there dropped the enclosing column's collation, so
		// "group_concat((SELECT a EXCEPT SELECT 'ABC'))" over a NOCASE a
		// deduped BINARY on the drain while the hash path deduped NOCASE.
		if oc.hasOpaqueRegScope() && oc.aggRegs == nil {
			if ps := trigPseudoRows(nil, oc.trig); len(ps) != 0 {
				ctx := &evalCtx{tables: ps, pager: pager}
				if tail == nil {
					head = ctx
				} else {
					tail.outer = ctx
				}
			}
			break
		}
		tables := make([]tableScope, len(oc.scopes))
		for i, s := range oc.scopes {
			tables[i] = s.tableScope
		}
		for _, rs := range oc.regScopes {
			// A mirror re-publishes a scope already in oc.scopes; adding it
			// again would show every one of its columns twice.
			if rs.scope != nil && !rs.mirrorsCursorScope {
				tables = append(tables, *rs.scope)
			}
		}
		tables = append(tables, trigPseudoRows(tables, oc.trig)...)
		ctx := &evalCtx{tables: tables, pager: pager}
		if tail == nil {
			head = ctx
		} else {
			tail.outer = ctx
		}
		tail = ctx
		// A LIVE enclosing-row scope (compiler.rowOuter) belongs at the TAIL of
		// the chain, and only on the OUTERMOST compile -- exactly where
		// compiler.affCtx puts it ("case c.outer != nil ... case c.rowOuter !=
		// nil", vdbe_codegen.go), so the collation this walk resolves for an arm
		// expression is the same one the arm's own comparison codegen resolves.
		// Without it an UNQUALIFIED correlated reference in an arm -- the only
		// spelling that reaches a compile at all (rewriteSelectOuterRefs
		// substitutes the qualified one) -- deduped BINARY: over
		// c1(a TEXT COLLATE NOCASE) holding 'abc', "UPDATE c1 SET b='HIT' WHERE
		// EXISTS (SELECT a INTERSECT SELECT 'ABC')" marks the row in C SQLite.
		if oc.outer == nil && oc.rowOuter != nil {
			tail.outer = oc.rowOuter
		}
	}
	return head
}

// trigPseudoRows is trig's NEW and OLD rows, numbered after tables' columns so
// no two share a value offset, and reached only by their qualifier (lookupName's
// pTriggerTab case needs zTab).
func trigPseudoRows(tables []tableScope, trig *trigCompileCtx) []tableScope {
	ps := trigPseudoRowScopes(trig)
	n := 0
	for _, t := range tables {
		n = max(n, t.offset+len(t.cols))
	}
	for i := range ps {
		ps[i].offset, ps[i].unqualifiedHidden = n, true
		n += len(ps[i].cols)
	}
	return ps
}

// exec runs every arm's sub-Program to completion -- uncorrelated, so no
// outer evalCtx is threaded through (exactly like the subquery opcodes'
// runSubOnce; see this file's package doc comment) -- and folds their rows
// together left to right via combineCompound (sql_compound.go), the SAME
// helper. The compound-level ORDER BY (resolved against the first arm's
// columns) and LIMIT/OFFSET are then applied to the combined result once.
func (cp *compoundProgram) exec(pager *ReadOnlyPager, params []Value) (cols []string, rows [][]Value, err error) {
	return cp.execFrom(pager, params, nil, nil, nil)
}

// execOuter is exec threaded with the LIVE enclosing row's evalCtx, for a
// compound reached as a correlated subquery's BODY (tryVDBECompound). Each arm gets
// it as its own m.outer -- the channel the aggregate opcodes resolve a
// correlated reference through (aggResult), which is
// what an arm like "SELECT count(*)+a" needs at RUN time even though
// compileColumn already baked the plain "a" in at compile time.
func (cp *compoundProgram) execOuter(pager *ReadOnlyPager, outer *evalCtx, params []Value) (cols []string, rows [][]Value, err error) {
	return cp.execFrom(pager, params, nil, outer, nil)
}

// execFrom is exec with an optional live parent frame: for a correlated body
// (cp.correlated), each arm runs via execWithParent so its OpOuterColumn reads
// the current outer row. parent nil is the uncorrelated path. outer is the
// live enclosing row (execOuter), set only on the parent-less path.
//
// from is the machine whose firing trigger row each parent-less arm must see:
// a live sub-program runs on a fresh machine carrying only pager and params,
// so without it an arm in a trigger body found an empty NEW/OLD. nil for
// ordinary callers.
func (cp *compoundProgram) execFrom(pager *ReadOnlyPager, params []Value, parent *vdbe, outer *evalCtx, from *vdbe) (cols []string, rows [][]Value, err error) {
	if parent == nil && from == nil {
		// The arms are one statement: a CTE they share runs once for all of
		// them (runCTEOnce), on a root they have in common.
		from = &vdbe{}
	}
	runArm := func(arm *Program, maxRows int) ([][]Value, error) {
		if parent != nil {
			return arm.execWithParentRun(parent, pager, false, maxRows)
		}
		return arm.execOuterTrigCap(pager, outer, params, from, maxRows)
	}
	cols = cp.arms[0].ColNames

	if cp.bounds != nil && (cp.limit == nil || *cp.limit != 0) {
		b, err := runArm(cp.bounds, 0)
		if err != nil {
			return nil, nil, err
		}
		run := *cp
		run.bounds = nil
		if cp.boundLimit {
			run.limit = &b[0][0].I
		}
		if cp.boundOffset && (run.limit == nil || *run.limit != 0) {
			run.offset = &b[0][1].I
		}
		return run.execFrom(pager, params, parent, outer, from)
	}

	// computeLimitRegisters: a LIMIT of 0 leaves before any arm runs, and a
	// positive one bounds the rows the sequential arms may still produce
	// (OP_OffsetLimit's LIMIT+OFFSET).
	need := -1
	if cp.limit != nil {
		switch lim := *cp.limit; {
		case lim == 0:
			return cols, nil, nil
		case lim > 0:
			need = int(min(lim, math.MaxInt32))
			if cp.offset != nil && *cp.offset > 0 {
				need += int(min(*cp.offset, math.MaxInt32))
			}
		}
	}

	for i, arm := range cp.arms {
		capRows := 0
		if i >= cp.seqFrom && need >= 0 {
			if capRows = need - len(rows); capRows <= 0 {
				break
			}
		}
		checked := i >= cp.seqFrom && cp.cut && arm.OrderUnproven
		runCap := capRows
		if checked && capRows > 0 {
			// One row past the cap shows whether the LIMIT cuts this arm.
			runCap++
		}
		armRows, aerr := runArm(arm, runCap)
		if aerr != nil {
			return nil, nil, aerr
		}
		if checked {
			truncated := capRows > 0 && len(armRows) > capRows
			if truncated {
				armRows = armRows[:capRows]
			}
			if cp.armCutUnproven(len(rows), armRows, truncated) {
				return nil, nil, errCompoundArmOrder
			}
		}
		if !cp.asMerged[i] && !cp.viaSubquery && rowsHoldIntReal(armRows) {
			return nil, nil, errCompoundIntReal
		}
		if i == 0 {
			rows = armRows
			continue
		}
		// cp.collations[i] is column i's collating sequence (compile-time
		// resolved from the first arm's own output -- compoundColumnCollations,
		// sql_compound.go), consulted by combineCompound's own dedup
		// row-equality.
		rows, err = combineCompound(cp.ops[i-1], rows, armRows, cp.collations, pager.encoding())
		if err != nil {
			return nil, nil, err
		}
	}

	if cp.viaSubquery {
		if rows, err = cp.subqueryRealAffinity(rows); err != nil {
			return nil, nil, err
		}
	}

	if len(cp.orderBy) > 0 {
		// keyIdx/keyColl were resolved once at compile time (cp.orderByIdx/
		// cp.orderByColl); exec never re-resolves -- an expression term needs
		// the arm's select-list expressions, which only compileCompound had.
		keyIdx := cp.orderByIdx
		keyColl := cp.orderByColl
		sort.SliceStable(rows, func(i, j int) bool {
			for k, ot := range cp.orderBy {
				less, equal := orderTermLess(ot, rows[i][keyIdx[k]], rows[j][keyIdx[k]], keyColl[k], pager.encoding())
				if equal {
					continue
				}
				return less
			}
			return false
		})
	}

	start, end := limitOffsetRange(len(rows), cp.limit, cp.offset)
	rows = rows[start:end]

	return cols, rows, nil
}

// armCutUnproven is whether the rows the compound keeps depend on the order of
// an arm whose order is not provably C's (Program.OrderUnproven): the arm,
// whose rows follow the before rows the compound already has, delivers at
// least one kept row, and its rows are not all one value or are cut by the
// LIMIT (truncated), so another order keeps others, or the same ones in
// another order. An arm the window passes over whole, or that is never
// started, keeps the same rows in any order.
func (cp *compoundProgram) armCutUnproven(before int, armRows [][]Value, truncated bool) bool {
	lo, hi := 0, -1
	if cp.offset != nil && *cp.offset > 0 {
		lo = int(min(*cp.offset, math.MaxInt32))
	}
	if cp.limit != nil && *cp.limit >= 0 {
		hi = lo + int(min(*cp.limit, math.MaxInt32))
	}
	if cp.firstRow && (hi < 0 || hi > lo+1) {
		hi = lo + 1
	}
	if lo == 0 && hi < 0 {
		return false
	}
	kept := before+len(armRows) > lo && (hi < 0 || before < hi)
	return kept && (truncated || firstRowDependsOnOrder(armRows))
}

// errCompoundArmOrder declines a compound whose LIMIT/OFFSET, or whose use as
// a scalar subquery, keeps rows of an arm in an order not provably C's.
var errCompoundArmOrder = fmt.Errorf("%w: LIMIT/OFFSET of a compound SELECT over an arm whose row order is not provably C SQLite's (see anchorPlanOrderProvable)", errVDBEUnsupported)

// mergeArmStarNamed is whether a "*" over items names each column apart from
// the others, for mergeArmOrdered to order by: a single table, view or CTE,
// or a join of tables.
func mergeArmStarNamed(p *ReadOnlyPager, items []FromItem) bool {
	if len(items) == 1 {
		return items[0].Subquery == nil
	}
	for _, it := range items {
		if _, _, _, sub := p.cSubqueryBody(it); sub {
			return false
		}
	}
	return true
}

// errCompoundIntReal declines a merged arm's row holding the integral value
// of a REAL VIRTUAL generated column where the arm did not run under C's
// ORDER BY: whether C's arm sorts it into a record is not known.
var errCompoundIntReal = fmt.Errorf("%w: a compound arm holding a REAL generated column's integer value", errVDBEUnsupported)

// subqueryRealAffinity is the read of a viaSubquery compound's rows by the
// SELECT that orders them. A MEM_IntReal in a column of another affinity is
// the integer that SELECT's sorter stores, where the rows are the statement's
// result; anywhere else it declines, an enclosing query reading it ahead of
// the sorter where C flattens that SELECT into it.
func (cp *compoundProgram) subqueryRealAffinity(rows [][]Value) ([][]Value, error) {
	for r, row := range rows {
		copied := false
		for i := range row {
			v := row[i]
			switch {
			case i < len(cp.realCols) && cp.realCols[i] && v.Typ == Int:
				v = Value{Typ: Float, F: float64(v.I), Subtype: v.Subtype}
			case i < len(cp.realCols) && cp.realCols[i] && v.intReal:
				v.intReal = false
			case v.intReal && cp.rowsOut:
				v = recordValue(v)
			case v.intReal:
				return nil, errCompoundIntReal
			default:
				continue
			}
			if !copied {
				row = slices.Clone(row)
				rows[r] = row
				copied = true
			}
			row[i] = v
		}
	}
	return rows, nil
}

func rowsHoldIntReal(rows [][]Value) bool {
	for _, r := range rows {
		for i := range r {
			if r[i].intReal {
				return true
			}
		}
	}
	return false
}

// compoundMergeKey is one term of the ORDER BY a merged arm is coded under: a
// result position, its direction and its collating sequence.
type compoundMergeKey struct {
	idx   int
	desc  bool
	nulls NullsOrder
	coll  string
}

// compoundMergeOrder is the ORDER BY multiSelectByMerge codes a compound's
// arms under (select.c:2997, :3462-3476, :3490): own, the compound's terms,
// or none where C invents one; then, for an arm under an operator other than
// UNION ALL, every result column not among them, in turn.
type compoundMergeOrder struct {
	own   []compoundMergeKey
	colls []string
}

// compoundMergeOrderOf is stmt's compoundMergeOrder, nil where a term's result
// position is not known.
func compoundMergeOrderOf(stmt *SelectStmt, arms []armOutput) *compoundMergeOrder {
	if len(arms) == 0 || !arms[0].ok {
		return nil
	}
	names := arms[0].names()
	mo := &compoundMergeOrder{colls: compoundColumnCollations(arms, len(names))}
	for i, ot := range stmt.OrderBy {
		idx, err := resolveCompoundOrderIndex(ot.Expr, names, arms, i+1)
		if err != nil {
			return nil
		}
		mo.own = append(mo.own, compoundMergeKey{idx: idx, desc: ot.Desc, nulls: ot.Nulls, coll: resolveCompoundOrderCollation(arms, idx, ot)})
	}
	return mo
}

// of is arm i's keys. The arms group from the left, so arm i is under every
// operator from the one that joins it on.
func (mo *compoundMergeOrder) of(stmt *SelectStmt, i int) []compoundMergeKey {
	all := true
	for j := max(i-1, 0); j < len(stmt.Compound); j++ {
		all = all && stmt.Compound[j].Op == "UNION ALL"
	}
	if all {
		return mo.own
	}
	keys := slices.Clone(mo.own)
	for k := range mo.colls {
		if !slices.ContainsFunc(mo.own, func(key compoundMergeKey) bool { return key.idx == k }) {
			keys = append(keys, compoundMergeKey{idx: k, coll: mo.colls[k]})
		}
	}
	return keys
}

// mergeArmOrdered is arm i as multiSelectByMerge codes it, under keys. The
// ORDER BY changes which plan the arm's planner picks and whether its rows
// pass through a sorter; the rows are the same, and the compound orders them
// anyway. An arm with no FROM clause is one row, which C sorts through
// nothing (sqlite3WhereBegin), so it is that as it stands. A "*" item, whose
// columns the arm has not expanded yet, takes a key by its position, and a
// collating sequence by the column's name (mergeArmStarNamed), where the
// compound's ORDER BY names none itself (orderCollates). An integer under a
// collating sequence would read as a position, so it is spelled as the
// constant it is.
func mergeArmOrdered(arm *SelectStmt, arms []armOutput, i int, keys []compoundMergeKey, orderCollates bool) (*SelectStmt, bool) {
	if len(arm.OrderBy) != 0 || i >= len(arms) || !arms[i].ok || len(arms[i].outCols) != len(arms[0].outCols) {
		return nil, false
	}
	if len(arm.From) == 0 || len(keys) == 0 {
		return arm, true
	}
	star := slices.ContainsFunc(arm.Columns, func(c SelectColumn) bool { return c.Star })
	a := *arm
	a.mergedArm = true
	a.OrderBy = make([]OrderTerm, len(keys))
	for k, key := range keys {
		var e Expr = LiteralExpr{Val: Value{Typ: Int, I: int64(key.idx + 1)}}
		if key.coll != "" && !equalFoldName(key.coll, "BINARY") {
			var x Expr
			switch {
			case !star && key.idx < len(a.Columns):
				x = a.Columns[key.idx].Expr
			case star && !orderCollates && mergeArmStarNamed(arms[i].ctx.pager, a.From):
				x = arms[i].outCols[key.idx].expr
			}
			if x == nil {
				return nil, false
			}
			if r41ReadsAsOrdinal(x) {
				x = BinaryExpr{Op: "+", L: x, R: LiteralExpr{Val: Value{Typ: Int}}}
			}
			e = CollateExpr{X: x, Name: key.coll}
		}
		a.OrderBy[k] = OrderTerm{Expr: e, Desc: key.desc, Nulls: key.nulls}
	}
	return &a, true
}
