// Package engine implements the sorter cursor: an insertion-ordered list of
// rows stably sorted by an ORDER BY key. Results never depend on which sorter
// site does the sorting, as all sites use orderTermLess.
package engine

import (
	"cmp"
	"slices"
	"unsafe"
)

// sorterKeyInfo describes an ORDER BY key: number of key columns, DESC flags,
// NULLS placement, and collations per column.
type sorterKeyInfo struct {
	nKey  int
	desc  []bool       // len == nKey
	nulls []NullsOrder // len == nKey
	coll  []string     // len == nKey

	// bound is the number of leading sorted rows to keep (OFFSET+LIMIT for
	// ORDER BY ... LIMIT queries). When > 0, the sorter is a bounded max-heap.
	// 0 means unbounded (keep everything, full stable sort).
	bound int

	// explain is what C SQLite's "USE TEMP B-TREE FOR %s" line names this
	// sort by ("ORDER BY", "GROUP BY"), "" where C sorts nothing because its
	// loop already delivers the order.
	explain string

	// nOBSat is how many leading key columns the loop already delivers in
	// order (select.c's nOBSat): each run of rows equal on them is sorted on
	// its own.
	nOBSat int
	// cut ends a run wherever those columns change, either way: a term the
	// loop delivers through a pinned term that converts the column admits
	// values that compare unequal as stored in any order, and C's
	// pushOntoSorter flushes its batch at each change.
	cut bool

	// results: the drain hands each sorted row out as a result row, so the
	// machine makes room for all of them at once.
	results bool
}

// sorterEntry is one row a sorter holds: its ORDER BY key columns (compared
// by (*vdbeSorter).sort, never themselves returned to the caller) and its
// payload (output) columns (returned via OpSorterData/OpRecordColumn once
// sorted).
type sorterEntry struct {
	key []Value
	row []Value
	seq int // insertion order, the stable tie-break when keys compare equal
}

// vdbeSorter is the sorter cursor OpSorterOpen creates: an insertion-ordered
// list of entries (insert, called by OpSorterInsert) that sort orders, after
// which data/next walk it like any other cursor (OpSorterData/OpSorterNext).
type vdbeSorter struct {
	keyInfo sorterKeyInfo
	enc     TextEncoding // the database's text encoding; BINARY order depends on it (utf16.go)
	// entries is a bounded sorter's heap. An unbounded one appends to blocks
	// instead, so that growing it never copies the entries it holds; or, while
	// every row is a whole record of recW values (insert), copies the records
	// into recs, recW values a row, and keeps no entry at all.
	entries []sorterEntry
	blocks  [][]sorterEntry
	recs    [][]Value
	recW    int
	n       int
	order   []int32 // the entries' positions in sorted order, once sorted
	// sorted is an unbounded sorter's rows, each width values, copied into
	// sorted order once sorted (gather), so that the drain reads them in
	// the order they are laid out.
	sorted  []Value
	width   int
	pos     int
	nextSeq int // monotonic insertion counter (stable tie-break)
}

// sorterBlockShift sets how many entries an unbounded sorter's block holds.
const sorterBlockShift = 12

// entry is the entry at position i: the heap's, the blocks', or the one
// recs holds.
func (s *vdbeSorter) entry(i int32) sorterEntry {
	if s.keyInfo.bound > 0 {
		return s.entries[i]
	}
	if w := s.recW; w > 0 {
		r := s.recs[i>>sorterBlockShift][int(i&(1<<sorterBlockShift-1))*w:][:w:w]
		nk := s.keyInfo.nKey
		return sorterEntry{key: r[:nk:nk], row: r[nk:], seq: int(i)}
	}
	return s.blocks[i>>sorterBlockShift][i&(1<<sorterBlockShift-1)]
}

// keyLess compares two ORDER BY key tuples under this sorter's comparator
// alone -- per-column DESC direction, NULLS placement and collation, falling
// through to the next column on a tie -- reporting whether a sorts before b and
// whether they tie on EVERY key column (in which case less is meaningless and
// the caller applies the insertion-order tie-break).
func (s *vdbeSorter) keyLess(a, b []Value) (less, tie bool) {
	return s.keyLessN(a, b, s.keyInfo.nKey)
}

// keyLessN is keyLess on the first n key columns.
func (s *vdbeSorter) keyLessN(a, b []Value, n int) (less, tie bool) {
	for k := 0; k < n; k++ {
		ot := OrderTerm{Desc: s.keyInfo.desc[k], Nulls: s.keyInfo.nulls[k]}
		l, equal := orderTermLess(ot, a[k], b[k], atOrEmpty(s.keyInfo.coll, k), s.enc)
		if equal {
			continue
		}
		return l, false
	}
	return false, true
}

// entryBefore reports whether entry a sorts strictly before entry b under the
// TOTAL order this sorter imposes: the ORDER BY key comparator first, ties
// broken by insertion order (seq). This is the exact order sort.SliceStable
// produces over insertion-ordered entries, so the bounded and unbounded paths
// agree byte-for-byte.
func (s *vdbeSorter) entryBefore(a, b sorterEntry) bool {
	less, tie := s.keyLess(a.key, b.key)
	if tie {
		return a.seq < b.seq
	}
	return less
}

// loses reports whether a row would be thrown away by insert, allowing the
// caller to skip building its record. For bounded sorts, a new row loses if it
// doesn't beat the largest entry held (ties lose).
func (s *vdbeSorter) loses(key []Value) bool {
	if s.keyInfo.bound <= 0 || len(s.entries) < s.keyInfo.bound {
		return false
	}
	// keyLess reports false on a tie; this row's seq is larger than all held seq.
	less, _ := s.keyLess(key, s.entries[0].key)
	return !less
}

// done reports a full bounded sorter whose largest held key sorts before key
// on the nOBSat terms the loop delivers in order, so that no row from here on
// can be kept.
func (s *vdbeSorter) done(key []Value) bool {
	n := s.keyInfo.nOBSat
	if n <= 0 || s.keyInfo.bound <= 0 || len(s.entries) < s.keyInfo.bound {
		return false
	}
	less, tie := s.keyLessN(s.entries[0].key, key, n)
	return less && !tie
}

// sorterRunBound is the bound of a sorter whose LIMIT and OFFSET counters the
// program codes: OP_OffsetLimit's sum, 0 (unbounded) for a LIMIT that is not
// positive or a sum past the largest int.
func sorterRunBound(limit, offset int64) int {
	if limit <= 0 {
		return 0
	}
	sum := limit + max(offset, 0)
	if sum < limit || sum > int64(^uint(0)>>1) {
		return 0
	}
	return int(sum)
}

// newSorter creates an empty sorter cursor for the given key shape.
func newSorter(ki *sorterKeyInfo, enc TextEncoding) *vdbeSorter {
	return &vdbeSorter{keyInfo: *ki, enc: enc}
}

// insert appends a record (key columns first, then payload) as a new entry,
// reporting whether it keeps a copy of rec, so that rec's memory is the
// caller's again.
func (s *vdbeSorter) insert(rec []Value) bool {
	if w := len(rec); s.keyInfo.bound <= 0 && len(s.blocks) == 0 && w > 0 && (s.n == 0 || w == s.recW) {
		s.recW = w
		nb := len(s.recs)
		if nb == 0 || len(s.recs[nb-1]) == w<<sorterBlockShift {
			// The first block grows as a slice does, so a small sort stays small.
			c := 0
			if nb > 0 {
				c = w << sorterBlockShift
			}
			s.recs = append(s.recs, make([]Value, 0, c))
			nb++
		}
		s.recs[nb-1] = append(s.recs[nb-1], rec...)
		s.n++
		s.nextSeq++
		return true
	}
	s.insertKeyRow(rec[:s.keyInfo.nKey], rec[s.keyInfo.nKey:])
	return false
}

// insertKeyRow is insert for a payload kept apart from its key: the entry
// reads row as it is when the sorter is drained.
func (s *vdbeSorter) insertKeyRow(key, row []Value) {
	if s.recW > 0 {
		// The rows so far become entries, which hold any shape of row.
		for i := range int32(s.n) {
			s.appendEntry(s.entry(i))
		}
		s.recs, s.recW = nil, 0
	}
	e := sorterEntry{key: key, row: row, seq: s.nextSeq}
	s.nextSeq++

	b := s.keyInfo.bound
	if b <= 0 {
		s.appendEntry(e)
		s.n++
		return
	}
	// Bounded top-N: keep only the b entries smallest under entryBefore, in a
	// max-heap (s.entries[0] is the current largest -- the first to evict). While
	// under capacity, push; once full, an entry that sorts before the current max
	// replaces it. Cost is O(n·log b), and the retained set is exactly the b
	// smallest, which sort() then orders.
	if len(s.entries) < b {
		s.entries = append(s.entries, e)
		s.siftUp(len(s.entries) - 1)
		return
	}
	if s.entryBefore(e, s.entries[0]) {
		s.entries[0] = e
		s.siftDown(0)
	}
}

// appendEntry appends e to an unbounded sorter's blocks.
func (s *vdbeSorter) appendEntry(e sorterEntry) {
	nb := len(s.blocks)
	if nb == 0 || len(s.blocks[nb-1]) == 1<<sorterBlockShift {
		// The first block grows as a slice does, so a small sort stays small.
		c := 0
		if nb > 0 {
			c = 1 << sorterBlockShift
		}
		s.blocks = append(s.blocks, make([]sorterEntry, 0, c))
		nb++
	}
	s.blocks[nb-1] = append(s.blocks[nb-1], e)
}

// siftUp/siftDown maintain s.entries as a MAX-heap under entryBefore (the root
// is the entry that sorts LAST). Used only on the bounded path.
func (s *vdbeSorter) siftUp(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if !s.entryBefore(s.entries[p], s.entries[i]) { // parent already >= child
			break
		}
		s.entries[p], s.entries[i] = s.entries[i], s.entries[p]
		i = p
	}
}

func (s *vdbeSorter) siftDown(i int) {
	n := len(s.entries)
	for {
		largest, l, r := i, 2*i+1, 2*i+2
		if l < n && s.entryBefore(s.entries[largest], s.entries[l]) {
			largest = l
		}
		if r < n && s.entryBefore(s.entries[largest], s.entries[r]) {
			largest = r
		}
		if largest == i {
			break
		}
		s.entries[i], s.entries[largest] = s.entries[largest], s.entries[i]
		i = largest
	}
}

// sort stably orders the entries by key: comparing each ORDER BY column in
// turn with orderTermLess (value_compare.go -- per-column collation (coll),
// DESC-flag direction, and per-column NULLS FIRST/LAST placement, defaulting
// to NULLs-lowest storage-class ordering when no explicit NULLS clause was
// given), falling through to the next key column on a tie, and preserving
// original (scan/insertion) order once every key column ties. Every other
// ORDER BY sort site in this engine -- compound ORDER BY
// (vdbe_compound_codegen.go), GROUP BY/DISTINCT (vdbe_group_distinct.go),
// recursive-CTE ordering (cte.go) -- runs the identical shape:
//
//	sort.SliceStable(rows, func(i, j int) bool {
//	    for k, ot := range orderBy {
//	        less, equal := orderTermLess(ot, keys[i][k], keys[j][k], orderColl[k])
//	        if equal { continue }
//	        return less
//	    }
//	    return false
//	})
//
// so a tie breaks the same way at all of them for the same input rows (all
// scan in the same ascending-rowid order before sorting, and all use a stable
// sort algorithm).
//
// It reports whether the sorter has any entries at all -- mirroring
// OpRewind's "jump if empty" convention: false with zero entries (nothing to
// drain), true otherwise, with the first sorted entry now current (pos==0).
func (s *vdbeSorter) sort(stop *sortStop) bool {
	n := s.n
	if s.keyInfo.bound > 0 {
		n = len(s.entries)
	}
	s.order = make([]int32, n)
	for i := range s.order {
		s.order[i] = int32(i)
	}
	if k := s.keyInfo.nOBSat; k > 0 && s.keyInfo.bound <= 0 {
		s.sortRuns(k, stop)
	} else {
		s.sortOrder(s.order, stop)
	}
	if s.keyInfo.bound <= 0 && n >= sortKeyRadixMin {
		s.gather()
	}
	s.pos = 0
	return n > 0
}

// gather copies the rows into sorted, in sorted order, where they are all
// the same width, and lets the entries go.
func (s *vdbeSorter) gather() {
	w := s.recW - s.keyInfo.nKey
	if s.recW == 0 {
		w = len(s.blocks[0][0].row)
		for _, b := range s.blocks {
			for i := range b {
				if len(b[i].row) != w {
					return
				}
			}
		}
	}
	if w <= 0 {
		return
	}
	// Each row is read from wherever it was inserted: first where each one
	// starts, then its values. Two short loops keep many of those reads in
	// flight at once, where one loop doing both waited on each in turn.
	at := make([]*Value, len(s.order))
	for j, i := range s.order {
		at[j] = unsafe.SliceData(s.entry(i).row)
	}
	sorted := make([]Value, len(at)*w)
	for j, p := range at {
		dst := sorted[j*w : (j+1)*w : (j+1)*w]
		for k, v := range unsafe.Slice(p, w) {
			dst[k] = v
		}
	}
	s.sorted, s.width, s.blocks, s.recs = sorted, w, nil, nil
}

// sortRuns sorts each run of entries equal on the first n key columns, which
// the loop delivered in order. Rows out of that order are sorted whole, as the
// order entryBefore sets does not depend on how they arrived.
func (s *vdbeSorter) sortRuns(n int, stop *sortStop) {
	ord := s.order
	start := 0
	for i := 1; i < len(ord); i++ {
		less, tie := s.keyLessN(s.entry(ord[start]).key, s.entry(ord[i]).key, n)
		switch {
		case tie:
			continue
		case !less && !s.keyInfo.cut:
			for j := range ord {
				ord[j] = int32(j)
			}
			s.sortOrder(ord, stop)
			return
		}
		s.sortOrder(ord[start:i], stop)
		start = i
	}
	s.sortOrder(ord[start:], stop)
}

// sortOrder puts the entries ord names in entryBefore's order. entryBefore
// is a strict TOTAL order (key comparator, then insertion seq), so any sort
// reproduces the stable order exactly -- and, on the bounded path where
// insert's max-heap has scrambled insertion order, the explicit seq tie-break
// is what keeps ties byte-identical to a full stable sort of the whole input.
func (s *vdbeSorter) sortOrder(ord []int32, stop *sortStop) {
	if len(ord) < 2 {
		return
	}
	if !s.intKeys(ord) {
		if s.keyInfo.bound <= 0 && len(ord) >= sortKeyRadixMin && s.byteOrdered() {
			// An unbounded sorter's positions are its insertion order, which
			// sortBySortKeys keeps for ties.
			perm := make([]int, len(ord))
			for i := range perm {
				perm[i] = i
			}
			at := func(i, k int) Value { return s.entry(ord[i]).key[k] }
			if sortBySortKeys(perm, s.keyInfo.nKey, at, func(k int) bool { return s.keyInfo.desc[k] }, stop) {
				sorted := make([]int32, len(ord))
				for j, i := range perm {
					sorted[j] = ord[i]
				}
				copy(ord, sorted)
				return
			}
		}
		slices.SortFunc(ord, func(a, b int32) int {
			if stop.now() {
				return 0
			}
			ea, eb := s.entry(a), s.entry(b)
			switch less, tie := s.keyLess(ea.key, eb.key); {
			case tie:
				return cmp.Compare(ea.seq, eb.seq)
			case less:
				return -1
			}
			return 1
		})
		return
	}
	// Every key an INTEGER, which orders the same under any collation and
	// NULLS placement: compared directly rather than through orderTermLess.
	desc := s.keyInfo.desc
	if s.keyInfo.bound <= 0 && len(ord) >= sortKeyRadixMin {
		// An unbounded sorter's positions are its insertion order: sorted a
		// key column at a time from the last, by radix, each pass keeping
		// the order of the rows it leaves tied.
		n := len(ord)
		kp, tp := getScratchU64(n), getScratchU64(n)
		defer scratchU64.Put(kp)
		defer scratchU64.Put(tp)
		keys, tk := *kp, *tp
		out := ord
		for k := s.keyInfo.nKey - 1; k >= 0 && !stop.now(); k-- {
			flip := uint64(1) << 63
			if desc[k] {
				flip = 1<<63 - 1
			}
			for j, i := range out {
				keys[j] = uint64(s.entry(i).key[k].I) ^ flip
			}
			out, _ = radixOrderKeys(keys, tk, out)
		}
		copy(ord, out)
		return
	}
	slices.SortFunc(ord, func(a, b int32) int {
		if stop.now() {
			return 0
		}
		ea, eb := s.entry(a), s.entry(b)
		for k := range ea.key {
			if c := cmp.Compare(ea.key[k].I, eb.key[k].I); c != 0 {
				if desc[k] {
					return -c
				}
				return c
			}
		}
		return cmp.Compare(ea.seq, eb.seq)
	})
}

// byteOrdered reports whether the keys appendSortKey builds order this
// sorter's rows as orderTermLess does: BINARY collations, default NULLS
// placement, in a UTF-8 database.
func (s *vdbeSorter) byteOrdered() bool {
	if isUTF16(s.enc) || s.keyInfo.nKey == 0 {
		return false
	}
	for k := range s.keyInfo.nKey {
		if k < len(s.keyInfo.nulls) && s.keyInfo.nulls[k] != NullsDefault || !binaryCollation(atOrEmpty(s.keyInfo.coll, k)) {
			return false
		}
	}
	return true
}

// intKeys reports whether every key column of every entry ord names is an
// INTEGER.
func (s *vdbeSorter) intKeys(ord []int32) bool {
	for _, i := range ord {
		for _, v := range s.entry(i).key {
			if v.Typ != Int {
				return false
			}
		}
	}
	return s.keyInfo.nKey > 0
}

// data returns the current (post-sort) entry's payload columns.
func (s *vdbeSorter) data() []Value {
	if w := s.width; w > 0 {
		return s.sorted[s.pos*w : (s.pos+1)*w : (s.pos+1)*w]
	}
	return s.entry(s.order[s.pos]).row
}

// next advances to the next sorted entry, reporting whether one exists --
// mirroring vdbeCursor.advance's/OpNext's "is there another row" convention.
func (s *vdbeSorter) next() bool {
	s.pos++
	return s.pos < len(s.order)
}
