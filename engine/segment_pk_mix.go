package engine

import (
	"cmp"
	"slices"
	"sort"
	"sync/atomic"
)

// segPKMixesServed counts the seeks segPKMixSeek positioned, for tests.
var segPKMixesServed atomic.Int64

// segPKMix is the rows of a WITHOUT ROWID table an equality on a prefix of its
// PRIMARY KEY selects, in the order of the rest of that key or its reverse: the
// segments' rows, a run of o, merged with the rows written since -- the log's
// and the session's own. They are listed as they are asked for (segKeyMerge),
// so "WHERE a = ? ORDER BY b DESC LIMIT 1" reads the rows it returns rather than
// building and sorting every row under a.
type segPKMix struct {
	cur    *vdbeCursor
	key    *autoIndexKey
	plans  []segColPlan
	enc    TextEncoding
	pinned int // the key's leading columns the seek pins
	rev    bool

	o *segPKOrder
	// lo up to hi is the run's places left, and gone the places in it of the
	// rows a later write replaced or removed, ascending.
	lo, hi int
	gone   []int32

	// logged is the log's rows left, in the key's order, but for those the
	// session has written over since (hidden).
	live   *deltaRows
	logged []deltaPKRow
	hidden map[int64]bool
	kbuf   []Value

	// own is the session's own rows, a heap in walk order.
	own []segMixRow
}

type segMixRow struct {
	rowid uint64
	vals  []Value
	key   []Value // its values in the key's columns
}

// deltaPKRun is the log's rows of one WITHOUT ROWID table in the order o is
// in, kept from one statement to the next: a commit adds the rows it wrote.
// Its slices are never changed in place, only appended to, so a walk that
// holds them is not moved by a later commit.
type deltaPKRun struct {
	live *deltaRows
	o    *segPKOrder
	rows []deltaPKRow
	gone []int32 // the places in o of the rows the log replaced or removed, ascending
	seen int     // how much of live.changed it holds
}

type deltaPKRow struct {
	rid int64
	ref uint64
}

// segPKMixSeek positions cur, whose index seek the statement wants in the order
// idxSeekOrder, on a segPKMix. false, having done nothing, where the seek and
// the order are not the two halves of the PRIMARY KEY, or the rows are not the
// segments' and a write's beside them.
func (p *ReadOnlyPager) segPKMixSeek(cur *vdbeCursor) bool {
	key, order := cur.tbl.pkOrderKey(), cur.idxSeekOrder
	if key == nil || order == nil || order.exprs != nil || order.multiOr != nil || cur.hasGeneratedCols() ||
		p == nil || p.segs == nil {
		return false
	}
	keys := append([]idxSeekKey{cur.firstSeekKey()}, cur.idxSeekMore...)
	for _, k := range keys {
		if k.set != nil || k.rng != nil || k.probe.Typ == Null {
			return false
		}
	}
	rev, ok := pkRestOrder(key, order, len(keys))
	if !ok {
		return false
	}
	// The rows' three layers: the segments, the log over them, and what the
	// session wrote since.
	src, root := p.segs, cur.tbl.root
	var own *rowStore
	if src.isLive(root) {
		rows, have, err := src.liveRows(root)
		if err != nil || !have || rows == nil || rows.seg == nil || rows.baseGone || rows.spill != nil ||
			rows.seg.rp == nil || rows.seg.rp.segs == nil || rows.seg.rp.segs.isLive(rows.seg.root) {
			return false
		}
		own, src, root = rows, rows.seg.rp.segs, rows.seg.root
	}
	segs, ok := segsWithRows(src.byRoot[root], len(cur.tbl.cols))
	if !ok {
		return false
	}
	weigh := func(n int) (int, bool) {
		if listed, ok := cur.seekEstimate(); ok {
			return listed, true
		}
		return n, true
	}
	o, lo, hi, ok := p.segPKSeekSpanOf(cur, segs, true, weigh)
	if !ok {
		return false
	}
	m := &segPKMix{cur: cur, key: key, plans: segColPlansFor(cur.tbl), enc: p.encoding(), pinned: len(keys), rev: rev, o: o, lo: lo, hi: hi}
	probes := make([]Value, m.pinned)
	for i, c := range key.cols[:m.pinned] {
		probes[i] = keys[slices.IndexFunc(keys, func(k idxSeekKey) bool { return k.col == c })].probe
	}
	m.addWrites(src, root, own, probes)
	left := m.hi - m.lo - len(m.gone) + len(m.logged) - len(m.hidden) + len(m.own)
	into := &cur.pointSrc
	base := segRowSource{list: true, listSegs: into.listSegs[:0], listRows: into.listRows[:0], listKeys: into.listKeys, listPerm: into.listPerm,
		listHits: into.listHits, cols: m.plans}
	if left > 0 {
		base.listMore = &segKeyMerge{mix: m, left: left, chunk: segPKMixFirst}
	}
	*into = base
	segPKMixesServed.Add(1)
	cur.seekGen = seekGens.Add(1)
	cur.rowids, cur.rows = cur.rowids[:0], cur.rows[:0]
	cur.segSrc, cur.segCur, cur.segSrcCols = into, nil, into.cols
	cur.streamErrPending = nil
	cur.pos, cur.rowidNull = -1, false
	return true
}

// segPKMixFirst is the rows a mix lists first: a LIMIT 1 asks for one.
const segPKMixFirst = 4

// pkRestOrder reports whether order, for rows that agree on key's first pinned
// columns, is the order of the rest of key, or its reverse (rev). The rest is
// asked for whole: with no two rows equal on it, no tie is left to break.
func pkRestOrder(key, order *autoIndexKey, pinned int) (rev, ok bool) {
	if pinned > len(key.cols) || len(order.colls) != len(order.cols) || len(order.desc) != len(order.cols) {
		return false, false
	}
	same, flipped := true, true
	k := pinned
	for i, c := range order.cols {
		if k == len(key.cols) {
			break // every row is told apart already
		}
		if at := slices.Index(key.cols[:pinned], c); at >= 0 {
			if !equalFoldName(effectiveCollation(order.colls[i]), effectiveCollation(key.colls[at])) {
				return false, false
			}
			continue
		}
		if c != key.cols[k] || !equalFoldName(effectiveCollation(order.colls[i]), effectiveCollation(key.colls[k])) {
			return false, false
		}
		same, flipped = same && order.desc[i] == key.desc[k], flipped && order.desc[i] != key.desc[k]
		k++
	}
	return !same, k == len(key.cols) && (same || flipped)
}

// place is where in o the row of rowid is, -1 where it is in none of its
// segments.
func (o *segPKOrder) place(rowid uint64) int {
	for si, s := range o.segs {
		if int64(rowid) < int64(s.Rowid(0)) || int64(rowid) > int64(s.Rowid(s.nRows-1)) {
			continue
		}
		if r := sort.Search(s.nRows, func(i int) bool { return int64(s.Rowid(i)) >= int64(rowid) }); r < s.nRows && s.Rowid(r) == rowid {
			return int(o.ranks()[si][r])
		}
	}
	return -1
}

// comparePK orders two rows by their values in key's columns from from on.
func comparePK(key *autoIndexKey, enc TextEncoding, from int, a, b func(k int) Value) int {
	for k := from; k < len(key.cols); k++ {
		if c := compareValuesCollatedEnc(a(k), b(k), key.colls[k], enc); c != 0 {
			if key.desc[k] {
				return -c
			}
			return c
		}
	}
	return 0
}

// keyMask is the columns of a record that hold key.
func keyMask(key *autoIndexKey) columnMask {
	var cols columnMask
	for _, c := range key.cols {
		cols = cols.with(c)
	}
	return cols
}

// pkRun is table ti's log rows in the order of o, whose key is key.
func (st *segDeltaState) pkRun(ti int, o *segPKOrder, key *autoIndexKey, enc TextEncoding) deltaPKRun {
	st.posMu.Lock()
	defer st.posMu.Unlock()
	live := st.live[ti]
	r := st.pkRuns[ti]
	var changed []int64
	switch {
	case r == nil || r.live != live || r.o != o || live == nil || len(live.changed)-r.seen > len(r.rows)/4+64:
		r = &deltaPKRun{live: live, o: o}
		for rid := range live.keys() {
			changed = append(changed, rid)
		}
		for rid := range st.dead[ti] {
			changed = append(changed, rid)
		}
		if live != nil {
			live.indexed = true
			if st.pkRuns == nil {
				st.pkRuns = map[int]*deltaPKRun{}
			}
			st.pkRuns[ti] = r
		}
	case len(live.changed) == r.seen:
		return *r
	default:
		changed = slices.Clone(live.changed[r.seen:])
		slices.Sort(changed)
		changed = slices.Compact(changed)
		if live.rewrote > r.seen {
			kept := make([]deltaPKRow, 0, len(r.rows))
			for _, x := range r.rows {
				if _, was := slices.BinarySearch(changed, x.rid); !was {
					kept = append(kept, x)
				}
			}
			r.rows = kept
		}
	}
	type added struct {
		deltaPKRow
		key []Value
	}
	var add []added
	var gone []int32
	cols := keyMask(key)
	for _, rid := range changed {
		if at := o.place(uint64(rid)); at >= 0 {
			gone = append(gone, int32(at))
		}
		if live.has(rid) {
			ref := live.at[rid]
			add = append(add, added{deltaPKRow{rid, ref}, live.decode(ref, nil, cols)})
		}
	}
	byKey := func(a, b []Value) int {
		return comparePK(key, enc, 0, func(k int) Value { return a[key.cols[k]] }, func(k int) Value { return b[key.cols[k]] })
	}
	slices.SortFunc(add, func(a, b added) int { return byKey(a.key, b.key) })
	var buf []Value
	if n := len(r.rows); n > 0 && len(add) > 0 {
		buf = live.decode(r.rows[n-1].ref, buf, cols)
		if byKey(add[0].key, buf) < 0 {
			// Not all past the end: each goes to its place, in a new slice.
			rows, from := make([]deltaPKRow, 0, n+len(add)), 0
			for _, x := range add {
				to := from + sort.Search(n-from, func(i int) bool {
					buf = live.decode(r.rows[from+i].ref, buf, cols)
					return byKey(buf, x.key) > 0
				})
				rows = append(append(rows, r.rows[from:to]...), x.deltaPKRow)
				from = to
			}
			r.rows, add = append(rows, r.rows[from:]...), nil
		}
	}
	for _, x := range add {
		r.rows = append(r.rows, x.deltaPKRow)
	}
	r.gone = mergePlaces(r.gone, gone)
	if live != nil {
		r.seen = len(live.changed)
	}
	return *r
}

// mergePlaces is a, ascending, with b's places, each once. a is not changed.
func mergePlaces(a, b []int32) []int32 {
	b = slices.DeleteFunc(b, func(at int32) bool { _, in := slices.BinarySearch(a, at); return in })
	if len(b) == 0 {
		return a
	}
	out := slices.Concat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}

// addWrites takes in the rows written since the segments: which of the run's
// they replaced or removed, and which of them the seek selects.
func (m *segPKMix) addWrites(src *segSource, root uint32, own *rowStore, probes []Value) {
	cols := keyMask(m.key)
	// against is how vals' leading key columns compare with the probes.
	against := func(vals []Value) int {
		for i, probe := range probes {
			if c := compareValuesCollatedEnc(vals[m.key.cols[i]], probe, m.key.colls[i], m.enc); c != 0 {
				if m.key.desc[i] {
					return -c
				}
				return c
			}
		}
		return 0
	}
	if ti, known := src.tableOf[root]; known && src.delta != nil && !src.delta.emptyFor(ti) {
		r := src.delta.pkRun(ti, m.o, m.key, m.enc)
		m.live = r.live
		find := func(past int) int {
			return sort.Search(len(r.rows), func(i int) bool {
				m.kbuf = m.live.decode(r.rows[i].ref, m.kbuf, cols)
				return against(m.kbuf) >= past
			})
		}
		m.logged = r.rows[find(0):find(1)]
		lo, _ := slices.BinarySearch(r.gone, int32(m.lo))
		hi, _ := slices.BinarySearch(r.gone, int32(m.hi))
		m.gone = r.gone[lo:hi]
	}
	if own == nil || len(own.m)+len(own.gone) == 0 {
		return
	}
	var gone []int32
	over := func(rid uint64) {
		if at := m.o.place(rid); at >= m.lo && at < m.hi {
			gone = append(gone, int32(at))
		}
		if m.live.has(int64(rid)) {
			m.kbuf = m.live.decode(m.live.at[int64(rid)], m.kbuf, cols)
			if against(m.kbuf) == 0 {
				if m.hidden == nil {
					m.hidden = map[int64]bool{}
				}
				m.hidden[int64(rid)] = true
			}
		}
	}
	for rid := range own.gone {
		over(rid)
	}
	for rid, vals := range own.m {
		over(rid)
		if against(vals) != 0 {
			continue
		}
		key := make([]Value, len(m.key.cols))
		for i, c := range m.key.cols {
			key[i] = vals[c]
		}
		m.own = append(m.own, segMixRow{rowid: rid, vals: vals, key: key})
	}
	m.gone = mergePlaces(m.gone, gone)
	for i := len(m.own)/2 - 1; i >= 0; i-- {
		m.down(i)
	}
}

// before reports whether the walk meets the row whose key a reads before b's.
func (m *segPKMix) before(a, b func(k int) Value) bool {
	c := comparePK(m.key, m.enc, m.pinned, a, b)
	return c != 0 && (c < 0) != m.rev
}

func (r *segMixRow) at(k int) Value { return r.key[k] }

func (m *segPKMix) down(i int) {
	for {
		c := 2*i + 1
		if c >= len(m.own) {
			return
		}
		if c+1 < len(m.own) && m.before(m.own[c+1].at, m.own[c].at) {
			c++
		}
		if !m.before(m.own[c].at, m.own[i].at) {
			return
		}
		m.own[c], m.own[i] = m.own[i], m.own[c]
		i = c
	}
}

// segMixPick is a row the walk took: a place in o, or with at -1 one of the
// log's, or with vals one of the session's.
type segMixPick struct {
	at    int
	rowid uint64
	ref   uint64
	vals  []Value
}

// next is the walk's next row. The caller asks for no more than there are.
func (m *segPKMix) next() segMixPick {
	at := -1
	for m.lo < m.hi {
		if m.rev {
			if n := len(m.gone); n > 0 && int(m.gone[n-1]) == m.hi-1 {
				m.gone, m.hi = m.gone[:n-1], m.hi-1
				continue
			}
			at = m.hi - 1
		} else {
			if len(m.gone) > 0 && int(m.gone[0]) == m.lo {
				m.gone, m.lo = m.gone[1:], m.lo+1
				continue
			}
			at = m.lo
		}
		break
	}
	var logged *deltaPKRow
	for len(m.logged) > 0 {
		logged = &m.logged[0]
		if m.rev {
			logged = &m.logged[len(m.logged)-1]
		}
		if !m.hidden[logged.rid] {
			break
		}
		m.dropLogged()
		logged = nil
	}
	const (
		none = iota
		base
		log
		own
	)
	from, first := none, func(int) Value { return Value{} }
	take := func(kind int, key func(k int) Value) {
		if from == none || m.before(key, first) {
			from, first = kind, key
		}
	}
	if at >= 0 {
		take(base, func(k int) Value { return m.o.keyAt(at, k, m.key, m.plans) })
	}
	if logged != nil {
		m.kbuf = m.live.decode(logged.ref, m.kbuf, keyMask(m.key))
		take(log, func(k int) Value { return m.kbuf[m.key.cols[k]] })
	}
	if len(m.own) > 0 {
		take(own, m.own[0].at)
	}
	switch from {
	case log:
		p := segMixPick{at: -1, rowid: uint64(logged.rid), ref: logged.ref}
		m.dropLogged()
		return p
	case own:
		p := segMixPick{at: -1, rowid: m.own[0].rowid, vals: m.own[0].vals}
		n := len(m.own) - 1
		m.own[0] = m.own[n]
		m.own = m.own[:n]
		m.down(0)
		return p
	}
	if m.rev {
		m.hi--
	} else {
		m.lo++
	}
	return segMixPick{at: at}
}

func (m *segPKMix) dropLogged() {
	if m.rev {
		m.logged = m.logged[:len(m.logged)-1]
	} else {
		m.logged = m.logged[1:]
	}
}

// fill lists the next n rows in src. The later rows among them are put in a
// segment of their own, which is what a list names its rows by. false, with the
// cursor's streamErrPending set, where they do not fit one.
func (m *segPKMix) fill(src *segRowSource, n int) bool {
	type pick struct {
		segMixPick
		to int
	}
	var picks []pick
	for range n {
		p := m.next()
		if p.at >= 0 {
			e := m.o.ord[p.at]
			src.listSegs, src.listRows = append(src.listSegs, m.o.segs[e>>32]), append(src.listRows, int(uint32(e)))
			continue
		}
		picks = append(picks, pick{p, len(src.listRows)})
		src.listSegs, src.listRows = append(src.listSegs, nil), append(src.listRows, 0)
	}
	if len(picks) == 0 {
		return true
	}
	slices.SortFunc(picks, func(a, b pick) int { return cmp.Compare(int64(a.rowid), int64(b.rowid)) })
	cols := m.cur.tbl.cols
	rowids, rows := make([]uint64, len(picks)), make([][]Value, len(picks))
	for i, k := range picks {
		vals := k.vals
		if vals == nil {
			vals = m.live.decode(k.ref, nil, allColumns)
		}
		rowids[i], rows[i] = k.rowid, padStoredRow(cols, vals)
	}
	raw, err := buildSegmentWith(nil, cols, rowids, rows, false)
	var sg *segment
	if err == nil {
		sg, err = openSegment(raw)
	}
	if err != nil {
		m.cur.streamErrPending = err
		return false
	}
	for i, k := range picks {
		src.listSegs[k.to], src.listRows[k.to] = sg, i
	}
	return true
}
