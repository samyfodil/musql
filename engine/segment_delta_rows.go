package engine

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"iter"
	"maps"
	"slices"
	"sync"
)

// deltaRows is one table's live rows of a replayed delta, kept as the records
// the log holds: per rowid, where its record is. A row is decoded when it is
// read. Decoded, a row took 48 bytes a value and its own allocation, 4.5 times
// its bytes in the log, and the collector walked all of it at every cycle.
//
// A record is its length (4 bytes) and its bytes, as in a put.
type deltaRows struct {
	at map[int64]uint64
	// log is the replayed log, mapped: a reference is an offset into it.
	log []byte
	// own holds the records that are in no mapping -- a commit's of this
	// session, a catch-up's, a patched row's -- append-only, so a row decoded
	// from it stays good. A reference into it has deltaOwn set, then the
	// chunk's index and the offset in it.
	own [][]byte
	// held is the bytes of own a row is in, and waste those no row is in any
	// more: a row put again leaves its last record there (packed).
	held, waste int
	// sorted is every row in rowid order, kept until the next put or kill
	// (rowsFor): a transaction's statements each walk the same log.
	sorted []segOverlayRow
	// walk is every row in the order its record was written, which each builds
	// and which is kept until a row is put again or killed. In the map's order
	// every record was a cache miss, half of a scan over 700,000 rows.
	walk   []segOverlayRow
	walkMu sync.Mutex // readers of one view build it
	// writes counts the puts and kills, and changed is their rowids, in order,
	// since the first index over these rows was built (deltaEqEntry,
	// deltaPKRun). rewrote is where in changed the last one of a row that was
	// here already ends.
	writes  int
	indexed bool
	changed []int64
	rewrote int
}

const (
	deltaOwn = 1 << 63
	// own's chunks grow from the first size to the last: a pool of connections
	// holds a few rows each.
	deltaOwnFirst, deltaOwnChunk = 1 << 10, 1 << 16
	deltaOwnWaste                = 1 << 20
)

func newDeltaRows(log []byte) *deltaRows {
	return &deltaRows{at: map[int64]uint64{}, log: log}
}

func (d *deltaRows) len() int {
	if d == nil {
		return 0
	}
	return len(d.at)
}

func (d *deltaRows) has(rid int64) bool {
	if d == nil {
		return false
	}
	_, ok := d.at[rid]
	return ok
}

// keys is every live rowid, in no order.
func (d *deltaRows) keys() iter.Seq[int64] {
	if d == nil {
		return maps.Keys(map[int64]uint64(nil))
	}
	return maps.Keys(d.at)
}

// record is the record ref names.
func (d *deltaRows) record(ref uint64) []byte {
	b := d.log
	if ref&deltaOwn != 0 {
		b, ref = d.own[ref&^deltaOwn>>32], uint64(uint32(ref))
	}
	n := uint64(binary.LittleEndian.Uint32(b[ref:]))
	return b[ref+4 : ref+4+n : ref+4+n]
}

// decode is ref's row in buf's storage when it fits, the columns outside cols
// valueUnread. The record was checked when it was put (checkRecord).
func (d *deltaRows) decode(ref uint64, buf []Value, cols columnMask) []Value {
	vals, err := decodeRecordMaskedInto(d.record(ref), buf, cols)
	if err != nil {
		panic(fmt.Sprintf("engine: segment delta: a checked record no longer decodes: %v", err))
	}
	if cols != allColumns {
		for i := range vals {
			if !cols.has(i) {
				vals[i] = Value{Typ: valueUnread}
			}
		}
	}
	return vals
}

// get is rid's row, newly allocated: the caller may keep it.
func (d *deltaRows) get(rid int64) ([]Value, bool) { return d.getCols(rid, allColumns) }

func (d *deltaRows) getCols(rid int64, cols columnMask) ([]Value, bool) {
	if d == nil {
		return nil, false
	}
	ref, ok := d.at[rid]
	if !ok {
		return nil, false
	}
	return d.decode(ref, nil, cols), true
}

// row is get without the report, for a rid known to be there.
func (d *deltaRows) row(rid int64) []Value {
	v, _ := d.get(rid)
	return v
}

// each calls fn with every row, in the order they were written, in one buffer
// it reuses: fn may keep a value but not the slice.
func (d *deltaRows) each(cols columnMask, fn func(rid int64, vals []Value) bool) bool {
	if d == nil {
		return true
	}
	d.walkMu.Lock()
	if d.walk == nil {
		d.walk = make([]segOverlayRow, 0, len(d.at))
		for rid, ref := range d.at {
			d.walk = append(d.walk, segOverlayRow{rid, ref})
		}
		slices.SortFunc(d.walk, func(a, b segOverlayRow) int { return cmp.Compare(a.ref, b.ref) })
	}
	walk := d.walk
	d.walkMu.Unlock()
	var buf []Value
	for _, r := range walk {
		buf = d.decode(r.ref, buf, cols)
		if !fn(r.rowid, buf) {
			return false
		}
	}
	return true
}

// rowids is every live rowid, ascending.
func (d *deltaRows) rowids() []int64 {
	if d == nil {
		return nil
	}
	out := make([]int64, 0, len(d.at))
	for rid := range d.at {
		out = append(out, rid)
	}
	slices.Sort(out)
	return out
}

// eachSorted is each in rowid order.
func (d *deltaRows) eachSorted(cols columnMask, fn func(rid int64, vals []Value) bool) bool {
	var buf []Value
	for _, rid := range d.rowids() {
		buf = d.decode(d.at[rid], buf, cols)
		if !fn(rid, buf) {
			return false
		}
	}
	return true
}

// ownRecord makes room for a record of n bytes outside the log and returns it,
// its length written, and its reference.
func (d *deltaRows) ownRecord(n int) ([]byte, uint64) {
	k := len(d.own) - 1
	if k < 0 || cap(d.own[k])-len(d.own[k]) < n+4 {
		d.own = append(d.own, make([]byte, 0, max(n+4, min(deltaOwnFirst<<min(k+1, 6), deltaOwnChunk))))
		k++
	}
	c := d.own[k]
	at := len(c)
	c = binary.LittleEndian.AppendUint32(c, uint32(n))
	d.own[k] = c[:at+4+n]
	return d.own[k][at+4 : at+4 : at+4+n], deltaOwn | uint64(k)<<32 | uint64(at)
}

func (d *deltaRows) putVals(rid int64, vals []Value) {
	b, ref := d.ownRecord(recordSize(vals))
	appendRecord(b, vals)
	d.set(rid, ref)
}

func (d *deltaRows) putRecord(rid int64, rec []byte) {
	b, ref := d.ownRecord(len(rec))
	_ = append(b, rec...)
	d.set(rid, ref)
}

// set makes ref rid's row.
func (d *deltaRows) set(rid int64, ref uint64) {
	d.forget(rid)
	if ref&deltaOwn != 0 {
		d.held += 4 + len(d.record(ref))
	}
	if d.walk != nil {
		d.walk = append(d.walk, segOverlayRow{rid, ref}) // the last record written
	}
	d.at[rid] = ref
}

func (d *deltaRows) kill(rid int64) {
	d.forget(rid)
	delete(d.at, rid)
}

// forget is what a put or kill of rid does to what is kept about its last row.
func (d *deltaRows) forget(rid int64) {
	d.sorted = nil
	d.writes++
	ref, ok := d.at[rid]
	if ok {
		d.walk = nil
	}
	if d.indexed {
		d.changed = append(d.changed, rid)
		if ok {
			d.rewrote = len(d.changed)
		}
	}
	if ok && ref&deltaOwn != 0 {
		n := 4 + len(d.record(ref))
		d.held, d.waste = d.held-n, d.waste+n
	}
}

// packed is d, or a copy without the waste once that is most of what d holds:
// a counter in a row of 10 KB, moved by a patch of 30 bytes in the log, left
// 10 KB here every time. d itself stays as it is, for a cursor that reads it.
func (d *deltaRows) packed() *deltaRows {
	if d.waste < max(deltaOwnWaste, d.held, 16*len(d.at)) {
		return d
	}
	p := newDeltaRows(d.log)
	for rid, ref := range d.at {
		if ref&deltaOwn != 0 {
			p.putRecord(rid, d.record(ref))
		} else {
			p.at[rid] = ref
		}
	}
	return p
}

// checkRecord reports whether rec decodes, allocating nothing: buf is reused.
func checkRecord(rec []byte, buf *[]Value) error {
	vals, err := decodeRecordMaskedInto(rec, *buf, 0)
	if err == nil {
		*buf = vals
	}
	return err
}
