package engine

import (
	"cmp"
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
		coll := t.cols[c].Collation
		if i < len(t.pkColl) && t.pkColl[i] != "" {
			coll = t.pkColl[i]
		}
		key.colls = append(key.colls, coll)
		key.desc = append(key.desc, i < len(t.pkDesc) && t.pkDesc[i])
	}
	t.pkKey.Store(key)
	return key
}

// keyHoldsPK reports whether a sort key over cols under colls leaves no two
// rows of t, a WITHOUT ROWID table, tied: it holds every PRIMARY KEY column
// under the collation the PRIMARY KEY orders it by.
func (t *resolvedTable) keyHoldsPK(cols []int, colls []string) bool {
	pk := t.pkOrderKey()
	if pk == nil {
		return false
	}
	for i, c := range pk.cols {
		coll := effectiveCollation(pk.colls[i])
		held := false
		for k, kc := range cols {
			if kc == c && k < len(colls) && equalFoldName(effectiveCollation(colls[k]), coll) {
				held = true
				break
			}
		}
		if !held {
			return false
		}
	}
	return true
}

// walkOf is the order list a walk of key, an index of t that holds its
// PRIMARY KEY, reads: the PRIMARY KEY's own where key is it or its reverse,
// else the key's with its leading column ascending, and whether the list is
// read backwards. An index walked backwards visits its rows in exactly the
// reverse order, as no two tie.
func (t *resolvedTable) walkOf(key *autoIndexKey) (walk *autoIndexKey, rev, ok bool) {
	pk := t.pkOrderKey()
	if pk == nil || key == nil || key.multiOr != nil || key.exprs != nil || len(key.cols) == 0 ||
		len(key.colls) != len(key.cols) || len(key.desc) != len(key.cols) || !t.keyHoldsPK(key.cols, key.colls) {
		return nil, false, false
	}
	for _, c := range key.cols {
		if c < 0 || c >= len(t.cols) {
			return nil, false, false
		}
	}
	if n := len(pk.cols); len(key.cols) >= n && slices.Equal(key.cols[:n], pk.cols) {
		same, flipped := true, true
		for i := range n {
			if !equalFoldName(effectiveCollation(key.colls[i]), effectiveCollation(pk.colls[i])) {
				same, flipped = false, false
				break
			}
			same, flipped = same && key.desc[i] == pk.desc[i], flipped && key.desc[i] != pk.desc[i]
		}
		if same || flipped {
			return pk, flipped, true
		}
	}
	if !key.desc[0] {
		return key, false, true
	}
	walk = &autoIndexKey{cols: key.cols, colls: key.colls, desc: make([]bool, len(key.desc))}
	for i, d := range key.desc {
		walk.desc[i] = !d
	}
	return walk, true, true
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
	// ints is each key column's values by segment, where the key is
	// INTEGERs throughout.
	ints [][][]int64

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
	return segPKOrderOnceWorth(segs, key, plans, enc, nil)
}

// segPKOrderOnceWorth is segPKOrderOf for a seek that has another way to
// its rows until the order is sorted, where weigh is not nil: weigh is given
// the table's rows and answers how many the seek counts for, or declines.
// The order is sorted once such seeks have counted for a sixteenth of the
// table's rows between them, and nil until then: a table sought once or
// twice is not sorted whole for it.
func segPKOrderOnceWorth(segs []*segment, key *autoIndexKey, plans []segColPlan, enc TextEncoding, weigh func(n int) (int, bool)) *segPKOrder {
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
	if weigh != nil {
		listed, ok := weigh(n)
		if !ok {
			return nil
		}
		if first.pkSorted += min(listed, n-first.pkSorted); first.pkSorted < n/16 {
			return nil
		}
	}
	first.pkOrder = sortSegPKOrder(string(sig), segs, n, key, plans, enc)
	return first.pkOrder
}

// segWalkOrderOf is segPKOrderOf for a key other than the PRIMARY KEY's, an
// index's that holds it: one order is kept for each such key.
func segWalkOrderOf(segs []*segment, key *autoIndexKey, plans []segColPlan, enc TextEncoding) *segPKOrder {
	var kb [96]byte
	sig := pkKeySig(append(kb[:0], byte(enc)), key)
	first := segs[0]
	first.keyOrderMu.Lock()
	defer first.keyOrderMu.Unlock()
	if o := first.walkOrders[string(sig)]; o != nil && slices.Equal(o.segs, segs) {
		return o
	}
	// An order of other segments is of the table before a write.
	for k, o := range first.walkOrders {
		if !slices.Equal(o.segs, segs) {
			delete(first.walkOrders, k)
		}
	}
	if first.walkOrders == nil {
		first.walkOrders = map[string]*segPKOrder{}
	}
	n := 0
	for _, s := range segs {
		n += s.nRows
	}
	if n > 1<<31-1 {
		return nil
	}
	o := sortSegPKOrder(string(sig), segs, n, key, plans, enc)
	first.walkOrders[o.sig] = o
	return o
}

// sortSegPKOrder sorts the n rows of segs into key's order.
func sortSegPKOrder(sig string, segs []*segment, n int, key *autoIndexKey, plans []segColPlan, enc TextEncoding) *segPKOrder {
	segPKOrdersBuilt.Add(1)
	o := &segPKOrder{sig: sig, segs: slices.Clone(segs), n: n}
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
		o.sorted, o.ints = true, blocks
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
// in that order, else a list. The order is the cursor's walk's where it has
// one (walkOf). false where the segments are not the whole answer
// (segPKSegments).
func (p *ReadOnlyPager) segPKOrderScan(cur *vdbeCursor) bool {
	segs, ok := p.segPKSegments(cur)
	key := cur.tbl.pkOrderKey()
	if !ok || key == nil {
		return false
	}
	plans := segColPlansFor(cur.tbl)
	var o *segPKOrder
	rev := cur.walk != nil && cur.walkRev
	if cur.walk == nil || cur.walk == key {
		o = segPKOrderOf(segs, key, plans, p.encoding())
	} else {
		o = segWalkOrderOf(segs, cur.walk, plans, p.encoding())
	}
	if o == nil {
		return false
	}
	if o.sorted && !rev && cur.streamable && cur.idxSeekOrder == nil {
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
	if !o.listSelected(cur, &base, rev) {
		base.listMore = &segKeyMerge{pk: o, left: o.n, chunk: segKeyMergeFirst, desc: rev}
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
// segment. rev lists them in the reverse of that order.
func (o *segPKOrder) listSelected(cur *vdbeCursor, base *segRowSource, rev bool) bool {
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
	if rev {
		slices.Reverse(lsegs[len(base.listSegs):])
		slices.Reverse(lrows[len(base.listRows):])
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
	if m.desc {
		for i := m.left - 1; i >= m.left-n; i-- {
			e := o.ord[i]
			segs, rows = append(segs, o.segs[e>>32]), append(rows, int(uint32(e)))
		}
	} else {
		at := o.n - m.left
		for _, e := range o.ord[at : at+n] {
			segs, rows = append(segs, o.segs[e>>32]), append(rows, int(uint32(e)))
		}
	}
	m.left -= n
	src.listSegs, src.listRows = segs, rows
	if m.left == 0 {
		src.listMore = nil
	}
}

// segPKSeeksServed counts the seeks segPKSeek positioned, and
// segPKPicksServed the columnar programs answered from a seek's rows, for
// tests.
var segPKSeeksServed, segPKPicksServed atomic.Int64

// segPKSeek positions cur on the rows of its WITHOUT ROWID table that the
// keys of cur's index seek select by a prefix of the PRIMARY KEY, in PRIMARY
// KEY order: the run a binary search of that order finds, as C's seek of the
// table's b-tree does. A prefix is an equality on each of the key's leading
// columns, then a range on the next, each under the collation the order was
// sorted by. whole asks that every key be part of it, which is the seek C
// codes; otherwise an equality on the leading column is enough, for the keys
// the columns' own indexes do not answer, a NOCASE or RTRIM one among them.
// false where no prefix is sought, or the segments are not the whole answer
// (segPKSegments).
func (p *ReadOnlyPager) segPKSeek(cur *vdbeCursor, whole bool) bool {
	var weigh func(n int) (int, bool)
	if whole {
		// The columns' own indexes answer until the order is worth sorting.
		weigh = func(n int) (int, bool) {
			if listed, ok := cur.seekEstimate(); ok {
				return listed, true
			}
			return n, true
		}
	}
	o, lo, hi, ok := p.segPKSeekSpan(cur, whole, weigh)
	if !ok {
		return false
	}
	plans, enc := segColPlansFor(cur.tbl), p.encoding()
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

// pkSortedSeek makes an OpSortedSeek on the PRIMARY KEY of cur's WITHOUT ROWID
// table, whole or a prefix of it, the seek of that key it is in C, run again at
// every rewind as OpSeekIndexHint's is: the rows of h's run, in the order the
// built rows hold them. false where the rows are to be built and sorted: h's
// columns are no such key (pkPrefix), something else seeks or orders the
// cursor, or nothing answers the key but a walk of the table.
func (cur *vdbeCursor) pkSortedSeek(h *sortedSeekHint, key Value, regs []Value) bool {
	if cur.noPKSeek || cur.tbl == nil || !cur.tbl.withoutRowid {
		return false
	}
	pk := cur.tbl.pkOrderKey()
	if cur.pkSought == 0 {
		if empty, known := cur.tableEmpty(); known && !empty && !h.built && cur.segSortable() && !cur.materialized && cur.fill == nil && !cur.ranged &&
			!cur.seekConfigured && !cur.idxSeekConfigured && !cur.seekSetConfigured && cur.segSrc == nil && !cur.keyListReady &&
			cur.pendingOrder == nil && cur.segOrder == nil {
			cur.pkSought = h.pkPrefix(pk)
		}
		if cur.noPKSeek = cur.pkSought == 0; cur.noPKSeek {
			return false
		}
	}
	keys := cur.pkProbe[:0]
	for _, c := range pk.cols[:cur.pkSought] {
		k, v := h.on(c), key
		if k.reg >= 0 {
			v = regs[k.reg]
		}
		keys = append(keys, idxSeekKey{col: c, probe: applyAffinityToValue(v, k.aff), coll: k.coll, strict: k.aff == affNone})
	}
	cur.pkProbe = keys
	cur.idxSeekConfigured, cur.idxSeekCol, cur.idxSeekProbe = true, keys[0].col, keys[0].probe
	cur.idxSeekColl, cur.idxSeekStrict, cur.idxSeekMore = keys[0].coll, keys[0].strict, keys[1:]
	cur.seekReseek, cur.pkList = true, true
	if _, ok := cur.pager.segPKSegments(cur); ok {
		return true
	}
	if _, ok := cur.idxSeekRowids(); ok {
		return true
	}
	cur.noPKSeek, cur.idxSeekConfigured, cur.seekReseek, cur.pkList = true, false, false, false
	cur.idxSeekMore, cur.materialized, cur.rows, cur.rowids, cur.segSrc, cur.segCur, cur.pos = nil, false, nil, nil, nil, nil, -1
	return false
}

// on is h's key of column col, nil if it has none; the first's register is -1.
func (h *sortedSeekHint) on(col int) *sortedSeekCol {
	if col == h.col {
		return &sortedSeekCol{col: col, coll: h.coll, aff: h.aff, reg: -1}
	}
	for i := range h.more {
		if h.more[i].col == col {
			return &h.more[i]
		}
	}
	return nil
}

// pkPrefix is how many leading columns of pk, a PRIMARY KEY, h's keys name,
// each compared under the collation it is sorted by: all of h's columns, or all
// of pk's, a single row. 0 for any other h, whose run may be a few rows of a
// long run of pk's.
func (h *sortedSeekHint) pkPrefix(pk *autoIndexKey) int {
	n := 0
	for pk != nil && n < len(pk.cols) {
		k := h.on(pk.cols[n])
		if k == nil || !equalFoldName(effectiveCollation(k.coll), effectiveCollation(pk.colls[n])) {
			break
		}
		n++
	}
	if n <= len(h.more) && (pk == nil || n < len(pk.cols)) {
		return 0
	}
	return n
}

// segPKSeekSpan is the run of o's order segPKSeek lists, lo up to hi. weigh
// is segPKOrderOnceWorth's.
func (p *ReadOnlyPager) segPKSeekSpan(cur *vdbeCursor, whole bool, weigh func(n int) (int, bool)) (o *segPKOrder, lo, hi int, ok bool) {
	key := cur.tbl.pkOrderKey()
	if key == nil {
		return nil, 0, 0, false
	}
	var kb [4]idxSeekKey
	keys := append(append(kb[:0], cur.firstSeekKey()), cur.idxSeekMore...)
	var pb [4]Value
	probes := pb[:0]
	var rng *idxSeekRange
	used := 0
	for _, c := range key.cols {
		coll := effectiveCollation(key.colls[len(probes)])
		at := func(isRange bool) *idxSeekKey {
			for i := range keys {
				k := &keys[i]
				if k.col != c || k.set != nil || (k.rng != nil) != isRange {
					continue
				}
				if isRange && k.rng.numeric() || equalFoldName(effectiveCollation(k.coll), coll) && (isRange || k.probe.Typ != Null) {
					return k
				}
			}
			return nil
		}
		if eq := at(false); eq != nil {
			probes = append(probes, eq.probe)
			used++
			continue
		}
		if k := at(true); k != nil {
			rng = k.rng
			used++
		}
		break
	}
	if len(probes) == 0 && (rng == nil || !whole) || whole && used != len(keys) {
		return nil, 0, 0, false
	}
	segs, ok := p.segPKSegments(cur)
	if !ok {
		return nil, 0, 0, false
	}
	plans, enc := segColPlansFor(cur.tbl), p.encoding()
	if o = segPKOrderOnceWorth(segs, key, plans, enc, weigh); o == nil {
		return nil, 0, 0, false
	}
	val := func(i, k int) Value {
		e := o.ord[i]
		s, r := o.segs[e>>32], int(uint32(e))
		if o.ints != nil {
			return Value{Typ: Int, I: o.ints[k][e>>32][r]}
		}
		return segColumnValue(plans, s, r, min(s.Width(r), len(plans)), s.Rowid(r), key.cols[k])
	}
	// at compares the i-th row's leading columns with the probes, in the
	// order's direction.
	at := func(i int) int {
		for k, probe := range probes {
			var c int
			if o.ints != nil && probe.Typ == Int {
				e := o.ord[i]
				c = cmp.Compare(o.ints[k][e>>32][uint32(e)], probe.I)
			} else {
				c = compareValuesCollatedEnc(val(i, k), probe, key.colls[k], enc)
			}
			if c != 0 {
				if key.desc[k] {
					return -c
				}
				return c
			}
		}
		return 0
	}
	lo, hi = 0, o.n
	if len(probes) > 0 {
		lo = sort.Search(o.n, func(i int) bool { return at(i) >= 0 })
		// The whole key names one row at most; the run is searched for
		// otherwise.
		if hi = min(lo+1, o.n); len(probes) < len(key.cols) || hi < o.n && at(hi) == 0 {
			// A run is mostly short: its end is looked for from its start, in
			// steps that grow, and not in the whole order again.
			from, to := lo, lo+1
			for to < o.n && at(to-1) <= 0 {
				from, to = to, to+2*(to-lo)
			}
			hi = from + sort.Search(min(to, o.n)-from, func(i int) bool { return at(from+i) > 0 })
		} else if lo < hi && at(lo) != 0 {
			hi = lo
		}
	}
	if rng != nil {
		// The run's rows are in the next column's order: those below the
		// range, NULLs among them, then those in it, then those above; the
		// other way round for a DESC column.
		k := len(probes)
		below := func(i int) bool {
			v := val(i, k)
			if v.Typ == Null || rng.lo.Typ == Null {
				return v.Typ == Null
			}
			c := compareValuesCollatedEnc(v, rng.lo, key.colls[k], enc)
			return c < 0 || c == 0 && !rng.loIncl
		}
		above := func(i int) bool {
			v := val(i, k)
			if v.Typ == Null || rng.hi.Typ == Null {
				return false
			}
			c := compareValuesCollatedEnc(v, rng.hi, key.colls[k], enc)
			return c > 0 || c == 0 && !rng.hiIncl
		}
		before, after := below, above
		if key.desc[k] {
			before, after = above, below
		}
		from := lo + sort.Search(hi-lo, func(i int) bool { return !before(lo + i) })
		hi = from + sort.Search(hi-from, func(i int) bool { return after(from + i) })
		lo = from
	}
	return o, lo, hi, true
}

// segPicked is the rows a seek of a WITHOUT ROWID table's PRIMARY KEY lists,
// for a columnar program to read in place of the whole table: o's order from
// lo up to hi. With no order it lists nothing: the seek is as narrow, and
// its table's order not yet sorted, so the program reads the table, and
// leaves the loop a sum it would have to gather the table for.
type segPicked struct {
	o      *segPKOrder
	lo, hi int
}

// segPickNarrow is how many rows of the table there must be to each one a
// seek lists for a columnar program to read the list: gathering a row costs
// several times what reading one in place does.
const segPickNarrow = 16

// segPKPick is the rows cur's seek of a PRIMARY KEY prefix lists, where they
// are few beside the table's: the rows the loop over cur would read, in its
// order, any others failing the loop's own test of the keys.
func (p *ReadOnlyPager) segPKPick(cur *vdbeCursor) *segPicked {
	if p == nil || cur == nil || cur.tbl == nil || !cur.idxSeekConfigured || !cur.pkList || cur.keyOrders || cur.ordering || cur.idxSeekOrder != nil {
		return nil
	}
	// A seek this narrow saves most of a walk of the table each time, so
	// sixteen of them are let sort the order.
	narrow := false
	weigh := func(n int) (int, bool) {
		est, ok := cur.seekEstimate()
		narrow = ok && est < n/(4*segPickNarrow)
		return n/256 + 1, narrow
	}
	o, lo, hi, ok := p.segPKSeekSpan(cur, true, weigh)
	if !ok {
		if narrow {
			return segPickUnsorted
		}
		return nil
	}
	if hi-lo >= o.n/segPickNarrow {
		return nil
	}
	return &segPicked{o: o, lo: lo, hi: hi}
}

var segPickUnsorted = &segPicked{}

// unlisted is p for the run that follows one p's list did not serve.
func (p *segPicked) unlisted() *segPicked {
	if p == nil {
		return nil
	}
	return segPickUnsorted
}

// segPKPickAhead is segPKPick for a guard that runs before its loop's seek
// hints, which start at pc and end at the loop's OpRewind: where they do no
// more than load constants and parameters and plan cursor c's index seek,
// they are run here, and the registers and the cursor left as they were for
// the loop to run them again.
func (m *vdbe) segPKPickAhead(insns []Instruction, pc int, cur *vdbeCursor, c int) *segPicked {
	if cur.tbl == nil || !cur.tbl.withoutRowid || !cur.pkList {
		return nil
	}
	end, hints := pc, false
	for ; end < len(insns) && insns[end].Op != OpRewind; end++ {
		switch in := &insns[end]; in.Op {
		case OpInteger, OpInt64, OpReal, OpString8, OpVariable:
		case OpSeekIndexHint:
			if in.P1 != c {
				return nil
			}
			hints = true
		default:
			return nil
		}
	}
	if !hints || end == len(insns) || insns[end].P1 != c {
		return nil
	}
	var kb [8]Value
	kept := kb[:0]
	configured, reseek := cur.idxSeekConfigured, cur.seekReseek
	ran := pc
	for ; ran < end; ran++ {
		in := &insns[ran]
		if in.Op == OpSeekIndexHint {
			if m.execSeekIndexHint(in) != nil {
				break
			}
			continue
		}
		kept = append(kept, m.regs[in.P2])
		switch in.Op {
		case OpInteger:
			m.regs[in.P2] = Value{Typ: Int, I: int64(in.P1)}
		case OpInt64:
			m.regs[in.P2] = Value{Typ: Int, I: in.P4.(int64)}
		case OpReal:
			m.regs[in.P2] = Value{Typ: Float, F: in.P4.(float64)}
		case OpString8:
			m.regs[in.P2] = string8Value(in.P4.(string))
		case OpVariable:
			m.regs[in.P2] = paramAt(m.params, in.P1)
		}
	}
	var pick *segPicked
	if ran == end {
		pick = cur.pager.segPKPick(cur)
	}
	for i := ran - 1; i >= pc; i-- {
		if in := &insns[i]; in.Op != OpSeekIndexHint {
			m.regs[in.P2] = kept[len(kept)-1]
			kept = kept[:len(kept)-1]
		}
	}
	cur.idxSeekConfigured, cur.seekReseek = configured, reseek
	return pick
}

// blocksFor lays the picked rows out for low as a delta's rows are, in the
// order's order; false for a program that reads other than clean INTEGER
// columns.
func (pk *segPicked) blocksFor(low *segLowered, ipkCol int) (*segDeltaSplit, bool) {
	if low.textVar != nil || len(low.blocks) > 0 || low.fAcc || low.distinctReal() || slices.Contains(low.textCol, true) || slices.Contains(low.realCol, true) || slices.Contains(low.keyCol, true) {
		return nil, false
	}
	n := pk.hi - pk.lo
	sp := &segDeltaSplit{blocks: make([][]int64, len(low.cols)), n: n}
	flat := make([]int64, n*len(low.cols))
	for i := range sp.blocks {
		sp.blocks[i] = flat[i*n : (i+1)*n : (i+1)*n]
	}
	from := make([][][]int64, len(pk.o.segs))
	for j, e := range pk.o.ord[pk.lo:pk.hi] {
		si, r := e>>32, int(uint32(e))
		if from[si] == nil {
			s := pk.o.segs[si]
			b, isRowid, ok := segProgColumns(s, low.cols, low.nullCol, ipkCol)
			if !ok || slices.Contains(isRowid, true) {
				return nil, false
			}
			for _, col := range b {
				if len(col) < s.nRows {
					return nil, false
				}
			}
			from[si] = b
		}
		for i, col := range from[si] {
			sp.blocks[i][j] = col[r]
		}
	}
	return sp, true
}
