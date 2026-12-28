package engine

import (
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
	"sort"
	"sync/atomic"
)

// segRangeSeeksServed counts the range seeks the segments answered, for tests.
var segRangeSeeksServed atomic.Int64

// A range on an indexed column ("x > 5", "x BETWEEN 2 AND 9") is answered
// from each segment's column index, whose values are sorted: the rows between
// the bounds' two places in it. Only an index over INTEGERs or REALs, with
// numeric bounds, is asked; anything else leaves the scan to decide. Like an
// equality seek, a range only prunes: every row it yields is tested again.

// idxSeekRange is a range seek key's bounds, each coerced to the comparison's
// affinity: a NULL bound is none, and incl whether a value equal to the bound
// is in the range.
type idxSeekRange struct {
	lo, hi         Value
	loIncl, hiIncl bool
}

// numeric reports whether every bound r has is a number, which the INTEGER
// and REAL indexes order values against.
func (r idxSeekRange) numeric() bool {
	num := func(v Value) bool { return v.Typ == Null || v.Typ == Int || v.Typ == Float && !math.IsNaN(v.F) }
	return num(r.lo) && num(r.hi) && (r.lo.Typ != Null || r.hi.Typ != Null)
}

// notNull reports whether r is "x IS NOT NULL"'s range (notNullBound): every
// value but NULL.
func (r idxSeekRange) notNull() bool {
	return r.lo.Typ == Float && math.IsInf(r.lo.F, -1) && r.loIncl && r.hi.Typ == Null
}

// below reports whether v is below the range's lower bound, and above whether
// it is past its upper one, for a numeric v.
func (r idxSeekRange) below(v Value) bool {
	if r.lo.Typ == Null {
		return false
	}
	c := compareNumeric(v, r.lo)
	return c < 0 || c == 0 && !r.loIncl
}

func (r idxSeekRange) above(v Value) bool {
	if r.hi.Typ == Null {
		return false
	}
	c := compareNumeric(v, r.hi)
	return c > 0 || c == 0 && !r.hiIncl
}

// rangeSpan is the index's values in r, as the posting positions from..to;
// false for an index over neither INTEGERs nor REALs.
func (x *segDiskIndex) rangeSpan(r idxSeekRange) (from, to uint32, ok bool) {
	lo, hi, ok := x.rangeVals(r)
	if !ok {
		return 0, 0, false
	}
	return x.start(lo), x.start(hi), true
}

// rangeVals is rangeSpan as the value positions lo..hi.
func (x *segDiskIndex) rangeVals(r idxSeekRange) (lo, hi int, ok bool) {
	var at func(i int) Value
	switch x.codec {
	case segIdxCodecPostings:
		at = func(i int) Value { return Value{Typ: Int, I: x.valueAt(i)} }
	case segIdxCodecFloat:
		at = func(i int) Value { return Value{Typ: Float, F: math.Float64frombits(uint64(x.valueAt(i)))} }
	default:
		return 0, 0, false
	}
	lo = sort.Search(x.nVals, func(i int) bool { return !r.below(at(i)) })
	hi = lo + sort.Search(x.nVals-lo, func(i int) bool { return r.above(at(lo + i)) })
	return lo, hi, true
}

// postAt is the row position at posting p, for an index whose postings are
// four bytes (every codec but segIdxCodecBytesPerm).
func (x *segDiskIndex) postAt(p uint32) uint32 { return binary.LittleEndian.Uint32(x.posts[p*4:]) }

// segRangeRows is the row positions of this segment holding a value of col in
// r: the index's, in value order, then those of another storage class r does
// not exclude, which the seek tests again. false when col has no index over
// INTEGERs or REALs. A NULL is in neither. They are appended to dst, the
// other class's from dst[idx:].
func (s *segment) segRangeRows(col int, r idxSeekRange, dst []int32) (out []int32, idx int, ok bool) {
	s.eqMu.Lock()
	x, exc, ok := s.seekIndexFor(col)
	s.eqMu.Unlock()
	if !ok {
		return dst, 0, false
	}
	from, to, ok := x.rangeSpan(r)
	if !ok {
		return dst, 0, false
	}
	out = slices.Grow(dst, int(to-from)+len(exc))
	for p := from; p < to; p++ {
		out = append(out, int32(x.postAt(p)))
	}
	idx = len(out)
	for _, i := range exc {
		if !r.excludes(s.Value(col, int(i))) {
			out = append(out, i)
		}
	}
	return out, idx, true
}

// segRangeCount is how many rows segRangeRows would answer, at most.
func (s *segment) segRangeCount(col int, r idxSeekRange) (int, bool) {
	s.eqMu.Lock()
	x, exc, ok := s.seekIndexFor(col)
	s.eqMu.Unlock()
	if !ok {
		return 0, false
	}
	from, to, ok := x.rangeSpan(r)
	return int(to-from) + len(exc), ok
}

// A count or sum under bounds on one indexed column is answered from s's
// index as C SQLite answers it from its own: the values between the bounds'
// places, each with its rows, and the rows of another storage class, which
// are tested. No other row is read.

// segIndexAggsServed counts the segments those answered, for tests.
var segIndexAggsServed atomic.Int64

// seekRange is p as an index range; false for an operator or bound an index
// over numbers cannot answer.
func (p segPred) seekRange() (idxSeekRange, bool) {
	if p.Val.Typ != Int && (p.Val.Typ != Float || math.IsNaN(p.Val.F)) {
		return idxSeekRange{}, false
	}
	none := Value{Typ: Null}
	switch p.Op {
	case segGT:
		return idxSeekRange{lo: p.Val, hi: none}, true
	case segGE:
		return idxSeekRange{lo: p.Val, hi: none, loIncl: true}, true
	case segLT:
		return idxSeekRange{lo: none, hi: p.Val}, true
	case segLE:
		return idxSeekRange{lo: none, hi: p.Val, hiIncl: true}, true
	case segEQ:
		return idxSeekRange{lo: p.Val, hi: p.Val, loIncl: true, hiIncl: true}, true
	}
	return idxSeekRange{}, false
}

// segPredsSpan is s's index over the one column every pred bounds, the value
// positions lo..hi they all admit, and the rows of another storage class it
// leaves out. false where a pred is not a numeric bound on that column, the
// column is the rowid's or generated, or s has no index over its numbers.
func (s *segment) segPredsSpan(preds []segPred, cols []columnInfo, ipk int) (x *segDiskIndex, lo, hi int, exc []int32, ok bool) {
	if len(preds) == 0 {
		return nil, 0, 0, nil, false
	}
	col := preds[0].Col
	if col == ipk || col < 0 || col >= len(cols) || cols[col].IsGenerated() {
		return nil, 0, 0, nil, false
	}
	s.eqMu.Lock()
	x, exc, ok = s.seekIndexFor(col)
	s.eqMu.Unlock()
	if !ok {
		return nil, 0, 0, nil, false
	}
	lo, hi = 0, x.nVals
	for _, p := range preds {
		r, ok := p.seekRange()
		if p.Col != col || !ok {
			return nil, 0, 0, nil, false
		}
		l, h, ok := x.rangeVals(r)
		if !ok {
			return nil, 0, 0, nil, false
		}
		lo, hi = max(lo, l), min(hi, h)
	}
	return x, lo, max(lo, hi), exc, true
}

// segPredsKeep reports whether row i's value of the column preds bound passes
// them all, as segApplyPred decides.
func segPredsKeep(s *segment, preds []segPred, i int) bool {
	v := s.Value(preds[0].Col, i)
	if v.Typ == Null {
		return false
	}
	for _, p := range preds {
		if !p.Op.satisfied(compareValues(v, p.Val)) {
			return false
		}
	}
	return true
}

// segIndexCount is segFilterCount answered from s's index (segPredsSpan).
func (s *segment) segIndexCount(preds []segPred, cols []columnInfo, ipk int) (int, bool) {
	x, lo, hi, exc, ok := s.segPredsSpan(preds, cols, ipk)
	if !ok {
		return 0, false
	}
	n := int(x.start(hi) - x.start(lo))
	for _, i := range exc {
		if segPredsKeep(s, preds, int(i)) {
			n++
		}
	}
	segIndexAggsServed.Add(1)
	return n, true
}

// segIndexSumOwn is s's sum of the column preds bound over the rows they
// keep, kept as segSumAdd keeps it, from an index whose values are that
// column's INTEGERs: each value times its rows.
func (s *segment) segIndexSumOwn(preds []segPred, cols []columnInfo, ipk int) (sum int64, abs uint64, matched, approx int, ok bool) {
	x, lo, hi, exc, ok := s.segPredsSpan(preds, cols, ipk)
	if !ok || x.codec != segIdxCodecPostings || s.cols[preds[0].Col].phys != PhysInt64 {
		return 0, 0, 0, 0, false
	}
	for i := lo; i < hi; i++ {
		v, n := x.valueAt(i), x.start(i+1)-x.start(i)
		u := uint64(v)
		if v < 0 {
			u = -u
		}
		top, add := bits.Mul64(u, uint64(n))
		if top != 0 || abs+add < abs || abs+add > math.MaxInt64 {
			return 0, 0, 0, 0, false
		}
		abs += add
		sum += v * int64(n)
		matched += int(n)
	}
	for _, i := range exc {
		if !segPredsKeep(s, preds, int(i)) {
			continue
		}
		if !segSumAdd(s.Value(preds[0].Col, int(i)), &sum, &abs, &approx) {
			return 0, 0, 0, 0, false
		}
		matched++
	}
	segIndexAggsServed.Add(1)
	return sum, abs, matched, approx, true
}

// segIndexEach calls take for each row of s preds keep, from its index
// (segPredsSpan), where they are at most a ratio-th of s: false, having called
// nothing, where they are more. It reports what the takes did.
func (s *segment) segIndexEach(preds []segPred, cols []columnInfo, ipk, ratio int, take func(i int) bool) (served, ok bool) {
	x, lo, hi, exc, found := s.segPredsSpan(preds, cols, ipk)
	if !found {
		return false, false
	}
	from, to := x.start(lo), x.start(hi)
	if int(to-from)+len(exc) > s.nRows/ratio {
		return false, false
	}
	segIndexAggsServed.Add(1)
	for p := from; p < to; p++ {
		if !take(int(x.postAt(p))) {
			return true, false
		}
	}
	for _, i := range exc {
		if segPredsKeep(s, preds, int(i)) && !take(int(i)) {
			return true, false
		}
	}
	return true, true
}

// segIndexEachRatio is the largest share of a segment, as 1/n, whose rows
// segIndexEach reads one by one rather than a pass over them all, where the
// pass can answer.
const segIndexEachRatio = 16

// seekIndexRangeRowids is seekIndexRowids for a range: the rows of every
// segment whose value of col lies in r, and every row of the log, or of the
// session's store over them, whose value might, ascending. false when a
// segment cannot answer or a bound is not a number: the scan decides.
func (src *segSource) seekIndexRangeRowids(rootPage uint32, col int, r idxSeekRange) ([]int64, bool) {
	if !r.numeric() {
		return nil, false
	}
	rows, live, err := src.liveRows(rootPage)
	if err != nil {
		return nil, false
	}
	if live {
		return rows.snapshotRangeRowids(col, r)
	}
	segs, ok := src.byRoot[rootPage]
	if !ok {
		return nil, false
	}
	out, ok := segRangeRowids(segs, col, r)
	if !ok {
		return nil, false
	}
	return src.withDeltaRange(rootPage, out, col, r), true
}

// snapshotRangeRowids is snapshotIndexRowids for a range: the store's base
// segments' rows in r, the base's log rows, and every row the store has
// written whose value might lie in r.
func (s *rowStore) snapshotRangeRowids(col int, r idxSeekRange) ([]int64, bool) {
	if s == nil || s.seg == nil || s.spill != nil || s.seg.rp == nil || s.seg.rp.segs == nil {
		return nil, false
	}
	base := s.seg.rp.segs
	segs, ok := base.byRoot[s.seg.root]
	if !ok {
		return nil, false
	}
	out, ok := segRangeRowids(segs, col, r)
	if !ok {
		return nil, false
	}
	s.snapWork += len(s.m)
	for rid, vals := range s.m {
		if col >= len(vals) || !r.excludes(vals[col]) {
			out = append(out, int64(rid))
		}
	}
	return base.withDeltaRange(s.seg.root, out, col, r), true
}

// segRangeRowids is the rowids of segs' rows whose value of col lies in r;
// false when one of them cannot answer.
func segRangeRowids(segs []*segment, col int, r idxSeekRange) ([]int64, bool) {
	var out []int64
	for _, sg := range segs {
		if col < 0 || col >= len(sg.cols) {
			return nil, false
		}
		pos, _, ok := sg.segRangeRows(col, r, nil)
		if !ok {
			return nil, false
		}
		out = slices.Grow(out, len(pos))
		for _, i := range pos {
			out = append(out, int64(sg.Rowid(int(i))))
		}
	}
	return out, true
}

// withDeltaRange is withDeltaRowids for a range: rowids with every row of the
// log whose value might lie in r, ascending and distinct.
func (src *segSource) withDeltaRange(rootPage uint32, rowids []int64, col int, r idxSeekRange) []int64 {
	if src.delta != nil {
		if ti, known := src.tableOf[rootPage]; known {
			src.delta.live[ti].each(columnMask(0).with(col), func(rid int64, vals []Value) bool {
				if col >= len(vals) || !r.excludes(vals[col]) {
					rowids = append(rowids, rid)
				}
				return true
			})
		}
	}
	slices.Sort(rowids)
	segRangeSeeksServed.Add(1)
	return slices.Compact(rowids)
}

// excludes reports that no comparison r stands for can be true of v: a NULL,
// or a number outside it. A TEXT or BLOB value compares above every number,
// so it is kept for the loop to test.
func (r idxSeekRange) excludes(v Value) bool {
	switch v.Typ {
	case Null:
		return true
	case Int, Float:
		return r.below(v) || r.above(v)
	}
	return false
}

// seekIndexRangeEstimate is seekIndexEstimate for a range: the rows of the
// segments in r, those under the session's store when it holds the table.
func (src *segSource) seekIndexRangeEstimate(rootPage uint32, col int, r idxSeekRange) (n, total int, ok bool) {
	if !r.numeric() {
		return 0, 0, false
	}
	rows, live, err := src.liveRows(rootPage)
	if err != nil {
		return 0, 0, false
	}
	segs, ok := src.byRoot[rootPage]
	if live {
		if rows.seg == nil || rows.seg.rp == nil || rows.seg.rp.segs == nil {
			return 0, 0, false
		}
		segs, ok = rows.seg.rp.segs.byRoot[rows.seg.root]
		total = len(rows.m)
	}
	if !ok {
		return 0, 0, false
	}
	for _, sg := range segs {
		c, ok := sg.segRangeCount(col, r)
		if !ok {
			return 0, 0, false
		}
		n += c
		total += sg.nRows
	}
	return n, total, true
}
