package engine

import (
	"encoding/binary"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"unsafe"
)

// segKeyCover is a table's rows in the ascending order of some of its int64
// columns, as an index on them holds them: each row's rowid and those columns
// and no other, in segments a walk reads one row after the other. The file
// holds them beside the table's own (segFileOrder). src is the table's
// segments they order, which a column they do not hold is read from
// (coverValue).
type segKeyCover struct {
	src  []*segment
	segs []*segment
	// rev is segs last to first, for a descending walk.
	rev []*segment
}

// segKeyCovers counts the walks a segKeyCover served, for tests.
var segKeyCovers atomic.Int64

// segOrderMaxRows is the most rows a table is ordered at: building an order
// holds every row's rowid and key at once, 28 bytes a row of one key column.
// A longer table's walk merges its segments' runs, as before; ordering one
// takes a merge that spills its runs.
var segOrderMaxRows = 1 << 22

// keyColsName names a list of columns, for the maps kept per list.
func keyColsName(cols []int) string {
	var kb [64]byte
	key := kb[:0]
	for _, c := range cols {
		key = strconv.AppendInt(append(key, ','), int64(c), 10)
	}
	return string(key)
}

// keyCover returns the cover of cols over src, s its first segment.
func (s *segment) keyCover(cols []int, src []*segment) *segKeyCover {
	if s.keyCovers == nil {
		return nil
	}
	if c := s.keyCovers[keyColsName(cols)]; c != nil && slices.Equal(c.src, src) {
		return c
	}
	return nil
}

// segKeyCoverReady reports whether a walk of tbl in key's order that reads
// the key's columns alone would scan an order the file stores (the cover
// segKeyOrderList takes) rather than sort the table's rows.
func (p *ReadOnlyPager) segKeyCoverReady(tbl *resolvedTable, key *autoIndexKey) bool {
	if !segLazyRows || p == nil || p.segs == nil || tbl == nil || tbl.withoutRowid || hasGeneratedCols(tbl.cols) ||
		key == nil || key.multiOr != nil || !p.segs.cleanFor(tbl.root) {
		return false
	}
	n := len(key.cols) - 1
	if n < 1 || len(key.desc) != n+1 || key.cols[n] != -1 {
		return false
	}
	for j := range n {
		if key.cols[j] < 0 || key.desc[j] != key.desc[n] {
			return false
		}
	}
	segs := p.segs.byRoot[tbl.root]
	if p.segs.isLive(tbl.root) {
		var ok bool
		if segs, ok = p.segs.liveBaseSegments(tbl.root); !ok {
			return false
		}
	}
	var src []*segment
	for _, s := range segs {
		if s == nil || len(s.cols) != len(tbl.cols) || !s.fullWidth {
			return false
		}
		if s.nRows > 0 {
			src = append(src, s)
		}
	}
	return len(src) > 0 && src[0].keyCover(key.cols[:n], src) != nil
}

// attachKeyOrders makes each of orders the cover of segs, a table's segments
// as its file holds them. An order that does not open, or holds another
// count of rows, is left out: its walk merges.
func attachKeyOrders(segs []*segment, orders []segFileOrder) {
	var src []*segment
	rows := 0
	for _, s := range segs {
		if s.nRows > 0 {
			src = append(src, s)
			rows += s.nRows
		}
	}
	if len(src) == 0 {
		return
	}
	for _, o := range orders {
		c := &segKeyCover{src: src}
		n := 0
		for _, raw := range o.segs {
			s, err := openSegment(raw)
			if err != nil || !s.fullWidth || s.dense || len(s.cols) != len(src[0].cols) {
				n = -1
				break
			}
			for _, k := range o.cols {
				if kind, _ := s.scanKind(k); kind != segScanSlice {
					n = -1
				}
			}
			if n < 0 {
				break
			}
			s.cover = c
			c.segs = append(c.segs, s)
			n += s.nRows
		}
		if n != rows {
			continue
		}
		c.rev = slices.Clone(c.segs)
		slices.Reverse(c.rev)
		if src[0].keyCovers == nil {
			src[0].keyCovers = map[string]*segKeyCover{}
		}
		src[0].keyCovers[keyColsName(o.cols)] = c
	}
}

// coverValue is column c of row i of a cover's segment, a column it does not
// hold: read from the table's segment that holds the row.
func (s *segment) coverValue(c, i int) Value {
	rid := int64(s.Rowid(i))
	src := s.cover.src
	k := sort.Search(len(src), func(j int) bool {
		t := src[j]
		return int64(t.Rowid(t.nRows-1)) >= rid
	})
	if k == len(src) {
		return Value{Typ: Null}
	}
	row, ok := src[k].findRowid(rid)
	if !ok {
		return Value{Typ: Null}
	}
	return src[k].Value(c, row)
}

// keyCovers reports whether cols and the rowid are every column the program
// reads from cur.
func (cur *vdbeCursor) keyCovers(cols []int) bool {
	n := len(cur.tbl.cols)
	if n > 63 {
		return false
	}
	for c := range n {
		if cur.scanMask.has(c) && c != cur.tbl.ipkIndex && !slices.Contains(cols, c) {
			return false
		}
	}
	return true
}

// segCoverBuild writes the rows a merge lists as an order's segments: each a
// segment as a file holds one, its rowids and the key columns' int64 blocks
// and no other column.
type segCoverBuild struct {
	cols  []int
	ncols int
	raws  [][]byte
	// n is the rows written of the room in the segment being written; rowids
	// and blocks are its cells.
	n, room int
	rowids  []uint64
	blocks  [][]int64
}

// next starts a segment for the next of the left rows a merge still lists.
func (b *segCoverBuild) next(left int) {
	room := min(segmentRows, left)
	head := (segHeaderSize + b.ncols*segColDirSize + 7) / 8
	cells := make([]uint64, head+room*(1+len(b.cols)))
	raw := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(cells))), 8*len(cells))
	copy(raw, segMagic)
	binary.LittleEndian.PutUint32(raw[4:], segFlagLittleEndian|segFlagFullWidth)
	binary.LittleEndian.PutUint32(raw[8:], uint32(room))
	binary.LittleEndian.PutUint32(raw[12:], uint32(b.ncols))
	binary.LittleEndian.PutUint32(raw[16:], uint32(len(raw)))
	binary.LittleEndian.PutUint32(raw[24:], uint32(len(raw)))
	binary.LittleEndian.PutUint32(raw[32:], uint32(8*head))
	b.rowids = cells[head : head+room]
	b.blocks = b.blocks[:0]
	for c := range b.ncols {
		raw[segHeaderSize+c*segColDirSize] = byte(PhysNull)
	}
	for j, c := range b.cols {
		from := head + room*(1+j)
		d := segHeaderSize + c*segColDirSize
		raw[d] = byte(PhysInt64)
		binary.LittleEndian.PutUint32(raw[d+4:], uint32(8*from))
		b.blocks = append(b.blocks, unsafe.Slice((*int64)(unsafe.Pointer(&cells[from])), room))
	}
	b.n, b.room = 0, room
	b.raws = append(b.raws, raw)
}

// put writes row p of r's order as the next.
func (b *segCoverBuild) put(r *segKeyRun, p, left int) {
	if b.n == b.room {
		b.next(left)
	}
	row := int(r.perm[p])
	b.rowids[b.n] = r.s.Rowid(row)
	for j, bl := range r.blocks {
		b.blocks[j][b.n] = bl[row]
	}
	b.n++
}

// segBuildKeyOrder is the rows of src, a table's segments with rows, in the
// ascending order of cols, ties in rowid order, as an order's segments; nil
// where a walk in that order would not merge them (segKeyOrderList): a key
// column that is not a clean int64 block in every one, rows of other widths,
// rowids that do not follow each other.
func segBuildKeyOrder(src []*segment, cols []int) [][]byte {
	if !segLittleEndian || len(cols) == 0 || len(src) == 0 {
		return nil
	}
	runs := make([]segKeyRun, 0, len(src))
	overlap := false
	var prevRid uint64
	for i, s := range src {
		if !s.fullWidth || len(s.cols) != len(src[0].cols) || i > 0 && s.Rowid(0) <= prevRid {
			return nil
		}
		blocks, perm, ok := s.sortedOn(cols)
		if !ok {
			return nil
		}
		r := segKeyRun{s: s, blocks: blocks, perm: perm}
		if i > 0 {
			last := &runs[i-1]
			overlap = overlap || last.cmp(len(last.perm)-1, &r, 0, 0) > 0
		}
		prevRid = s.Rowid(s.nRows - 1)
		runs = append(runs, r)
	}
	if overlap {
		for i := range runs {
			runs[i].first = runs[i].s.sortedFirst(cols, runs[i].blocks[0], runs[i].perm)
		}
	}
	m := newSegKeyMerge(runs, overlap, false)
	m.cover = &segCoverBuild{cols: cols, ncols: len(src[0].cols)}
	var list segRowSource
	for m.left > 0 {
		m.fill(&list)
		list.listSegs, list.listRows = list.listSegs[:0], list.listRows[:0]
	}
	return m.cover.raws
}

// segKeyColumns is s with no block but its rowids and the clean int64 blocks
// among the columns of keys, copied out of s's memory; nil where its rows
// are not all of full width.
func segKeyColumns(s *segment, keys [][]int) *segment {
	if !s.fullWidth {
		return nil
	}
	var cols []int
	for _, key := range keys {
		for _, c := range key {
			if _, ok := segCleanInt64Column(s, c); ok && !slices.Contains(cols, c) {
				cols = append(cols, c)
			}
		}
	}
	b := segCoverBuild{cols: cols, ncols: len(s.cols)}
	b.next(s.nRows)
	for i := range s.nRows {
		b.rowids[i] = s.Rowid(i)
	}
	for j, c := range cols {
		bl, _ := segCleanInt64Column(s, c)
		copy(b.blocks[j], bl)
	}
	out, err := openSegment(b.raws[0])
	if err != nil {
		return nil
	}
	return out
}

// segOrderKeys is the column lists of table's indexes that an order may be
// kept for: plain columns of the table, no expression and no WHERE. cols is
// the table's column names.
func segOrderKeys(table string, cols []string, cat ConvertedCatalog) [][]int {
	var keys [][]int
	for _, o := range cat.Objects {
		if o.Type != "index" || o.SQL == "" || !strings.EqualFold(o.TblName, table) {
			continue
		}
		ix, err := parseCreateIndexStmt(o.SQL)
		if err != nil || ix.exprOrPartial || len(ix.cols) == 0 {
			continue
		}
		key := make([]int, 0, len(ix.cols))
		for _, name := range ix.cols {
			c := slices.IndexFunc(cols, func(n string) bool { return strings.EqualFold(n, name) })
			if c < 0 {
				key = nil
				break
			}
			key = append(key, c)
		}
		if key != nil && !slices.ContainsFunc(keys, func(k []int) bool { return slices.Equal(k, key) }) {
			keys = append(keys, key)
		}
	}
	return keys
}
