// Runtime side of the aggregate / GROUP BY opcodes (OpAggReset/OpAggStep/
// OpAggResult/OpGroupSame/OpRecCopy, vdbe_op.go). No aggregate math lives here;
// the opcodes drive shared machinery:
//
//   - aggItem.step / aggItem.finalize (sql_agg.go): per-row accumulation and
//     final results, DISTINCT and overflow/empty-input rules included;
//   - an itemPlan's rewritten tree (sql_group.go), compiled against registers
//     holding the finalized accumulators, group key and anchor row
//     (compileAggItemProgram), as C resolves AggInfoFuncReg/AggInfoColumnReg
//     with no code (expr.c:5342, 4996). An item that does not lower fails the
//     statement at compile time (aggItemLowerable);
//   - cloneAggTemplates: a fresh accumulator set per group;
//   - keysEqual: grouping equality (compareValues, NULL==NULL). The key is
//     computed by the compiled scan body and read back from the sorter record
//     (select.c:8657's OP_Column).
//
// So plain, GROUP BY and window aggregates step the same accumulators. The
// compiler is compileScanAggregate / compileScanGroupBy (vdbe_agg_codegen.go).
package engine

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"unsafe"
)

// aggPlan is an OpAggReset/OpAggStep P4 payload: what the aggregate opcodes share
// across one query's groups. The offset-adjusted table scopes, the total column
// count (the [cols.., rowids..] layout every row source packs, one rowid per
// scope), the cursor backing each scope (OpAggStep's cursor-source mode), and the
// rewritten item plans for the select list / HAVING / ORDER BY with their
// accumulator templates. Built from planNoGroupAggregate / planGroupByStmt.
//
// It carries no GROUP BY key expressions: the scan body evaluates keys
// (compileScanGroupBy / compileScanGroupByHash) and the drain reads them from the
// sorter record (select.c:8657).
type aggPlan struct {
	// realCols is set on a GROUP BY C reads back from its sorter
	// (cGroupBySorts): the row block's REAL columns that can hold a
	// MEM_IntReal, which C's read of the record makes a REAL (OP_RealAffinity).
	realCols []int
	// intCols are that row block's other columns of a subquery, which hand a
	// MEM_IntReal on as it is: the record stores it as an integer.
	intCols []int
	// nullRowAgg is compiler.nullRowAgg of the aggregate's own compile.
	nullRowAgg uint8
	// keySrcs, set with them, is where GROUP BY key i can take a MEM_IntReal
	// from (keySrcsOf); nil where no key can.
	keySrcs []uint8

	// distinctSat is joinSource.distinctSat of a whole-table aggregate's one
	// DISTINCT call: C's loop delivers its values distinct.
	distinctSat bool

	// cStreams is set on a GROUP BY over one table whose loop C walks in
	// group order (sqlite3WhereIsOrdered), emitting each group as it ends: what
	// it reads stops at the LIMIT (hashAggState.streamReads).
	cStreams bool

	// rowFree is set when no step reads the scanned row itself: every
	// argument is lowered to a register, and nothing keeps or checks an anchor
	// row (no bare column, no subquery reading it, no anchor certificate, no
	// aggregate ORDER BY). OpAggStep then gathers no row, and the cursors
	// decode only the columns the program names (cursorColumnMasks).
	rowFree bool
	// rowCols, when not nil, is the only columns of the row block anything
	// reads: rowFree's conditions hold but for a result naming a column (a
	// GROUP BY key, read from the group's row). The step gathers just those,
	// and a group keeps its anchor row only up to the last (rowWidth).
	rowCols  []int
	rowWidth int
	// anchorKeep is rowCols when nothing reads the anchor's rowids: a row
	// spelling every one of them as the anchor does leaves the anchor as it
	// is instead of being copied again (aggAccumulators.keep).
	anchorKeep []int
	// keyCols[i], set with rowCols, is the row block's column GROUP BY key i
	// is a bare read of, or -1.
	keyCols []int
	// virtReads is set where the step gathers whole rows of a table with a
	// VIRTUAL column: the row block's columns the select list, HAVING and
	// ORDER BY name (groupByNeededCols). C computes a VIRTUAL column only
	// where it is read, so another one's error is not the row's; nil raises
	// every one.
	virtReads []bool
	// virtAnchor is set where C reads those columns only on the row that
	// becomes the group's anchor (updateAccumulator's regHit test), not on
	// every row as its GROUP BY sorter does: their errors are raised there
	// (aggAccumulators.magnetWalk) rather than by the gather.
	virtAnchor bool
	// groupExprs is the GROUP BY list, for compile-time questions about which
	// columns a key reads (groupValueReadAgain); nil without a GROUP BY.
	groupExprs []Expr

	scopes  []tableScope
	nCols   int   // total column count across every joined table -- the [cols..] block width; len(scopes) rowid slots immediately follow it in the [cols.., rowids..] layout (see aggRowSplit)
	cursors []int // parallel to scopes: the cursor number backing each scope, for the ROWID half of gatherCursorRow
	// gathers is one entry per PHYSICAL row source, which is NOT the same as
	// one per scope: a materialized parenthesized join GROUP is several leaf
	// SCOPES (one per member, for name resolution) sharing ONE cursor whose
	// row is the whole group's columns concatenated. Copying that row once per
	// member, each at the member's own offset, would write past the group's
	// extent and misplace every value after the first -- so the row copy is
	// driven by this list and the rowids by cursors/scopes above.
	gathers    []aggGather
	outPlans   []*itemPlan // one per select-list output column
	havingPlan *itemPlan   // nil when there is no HAVING clause
	orderPlans []orderPlan // GROUP BY ORDER BY terms; empty for whole-table or unordered

	// magnet is the query's min()/max() census and its S flag (magnetPlan,
	// sql_group.go). OpAggReset clones its sites per group into
	// aggAccumulators.magnets; they exist only to decide which row of the
	// group bare columns anchor to (see aggAccumulators.magnetWalk).
	magnet *magnetPlan

	// anchorCheck arms the run-time anchor certificate (anchor_certificate.go)
	// where the compiler could not prove the row order; nil otherwise.
	anchorCheck *anchorCheck

	// slot is where the accumulators of a body inlined into its enclosing
	// program live (vdbe.aggSlots), so they stay apart from that program's
	// own; 0 is the machine's own set.
	slot int
}

// aggRowSplit splits a [cols.., rowids.., ...] record (OpAggStep's P3==1
// mode) into its column-values row and its per-table rowid slice,
// generalizing the single-table [col0..colN-1, rowid] layout to one rowid
// slot per joined table. Anything after that block -- the sorted GROUP BY
// drain's trailing scan-order sequence number and group-key columns
// (compileScanGroupBy, vdbe_agg_codegen.go) -- is read by the program's own
// OpRecordColumns and is none of this function's business.
func aggRowSplit(plan *aggPlan, rec []Value) (row []Value, rowids []Value) {
	row = rec[:plan.nCols]
	clearJSONSubtype(row)
	plan.readRealCols(row)
	return row, rec[plan.nCols : plan.nCols+len(plan.scopes)]
}

// readRealCols gives each of row's realCols the plain REAL a read of C's
// sorter record gives it: a MEM_IntReal, stored as an integer, comes back a
// REAL (OP_RealAffinity).
func (plan *aggPlan) readRealCols(row []Value) {
	for _, i := range plan.realCols {
		if i < len(row) {
			if row[i].Typ == Int {
				row[i] = Value{Typ: Float, F: float64(row[i].I), Subtype: row[i].Subtype}
			} else {
				row[i].intReal = false
			}
		}
	}
	for _, i := range plan.intCols {
		if i < len(row) {
			row[i] = recordValue(row[i])
		}
	}
}

// clearJSONSubtype drops the function subtype (Value.Subtype) from every value
// in vals, applied to rows entering a GROUP BY's aggregate machinery. C passes a
// grouped query's rows through a sorter record, which loses subtypes, so every
// row-sourced value in a grouped query loses it (bare column, key, aggregate
// argument); a whole-table aggregate keeps it. json_each's value is the only row
// source here with a subtype:
//
//	json_quote(value) FROM json_each('[[7]]')                  [7]     kept
//	json_quote(value) FROM json_each('[[7]]') GROUP BY key     "[7]"   lost
//	json_quote(min(value)) FROM json_each(...) GROUP BY key    "[7]"   lost
//	json_group_array(value) FROM json_each(...) GROUP BY key   ["[7]"] lost
//	json_quote(max(value)) FROM json_each('[[7],[8]]')         [8]     kept
//
// A subtype produced by the item's own program after grouping survives
// ("json_quote(json_array(a)) ... GROUP BY a" is [1]).
func clearJSONSubtype(vals []Value) {
	for i := range vals {
		vals[i].Subtype = 0
	}
}

// aggGather names one physical cursor whose row lands at offset in the
// [cols..] block and is n columns wide. See aggPlan.gathers.
type aggGather struct {
	cursor int
	offset int
	n      int
}

// gatherCursorRow builds OpAggStep's P3==0 row (a whole-table aggregate, with
// no sorter record) and per-table rowids by reading each cursor directly,
// placing each table's columns at its scope's offset. A LEFT-joined cursor in
// the NullRow state contributes NULL columns and a NULL rowid.
func (m *vdbe) gatherCursorRow(plan *aggPlan) (row []Value, rowids []Value, err error) {
	// Reused across rows rather than allocated per row: over a 100k-row scan
	// these two were 22.5% of ALL bytes allocated, and the GC time to rescan
	// that garbage was a third of the query's CPU. Safe because the pair lives
	// exactly as long as the aggStep call below it -- aggStep cloneValues()
	// anything it keeps (the group's anchor row) -- and because
	// gatherCursorRow is reachable only from OpAggStep
	// and hashAggStep, never re-entrantly from expression evaluation.
	row = growValues(&m.aggRowBuf, plan.nCols)
	rowids = growValues(&m.aggRowidBuf, len(plan.scopes))
	if plan.rowCols != nil {
		if err := m.gatherCols(plan, row); err != nil {
			return nil, nil, err
		}
		return row, m.gatherRowids(plan, rowids), nil
	}
	// The ROW, once per physical cursor.
	for _, g := range plan.gathers {
		cur := m.cursors[g.cursor]
		vals, verr := cur.fullRowGenErrs()
		if verr != nil {
			return nil, nil, verr
		}
		if n := len(vals); n > g.n {
			vals = vals[:g.n] // a cursor may carry more than this source exposes
		}
		copy(row[g.offset:g.offset+len(vals)], vals)
		if cur.hasGeneratedCols() {
			if err := plan.virtualErrs(row[g.offset:g.offset+len(vals)], g.offset); err != nil {
				return nil, nil, err
			}
		}
	}
	return row, m.gatherRowids(plan, rowids), nil
}

// virtualErrs raises the error of the first VIRTUAL column of a gathered
// row that something reads (virtReads), or keeps it for the anchor to raise
// (virtAnchor), and leaves any other one NULL.
func (plan *aggPlan) virtualErrs(vals []Value, offset int) error {
	for i := range vals {
		if vals[i].Typ != valueGenErr {
			continue
		}
		if plan.virtReads == nil || offset+i >= len(plan.virtReads) || plan.virtReads[offset+i] {
			if plan.virtAnchor {
				continue
			}
			return genErrOf(vals[i])
		}
		vals[i] = Value{}
	}
	return nil
}

// rowFromKeys is whether a step's row is its GROUP BY key's registers: every
// column anything reads is a key's bare read, the group's first row is its
// anchor (no census site, no certificate), and nothing reads its rowids.
func (plan *aggPlan) rowFromKeys() bool {
	if plan.rowFree || plan.anchorKeep == nil || plan.magnet != nil && len(plan.magnet.sites) > 0 || plan.anchorCheck != nil {
		return false
	}
	for _, c := range plan.rowCols {
		if !slices.Contains(plan.keyCols, c) {
			return false
		}
	}
	return true
}

// gatherCols fills just plan.rowCols of row. A VIRTUAL column among them
// raises its own error, as its read does in C; one outside them is not read.
func (m *vdbe) gatherCols(plan *aggPlan, row []Value) error {
	for _, c := range plan.rowCols {
		for _, g := range plan.gathers {
			if c < g.offset || c >= g.offset+g.n {
				continue
			}
			if err := m.cursors[g.cursor].readColumn(c-g.offset, &row[c]); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

// gatherRowids is gatherCursorRow's rowid half.
func (m *vdbe) gatherRowids(plan *aggPlan, rowids []Value) []Value {
	// The ROWIDS, once per SCOPE, since that is what evalCtx.rowids is indexed
	// by. A scope with no rowid pseudo-column of its own -- a derived table, a
	// view, and every member of a materialized join GROUP -- has none to
	// publish, so it is NULL rather than the backing cursor's.
	for i, curIdx := range plan.cursors {
		if plan.scopes[i].noRowid {
			rowids[i] = Value{Typ: Null}
			continue
		}
		cur := m.cursors[curIdx]
		if cur.rowidNull {
			rowids[i] = Value{Typ: Null}
		} else {
			rowids[i] = Value{Typ: Int, I: int64(cur.rowid)}
		}
	}
	return rowids
}

// growValues returns buf re-sliced to n, reallocating only when it is too
// small, and zeroes it so a reused buffer never leaks a previous row's values
// into a column this row does not write (gatherCursorRow copies only the
// columns each cursor actually provides).
func growValues(buf *[]Value, n int) []Value {
	if cap(*buf) < n {
		*buf = make([]Value, n)
	}
	out := (*buf)[:n]
	for i := range out {
		out[i] = Value{}
	}
	return out
}

// The three item sets an aggResultInfo can select, matching aggAccumulators'
// three parallel accumulator slices.
const (
	aggSetOut    = iota // a select-list output column (plan.outPlans[idx])
	aggSetHaving        // the HAVING expression (plan.havingPlan; idx ignored)
	aggSetOrder         // a GROUP BY ORDER BY term (plan.orderPlans[idx].item)
	aggSetFinal         // every select-list item's aggregates, finalized for their errors alone
)

// aggResultInfo is an OpAggResult P4 payload: which single item (select-list
// column, HAVING, or ORDER BY term) to finalize+evaluate for the current
// group.
type aggResultInfo struct {
	plan *aggPlan
	set  int
	idx  int
	// conv says the items run here in C's order (aggPlan.converts), so an IN
	// may convert a group value in place as C does.
	conv bool
	// preset: the registers holding the item's aggregate values, in order,
	// computed by a segment guard that ran no steps; the item runs over them
	// rather than over its accumulators.
	preset []int
}

// aggAccumulators is the VM's live per-group accumulator state (vdbe.aggAccs):
// one instantiated *aggItem set per select-list item, plus the HAVING set and
// one set per ORDER BY expression term -- cloned fresh from the plan's
// templates by OpAggReset and stepped over the group's rows by OpAggStep.
type aggAccumulators struct {
	out    [][]*aggItem
	having []*aggItem
	order  [][]*aggItem

	// conv is the group values an IN of this group's result converted, which
	// every item evaluated after it reads converted (groupConv).
	conv []groupConvValue

	// magnets are this group's own instances of the query's min()/max() census
	// sites (aggPlan.magnet). Deliberately SEPARATE accumulators from whatever
	// clones those same calls' output items already get, so running the census
	// can never perturb an aggregate's value.
	magnets []*aggItem

	// anchorVals/anchorRowids snapshot the LAST row on which magnetWalk left
	// the magnet clear -- the group's anchor for bare (non-grouped,
	// non-aggregated) columns and for a correlated subquery in the same item.
	// Copied, because the row/rowid slices the step opcodes hand in are reused
	// across rows (see aggRowCtx).
	anchorVals   []Value
	anchorRowids []Value
	haveAnchor   bool
	// rowFree is the plan's (aggPlan.rowFree): nothing reads the anchor, so it
	// is not copied. rowWidth, when not zero, is how much of it anything reads
	// (aggPlan.rowWidth), and all of it that is copied.
	rowFree  bool
	rowWidth int
	// fromKeys is a hash aggregate group whose plan reads nothing of its
	// anchor but GROUP BY key columns, of the first row (rowFromKeys): the
	// anchor is not kept, anchorRow reads those columns from the group's key,
	// the first row's.
	fromKeys bool
	// cols, when not nil, is the plan's rowCols, the only columns anything
	// reads: anchorVals then holds just those, in that order, and anchorRow
	// places them back at their columns. A group's anchor is its key's few
	// columns, not the whole joined row.
	cols []int
	// keep is the plan's anchorKeep.
	keep []int
	// slab, when not nil, is where the anchor is copied to: the hash
	// aggregate's (aggSlab), for a group whose anchor is taken once.
	slab *aggSlab

	// magnetHit is M, SQLite's regHit. It is a REGISTER, so it survives from
	// one scanned row to the next: a row on which every census site is jumped
	// over inherits the last verdict written, which is exactly how a run of
	// DISTINCT duplicates after a first winner keeps the anchor pinned to that
	// winner. Resetting it per row is a wrong answer -- caught by
	// TestR26AnchorFuzz over y = 0,NULL,0,NULL,0 and "max(DISTINCT y)", where
	// rows 3-5 are all duplicates and must NOT re-anchor.
	//
	// seenRow is S, SQLite's regAcc/iUseFlag: false on the first row of the
	// group, true afterwards. magnetS is aggPlan.magnet.allocS, copied here so
	// magnetWalk needs nothing but the row's ctx. See magnetWalk.
	magnetHit bool
	seenRow   bool
	magnetS   bool
	// virtAnchor is the plan's: the row that becomes the anchor raises the
	// error a VIRTUAL column it reads holds.
	virtAnchor bool

	// check, checkVals, checkSeen and anchorRisk are the anchor certificate's
	// per-group state (anchor_certificate.go): the slots to compare, the first
	// row's values, and whether two rows have disagreed.
	check      *anchorCheck
	checkVals  []Value
	checkSeen  bool
	anchorRisk bool

	// lean is the segment-0 accumulators in aggStep's order when every one is
	// a count, sum, total, avg, min or max of a register with no FILTER,
	// ORDER BY or DISTINCT, and leanState says whether it was worked out (1)
	// or cannot be (-1). See aggStepLean. leanOf is the plan they were worked
	// out for: reuseAggAccs resets the same items from the same plan, so they
	// stand once their collations are resolved again.
	lean      []*aggItem
	leanState int8
	leanOf    *aggPlan
}

// magnetWalk runs the query's min()/max() census over one row and reports
// whether the row becomes the group's anchor, reproducing updateAccumulator's
// register dance around the conditional copy of the row's columns
// (select.c, c:155809-155950).
//
// M is the magnet (regHit), starting clear; each census site may set it:
//
//	site has a FILTER and S is allocated -> M := S    (OP_Copy regAcc,regHit)
//	site is skipped (FILTER rejects the row, or its DISTINCT already saw this
//	  argument)                          -> M untouched: the PREVIOUS site's
//	                                        verdict stands
//	otherwise                            -> M := 0, step, M := 1 iff the
//	                                        accumulator did not change
//	                                        (OP_CollSeq then OP_AggStep --
//	                                        aggItem.magnetStep, sql_agg.go)
//
// An empty census leaves M := S: with no min/max only the group's first row
// (S == false) anchors. After the walk, M == false makes this row the anchor.
// C never resets M per group; resetting here is equivalent, since on a group's
// first row S is false and every site copies S or clears M (a DISTINCT site
// cannot skip on a first row: its dedup table is reopened per group).
//
// Over t0(a,b) = (3,5),(1,7),(2,9):
//
//	SELECT count(*), a, b FROM t0 HAVING min(a)>0 ORDER BY max(b)  -> 3|1|7
//	SELECT max(b), min(a) FILTER (WHERE b<9), a, b FROM t0         -> 9|1|2|9
//	   ... the same with "GROUP BY 1=1" appended                   -> 9|1|1|7
//	SELECT max(DISTINCT b), a, b FROM td3(1,5),(2,9),(3,9)         -> 9|3|9
func (a *aggAccumulators) magnetWalk(ctx *evalCtx, regs []Value) error {
	a.certifyAnchor(ctx)
	if len(a.magnets) == 0 {
		a.magnetHit = a.seenRow
	}
	for _, site := range a.magnets {
		if site.filter != nil && a.magnetS {
			a.magnetHit = a.seenRow
		}
		touched, siteHit, err := site.magnetStep(ctx, regs)
		if err != nil {
			return err
		}
		if touched {
			a.magnetHit = siteHit
		}
	}
	a.seenRow = true
	if a.magnetHit {
		return nil
	}
	if a.fromKeys {
		a.haveAnchor = true
		return nil
	}
	if a.virtAnchor {
		if err := rowGenErr(ctx.vals); err != nil {
			return err
		}
	}
	if a.rowFree {
		a.anchorVals, a.anchorRowids = ctx.vals, ctx.rowids
	} else {
		vals := ctx.vals
		if a.cols != nil {
			if a.haveAnchor && a.keep != nil && anchorColsSpelledAs(a.anchorVals, vals, a.cols) {
				return nil
			}
			var buf [8]Value
			vals = buf[:0]
			for _, c := range a.cols {
				if c < len(ctx.vals) {
					vals = append(vals, ctx.vals[c])
				} else {
					vals = append(vals, Value{Typ: Null})
				}
			}
		} else if a.rowWidth > 0 && a.rowWidth < len(vals) {
			vals = vals[:a.rowWidth]
		}
		if a.cols == nil && a.haveAnchor && a.keep != nil && anchorSpelledAs(a.anchorVals, vals, a.keep) {
			return nil
		}
		if a.slab != nil {
			a.anchorVals, a.anchorRowids = a.slab.cloneValues(vals), a.slab.cloneValues(ctx.rowids)
		} else {
			a.anchorVals = cloneValues(vals)
			a.anchorRowids = cloneValues(ctx.rowids)
		}
	}
	a.haveAnchor = true
	return nil
}

// anchorSpelledAs reports whether row holds, at every one of cols, exactly
// what anchor does: a copy of row would read back the same.
func anchorSpelledAs(anchor, row []Value, cols []int) bool {
	for _, c := range cols {
		if c >= len(anchor) || c >= len(row) || anchor[c].intReal != row[c].intReal || !anchorValuesIdentical(anchor[c], row[c]) {
			return false
		}
	}
	return true
}

// anchorColsSpelledAs is anchorSpelledAs for an anchor holding only cols.
func anchorColsSpelledAs(anchor, row []Value, cols []int) bool {
	for i, c := range cols {
		if i >= len(anchor) || c >= len(row) || anchor[i].intReal != row[c].intReal || !anchorValuesIdentical(anchor[i], row[c]) {
			return false
		}
	}
	return true
}

// anchorRow returns the row a groupBareColExpr placeholder (or a correlated
// subquery in the item) reads for the current group: the row magnetWalk last
// accepted. A whole-table aggregate whose scan stepped no rows still emits one
// row, and C reads every column in it as NULL ("SELECT max(b), c FROM t1" over an
// empty t1 is (NULL, NULL); "count(*), c" is (0, NULL)), so the anchor is then an
// all-NULL row of plan's width. A GROUP BY group is never empty.
//
// An anchor kept as its columns alone (cols) is placed back at them in buf.
func (a *aggAccumulators) anchorRow(plan *aggPlan, buf *anchorRowBuf, groupKey []Value) (vals, rowids []Value) {
	if !a.haveAnchor {
		return make([]Value, plan.nCols), make([]Value, len(plan.scopes))
	}
	if a.cols == nil {
		return a.anchorVals, a.anchorRowids
	}
	row := buf.row
	if len(row) != a.rowWidth || len(buf.cols) != len(a.cols) || unsafe.SliceData(buf.cols) != unsafe.SliceData(a.cols) {
		row = growValues(&buf.row, a.rowWidth)
		buf.cols = a.cols
	}
	for i, c := range a.cols {
		if c >= len(row) {
			continue
		}
		v := Value{}
		if a.fromKeys {
			if k := slices.Index(plan.keyCols, c); k >= 0 && k < len(groupKey) {
				v = groupKey[k]
			}
		} else if i < len(a.anchorVals) {
			v = a.anchorVals[i]
		}
		row[c] = v
	}
	if a.fromKeys {
		plan.readRealCols(row)
		// Nothing reads a key-read group's rowids; they are NULL.
		if len(buf.rowids) != len(plan.scopes) {
			buf.rowids = make([]Value, len(plan.scopes))
		}
		return row, buf.rowids
	}
	return row, a.anchorRowids
}

// keyColumn is the result of p where it is a bare column a key-read group
// takes from its key: the value anchorRow places there, read as readRealCols
// reads it, without the row. false for any other item.
func (a *aggAccumulators) keyColumn(plan *aggPlan, p *aggItemProgram, groupKey []Value) (Value, bool) {
	c := p.resultReg - p.colBase
	if !a.fromKeys || !a.haveAnchor || c < 0 || c >= p.nCols || c >= a.rowWidth || !slices.Contains(a.cols, c) || !p.runsNothing() {
		return Value{}, false
	}
	var v Value
	if k := slices.Index(plan.keyCols, c); k >= 0 && k < len(groupKey) {
		v = groupKey[k]
	}
	if slices.Contains(plan.realCols, c) {
		if v.Typ == Int {
			v = Value{Typ: Float, F: float64(v.I), Subtype: v.Subtype}
		} else {
			v.intReal = false
		}
	}
	if slices.Contains(plan.intCols, c) {
		v = recordValue(v)
	}
	return v, true
}

// anchorRowBuf is the row anchorRow places an anchor's read columns back in,
// and the columns it was cleared for: while they are the same, only they are
// ever written, so the rest is still NULL and the row is not cleared again.
type anchorRowBuf struct {
	row    []Value
	cols   []int
	rowids []Value
}

// newAggAccs clones a fresh accumulator set from plan's item templates
// (cloneAggTemplates) for a new group.
// reuseAggAccs is newAggAccs built in a, a set a finished execution left, when
// its shape fits plan: every accumulator is rebuilt from its template whole.
// Otherwise it is newAggAccs.
func reuseAggAccs(a *aggAccumulators, plan *aggPlan) *aggAccumulators {
	if a == nil || len(a.out) != len(plan.outPlans) || len(a.order) != len(plan.orderPlans) {
		return newAggAccs(plan)
	}
	for i, it := range plan.outPlans {
		if !resetAggItems(a.out[i], it.aggTemplates) {
			return newAggAccs(plan)
		}
	}
	var having, magnets []*aggItem
	if plan.havingPlan != nil {
		having = plan.havingPlan.aggTemplates
	}
	if plan.magnet != nil {
		magnets = plan.magnet.sites
	}
	if !resetAggItems(a.having, having) || !resetAggItems(a.magnets, magnets) {
		return newAggAccs(plan)
	}
	for i, op := range plan.orderPlans {
		var t []*aggItem
		if op.item != nil {
			t = op.item.aggTemplates
		}
		if !resetAggItems(a.order[i], t) {
			return newAggAccs(plan)
		}
	}
	// A min() or max() reset from its template resolves its collation again,
	// which leanReady waits for.
	lean, leanState := a.lean[:0], int8(0)
	if a.leanOf == plan && !minMaxCollationPending(a.lean) {
		lean, leanState = a.lean, a.leanState
	}
	*a = aggAccumulators{out: a.out, having: a.having, order: a.order, magnets: a.magnets,
		check: plan.anchorCheck, rowFree: plan.rowFree, rowWidth: plan.rowWidth, cols: plan.rowCols, keep: plan.anchorKeep, virtAnchor: plan.virtAnchor,
		lean: lean, leanState: leanState, leanOf: plan}
	if plan.magnet != nil {
		a.magnetS = plan.magnet.allocS
	}
	return a
}

func newAggAccs(plan *aggPlan) *aggAccumulators { return (&aggSlab{exact: true}).newAggAccs(plan) }

// aggStepNullRow is the row and rowids an OpAggStep that reads nothing but
// registers (aggPlan.rowFree) steps with.
func (m *vdbe) aggStepNullRow(plan *aggPlan) (row, rowids []Value) {
	if n := plan.nCols + len(plan.scopes); len(m.aggNullRow) < n {
		m.aggNullRow = make([]Value, n)
	}
	return m.aggNullRow[:plan.nCols:plan.nCols], m.aggNullRow[plan.nCols : plan.nCols+len(plan.scopes)]
}

// aggRowCtx builds the evalCtx an aggregate opcode uses for a row: the query's
// scopes, the row's concatenated values, one rowid per table (NULL for a LEFT
// JOIN's NULL-extended table), and the outer/pager/params plumbing. It is reused
// across rows (m.aggCtx), allocated on first use (allocating per row was 38.7% of
// bytes over 100k rows; inlining it bloated every machine). Safe: nothing retains
// it (aggStep clones the row images it keeps), and only the OpAggStep /
// hashAggStep / key opcode bodies call it, never re-entrantly.
func (m *vdbe) aggRowCtx(plan *aggPlan, row []Value, rowids []Value) *evalCtx {
	if m.aggCtx == nil {
		m.aggCtx = new(evalCtx)
	}
	c := m.aggCtx
	*c = evalCtx{}
	c.tables, c.vals, c.rowids, c.outer, c.pager, c.params = plan.scopes, row, rowids, m.outer, m.pager, m.params
	return c
}

// aggStep advances every accumulator in the select list, HAVING and ORDER BY
// sets over one row (aggItem.step). m.regs rides along so an accumulator reads
// the argument register the scan body computed (aggItem.rowValue/rowRegs;
// planAggArgRegs); the sorted drain fills those registers from the sorter record
// (aggDrainRow). A missing register is an internal error, not a fallback.
//
// seg is the step segment this opcode owns (aggItem.stepSeg): only its
// accumulators advance. C codes one OP_AggStep per aggregate after that
// aggregate's arguments (select.c:6824, 6906, 6942), so a later aggregate's
// argument is never evaluated before an earlier one's step; a plan with nothing
// to separate has one segment.
//
// magnetWalk runs with segment 0, once per row, as the census is per row in C.
// Running it per segment would change no answer (it is idempotent within a row:
// nothing improves on a value just accepted), but that is a property of the
// magnetStep bodies, not of this function.
func (m *vdbe) aggStep(ctx *evalCtx, seg int) error {
	// Anchor bookkeeping for bare columns (see aggAccumulators.magnetWalk).
	// C SQLite runs this BEFORE it loads the accumulator columns and after
	// every aggregate has stepped; the order relative to the item accumulators
	// below cannot matter, since the census sites are separate accumulators
	// that share no state with them.
	if seg == 0 {
		if err := m.aggAccs.magnetWalk(ctx, m.regs); err != nil {
			return err
		}
	}
	for _, accs := range m.aggAccs.out {
		if err := stepAccs(accs, ctx, m.regs, seg); err != nil {
			return err
		}
	}
	if err := stepAccs(m.aggAccs.having, ctx, m.regs, seg); err != nil {
		return err
	}
	for _, accs := range m.aggAccs.order {
		if err := stepAccs(accs, ctx, m.regs, seg); err != nil {
			return err
		}
	}
	return nil
}

// aggStepLeanOff turns aggStepLean off, for tests that compare it with aggStep.
var aggStepLeanOff bool

// aggStepLean steps a's accumulators over the registers when nothing else
// in aggStep has work on this row: no min/max census and no anchor
// certificate, so after the group's first row magnetWalk only re-sets
// magnetHit to true; and every accumulator is a plain count, sum, total,
// avg, min or max of a register (aggAccumulators.lean). It reports false,
// having done nothing, for any other row.
func (a *aggAccumulators) aggStepLean(regs []Value, enc TextEncoding) bool {
	if !a.leanReady(len(regs)) {
		return false
	}
	for _, it := range a.lean {
		if it.kind == aggCountStar {
			it.cnt++
			continue
		}
		it.leanStep(regs[it.rowRegs[aggExprArg]-1], enc)
	}
	return true
}

// groupCap is OpGroupCap's P4: the registers of the LIMIT and of the OFFSET
// still to meet (offset -1 for none), whose sum caps a batch's groups.
type groupCap struct{ limit, offset int }

// of is the cap, false where the LIMIT is none or the sum overflows: no
// batch reaches it.
func (g groupCap) of(regs []Value) (int64, bool) {
	n := regs[g.limit].I
	if n < 0 {
		return 0, false
	}
	if g.offset >= 0 {
		o := regs[g.offset].I
		if o > math.MaxInt64-n {
			return 0, false
		}
		n += o
	}
	return n, true
}

// groupCut is OpGroupBound's P4: the cap, and the one column whose order the
// groups arrive in, descending where desc (segGroupsCut).
type groupCut struct {
	cap  groupCap
	col  int
	desc bool
}

// groupsBatch is OpGroupBound's answer. A batch costs its loop a compare a
// row, and the VDBE a visit a group, so it is taken only where the rows it
// leaves unread clearly outweigh them; elsewhere the loop reads every row,
// as it does without a LIMIT.
func (m *vdbe) groupsBatch(op *Instruction) bool {
	b := op.P4.(*groupCut)
	cur := m.cursors[op.P1]
	n, ok := b.cap.of(m.regs)
	if !ok || cur == nil || cur.tbl == nil {
		return false
	}
	return cur.pager.segGroupsCut(cur.tbl.root, b.col, b.desc, n)
}

// hashAggClear is OpHashAggClear: it bills the rows the loop read for the
// groups let out (P3 0) or for a batch it stopped (P3 1), and drops them.
// The opcodes of the batched loop keep their bodies out of runLoop, whose
// code for every other opcode they would otherwise slow.
func (m *vdbe) hashAggClear(op *Instruction) {
	if h := m.hashAgg; h != nil && h.stream {
		if op.P3 == 0 {
			m.nRead += h.rows - h.billed
		} else {
			m.nRead += h.streamReads()
			if h.past {
				m.nRead++
			}
		}
	}
	m.hashAgg = nil
}

// groupCapPast is OpGroupCap: whether the row in r[P1..] starts a group past
// the cap, which it then marks read and starts counting again from; else the
// row's group, where new, is counted in r[P3+P5] and kept in r[P3..].
func (m *vdbe) groupCapPast(op *Instruction) bool {
	n := int(op.P5)
	key, last, made := m.regs[op.P1:op.P1+n], m.regs[op.P3:op.P3+n], &m.regs[op.P3+n]
	if made.I > 0 && keysEqual(key, last) {
		return false
	}
	if limit, ok := op.P4.(groupCap).of(m.regs); ok && made.I >= limit {
		if m.hashAgg != nil {
			m.hashAgg.past = true
		}
		*made = Value{Typ: Int}
		return true
	}
	for i := range key {
		last[i] = copyValue(key[i])
	}
	*made = Value{Typ: Int, I: made.I + 1}
	return false
}

// leanReady reports whether aggStepLean steps a's accumulators over a file
// of nregs registers, working out which they are the first time.
func (a *aggAccumulators) leanReady(nregs int) bool {
	if aggStepLeanOff || !a.seenRow || len(a.magnets) != 0 || a.check != nil {
		return false
	}
	if a.leanState == 0 {
		if minMaxCollationPending(a.having) || slices.ContainsFunc(a.out, minMaxCollationPending) || slices.ContainsFunc(a.order, minMaxCollationPending) {
			return false
		}
		a.leanState = -1
		lean, ok := a.lean[:0], true
		for _, accs := range a.out {
			if lean, ok = leanItems(lean, accs, nregs); !ok {
				return false
			}
		}
		if lean, ok = leanItems(lean, a.having, nregs); !ok {
			return false
		}
		for _, accs := range a.order {
			if lean, ok = leanItems(lean, accs, nregs); !ok {
				return false
			}
		}
		a.lean, a.leanState = lean, 1
	}
	return a.leanState > 0
}

// minMaxCollationPending reports whether a min() or max() among accs has
// yet to resolve its argument's collation, which its step does on the
// group's second value.
func minMaxCollationPending(accs []*aggItem) bool {
	return slices.ContainsFunc(accs, func(it *aggItem) bool {
		return (it.kind == aggMin || it.kind == aggMax) && !it.argCollSet
	})
}

// leanStep is a lean accumulator's step over its argument's value.
func (it *aggItem) leanStep(v Value, enc TextEncoding) {
	if v.Typ == Null {
		return
	}
	if it.kind == aggMin || it.kind == aggMax {
		if !it.haveBest {
			it.best, it.haveBest = v, true
			return
		}
		it.minMaxStep(v, it.argColl, enc)
		return
	}
	it.cnt++
	if it.kind != aggCount {
		asInt, i, f := aggNumericContribution(v)
		if it.orderStrict {
			it.sumWatch(asInt, i, f)
		}
		it.sumStep(asInt, i, f)
	}
}

// aggStepLeanRows is aggStepLean over each of rows in turn, rows of the
// registers from lo that native code gathered (stepGathered), once
// leanReady. Each accumulator takes every row before the next takes any: a
// lean one reads only its own register and its own state, so that is the
// order aggStepLean steps each one in. It reports false, having done
// nothing, when some accumulator's register is not in the rows.
func (a *aggAccumulators) aggStepLeanRows(rows [][]Value, lo, width int, enc TextEncoding) bool {
	for _, it := range a.lean {
		if at := it.rowRegs[aggExprArg] - 1 - lo; it.kind != aggCountStar && (at < 0 || at >= width) {
			return false
		}
	}
	for _, it := range a.lean {
		if it.kind == aggCountStar {
			it.cnt += int64(len(rows))
			continue
		}
		at := it.rowRegs[aggExprArg] - 1 - lo
		was := unsafe.SliceData(it.best.S)
		for _, r := range rows {
			it.leanStep(r[at], enc)
		}
		// A min() or max() keeps the value itself, and the rows' memory is
		// gathered into again once they are stepped.
		if p := unsafe.SliceData(it.best.S); p != nil && p != was {
			it.best.S = bytes.Clone(it.best.S)
		}
	}
	return true
}

// leanItems appends accs' segment-0 accumulators to lean, reporting false
// when one is not a plain count, sum, total or avg of one of nregs registers.
func leanItems(lean, accs []*aggItem, nregs int) ([]*aggItem, bool) {
	for _, it := range accs {
		if it.stepSeg != 0 {
			continue
		}
		if it.filter != nil || it.orderBy != nil || it.distinct {
			return lean, false
		}
		switch it.kind {
		case aggCountStar:
		case aggCount, aggSum, aggTotal, aggAvg, aggMin, aggMax:
			if r := it.rowRegs[aggExprArg]; r <= 0 || r > nregs {
				return lean, false
			}
		default:
			return lean, false
		}
		lean = append(lean, it)
	}
	return lean, true
}

// stepAccs steps every accumulator in one item's set that belongs to step
// segment seg over ctx's row. The rest belong to another of this row's step
// opcodes and are skipped here -- see aggStep.
func stepAccs(accs []*aggItem, ctx *evalCtx, regs []Value, seg int) error {
	for _, acc := range accs {
		if acc.stepSeg != seg {
			continue
		}
		if err := acc.step(ctx, regs); err != nil {
			return err
		}
	}
	return nil
}

// aggResult finalizes the selected item's accumulators and evaluates its
// rewritten expression tree for the current group -- select.c's own pair,
// finalizeAggFunctions (:6733, one OP_AggFinal per aggregate into
// AggInfoFuncReg) followed by ordinary expression coding over the registers it
// wrote (:8746-8748 for the sorted GROUP BY drain, :8905-8911 for a whole-table
// aggregate).
//
// The tree is RUN, never walked: the item's program reads the three
// placeholders out of a register block this function seeds (aggItemProgram,
// vdbe_agg_item_codegen.go), and an item that did not lower never got this
// far -- compileAggItemPrograms refused the statement at COMPILE time.
func (m *vdbe) aggResult(info *aggResultInfo, groupKey []Value) (Value, error) {
	plan := info.plan
	if m.aggAccs != nil && m.aggAccs.anchorRisk {
		return Value{}, fmt.Errorf("%w: a bare column in an aggregate query whose row order is not provably C SQLite's, and whose value differs between rows of one group, so which row is the anchor decides the answer", errVDBEUnsupported)
	}
	var it *itemPlan
	var accs []*aggItem
	switch info.set {
	case aggSetFinal:
		// finalizeAggFunctions (select.c:6733) runs before HAVING, so an
		// aggregate a dropped group's outputs name still raises.
		for _, out := range m.aggAccs.out {
			for _, acc := range out {
				if _, err := acc.finalize(); err != nil {
					return Value{}, err
				}
			}
		}
		return Value{}, nil
	case aggSetHaving:
		it, accs = plan.havingPlan, m.aggAccs.having
	case aggSetOrder:
		it, accs = plan.orderPlans[info.idx].item, m.aggAccs.order[info.idx]
	default: // aggSetOut
		it, accs = plan.outPlans[info.idx], m.aggAccs.out[info.idx]
	}
	aggVals := growValues(&m.aggValsBuf, len(accs))
	for i, acc := range accs {
		if info.preset != nil {
			aggVals[i] = m.regs[info.preset[i]]
			continue
		}
		v, err := acc.finalize()
		if err != nil {
			return Value{}, err
		}
		aggVals[i] = v
	}
	// A GROUP BY key is row-sourced, so it loses the JSON subtype too
	// (clearJSONSubtype); the hash-aggregate path builds its key record
	// separately from the row (OpHashAggStep's P1), so it is cleared here.
	if groupKey != nil {
		clearJSONSubtype(groupKey)
	}
	if m.aggAccs.fromKeys && len(groupKey) != len(plan.keyCols) {
		return Value{}, fmt.Errorf("engine: internal: a group read from its key has no key")
	}
	if p := it.prog; p != nil && p.prog != nil && len(m.aggAccs.conv) == 0 {
		if v, ok := p.seededNoAnchor(aggVals, groupKey); ok {
			return v, nil
		}
		if v, ok := m.aggAccs.keyColumn(plan, p, groupKey); ok {
			return v, nil
		}
	}
	bareVals, bareRowids := m.aggAccs.anchorRow(plan, &m.coldState().anchorRowBuf, groupKey)
	if len(m.aggAccs.conv) > 0 {
		groupKey, bareVals = m.convertedGroup(plan, it, aggVals, groupKey, bareVals)
	}
	if p := it.prog; p != nil && p.prog != nil {
		if v, ok := p.seeded(aggVals, groupKey, bareVals, bareRowids); ok {
			return v, nil
		}
	}
	if len(bareVals) < plan.nCols {
		// An anchor kept only as wide as anything reads it (aggPlan.rowWidth).
		pad := growValues(&m.coldState().anchorPad, plan.nCols)
		copy(pad, bareVals)
		bareVals = pad
	}
	// The compiled item: run seeds the three register blocks and the
	// program reads them, C's answer for the same nodes (AggInfoFuncReg,
	// expr.c:5342; AggInfoColumnReg, expr.c:4996; the key via OP_Column,
	// select.c:8657). A subquery in the item reads the same blocks across
	// the frame (OpOuterAggReg, rewriteAggItemBodies).
	//
	// Two former declines, recorded because the reasoning matters:
	//
	//   - aggnested.test's "SELECT * FROM t0 WHERE EXISTS (SELECT 1 FROM t1
	//     GROUP BY c3 HAVING (SELECT count(*) FROM (SELECT 1 UNION ALL SELECT
	//     sum(DISTINCT c1))))" does not hoist sum(DISTINCT c1) into t0's
	//     WHERE: SF_Aggregate comes from the result set alone
	//     (resolve.c:1978-1985, before WHERE at :2005), and only pEList/ORDER
	//     BY/HAVING are analyzed (select.c:8432-8442), so that call would be
	//     "misuse of aggregate" (expr.c:5333-5344). It answers only because
	//     countOfViewOptimization (select.c:7137) deletes each arm's select
	//     list first (count_of_view.go).
	//   - "SELECT k, avg(v) AS av FROM t GROUP BY k HAVING EXISTS (SELECT 1
	//     WHERE av>3)" was blocked by outerAliasAggCall rejecting an
	//     unqualified argument in resolveAlias's copy of the aliased call
	//     (resolve.c:69-101); it answers (1,4.0).
	//
	// An item that does not lower fails at compile time, so this check only
	// guards per-execution widths.
	if p := it.prog; p.runnable(m, aggVals, groupKey, bareVals, bareRowids) {
		var conv *[]groupConvValue
		if info.conv {
			conv = &m.aggAccs.conv
		}
		return p.run(m, conv, aggVals, groupKey, bareVals, bareRowids)
	}
	return Value{}, fmt.Errorf("%w: aggregate result item's register block does not match its program", errVDBEUnsupported)
}

// aggPlanReadsOnlyLoweredCols reports whether every value this plan consumes
// arrives through a lowered register, so a caller with no cursor (the columnar
// GROUP BY driver, segment_group.go) can hand over an empty row. Excluded: a
// min()/max() anchor and usesGroupBare (a bare column read from the gathered
// row), and hoisted aggregates (evaluated from the row). HAVING and ORDER BY
// programs are excluded outright, since they may read the anchor row.
func aggPlanReadsOnlyLoweredCols(plan *aggPlan) bool {
	return aggPlanReadsOnlyLoweredColsExceptOrder(plan) && len(plan.orderPlans) == 0
}

// havingReadsNoRow reports whether a rewritten HAVING is built only of
// aggregate and group-key placeholders, literals, parameters and operators over
// them. Anything else -- a subquery, which can read the outer row, or a node
// this list does not know -- answers false.
func havingReadsNoRow(e Expr) bool {
	all := func(es ...Expr) bool {
		for _, x := range es {
			if x != nil && !havingReadsNoRow(x) {
				return false
			}
		}
		return true
	}
	switch x := e.(type) {
	case groupAggExpr, groupKeyExpr, LiteralExpr, ParamExpr:
		return true
	case UnaryExpr:
		return all(x.X)
	case BinaryExpr:
		return all(x.L, x.R)
	case IsNullExpr:
		return all(x.X)
	case BetweenExpr:
		return all(x.X, x.Lo, x.Hi)
	case CastExpr:
		return all(x.X)
	case CollateExpr:
		return all(x.X)
	case InExpr:
		return x.Sub == nil && all(x.X) && all(x.List...)
	}
	return false
}

// aggPlanBareOnly is aggPlanReadsOnlyLoweredColsExceptOrder letting the
// outputs read the group's bare columns, for the columnar walk's bulk path,
// which steps each group once with its whole last row: the row they read when
// no min()/max() census picks another and no certificate checks it.
func aggPlanBareOnly(plan *aggPlan) bool {
	if plan == nil || plan.anchorCheck != nil || plan.magnet != nil && len(plan.magnet.sites) != 0 {
		return false
	}
	for _, item := range plan.outPlans {
		if item == nil || len(item.hoisted) != 0 {
			return false
		}
	}
	hp := plan.havingPlan
	return hp == nil || !hp.usesGroupBare && len(hp.hoisted) == 0 && havingReadsNoRow(hp.rewritten)
}

// aggPlanBareMagnet is aggPlanBareOnly for a plan with one min()/max() census
// site: the group's bare columns then read the first row holding that
// extreme, which the bulk path finds and steps the group with.
func aggPlanBareMagnet(plan *aggPlan) bool {
	if plan == nil || plan.anchorCheck != nil || plan.magnet == nil || len(plan.magnet.sites) != 1 {
		return false
	}
	st := plan.magnet.sites[0]
	if st == nil || st.kind != aggMin && st.kind != aggMax || st.filter != nil || st.distinct || st.orderBy != nil || st.minMaxLastWins {
		return false
	}
	for _, item := range plan.outPlans {
		if item == nil || len(item.hoisted) != 0 {
			return false
		}
	}
	hp := plan.havingPlan
	return hp == nil || !hp.usesGroupBare && len(hp.hoisted) == 0 && havingReadsNoRow(hp.rewritten)
}

// aggPlanReadsOnlyLoweredColsExceptOrder is the same test without the ORDER BY
// exclusion, for the columnar GROUP BY recognizer, which accepts only an
// OpHashAggSort drain, emitted only when ORDER BY is the group keys
// (orderIsGroupKeyOrder), so no order expression is evaluated. Without it
// "... GROUP BY k ORDER BY k" declined while the same query without ORDER BY was
// served.
func aggPlanReadsOnlyLoweredColsExceptOrder(plan *aggPlan) bool {
	if plan == nil {
		return false
	}
	for _, item := range plan.outPlans {
		if item == nil || item.usesGroupBare || len(item.hoisted) != 0 {
			return false
		}
	}
	// A HAVING is the same test plus havingReadsNoRow: its aggregates are
	// stepped from lowered registers like the outputs' (aggPlanStepOrder lists
	// them), and over aggregates, group keys and constants it reads no row.
	if hp := plan.havingPlan; hp != nil && (hp.usesGroupBare || len(hp.hoisted) != 0 || !havingReadsNoRow(hp.rewritten)) {
		return false
	}
	// A min()/max() census does not disqualify the plan once the checks
	// above pass: a site exists so a bare column can read the anchor row,
	// and usesGroupBare and hoisted are false, so nothing reads it. The
	// extreme itself comes from the argument register the columnar driver
	// fills (segGroupPlan.argRegs). Excluding it cost "SELECT k, min(v),
	// max(v) FROM t GROUP BY k ORDER BY k" the columnar path (129ms vs C's
	// 86ms). Each site must still be this statement's min/max with no
	// FILTER, since a filtered site steps a different subset of rows.
	if plan.magnet != nil {
		for _, st := range plan.magnet.sites {
			if st == nil || st.filter != nil || (st.kind != aggMin && st.kind != aggMax) {
				return false
			}
		}
	}
	return true
}

// execAggStep is OpAggStep's body over the machine's live set.
func (m *vdbe) execAggStep(op *Instruction, plan *aggPlan) error {
	if op.P2 == 0 && op.P3 == 0 && plan.rowFree && m.aggAccs.aggStepLean(m.regs, m.encoding()) {
		return nil
	}
	var row, rowids []Value
	if op.P3 == 0 && plan.rowFree {
		row, rowids = m.aggStepNullRow(plan)
	} else if op.P3 == 0 { // source: plan.cursors (one or more joined table cursors)
		var err error
		if row, rowids, err = m.gatherCursorRow(plan); err != nil {
			return err
		}
	} else { // source: record register [cols.., rowids..] -- see aggRowSplit
		row, rowids = aggRowSplit(plan, m.recRegs[op.P1])
	}
	return m.aggStep(m.aggRowCtx(plan, row, rowids), op.P2)
}

// aggSlotSwap exchanges the machine's live set with slot's, an inlined
// body's (aggPlan.slot): called around each of the body's aggregate opcodes,
// it leaves the program's own set live between them. Slot 0 is the
// machine's own, which it leaves where it is.
func (m *vdbe) aggSlotSwap(slot int) {
	if slot == 0 {
		return
	}
	if len(m.aggSlots) < slot {
		m.aggSlots = append(m.aggSlots, make([]*aggAccumulators, slot-len(m.aggSlots))...)
	}
	m.aggAccs, m.aggSlots[slot-1] = m.aggSlots[slot-1], m.aggAccs
}

// registersKnown reports whether every per-row value plan's accumulators
// read comes from a register the compiled body stamped (rowRegs, obRegs),
// so moving the registers moves all of them.
func (plan *aggPlan) registersKnown() bool {
	for _, it := range aggPlanTemplates(plan) {
		for which := range it.rowRegs {
			if it.rowExpr(which) != nil && it.rowRegs[which] <= 0 {
				return false
			}
		}
		if len(it.obRegs) != len(it.orderBy) {
			return false
		}
		for _, r := range it.obRegs {
			if r <= 0 {
				return false
			}
		}
	}
	return true
}

// moved is plan for a body whose registers moved regOff up, stepping in
// slot: its templates copied with their registers moved, a template two
// item sets share still shared.
func (plan *aggPlan) moved(regOff, slot int) *aggPlan {
	cp := *plan
	cp.slot = slot
	seen := map[*aggItem]*aggItem{}
	items := func(ts []*aggItem) []*aggItem {
		if ts == nil {
			return nil
		}
		out := make([]*aggItem, len(ts))
		for i, t := range ts {
			if t == nil {
				continue
			}
			n, ok := seen[t]
			if !ok {
				n = &aggItem{aggItemPlan: t.aggItemPlan}
				for w, r := range n.rowRegs {
					if r > 0 {
						n.rowRegs[w] = r + regOff
					}
				}
				n.obRegs = make([]int, len(t.obRegs))
				for k, r := range t.obRegs {
					n.obRegs[k] = r + regOff
				}
				seen[t] = n
			}
			out[i] = n
		}
		return out
	}
	item := func(p *itemPlan) *itemPlan {
		if p == nil {
			return nil
		}
		c := *p
		c.aggTemplates = items(p.aggTemplates)
		return &c
	}
	if plan.magnet != nil {
		mg := *plan.magnet
		mg.sites = items(mg.sites)
		cp.magnet = &mg
	}
	cp.outPlans = make([]*itemPlan, len(plan.outPlans))
	for i, p := range plan.outPlans {
		cp.outPlans[i] = item(p)
	}
	cp.havingPlan = item(plan.havingPlan)
	cp.orderPlans = slices.Clone(plan.orderPlans)
	for i := range cp.orderPlans {
		cp.orderPlans[i].item = item(plan.orderPlans[i].item)
	}
	return &cp
}
