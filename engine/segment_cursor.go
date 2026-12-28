package engine

import (
	"cmp"
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
	"sync/atomic"
)

// A LAZY row source over a table's segments.
//
// The columnar format beats a row format by orders of magnitude where a query
// reads whole COLUMNS -- a filter, a sum, a count. It lost, badly, when it was
// asked for ROWS by materializing a []Value per row (measured, back when the
// alternative was a SQLite b-tree: GROUP BY 18.2ms on the b-tree, 31.1ms from
// segments, where C SQLite is 20.2ms).
//
// That measurement indicted the MATERIALIZATION, not the format. C does not
// build a row either: OP_Column decodes the column the opcode names and
// nothing else (vdbe.c:3185-3217), which is what vdbeCursor's colMask and
// rowRaw exist to reproduce. This source gives segments the same contract --
// the cursor holds (segment, row index) and readColumn fetches ONE column
// through segment.Value, which returns a slice into the mapped buffer without
// copying it.
//
// It is deliberately a separate stream kind beside the row store's cursor
// rather than a mode of it, so the eligibility test below is the only thing
// that decides between them and neither can silently become the other.

// segLazyRows gates the whole path. ON by default; SetSegLazyRowsForTest turns
// it off, because a fast path that cannot be switched off cannot be bisected.
//
// It shipped off, because the measurement it exists to win had gone the other
// way once already. What turned it on, in order:
//
//   - It was FASTER on every shape it takes: 27x to 42x against the b-tree on
//     filtered row scans, 1.6x on an unfiltered one-column scan.
//   - It cannot be slower on the shapes it does not take. segRowSourceWins
//     declines a wide unfiltered projection, which is the measured crossover.
//   - The corpus agrees, through this path, with the cost rule BYPASSED: 67,800
//     statements, wrong=0 panics=0, with the cost rule forced (ForceSegRowSourceForTest). That is the
//     only gate that can observe this flag at all; the -short harness never
//     attaches segments, so it is blind to the change either way.
//
// ForceSegRowSourceForTest additionally skips segRowSourceWins, so EVERY eligible
// scan takes the lazy source whether or not that is the faster choice. That is
// the strongest correctness setting and the one a conformance run wants: with
// the cost rule active, a wide unfiltered projection goes to the row store and
// the lazy path's own code stops being exercised for it -- the coverage narrows
// exactly where the ADD COLUMN width rule lives, which is the one bug on this
// path that produced a wrong VALUE rather than an error.
var segLazyRows = true

// SetSegLazyRowsForTest flips the gate and returns a restore func, so a
// benchmark can measure the same query both ways in one process.
func SetSegLazyRowsForTest(on bool) func() {
	prev := segLazyRows
	segLazyRows = on
	return func() { segLazyRows = prev }
}

// segRowSourceForced skips segRowSourceWins' cost decision.
var segRowSourceForced bool

// ForceSegRowSourceForTest makes every eligible scan take the lazy row source
// regardless of whether it is the faster choice, and returns a restore func.
//
// It exists so a CORRECTNESS test can reach the path on a shape the cost rule
// sends to the b-tree -- the ADD COLUMN width rule, for one, whose whole point
// is a wide projection with no filter. Without it that test would pass by
// testing the b-tree, which is the "gate that does not reach the change" trap.
func ForceSegRowSourceForTest(on bool) func() {
	prev := segRowSourceForced
	segRowSourceForced = on
	return func() { segRowSourceForced = prev }
}

// segRowsServed counts rows handed out by this source, so a test can prove it
// ran rather than quietly declining to the b-tree and passing for that reason.
var segRowsServed atomic.Int64

// idxListsServed counts the index seeks run once that a segment list
// answered (vdbeCursor.idxList), for tests.
var idxListsServed atomic.Int64

// segRowsSelected counts rows the compiled PRE-FILTER chose, so a test can
// tell "the filter ran and skipped rows" from "the filter declined".
var segRowsSelected atomic.Int64

// SegRowsServedForTest reads and clears the counter.
func SegRowsServedForTest() int64 { return segRowsServed.Swap(0) }

// SegRowsSelectedForTest reads and clears the pre-filter counter.
// segSelWindow is the rows a filtered scan judges first in a segment.
const segSelWindow = 1024

func SegRowsSelectedForTest() int64 { return segRowsSelected.Swap(0) }

// segRowSource walks a table's segments in order, yielding one row at a time.
//
// Order is the whole contract: segment order, then row order within a segment,
// which is the order ScanTable produced them in and therefore the order an
// unsorted result, a LIMIT and an outer join loop all already depend on.
type segRowSource struct {
	segs []*segment
	si   int // segment index
	ri   int // row index within segs[si]

	// filter is the compiled pre-filter, when the scan loop's WHERE lowered
	// (segment_row_filter.go). sel holds the candidate rows of the CURRENT
	// segment, nil when the filter declined it and every row is a candidate.
	filter *segRowFilter
	params []Value
	ipkCol int
	sel    []int64
	selPos int
	segOn  bool // the current segment's span and selPrep are decided
	// end is where the current segment's rows stop: its row count, or where a
	// rowid range (ranged, rowidLo..rowidHi inclusive) stops in it.
	end              int
	ranged           bool
	rowidLo, rowidHi int64
	// selPrep is the predicate made ready for the current segment, nil when it
	// declined and every row is a candidate. sel holds the candidates of the
	// window ending at selHi; selWin is the next window's size, and selScan
	// marks a window the predicate declined, whose rows ri walks instead.
	selPrep *segSelection
	selHi   int
	selWin  int
	selScan bool

	// point is a rowid point lookup (segPointSeek): the one row pointSeg/
	// pointRow, yielded once.
	point     bool
	pointDone bool
	pointSeg  *segment
	pointRow  int

	// list is an index seek's rows (segListSeek): listSegs[k], listRows[k]
	// for each k in turn, kept across seeks so a join's reseek reuses them.
	list     bool
	listPos  int
	listSegs []*segment
	listRows []int
	// listOne is the one segment every row of the list is in, or nil: then
	// native code walks the list in place (vmJIT.segMode).
	listOne *segment
	// listMore lists the rest of the rows, as pull reaches the end of those
	// listed (segKeyOrderList); nil once there are none.
	listMore *segKeyMerge
	// listKeys and listPerm are sortListBy's, and listHits segListSeekIndex's,
	// kept across seeks as the list is.
	listKeys []int64
	listPerm []int
	listHits []int32
	// cover is a scan of a segKeyCover's segments (segKeyOrderList), not the
	// table's; rev walks each of segs from its last row to its first
	// (revSel).
	cover, rev bool
	// spans, on a cover, is the rows [from, to) of each of segs a range on
	// its leading key column leaves (segKeyOrderList).
	spans [][2]int

	// ahead is the rows a scan has pulled past the cursor's (lookahead), which
	// next serves, from aheadPos, before pulling more; drained is set once a
	// pull found none left.
	ahead    []segAheadRow
	aheadPos int
	drained  bool

	// cols is the per-column work segColumn would otherwise redo on every row.
	// All four facts are properties of the TABLE, not of the row, and deriving
	// them per read meant two loads out of a columnInfo slice per column per
	// row -- measured as more time in segColumn's own body than in the
	// segment.Value it wraps.
	cols []segColPlan

	// bill, when set, counts as read the rows a filter passed over on the
	// way to the next row it selected, as a walk would have stepped onto
	// them: the rows it selects are counted as the cursor lands on them.
	// billPos is the segment row up to which they are counted.
	bill    *int64
	billPos int
	// billLeft is the cursor's own cap on the rows it counts (vdbeCursor's).
	billLeft *int64
}

// segColPlan is one column's precomputed read rule.
type segColPlan struct {
	isIPK  bool  // substitute the rowid when the stored slot is NULL
	isReal bool  // affReal: re-read a stored integer as a float
	hasDef bool  // the column has a usable ALTER TABLE ADD COLUMN default
	def    Value // that default, already through the column's affinity
}

// newSegRowSource opens the segments backing rootPage, or reports nil when
// this table has none, when the gate is off, or when any segment's shape does
// not match the table the cursor is reading.
//
// The shape check is conservative on purpose. A segment narrower than the
// column list would need padStoredRow's ADD COLUMN default handling, and a
// generated column is computed FROM the other columns and so cannot be served
// one column at a time. Both decline to the b-tree rather than grow a second
// copy of rules that live in query.go.
func (p *ReadOnlyPager) newSegRowSource(cur *vdbeCursor) *segRowSource {
	if !segLazyRows || p == nil || p.segs == nil || cur == nil || cur.tbl == nil {
		return nil
	}
	// A LIVE ROW STORE WINS OUTRIGHT: its rows are already in memory, so reading
	// them back out of column blocks cannot be cheaper than looking them up, and
	// segRowSourceWins' cost rule does not know that -- it was calibrated when the
	// alternative was a b-tree over SQLite pages, which had to decode a record per
	// row. Measured when the committed blocks first became visible to a held
	// session: "ORDER BY v DESC LIMIT 20" went from 502 allocations per query to
	// 114,626 and from 9.34ms to 41.97ms, a 4.5x LOSS, because this source started
	// serving a scan whose rows the session was already holding.
	if cur.tbl.withoutRowid || cur.hasGeneratedCols() {
		return nil
	}
	if p.segs.isLive(cur.tbl.root) {
		// A write session's store over segments that the session has not
		// written to holds no rows of its own: its rows ARE its base's
		// segments, read on demand, and the alternative to this source builds
		// and normalizes a copy of every one. segRowSourceWins' cost rule was
		// measured against decoding one record per row, which this is not, so
		// it does not apply here.
		segs, ok := p.segs.liveBaseSegments(cur.tbl.root)
		if !ok {
			return nil
		}
		for _, s := range segs {
			if s == nil || len(s.cols) != len(cur.tbl.cols) {
				return nil
			}
		}
		return &segRowSource{segs: segs, cols: segColPlansFor(cur.tbl)}
	}
	if !segRowSourceWins(cur) {
		return nil
	}
	// A row-major delta beside the segments makes a per-COLUMN read wrong: this
	// source reads each column's block directly and so cannot see the log, which
	// is exactly why the aggregate fast paths decline too (segCleanFor). Declining
	// here falls back to the materialized scan, which MERGES.
	//
	// Missing this was the whole of the columnar-mode failure: with
	// with the cost rule forced this source serves every scan, so the merged read
	// returned the segments' 8 rows and silently dropped the delta's 9th. The
	// six aggregate paths were gated and this one was not.
	if !p.segCleanFor(cur.tbl.root) {
		return nil
	}
	segs, ok := p.segs.byRoot[cur.tbl.root]
	if !ok || len(segs) == 0 {
		return nil
	}
	for _, s := range segs {
		if s == nil || len(s.cols) != len(cur.tbl.cols) {
			return nil
		}
	}
	return &segRowSource{segs: segs, cols: segColPlansFor(cur.tbl)}
}

// segColPlansFor is tbl's per-column read rules, built once per table and
// cached on it: a point lookup inside a correlated subquery opens a source
// once per outer row.
func segColPlansFor(tbl *resolvedTable) []segColPlan {
	if p := tbl.segPlans.Load(); p != nil {
		return *p
	}
	plans := make([]segColPlan, len(tbl.cols))
	for i, c := range tbl.cols {
		plans[i] = segColPlan{
			isIPK:  i == tbl.ipkIndex,
			isReal: c.Aff == affReal,
			hasDef: c.HasDefault && c.DefaultKnown,
		}
		if plans[i].hasDef {
			// sqlite3ColumnDefault reads the default through the column's
			// affinity (update.c:70-74). Done once here rather than per read.
			plans[i].def = applyAffinityToValue(c.DefaultValue, c.Aff)
		}
	}
	tbl.segPlans.Store(&plans)
	return plans
}

// segPointSeek positions a lazy source on the one row with rowid rid, for a
// rowid point lookup, instead of building, normalizing and wrapping that row
// as a one-row table. served is false when the segments are not the whole
// answer for this table -- a row this session wrote, rows pending in the log,
// a generated column, a segment of the wrong width -- and the caller then does
// what it always did. A nil src with served true is a miss: no such row. The
// source is built in into, which the cursor owns, so a seek allocates nothing.
//
// The eligibility is newSegRowSource's, without its cost rule: there is no
// scan here to weigh, only one row whose columns are read as they are asked
// for, through the same segColumn every lazy read uses.
func (p *ReadOnlyPager) segPointSeek(cur *vdbeCursor, rid int64, into *segRowSource) (src *segRowSource, served bool) {
	if !p.segSeekable(cur) {
		return nil, false
	}
	s, i, served := p.segRowOf(cur, rid)
	if !served || s == nil {
		return nil, served
	}
	*into = segRowSource{point: true, pointSeg: s, pointRow: i, cols: segColPlansFor(cur.tbl)}
	return into, true
}

// segListSeek is segPointSeek for a secondary-index seek's rowids: the source
// yields those rows, in that order, their columns read as they are asked for,
// rather than each row fetched, normalized and kept. A join seeking once per
// outer row built every matching row in full when the program read one or two
// of its columns. served is false, and nothing is positioned, when any rowid is
// not the segments' to answer; a rowid with no row is skipped, as the fetch it
// replaces dropped it.
func (p *ReadOnlyPager) segListSeek(cur *vdbeCursor, rids []int64, into *segRowSource) (src *segRowSource, served bool) {
	if !p.segListable(cur) {
		return nil, false
	}
	segs, rows := into.listSegs[:0], into.listRows[:0]
	for _, rid := range rids {
		s, i, served := p.segRowOf(cur, rid)
		if !served {
			return nil, false
		}
		if s != nil {
			segs, rows = append(segs, s), append(rows, i)
		}
	}
	*into = segRowSource{list: true, listSegs: segs, listRows: rows, listOne: oneSegment(segs), listKeys: into.listKeys, listPerm: into.listPerm,
		listHits: into.listHits, cols: segColPlansFor(cur.tbl)}
	return into, true
}

// oneSegment is the segment every entry of segs is, or nil.
func oneSegment(segs []*segment) *segment {
	if len(segs) == 0 {
		return nil
	}
	for _, s := range segs[1:] {
		if s != segs[0] {
			return nil
		}
	}
	return segs[0]
}

// segListSeekIndex is segListSeek of cur's index seek straight from the
// segments' indexes, an equality's or a numeric range's (segRangeRows), where
// they are the whole answer: one key, a
// table with nothing in the log, and nothing in the session's store over it
// (liveBaseSegments), every segment as wide as the table. Their hits are already segment rows, in rowid order, so no
// rowid is made and searched for again. served is false, and nothing is
// positioned, where the seek is any other, or matches so much of the table
// that SeekIndexRowidsByKeys would leave it to the scan.
func (p *ReadOnlyPager) segListSeekIndex(cur *vdbeCursor, into *segRowSource) (src *segRowSource, served bool) {
	if !p.segListable(cur) || len(cur.idxSeekMore) > 0 || cur.idxSeekSet != nil || cur.idxSeekCol < 0 || cur.idxSeekCol >= len(cur.tbl.cols) {
		return nil, false
	}
	rng := cur.idxSeekRange
	if rng != nil && !rng.numeric() {
		return nil, false
	}
	probe, root := cur.idxSeekProbe, cur.tbl.root
	fold, ok := seekFoldColl(cur.idxSeekColl)
	if rng == nil && probe.Typ == Text && (!ok || fold != "" && isUTF16(p.encoding())) {
		return nil, false
	}
	table := p.segs.byRoot[root]
	if p.segs.isLive(root) {
		var ok bool
		if table, ok = p.segs.liveBaseSegments(root); !ok {
			return nil, false
		}
	} else if !p.segs.cleanFor(root) {
		return nil, false
	}
	segs, rows, hits := into.listSegs[:0], into.listRows[:0], into.listHits
	key := cur.idxSeekOrder
	indexOrder := rng != nil && key != nil && len(key.cols) > 0 && key.cols[0] == cur.idxSeekCol && (len(key.desc) == 0 || !key.desc[0])
	var runs []int
	total := 0
	for k, sg := range table {
		if sg == nil || len(sg.cols) != len(cur.tbl.cols) {
			return nil, false
		}
		var have bool
		if rng != nil {
			// A range's hits come in the index's order, kept where the order
			// asked for leads on its column, else put in rowid order. Ties
			// keep the list's order, which is rowid order only while each
			// segment's rowids follow the last one's.
			if k > 0 && sg.nRows > 0 && table[k-1].nRows > 0 && sg.Rowid(0) <= table[k-1].Rowid(table[k-1].nRows-1) {
				return nil, false
			}
			var idx int
			if hits, idx, have = sg.segRangeRows(cur.idxSeekCol, *rng, hits[:0]); !have {
				return nil, false
			}
			if !indexOrder {
				slices.Sort(hits)
			} else {
				slices.SortStableFunc(hits[idx:], func(a, b int32) int {
					return compareValues(sg.Value(cur.idxSeekCol, int(a)), sg.Value(cur.idxSeekCol, int(b)))
				})
				if len(hits) > 0 {
					runs = append(runs, len(rows))
				}
			}
		} else if hits, have = sg.seekRows(cur.idxSeekCol, probe, fold, cur.idxSeekStrict, hits[:0]); !have {
			return nil, false
		}
		for _, i := range hits {
			segs, rows = append(segs, sg), append(rows, int(i))
		}
		total += sg.nRows
	}
	if total == 0 || total >= seekMinRows && 2*len(rows) >= total {
		return nil, false
	}
	*into = segRowSource{list: true, listSegs: segs, listRows: rows, listOne: oneSegment(segs), listKeys: into.listKeys, listPerm: into.listPerm,
		listHits: hits, cols: segColPlansFor(cur.tbl)}
	if len(runs) > 1 {
		into.mergeListRuns(runs, cur.idxSeekCol)
	}
	return into, true
}

// mergeListRuns puts the list's runs, each starting at its offset in runs and
// in col's order, in one order, ties in the runs' order.
func (src *segRowSource) mergeListRuns(runs []int, col int) {
	n := len(src.listRows)
	at := slices.Clone(runs)
	end := append(slices.Clone(runs[1:]), n)
	heads := make([]Value, len(runs))
	head := func(r int) {
		if at[r] < end[r] {
			heads[r] = src.listSegs[at[r]].Value(col, src.listRows[at[r]])
		}
	}
	for r := range runs {
		head(r)
	}
	perm := src.listPerm[:0]
	for range n {
		best := -1
		for r := range runs {
			if at[r] < end[r] && (best < 0 || compareValues(heads[r], heads[best]) < 0) {
				best = r
			}
		}
		perm = append(perm, at[best])
		at[best]++
		head(best)
	}
	src.listPerm = perm
	src.permuteList(perm)
}

// sortListBy puts a list seek's rows in key's order, reporting false, having
// moved nothing, when a key column is an expression (the seek then builds its
// rows and sorts them, autoIndexOrderCursor), the key is a multi-OR order, or
// it has more than 64 columns. Ties keep their rowid order, as the index's own
// does. A list already in order -- an equality seek whose key is its own
// column, ties in rowid order -- is left as it is.
//
// A key column pinned is one the seek holds to a single number: every row the
// re-checked WHERE keeps ties on it, so it is not read.
func (src *segRowSource) sortListBy(key *autoIndexKey, pinned func(c int) bool, enc TextEncoding) bool {
	for src.listMore != nil {
		src.listMore.fill(src)
	}
	n := len(src.listRows)
	if key == nil || n < 2 {
		return true
	}
	// An expression's value is not in the row; a multi-OR order is no one key.
	if len(key.cols) > 64 || key.multiOr != nil || slices.Contains(key.cols, xnExpr) {
		return false
	}
	// Bit k of skip is key column k pinned; bit j of desc is the j-th column
	// read descending.
	var skip, desc uint64
	nk := 0
	for k, c := range key.cols {
		if c >= 0 && pinned(c) {
			skip |= 1 << k
			continue
		}
		if k < len(key.desc) && key.desc[k] {
			desc |= 1 << nk
		}
		nk++
	}
	switch {
	case nk == 0:
		return true
	case nk == 1 && desc == 0 && key.cols[bits.TrailingZeros64(^skip)] < 0 && src.listRowidsAscend():
		return true
	}
	less := func(ka, kb []int64) int {
		for k := range ka {
			if ka[k] != kb[k] {
				c := cmp.Compare(ka[k], kb[k])
				if desc&(1<<k) != 0 {
					return -c
				}
				return c
			}
		}
		return 0
	}
	flat := src.listKeys[:0]
	defer func() { src.listKeys = flat }()
	for i, s := range src.listSegs {
		row := src.listRows[i]
		rid := s.Rowid(row)
		width := min(s.Width(row), len(src.cols))
		for k, c := range key.cols {
			if skip&(1<<k) != 0 {
				continue
			}
			if c < 0 {
				flat = append(flat, int64(rid))
				continue
			}
			v := segColumnValue(src.cols, s, row, width, rid, c)
			if v.Typ != Int {
				return src.sortListByValues(key, skip, enc)
			}
			flat = append(flat, v.I)
		}
	}
	inOrder := true
	for i := nk; i < len(flat) && inOrder; i += nk {
		inOrder = less(flat[i-nk:i], flat[i:i+nk]) <= 0
	}
	if inOrder {
		return true
	}
	perm := src.listPerm[:0]
	for i := range n {
		perm = append(perm, i)
	}
	src.listPerm = perm
	slices.SortFunc(perm, func(a, b int) int {
		if c := less(flat[a*nk:a*nk+nk], flat[b*nk:b*nk+nk]); c != 0 {
			return c
		}
		return a - b
	})
	src.permuteList(perm)
	return true
}

// sortListByValues is sortListBy over a key some row holds a value other than
// an INTEGER for, compared as autoIndexSortValues compares the built rows. The
// columns in skip are pinned.
func (src *segRowSource) sortListByValues(key *autoIndexKey, skip uint64, enc TextEncoding) bool {
	n := len(src.listRows)
	if len(key.colls) < len(key.cols) {
		return false
	}
	var ks []int
	for k := range key.cols {
		if skip&(1<<k) == 0 {
			ks = append(ks, k)
		}
	}
	nk := len(ks)
	vals := make([]Value, 0, n*nk)
	for i, s := range src.listSegs {
		row := src.listRows[i]
		rid := s.Rowid(row)
		width := min(s.Width(row), len(src.cols))
		for _, k := range ks {
			if c := key.cols[k]; c >= 0 {
				vals = append(vals, segColumnValue(src.cols, s, row, width, rid, c))
			} else {
				vals = append(vals, Value{Typ: Int, I: int64(rid)})
			}
		}
	}
	order := func(a, b int) int {
		for j, k := range ks {
			if c := compareValuesCollatedEnc(vals[a*nk+j], vals[b*nk+j], key.colls[k], enc); c != 0 {
				if k < len(key.desc) && key.desc[k] {
					return -c
				}
				return c
			}
		}
		return a - b
	}
	inOrder := true
	for i := 1; i < n && inOrder; i++ {
		inOrder = order(i-1, i) < 0
	}
	if inOrder {
		return true
	}
	perm := src.listPerm[:0]
	for i := range n {
		perm = append(perm, i)
	}
	src.listPerm = perm
	binary := !isUTF16(enc)
	for _, k := range ks {
		binary = binary && binaryCollation(key.colls[k])
	}
	if !binary || !sortBySortKeys(perm, nk, func(i, j int) Value { return vals[i*nk+j] },
		func(j int) bool { return ks[j] < len(key.desc) && key.desc[ks[j]] }, nil) {
		slices.SortFunc(perm, order)
	}
	src.permuteList(perm)
	return true
}

// permuteList puts the list's rows in perm's order.
func (src *segRowSource) permuteList(perm []int) {
	n := len(perm)
	segs, rows := make([]*segment, n), make([]int, n)
	for i, p := range perm {
		segs[i], rows[i] = src.listSegs[p], src.listRows[p]
	}
	copy(src.listSegs, segs)
	copy(src.listRows, rows)
}

// listRowidsAscend reports whether a list seek's rows are in rowid order.
func (src *segRowSource) listRowidsAscend() bool {
	for i := 1; i < len(src.listRows); i++ {
		if int64(src.listSegs[i-1].Rowid(src.listRows[i-1])) >= int64(src.listSegs[i].Rowid(src.listRows[i])) {
			return false
		}
	}
	return true
}

// segSeekable is whether a seek on cur's table may be served by a lazy source
// at all: newSegRowSource's shape rules, without its cost rule.
func (p *ReadOnlyPager) segSeekable(cur *vdbeCursor) bool {
	return segLazyRows && p != nil && p.segs != nil && cur != nil && cur.tbl != nil &&
		!cur.tbl.withoutRowid && !cur.hasGeneratedCols()
}

// segListable is segSeekable for an index seek's list, which a WITHOUT ROWID
// table's rows, sorted by its PRIMARY KEY (sortSeekList), may be too.
func (p *ReadOnlyPager) segListable(cur *vdbeCursor) bool {
	return segLazyRows && p != nil && p.segs != nil && cur != nil && cur.tbl != nil && !cur.hasGeneratedCols()
}

// segRowOf is the segment and row index holding rowid rid, for a seek. served
// is false when the segments are not the whole answer for that row; a nil
// segment with served true is a miss.
func (p *ReadOnlyPager) segRowOf(cur *vdbeCursor, rid int64) (seg *segment, row int, served bool) {
	var segs []*segment
	if p.segs.isLive(cur.tbl.root) {
		// A write session's row store, which a held connection reads through.
		// rowStore.segGet's precedence, step for step: this session's own copy
		// wins (declined: it is already in memory), a dropped row is a miss,
		// and otherwise the row is the committed one -- the segments behind
		// the store's base pager, when nothing for this table is pending in
		// that pager's log.
		rows, have, err := p.segs.liveRows(cur.tbl.root)
		if err != nil || !have || rows == nil || rows.seg == nil {
			return nil, 0, false
		}
		if _, over := rows.m[uint64(rid)]; over {
			return nil, 0, false
		}
		if rows.baseGone || rows.gone[uint64(rid)] {
			return nil, 0, true
		}
		base := rows.seg
		// A point read needs only ITS row untouched by the delta, not the whole
		// table: a whole-table check here sorted the delta once per lookup.
		if base.rp == nil || base.rp.segs == nil || base.rp.segs.isLive(base.root) || base.rp.segs.deltaTouches(base.root, rid) {
			return nil, 0, false
		}
		segs = base.rp.segs.byRoot[base.root]
	} else {
		// Declined (to seekRowid, which has the delta's maps in front) only when
		// the delta holds this rowid.
		if p.segs.deltaTouches(cur.tbl.root, rid) {
			return nil, 0, false
		}
		segs = p.segs.byRoot[cur.tbl.root]
	}
	if len(segs) == 0 {
		return nil, 0, false
	}
	for _, s := range segs {
		if s == nil {
			return nil, 0, false
		}
		i, hit := s.findRowid(rid)
		if !hit {
			continue
		}
		if len(s.cols) != len(cur.tbl.cols) {
			return nil, 0, false
		}
		return s, i, true
	}
	return nil, 0, true
}

// segRowSourceWins decides whether a per-column read beats one whole-row read
// for THIS scan, which is not always: there is a measured crossover.
//
// Reading one column at a time wins because it skips the columns nothing asked
// for, and because a compiled pre-filter can skip whole ROWS. A scan with
// neither -- every column wanted, nothing filtered -- has nothing to skip, and
// then N per-column reads lose to the single record decode they replaced.
//
// Measured, 200k rows, 30 iterations, when the whole-row read was a SQLite
// b-tree record decode (not re-measured against the row store since):
//
//	SELECT id FROM t                    24.8ms -> 15.4ms   1.61x faster
//	SELECT * FROM t WHERE v > ?         38.6ms -> 31.6ms   1.22x faster
//	SELECT id, k, v, r, s, n FROM t     52.9ms -> 55.8ms   1.05x SLOWER
//	SELECT * FROM t                     50.7ms -> 58.6ms   1.16x SLOWER
//
// So: take the lazy source when a pre-filter will skip rows, or when the scan
// wants at most half the table's columns. The two losing shapes above are
// exactly the ones that fail both tests.
func segRowSourceWins(cur *vdbeCursor) bool {
	if segRowSourceForced || cur.segOneRow {
		return true
	}
	if cur.segFilter != nil {
		return true // rows to skip, which is worth more than any per-column cost
	}
	n := len(cur.tbl.cols)
	if n == 0 || cur.colMask == allColumns {
		return false
	}
	wanted := 0
	for i := 0; i < n; i++ {
		if cur.colMask.has(i) {
			wanted++
		}
	}
	return wanted*2 <= n
}

// segAheadRow is one row a scan pulled ahead.
type segAheadRow struct {
	s     *segment
	row   int
	rowid uint64
}

// next advances to the next row, or reports false at the end of the last
// segment.
func (src *segRowSource) next() (s *segment, row int, rowid uint64, ok bool) {
	if src.aheadPos < len(src.ahead) {
		r := src.ahead[src.aheadPos]
		src.aheadPos++
		segRowsServed.Add(1)
		return r.s, r.row, r.rowid, true
	}
	return src.pull()
}

// lookahead pulls rows until k wait past the current one, or none are left,
// and returns those waiting, in the order next will serve them.
func (src *segRowSource) lookahead(k int) []segAheadRow {
	if src.aheadPos > 0 {
		n := copy(src.ahead, src.ahead[src.aheadPos:])
		src.ahead, src.aheadPos = src.ahead[:n], 0
	}
	for len(src.ahead) < k && !src.drained {
		s, row, rowid, ok := src.pull()
		if !ok {
			src.drained = true
			break
		}
		segRowsServed.Add(-1) // served when taken, as rows pulled ahead may never be
		src.ahead = append(src.ahead, segAheadRow{s, row, rowid})
	}
	return src.ahead
}

// skip passes over the next n rows as n calls of next would, without
// reading them (OpSegSkip), and reports how many there were: fewer only at
// the end. A source it cannot step without reading -- a filter, a point
// lookup, rows pulled ahead -- passes over none.
func (src *segRowSource) skip(n int64) int64 {
	if n <= 0 || src.filter != nil || src.point || src.aheadPos < len(src.ahead) {
		return 0
	}
	var done int64
	if src.list {
		done = min(n, int64(len(src.listRows)-src.listPos))
		src.listPos += int(done)
		if done < n && src.listMore != nil {
			done += int64(src.listMore.skip(int(min(n-done, math.MaxInt32))))
			if src.listMore.left == 0 {
				src.listMore = nil
			}
		}
		return done
	}
	for done < n && src.si < len(src.segs) {
		s := src.segs[src.si]
		if !src.segOn {
			src.segOn = true
			src.ri, src.end = 0, s.nRows
			if src.ranged {
				src.ri, src.end = s.rowidSpan(src.rowidLo, src.rowidHi)
			}
			if src.spans != nil {
				src.ri, src.end = src.spans[src.si][0], src.spans[src.si][1]
			}
			if src.rev {
				src.revSel(s)
			}
		}
		if src.rev {
			t := min(n-done, int64(len(src.sel)-src.selPos))
			src.selPos += int(t)
			done += t
			if src.selPos >= len(src.sel) {
				src.si++
				src.segOn, src.selPrep, src.selPos = false, nil, 0
			}
			continue
		}
		t := min(n-done, int64(src.end-src.ri))
		src.ri += int(t)
		done += t
		if src.ri >= src.end {
			src.si++
			src.segOn = false
		}
	}
	return done
}

// segDescRows is a segment's rows last to first: its last n are the rows of
// one of n. segRevSel stands for the predicate of the selection a reversed
// scan walks, which selects every row and is never run.
var (
	segDescRows = func() []int64 {
		r := make([]int64, segmentRows)
		for i := range r {
			r[i] = int64(segmentRows - 1 - i)
		}
		return r
	}()
	segRevSel = new(segSelection)
)

// revSel readies a reversed scan's walk of s: every row, last to first, as
// one window of a selection, which native code walks in place as it does a
// pre-filter's.
func (src *segRowSource) revSel(s *segment) {
	sel := segDescRows[segmentRows-s.nRows:]
	if src.spans != nil {
		sel = segDescRows[segmentRows-src.end : segmentRows-src.ri]
	}
	src.selPrep, src.sel, src.selPos = segRevSel, sel, 0
	src.selHi, src.selScan, src.billPos = src.end, false, src.end
}

// pull is next past the rows pulled ahead.
func (src *segRowSource) pull() (s *segment, row int, rowid uint64, ok bool) {
	if src.point {
		if src.pointDone {
			return nil, 0, 0, false
		}
		src.pointDone = true
		segRowsServed.Add(1)
		return src.pointSeg, src.pointRow, src.pointSeg.Rowid(src.pointRow), true
	}
	if src.list {
		if src.listPos >= len(src.listRows) {
			if src.listMore == nil {
				return nil, 0, 0, false
			}
			src.listMore.fill(src)
			if src.listPos >= len(src.listRows) {
				return nil, 0, 0, false // it failed: the cursor holds why
			}
		}
		k := src.listPos
		src.listPos++
		segRowsServed.Add(1)
		return src.listSegs[k], src.listRows[k], src.listSegs[k].Rowid(src.listRows[k]), true
	}
	for src.si < len(src.segs) {
		s = src.segs[src.si]
		if !src.segOn {
			// First visit to this segment: the rows a rowid range leaves of
			// it, and the compiled predicate made ready for it. A decline
			// leaves selPrep nil, which scans the span whole.
			src.segOn = true
			src.ri, src.end = 0, s.nRows
			if src.ranged {
				src.ri, src.end = s.rowidSpan(src.rowidLo, src.rowidHi)
			}
			if src.spans != nil {
				src.ri, src.end = src.spans[src.si][0], src.spans[src.si][1]
			}
			if src.rev {
				src.revSel(s)
			}
			if src.filter != nil {
				src.selPrep, _ = segSelectPrep(s, src.filter, src.ipkCol, src.params)
				src.sel, src.selPos = src.sel[:0], 0
				src.selHi, src.selWin, src.selScan = src.ri, segSelWindow, false
				src.billPos = src.ri
			}
		}
		if src.selPrep != nil {
			for {
				if src.selPos < len(src.sel) {
					row = int(src.sel[src.selPos])
					src.selPos++
					if src.bill != nil && !src.rev {
						src.billRows(int64(row - src.billPos))
						src.billPos = row + 1
					}
					segRowsServed.Add(1)
					segRowsSelected.Add(1)
					return s, row, s.Rowid(row), true
				}
				if src.selScan && src.ri < src.selHi {
					row = src.ri
					src.ri++
					src.billPos = src.ri
					segRowsServed.Add(1)
					return s, row, s.Rowid(row), true
				}
				if src.bill != nil {
					src.billRows(int64(src.selHi - src.billPos))
					src.billPos = src.selHi
				}
				if src.selHi >= src.end {
					break
				}
				// The next window, twice the last: a scan that stops early
				// judges little more than it reads, and one that runs to the
				// end makes few kernel calls.
				lo := src.selHi
				src.selHi = min(lo+src.selWin, src.end)
				src.selWin *= 2
				sel, ok := src.selPrep.run(lo, src.selHi, src.sel[:0])
				src.selPos = 0
				if ok {
					src.sel, src.selScan = sel, false
				} else {
					// A declined window is scanned whole.
					src.sel, src.selScan, src.ri = src.sel[:0], true, lo
				}
			}
		} else if src.ri < src.end {
			row = src.ri
			src.ri++
			segRowsServed.Add(1)
			return s, row, s.Rowid(row), true
		}
		src.si++
		src.segOn = false
		src.selPrep = nil
		src.selPos = 0
	}
	return nil, 0, 0, false
}

// segColumn is readColumn's segment arm: column c of the cursor's current row,
// with the two fix-ups normalizeRowInto (query.go) applies to every
// scanned row, done one column at a time rather than over a whole slice.
//
// Both are per-column by construction, which is why this path is possible at
// all: the INTEGER PRIMARY KEY alias substitutes the rowid into its own column
// when the stored slot is NULL, and a REAL-affinity column re-reads a stored
// integer as a float. The third fix-up -- generated columns -- is not
// per-column, and newSegRowSource refuses a table that has any.
func (cur *vdbeCursor) segColumn(c int) Value {
	return segColumnValue(cur.segSrcCols, cur.segCur, cur.segRow, cur.segWidth, cur.rowid, c)
}

// segColumnValue is column c of row `row` in segment s, read exactly as a
// segment cursor reads it: width is the row's stored width capped at the
// plans (s.Width(row)), rowid its rowid. The cursor and the service blocks of
// a compiled kernel (segment_service.go) both read through it.
func segColumnValue(plans []segColPlan, s *segment, row, width int, rowid uint64, c int) Value {
	if c < 0 || c >= len(plans) {
		return Value{Typ: Null}
	}
	plan := &plans[c]
	var v Value
	if c < width {
		v = s.Value(c, row)
	} else {
		// PAST THE ROW'S STORED WIDTH: this row was written before an ALTER
		// TABLE ADD COLUMN, so the column does not exist in it and reads its
		// DEFAULT rather than NULL. padStoredRow (query.go) is the whole
		// rule, one column at a time, and sqlite3ColumnDefault reads the
		// default through the column's affinity (update.c:70-74).
		//
		// A segment PRESERVES the original width (s.Width) precisely so this
		// stays distinguishable; reading every column out of the block instead
		// would answer NULL for a column whose default is 5, which is a wrong
		// value rather than a missing row. It cost three rows and a wrong
		// answer in TestSelfRowExprCheckOnAddColumnBackfill before this arm
		// existed.
		if plan.hasDef {
			v = plan.def
		}
	}
	if plan.isIPK && v.Typ == Null {
		return Value{Typ: Int, I: int64(rowid)}
	}
	if plan.isReal && v.Typ == Int {
		return Value{Typ: Float, F: float64(v.I)}
	}
	return v
}

// segColumnRun is segColumnValue for column c of len(rowids) consecutive rows
// of s from row i0, written to dst[0], dst[stride], and so on.
func segColumnRun(plans []segColPlan, s *segment, c, i0 int, rowids []uint64, dst []Value, stride int) {
	if !s.fullWidth || c < 0 || c >= len(s.cols) || c >= len(plans) {
		for k, rid := range rowids {
			dst[k*stride] = segColumnValue(plans, s, i0+k, min(s.Width(i0+k), len(plans)), rid, c)
		}
		return
	}
	plan, col := &plans[c], s.cols[c]
	var nulls []byte
	if col.nullOff != 0 {
		nulls = s.buf[col.nullOff:]
	}
	var exc []uint64
	if s.excRows != nil {
		exc = s.excRows[c]
	}
	fixed := !col.bounds && (col.phys == PhysInt64 || col.phys == PhysFloat64 || col.phys == PhysNumeric)
	var block []byte
	if fixed {
		block = s.buf[col.blockOff:]
	}
	for k, rid := range rowids {
		i := i0 + k
		var v Value
		switch {
		case nulls != nil && nulls[i/8]&(1<<uint(i%8)) != 0:
		case exc != nil && exc[i/64]&(1<<uint(i%64)) != 0:
			v = *s.excValue(c, i)
		case fixed:
			raw := binary.LittleEndian.Uint64(block[i*segCellWidth:])
			switch col.phys {
			case PhysInt64:
				v = Value{Typ: Int, I: int64(raw)}
			case PhysFloat64:
				v = Value{Typ: Float, F: bitsFloat(raw)}
			default:
				v = numericValue(raw)
			}
		default:
			v = s.Value(c, i)
		}
		if plan.isIPK && v.Typ == Null {
			v = Value{Typ: Int, I: int64(rid)}
		} else if plan.isReal && v.Typ == Int {
			v = Value{Typ: Float, F: float64(v.I)}
		}
		dst[k*stride] = v
	}
}

// segFullRow builds the whole row, for the readers that consume one at once
// (gatherCursorRow and friends). It is the path this design exists to AVOID,
// so it allocates once per cursor and refills rather than per row.
func (cur *vdbeCursor) segFullRow() []Value {
	if cap(cur.rowVals) < len(cur.tbl.cols) || len(cur.nullVals) > 0 && &cur.rowVals[:1][0] == &cur.nullVals[0] {
		cur.rowVals = make([]Value, len(cur.tbl.cols))
	}
	cur.rowVals = cur.rowVals[:len(cur.tbl.cols)]
	for c := range cur.rowVals {
		cur.rowVals[c] = cur.segColumn(c)
	}
	return cur.rowVals
}

// liveBaseSegments is the segments behind a write session's row store for
// rootPage when they are the whole of it: the store holds no row of its own
// and has dropped none, and its base pager has nothing for the table pending in
// its log. ok is false otherwise.
func (src *segSource) liveBaseSegments(rootPage uint32) (segs []*segment, ok bool) {
	rows, have, err := src.liveRows(rootPage)
	if err != nil || !have || rows == nil || rows.seg == nil {
		return nil, false
	}
	if len(rows.m) != 0 || len(rows.gone) != 0 || rows.baseGone {
		return nil, false
	}
	base := rows.seg
	if base.rp == nil || base.rp.segs == nil || base.rp.segs.isLive(base.root) || !base.rp.segCleanFor(base.root) {
		return nil, false
	}
	segs = base.rp.segs.byRoot[base.root]
	return segs, len(segs) > 0
}

// billRows counts n rows a filter passed over as read, within the cursor's cap.
func (src *segRowSource) billRows(n int64) {
	if src.billLeft != nil {
		n = min(n, *src.billLeft)
		*src.billLeft -= n
	}
	*src.bill += n
}
