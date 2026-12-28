package engine

import (
	"slices"
	"sync/atomic"
)

// Merging a delta into a columnar fast path: computing corrections for rows
// the log superseded, removed, or added. The merge is O(delta log rows), not
// O(rows), using binary search over segment rowids.

// segDeltaRowsTested counts the log's rows segDeltaCorrection tested, for tests.
var segDeltaRowsTested atomic.Int64

// segDeltaCorrection returns the (subtract, add) pair for one table's log
// under a predicate set: rows the log invalidated vs. rows it added that match.
func (src *segSource) segDeltaCorrection(rootPage uint32, segs []*segment, preds []segPred) (sub, add int, served bool) {
	if src.delta == nil {
		return 0, 0, true
	}
	ti, known := src.tableOf[rootPage]
	if !known {
		// No log for this table at all, which is the clean case.
		return 0, 0, true
	}
	live := src.delta.live[ti]
	dead := src.delta.dead[ti]
	if len(live) == 0 && len(dead) == 0 {
		return 0, 0, true
	}
	// SUBTRACT: every rowid the log names -- superseded (live) or removed (dead)
	// -- whose row is still sitting in a segment and matched the predicates
	// there. Both maps are walked, because a live rowid that ALSO exists in a
	// segment is counted twice otherwise: once by the segments and once by the
	// add below.
	//
	// By POSITION, resolved once per delta and kept (namedPositions), and tested
	// on the predicates' own cells: finding each rowid and decoding its whole
	// row again on every query was 15 ms a count once half a table had been
	// deleted.
	pos := src.delta.namedPositions(ti, segs)
	if len(preds) == 0 {
		// Every row matches. A seek asks for this once a statement
		// (billScanAround), so the log is not walked for it.
		for _, at := range pos {
			sub += len(at)
		}
		return sub, len(live), true
	}
	for si, sg := range segs {
		for _, i := range pos[si] {
			matched, ok := segPosMatches(sg, i, preds)
			if !ok {
				return 0, 0, false
			}
			if matched {
				sub++
			}
		}
	}
	// ADD: the log's own live rows, tested as ROWS rather than through a column
	// block -- they are row-major and there is no block to read.
	segDeltaRowsTested.Add(int64(len(live)))
	for _, vals := range live {
		matched, ok := rowMatchesPreds(vals, preds)
		if !ok {
			return 0, 0, false
		}
		if matched {
			add++
		}
	}
	return sub, add, true
}

// segPosMatches is rowMatchesPreds for the row at position i of sg, reading
// only the predicates' columns. A segment of short rows (written before an ADD
// COLUMN) reads its row whole, so a column past a row's width is refused
// exactly as rowMatchesPreds refuses it.
func segPosMatches(sg *segment, i int, preds []segPred) (matched, served bool) {
	if !sg.fullWidth {
		return rowMatchesPreds(sg.rowAt(i), preds)
	}
	for _, pr := range preds {
		if pr.Col < 0 || pr.Col >= len(sg.cols) {
			return false, false
		}
		v := sg.Value(pr.Col, i)
		if v.Typ == Null || pr.Val.Typ == Null {
			return false, true
		}
		if !pr.Op.satisfied(compareValues(v, pr.Val)) {
			return false, true
		}
	}
	return true, true
}

// rowMatchesPreds evaluates preds against one materialized row, using the SAME
// comparator the column kernel uses (compareValues, via segPredHolds) so a row
// tested here and a row tested through a block cannot disagree.
//
// served is false for a column the row does not reach: that row's value is the
// column DEFAULT, which this does not know, so the exact answer is unavailable
// and the caller must decline rather than guess.
func rowMatchesPreds(vals []Value, preds []segPred) (matched, served bool) {
	for _, pr := range preds {
		if pr.Col < 0 || pr.Col >= len(vals) {
			return false, false
		}
		v := vals[pr.Col]
		// A NULL on either side makes no comparison TRUE, whatever the operator
		// -- the same rule the column kernel applies (segment_filter.go's own
		// note on why compareValues alone will NOT do this: it ORDERS a NULL
		// below every value, which is right for a sort and wrong for a WHERE).
		if v.Typ == Null || pr.Val.Typ == Null {
			return false, true
		}
		if !pr.Op.satisfied(compareValues(v, pr.Val)) {
			return false, true
		}
	}
	return true, true
}

// segDeltaSkips is, per segment, the sorted ROW POSITIONS the log invalidates --
// a rowid it superseded or removed -- so a driver walking the blocks can skip
// them with a merge pointer instead of a map probe per row.
//
// That distinction is the whole reason this exists. The log's rowids are few and
// the segment's rows are many, so asking "is this row's rowid in the log?" once
// per row is O(rows) map lookups, which at 100,000 rows costs more than the scan
// the fast path is replacing. Turning each of the log's rowids into a POSITION
// once, up front (segment.findRowid, a binary search) and sorting the result is
// O(delta * log rows), and the walk that consumes it is O(rows + delta).
//
// served is false when a position cannot be resolved exactly, which no caller may
// paper over: skipping the wrong row is a wrong answer.
func (src *segSource) segDeltaSkips(rootPage uint32, segs []*segment) (skips [][]int, live map[int64][]Value, served bool) {
	skips = make([][]int, len(segs))
	if src.delta == nil {
		return skips, nil, true
	}
	ti, known := src.tableOf[rootPage]
	if !known {
		return skips, nil, true
	}
	live = src.delta.live[ti]
	dead := src.delta.dead[ti]
	if len(live) == 0 && len(dead) == 0 {
		return skips, nil, true
	}
	// Shared with every other caller of this delta: read, never written.
	return src.delta.namedPositions(ti, segs), live, true
}

// namedPositions is, per segment of segs, the sorted positions of the rows the
// log names for table ti -- superseded (live) or removed (dead) -- each in the
// first segment holding it; a rowid no segment holds (a row the log added)
// has none. Resolving them is a binary search per rowid, so the answer is kept
// until the log or the segment list changes: a query after a bulk DELETE paid
// it for every one of tens of thousands of rowids, every time.
func (st *segDeltaState) namedPositions(ti int, segs []*segment) [][]int {
	live, dead := st.live[ti], st.dead[ti]
	st.posMu.Lock()
	defer st.posMu.Unlock()
	if c := st.posCache; c != nil && c.ti == ti && c.batches == st.batches &&
		c.nLive == len(live) && c.nDead == len(dead) && slices.Equal(c.segs, segs) {
		return c.pos
	}
	pos := make([][]int, len(segs))
	mark := func(rid int64) {
		for si, sg := range segs {
			if i, hit := sg.findRowid(rid); hit {
				pos[si] = append(pos[si], i)
				return
			}
		}
	}
	for rid := range live {
		mark(rid)
	}
	for rid := range dead {
		mark(rid)
	}
	for si := range pos {
		slices.Sort(pos[si])
	}
	st.posCache = &namedPosCache{ti: ti, batches: st.batches, nLive: len(live), nDead: len(dead), segs: slices.Clone(segs), pos: pos}
	return pos
}

// namedPosCache is namedPositions' kept answer and what it was computed from.
type namedPosCache struct {
	ti           int
	batches      int
	nLive, nDead int
	segs         []*segment
	pos          [][]int
}

// segDeltaSum is the delta's correction to a filtered sum: the matching
// segment copies it superseded or removed (sub), its own matching rows (add),
// and the sum of every one of their absolute values, for the caller's overflow
// bound. A NULL value counts toward neither, as sum() skips it. subApprox and
// addApprox count the values that make C's sum a REAL (segSumAdd).
type segDeltaSum struct {
	subSum, addSum       int64
	subN, addN           int
	subApprox, addApprox int
	abs                  uint64
}

// segDeltaSumCorrection is segDeltaCorrection for sum(col): which rows the
// delta takes away from and adds to the segments' answer, and by how much.
// served is false where the exact answer is out of reach -- a value that is
// not a whole number, a column a row does not reach, an absolute sum past int64.
func (src *segSource) segDeltaSumCorrection(rootPage uint32, segs []*segment, preds []segPred, col int) (segDeltaSum, bool) {
	var dc segDeltaSum
	if src.delta == nil {
		return dc, true
	}
	ti, known := src.tableOf[rootPage]
	if !known {
		return dc, true
	}
	live, dead := src.delta.live[ti], src.delta.dead[ti]
	if len(live) == 0 && len(dead) == 0 {
		return dc, true
	}
	// take folds one row's value into sum, n and dc.abs, if it matches.
	take := func(vals []Value, sum *int64, n, approx *int) bool {
		matched, ok := rowMatchesPreds(vals, preds)
		if !ok {
			return false
		}
		if !matched {
			return true
		}
		if col < 0 || col >= len(vals) {
			return false
		}
		v := vals[col]
		if v.Typ == Null {
			return true
		}
		if !segSumAdd(v, sum, &dc.abs, approx) {
			return false
		}
		*n++
		return true
	}
	// SUBTRACT the segment copy of every rowid the log names: superseded or
	// removed, the segments counted it and the merged scan does not.
	// By the positions namedPositions keeps, as segDeltaCorrection does.
	pos := src.delta.namedPositions(ti, segs)
	for si, sg := range segs {
		for _, i := range pos[si] {
			if !take(sg.rowAt(i), &dc.subSum, &dc.subN, &dc.subApprox) {
				return dc, false
			}
		}
	}
	for _, vals := range live {
		if !take(vals, &dc.addSum, &dc.addN, &dc.addApprox) {
			return dc, false
		}
	}
	return dc, true
}

// segPredsOnIPK reports whether a predicate reads the table's INTEGER PRIMARY
// KEY. A delta row stores that column as NULL -- the rowid carries the value --
// so testing the row (rowMatchesPreds) would compare NULL where the scan
// compares the rowid. Where a table has a delta, the corrections decline such a
// predicate, as the GROUP BY merge does (segHashAggTable): "count(*) WHERE id >
// 0" over rows only in the delta answered 0.
func segPredsOnIPK(preds []segPred, ipk int) bool {
	if ipk < 0 {
		return false
	}
	for _, pr := range preds {
		if pr.Col == ipk {
			return true
		}
	}
	return false
}

// segDeltaCleanFor reports whether the table at rootPage has no delta rows.
func (src *segSource) segDeltaCleanFor(rootPage uint32) bool {
	if src.delta == nil {
		return true
	}
	ti, known := src.tableOf[rootPage]
	return !known || src.delta.emptyFor(ti)
}
