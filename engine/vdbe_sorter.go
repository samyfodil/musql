// Package engine implements the sorter cursor: an insertion-ordered list of
// rows stably sorted by an ORDER BY key. Results never depend on which sorter
// site does the sorting, as all sites use orderTermLess.
package engine

import (
	"cmp"
	"slices"
	"sort"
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
// list of entries (insert, called by OpSorterInsert) that sort reorders in
// place, after which data/next walk it like any other cursor (OpSorterData/
// OpSorterNext).
type vdbeSorter struct {
	keyInfo sorterKeyInfo
	enc     TextEncoding // the database's text encoding; BINARY order depends on it (utf16.go)
	entries []sorterEntry
	pos     int
	nextSeq int // monotonic insertion counter (stable tie-break)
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

// newSorter creates an empty sorter cursor for the given key shape.
func newSorter(ki *sorterKeyInfo, enc TextEncoding) *vdbeSorter {
	return &vdbeSorter{keyInfo: *ki, enc: enc}
}

// insert appends a record (key columns first, then payload) as a new entry.
func (s *vdbeSorter) insert(rec []Value) {
	s.insertKeyRow(rec[:s.keyInfo.nKey], rec[s.keyInfo.nKey:])
}

// insertKeyRow is insert for a payload kept apart from its key: the entry
// reads row as it is when the sorter is drained.
func (s *vdbeSorter) insertKeyRow(key, row []Value) {
	e := sorterEntry{key: key, row: row, seq: s.nextSeq}
	s.nextSeq++

	b := s.keyInfo.bound
	if b <= 0 {
		s.entries = append(s.entries, e) // unbounded: keep everything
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

// sort stably reorders s.entries by key: comparing each ORDER BY column in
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
	if n := s.keyInfo.nOBSat; n > 0 && s.keyInfo.bound <= 0 {
		s.sortRuns(n, stop)
	} else {
		s.sortEntries(s.entries, stop)
	}
	s.pos = 0
	return len(s.entries) > 0
}

// sortRuns sorts each run of entries equal on the first n key columns, which
// the loop delivered in order. Rows out of that order are sorted whole, as the
// order entryBefore sets does not depend on how they arrived.
func (s *vdbeSorter) sortRuns(n int, stop *sortStop) {
	start := 0
	for i := 1; i < len(s.entries); i++ {
		less, tie := s.keyLessN(s.entries[start].key, s.entries[i].key, n)
		switch {
		case tie:
			continue
		case !less:
			s.sortEntries(s.entries, stop)
			return
		}
		s.sortEntries(s.entries[start:i], stop)
		start = i
	}
	s.sortEntries(s.entries[start:], stop)
}

// sortEntries puts es in entryBefore's order.
func (s *vdbeSorter) sortEntries(es []sorterEntry, stop *sortStop) {
	if len(es) < 2 {
		return
	}
	// entryBefore is a strict TOTAL order (key comparator, then insertion seq),
	// so an ordinary sort.Slice reproduces the stable order exactly -- and, on the
	// bounded path where insert's max-heap has scrambled insertion order, the
	// explicit seq tie-break is what keeps ties byte-identical to a full stable
	// sort of the whole input. seq is in insertion order for the unbounded path,
	// so this matches the previous sort.SliceStable there too.
	if s.intKeys(es) {
		// Every key an INTEGER, which orders the same under any collation and
		// NULLS placement: compared directly rather than through
		// orderTermLess, which was most of a GROUP BY's sort.
		desc := s.keyInfo.desc
		if len(es) >= sortKeyRadixMin && slices.IsSortedFunc(es, func(a, b sorterEntry) int { return cmp.Compare(a.seq, b.seq) }) {
			// In insertion order: sorted a key column at a time from the
			// last, by radix, each pass keeping the order of the rows it
			// leaves tied.
			perm := make([]int32, len(es))
			for i := range perm {
				perm[i] = int32(i)
			}
			var scratch []int32
			for k := len(es[0].key) - 1; k >= 0 && !stop.now(); k-- {
				d := k < len(desc) && desc[k]
				perm, scratch = radixSortByKeyWith(perm, scratch, func(i int32) int64 {
					if d {
						return ^es[i].key[k].I
					}
					return es[i].key[k].I
				})
			}
			sorted := make([]sorterEntry, len(es))
			for j, i := range perm {
				sorted[j] = es[i]
			}
			copy(es, sorted)
			return
		}
		slices.SortFunc(es, func(a, b sorterEntry) int {
			if stop.now() {
				return 0
			}
			for k := range a.key {
				if c := cmp.Compare(a.key[k].I, b.key[k].I); c != 0 {
					if desc[k] {
						return -c
					}
					return c
				}
			}
			return cmp.Compare(a.seq, b.seq)
		})
	} else {
		sort.Slice(es, func(i, j int) bool {
			return !stop.now() && s.entryBefore(es[i], es[j])
		})
	}
}

// intKeys reports whether every key column of every entry is an INTEGER.
func (s *vdbeSorter) intKeys(es []sorterEntry) bool {
	for _, e := range es {
		for _, v := range e.key {
			if v.Typ != Int {
				return false
			}
		}
	}
	return s.keyInfo.nKey > 0
}

// data returns the current (post-sort) entry's payload columns.
func (s *vdbeSorter) data() []Value {
	return s.entries[s.pos].row
}

// next advances to the next sorted entry, reporting whether one exists --
// mirroring vdbeCursor.advance's/OpNext's "is there another row" convention.
func (s *vdbeSorter) next() bool {
	s.pos++
	return s.pos < len(s.entries)
}
