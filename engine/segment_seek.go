package engine

import (
	"cmp"
	"math"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"unicode"
)

// A point lookup on our format: seekRowid finds a row by rowid through segments,
// delta, and live row store. Rows are checked in precedence order: live rows
// first, then delta live/dead, then segments. Segments store rowids in a sorted
// array and the delta's maps answer in O(1).
func (src *segSource) seekRowid(rootPage uint32, rid int64) (vals []Value, found, served bool) {
	return src.seekRowidCols(rootPage, rid, allColumns)
}

// seekRowidCols is seekRowid decoding only the columns in cols from a
// segment; the rest read valueUnread.
func (src *segSource) seekRowidCols(rootPage uint32, rid int64, cols columnMask) (vals []Value, found, served bool) {
	// A write session's own rows: O(1), and already authoritative. A table that
	// could not be loaded declines, and the scan the caller falls back to reports
	// the load error (ScanTable's errFn).
	if rows, have, err := src.liveRows(rootPage); err != nil {
		return nil, false, false
	} else if have {
		v, ok := rows.getCols(uint64(rid), cols)
		return v, ok, true
	}
	segs, ok := src.byRoot[rootPage]
	if !ok {
		return nil, false, false
	}
	if src.delta != nil {
		if ti, known := src.tableOf[rootPage]; known && !src.delta.emptyFor(ti) {
			// PUT beats the segment's copy; a KILL removes it. Checked in that
			// order because the replay already resolved a rowid that was both
			// (segment_delta.go): it lands in exactly one of the two maps.
			if v, live := src.delta.live[ti].getCols(rid, cols); live {
				return v, true, true
			}
			if src.delta.dead[ti][rid] {
				return nil, false, true
			}
		}
	}
	for _, sg := range segs {
		i, hit := sg.findRowid(rid)
		if !hit {
			continue
		}
		return sg.rowAtCols(i, cols), true, true
	}
	return nil, false, true
}

// storedRow is a row as stored: a written one, or one of a segment.
type storedRow struct {
	row   []Value
	sg    *segment
	at, w int
}

// col is column c of the row, false where the row is narrower: a row written
// before an ALTER TABLE ADD COLUMN reads that column's default.
func (r *storedRow) col(c int) (Value, bool) {
	if r.sg == nil {
		if c >= len(r.row) {
			return Value{}, false
		}
		return r.row[c], true
	}
	if c >= r.w {
		return Value{}, false
	}
	return r.sg.Value(c, r.at), true
}

// eachStoredRow calls fn with each row of rids the pager holds, as stored, i
// the rowid's place in rids, and reports false when the pager cannot answer
// for them all or fn returns false.
func (p *ReadOnlyPager) eachStoredRow(rootPage uint32, rids []int64, fn func(i int, r *storedRow) bool) bool {
	if p == nil || p.segs == nil {
		return false
	}
	rows, live, err := p.segs.liveRows(rootPage)
	if err != nil {
		return false
	}
	src, root := p.segs, rootPage
	if live {
		// A session's store: its own rows, else its base's unless dropped.
		if rows.seg == nil || rows.seg.rp == nil || rows.seg.rp.segs == nil || rows.seg.rp.segs.isLive(rows.seg.root) {
			return false
		}
		src, root = rows.seg.rp.segs, rows.seg.root
	}
	var r storedRow
	segs, ok := src.byRoot[root]
	if !ok {
		return false
	}
	var dlive *deltaRows
	var dead map[int64]bool
	if src.delta != nil {
		if ti, known := src.tableOf[root]; known && !src.delta.emptyFor(ti) {
			dlive, dead = src.delta.live[ti], src.delta.dead[ti]
		}
	}
next:
	for i, rid := range rids {
		if live {
			if row, ok := rows.m[uint64(rid)]; ok {
				r = storedRow{row: rows.resolve(row)}
				if !fn(i, &r) {
					return false
				}
				continue
			}
			if rows.baseGone || rows.isGone(uint64(rid)) {
				continue
			}
		}
		if row, ok := dlive.get(rid); ok {
			r = storedRow{row: row}
			if !fn(i, &r) {
				return false
			}
			continue
		}
		if dead[rid] {
			continue
		}
		for _, sg := range segs {
			at, hit := sg.findRowid(rid)
			if !hit {
				continue
			}
			r = storedRow{sg: sg, at: at, w: min(sg.Width(at), len(sg.cols))}
			if !fn(i, &r) {
				return false
			}
			continue next
		}
	}
	return true
}

// findRowid is the binary search: the index of rid in this segment's ascending
// rowid array, or false.
func (s *segment) findRowid(rid int64) (int, bool) {
	// Bound first to skip segments outside this one's rowid range.
	if s.nRows == 0 {
		return 0, false
	}
	first, last := int64(s.Rowid(0)), int64(s.Rowid(s.nRows-1))
	if rid < first || rid > last {
		return 0, false
	}
	// A segment of consecutive rowids -- what a load or a rewrite of one
	// leaves -- holds rid at rid-first: one probe, not a search.
	if g := rid - first; g < int64(s.nRows) && int64(s.Rowid(int(g))) == rid {
		return int(g), true
	}
	lo, hi := 0, s.nRows
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if int64(s.Rowid(mid)) < rid {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < s.nRows && int64(s.Rowid(lo)) == rid {
		return lo, true
	}
	return 0, false
}

// rowidSpan is the positions [from, to) of this segment's rows whose rowids
// lie in lo..hi inclusive: two searches of its ascending rowid array.
func (s *segment) rowidSpan(lo, hi int64) (from, to int) {
	if lo > hi {
		return 0, 0
	}
	from = sort.Search(s.nRows, func(i int) bool { return int64(s.Rowid(i)) >= lo })
	to = from + sort.Search(s.nRows-from, func(i int) bool { return int64(s.Rowid(from+i)) > hi })
	return from, to
}

// findRowidFrom is findRowid for a rowid known not to be before position from:
// it gallops forward from there, so rowids read in ascending order cost a few
// probes each rather than a search of the whole segment. The position it
// returns on a miss is where rid would be, for the next call to start from.
func (s *segment) findRowidFrom(rid int64, from int) (int, bool) {
	if from <= 0 || from >= s.nRows || int64(s.Rowid(from)) > rid {
		i, hit := s.findRowid(rid)
		return i, hit
	}
	// The run of consecutive rowids a load leaves: one probe.
	if d := rid - int64(s.Rowid(from)); d < int64(s.nRows-from) {
		if g := from + int(d); int64(s.Rowid(g)) == rid {
			return g, true
		}
	}
	lo, step := from, 1
	hi := lo + step
	for hi < s.nRows && int64(s.Rowid(hi)) < rid {
		lo = hi
		step *= 2
		hi = lo + step
	}
	hi = min(hi+1, s.nRows)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if int64(s.Rowid(mid)) < rid {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, lo < s.nRows && int64(s.Rowid(lo)) == rid
}

// rowAt materializes one row with Width columns (short rows from ALTER ADD COLUMN).
func (s *segment) rowAt(i int) []Value { return s.rowAtCols(i, allColumns) }

// rowAtCols is rowAt decoding only the columns in cols.
func (s *segment) rowAtCols(i int, cols columnMask) []Value {
	w := s.Width(i)
	if w > len(s.cols) {
		w = len(s.cols)
	}
	row := make([]Value, w)
	for c := 0; c < w; c++ {
		row[c] = s.valueIf(cols, c, i)
	}
	return row
}

// SeekRowidSegments answers a rowid point lookup from this pager's segments.
// served is false when no segment source covers rootPage, which is the caller's
// signal to fall back to whatever it would have done.
func (p *ReadOnlyPager) SeekRowidSegments(rootPage uint32, rid int64) (vals []Value, found, served bool) {
	if p == nil || p.segs == nil {
		return nil, false, false
	}
	return p.segs.seekRowid(rootPage, rid)
}

// SeekRowidSegmentsCols is SeekRowidSegments decoding only the columns in
// cols from a segment; the rest read valueUnread.
func (p *ReadOnlyPager) SeekRowidSegmentsCols(rootPage uint32, rid int64, cols columnMask) (vals []Value, found, served bool) {
	if p == nil || p.segs == nil {
		return nil, false, false
	}
	return p.segs.seekRowidCols(rootPage, rid, cols)
}

// A secondary-index equality seek: finds rowids where a column matches a probe.
// An index seek only prunes: the WHERE conjunct is re-evaluated on every row,
// so overestimating is slow but safe. Results are ascending rowid. textExact
// says a TEXT probe's bytes decide its equality, which a UTF-16 database's
// malformed text does not promise (two byte strings may translate alike).
// fold is a TEXT probe's sequence when it is not BINARY (seekFoldColl).
func (src *segSource) seekIndexRowids(rootPage uint32, col int, probe Value, fold string, textExact, strict bool) (rowids []int64, served bool) {
	// A table the session holds live is answered from ITS rows, never from the
	// committed segments in byRoot: the live store is this session's view --
	// a transaction's snapshot, its own writes -- and byRoot may be a newer
	// file. After another connection committed, the committed index lost a
	// transaction's own rows, and a replication op log reused a seq it had
	// just written (max(seq) WHERE site=? could not see it).
	rows, live, err := src.liveRows(rootPage)
	if err != nil {
		return nil, false // the caller scans, and the scan reports the error
	}
	if !live {
		// However large the log, its rows are tested against the probe before
		// they join (withDeltaRowids), so the seek never fetches more than a
		// scan would read.
		segs, ok := src.byRoot[rootPage]
		if !ok {
			return nil, false
		}
		out, ok := segIndexRowids(segs, col, probe, fold, strict)
		if !ok {
			return nil, false
		}
		return src.withDeltaRowids(rootPage, out, col, probe), true
	}
	// A live store over segments answers from THOSE segments' equality index
	// -- the snapshot it was loaded from -- with every rowid it has written
	// over them added. A seek only prunes (every row it yields is re-checked,
	// and one the store no longer holds is dropped by the fetch), so the extra
	// candidates are safe. Answering such a table by a scan made every TEXT,
	// REAL and BLOB equality on a table merely loaded a full scan: 33 ms a
	// lookup at 100k rows, against 2.8 us.
	//
	// When the store's own rows are most of the table (a table loaded in this
	// session), its equality index -- incremental, and over every live row --
	// names exactly the matches; the snapshot path would add every row the
	// store holds to every seek, and a join seeking once per outer row read the
	// whole table each time.
	listed := probe.Typ == Int || probe.Typ == Blob || probe.Typ == Text && textExact
	eqRowids := func() ([]uint64, bool) {
		if probe.Typ == Text && fold != "" {
			return rows.eqRowidsFold(col, probe, fold)
		}
		return rows.eqRowidsOf(col, probe)
	}
	if listed && rows.prefersEqIndex(col) {
		if hits, ok := eqRowids(); ok {
			out := make([]int64, len(hits))
			for i, r := range hits {
				out[i] = int64(r)
			}
			if !strictlyAscending(out) {
				slices.Sort(out) // a short row (ALTER ADD COLUMN) is appended after the hits
				out = slices.Compact(out)
			}
			return out, true
		}
	}
	if out, ok := rows.snapshotIndexRowids(col, probe, fold, strict); ok {
		return out, true
	}
	if !listed {
		return nil, false
	}
	hits, ok := eqRowids()
	if !ok {
		return nil, false
	}
	out := make([]int64, len(hits))
	for i, r := range hits {
		out[i] = int64(r)
	}
	return out, true
}

// snapshotIndexRowids is a segment-backed row store's equality candidates for
// col = probe: its base segments' index hits, the base's delta rows, and every
// rowid written over them. false when the store is not over segments, has
// spilled, or a segment cannot index col.
func (s *rowStore) snapshotIndexRowids(col int, probe Value, fold string, strict bool) ([]int64, bool) {
	if s == nil || s.seg == nil || s.spill != nil || s.seg.rp == nil || s.seg.rp.segs == nil {
		return nil, false
	}
	base := s.seg.rp.segs
	segs, ok := base.byRoot[s.seg.root]
	if !ok {
		return nil, false
	}
	out, ok := segIndexRowids(segs, col, probe, fold, strict)
	if !ok {
		return nil, false
	}
	// Every row the store has written whose value could equal the probe: the
	// candidates stay a superset, but a row that certainly differs is not
	// fetched and re-tested once per seek.
	s.snapWork += len(s.m)
	for rid, vals := range s.m {
		if col >= len(vals) || !certainlyUnequal(vals[col], probe) {
			out = append(out, int64(rid))
		}
	}
	return base.withDeltaRowids(s.seg.root, out, col, probe), true
}

// certainlyUnequal reports whether a stored value can match an equality probe
// under no collation or affinity the comparison might use: a NULL, two
// different numbers, a BLOB against anything but the same bytes as a BLOB (no
// affinity converts to or from one), a number against a text that is not one
// (only a numeric affinity converts the text, and a numeric probe means the
// comparison's affinity is not TEXT), or two texts that differ even with case
// folded and trailing spaces trimmed (so BINARY, NOCASE and RTRIM all agree).
// Anything else, such as a number against a text probe, may be equal and is
// kept.
func certainlyUnequal(v, probe Value) bool {
	numeric := func(t ValueType) bool { return t == Int || t == Float }
	switch {
	case v.Typ == Null || probe.Typ == Null:
		return true
	case v.Typ == Blob || probe.Typ == Blob:
		return v.Typ != probe.Typ || string(v.S) != string(probe.S)
	case numeric(v.Typ) && numeric(probe.Typ):
		return compareValues(v, probe) != 0
	case v.Typ == Text && numeric(probe.Typ):
		// An infinity is not a number a text parses as, but its text is.
		if probe.Typ == Float && math.IsInf(probe.F, 0) {
			return false
		}
		_, _, _, ok := parseFullNumeric(string(v.S))
		return !ok
	case v.Typ == Text && probe.Typ == Text:
		return !strings.EqualFold(strings.TrimRight(string(v.S), " "), strings.TrimRight(string(probe.S), " "))
	}
	return false
}

// prefersEqIndex reports whether an equality seek on col is better answered
// by the store's own equality index (eqRowids) than by its base segments'
// index plus its written rows: when that index is built already, or the
// written rows are most of the table, so building it costs about what one
// seek through the snapshot would, or seeks have already tested as many
// written rows as building it reads; otherwise a large transaction seeking
// between its writes tested every written row on every seek.
func (s *rowStore) prefersEqIndex(col int) bool {
	if s == nil || s.spill != nil {
		return false
	}
	if idx, have := s.eqIdx[col]; have {
		return idx != nil
	}
	if s.seg == nil || s.seg.rp == nil || s.seg.rp.segs == nil {
		return true
	}
	base := 0
	for _, sg := range s.seg.rp.segs.byRoot[s.seg.root] {
		base += sg.nRows
	}
	return len(s.m) >= base || s.snapWork >= base+len(s.m)
}

// segIndexSeeksServed counts index seeks the segments answered, for tests.
// Atomic: concurrent connections seek at once (replication runs several).
var segIndexSeeksServed atomic.Int64

// idxSeekRowsBuilt counts the rows index seeks the segments answered fetched
// and built rather than positioned on as a segment list, for tests.
var idxSeekRowsBuilt atomic.Int64

// segIndexRowids finds rowids holding probe across a table's segments from each
// segment's equality index. Returns false when any segment cannot answer.
func segIndexRowids(segs []*segment, col int, probe Value, fold string, strict bool) ([]int64, bool) {
	var out []int64
	for _, sg := range segs {
		if col < 0 || col >= len(sg.cols) {
			return nil, false
		}
		pos, have := sg.seekRows(col, probe, fold, strict, nil)
		if !have {
			return nil, false // this column is not indexable; scan instead
		}
		out = slices.Grow(out, len(pos))
		for _, i := range pos {
			out = append(out, int64(sg.Rowid(int(i))))
		}
	}
	return out, true
}

// deltaIsSmallFor reports whether this table's log is small enough that the
// block index plus a whole-log union beats the row store. The union is
// unconditional, so a log the size of the table becomes a full scan.
func (src *segSource) deltaIsSmallFor(rootPage uint32, segs []*segment) bool {
	if src.delta == nil {
		return true
	}
	ti, known := src.tableOf[rootPage]
	if !known {
		return true
	}
	n := src.delta.live[ti].len()
	if n == 0 {
		return true
	}
	rows := 0
	for _, sg := range segs {
		rows += sg.nRows
	}
	return n*8 <= rows
}

// withDeltaRowids unions in the rowids the log holds live whose col could
// equal probe, then sorts and dedupes. Each log row is tested (certainlyUnequal
// keeps whatever an affinity or collation might make equal) rather than
// unioned whole, which fetched the whole log on every seek. A rowid the log
// killed is left in; the fetch drops it.
func (src *segSource) withDeltaRowids(rootPage uint32, rowids []int64, col int, probe Value) []int64 {
	if src.delta != nil {
		if ti, known := src.tableOf[rootPage]; known {
			rowids = src.delta.eqCandidates(ti, col, probe, rowids)
		}
	}
	// The segments' hits come ascending and distinct, segment after segment;
	// only the log's rowids can put them out of order.
	if strictlyAscending(rowids) {
		return rowids
	}
	slices.Sort(rowids)
	return slices.Compact(rowids)
}

// strictlyAscending reports whether every rowid is above the one before it.
func strictlyAscending[T int64 | uint64](rowids []T) bool {
	for i := 1; i < len(rowids); i++ {
		if rowids[i] <= rowids[i-1] {
			return false
		}
	}
	return true
}

// SeekIndexRowidsSegments answers a leading-column equality seek from this
// pager's segments. served is false when the seek cannot be served -- no segment
// source, no index on that column, a non-integer probe -- and the caller scans.
//
// coll is the seek's collating sequence. The column index matches a value's
// exact bytes, which is equality only under BINARY -- C compares an index key's
// text under the column's own sequence (sqlite3VdbeRecordCompareWithSkip,
// vdbeaux.c:4855-4861, pKeyInfo->aColl[i]) -- so a TEXT probe under NOCASE or
// RTRIM asks the index's values in that sequence's order (seekFoldColl), and
// one under any other sequence, or in a UTF-16 database, whose bytes are not
// its letters, is refused: the scan's own comparison decides. Over
// "s TEXT COLLATE NOCASE" holding 'b','B','c','b', "WHERE s='B'" is three rows.
//
// strict is a comparison that converts neither side (BLOB affinity): only a
// value of the probe's own class can equal it.
func (p *ReadOnlyPager) SeekIndexRowidsSegments(rootPage uint32, col int, probe Value, coll string, strict bool) ([]int64, bool) {
	if p == nil || p.segs == nil {
		return nil, false
	}
	fold, ok := seekFoldColl(coll)
	if probe.Typ == Text && (!ok || fold != "" && isUTF16(p.encoding())) {
		return nil, false
	}
	return p.segs.seekIndexRowids(rootPage, col, probe, fold, !isUTF16(p.encoding()), strict)
}

// idxSeekKey is one equality an index seek can be answered from: the table
// column, the probe already coerced to the comparison's affinity, and the
// comparison's collation.
type idxSeekKey struct {
	col   int
	probe Value
	coll  string
	// strict is a comparison applying no affinity (SeekIndexRowidsSegments).
	strict bool
	// set, when not nil, is an IN list's values, each coerced like probe: the
	// key matches any of them, and probe is unused.
	set []Value
	// rng, when not nil, is a range: the key matches the values within its
	// bounds, and probe and set are unused.
	rng *idxSeekRange
}

// seekIndexKeyEstimate is seekIndexEstimate for a key, an IN list's summed
// over its values.
func (src *segSource) seekIndexKeyEstimate(rootPage uint32, k idxSeekKey) (n, total int, ok bool) {
	if k.rng != nil {
		return src.seekIndexRangeEstimate(rootPage, k.col, *k.rng)
	}
	if k.set == nil {
		return src.seekIndexEstimate(rootPage, k.col, k.probe)
	}
	for _, v := range k.set {
		c, t, ok := src.seekIndexEstimate(rootPage, k.col, v)
		if !ok {
			return 0, 0, false
		}
		n, total = n+c, t
	}
	return n, total, true
}

// seekIndexKeyRowids is SeekIndexRowidsSegments for a key: an IN list's rows
// are its values', ascending, each once.
func (p *ReadOnlyPager) seekIndexKeyRowids(rootPage uint32, k idxSeekKey) ([]int64, bool) {
	if k.rng != nil {
		if p == nil || p.segs == nil {
			return nil, false
		}
		return p.segs.seekIndexRangeRowids(rootPage, k.col, *k.rng)
	}
	if k.set == nil {
		return p.SeekIndexRowidsSegments(rootPage, k.col, k.probe, k.coll, k.strict)
	}
	var out []int64
	for _, v := range k.set {
		rids, ok := p.SeekIndexRowidsSegments(rootPage, k.col, v, k.coll, k.strict)
		if !ok {
			return nil, false
		}
		out = append(out, rids...)
	}
	slices.Sort(out)
	return slices.Compact(out), true
}

// SeekIndexRowidsByKeys is SeekIndexRowidsSegments over equalities on one
// table. Each key's candidates are a superset of the answer, so the key with
// the fewest matching rows is asked first, and one the segments cannot answer
// gives way to the next. A key matching half the table or more is dropped:
// fetching its rows costs more than the scan (25,000 matching rows: 14.2 ms
// seeked, 10.4 ms scanned).
func (p *ReadOnlyPager) SeekIndexRowidsByKeys(rootPage uint32, keys []idxSeekKey) ([]int64, bool) {
	if p == nil || p.segs == nil {
		return nil, false
	}
	// A NULL equals no row: a key that probes one leaves nothing to fetch.
	if slices.ContainsFunc(keys, func(k idxSeekKey) bool { return k.probe.Typ == Null && k.set == nil && k.rng == nil }) {
		return nil, true
	}
	if len(keys) == 1 {
		k := keys[0]
		if n, total, ok := p.segs.seekIndexKeyEstimate(rootPage, k); ok && total >= seekMinRows && 2*n >= total {
			return nil, false
		}
		return p.seekIndexKeyRowids(rootPage, k)
	}
	est := make([]int, len(keys))
	order := make([]int, 0, len(keys))
	for i, k := range keys {
		est[i] = math.MaxInt
		if n, total, ok := p.segs.seekIndexKeyEstimate(rootPage, k); ok {
			if total >= seekMinRows && 2*n >= total {
				continue
			}
			est[i] = n
		}
		order = append(order, i)
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(est[a], est[b]) })
	for _, i := range order {
		if rowids, ok := p.seekIndexKeyRowids(rootPage, keys[i]); ok {
			segMultiKeySeeksServed.Add(1)
			return rowids, true
		}
	}
	return nil, false
}

// seekMinRows is the table size below which a seek is never traded for the
// scan: either is cheap there.
const seekMinRows = 256

// segMultiKeySeeksServed counts the seeks SeekIndexRowidsByKeys answered, for
// tests.
var segMultiKeySeeksServed atomic.Int64

// seekIndexEstimate is how many segment rows hold probe in col, counted in
// each segment's index, and how many rows the segments hold; the log and the
// session's writes, which every key shares, are left out. false when a segment
// has no index for the probe.
func (src *segSource) seekIndexEstimate(rootPage uint32, col int, probe Value) (n, total int, ok bool) {
	rows, live, err := src.liveRows(rootPage)
	if err != nil {
		return 0, 0, false
	}
	segs, ok := src.byRoot[rootPage]
	if live {
		if (probe.Typ == Int || isBytesClass(probe.Typ)) && rows.prefersEqIndex(col) {
			hits, ok := rows.eqRowidsOf(col, probe)
			total = len(rows.m)
			if rows.seg != nil && rows.seg.rp != nil && rows.seg.rp.segs != nil {
				for _, sg := range rows.seg.rp.segs.byRoot[rows.seg.root] {
					total += sg.nRows
				}
			}
			return len(hits), total, ok
		}
		if rows.seg == nil || rows.seg.rp == nil || rows.seg.rp.segs == nil {
			return 0, 0, false
		}
		segs, ok = rows.seg.rp.segs.byRoot[rows.seg.root]
	}
	if !ok {
		return 0, 0, false
	}
	for _, sg := range segs {
		c, ok := sg.segEqualityCountOf(col, probe)
		if !ok {
			return 0, 0, false
		}
		n += c
		total += sg.nRows
	}
	return n, total, true
}

// segTableRows is how many rows the table's segments hold, with a session's
// written rows beside them: the scale a seek's estimate is weighed against.
func (src *segSource) segTableRows(rootPage uint32) (int, bool) {
	rows, live, err := src.liveRows(rootPage)
	if err != nil {
		return 0, false
	}
	segs, ok := src.byRoot[rootPage]
	total := 0
	if live {
		total = len(rows.m)
		if rows.seg == nil || rows.seg.rp == nil || rows.seg.rp.segs == nil {
			return total, true
		}
		segs, ok = rows.seg.rp.segs.byRoot[rows.seg.root]
	}
	if !ok {
		return 0, false
	}
	for _, sg := range segs {
		total += sg.nRows
	}
	return total, true
}

// RowidBound is min(rowid) (max false) or max(rowid) of the table rooted at
// rootPage, as this pager reads it: from the session's live rows when it holds
// the table, else from the committed segments and delta. served is false when
// this pager has no segment source for it, and the caller scans.
func (p *ReadOnlyPager) RowidBound(rootPage uint32, max bool) (rid uint64, found, served bool) {
	if p == nil || p.segs == nil {
		return 0, false, false
	}
	rows, live, err := p.segs.liveRows(rootPage)
	if err != nil {
		return 0, false, false
	}
	if !live {
		if _, ok := p.segs.byRoot[rootPage]; !ok {
			return 0, false, false
		}
		rows = &rowStore{seg: &segRows{rp: p, root: rootPage}}
	}
	rid, found = rows.rowidBound(max)
	return rid, found, true
}

// deltaEqIndex buckets one table column's live log rows so an equality seek
// reads only the rows certainlyUnequal would keep, instead of testing the whole
// log on every seek: a join seeking once per outer row over a log of a few
// thousand rows was O(outer * log), 17 s at 24k rows.
type deltaEqIndex struct {
	ints   map[int64][]int64
	floats map[float64][]int64
	texts  map[string][]int64 // by equalFoldKey
	blobs  map[string][]int64
	// anyInt, anyFloat, anyText are every row of that type: what a probe of
	// another numeric/text type may equal under an affinity. short is the rows
	// every probe keeps: those without col (a row shorter than the table) and
	// those whose value no bucket can key (a NaN).
	anyInt, anyFloat, anyText, short []int64
}

// deltaEqEntry is one (table, column)'s seeks over the log's rows live. The
// index is built only once walks have tested twice the log's rows. A later
// write does not undo it: a commit between two seeks is the ordinary case, and
// each would walk the whole log again. The rows put since are added to it
// (live.changed from seen on), what they replaced stays in its old bucket, and a
// seek tests what it finds (exact) once anything was written since the build.
type deltaEqEntry struct {
	live   *deltaRows
	walked int
	idx    *deltaEqIndex
	writes int // live.writes when idx was built
	seen   int // how much of live.changed idx holds
	added  int
}

// equalFoldKey maps s to one representative per strings.EqualFold class, with
// trailing spaces trimmed, so equal keys are exactly certainlyUnequal's
// "may be equal" for two texts.
func equalFoldKey(s string) string {
	s = strings.TrimRight(s, " ")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		m := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			m = min(m, f)
		}
		b.WriteRune(m)
	}
	return b.String()
}

// eqCandidates appends to out every rowid table ti's log holds live whose col
// certainlyUnequal does not rule out against probe.
func (st *segDeltaState) eqCandidates(ti, col int, probe Value, out []int64) []int64 {
	live := st.live[ti]
	if live.len() >= 64 && probe.Typ <= Blob && !(probe.Typ == Float && math.IsNaN(probe.F)) {
		if x, moved := st.eqIndexOf(ti, col, live); x != nil {
			had := len(out)
			if out = x.candidates(live, col, probe, out); moved {
				out = exactOf(live, col, probe, out, had)
			}
			return out
		}
	}
	live.each(columnMask(0).with(col), func(rid int64, vals []Value) bool {
		if col >= len(vals) || !certainlyUnequal(vals[col], probe) {
			out = append(out, rid)
		}
		return true
	})
	return out
}

func (x *deltaEqIndex) candidates(live *deltaRows, col int, probe Value, out []int64) []int64 {
	out = append(out, x.short...)
	switch probe.Typ {
	case Blob:
		out = append(out, x.blobs[string(probe.S)]...)
	case Int:
		out = keptOf(live, col, probe, keptOf(live, col, probe, append(out, x.ints[probe.I]...), x.anyFloat), x.anyText)
	case Float:
		out = keptOf(live, col, probe, keptOf(live, col, probe, append(out, x.floats[probe.F]...), x.anyInt), x.anyText)
	case Text:
		out = keptOf(live, col, probe, keptOf(live, col, probe, append(out, x.texts[equalFoldKey(string(probe.S))]...), x.anyInt), x.anyFloat)
	}
	return out
}

// keptOf appends the rowids of rids that certainlyUnequal keeps against probe:
// another type's rows are tested, not all taken, so the buckets answer exactly
// as the plain walk does (a number probe rules out a text that is no number).
func keptOf(live *deltaRows, col int, probe Value, out, rids []int64) []int64 {
	for _, rid := range rids {
		if vals, _ := live.getCols(rid, columnMask(0).with(col)); col >= len(vals) || !certainlyUnequal(vals[col], probe) {
			out = append(out, rid)
		}
	}
	return out
}

// eqIndexOf is the kept deltaEqIndex for (ti, col), or nil while walking is
// still the cheaper answer. moved says rows were written since it was built.
func (st *segDeltaState) eqIndexOf(ti, col int, live *deltaRows) (x *deltaEqIndex, moved bool) {
	st.posMu.Lock()
	defer st.posMu.Unlock()
	key := [2]int{ti, col}
	e := st.eqCache[key]
	if e == nil || e.live != live {
		if st.eqCache == nil {
			st.eqCache = map[[2]int]*deltaEqEntry{}
		}
		e = &deltaEqEntry{live: live}
		st.eqCache[key] = e
	}
	if e.idx == nil {
		if e.walked < 2*live.len() {
			e.walked += live.len()
			return nil, false
		}
	} else if e.added+len(live.changed)-e.seen <= live.len() {
		var buf []Value
		for _, rid := range live.changed[e.seen:] {
			if ref, ok := live.at[rid]; ok {
				buf = live.decode(ref, buf, columnMask(0).with(col))
				e.idx.add(rid, buf, col)
			}
		}
		e.added += len(live.changed) - e.seen
		e.seen = len(live.changed)
		return e.idx, e.writes != live.writes
	}
	// The first build, or one for as many writes as there are rows.
	live.indexed = true
	*e = deltaEqEntry{live: live, idx: buildDeltaEqIndex(live, col), writes: live.writes, seen: len(live.changed)}
	return e.idx, false
}

// exactOf drops from out[had:] the rows no longer live or no longer equal to
// probe, and repeats.
func exactOf(live *deltaRows, col int, probe Value, out []int64, had int) []int64 {
	found := out[had:]
	slices.Sort(found)
	found = slices.Compact(found)
	found = slices.DeleteFunc(found, func(rid int64) bool { return !live.has(rid) })
	return keptOf(live, col, probe, out[:had], found)
}

func buildDeltaEqIndex(live *deltaRows, col int) *deltaEqIndex {
	x := &deltaEqIndex{ints: map[int64][]int64{}, floats: map[float64][]int64{},
		texts: map[string][]int64{}, blobs: map[string][]int64{}}
	live.each(columnMask(0).with(col), func(rid int64, vals []Value) bool {
		x.add(rid, vals, col)
		return true
	})
	return x
}

func (x *deltaEqIndex) add(rid int64, vals []Value, col int) {
	if col >= len(vals) {
		x.short = append(x.short, rid)
		return
	}
	v := vals[col]
	switch v.Typ {
	case Null:
	case Int:
		x.ints[v.I] = append(x.ints[v.I], rid)
		x.anyInt = append(x.anyInt, rid)
	case Float:
		if math.IsNaN(v.F) {
			x.short = append(x.short, rid)
			return
		}
		x.floats[v.F] = append(x.floats[v.F], rid)
		x.anyFloat = append(x.anyFloat, rid)
	case Text:
		k := equalFoldKey(string(v.S))
		x.texts[k] = append(x.texts[k], rid)
		x.anyText = append(x.anyText, rid)
	case Blob:
		x.blobs[string(v.S)] = append(x.blobs[string(v.S)], rid)
	default:
		x.short = append(x.short, rid)
	}
}
