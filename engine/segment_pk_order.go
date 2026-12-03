package engine

import (
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
)

// A WITHOUT ROWID table is its PRIMARY KEY index: C reads its rows in key
// order and seeks them by key. The segments keep them as written, under a
// synthetic rowid, so the key order is a permutation of their rows, sorted
// once and kept with the segments, which never change. A read walks it,
// positioned on the rows rather than building and sorting them.

// pkListsOffForTest turns the PRIMARY KEY order lists and the seeks of a
// WITHOUT ROWID table off, for a differential test's reference: every read
// then builds the table's rows and sorts them.
var pkListsOffForTest bool

// segPKListsServed counts the scans segPKOrderScan positioned, and
// segPKOrdersBuilt the orders segPKOrderOf sorted, for tests.
var segPKListsServed, segPKOrdersBuilt atomic.Int64

// pkOrderKey is a WITHOUT ROWID table's PRIMARY KEY as a sort key, its
// direction and collations from the declaration; nil for any other table.
func (t *resolvedTable) pkOrderKey() *autoIndexKey {
	if t == nil || !t.withoutRowid || len(t.pkColIdx) == 0 {
		return nil
	}
	if k := t.pkKey.Load(); k != nil {
		return k
	}
	n := len(t.pkColIdx)
	key := &autoIndexKey{cols: make([]int, 0, n), colls: make([]string, 0, n), desc: make([]bool, 0, n)}
	for i, c := range t.pkColIdx {
		if c < 0 || c >= len(t.cols) {
			return nil
		}
		key.cols = append(key.cols, c)
		key.colls = append(key.colls, t.cols[c].Collation)
		key.desc = append(key.desc, i < len(t.pkDesc) && t.pkDesc[i])
	}
	t.pkKey.Store(key)
	return key
}

// segPKOrder is a table's rows in a key's order: ord lists them, each the
// place of its segment in segs above its row there. sorted says the segments
// hold them in that order already. rank is each row's
// place in ord, by segment, built when first asked for.
type segPKOrder struct {
	sig    string
	segs   []*segment
	n      int
	ord    []uint64
	sorted bool

	rankOnce sync.Once
	rank     [][]int32
}

func (o *segPKOrder) ranks() [][]int32 {
	o.rankOnce.Do(func() {
		o.rank = make([][]int32, len(o.segs))
		for i, s := range o.segs {
			o.rank[i] = make([]int32, s.nRows)
		}
		for i, e := range o.ord {
			o.rank[e>>32][uint32(e)] = int32(i)
		}
	})
	return o.rank
}

// pkKeySig appends what names key's order: its columns, directions and
// collations.
func pkKeySig(sig []byte, key *autoIndexKey) []byte {
	for k, c := range key.cols {
		sig = strconv.AppendInt(append(sig, ','), int64(c), 10)
		if key.desc[k] {
			sig = append(sig, '-')
		}
		sig = append(append(sig, ':'), key.colls[k]...)
	}
	return sig
}

// segPKOrderOf is the rows of segs, a table's segments with rows, in key's
// order, rows equal on it in the order the segments hold them. It is kept on
// the first segment. Values are read as a cursor reads them (plans) and
// compared as autoIndexOrderCursor compares built rows. nil for more rows
// than an int32 counts.
func segPKOrderOf(segs []*segment, key *autoIndexKey, plans []segColPlan, enc TextEncoding) *segPKOrder {
	var kb [96]byte
	sig := pkKeySig(append(kb[:0], byte(enc)), key)
	first := segs[0]
	first.keyOrderMu.Lock()
	defer first.keyOrderMu.Unlock()
	if o := first.pkOrder; o != nil && o.sig == string(sig) && slices.Equal(o.segs, segs) {
		return o
	}
	n := 0
	for _, s := range segs {
		n += s.nRows
	}
	if n > 1<<31-1 {
		return nil
	}
	segPKOrdersBuilt.Add(1)
	o := &segPKOrder{sig: string(sig), segs: slices.Clone(segs), n: n}
	nk := len(key.cols)
	ord := make([]uint64, 0, n)
	for i, s := range segs {
		for r := range s.nRows {
			ord = append(ord, uint64(i)<<32|uint64(r))
		}
	}
	// A key of INTEGERs throughout is sorted by radix, a DESC column by its
	// complement; any other by comparing the values.
	blocks := make([][][]int64, nk)
	ints := true
	for k, c := range key.cols {
		for _, s := range segs {
			b, ok := segCleanInt64Column(s, c)
			if ints = ok && len(b) >= s.nRows; !ints {
				break
			}
			blocks[k] = append(blocks[k], b)
		}
		if !ints {
			break
		}
	}
	if ints {
		o.sorted = true
		for i := 1; i < n && o.sorted; i++ {
			a, b := ord[i-1], ord[i]
			for k := range nk {
				if x, y := blocks[k][a>>32][uint32(a)], blocks[k][b>>32][uint32(b)]; x != y {
					o.sorted = (x < y) != key.desc[k]
					break
				}
			}
		}
		var scratch []uint64
		for k := nk - 1; k >= 0 && !o.sorted; k-- {
			bl := blocks[k]
			if key.desc[k] {
				ord, scratch = radixSortByKeyWith(ord, scratch, func(e uint64) int64 { return ^bl[e>>32][uint32(e)] })
			} else {
				ord, scratch = radixSortByKeyWith(ord, scratch, func(e uint64) int64 { return bl[e>>32][uint32(e)] })
			}
		}
	} else {
		vals := make([]Value, 0, n*nk)
		for _, s := range segs {
			for r := range s.nRows {
				rid, width := s.Rowid(r), min(s.Width(r), len(plans))
				for _, c := range key.cols {
					vals = append(vals, segColumnValue(plans, s, r, width, rid, c))
				}
			}
		}
		base := make([]int, len(segs))
		for i := 1; i < len(segs); i++ {
			base[i] = base[i-1] + segs[i-1].nRows
		}
		before := func(a, b uint64) int {
			ia, ib := base[a>>32]+int(uint32(a)), base[b>>32]+int(uint32(b))
			va, vb := vals[ia*nk:ia*nk+nk], vals[ib*nk:ib*nk+nk]
			for k := range va {
				if c := compareValuesCollatedEnc(va[k], vb[k], key.colls[k], enc); c != 0 {
					if key.desc[k] {
						return -c
					}
					return c
				}
			}
			return ia - ib
		}
		if o.sorted = slices.IsSortedFunc(ord, before); !o.sorted {
			slices.SortFunc(ord, before)
		}
	}
	o.ord = ord
	first.pkOrder = o
	return o
}

// segPKSegments is the segments holding every row of cur's WITHOUT ROWID
// table, those with none left out, where they are the whole answer: nothing
// in the log, nothing written over them in the session, no generated column,
// each as wide as the table.
func (p *ReadOnlyPager) segPKSegments(cur *vdbeCursor) ([]*segment, bool) {
	if pkListsOffForTest || !segLazyRows || p == nil || p.segs == nil || cur == nil || cur.tbl == nil || !cur.tbl.withoutRowid || cur.hasGeneratedCols() {
		return nil, false
	}
	return p.segs.pkSegments(cur.tbl)
}

func (src *segSource) pkSegments(tbl *resolvedTable) ([]*segment, bool) {
	root := tbl.root
	segs := src.byRoot[root]
	if src.isLive(root) {
		var ok bool
		if segs, ok = src.liveBaseSegments(root); !ok {
			return nil, false
		}
	} else if !src.cleanFor(root) {
		return nil, false
	}
	var out []*segment
	for i, s := range segs {
		if s == nil || len(s.cols) != len(tbl.cols) {
			return nil, false
		}
		switch {
		case s.nRows == 0:
			if out == nil {
				out = slices.Clone(segs[:i])
			}
		case out != nil:
			out = append(out, s)
		}
	}
	if out == nil {
		out = segs
	}
	return out, len(out) > 0
}

// segPKOrderScan positions cur on every row of its WITHOUT ROWID table in
// PRIMARY KEY order, or on those the scan's pre-filter selects, and reports
// whether it did: a lazy source over the segments where they hold the rows
// in that order, else a list. false where the segments are not the whole
// answer (segPKSegments).
func (p *ReadOnlyPager) segPKOrderScan(cur *vdbeCursor) bool {
	segs, ok := p.segPKSegments(cur)
	key := cur.tbl.pkOrderKey()
	if !ok || key == nil {
		return false
	}
	plans := segColPlansFor(cur.tbl)
	o := segPKOrderOf(segs, key, plans, p.encoding())
	if o == nil {
		return false
	}
	if o.sorted && cur.streamable && cur.idxSeekOrder == nil {
		cur.startSegSource(&segRowSource{segs: o.segs, cols: plans})
		cur.rowids, cur.rows = cur.rowids[:0], cur.rows[:0]
		cur.rowidNull = false
		return true
	}
	into := &cur.pointSrc
	base := segRowSource{list: true, listSegs: into.listSegs[:0], listRows: into.listRows[:0], listKeys: into.listKeys, listPerm: into.listPerm,
		listHits: into.listHits, cols: plans}
	if len(o.segs) == 1 {
		base.listOne = o.segs[0]
	}
	if !o.listSelected(cur, &base) {
		base.listMore = &segKeyMerge{pk: o, left: o.n, chunk: segKeyMergeFirst}
	}
	if cur.idxSeekOrder != nil && !base.sortListBy(cur.idxSeekOrder, noSeekPins, p.encoding()) {
		cur.filterPassed = 0
		return false
	}
	*into = base
	cur.seekGen = seekGens.Add(1)
	cur.rowids, cur.rows = cur.rowids[:0], cur.rows[:0]
	cur.segSrc, cur.segCur, cur.segSrcCols = into, nil, into.cols
	cur.streamErrPending = nil
	cur.pos, cur.rowidNull = -1, false
	return true
}

// listSelected lists in base the rows cur's pre-filter selects, in o's order:
// sorted by their places in it when they are few, else picked out of a walk
// of it. false, listing none, where there is no filter or it declines a
// segment.
func (o *segPKOrder) listSelected(cur *vdbeCursor, base *segRowSource) bool {
	if cur.segFilter == nil {
		return false
	}
	sels := make([][]int64, len(o.segs))
	total := 0
	for i, s := range o.segs {
		sel, ok := segSelectRows(s, cur.segFilter, cur.tbl.ipkIndex, cur.params, nil)
		if !ok {
			return false
		}
		sels[i] = sel
		total += len(sel)
	}
	lsegs, lrows := slices.Grow(base.listSegs, total), slices.Grow(base.listRows, total)
	switch {
	case o.sorted:
		for i, sel := range sels {
			for _, r := range sel {
				lsegs, lrows = append(lsegs, o.segs[i]), append(lrows, int(r))
			}
		}
	case total < o.n/16:
		rank := o.ranks()
		at := make([]int32, 0, total)
		for i, sel := range sels {
			for _, r := range sel {
				at = append(at, rank[i][r])
			}
		}
		slices.Sort(at)
		for _, k := range at {
			e := o.ord[k]
			lsegs, lrows = append(lsegs, o.segs[e>>32]), append(lrows, int(uint32(e)))
		}
	default:
		keep := make([][]uint64, len(o.segs))
		for i, sel := range sels {
			keep[i] = make([]uint64, (o.segs[i].nRows+63)/64)
			for _, r := range sel {
				keep[i][r/64] |= 1 << (r % 64)
			}
		}
		for _, e := range o.ord {
			if r := uint32(e); keep[e>>32][r/64]&(1<<(r%64)) != 0 {
				lsegs, lrows = append(lsegs, o.segs[e>>32]), append(lrows, int(r))
			}
		}
	}
	base.listSegs, base.listRows = lsegs, lrows
	cur.filterPassed = int64(o.n - total)
	return true
}

// fillPK is fill for a list of a segPKOrder's rows.
func (m *segKeyMerge) fillPK(src *segRowSource) {
	o := m.pk
	n := min(m.chunk, m.left)
	m.chunk = min(2*m.chunk, segKeyMergeMax)
	segs, rows := src.listSegs, src.listRows
	if len(rows) >= segKeyMergeWhole && cap(rows) < len(rows)+m.left {
		rows, segs = slices.Grow(rows, m.left), slices.Grow(segs, m.left)
	}
	at := o.n - m.left
	for _, e := range o.ord[at : at+n] {
		segs, rows = append(segs, o.segs[e>>32]), append(rows, int(uint32(e)))
	}
	m.left -= n
	src.listSegs, src.listRows = segs, rows
	if m.left == 0 {
		src.listMore = nil
	}
}

// segPKSeeksServed counts the seeks segPKSeek positioned, for tests.
var segPKSeeksServed atomic.Int64

// segPKSeek positions cur on the rows of its WITHOUT ROWID table whose
// leading PRIMARY KEY column equals a key of cur's index seek, in PRIMARY
// KEY order: the run a binary search of that order finds, as C's seek of the
// table's b-tree does. It serves the keys the columns' own indexes do not, a
// NOCASE or RTRIM one among them. false where no key is an equality on that
// column under the collation the order was sorted by, or the segments are
// not the whole answer (segPKSegments).
func (p *ReadOnlyPager) segPKSeek(cur *vdbeCursor) bool {
	key := cur.tbl.pkOrderKey()
	if key == nil {
		return false
	}
	lead := key.cols[0]
	var probe *idxSeekKey
	first := cur.firstSeekKey()
	for _, k := range append([]idxSeekKey{first}, cur.idxSeekMore...) {
		if k.col == lead && k.set == nil && k.rng == nil && k.probe.Typ != Null &&
			equalFoldName(effectiveCollation(k.coll), effectiveCollation(key.colls[0])) {
			probe = &k
			break
		}
	}
	segs, ok := p.segPKSegments(cur)
	if probe == nil || !ok {
		return false
	}
	plans, enc := segColPlansFor(cur.tbl), p.encoding()
	o := segPKOrderOf(segs, key, plans, enc)
	if o == nil {
		return false
	}
	// at compares the i-th row's leading column with the probe, in the
	// order's direction.
	at := func(i int) int {
		e := o.ord[i]
		s, r := o.segs[e>>32], int(uint32(e))
		c := compareValuesCollatedEnc(segColumnValue(plans, s, r, min(s.Width(r), len(plans)), s.Rowid(r), lead), probe.probe, key.colls[0], enc)
		if key.desc[0] {
			return -c
		}
		return c
	}
	lo := sort.Search(o.n, func(i int) bool { return at(i) >= 0 })
	hi := lo + sort.Search(o.n-lo, func(i int) bool { return at(lo+i) > 0 })
	into := &cur.pointSrc
	lsegs, lrows := into.listSegs[:0], into.listRows[:0]
	for _, e := range o.ord[lo:hi] {
		lsegs, lrows = append(lsegs, o.segs[e>>32]), append(lrows, int(uint32(e)))
	}
	base := segRowSource{list: true, listSegs: lsegs, listRows: lrows, listOne: oneSegment(lsegs), listKeys: into.listKeys, listPerm: into.listPerm,
		listHits: into.listHits, cols: plans}
	if cur.idxSeekOrder != nil && !base.sortListBy(cur.idxSeekOrder, cur.seekPins, enc) {
		return false
	}
	*into = base
	segPKSeeksServed.Add(1)
	cur.seekGen = seekGens.Add(1)
	cur.rowids, cur.rows = cur.rowids[:0], cur.rows[:0]
	cur.segSrc, cur.segCur, cur.segSrcCols = into, nil, into.cols
	cur.streamErrPending = nil
	cur.pos, cur.rowidNull = -1, false
	return true
}
