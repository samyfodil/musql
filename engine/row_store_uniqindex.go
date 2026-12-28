package engine

import (
	"encoding/binary"
	"math"
	"slices"
)

// Package engine implements a UNIQUE INDEX conflict probe for row store writes.
// A key maps to candidate rowids that may conflict; a comparator re-checks each.
// Supports BINARY, NOCASE, and RTRIM collations. Null keys are excluded.
// The index is maintained by put/drop/clear. It is found by the key it is over
// (uniqIndexOn), not by the indexMeta that asked for it: a ROLLBACK puts a copy
// in place of each indexMeta and leaves the store, whose rows it undoes.
//
// An expression or partial index's (exprConflictCandidates) holds the entries
// of the rows its WHERE admits, computed by entry, and is found by its name.
// Its programs address columns by position: dropUnaskedUniqIndexes drops it
// where an index of that name, or a column's place, may change.
type rsUniqIndex struct {
	cols  []int   // nil with entry
	colls []uint8 // uqBinary, uqNocase or uqRtrim, per key column
	name  string
	entry func(rowid uint64, vals []Value) ([]Value, bool, error)
	ipk   int
	keys  map[string][]uint64
	loose []uint64
	buf   []byte
	cand  []Value
}

const (
	uqBinary uint8 = iota
	uqNocase
	uqRtrim
)

// uniqConflictCandidates is the rowids that may hold cand's key in idx, or false
// when this store cannot answer and the caller must scan.
func (s *rowStore) uniqConflictCandidates(tbl *tableMeta, idx *indexMeta, cand []Value, enc TextEncoding) ([]uint64, bool) {
	if s == nil || isUTF16(enc) {
		return nil, false
	}
	colls, ok := uniqCollations(idx)
	if !ok {
		return nil, false
	}
	ix := s.uniqIndexOn(idx.colIdx, colls, tbl.ipkIndex)
	if ix == nil {
		if rowids, ok := s.segUniqCandidates(tbl, idx.colIdx, colls, cand); ok {
			return rowids, true
		}
		ix = s.buildUniqIndex(idx.colIdx, colls, tbl.ipkIndex)
	}
	return ix.candidates(cand)
}

// exprConflictCandidates is uniqConflictCandidates for the UNIQUE expression or
// partial index idx, where the row being written has the entry key. Its plain
// key columns are sought in the segments, whose rows outside the WHERE are
// candidates too.
func (s *rowStore) exprConflictCandidates(db *DB, tbl *tableMeta, idx *indexMeta, key []Value) ([]uint64, bool) {
	if s == nil || isUTF16(db.encoding()) {
		return nil, false
	}
	colls, ok := uniqCollations(idx)
	if !ok {
		return nil, false
	}
	if ix := s.exprUniqIndex(idx); ix != nil {
		return ix.candidates(key)
	}
	var cols []int
	var colColls []uint8
	var cand []Value
	for i, k := range idx.keys {
		if k.colIdx >= 0 {
			cols, colColls, cand = append(cols, k.colIdx), append(colColls, colls[i]), append(cand, key[i])
		}
	}
	if rowids, ok := s.segUniqCandidates(tbl, cols, colColls, cand); ok {
		return rowids, true
	}
	// Not tbl itself: a ROLLBACK puts another in its place, and an ALTER changes it.
	at := &tableMeta{name: tbl.name, cols: tbl.cols, ipkIndex: tbl.ipkIndex, withoutRowid: tbl.withoutRowid}
	ix := &rsUniqIndex{colls: colls, name: idx.name, entry: uniqEntryFunc(at, idx), keys: map[string][]uint64{}}
	return s.fillUniqIndex(ix).candidates(key)
}

// exprUniqIndex is the conflict index s holds for the expression or partial
// index idx, or nil.
func (s *rowStore) exprUniqIndex(idx *indexMeta) *rsUniqIndex {
	if s == nil {
		return nil
	}
	for _, ix := range s.uqIdx {
		if ix.entry != nil && ix.name == idx.name {
			return ix
		}
	}
	return nil
}

// candidates is the rowids ix holds under cand.
func (ix *rsUniqIndex) candidates(cand []Value) ([]uint64, bool) {
	key, keyed := ix.keyOf(cand)
	if !keyed {
		return nil, false
	}
	hits := ix.keys[string(key)]
	if len(ix.loose) == 0 {
		return hits, true
	}
	out := make([]uint64, 0, len(hits)+len(ix.loose))
	out = append(out, hits...)
	return append(out, ix.loose...), true
}

// segUniqCandidates is uniqConflictCandidates from the segments' own column
// index, by the key column the fewest committed rows match: building the
// conflict index reads the whole table, for a transaction that writes one row
// too. false where no key column can be asked, and once the seeks have cost a
// 32nd of building it, so that a bulk write builds it having lost little.
func (s *rowStore) segUniqCandidates(tbl *tableMeta, cols []int, colls []uint8, cand []Value) ([]uint64, bool) {
	if i := slices.Index(cols, tbl.ipkIndex); i >= 0 && cand[i].Typ == Int {
		return []uint64{uint64(cand[i].I)}, true // the rowid's alias names the one row
	}
	if s.seg == nil || s.seg.rp == nil || s.seg.rp.segs == nil {
		return nil, false
	}
	at, least := -1, math.MaxInt
	for i, c := range cols {
		if c == tbl.ipkIndex || cand[i].Typ == Text && colls[i] != uqBinary || tbl.cols[c].IsGenerated() && !tbl.cols[c].GeneratedStored {
			continue // stored NULL; the index holds bytes, and no VIRTUAL column
		}
		if n := s.segEqEstimate(c, cand[i]); n < least {
			at, least = i, n
		}
	}
	if at < 0 {
		return nil, false
	}
	base := s.seg.rp.segs
	rows, walked := len(s.m), len(s.m)
	for _, sg := range base.byRoot[s.seg.root] {
		rows += sg.nRows
	}
	if ti, ok := base.tableOf[s.seg.root]; ok && base.delta != nil {
		rows += len(base.delta.live[ti])
		walked += base.delta.eqWalk(ti, cols[at])
	}
	s.uqWork += uniqSeekCost + least + walked/uniqWalkShare
	if s.uqWork > rows/32 {
		return nil, false
	}
	return s.segEqRowids(cols[at], cand[at])
}

// What a seek costs, in rows added to a conflict index, 270 to 740 ns each at
// 500,000 rows: 0.5 to 8 us for the seek, and 20 to 50 ns for each written row
// tested beside it.
const (
	uniqSeekCost  = 8
	uniqWalkShare = 16
)

// uniqCollations maps the collations of idx's key onto the three this index can
// normalize for, or false.
func uniqCollations(idx *indexMeta) ([]uint8, bool) {
	n := len(idx.colIdx)
	if idx.exprOrPartial {
		n = len(idx.keys)
	}
	colls := make([]uint8, n)
	for i := range colls {
		coll := atOrEmpty(idx.colCollation, i)
		if idx.exprOrPartial {
			coll = idx.keys[i].collation
		}
		switch c := effectiveCollation(coll); {
		case asciiEqualFold(c, "BINARY"):
			colls[i] = uqBinary
		case asciiEqualFold(c, "NOCASE"):
			colls[i] = uqNocase
		case asciiEqualFold(c, "RTRIM"):
			colls[i] = uqRtrim
		default:
			return nil, false
		}
	}
	return colls, true
}

// uniqIndexOn is the conflict index s holds over cols under colls, in a table
// whose INTEGER PRIMARY KEY is column ipk, or nil.
func (s *rowStore) uniqIndexOn(cols []int, colls []uint8, ipk int) *rsUniqIndex {
	for _, ix := range s.uqIdx {
		if ix.ipk == ipk && slices.Equal(ix.cols, cols) && slices.Equal(ix.colls, colls) {
			return ix
		}
	}
	return nil
}

// dropUnaskedUniqIndexes drops the conflict indexes of tbl's store that no
// UNIQUE index finds its conflicts in, after a change of the schema: they would
// stay, and every write maintain them. An expression or partial index's, which
// has no cols, always goes: the columns its programs read may have moved.
func (db *DB) dropUnaskedUniqIndexes(tbl *tableMeta) {
	if tbl.rows == nil {
		return
	}
	tbl.rows.uqIdx = slices.DeleteFunc(tbl.rows.uqIdx, func(ix *rsUniqIndex) bool {
		return ix.ipk != tbl.ipkIndex || !slices.ContainsFunc(db.indexes, func(idx *indexMeta) bool {
			if !idx.unique || idx.exprOrPartial || !slices.Equal(idx.colIdx, ix.cols) || !indexBelongsTo(idx, tbl) {
				return false
			}
			colls, ok := uniqCollations(idx)
			return ok && slices.Equal(colls, ix.colls)
		})
	})
}

func (s *rowStore) buildUniqIndex(cols []int, colls []uint8, ipk int) *rsUniqIndex {
	return s.fillUniqIndex(&rsUniqIndex{
		cols:  slices.Clone(cols),
		colls: colls,
		ipk:   ipk,
		keys:  make(map[string][]uint64, len(s.m)),
	})
}

// fillUniqIndex adds every row of s to ix, and ix to the ones s keeps.
func (s *rowStore) fillUniqIndex(ix *rsUniqIndex) *rsUniqIndex {
	for rid, vals := range s.all() {
		ix.add(rid, vals)
	}
	s.uqIdx = append(s.uqIdx, ix)
	return ix
}

// rowKey is the key of stored row vals under rowid, false when it has a NULL
// component (it conflicts with nothing), and loose when it cannot be keyed.
func (ix *rsUniqIndex) rowKey(rowid uint64, vals []Value) (key []byte, ok, loose bool) {
	if ix.entry != nil {
		cand, in, _ := ix.entry(rowid, vals)
		if !in {
			return nil, false, false
		}
		key, keyed := ix.keyOf(cand)
		return key, keyed, !keyed
	}
	cand := ix.cand[:0]
	for _, c := range ix.cols {
		if c < 0 || c >= len(vals) {
			return nil, false, true
		}
		v := vals[c]
		if c == ix.ipk && v.Typ == Null {
			v = Value{Typ: Int, I: int64(rowid)} // indexColumnValue's rule
		}
		if v.Typ == Null {
			return nil, false, false
		}
		cand = append(cand, v)
	}
	ix.cand = cand
	key, keyed := ix.keyOf(cand)
	return key, keyed, !keyed
}

// keyOf encodes a key's values, false when one of them cannot be keyed (a NaN).
// The result aliases ix.buf.
func (ix *rsUniqIndex) keyOf(vals []Value) ([]byte, bool) {
	b := ix.buf[:0]
	for i, v := range vals {
		switch v.Typ {
		case Null:
			b = append(b, 'z') // never matches a stored key, which has no NULL
		case Int:
			b = binary.LittleEndian.AppendUint64(append(b, 'n'), uint64(v.I))
		case Float:
			f := v.F
			if math.IsNaN(f) {
				return nil, false
			}
			if f == math.Trunc(f) && f >= -(1<<63) && f < 1<<63 {
				b = binary.LittleEndian.AppendUint64(append(b, 'n'), uint64(int64(f)))
			} else {
				b = binary.LittleEndian.AppendUint64(append(b, 'f'), math.Float64bits(f))
			}
		case Text:
			t := v.S
			if ix.colls[i] == uqRtrim {
				t = rtrimTrailingSpaces(t)
			}
			b = binary.LittleEndian.AppendUint32(append(b, 't'), uint32(len(t)))
			if ix.colls[i] == uqNocase {
				for _, c := range t {
					b = append(b, asciiLowerByte(c))
				}
			} else {
				b = append(b, t...)
			}
		case Blob:
			b = binary.LittleEndian.AppendUint32(append(b, 'b'), uint32(len(v.S)))
			b = append(b, v.S...)
		default:
			return nil, false
		}
	}
	ix.buf = b
	return b, true
}

func (ix *rsUniqIndex) add(rowid uint64, vals []Value) {
	key, ok, loose := ix.rowKey(rowid, vals)
	switch {
	case loose:
		ix.loose = append(ix.loose, rowid)
	case ok:
		ix.keys[string(key)] = append(ix.keys[string(key)], rowid)
	}
}

func (ix *rsUniqIndex) remove(rowid uint64, vals []Value) {
	key, ok, loose := ix.rowKey(rowid, vals)
	switch {
	case loose:
		ix.loose = slices.DeleteFunc(ix.loose, func(r uint64) bool { return r == rowid })
	case ok:
		k := string(key)
		list := slices.DeleteFunc(ix.keys[k], func(r uint64) bool { return r == rowid })
		if len(list) == 0 {
			delete(ix.keys, k)
		} else {
			ix.keys[k] = list
		}
	}
}

// noteUniqWrite maintains every built unique index across one row write: old is
// the row being replaced (nil for an insert), neu the row now stored (nil for a
// delete).
func (s *rowStore) noteUniqWrite(rowid uint64, old, neu []Value) {
	for _, ix := range s.uqIdx {
		if old != nil {
			ix.remove(rowid, old)
		}
		if neu != nil {
			ix.add(rowid, neu)
		}
	}
}
