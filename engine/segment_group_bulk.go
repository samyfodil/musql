package engine

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
	"sort"
	"sync/atomic"

	"github.com/samyfodil/musql/internal/jit"
)

// segGroupBulkHits counts statements the bulk path answered, for tests.
var segGroupBulkHits atomic.Int64

// segGroupRunsHits counts those whose groups were made in key order
// (segGroupRuns), for tests.
var segGroupRunsHits atomic.Int64

// segGroupRadixHits counts those whose segments' rows were put in key order
// as one (segGroupRunsRadix), for tests.
var segGroupRadixHits atomic.Int64

// segGroupDirectHits counts those whose groups were written straight into a
// dense aggregate (segGroupDenseForms), for tests.
var segGroupDirectHits atomic.Int64

// segGroupFlatHits counts walks whose segments were summed together into one
// set of flat arrays (segGroupDenseFlat over every segment), for tests.
var segGroupFlatHits atomic.Int64

// Block-at-a-time GROUP BY, for the shape most grouped queries have: one
// INTEGER key and count(*), count(col), sum(col), min(col) and max(col) over
// INTEGER columns.
//
// segHashAggWalk steps every row through hashAggStepRow, which hashes the key
// and runs the accumulator machinery once per row -- the time DuckDB was
// winning by 4x. Here the groups are summed straight off the []int64 blocks
// first, and then each group is stepped ONCE, through that same
// hashAggStepRow, with its LAST row: the bucket, its key and every per-group
// field the drain reads are created by the shared code exactly as before. The
// other n-1 rows are then added to the accumulators directly.
//
// That addition is exact only for what is checked below:
//   - count(*) and count(col) over a column with no NULLs add n-1;
//   - sum(col) over integers adds the rest of the integer sum, and is used
//     only when the group's sum of |v| fits in an int64, so no partial sum in
//     ANY order overflows -- sumStep's overflow latch never fires either way;
//   - min(col) and max(col) take the group's extreme. Two integers that compare
//     equal are identical, so which of a tie arrived first cannot show;
//   - group_concat(col) and group_concat(col, <literal>) take the group's
//     whole text, concatenated from the column in the scan's order
//     (segGroupCats): the argument may be of any class, NULLs among them;
//   - no DISTINCT, FILTER, ORDER BY inside the call, order-strict
//     accumulator or anchor certificate: each of those reads the rows
//     individually.
//
// A min()/max() also raises a census (aggPlan.magnet) that picks the row a
// bare column reads. The recognizer admits only plans with no bare column and
// no HAVING (aggPlanReadsOnlyLoweredColsExceptOrder), so nothing reads that
// row; the census sites are stepped with the last row and given the extreme
// like any other min/max.
// Anything else, and any table with rows pending in the delta, returns false
// before touching state, and the row walk runs as it always has.

// segGroupBulkMaxDense is the widest key range summed into flat arrays rather
// than a map.
const segGroupBulkMaxDense = 1 << 16

type segGroupAcc struct {
	n       int64
	sums    []int64  // per argument column
	abs     []uint64 // per argument column: sum of |v|, the overflow guard
	mins    []int64  // per argument column
	maxs    []int64
	lastSeg int
	lastRow int
	// firstSeg, firstRow is the group's first row, which its bare columns
	// read when there is no min()/max() census (segGroupPlan.bare).
	firstSeg int
	firstRow int
	// firstRank is that row's place in the scan's order where it is not the
	// segments' own (segGroupPK.ranks), negated for the reverse.
	firstRank int32
	// ext is the extreme a min() or max() census reads at firstRow, when the
	// bare columns' row is its first (segGroupPlan.magnet).
	ext int64
	// lastDelta is the argument values of the group's last row when that row is
	// a delta row (the walk steps the log's rows after every segment's, so a
	// group with any is last-stepped on one); nil when it is lastSeg/lastRow.
	lastDelta []int64
}

// segGroupSlab carves groups' argument arrays out of chunks, so a group costs
// no allocation of its own.
type segGroupSlab struct {
	ints  []int64
	uints []uint64
}

// take gives g its na-long arrays, the minimums and maximums at their identity.
func (sl *segGroupSlab) take(g *segGroupAcc, na int) {
	if len(sl.ints) < 3*na {
		sl.ints = make([]int64, 3*na*segGroupSlabGroups)
		sl.uints = make([]uint64, na*segGroupSlabGroups)
	}
	g.sums, g.mins, g.maxs = sl.ints[:na:na], sl.ints[na:2*na:2*na], sl.ints[2*na:3*na:3*na]
	g.abs = sl.uints[:na:na]
	sl.ints, sl.uints = sl.ints[3*na:], sl.uints[na:]
	for a := range na {
		g.mins[a], g.maxs[a] = math.MaxInt64, math.MinInt64
	}
}

// segGroupSlabGroups is how many groups a slab chunk holds.
const segGroupSlabGroups = 256

// segGroupTable is the groups segGroupBulk sums, by key: a dense key range
// finds a group through idx (at key-lo, one past its index in accs; 0 for
// none), any other through m. The groups sit in one array, so a wide key
// range with few groups costs four bytes a key, none of which the collector
// scans. A sorted table (segGroupRuns) has neither: its groups are in key
// order, none is added to it, and it keeps them in runs and flat statistics
// rather than accs.
type segGroupTable struct {
	lo     int64
	idx    []int32
	m      map[int64]int32
	accs   []segGroupAcc
	keys   []int64 // each group's key, parallel to accs
	sorted bool
	runs   []segGroupRun
	na     int
	stats  []int64  // per group, its na sums, then minimums, then maximums
	abs    []uint64 // per group, its na sums of |v|
	// part, when set, is a sorted table's groups, carried across windows
	// (segGroupCarry), in place of runs, stats and abs.
	part *segGroupPart
}

// segGroupRun is a sorted table's group: its row count, and its first and
// last rows in the scan's order.
type segGroupRun struct {
	n                                    int64
	firstSeg, firstRow, lastSeg, lastRow int32
}

func newSegGroupTable(dense bool, lo, hi int64) *segGroupTable {
	if dense {
		return &segGroupTable{lo: lo, idx: make([]int32, hi-lo+1)}
	}
	return &segGroupTable{m: map[int64]int32{}}
}

// at is key k's group, made empty when there is none. The pointer holds until
// the next group is made.
func (t *segGroupTable) at(k int64) *segGroupAcc {
	var j int32
	if t.idx != nil {
		j = t.idx[k-t.lo]
	} else {
		j = t.m[k]
	}
	if j == 0 {
		t.accs = append(t.accs, segGroupAcc{})
		t.keys = append(t.keys, k)
		j = int32(len(t.accs))
		if t.idx != nil {
			t.idx[k-t.lo] = j
		} else {
			t.m[k] = j
		}
	}
	return &t.accs[j-1]
}

// find is key k's place in accs, a key that has a group.
func (t *segGroupTable) find(k int64) int {
	if t.sorted {
		if i, ok := slices.BinarySearch(t.keys, k); ok {
			return i
		}
		return -1
	}
	if t.idx != nil {
		return int(t.idx[k-t.lo]) - 1
	}
	return int(t.m[k]) - 1
}

// each calls f on every group with its key, in key order when dense, until f
// reports false.
func (t *segGroupTable) each(f func(k int64, g *segGroupAcc) bool) bool {
	if t.sorted {
		return t.eachMade(f)
	}
	if t.idx != nil {
		for i, j := range t.idx {
			if j != 0 && !f(t.lo+int64(i), &t.accs[j-1]) {
				return false
			}
		}
		return true
	}
	for k, j := range t.m {
		if !f(k, &t.accs[j-1]) {
			return false
		}
	}
	return true
}

// eachMade is each in the order the groups were made, which reads only them
// rather than the whole key range.
func (t *segGroupTable) eachMade(f func(k int64, g *segGroupAcc) bool) bool {
	if t.sorted {
		g := new(segGroupAcc)
		for i, k := range t.keys {
			t.sortedAcc(i, g)
			if !f(k, g) {
				return false
			}
		}
		return true
	}
	for i, k := range t.keys {
		if !f(k, &t.accs[i]) {
			return false
		}
	}
	return true
}

// sortedAcc sets g to a sorted table's group i, its slices views of the
// table's.
func (t *segGroupTable) sortedAcc(i int, g *segGroupAcc) {
	na := t.na
	if p := t.part; p != nil {
		*g = segGroupAcc{n: p.n[i]}
		if na > 0 {
			st := p.stats[3*na*i:]
			g.sums, g.mins, g.maxs = st[:na:na], st[na:2*na:2*na], st[2*na:3*na:3*na]
			g.abs = p.abs[na*i : na*(i+1)]
			g.lastDelta = p.last[na*i : na*(i+1)]
		}
		if p.ext != nil {
			g.ext = p.ext[i]
		}
		return
	}
	r := &t.runs[i]
	*g = segGroupAcc{n: r.n, firstSeg: int(r.firstSeg), firstRow: int(r.firstRow), lastSeg: int(r.lastSeg), lastRow: int(r.lastRow)}
	if na > 0 {
		st := t.stats[3*na*i:]
		g.sums, g.mins, g.maxs = st[:na:na], st[na:2*na:2*na], st[2*na:3*na:3*na]
		g.abs = t.abs[na*i : na*(i+1)]
	}
}

// segGroupBulk's outcomes.
const (
	bulkNotEligible = iota // nothing written: walk the rows
	bulkAnswered
	bulkFailed  // buckets partly written: decline the statement
	bulkCarried // the groups were added to the carry: the next window's call writes them
)

// segGroupCarry is the groups of a walk taken a window of segments at a time:
// each window's groups are kept in key order with each group's last row's
// arguments, so its segments are not held; the last window's call writes them.
//
// A window's groups are a part, and the last two parts are merged while the
// later is at least half the earlier, as a merge sort's runs are: a group is
// copied into a larger part a logarithmic number of times at most, and
// windows that share their keys keep one part no larger than their groups.
// One table of every group, updated a key at a time, cost a hash probe and a
// cache miss a group once the groups outgrew the caches (#688).
type segGroupCarry struct {
	parts []*segGroupPart
	last  bool // the call is the last window's
}

// segGroupPart is groups in key order: each one's row count, its na sums,
// minimums and maximums (stats) and sums of |v| (abs) laid out as a sorted
// segGroupTable lays them out, its last row's arguments (last), and the
// extreme its census reads (ext, where there is one).
type segGroupPart struct {
	keys  []int64
	n     []int64
	stats []int64
	abs   []uint64
	last  []int64
	ext   []int64
}

// add adds a window's groups t, the arguments of each one's last row read
// from args(g.lastSeg) at g.lastRow. It reports false where a group's integer
// sum could overflow, or an argument is not in INTEGER blocks.
func (c *segGroupCarry) add(t *segGroupTable, args func(seg int) [][]int64, na, ext int, extMax bool) bool {
	p := &segGroupPart{}
	put := func(k int64, g *segGroupAcc) bool {
		if g.n == 0 {
			return true
		}
		as := args(g.lastSeg)
		if len(as) < na {
			return false
		}
		p.keys, p.n = append(p.keys, k), append(p.n, g.n)
		if na > 0 {
			p.stats = append(append(append(p.stats, g.sums...), g.mins...), g.maxs...)
			p.abs = append(p.abs, g.abs...)
			for _, col := range as[:na] {
				if col == nil {
					return false
				}
				p.last = append(p.last, col[g.lastRow])
			}
		}
		if ext >= 0 {
			p.ext = append(p.ext, g.ext)
		}
		return true
	}
	switch {
	case t.sorted && t.part == nil && ext < 0 && len(t.runs) == len(t.keys) && t.na == na && len(t.stats) == 3*na*len(t.keys):
		// A window's runs are laid out as a part is: it takes them, and reads
		// each group's last row.
		p.keys, p.stats, p.abs = t.keys, t.stats, t.abs
		p.n = make([]int64, len(t.runs))
		if na > 0 {
			p.last = make([]int64, 0, na*len(t.runs))
		}
		for i := range t.runs {
			r := &t.runs[i]
			p.n[i] = r.n
			if na == 0 {
				continue
			}
			as := args(int(r.lastSeg))
			if len(as) < na {
				return false
			}
			for _, col := range as[:na] {
				if col == nil {
					return false
				}
				p.last = append(p.last, col[r.lastRow])
			}
		}
	case t.sorted || t.idx != nil:
		if !t.each(put) {
			return false
		}
	default:
		perm := make([]int32, len(t.keys))
		for i := range perm {
			perm[i] = int32(i)
		}
		perm, _ = radixSortByKeyWith(perm, nil, func(i int32) int64 { return t.keys[i] })
		for _, i := range perm {
			if !put(t.keys[i], &t.accs[i]) {
				return false
			}
		}
	}
	c.parts = append(c.parts, p)
	for n := len(c.parts); n >= 2 && (c.last || 2*len(c.parts[n-1].keys) >= len(c.parts[n-2].keys)); n = len(c.parts) {
		m, ok := segGroupMergeParts(c.parts[n-2], c.parts[n-1], na, ext >= 0, extMax)
		if !ok {
			return false
		}
		c.parts = append(c.parts[:n-2], m)
	}
	return true
}

// table is the carried groups as a sorted table, once the last window's are
// added.
func (c *segGroupCarry) table(na int) *segGroupTable {
	t := &segGroupTable{sorted: true, na: na, part: &segGroupPart{}}
	if len(c.parts) > 0 {
		t.part = c.parts[0]
	}
	t.keys = t.part.keys
	return t
}

// segGroupMergeParts is parts a and b, b's groups the later, as one: a key in
// both has the two's rows, its last row b's. False where a sum could overflow.
func segGroupMergeParts(a, b *segGroupPart, na int, ext, extMax bool) (*segGroupPart, bool) {
	if len(b.keys) == 0 {
		return a, true
	}
	if len(a.keys) == 0 || a.keys[len(a.keys)-1] < b.keys[0] {
		a.keys, a.n = append(a.keys, b.keys...), append(a.n, b.n...)
		a.stats, a.abs, a.last = append(a.stats, b.stats...), append(a.abs, b.abs...), append(a.last, b.last...)
		a.ext = append(a.ext, b.ext...)
		return a, true
	}
	size := len(a.keys) + len(b.keys)
	out := &segGroupPart{keys: make([]int64, 0, size), n: make([]int64, 0, size)}
	if na > 0 {
		out.stats, out.abs, out.last = make([]int64, 0, 3*na*size), make([]uint64, 0, na*size), make([]int64, 0, na*size)
	}
	if ext {
		out.ext = make([]int64, 0, size)
	}
	from := func(p *segGroupPart, i int) {
		out.keys, out.n = append(out.keys, p.keys[i]), append(out.n, p.n[i])
		if na > 0 {
			out.stats = append(out.stats, p.stats[3*na*i:3*na*(i+1)]...)
			out.abs = append(out.abs, p.abs[na*i:na*(i+1)]...)
			out.last = append(out.last, p.last[na*i:na*(i+1)]...)
		}
		if ext {
			out.ext = append(out.ext, p.ext[i])
		}
	}
	i, j := 0, 0
	for i < len(a.keys) || j < len(b.keys) {
		switch {
		case j == len(b.keys) || i < len(a.keys) && a.keys[i] < b.keys[j]:
			from(a, i)
			i++
		case i == len(a.keys) || b.keys[j] < a.keys[i]:
			from(b, j)
			j++
		default:
			from(b, j)
			o := len(out.keys) - 1
			out.n[o] += a.n[i]
			if na > 0 {
				st, ast := out.stats[3*na*o:3*na*(o+1)], a.stats[3*na*i:3*na*(i+1)]
				ab, aab := out.abs[na*o:na*(o+1)], a.abs[na*i:na*(i+1)]
				for x := range na {
					st[x] += ast[x]
					st[na+x], st[2*na+x] = min(st[na+x], ast[na+x]), max(st[2*na+x], ast[2*na+x])
					if ab[x]+aab[x] < ab[x] || ab[x]+aab[x] > math.MaxInt64 {
						return nil, false
					}
					ab[x] += aab[x]
				}
			}
			// Of two equal extremes the earlier window's is the scan's first.
			if ext && segExtBefore(a.ext[i], 0, out.ext[o], 0, extMax, false) {
				out.ext[o] = a.ext[i]
			}
			i++
			j++
		}
	}
	return out, true
}

// w, when not empty, is the WHERE: only rows satisfying it are summed, and a
// group none of whose rows does never gets a bucket, as in the row walk.
func (m *vdbe) segGroupBulk(segs []*segment, plan *segGroupPlan, ipk int, row, rowids, keyVals []Value, w segWhere, skips [][]int, deltaLive map[int64][]Value, cols []segColPlan, pk *segGroupPK, generic bool, carry *segGroupCarry) int {
	if len(plan.keyCols) != 1 || plan.agg.anchorCheck != nil {
		return bulkNotEligible
	}
	// A carried group keeps no row: nothing may read one but its last.
	if carry != nil && (plan.bare || len(deltaLive) > 0 || segAnySkips(skips)) {
		return bulkNotEligible
	}
	// A computed key, or a whole last row, is read from the segments alone:
	// rows in the log beside them leave the statement to the loop.
	if plan.keyProg != nil || plan.bare {
		if len(deltaLive) > 0 {
			return bulkNotEligible
		}
		for _, sk := range skips {
			if len(sk) > 0 {
				return bulkNotEligible
			}
		}
	}
	var keyRegs []int64
	var svc *segSvcRunner
	if plan.keyProg != nil {
		var ok bool
		if keyRegs, ok = m.segProgRegs(plan.keyProg); !ok {
			return bulkNotEligible
		}
		if len(plan.keyProg.blocks) > 0 {
			svc = newSegSvcRunnerFor(m, cols)
		}
	}
	// Which argument column each count(col)/sum(col) reads, by its register.
	argOf := map[int]int{} // register (0-based) -> index into plan.argCols
	for i, r := range plan.argRegs {
		argOf[r] = i
	}
	needSum := make([]bool, len(plan.argCols))
	needMM := make([]bool, len(plan.argCols))
	needInt := make([]bool, len(plan.argCols))
	var cats []segGroupCat
	for _, it := range aggPlanTemplates(plan.agg) {
		if it.filter != nil || it.orderBy != nil || it.distinct || it.orderStrict || it.stepSeg != plan.seg {
			return bulkNotEligible
		}
		switch it.kind {
		case aggCountStar:
		case aggCount, aggSum, aggMin, aggMax:
			a, ok := argOf[it.rowRegs[aggExprArg]-1]
			if !ok || it.minMaxLastWins {
				return bulkNotEligible
			}
			needSum[a] = needSum[a] || it.kind == aggSum
			needMM[a] = needMM[a] || it.kind == aggMin || it.kind == aggMax
			needInt[a] = true
		case aggGroupConcat:
			c, ok := m.segGroupCatOf(it, argOf)
			if !ok {
				return bulkNotEligible
			}
			if !slices.ContainsFunc(cats, func(x segGroupCat) bool { return x.argReg == c.argReg && x.sepReg == c.sepReg }) {
				cats = append(cats, c)
			}
		default:
			return bulkNotEligible
		}
	}
	// A group_concat reads its rows from the segments alone, and its argument
	// as any value: no other aggregate shares the column's blocks.
	for _, c := range cats {
		if needInt[c.arg] || len(deltaLive) > 0 || segAnySkips(skips) {
			return bulkNotEligible
		}
	}
	if carry != nil && len(cats) > 0 {
		return bulkNotEligible
	}
	isCat := func(a int) bool {
		return slices.ContainsFunc(cats, func(x segGroupCat) bool { return x.arg == a })
	}

	// Every block must be a clean int64 one: no NULLs, no exceptions.
	type blocks struct {
		key    []int64 // nil: the key is the rowid
		args   [][]int64
		rd     []segColReader // the arguments' readers: a group_concat's may be of any kind
		lo, hi int64          // the segment's own keys' range
	}
	bs := make([]blocks, len(segs))
	lo, hi := int64(math.MaxInt64), int64(math.MinInt64)
	for si, s := range segs {
		if m.interrupted() {
			return bulkNotEligible
		}
		want := append([]int{plan.keyCols[0]}, plan.argCols...)
		if plan.keyProg != nil {
			want = plan.argCols
		}
		rd := segColReadersLenient(s, want, ipk)
		for i, r := range rd {
			// The rowid as key or argument goes the row way, but for a
			// group_concat's argument, which is read a value at a time.
			a := i - (len(want) - len(plan.argCols))
			switch {
			case r.kind == segColInt:
			case a < 0 || !isCat(a) || r.kind == segColGeneric && !generic:
				return bulkNotEligible
			}
		}
		if plan.keyProg != nil {
			var ok bool
			if bs[si].key, ok = m.segGroupKeys(s, plan.keyProg, ipk, keyRegs, svc); !ok {
				return bulkNotEligible
			}
			if plan.keyReal && !segRealKeysGroup(bs[si].key[:s.nRows]) {
				return bulkNotEligible
			}
		} else {
			bs[si].key, rd = rd[0].ints, rd[1:]
		}
		bs[si].rd = rd
		for _, r := range rd {
			if r.kind != segColInt {
				r.ints = nil
			}
			bs[si].args = append(bs[si].args, r.ints)
		}
		slo, shi := int64(math.MaxInt64), int64(math.MinInt64)
		for _, k := range bs[si].key[:s.nRows] {
			slo, shi = min(slo, k), max(shi, k)
		}
		bs[si].lo, bs[si].hi = slo, shi
		lo, hi = min(lo, slo), max(hi, shi)
	}
	if lo > hi {
		if len(deltaLive) > 0 || carry != nil {
			return bulkNotEligible // only log rows: the walk takes them
		}
		return bulkAnswered // no rows: no groups, which is what the walk would leave
	}

	// The argument of the min() or max() whose first extreme row the bare
	// columns read, and which of the two it is.
	ext, extMax := -1, false
	if plan.magnet {
		st := plan.agg.magnet.sites[0]
		a, ok := argOf[st.rowRegs[aggExprArg]-1]
		if !ok {
			return bulkNotEligible
		}
		ext, extMax = a, st.kind == aggMax
	}
	// A bare column reads its group's first row in the scan's order: the
	// lowest of rank, where that is not the segments' own.
	var rank [][]int32
	sign := int32(1)
	if plan.bare && pk != nil {
		var ok bool
		if rank, ok = pk.ranks(); !ok {
			return bulkNotEligible
		}
		if pk.rev {
			sign = -1
		}
	}

	// Sum every group. Nothing is written to the VM until this succeeds. Each
	// segment builds its own partial groups (on its own goroutine under
	// WithWorkers); merging them in segment order keeps every group's LAST row
	// the one a single pass would have seen last.
	na := len(plan.argCols)
	dense := uint64(hi-lo) < segGroupBulkMaxDense
	// Keys too wide for the dense arrays are grouped from the rows in key
	// order, as C groups them walking an index on the key, where nothing
	// asks for a group by key later: no log rows or group_concat. A carry
	// keeps its windows' groups in key order too.
	runs := !dense && w.empty() && ext < 0 && rank == nil && len(deltaLive) == 0 && len(cats) == 0 && !segAnySkips(skips)
	keyCol := -1
	if plan.keyProg == nil && plan.keyCols[0] != ipk {
		keyCol = plan.keyCols[0]
	}
	var perms [][]int32
	var sortedKeys [][]int64
	var nRuns []int
	if runs {
		perms, sortedKeys, nRuns = make([][]int32, len(segs)), make([][]int64, len(segs)), make([]int, len(segs))
	}
	// Segments whose key ranges overlap are sorted as one (segGroupRunsRadix).
	radix := false
	if runs && len(segs) > 1 {
		var spans [][2]int64
		rows := 0
		for si, s := range segs {
			if s.nRows > 0 {
				spans = append(spans, [2]int64{bs[si].lo, bs[si].hi})
			}
			rows += s.nRows
		}
		slices.SortFunc(spans, func(a, b [2]int64) int { return cmp.Compare(a[0], b[0]) })
		for i := 1; i < len(spans) && !radix; i++ {
			radix = spans[i][0] <= spans[i-1][1]
		}
		radix = radix && rows <= math.MaxInt32
	}
	add := func(t *segGroupTable, sl *segGroupSlab, k int64) *segGroupAcc {
		g := t.at(k)
		if g.sums == nil {
			sl.take(g, na)
		}
		return g
	}
	type partial struct {
		t    *segGroupTable
		slab segGroupSlab
	}
	parts := make([]partial, len(segs))
	// On one goroutine every segment sums into the same flat arrays, and the
	// groups are made once rather than per segment and then merged. A table
	// nothing adds a group to later takes them as runs rather than groups.
	flat := false
	if dense && w.empty() && ext < 0 && !segAnySkips(skips) && segWorkers <= 1 {
		t := &segGroupTable{sorted: true}
		if len(deltaLive) > 0 || carry != nil || len(cats) > 0 {
			t = newSegGroupTable(true, lo, hi)
		}
		keys, args := make([][]int64, len(segs)), make([][][]int64, len(segs))
		for si := range bs {
			keys[si], args[si] = bs[si].key, bs[si].args
		}
		if segGroupDenseFlat(segs, plan.argCols, keys, args, needSum, needMM, lo, hi, 0, t, plan.bare, rank, sign) {
			parts, flat = []partial{{t: t}}, true
			segGroupFlatHits.Add(1)
		}
	}
	ok := flat || segEach(len(segs), func(si int) bool {
		s, b, pt := segs[si], bs[si], &parts[si]
		// The first segment's groups take every later one's, so span every
		// key; a later one's span its own.
		tlo, thi := lo, hi
		if si > 0 && b.lo <= b.hi {
			tlo, thi = b.lo, b.hi
		}
		if runs {
			if !radix {
				perms[si], sortedKeys[si], nRuns[si] = segKeyPerm(s, keyCol, b.key)
			}
			return true
		}
		pt.t = newSegGroupTable(dense, tlo, thi)
		skip, sk := skips[si], 0
		var rk []int32
		if rank != nil {
			rk = rank[si]
		}
		if w.empty() && dense && len(skip) == 0 && ext < 0 {
			var rks [][]int32
			if rk != nil {
				rks = [][]int32{rk}
			}
			if segGroupDenseFlat(segs[si:si+1], plan.argCols, [][]int64{b.key}, [][][]int64{b.args}, needSum, needMM, tlo, thi, si, pt.t, plan.bare, rks, sign) {
				return true
			}
		}
		if !w.empty() && !w.filterable(s) {
			return false
		}
		// The WHERE a batch at a time, into flags on the stack, by the filtered
		// count's own segApplyPred.
		var flags [segFilterBatch]uint8
		batchLo := -1
		for r := 0; r < s.nRows; r++ {
			// A row the log superseded or removed: its copy here is not the
			// table's (segHashAggWalk's own skip, the same position list).
			for sk < len(skip) && skip[sk] < r {
				sk++
			}
			if sk < len(skip) && skip[sk] == r {
				sk++
				continue
			}
			if !w.empty() {
				if blo := r - r%segFilterBatch; blo != batchLo {
					batchLo = blo
					live := flags[:min(blo+segFilterBatch, s.nRows)-blo]
					for i := range live {
						live[i] = 1
					}
					if !w.apply(s, blo, live) {
						return false
					}
				}
				if flags[r-batchLo] == 0 {
					continue
				}
			}
			g := add(pt.t, &pt.slab, b.key[r])
			g.n++
			var at int32
			if rk != nil {
				at = sign * rk[r]
			}
			switch {
			case ext >= 0:
				if v := b.args[ext][r]; g.n == 1 || segExtBefore(v, at, g.ext, g.firstRank, extMax, rk != nil) {
					g.firstSeg, g.firstRow, g.firstRank, g.ext = si, r, at, v
				}
			case g.n == 1 || rk != nil && at < g.firstRank:
				g.firstSeg, g.firstRow, g.firstRank = si, r, at
			}
			g.lastSeg, g.lastRow = si, r
			for a, col := range b.args {
				if !needMM[a] && !needSum[a] {
					continue
				}
				v := col[r]
				if needMM[a] {
					g.mins[a], g.maxs[a] = min(g.mins[a], v), max(g.maxs[a], v)
				}
				if !needSum[a] {
					continue
				}
				g.sums[a] += v // wraps only when abs does not fit, checked below
				u := uint64(v)
				if v < 0 {
					u = -u
				}
				if g.abs[a]+u < g.abs[a] || g.abs[a]+u > math.MaxInt64 {
					return false
				}
				g.abs[a] += u
			}
		}
		return true
	})
	if !ok {
		return bulkNotEligible
	}
	// The first segment's groups are the merge's start, and a group no earlier
	// segment had takes a later one's partial whole: the partials are not read
	// again.
	if runs {
		args := make([][][]int64, len(bs))
		for si := range bs {
			args[si] = bs[si].args
		}
		var t *segGroupTable
		if radix {
			keys, rows := make([][]int64, len(bs)), make([]int, len(bs))
			for si := range bs {
				keys[si], rows[si] = bs[si].key, segs[si].nRows
			}
			t = segGroupRunsRadix(keys, rows, args, needSum, needMM)
			segGroupRadixHits.Add(1)
		} else {
			t = segGroupRuns(perms, sortedKeys, args, needSum, needMM, nRuns)
		}
		if t == nil {
			return bulkNotEligible
		}
		parts = []partial{{t: t}}
	}
	groups := parts[0].t
	made := 0
	for _, pt := range parts {
		made += len(pt.t.accs)
	}
	if made > len(groups.accs) {
		groups.accs = slices.Grow(groups.accs, made-len(groups.accs))
		groups.keys = slices.Grow(groups.keys, made-len(groups.keys))
	}
	var slab segGroupSlab
	merge := func(k int64, from *segGroupAcc) bool {
		if from.n == 0 {
			return true
		}
		g := groups.at(k)
		if g.n == 0 {
			*g = *from
			return true
		}
		g.n += from.n
		switch {
		case ext >= 0:
			if segExtBefore(from.ext, from.firstRank, g.ext, g.firstRank, extMax, rank != nil) {
				g.firstSeg, g.firstRow, g.firstRank, g.ext = from.firstSeg, from.firstRow, from.firstRank, from.ext
			}
		case rank != nil && from.firstRank < g.firstRank:
			g.firstSeg, g.firstRow, g.firstRank = from.firstSeg, from.firstRow, from.firstRank
		}
		g.lastSeg, g.lastRow = from.lastSeg, from.lastRow
		for a := range na {
			g.mins[a], g.maxs[a] = min(g.mins[a], from.mins[a]), max(g.maxs[a], from.maxs[a])
			g.sums[a] += from.sums[a]
			if g.abs[a]+from.abs[a] < g.abs[a] || g.abs[a]+from.abs[a] > math.MaxInt64 {
				return false
			}
			g.abs[a] += from.abs[a]
		}
		return true
	}
	for _, pt := range parts[1:] {
		if !pt.t.eachMade(merge) {
			return bulkNotEligible
		}
	}
	if carry != nil {
		if !carry.add(groups, func(si int) [][]int64 { return bs[si].args }, na, ext, extMax) {
			return bulkNotEligible
		}
		if !carry.last {
			return bulkCarried
		}
		groups = carry.table(na)
	}
	// The log's own live rows, after every segment's and in rowid order, as the
	// walk steps them. A value the blocks could not have held -- not an
	// integer, or a key outside the dense range -- leaves it to the walk;
	// nothing has been written yet.
	if len(deltaLive) > 0 {
		rids := make([]int64, 0, len(deltaLive))
		for rid := range deltaLive {
			rids = append(rids, rid)
		}
		slices.Sort(rids)
		keyCol := plan.keyCols[0]
		for _, rid := range rids {
			vals := deltaLive[rid]
			if !w.empty() {
				matched, served := w.matchRow(vals)
				if !served {
					return bulkNotEligible
				}
				if !matched {
					continue
				}
			}
			if keyCol < 0 || keyCol >= len(vals) || vals[keyCol].Typ != Int {
				return bulkNotEligible
			}
			k := vals[keyCol].I
			if dense && (k < lo || k > hi) {
				return bulkNotEligible
			}
			args := make([]int64, na)
			for a, c := range plan.argCols {
				if c < 0 || c >= len(vals) || vals[c].Typ != Int {
					return bulkNotEligible
				}
				args[a] = vals[c].I
			}
			g := add(groups, &slab, k)
			g.n++
			g.lastDelta = args
			for a, v := range args {
				g.mins[a], g.maxs[a] = min(g.mins[a], v), max(g.maxs[a], v)
				g.sums[a] += v
				u := uint64(v)
				if v < 0 {
					u = -u
				}
				if g.abs[a]+u < g.abs[a] || g.abs[a]+u > math.MaxInt64 {
					return bulkNotEligible
				}
				g.abs[a] += u
			}
		}
	}
	// argValue is argument a of row r of segment si, as the row walk reads it.
	argValue := func(si, a, r int) (Value, bool) {
		b, s := &bs[si], segs[si]
		switch {
		case b.args[a] != nil:
			return Value{Typ: Int, I: b.args[a][r]}, true
		case b.rd[a].kind == segColGeneric:
			return segColumnValue(cols, s, r, min(s.Width(r), len(cols)), s.Rowid(r), plan.argCols[a]), true
		}
		return b.rd[a].value(s, r)
	}
	if len(cats) > 0 {
		keys := make([][]int64, len(segs))
		for si := range bs {
			keys[si] = bs[si].key
		}
		ints := func(si, a int) []int64 { return bs[si].args[a] }
		if !m.segGroupCats(cats, segs, keys, ints, argValue, plan.argCols, groups, w, pk) {
			return bulkNotEligible
		}
	}
	// A HAVING over aggregates, keys and constants alone is decided here, from
	// the sums, and a group it drops gets no bucket: the drain would output
	// nothing for it. Every aggregate is a count, sum, min or max over clean
	// INTEGERs, whose finalized value the sums are.
	var having *aggItemProgram
	var havingVals []Value
	if hp := plan.agg.havingPlan; hp != nil && !hp.usesGroupBare && len(hp.hoisted) == 0 && havingReadsNoRow(hp.rewritten) &&
		!slices.ContainsFunc(hp.aggTemplates, func(it *aggItem) bool { return it.kind == aggGroupConcat }) {
		having = hp.prog
	}
	dropped := func(val Value, g *segGroupAcc) bool {
		if having == nil {
			return false
		}
		havingVals = havingVals[:0]
		for _, it := range plan.agg.havingPlan.aggTemplates {
			v := Value{Typ: Int}
			switch it.kind {
			case aggCountStar, aggCount:
				v.I = g.n
			case aggSum:
				v.I = g.sums[argOf[it.rowRegs[aggExprArg]-1]]
			case aggMin:
				v.I = g.mins[argOf[it.rowRegs[aggExprArg]-1]]
			case aggMax:
				v.I = g.maxs[argOf[it.rowRegs[aggExprArg]-1]]
			}
			havingVals = append(havingVals, v)
		}
		keyVals[0] = val
		bare := growValues(&m.aggNullRow, plan.agg.nCols+len(plan.agg.scopes))
		cols, rids := bare[:plan.agg.nCols], bare[plan.agg.nCols:]
		if !having.runnable(m, havingVals, keyVals, cols, rids) {
			return false
		}
		v, err := having.run(m, nil, havingVals, keyVals, cols, rids)
		return err == nil && (v.Typ == Null || !isTruthy(v))
	}

	// Step each group's last row through the shared code, then add the rest.
	apply := func(key int64, g *segGroupAcc) bool {
		b := bs[g.lastSeg]
		gi := 0
		if len(cats) > 0 {
			gi = groups.find(key)
		}
		if plan.bare {
			s := segs[g.firstSeg]
			width, rid := min(s.Width(g.firstRow), len(cols)), s.Rowid(g.firstRow)
			for c := range row {
				row[c] = segColumnValue(cols, s, g.firstRow, width, rid, c)
			}
			if len(rowids) > 0 {
				rowids[0] = Value{Typ: Int, I: int64(rid)}
			}
		}
		val := Value{Typ: Int, I: key}
		if plan.keyReal {
			val = Value{Typ: Float, F: math.Float64frombits(uint64(key))}
		}
		if dropped(val, g) {
			return true
		}
		m.regs[plan.keyRegs[0]] = val
		if c := plan.keyCols[0]; c >= 0 && c < len(row) && !plan.bare {
			row[c] = val
		}
		lastArg := func(a int) int64 {
			if a == ext {
				return g.ext // the census is stepped with the row it anchors
			}
			if g.lastDelta != nil {
				return g.lastDelta[a]
			}
			return b.args[a][g.lastRow]
		}
		for a := range b.args {
			v := Value{Typ: Int}
			if b.args[a] != nil {
				v.I = lastArg(a)
			} else {
				var ok bool
				if v, ok = argValue(g.lastSeg, a, g.lastRow); !ok {
					return false
				}
			}
			m.regs[plan.argRegs[a]] = v
			if c := plan.argCols[a]; c >= 0 && c < len(row) && !plan.bare {
				row[c] = v
			}
		}
		keyVals[0] = val
		if err := m.hashAggStepRow(plan.agg, keyVals, plan.seg, row, rowids); err != nil {
			return false
		}
		if plan.agg.cStreams {
			m.hashAgg.rows += g.n - 1
		}
		rest := func(it *aggItem) {
			switch it.kind {
			case aggCountStar, aggCount:
				it.cnt += g.n - 1
			case aggSum:
				a := argOf[it.rowRegs[aggExprArg]-1]
				it.cnt += g.n - 1
				it.iSum += g.sums[a] - lastArg(a)
			case aggMin:
				it.best = Value{Typ: Int, I: g.mins[argOf[it.rowRegs[aggExprArg]-1]]}
			case aggMax:
				it.best = Value{Typ: Int, I: g.maxs[argOf[it.rowRegs[aggExprArg]-1]]}
			case aggGroupConcat:
				for i := range cats {
					c := &cats[i]
					if txt := c.bufs[gi]; txt != nil && c.argReg == it.rowRegs[aggExprArg] && c.sepReg == it.rowRegs[aggExprSep] {
						gc := it.concat()
						gc.buf.Reset()
						gc.buf.Write(txt)
						gc.have = true
					}
				}
			}
		}
		accs := m.aggAccs
		for _, set := range accs.out {
			for _, it := range set {
				rest(it)
			}
		}
		for _, it := range accs.having {
			rest(it)
		}
		for _, set := range accs.order {
			for _, it := range set {
				rest(it)
			}
		}
		for _, it := range accs.magnets {
			rest(it)
		}
		return true
	}
	segGroupBulkHits.Add(1)
	if runs {
		segGroupRunsHits.Add(1)
	}
	fresh := m.hashAgg == nil
	// A fresh dense aggregate's groups past its first, which nothing looks up
	// again, are written straight into its state, each a count and its sums:
	// what stepping the group's last row and adding the rest leaves, as the
	// first group, stepped so, shows. The last is stepped too, so the VM ends
	// as the steps leave it.
	direct := fresh && len(cats) == 0 && !plan.bare && !plan.keyReal &&
		(groups.sorted || groups.idx != nil)
	if groups.sorted && fresh && !plan.keyReal {
		lo, _ := slices.BinarySearch(groups.keys, 0)
		hi, _ := slices.BinarySearch(groups.keys, hashAggSmallKeys)
		n, ints := len(groups.keys), len(groups.keys)-(hi-lo)
		if direct && !denseAggOffForTest && denseAggPlan(plan.agg) {
			// Where the dense forms hold, only the first and last groups get
			// a bucket; tables sized for every group cost a walk of millions
			// a second of clearing (#688).
			n, ints = 2, 0
		}
		m.hashAggReserve(plan.agg, n, ints)
	}
	var sums []int
	var flags uint8
	decided, last := false, len(groups.keys)-1
	i := -1
	adopted := false
	if !groups.each(func(key int64, g *segGroupAcc) bool {
		i++
		if !decided || !direct || i == last {
			if !apply(key, g) {
				return false
			}
			if !decided && m.hashAgg != nil && m.hashAgg.groups() > 0 {
				decided = true
				sums, flags, direct = segGroupDenseForms(m.hashAgg, argOf, g, direct)
				if direct {
					segGroupDirectHits.Add(1)
					// With no accumulator and no HAVING, the groups between
					// this one and the last are their keys alone.
					if len(sums) == 0 && having == nil && groups.sorted && i+1 < last && m.hashAgg.denseAdopt(groups.keys[i+1:last], flags) {
						adopted = true
						return false
					}
					m.hashAgg.denseReserve(last - i)
				}
			}
			return true
		}
		val := Value{Typ: Int, I: key}
		if dropped(val, g) {
			return true
		}
		ds := m.hashAgg.denseMake(val, flags)
		if plan.agg.cStreams {
			m.hashAgg.rows += g.n
		}
		for k, a := range sums {
			ds[k] = aggSumState{cnt: g.n}
			if a >= 0 {
				ds[k].iSum = g.sums[a]
			}
		}
		return true
	}) && !adopted {
		return bulkFailed
	}
	if adopted {
		g := new(segGroupAcc)
		groups.sortedAcc(last, g)
		if !apply(groups.keys[last], g) {
			return bulkFailed
		}
	}
	return bulkAnswered
}

// segGroupDenseForms is, for each of h's dense accumulators, the argument its
// sum reads or -1 for a count, and the groups' anchor flags. ok reports want,
// h dense with every accumulator a count(*), count or sum, and the one group
// h holds, stepped from g, holding g's count and sums.
func segGroupDenseForms(h *hashAggState, argOf map[int]int, g *segGroupAcc, want bool) (sums []int, flags uint8, ok bool) {
	if !want || h.denseAccs == nil || h.groups() != 1 || h.denseCur == nil {
		return nil, 0, false
	}
	sums = make([]int, len(h.denseItems))
	for k, it := range h.denseItems {
		sums[k] = -1
		st := aggSumState{cnt: g.n}
		switch it.kind {
		case aggCountStar, aggCount:
		case aggSum:
			a, found := argOf[it.rowRegs[aggExprArg]-1]
			if !found {
				return nil, 0, false
			}
			sums[k], st.iSum = a, g.sums[a]
		default:
			return nil, 0, false
		}
		if it.aggSumState != st {
			return nil, 0, false
		}
	}
	return sums, denseFlagsOf(h.denseAccs), true
}

// segKeyPerm is segment s's rows in key order, ties in row order, their keys
// in that order, and how many keys it holds: the order of the index on the key
// column where the segment keeps one (sortedOn), else keys sorted here.
func segKeyPerm(s *segment, keyCol int, keys []int64) ([]int32, []int64, int) {
	nr := s.nRows
	keys = keys[:nr]
	var perm []int32
	if keyCol >= 0 {
		if _, p, ok := s.sortedOn([]int{keyCol}); ok && len(p) == nr {
			perm = p
		}
	}
	sorted := make([]int64, nr)
	for i := 0; perm != nil && i < nr; i++ {
		if sorted[i] = keys[perm[i]]; i > 0 && sorted[i-1] > sorted[i] {
			perm = nil
		}
	}
	if perm == nil {
		perm = make([]int32, nr)
		for i := range perm {
			perm[i] = int32(i)
		}
		// Keys already in order, as a series' or an ascending rowid's are,
		// are their own permutation.
		if slices.IsSorted(keys) {
			copy(sorted, keys)
		} else {
			perm, _ = radixSortByKeyWith(perm, nil, func(r int32) int64 { return keys[r] })
			for i, r := range perm {
				sorted[i] = keys[r]
			}
		}
	}
	n := 0
	for i := range nr {
		if i == 0 || sorted[i] != sorted[i-1] {
			n++
		}
	}
	return perm, sorted, n
}

// segGroupRuns is the groups of every segment made in one pass over their rows
// in key order (perms, whose keys are sorted), each run of equal keys one
// group: the segments
// holding a key add their runs to its group in segment order, so its last row
// is the one a single pass would have seen last. nil where an argument's sum
// could overflow.
func segGroupRuns(perms [][]int32, sorted [][]int64, args [][][]int64, needSum, needMM []bool, nRuns []int) *segGroupTable {
	bound := 0
	for _, n := range nRuns {
		bound += n
	}
	na := len(needSum)
	t := &segGroupTable{sorted: true, keys: make([]int64, 0, bound), runs: make([]segGroupRun, 0, bound), na: na}
	if na > 0 {
		t.stats, t.abs = make([]int64, 0, 3*na*bound), make([]uint64, 0, na*bound)
	}
	// A heap of the segments with rows left, least next key first, the
	// earlier segment first on a tie.
	at := make([]int, len(perms))
	head := func(si int) int64 { return sorted[si][at[si]] }
	less := func(a, b int) bool {
		ka, kb := head(a), head(b)
		return ka < kb || ka == kb && a < b
	}
	h := make([]int, 0, len(perms))
	down := func(i int) {
		for {
			c := 2*i + 1
			if c >= len(h) {
				return
			}
			if c+1 < len(h) && less(h[c+1], h[c]) {
				c++
			}
			if !less(h[c], h[i]) {
				return
			}
			h[i], h[c] = h[c], h[i]
			i = c
		}
	}
	for si := range perms {
		if len(perms[si]) > 0 {
			h = append(h, si)
		}
	}
	for i := len(h)/2 - 1; i >= 0; i-- {
		down(i)
	}
	for len(h) > 0 {
		si := h[0]
		p, ks := perms[si], sorted[si]
		// The root's rows up to the least head of the others come first, so
		// segments whose keys do not interleave are a run after another with
		// no step down the heap.
		end := len(p)
		if len(h) > 1 {
			o := h[1]
			if len(h) > 2 && less(h[2], o) {
				o = h[2]
			}
			ok, from := head(o), at[si]
			end = from + sort.Search(len(p)-from, func(x int) bool {
				k := ks[from+x]
				return k > ok || k == ok && si > o
			})
		}
		for at[si] < end {
			i := at[si]
			k := ks[i]
			j := i + 1
			for j < end && ks[j] == k {
				j++
			}
			if !runsAdd(t, si, p, i, j, k, args[si], needSum, needMM) {
				return nil
			}
			at[si] = j
		}
		if end == len(p) {
			h[0] = h[len(h)-1]
			h = h[:len(h)-1]
		}
		down(0)
	}
	return t
}

// runsAdd adds segment si's rows p[i:j], all of key k, to the last group of
// t, or to a new one after it. False where a sum could overflow.
func runsAdd(t *segGroupTable, si int, p []int32, i, j int, k int64, args [][]int64, needSum, needMM []bool) bool {
	na := t.na
	n := len(t.keys)
	if n == 0 || t.keys[n-1] != k {
		t.runs, t.keys = append(t.runs, segGroupRun{firstSeg: int32(si), firstRow: p[i]}), append(t.keys, k)
		for range na {
			t.stats = append(t.stats, 0)
		}
		for range na {
			t.stats = append(t.stats, math.MaxInt64)
		}
		for range na {
			t.stats = append(t.stats, math.MinInt64)
		}
		for range na {
			t.abs = append(t.abs, 0)
		}
		n++
	}
	g := &t.runs[n-1]
	g.n += int64(j - i)
	g.lastSeg, g.lastRow = int32(si), p[j-1]
	for a, col := range args {
		if !needMM[a] && !needSum[a] {
			continue
		}
		sum, mn, mx, abs := &t.stats[3*na*(n-1)+a], &t.stats[3*na*(n-1)+na+a], &t.stats[3*na*(n-1)+2*na+a], &t.abs[na*(n-1)+a]
		for _, r := range p[i:j] {
			v := col[r]
			if needMM[a] {
				*mn, *mx = min(*mn, v), max(*mx, v)
			}
			if !needSum[a] {
				continue
			}
			*sum += v
			u := segAbs(v)
			if *abs+u < *abs || *abs+u > math.MaxInt64 {
				return false
			}
			*abs += u
		}
	}
	return true
}

// segGroupRunsRadix is segGroupRuns over segments whose keys interleave,
// keys[si] segment si's keys in row order: every row is put in key order at
// once, by a stable radix sort of the rows in the scan's order, so a key's
// rows stay in that order and its last is the one a single pass sees last.
// A merge of the segments' own sorted rows steps a heap of the segments for
// nearly every row, which made scattered keys cost several times the sort.
func segGroupRunsRadix(keys [][]int64, nRows []int, args [][][]int64, needSum, needMM []bool) *segGroupTable {
	starts := make([]int, len(keys)+1)
	total := 0
	for si := range keys {
		starts[si] = total
		total += nRows[si]
	}
	starts[len(keys)] = total
	u, idx := make([]uint64, total), make([]int32, total)
	and, or := ^uint64(0), uint64(0)
	for si, ks := range keys {
		for r, k := range ks[:nRows[si]] {
			x := uint64(k) ^ 1<<63
			u[starts[si]+r], idx[starts[si]+r] = x, int32(starts[si]+r)
			and &= x
			or |= x
		}
	}
	tu, ti := make([]uint64, total), make([]int32, total)
	for shift := uint(0); shift < 64; shift += 8 {
		if (and^or)>>shift&0xff == 0 {
			continue
		}
		var at [256]int
		for _, x := range u {
			at[x>>shift&0xff]++
		}
		sum := 0
		for d, c := range at {
			at[d] = sum
			sum += c
		}
		for i, x := range u {
			d := x >> shift & 0xff
			tu[at[d]], ti[at[d]] = x, idx[i]
			at[d]++
		}
		u, tu = tu, u
		idx, ti = ti, idx
	}
	na := len(needSum)
	cols := make([][]int64, na)
	for a := range na {
		if !needSum[a] && !needMM[a] {
			continue
		}
		cols[a] = make([]int64, total)
		for si := range keys {
			if a >= len(args[si]) || args[si][a] == nil {
				return nil
			}
			copy(cols[a][starts[si]:starts[si+1]], args[si][a][:nRows[si]])
		}
	}
	groups := 0
	for i := range u {
		if i == 0 || u[i] != u[i-1] {
			groups++
		}
	}
	t := &segGroupTable{sorted: true, keys: make([]int64, 0, groups), runs: make([]segGroupRun, 0, groups), na: na}
	if na > 0 {
		t.stats, t.abs = make([]int64, 0, 3*na*groups), make([]uint64, 0, na*groups)
	}
	place := func(g int32) (int32, int32) {
		si := sort.Search(len(keys), func(s int) bool { return starts[s+1] > int(g) })
		return int32(si), g - int32(starts[si])
	}
	for i := 0; i < total; {
		x := u[i]
		j := i + 1
		for j < total && u[j] == x {
			j++
		}
		fs, fr := place(idx[i])
		ls, lr := place(idx[j-1])
		t.keys = append(t.keys, int64(x^1<<63))
		t.runs = append(t.runs, segGroupRun{n: int64(j - i), firstSeg: fs, firstRow: fr, lastSeg: ls, lastRow: lr})
		if na > 0 {
			st := len(t.stats)
			for range na {
				t.stats = append(t.stats, 0)
			}
			for range na {
				t.stats = append(t.stats, math.MaxInt64)
			}
			for range na {
				t.stats = append(t.stats, math.MinInt64)
			}
			ab := len(t.abs)
			for range na {
				t.abs = append(t.abs, 0)
			}
			for a, col := range cols {
				if col == nil {
					continue
				}
				sum, mn, mx, abs := &t.stats[st+a], &t.stats[st+na+a], &t.stats[st+2*na+a], &t.abs[ab+a]
				for _, g := range idx[i:j] {
					v := col[g]
					if needMM[a] {
						*mn, *mx = min(*mn, v), max(*mx, v)
					}
					if !needSum[a] {
						continue
					}
					*sum += v
					uv := segAbs(v)
					if *abs+uv < *abs || *abs+uv > math.MaxInt64 {
						return nil
					}
					*abs += uv
				}
			}
		}
		i = j
	}
	return t
}

// segExtBefore reports whether a row holding v at place at takes a group's
// bare columns from the one holding ext at place first: a greater v for a
// max(), a lesser for a min(), and of two equal the earlier in the scan,
// which ranked says at and first tell (else the row already held is).
func segExtBefore(v int64, at int32, ext int64, first int32, isMax, ranked bool) bool {
	if v != ext {
		return (v > ext) == isMax
	}
	return ranked && at < first
}

// segGroupDenseFlat is the per-group work of segments segs, the first of them
// segment si, for dense keys, written as one tight loop per statistic over
// flat per-key arrays rather than one loop over rows that updates a struct per
// row. It is used only when every summed column's zone maps prove no sum over
// these segments can overflow, so the loops carry no check; it reports false
// otherwise, and the checked loop runs. keys, args and rank are by segment,
// as segs. Results land in t, empty, exactly as the row loop and the merge
// leave them: a sorted table (segGroupTable.sorted) takes them as runs and
// flat statistics, in key order, with no group of its own.
func segGroupDenseFlat(segs []*segment, argCols []int, keys [][]int64, args [][][]int64,
	needSum, needMM []bool, lo, hi int64, si int, t *segGroupTable, bare bool, rank [][]int32, sign int32) bool {
	rows := 0
	for _, s := range segs {
		rows += s.nRows
	}
	// The widest |v| any segment's zone map allows bounds every group's sum
	// of |v| by its count times it.
	bound := make([]uint64, len(needSum))
	for a, need := range needSum {
		if !need {
			continue
		}
		for _, s := range segs {
			z, ok := s.intZones(argCols[a])
			if !ok {
				return false
			}
			bound[a] = max(bound[a], segAbs(z.min), segAbs(z.max))
		}
		if h, l := bits.Mul64(uint64(rows), bound[a]); h != 0 || l > math.MaxInt64 {
			return false
		}
	}
	width := int(hi - lo + 1)
	n := make([]int64, width)
	lastSeg, last := make([]int32, width), make([]int32, width)
	for j, s := range segs {
		for r, k := range keys[j][:s.nRows] {
			i := k - lo
			n[i]++
			lastSeg[i], last[i] = int32(si+j), int32(r)
		}
	}
	var firstSeg, first, firstRank []int32
	if bare {
		firstSeg, first = make([]int32, width), make([]int32, width)
		for i := range first {
			first[i] = -1
		}
		if rank != nil {
			firstRank = make([]int32, width)
		}
		for j, s := range segs {
			ks := keys[j][:s.nRows]
			if rank == nil {
				for r, k := range ks {
					if i := k - lo; first[i] < 0 {
						firstSeg[i], first[i] = int32(si+j), int32(r)
					}
				}
				continue
			}
			rk := rank[j]
			for r, k := range ks {
				if i, x := k-lo, sign*rk[r]; first[i] < 0 || x < firstRank[i] {
					firstSeg[i], first[i], firstRank[i] = int32(si+j), int32(r), x
				}
			}
		}
	}
	na := len(needSum)
	sums := make([][]int64, na)
	mins := make([][]int64, na)
	maxs := make([][]int64, na)
	for a := range na {
		if needSum[a] {
			sm := make([]int64, width)
			for j, s := range segs {
				col := args[j][a][:s.nRows]
				for r, k := range keys[j][:s.nRows] {
					sm[k-lo] += col[r]
				}
			}
			sums[a] = sm
		}
		if needMM[a] {
			mn, mx := make([]int64, width), make([]int64, width)
			for i := range mn {
				mn[i], mx[i] = math.MaxInt64, math.MinInt64
			}
			// The builtins compile to conditional moves: no branch per row for
			// the predictor to miss on unordered data.
			for j, s := range segs {
				col := args[j][a][:s.nRows]
				for r, k := range keys[j][:s.nRows] {
					v, i := col[r], k-lo
					mn[i], mx[i] = min(mn[i], v), max(mx[i], v)
				}
			}
			mins[a], maxs[a] = mn, mx
		}
	}
	groups := 0
	for i := range width {
		if n[i] != 0 {
			groups++
		}
	}
	// fill writes the statistics of the group at key place i.
	fill := func(i int, st []int64, abs []uint64) {
		for a := range na {
			st[na+a], st[2*na+a] = math.MaxInt64, math.MinInt64
			if sums[a] != nil {
				st[a] = sums[a][i]
				// The bound the zone maps proved, standing in for the exact
				// sum of |v| a later merge checks against.
				abs[a] = uint64(n[i]) * bound[a]
			}
			if mins[a] != nil {
				st[na+a], st[2*na+a] = mins[a][i], maxs[a][i]
			}
		}
	}
	if t.sorted {
		t.na = na
		t.keys = make([]int64, 0, groups)
		t.runs = make([]segGroupRun, 0, groups)
		t.stats, t.abs = make([]int64, 3*na*groups), make([]uint64, na*groups)
		for i := range width {
			if n[i] == 0 {
				continue
			}
			g := len(t.keys)
			run := segGroupRun{n: n[i], lastSeg: lastSeg[i], lastRow: last[i]}
			if first != nil {
				run.firstSeg, run.firstRow = firstSeg[i], first[i]
			}
			t.keys, t.runs = append(t.keys, lo+int64(i)), append(t.runs, run)
			fill(i, t.stats[3*na*g:3*na*(g+1)], t.abs[na*g:na*(g+1)])
		}
		return true
	}
	// Every group's per-column slices are carved from two shared arrays rather
	// than four allocations per group.
	ints := make([]int64, 3*na*groups)
	uints := make([]uint64, na*groups)
	t.accs = make([]segGroupAcc, 0, groups)
	t.keys = make([]int64, 0, groups)
	for i := range width {
		if n[i] == 0 {
			continue
		}
		g := t.at(lo + int64(i))
		g.n, g.lastSeg, g.lastRow = n[i], int(lastSeg[i]), int(last[i])
		if first != nil {
			g.firstSeg, g.firstRow = int(firstSeg[i]), int(first[i])
		}
		if firstRank != nil {
			g.firstRank = firstRank[i]
		}
		st := ints[: 3*na : 3*na]
		g.sums, g.mins, g.maxs, ints = st[:na:na], st[na:2*na:2*na], st[2*na:3*na:3*na], ints[3*na:]
		g.abs, uints = uints[:na:na], uints[na:]
		fill(i, st, g.abs)
	}
	return true
}

func segAbs(v int64) uint64 {
	if v < 0 {
		return uint64(-(v + 1)) + 1
	}
	return uint64(v)
}

// segRealKeysGroup reports whether REAL keys, as bits, group as their values
// do: no NULL (a NaN), and no -0.0, which is 0.0's group under another
// pattern.
func segRealKeysGroup(keys []int64) bool {
	for _, k := range keys {
		if f := math.Float64frombits(uint64(k)); f != f || k == math.MinInt64 {
			return false
		}
	}
	return true
}

// segGroupKeys is the computed key of each of s's rows: low over the
// segment's column blocks, handing back the key register, svc running its
// service blocks. false when a column is not a clean INTEGER block, or the
// key overflowed.
func (m *vdbe) segGroupKeys(s *segment, low *segLowered, ipk int, regs []int64, svc *segSvcRunner) ([]int64, bool) {
	keys := make([]int64, s.nRows)
	if s.nRows == 0 {
		return keys, true
	}
	blocks, isRowid, ok := segProgColumns(s, low.cols, low.nullCol, ipk)
	if !ok {
		return nil, false
	}
	for i := range blocks {
		if isRowid[i] {
			blocks[i] = make([]int64, s.nRows)
			for r := range blocks[i] {
				blocks[i][r] = int64(s.Rowid(r))
			}
		}
	}
	kern := segProgKernel(low)
	if kern == nil {
		return nil, false
	}
	local := slices.Clone(regs)
	var out, ovf int64
	args := &jit.ProgArgs{N: int64(s.nRows), Regs: &local[0], Out: &out, Overflow: &ovf, Sel: &keys[0]}
	for i, b := range blocks {
		if len(b) < s.nRows {
			return nil, false
		}
		args.Col[i] = &b[0]
	}
	if !segCallKernel(kern, args, svc, low.blocks, s, local) || ovf != 0 || int(out) != s.nRows {
		return nil, false
	}
	return keys, true
}
