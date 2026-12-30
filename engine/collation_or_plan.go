// This file decides what to do about the WHERE/ON shape
// riskyCrossTableDeclaredCollationOr flags: an OR of equalities, one of them
// between columns of two tables with a declared non-BINARY collation in play.
//
// The only plan that makes C SQLite's answer differ from comparing each term
// under its own collation is the OR-to-IN transform (exprAnalyzeOrTerm's case
// 1): when every disjunct is an equality on one shared column c, C adds a
// virtual "c IN (x, y, ...)", and when a loop seeks an index with it, the OR
// itself is never tested. An IN compares under its left operand's collation,
// c's, whichever side of each equality c was written on. Everything else -- a
// scan, or the multi-index OR, which takes a disjunct only under the
// disjunct's own collation -- equals term-by-term evaluation. E.g. with
// t614a(a NOCASE, b NOCASE) and t614b(c TEXT, indexed), all four operand
// orders of "a=c OR b=c" compare under c's BINARY; without the index each
// follows its own term.
//
// Whether the IN is sought with is the planner's choice: it needs an index on
// c under c's collation, and still loses to another plan under an ORDER BY the
// other loop order satisfies, a competing term, or statistics. So the answer
// is read off the ported planner (collationOrByPlan): an OR whose IN the plan
// seeks with has c wrapped in an explicit COLLATE of c's collation in every
// disjunct, which is the IN's semantics, and any other OR is served as
// written. Where the planner did not decide, the OR is served as written if no
// index could take the IN or no disjunct would compare differently under it,
// and declined otherwise.
package engine

import (
	"fmt"
	"reflect"
)

// collationOrDecline is the historical decline for this shape, kept verbatim
// so histograms and gates keyed on the message still recognize the bucket.
func collationOrDecline() error {
	return fmt.Errorf("%w: cross-table declared-collation equality combined with OR", errVDBEUnsupported)
}

// applyRiskyCollationOrPlan classifies stmt's constraints per this file's
// comment. It returns (nil, nil, nil) when nothing risky is present or the
// risky shape is served as written; a non-nil newWhere/newOns[i] when a
// constraint is served with the collation override; and a non-nil error to
// decline. Called by compileScanAttempt after scopes/alias substitution and
// before any dispatch, so every downstream compile path (grouped, aggregate,
// window, plain, sorted, and through them UPDATE ... FROM) inherits one
// decision.
func applyRiskyCollationOrPlan(p *ReadOnlyPager, c *compiler, stmt *SelectStmt, srcs []joinSource) (Expr, []Expr, error) {
	ctx := c.affCtx()
	riskyWhere := riskyCrossTableDeclaredCollationOr(stmt.Where, ctx)
	riskyOn, several := -1, false
	for i := range srcs {
		if riskyCrossTableDeclaredCollationOr(srcs[i].on, ctx) {
			several = several || riskyOn >= 0 || riskyWhere
			riskyOn = i
		}
	}
	if !riskyWhere && riskyOn < 0 {
		return nil, nil, nil
	}
	if nw, nons, decided, err := collationOrByPlan(p, c, stmt, srcs); decided {
		return nw, nons, err
	}
	if several {
		// Two independent risky constraints: each would need its own
		// analysis against a shared planner choice. Not attempted.
		return nil, nil, collationOrDecline()
	}

	// Statement-level preconditions for EITHER serve outcome. Anything
	// outside them keeps the historical decline.
	if groupPresent(srcs) || len(srcs) != 2 {
		return nil, nil, collationOrDecline()
	}
	for i := range srcs {
		s := &srcs[i]
		if s.derived != nil || s.vtabItem != nil || s.cteItem != nil ||
			s.catalogScope != scopeAny ||
			s.tbl == nil || s.tbl.name == "" || s.scope.dbIdx != 0 ||
			s.rightOuter {
			return nil, nil, collationOrDecline()
		}
	}
	// The risky constraint must be the statement's SOLE constraint: another
	// WHERE conjunct or ON referencing the probed table could hand the
	// planner a competing index driver, demoting the OR to a per-term
	// filter -- a choice this engine has no cost model to predict.
	if riskyWhere && (srcs[0].on != nil || srcs[1].on != nil) {
		return nil, nil, collationOrDecline()
	}
	if riskyOn >= 0 && (stmt.Where != nil || riskyOn != 1) {
		return nil, nil, collationOrDecline()
	}
	// A risky WHERE over a LEFT JOIN mixes the transform with NULL-completed
	// rows this analysis has no probe evidence for; the ON spelling is the
	// one that was measured.
	if riskyWhere && srcs[1].left {
		return nil, nil, collationOrDecline()
	}

	e := stmt.Where
	if riskyOn >= 0 {
		e = srcs[riskyOn].on
	}

	// Shape: the whole constraint is an OR-tree of "col = col" equalities.
	var leaves []BinaryExpr
	var collect func(Expr) bool
	collect = func(x Expr) bool {
		b, ok := x.(BinaryExpr)
		if !ok {
			return false
		}
		switch b.Op {
		case "OR":
			return collect(b.L) && collect(b.R)
		case "=", "==":
			if _, lok := b.L.(ColumnExpr); !lok {
				return false
			}
			if _, rok := b.R.(ColumnExpr); !rok {
				return false
			}
			leaves = append(leaves, b)
			return true
		}
		return false
	}
	if !collect(e) || len(leaves) < 2 {
		return nil, nil, collationOrDecline()
	}

	scopes := [2]tableScope{srcs[0].scope.tableScope, srcs[1].scope.tableScope}
	resolve := func(x Expr) (int, int, bool) {
		ce, ok := x.(ColumnExpr)
		if !ok || ce.Schema != "" {
			return 0, 0, false
		}
		ln := r33sFoldIdent(ce.Name)
		found, fs, fc := false, 0, 0
		for si := range scopes {
			ts := &scopes[si]
			if ce.Qualifier != "" && !equalFoldName(ts.name, ce.Qualifier) {
				continue
			}
			ci, ok := ts.colIndex[ln]
			if !ok {
				continue
			}
			if _, coal := ts.coalesced[ln]; coal || ts.cols[ci].Hidden {
				return 0, 0, false
			}
			if found {
				return 0, 0, false // ambiguous
			}
			found, fs, fc = true, si, ci
		}
		return fs, fc, found
	}

	type ref struct{ scope, col int }
	// shared starts as leaf 0's two sides and is intersected across the rest:
	// the OR-to-IN transform needs ONE column present in every disjunct.
	var shared map[ref]bool
	refs := make([][2]ref, len(leaves))
	for i, lf := range leaves {
		ls, lc, lok := resolve(lf.L)
		rs, rc, rok := resolve(lf.R)
		if !lok || !rok || ls == rs {
			return nil, nil, collationOrDecline()
		}
		// The rule was pinned over TEXT-affinity columns only; an affinity
		// conflict is its own transform-disabling condition in SQLite
		// (where2.test's t2249 block) that this analysis has not reproduced.
		if scopes[ls].cols[lc].Aff != affText || scopes[rs].cols[rc].Aff != affText {
			return nil, nil, collationOrDecline()
		}
		refs[i] = [2]ref{{ls, lc}, {rs, rc}}
		cur := map[ref]bool{refs[i][0]: true, refs[i][1]: true}
		if i == 0 {
			shared = cur
			continue
		}
		for r := range shared {
			if !cur[r] {
				delete(shared, r)
			}
		}
	}
	if len(shared) == 0 {
		// No shared column -- no IN transform possible; every remaining plan
		// equals per-term evaluation. Serve as written.
		return nil, nil, nil
	}
	if len(shared) > 1 {
		// Both sides shared (every disjunct is the SAME column pair): the
		// planner may transform on either table. Not disambiguated.
		return nil, nil, collationOrDecline()
	}
	var yRef ref
	for r := range shared {
		yRef = r
	}

	// LEFT JOIN's ON: only the RIGHT table can be probed (the left table's
	// rows are never filtered by an outer ON); a shared column on the LEFT
	// table therefore leaves the OR a per-term filter.
	if riskyOn == 1 && srcs[1].left && yRef.scope == 0 {
		return nil, nil, nil
	}

	y := &srcs[yRef.scope]
	ycol := scopes[yRef.scope].cols[yRef.col]
	// A WITHOUT ROWID table whose PRIMARY KEY leads with the shared column:
	// the table's own b-tree is an index on it, a probe target this analysis
	// has no evidence for.
	if y.tbl.withoutRowid && len(y.tbl.pkColIdx) > 0 && y.tbl.pkColIdx[0] == yRef.col {
		return nil, nil, collationOrDecline()
	}
	collName := effectiveCollation(ycol.Collation)

	rows, err := p.Schema()
	if err != nil {
		return nil, nil, err
	}
	// Discriminate same-named main/temp tables by root page.
	yTemp, foundY := false, false
	for i := range rows {
		r := &rows[i]
		if r.Type == "table" && r.RootPage == y.tbl.root && equalFoldName(r.Name, y.tbl.name) {
			yTemp, foundY = r.Temp, true
			break
		}
	}
	if !foundY {
		return nil, nil, collationOrDecline()
	}
	candidate := false
	for i := range rows {
		r := &rows[i]
		if equalFoldName(r.Name, "sqlite_stat1") && r.Type == "table" && r.Temp == yTemp {
			// Statistics put the transform under C SQLite's cost model,
			// which this engine does not reproduce. (A hostile stat1 did not
			// flip the probed plan, but that is one data point, not a rule.)
			return nil, nil, collationOrDecline()
		}
		if r.Type != "index" || !equalFoldName(r.TblName, y.tbl.name) || r.Temp != yTemp {
			continue
		}
		if r.SQL == "" {
			// An automatic (UNIQUE/PRIMARY KEY) index: its column list is not
			// recoverable from the index row itself.
			return nil, nil, collationOrDecline()
		}
		pci, perr := parseCreateIndexStmt(r.SQL)
		if perr != nil {
			return nil, nil, collationOrDecline()
		}
		if pci.exprOrPartial {
			// A partial index can be chosen for the
			// probe (implication analysis); declined wholesale.
			return nil, nil, collationOrDecline()
		}
		if len(pci.cols) == 0 || !equalFoldName(pci.cols[0], ycol.Name) {
			continue
		}
		idxColl := pci.collate[0]
		if idxColl == "" {
			idxColl = collName
		}
		if equalFoldName(idxColl, collName) {
			candidate = true
		}
		// A leading-column index under a DIFFERENT collation is neither a
		// candidate nor a decline: measured to leave the answer per-term.
	}
	if !candidate {
		return nil, nil, nil // no probe target -- per-term everywhere
	}

	// Whether C seeks that index with the IN is its planner's to say
	// (collationOrByPlan), and it did not. The rows are the IN's either way
	// only if every disjunct already compares under the IN's collation, which
	// is its left column's.
	for i := range leaves {
		l := refs[i][0]
		if !equalFoldName(effectiveCollation(scopes[l.scope].cols[l.col].Collation), collName) {
			return nil, nil, collationOrDecline()
		}
	}
	return nil, nil, nil
}

// collationOrByPlan answers the risky ORs of stmt from C SQLite's own plan,
// where the ported planner decided it (decided == false otherwise, and the
// classification above stands in). An OR whose virtual IN the plan seeks an
// index with is never tested itself (whereOrInDriven): its rows are the IN's,
// so each disjunct is pinned to the IN's collation. Every other OR is tested
// term by term whatever the plan, and is served as written.
//
// Left to the classification: a risky OR nested in another OR's disjunct,
// whose IN a WHERE_MULTI_OR sub-scan may seek with, and a window query, whose
// FROM clause C plans inside a sub-select.
func collationOrByPlan(p *ReadOnlyPager, c *compiler, stmt *SelectStmt, srcs []joinSource) (newWhere Expr, newOns []Expr, decided bool, err error) {
	if len(srcs) < 2 || selectHasWindow(stmt) || orderByHasWindow(stmt) {
		return nil, nil, false, nil
	}
	ctx := c.affCtx()
	clauses := []Expr{stmt.Where}
	for i := range srcs {
		if !srcs[i].wherePlanOK {
			return nil, nil, false, nil
		}
		clauses = append(clauses, srcs[i].on)
	}
	for _, cl := range clauses {
		for _, cj := range whereSplitAnd(cl) {
			if riskyCrossTableDeclaredCollationOr(cj, ctx) && collationOrLeaves(cj) == nil {
				return nil, nil, false, nil
			}
		}
	}
	var used []whereOrInDriven
	if _, _, _, ok := wherePlanMultiTableOrderIn(p, c, srcs, stmt, nil, nil, &used); !ok {
		return nil, nil, false, nil
	}
	scopes := tableScopesOf(srcs)
	jts := make([]joinedTable, len(srcs))
	for i := range srcs {
		jts[i] = joinedTable{tbl: srcs[i].tbl}
	}
	changed := false
	for _, u := range used {
		pinned, differs, ok := collationOrPin(jts, scopes, u)
		if !ok {
			return nil, nil, true, collationOrDecline()
		}
		if !differs {
			continue
		}
		// One copy of the OR per IN the plan seeks with: any other copy is
		// tested term by term next to it.
		n := 0
		var replace func(Expr) Expr
		replace = func(e Expr) Expr {
			if b, isBin := e.(BinaryExpr); isBin && equalFoldName(b.Op, "AND") && b.row == nil {
				b.L, b.R = replace(b.L), replace(b.R)
				return b
			}
			if e == nil {
				return e
			}
			if inner, _, _ := whereSkipCollateAndLikely(e); n == 0 && reflect.DeepEqual(inner, u.or) {
				n++
				return pinned
			}
			return e
		}
		for ci, cl := range clauses {
			clauses[ci] = replace(cl)
		}
		if n != 1 || u.kept {
			return nil, nil, true, collationOrDecline()
		}
		changed = true
	}
	if !changed {
		return nil, nil, true, nil
	}
	return clauses[0], clauses[1:], true, nil
}

// collationOrLeaves is the disjuncts of an OR of equalities, as
// sqlite3WhereSplit leaves them, or nil for anything else.
func collationOrLeaves(e Expr) []BinaryExpr {
	e, _, _ = whereSkipCollateAndLikely(e)
	if !whereIsPlainOr(e) {
		return nil
	}
	var leaves []BinaryExpr
	var split func(Expr) bool
	split = func(x Expr) bool {
		x, _, _ = whereSkipCollateAndLikely(x)
		if whereIsPlainOr(x) {
			b := x.(BinaryExpr)
			return split(b.L) && split(b.R)
		}
		b, isBin := whereOneElementIn(x).(BinaryExpr)
		if !isBin || (b.Op != "=" && b.Op != "==") || b.row != nil {
			return false
		}
		leaves = append(leaves, b)
		return true
	}
	if !split(e) {
		return nil
	}
	return leaves
}

// collationOrPin is u.or with the IN's column wrapped, in every disjunct, in
// an explicit COLLATE of the IN's collating sequence: sqlite3ExprCompareCollSeq
// of a TK_IN is its left operand's alone. differs reports that some disjunct
// compares under another one as written.
func collationOrPin(jts []joinedTable, scopes []tableScope, u whereOrInDriven) (pinned Expr, differs, ok bool) {
	tab, col, isCol := wherePlanColumnRef(jts, scopes, u.in.X)
	leaves := collationOrLeaves(u.or)
	if !isCol || leaves == nil {
		return nil, false, false
	}
	coll := whereInCollation(jts, scopes, u.in.X)
	is := func(e Expr) bool {
		t, c, ok := wherePlanColumnRef(jts, scopes, e)
		return ok && t == tab && c == col
	}
	for i, b := range leaves {
		l, r := is(b.L), is(b.R)
		if l == r {
			return nil, false, false
		}
		differs = differs || !equalFoldName(whereCompareCollation(jts, scopes, b.L, b.R), coll)
		if l {
			b.L = CollateExpr{X: b.L, Name: coll}
		} else {
			b.R = CollateExpr{X: b.R, Name: coll}
		}
		if i == 0 {
			pinned = b
		} else {
			pinned = BinaryExpr{Op: "OR", L: pinned, R: b}
		}
	}
	return pinned, differs, true
}
