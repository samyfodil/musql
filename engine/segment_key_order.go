package engine

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
	"sort"
	"strconv"
	"sync/atomic"
)

// segRowsInKeyOrder reports whether the table's rows, read in rowid order,
// already run in key's order, the order OpAutoIndexOrder sorts them into:
// every key column a clean int64 block, ascending, and no row below the one
// before it. Rows equal on the key keep rowid order, which is the index's own
// order among them. It reads the segments alone, so a table with rows in the
// delta log, or written in the session, declines.
func (p *ReadOnlyPager) segRowsInKeyOrder(root uint32, key *autoIndexKey) bool {
	if p == nil || p.segs == nil || key == nil || key.multiOr != nil || !p.segs.cleanFor(root) {
		return false
	}
	segs := p.segs.byRoot[root]
	if p.segs.isLive(root) {
		// A session's store over segments it has not written to: its rows
		// are those segments' (newSegRowSource).
		var ok bool
		if segs, ok = p.segs.liveBaseSegments(root); !ok {
			return false
		}
	}
	n := len(key.cols) - 1
	if n < 1 || len(key.desc) != n+1 || key.cols[n] != -1 || key.desc[n] {
		return false
	}
	for j := range n {
		if key.cols[j] < 0 || key.desc[j] {
			return false
		}
	}
	cols := key.cols[:n]
	var prev []int64
	var prevRid uint64
	for _, s := range segs {
		blocks, ok := s.ascendingOn(cols)
		if !ok {
			return false
		}
		if s.nRows == 0 {
			continue
		}
		first := make([]int64, n)
		for j, b := range blocks {
			first[j] = b[0]
		}
		if prev != nil && (s.Rowid(0) <= prevRid || slices.Compare(first, prev) < 0) {
			return false
		}
		if prev == nil {
			prev = make([]int64, n)
		}
		for j, b := range blocks {
			prev[j] = b[s.nRows-1]
		}
		prevRid = s.Rowid(s.nRows - 1)
	}
	return prev != nil
}

// ascendingOn returns the blocks of cols when each is a clean int64 block and
// the rows ascend on them in turn, and whether they do; the answer is kept.
func (s *segment) ascendingOn(cols []int) ([][]int64, bool) {
	blocks := make([][]int64, len(cols))
	for j, c := range cols {
		b, ok := segCleanInt64Column(s, c)
		if !ok || len(b) < s.nRows {
			return nil, false
		}
		blocks[j] = b
	}
	var kb [64]byte
	key := kb[:0]
	for _, c := range cols {
		key = strconv.AppendInt(append(key, ','), int64(c), 10)
	}
	k := string(key)
	s.keyOrderMu.Lock()
	defer s.keyOrderMu.Unlock()
	if ok, known := s.keyOrder[k]; known {
		return blocks, ok
	}
	ok := true
	for i := 1; i < s.nRows && ok; i++ {
		for _, b := range blocks {
			if b[i] != b[i-1] {
				ok = b[i] > b[i-1]
				break
			}
		}
	}
	if s.keyOrder == nil {
		s.keyOrder = map[string]bool{}
	}
	s.keyOrder[k] = ok
	return blocks, ok
}

// segKeyOrderList positions a lazy source on every row of cur's table in
// key's order -- the outermost scan OpAutoIndexOrder would otherwise build and
// sort -- where segRowsInKeyOrder's rules hold but for the rows' own order:
// each segment's rows sorted on the key columns (kept with the segment), the
// segments' runs merged, rows tied across them in rowid order. nil where that
// is not so.
//
// rng, when set, bounds the key's leading column, as a range seek on the index
// does: only the rows of a cover between its bounds are walked, and nil where
// there is no cover.
func (p *ReadOnlyPager) segKeyOrderList(cur *vdbeCursor, key *autoIndexKey, into *segRowSource, rng *idxSeekRange) *segRowSource {
	if !p.segSeekable(cur) || key == nil || key.multiOr != nil || !p.segs.cleanFor(cur.tbl.root) {
		return nil
	}
	root := cur.tbl.root
	segs := p.segs.byRoot[root]
	if p.segs.isLive(root) {
		var ok bool
		if segs, ok = p.segs.liveBaseSegments(root); !ok {
			return nil
		}
	}
	// A key descending throughout is the ascending walk backwards: ties on
	// the columns then come in descending rowid order, as the key says.
	n := len(key.cols) - 1
	if n < 0 || len(key.desc) != n+1 || key.cols[n] != -1 {
		return nil
	}
	desc := key.desc[n]
	for j := range n {
		if key.cols[j] < 0 || key.desc[j] != desc {
			return nil
		}
	}
	cols := key.cols[:n]
	// A walk that reads the key's columns alone reads them from the table's
	// rows as the file holds them in the key's order, as C reads a covering
	// index: scanned as a table's segments are, or from the last row back.
	if len(cols) > 0 && cur.keyCovers(cols) {
		if c := p.keyCoverFor(segCoverSource(segs, len(cur.tbl.cols)), key, cols); c != nil {
			segKeyCovers.Add(1)
			segs := c.segs
			if desc {
				segs = c.rev
			}
			var spans [][2]int
			if rng != nil {
				if spans = segCoverSpans(segs, cols[0], *rng); spans == nil {
					return nil
				}
			}
			*into = segRowSource{segs: segs, cover: true, rev: desc, spans: spans, listSegs: into.listSegs[:0], listRows: into.listRows[:0], listKeys: into.listKeys,
				listPerm: into.listPerm, listHits: into.listHits, cols: segColPlansFor(cur.tbl)}
			return into
		}
	}
	var runs []segKeyRun
	overlap := false
	var prevRid uint64
	for _, s := range segs {
		if s == nil || len(s.cols) != len(cur.tbl.cols) {
			return nil
		}
		blocks, perm, ok := s.sortedOn(cols)
		if !ok {
			if len(cols) == 1 && rng == nil && cols[0] != cur.tbl.ipkIndex {
				return p.segMixedKeyOrderList(cur, key, segs, into)
			}
			return nil
		}
		if s.nRows == 0 {
			continue
		}
		r := segKeyRun{s: s, blocks: blocks, perm: perm}
		if len(runs) > 0 {
			if s.Rowid(0) <= prevRid {
				return nil
			}
			last := &runs[len(runs)-1]
			overlap = overlap || last.cmp(len(last.perm)-1, &r, 0, 0) > 0
		}
		prevRid = s.Rowid(s.nRows - 1)
		runs = append(runs, r)
	}
	if len(runs) == 0 {
		return nil
	}
	if rng != nil {
		return nil
	}
	if overlap && len(cols) > 0 {
		for i := range runs {
			runs[i].first = runs[i].s.sortedFirst(cols, runs[i].blocks[0], runs[i].perm)
		}
	}
	more := newSegKeyMerge(runs, overlap, desc)
	*into = segRowSource{list: true, listSegs: into.listSegs[:0], listRows: into.listRows[:0], listMore: more, listKeys: into.listKeys,
		listPerm: into.listPerm, listHits: into.listHits, cols: segColPlansFor(cur.tbl)}
	if len(runs) == 1 {
		into.listOne = runs[0].s
	}
	return into
}

// segMixedKey is a segment's rows on one key column that holds more than
// INTEGERs: its INTEGERs as a block and in their order (perm), and the rows
// of each class that sorts apart from every number, in row order: NULLs
// before, TEXT and BLOB after.
type segMixedKey struct {
	block []int64
	perm  []int32
	nulls []int32
	after []int32
}

// mixedOn is the segment's segMixedKey on col, kept; false where a REAL,
// which sorts among the INTEGERs, is in it.
func (s *segment) mixedOn(col int) (*segMixedKey, bool) {
	if blocks, perm, ok := s.sortedOn([]int{col}); ok {
		return &segMixedKey{block: blocks[0], perm: perm}, true
	}
	s.keyOrderMu.Lock()
	defer s.keyOrderMu.Unlock()
	if mk, known := s.keyMixed[col]; known {
		return mk, mk != nil
	}
	if s.keyMixed == nil {
		s.keyMixed = map[int]*segMixedKey{}
	}
	mk := &segMixedKey{block: make([]int64, s.nRows)}
	for i := range s.nRows {
		switch v := s.Value(col, i); v.Typ {
		case Int:
			mk.block[i] = v.I
			mk.perm = append(mk.perm, int32(i))
		case Null:
			mk.nulls = append(mk.nulls, int32(i))
		case Text, Blob:
			mk.after = append(mk.after, int32(i))
		default:
			s.keyMixed[col] = nil
			return nil, false
		}
	}
	mk.perm, _ = radixSortByKeyWith(mk.perm, nil, func(r int32) int64 { return mk.block[r] })
	s.keyMixed[col] = mk
	return mk, true
}

// segMixedKeyOrderList is segKeyOrderList for a key of one column that holds
// NULLs, TEXT or BLOBs among its INTEGERs: the NULLs in rowid order, then
// the INTEGERs' runs merged, then the TEXT and BLOB values compared as the
// index compares them, ties in rowid order; a descending key reads it all
// backwards. The list is built whole. nil where a REAL is among them.
func (p *ReadOnlyPager) segMixedKeyOrderList(cur *vdbeCursor, key *autoIndexKey, segs []*segment, into *segRowSource) *segRowSource {
	col := key.cols[0]
	var runs []segKeyRun
	var nulls, after []segAheadRow
	overlap := false
	for _, s := range segs {
		if !s.fullWidth {
			return nil
		}
		mk, ok := s.mixedOn(col)
		if !ok {
			return nil
		}
		for _, r := range mk.nulls {
			nulls = append(nulls, segAheadRow{s: s, row: int(r)})
		}
		for _, r := range mk.after {
			after = append(after, segAheadRow{s: s, row: int(r), rowid: s.Rowid(int(r))})
		}
		if len(mk.perm) == 0 {
			continue
		}
		r := segKeyRun{s: s, blocks: [][]int64{mk.block}, perm: mk.perm}
		if len(runs) > 0 {
			last := &runs[len(runs)-1]
			overlap = overlap || last.cmp(len(last.perm)-1, &r, 0, 0) > 0
		}
		runs = append(runs, r)
	}
	enc, coll := p.encoding(), ""
	if len(key.colls) > 0 {
		coll = key.colls[0]
	}
	slices.SortStableFunc(after, func(a, b segAheadRow) int {
		if c := compareValuesCollatedEnc(a.s.Value(col, a.row), b.s.Value(col, b.row), coll, enc); c != 0 {
			return c
		}
		return cmp.Compare(a.rowid, b.rowid)
	})
	desc := key.desc[1]
	first, last := nulls, after
	if desc {
		first, last = after, nulls
		slices.Reverse(first)
		slices.Reverse(last)
	}
	*into = segRowSource{list: true, listSegs: into.listSegs[:0], listRows: into.listRows[:0], listKeys: into.listKeys,
		listPerm: into.listPerm, listHits: into.listHits, cols: segColPlansFor(cur.tbl)}
	for _, r := range first {
		into.listSegs, into.listRows = append(into.listSegs, r.s), append(into.listRows, r.row)
	}
	if len(runs) > 0 {
		into.listMore = newSegKeyMerge(runs, overlap, desc)
		for into.listMore != nil {
			into.listMore.fill(into)
		}
	}
	for _, r := range last {
		into.listSegs, into.listRows = append(into.listSegs, r.s), append(into.listRows, r.row)
	}
	if len(into.listRows) == 0 {
		return nil
	}
	return into
}

// segCoverSpans is, for each of a cover's segments, the rows [from, to) whose
// value of col, ascending there, lies in r; nil where a segment does not keep
// col as INTEGERs or r is not numeric.
func segCoverSpans(segs []*segment, col int, r idxSeekRange) [][2]int {
	if !r.numeric() {
		return nil
	}
	spans := make([][2]int, len(segs))
	for i, s := range segs {
		if kind, _ := s.scanKind(col); kind != segScanSlice {
			return nil
		}
		vs, ok := s.Int64Column(col)
		if !ok || len(vs) < s.nRows {
			return nil
		}
		vs = vs[:s.nRows]
		from := sort.Search(len(vs), func(j int) bool { return !r.below(Value{Typ: Int, I: vs[j]}) })
		to := from + sort.Search(len(vs)-from, func(j int) bool { return r.above(Value{Typ: Int, I: vs[from+j]}) })
		spans[i] = [2]int{from, to}
	}
	return spans
}

// segScanListMin is the fewest rows segScanList lists: a smaller table is
// built, which native code walks from its first rewind.
const segScanListMin = 1024

// segScanLists counts the lists segScanList built, for tests.
var segScanLists atomic.Int64

// segScanList positions a lazy source on every row of cur's table in rowid
// order, for a full scan below the outermost loop. C scans such a table again
// for each outer row, reading only the columns it tests; built instead, every
// row took the table's full width. nil where the segments are not the whole
// answer, their rowids do not follow each other, or the table is small.
func (p *ReadOnlyPager) segScanList(cur *vdbeCursor, into *segRowSource) *segRowSource {
	if !p.segSeekable(cur) || !p.segs.cleanFor(cur.tbl.root) {
		return nil
	}
	root := cur.tbl.root
	segs := p.segs.byRoot[root]
	if p.segs.isLive(root) {
		var ok bool
		if segs, ok = p.segs.liveBaseSegments(root); !ok {
			return nil
		}
	}
	n := 0
	for _, s := range segs {
		if s == nil || len(s.cols) != len(cur.tbl.cols) {
			return nil
		}
		n += s.nRows
	}
	if n < segScanListMin {
		return nil
	}
	var prev *segment
	for _, s := range segs {
		if s.nRows == 0 {
			continue
		}
		if prev != nil && int64(s.Rowid(0)) <= int64(prev.Rowid(prev.nRows-1)) {
			return nil
		}
		prev = s
	}
	lsegs, lrows := into.listSegs[:0], into.listRows[:0]
	if cur.segFilter == nil {
		lsegs, lrows = slices.Grow(lsegs, n), slices.Grow(lrows, n)
	}
	var sel []int64
	for _, s := range segs {
		if cur.segFilter != nil {
			// The pre-filter names its own columns and the statement's
			// parameters only, so it selects the same rows on every rewind.
			var ok bool
			if sel, ok = segSelectRows(s, cur.segFilter, cur.tbl.ipkIndex, cur.params, sel[:0]); ok {
				for _, r := range sel {
					lsegs, lrows = append(lsegs, s), append(lrows, int(r))
				}
				continue
			}
		}
		for r := range s.nRows {
			lsegs, lrows = append(lsegs, s), append(lrows, r)
		}
	}
	segScanLists.Add(1)
	*into = segRowSource{list: true, listSegs: lsegs, listRows: lrows, listOne: oneSegment(lsegs), listKeys: into.listKeys, listPerm: into.listPerm,
		listHits: into.listHits, cols: segColPlansFor(cur.tbl)}
	return into
}

// sortedOn returns the blocks of cols when each is a clean int64 block, and
// the rows in their order, ties in row order; the order is kept.
func (s *segment) sortedOn(cols []int) ([][]int64, []int32, bool) {
	blocks := make([][]int64, len(cols))
	for j, c := range cols {
		b, ok := segCleanInt64Column(s, c)
		if !ok || len(b) < s.nRows {
			return nil, nil, false
		}
		blocks[j] = b
	}
	var kb [64]byte
	key := kb[:0]
	for _, c := range cols {
		key = strconv.AppendInt(append(key, ','), int64(c), 10)
	}
	k := string(key)
	s.keyOrderMu.Lock()
	defer s.keyOrderMu.Unlock()
	if perm, known := s.keyPerm[k]; known {
		return blocks, perm, true
	}
	perm := make([]int32, s.nRows)
	for i := range perm {
		perm[i] = int32(i)
	}
	inOrder := true
	for r := 1; r < s.nRows && inOrder; r++ {
		for _, bl := range blocks {
			if bl[r-1] != bl[r] {
				inOrder = bl[r-1] < bl[r]
				break
			}
		}
	}
	var scratch []int32
	for _, bl := range slices.Backward(blocks) {
		if inOrder {
			break
		}
		perm, scratch = radixSortByKeyWith(perm, scratch, func(r int32) int64 { return bl[r] })
	}
	if s.keyPerm == nil {
		s.keyPerm = map[string][]int32{}
	}
	s.keyPerm[k] = perm
	return blocks, perm, true
}

// sortedFirst is block, the first of cols, read in perm's order, which
// sortedOn returned for cols; it is kept. A merge reads its runs' next keys
// from it in order rather than through perm, a cache miss a row.
func (s *segment) sortedFirst(cols []int, block []int64, perm []int32) []int64 {
	var kb [64]byte
	key := kb[:0]
	for _, c := range cols {
		key = strconv.AppendInt(append(key, ','), int64(c), 10)
	}
	k := string(key)
	s.keyOrderMu.Lock()
	defer s.keyOrderMu.Unlock()
	if first, known := s.keyFirst[k]; known {
		return first
	}
	first := make([]int64, len(perm))
	for i, r := range perm {
		first[i] = block[r]
	}
	if s.keyFirst == nil {
		s.keyFirst = map[string][]int64{}
	}
	s.keyFirst[k] = first
	return first
}

// segStoresReal reports whether a segment of the table at root stores column
// col as REALs: a PhysFloat64 or PhysNumeric block.
func (p *ReadOnlyPager) segStoresReal(root uint32, col int) bool {
	if p == nil || p.segs == nil {
		return false
	}
	segs := p.segs.byRoot[root]
	if p.segs.isLive(root) {
		var ok bool
		if segs, ok = p.segs.liveBaseSegments(root); !ok {
			return false
		}
	}
	for _, s := range segs {
		if col < len(s.cols) && (s.cols[col].phys == PhysFloat64 || s.cols[col].phys == PhysNumeric) {
			return true
		}
	}
	return false
}

// segKeyRun is one segment's rows in key order: perm lists its rows sorted on
// the key columns' blocks, rows equal on them in rowid order.
type segKeyRun struct {
	s      *segment
	blocks [][]int64
	perm   []int32
	// first is the first key column in perm's order, for a merge.
	first []int64
}

// cmp compares the key of r's i-th row in key order with o's j-th, from
// key column from on.
func (r *segKeyRun) cmp(i int, o *segKeyRun, j int, from int) int {
	a, b := int(r.perm[i]), int(o.perm[j])
	for k := from; k < len(r.blocks); k++ {
		if x, y := r.blocks[k][a], o.blocks[k][b]; x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// segKeyMerge lists a key-order list's rows as they are asked for
// (segRowSource.pull), so a walk that stops early -- a LIMIT, min() or max()
// -- merges only the rows it reads. The runs' rowids follow each other, so of
// rows equal on the key the earlier run's come first, which is rowid order,
// the index's own among them; a descending key walks it all backwards.
type segKeyMerge struct {
	runs []segKeyRun
	// pos is each run's next row in its perm, counting down when desc, and
	// head that row's first key column, so the heap compares the runs without
	// reaching into their blocks.
	pos  []int
	head []int64
	// heap is the runs with rows left, a heap on their next rows when the
	// runs' keys overlap, else in walk order.
	heap  []int
	merge bool
	desc  bool
	chunk int
	// left is the rows not yet listed.
	left int
	// tree is a loser tree over the runs of a one-column key, which fill
	// walks in place of heap: tree[0] the run whose row comes next, each
	// other node the run that lost there. Built on first use, and again after
	// a cut; ord is each run's next row as the tree compares it.
	tree []int
	ord  []segKeyOrd
	// packed is set where every key less the lowest, lo, leaves room for a
	// run's place below it: then h holds both and t is 0, one compare a
	// level. shift is the place's bits, hi the highest key.
	packed bool
	shift  uint
	lo, hi int64
	// cover, when set, takes each row listed, and the list names none
	// (segBuildKeyOrder).
	cover *segCoverBuild
	// pk, when set, is the order listed in place of any run's: a WITHOUT
	// ROWID table's rows by its PRIMARY KEY, the next of them left from its
	// end (fillPK).
	pk *segPKOrder
	// mix, when set, lists the rows instead: a run of such an order merged
	// with the rows written since.
	mix *segPKMix
}

// segKeyOrd is a run's next row as the loser tree compares it: (h, t) is
// lower for the row that comes first, h the key mapped to unsigned order
// (complemented when descending) and t the run's place among equal keys. A
// run with no rows left is above every other. The tree's replay compares
// and swaps without a branch: the keys of a merge's runs interleave at
// random, and a branch per level is mispredicted half the time.
type segKeyOrd struct{ h, t uint64 }

// segKeyBefore is 1 if a's row comes before b's, else 0.
func segKeyBefore(a, b segKeyOrd) int {
	_, c := bits.Sub64(a.t, b.t, 0)
	_, c = bits.Sub64(a.h, b.h, c)
	return int(c)
}

// ordAt is run i's segKeyOrd with its next row at p.
func (m *segKeyMerge) ordAt(i, p int) segKeyOrd {
	r := &m.runs[i]
	if p < 0 || p >= len(r.perm) {
		return segKeyOrd{math.MaxUint64, uint64(len(m.runs) + i)}
	}
	x := r.key0(p)
	if m.packed {
		if m.desc {
			return segKeyOrd{(uint64(m.hi)-uint64(x))<<m.shift | uint64(len(m.runs)-1-i), 0}
		}
		return segKeyOrd{(uint64(x)-uint64(m.lo))<<m.shift | uint64(i), 0}
	}
	if m.desc {
		return segKeyOrd{uint64(^x) ^ 1<<63, uint64(len(m.runs) - 1 - i)}
	}
	return segKeyOrd{uint64(x) ^ 1<<63, uint64(i)}
}

// A chunk grows to segKeyMergeMax rows and no further: the walk reads each
// chunk's rows while the merge's reads of them are still in cache.
const (
	segKeyMergeFirst = 64
	segKeyMergeMax   = 1 << 12
	// segKeyMergeWhole is the rows listed past which the list makes room
	// for the rest.
	segKeyMergeWhole = 1 << 16
)

// segKeyRowsListed counts the rows segKeyMerge listed, for tests.
var segKeyRowsListed atomic.Int64

func newSegKeyMerge(runs []segKeyRun, merge, desc bool) *segKeyMerge {
	m := &segKeyMerge{runs: runs, pos: make([]int, len(runs)), head: make([]int64, len(runs)), heap: make([]int, len(runs)), merge: merge,
		desc: desc, chunk: segKeyMergeFirst}
	for i := range runs {
		m.heap[i] = i
		m.left += len(runs[i].perm)
		if desc {
			m.pos[i] = len(runs[i].perm) - 1
		}
		m.head[i] = runs[i].key0(m.pos[i])
	}
	if !merge && desc {
		slices.Reverse(m.heap)
	}
	if merge {
		for i := len(m.heap)/2 - 1; i >= 0; i-- {
			m.down(i)
		}
	}
	return m
}

// key0 is the first key column of r's i-th row in key order, 0 for a key of
// the rowid alone.
func (r *segKeyRun) key0(i int) int64 {
	if r.first != nil {
		return r.first[i]
	}
	if len(r.blocks) == 0 {
		return 0
	}
	return r.blocks[0][r.perm[i]]
}

func (m *segKeyMerge) less(a, b int) bool {
	c := 0
	if x, y := m.head[a], m.head[b]; x != y {
		c = 1
		if x < y {
			c = -1
		}
	} else if len(m.runs[a].blocks) > 1 {
		c = m.runs[a].cmp(m.pos[a], &m.runs[b], m.pos[b], 1)
	}
	if m.desc {
		return c > 0 || c == 0 && a > b
	}
	return c < 0 || c == 0 && a < b
}

func (m *segKeyMerge) down(i int) {
	h := m.heap
	for {
		j, l, r := i, 2*i+1, 2*i+2
		if l < len(h) && m.less(h[l], h[j]) {
			j = l
		}
		if r < len(h) && m.less(h[r], h[j]) {
			j = r
		}
		if j == i {
			return
		}
		h[i], h[j] = h[j], h[i]
		i = j
	}
}

// skip passes over the list's next k rows without listing them, as k pulls
// would, and reports how many there were. Runs whose keys interleave are
// cut where the merge would be after k rows: every row before the k-th
// row's key, then that key's rows in the merge's order of runs. A key of
// more than one column is stepped through instead.
func (m *segKeyMerge) skip(k int) int {
	k = min(k, m.left)
	if k <= 0 {
		return 0
	}
	switch {
	case m.pk != nil:
	case m.mix != nil:
		for range k {
			m.mix.next()
		}
	case !m.merge:
		for left := k; left > 0; {
			i := m.heap[0]
			n := len(m.runs[i].perm) - m.pos[i]
			if m.desc {
				n = m.pos[i] + 1
			}
			if n > left {
				if m.desc {
					m.pos[i] -= left
				} else {
					m.pos[i] += left
				}
				break
			}
			left -= n
			m.heap = m.heap[1:]
		}
	case len(m.runs[0].blocks) > 1:
		for range k {
			i := m.heap[0]
			r := &m.runs[i]
			done := false
			if m.desc {
				m.pos[i]--
				done = m.pos[i] < 0
			} else {
				m.pos[i]++
				done = m.pos[i] == len(r.perm)
			}
			if done {
				m.heap[0] = m.heap[len(m.heap)-1]
				m.heap = m.heap[:len(m.heap)-1]
			} else {
				m.head[i] = r.key0(m.pos[i])
			}
			m.down(0)
		}
	default:
		m.cut(k)
	}
	m.left -= k
	return k
}

// cut is skip over runs of a one-column key, k short of every row left. It
// finds the k-th row's key v by bisection on the rows each run holds before
// it, moves every run past those, then takes the rest of the k from v's rows
// in the order the merge breaks ties: the lower run first ascending, the
// higher descending.
func (m *segKeyMerge) cut(k int) {
	// in is the first row of run i in [lo, hi) whose key is at least v
	// (past false) or past v (past true).
	in := func(i, lo, hi int, v int64, past bool) int {
		r := &m.runs[i]
		return lo + sort.Search(hi-lo, func(j int) bool {
			if x := r.key0(lo + j); past {
				return x > v
			} else {
				return x >= v
			}
		})
	}
	// ahead is how many rows left of run i come before key v in the walk.
	ahead := func(i int, v int64) int {
		if m.desc {
			return m.pos[i] + 1 - in(i, 0, m.pos[i]+1, v, true)
		}
		return in(i, m.pos[i], len(m.runs[i].perm), v, false) - m.pos[i]
	}
	var order []int
	for i := range m.runs {
		if m.live(i) {
			order = append(order, i)
		}
	}
	if m.desc {
		slices.Reverse(order)
	}
	before := func(v int64) int {
		n := 0
		for _, i := range order {
			n += ahead(i, v)
		}
		return n
	}
	// lo and hi bound the keys left: the first and last a walk reaches.
	var lo, hi int64
	for n, i := range order {
		r := &m.runs[i]
		first, last := r.key0(m.pos[i]), r.key0(len(r.perm)-1)
		if m.desc {
			first, last = r.key0(m.pos[i]), r.key0(0)
		}
		if n == 0 || !m.desc && first < lo || m.desc && first > lo {
			lo = first
		}
		if n == 0 || !m.desc && last > hi || m.desc && last < hi {
			hi = last
		}
	}
	// v is the walk's last key with at most k rows before it.
	v := hi
	if before(hi) > k {
		for {
			d := uint64(hi) - uint64(lo)
			if m.desc {
				d = uint64(lo) - uint64(hi)
			}
			if d <= 1 {
				break
			}
			mid := int64(uint64(lo) + d/2)
			if m.desc {
				mid = int64(uint64(lo) - d/2)
			}
			if before(mid) <= k {
				lo = mid
			} else {
				hi = mid
			}
		}
		v = lo
	}
	rest := k - before(v)
	for _, i := range order {
		past := ahead(i, v)
		if m.desc {
			eq := m.pos[i] + 1 - past - in(i, 0, m.pos[i]+1-past, v, false)
			m.pos[i] -= past + min(rest, eq)
			rest -= min(rest, eq)
		} else {
			eq := in(i, m.pos[i]+past, len(m.runs[i].perm), v, true) - m.pos[i] - past
			m.pos[i] += past + min(rest, eq)
			rest -= min(rest, eq)
		}
	}
	h := m.heap[:0]
	for _, i := range order {
		if m.pos[i] >= 0 && m.pos[i] < len(m.runs[i].perm) {
			m.head[i] = m.runs[i].key0(m.pos[i])
			h = append(h, i)
		}
	}
	m.heap = h
	for i := len(m.heap)/2 - 1; i >= 0; i-- {
		m.down(i)
	}
	m.tree = nil
}

// fill appends the list's next rows to src's, more each time, and lets go of
// m once none are left.
func (m *segKeyMerge) fill(src *segRowSource) {
	if m.pk != nil {
		m.fillPK(src)
		return
	}
	if m.mix != nil {
		n := min(m.chunk, m.left)
		m.chunk = min(2*m.chunk, segKeyMergeMax)
		if m.left -= n; m.left == 0 {
			src.listMore = nil
		}
		if had := len(src.listRows); !m.mix.fill(src, n) {
			src.listSegs, src.listRows, src.listMore = src.listSegs[:had], src.listRows[:had], nil
		}
		return
	}
	segs, rows := src.listSegs, src.listRows
	want := len(rows) + m.chunk
	m.chunk = min(2*m.chunk, segKeyMergeMax)
	if len(rows) >= segKeyMergeWhole && cap(rows) < len(rows)+m.left {
		// A walk this long reads on to the end, as a rule: room for every
		// row left, rather than doubling the list's copy a few times more.
		rows, segs = slices.Grow(rows, m.left), slices.Grow(segs, m.left)
	}
	if m.oneKey() {
		segs, rows = m.fillTree(segs, rows, want)
	}
	for len(rows) < want && len(m.heap) > 0 && !m.oneKey() {
		k := m.heap[0]
		r := &m.runs[k]
		if m.cover != nil {
			m.cover.put(r, m.pos[k], m.left)
			segs, rows = append(segs, nil), append(rows, 0)
		} else {
			segs, rows = append(segs, r.s), append(rows, int(r.perm[m.pos[k]]))
		}
		m.left--
		done := false
		if m.desc {
			m.pos[k]--
			done = m.pos[k] < 0
		} else {
			m.pos[k]++
			done = m.pos[k] == len(r.perm)
		}
		if !done && m.merge {
			m.head[k] = r.key0(m.pos[k])
		}
		switch {
		case !m.merge:
			if done {
				m.heap = m.heap[1:]
			}
		case done:
			m.heap[0] = m.heap[len(m.heap)-1]
			m.heap = m.heap[:len(m.heap)-1]
			m.down(0)
		default:
			m.down(0)
		}
	}
	segKeyRowsListed.Add(int64(len(rows) - len(src.listRows)))
	src.listSegs, src.listRows = segs, rows
	if m.left == 0 {
		src.listMore = nil
	}
}

// oneKey reports a merge on a key of one column, which tree walks.
func (m *segKeyMerge) oneKey() bool {
	return m.merge && len(m.runs) > 1 && len(m.runs[0].blocks) <= 1
}

// live reports whether run i has rows left.
func (m *segKeyMerge) live(i int) bool {
	return m.pos[i] >= 0 && m.pos[i] < len(m.runs[i].perm)
}

// beats reports whether run a's next row comes before run b's: the lower
// key ascending, the higher descending, ties to the lower run ascending and
// the higher descending, as less orders them; a run with none left never
// does.
func (m *segKeyMerge) beats(a, b int) bool {
	return segKeyBefore(m.ord[a], m.ord[b]) == 1
}

// build makes tree over the runs as they stand.
func (m *segKeyMerge) build() {
	n := len(m.runs)
	m.tree, m.ord = slices.Grow(m.tree[:0], n)[:n], slices.Grow(m.ord[:0], n)[:n]
	m.lo, m.hi = math.MaxInt64, math.MinInt64
	for i := range m.runs {
		if r := &m.runs[i]; len(r.perm) > 0 {
			m.lo, m.hi = min(m.lo, r.key0(0)), max(m.hi, r.key0(len(r.perm)-1))
		}
	}
	m.shift = uint(bits.Len(uint(n - 1)))
	m.packed = m.lo <= m.hi && uint64(m.hi)-uint64(m.lo) < 1<<(63-m.shift)
	for i := range n {
		m.tree[i], m.ord[i] = -1, m.ordAt(i, m.pos[i])
	}
	for i := range n {
		w := i
		for node := (i + n) / 2; node > 0; node /= 2 {
			if m.tree[node] < 0 {
				m.tree[node], w = w, -1
				break
			}
			if m.beats(m.tree[node], w) {
				m.tree[node], w = w, m.tree[node]
			}
		}
		if w >= 0 {
			m.tree[0] = w
		}
	}
}

// fillTree is fill's loop for a one-column key: rows appended up to want.
func (m *segKeyMerge) fillTree(segs []*segment, rows []int, want int) ([]*segment, []int) {
	if m.tree == nil {
		m.build()
	}
	n, step := len(m.runs), 1
	if m.desc {
		step = -1
	}
	tree, ord := m.tree, m.ord
	cb := m.cover
	for len(rows) < want && m.left > 0 {
		k := tree[0]
		r := &m.runs[k]
		p := m.pos[k]
		if cb != nil {
			if cb.n == cb.room {
				cb.next(m.left)
			}
			cb.rowids[cb.n], cb.blocks[0][cb.n] = r.s.Rowid(int(r.perm[p])), r.first[p]
			segs, rows = append(segs, nil), append(rows, 0)
			cb.n++
		} else {
			segs, rows = append(segs, r.s), append(rows, int(r.perm[p]))
		}
		m.left--
		p += step
		m.pos[k] = p
		o := m.ordAt(k, p)
		ord[k] = o
		if m.packed {
			h := o.h
			for node := (k + n) / 2; node > 0; node /= 2 {
				l := tree[node]
				hl := ord[l].h
				_, c := bits.Sub64(hl, h, 0)
				b := -int(c)
				tree[node] = l ^ (l^k)&b
				k ^= (k ^ l) & b
				h ^= (h ^ hl) & uint64(b)
			}
			tree[0] = k
			continue
		}
		for node := (k + n) / 2; node > 0; node /= 2 {
			l := tree[node]
			ol := ord[l]
			b := -segKeyBefore(ol, o)
			tree[node] = l ^ (l^k)&b
			k ^= (k ^ l) & b
			o.h ^= (o.h ^ ol.h) & uint64(b)
			o.t ^= (o.t ^ ol.t) & uint64(b)
		}
		tree[0] = k
	}
	return segs, rows
}

// segGroupCuts counts the loops segGroupsCut sent a batch of groups at a
// time, for tests.
var segGroupCuts atomic.Int64

// segGroupsCut reports whether a loop walking root's table in col's order
// (descending where desc), and stopping at the first row of its cap+1-th
// group, is worth taking (OpGroupBound): its rows before that one are at
// most three quarters of the table's. A row costs it a key compare more
// than the plain loop, and its groups a visit of the VDBE each, about what
// the plain loop pays to make, sort and finish the groups past the cap. The
// cap+1-th value of col bounds where it stops: no segment's value is past
// the union's cap+1-th, so the least segment's own cap+1-th bounds it, and
// the rowid's cap+1-th value is its cap+1-th row. false where the loop reads
// every row (no cap+1-th value) or where it cannot tell: a row in the delta
// log, a column of another class than INTEGER or with a NULL, no index of
// col in a segment's file, or no segment holding cap+1 values of its own.
func (p *ReadOnlyPager) segGroupsCut(root uint32, col int, desc bool, limit int64) bool {
	segs, ok := p.segCleanSegments(root)
	if !ok {
		return false
	}
	var total, values, before int64
	if col == xnRowid {
		for _, s := range segs {
			if s != nil {
				total += int64(s.nRows)
			}
		}
		values, before = total, limit
	} else if total, values, before, ok = segGroupsBefore(segs, col, desc, limit); !ok {
		return false
	}
	if limit >= values || before*4 > total*3 {
		return false
	}
	segGroupCuts.Add(1)
	return true
}

// segGroupsBefore is segGroupsCut's count, over segs' indexes of col, of
// their rows, of their values (a value in two segments counted twice), and
// of the rows before the least segment's cap+1-th value.
func segGroupsBefore(segs []*segment, col int, desc bool, limit int64) (total, values, before int64, ok bool) {
	var k int64
	found := false
	for _, s := range segs {
		if s == nil || s.nRows == 0 {
			continue
		}
		x, ok := s.openDiskIndex(col)
		if !ok || x.codec != segIdxCodecPostings {
			return 0, 0, 0, false
		}
		total += int64(x.nRows)
		values += int64(x.nVals)
		if int64(x.nVals) <= limit {
			continue
		}
		at := int(limit)
		if desc {
			at = x.nVals - 1 - at
		}
		if v := x.valueAt(at); !found || !desc && v < k || desc && v > k {
			k, found = v, true
		}
	}
	if !found {
		return 0, 0, 0, false
	}
	for _, s := range segs {
		if s == nil || s.nRows == 0 {
			continue
		}
		x, _ := s.openDiskIndex(col)
		i, hit := x.find(k)
		if !desc {
			before += int64(x.start(i))
			continue
		}
		if hit {
			i++
		}
		before += int64(x.nRows) - int64(x.start(i))
	}
	return total, values, before, true
}

// openDiskIndex is col's index where the segment's file holds one, or one
// is open already: never one built here, at the cost of the walk it weighs.
func (s *segment) openDiskIndex(col int) (*segDiskIndex, bool) {
	s.eqMu.Lock()
	defer s.eqMu.Unlock()
	if x, seen := s.diskIdx[col]; seen {
		return x, x != nil
	}
	if col < 0 || col >= len(s.cols) || s.cols[col].idxOff == 0 {
		return nil, false
	}
	return s.diskIndexFor(col)
}
