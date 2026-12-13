package engine

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"unsafe"
)

// segKeyCover is a table's rows in the ascending order of some of its
// columns, as an index on them holds them: each row's rowid and those columns
// and no other, in segments a walk reads one row after the other. The file
// holds them beside the table's own (segFileOrder). src is the table's
// segments they order, which a column they do not hold is read from
// (coverValue).
type segKeyCover struct {
	src  []*segment
	cols []int
	segs []*segment
	// rev is segs last to first, for a descending walk.
	rev []*segment
	// binary is set where a key column holds more than int64s: the rows are
	// in the order of an index whose columns compare BINARY over UTF-8.
	binary bool
}

// segKeyCovers counts the walks a segKeyCover served, for tests.
var segKeyCovers atomic.Int64

// segOrdersCarried counts the orders a rewrite wrote as the bytes its file
// held (carryOrders), for tests.
var segOrdersCarried atomic.Int64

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

// keyCoverFor is the cover of cols, key's leading columns, over src, a
// table's segments with rows; nil where there is none or it is not in key's
// order: one built in BINARY order serves only BINARY columns of a UTF-8
// database.
func (p *ReadOnlyPager) keyCoverFor(src []*segment, key *autoIndexKey, cols []int) *segKeyCover {
	if len(src) == 0 {
		return nil
	}
	c := src[0].keyCover(cols, src)
	if c == nil || !c.binary {
		return c
	}
	if p.encoding() != UTF8 || len(key.colls) < len(cols) {
		return nil
	}
	for _, coll := range key.colls[:len(cols)] {
		if coll != "" && !strings.EqualFold(coll, "BINARY") {
			return nil
		}
	}
	return c
}

// segCoverSource is segs' segments with rows, which a cover orders; nil
// where one is not of the table's width or a row is short.
func segCoverSource(segs []*segment, ncols int) []*segment {
	var src []*segment
	for _, s := range segs {
		if s == nil || len(s.cols) != ncols || !s.fullWidth {
			return nil
		}
		if s.nRows > 0 {
			src = append(src, s)
		}
	}
	return src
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
	return p.keyCoverFor(segCoverSource(segs, len(tbl.cols)), key, key.cols[:n]) != nil
}

// attachKeyOrders makes each of orders the cover of segs, a table's segments
// as its file holds them. An order that does not open, holds another count of
// rows, or holds no block of a key column is left out: its walk merges.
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
		c := &segKeyCover{src: src, cols: o.cols}
		n := 0
		held := make([]bool, len(o.cols))
		for _, raw := range o.segs {
			s, err := openSegment(raw)
			if err != nil || !s.fullWidth || s.dense && !o.anyKind || len(s.cols) != len(src[0].cols) {
				n = -1
				break
			}
			for j, k := range o.cols {
				if kind, _ := s.scanKind(k); kind == segScanSlice {
					held[j] = true
					continue
				}
				if !o.anyKind {
					n = -1
				}
				c.binary = true
				held[j] = held[j] || s.cols[k].phys.Width() > 0 || s.hasException(k)
			}
			if n < 0 {
				break
			}
			s.cover = c
			c.segs = append(c.segs, s)
			n += s.nRows
		}
		if n != rows || slices.Contains(held, false) {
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

// segBuildValueOrder is segBuildKeyOrder for a key whose columns hold more
// than clean int64 blocks: the rows sorted as an index whose columns compare
// BINARY sorts them over UTF-8 -- NULLs, numbers, TEXT, BLOBs -- ties in rowid
// order, written as segments of the rowid and the key's columns as a table's
// segment holds them. A column vals holds for a segment (orderSource) is read
// from there. nil where src's rowids do not follow each other, its rows are
// short, or its key values pass segOrderMaxBytes.
func segBuildValueOrder(src []*segment, vals []map[int]*segOrderCol, cols []int) [][]byte {
	if len(cols) == 0 || len(src) == 0 {
		return nil
	}
	ncols, k := len(src[0].cols), len(cols)
	n := 0
	for i, s := range src {
		if !s.fullWidth || len(s.cols) != ncols || slices.ContainsFunc(cols, func(c int) bool { return c >= ncols }) ||
			i > 0 && s.Rowid(0) <= src[i-1].Rowid(src[i-1].nRows-1) {
			return nil
		}
		n += s.nRows
	}
	rowids := make([]uint64, 0, n)
	keys := make([]segOrderCol, k)
	for j := range keys {
		keys[j] = segOrderCol{typ: make([]byte, 0, n), cell: make([]uint64, 0, n)}
	}
	for i, s := range src {
		for r := range s.nRows {
			rowids = append(rowids, s.Rowid(r))
		}
		size := 8 * len(rowids)
		for j, c := range cols {
			if v := vals; v != nil && v[i][c] != nil {
				keys[j].addFrom(v[i][c])
			} else {
				keys[j].addColumn(s, c)
			}
			size += 9*len(keys[j].typ) + len(keys[j].heap)
		}
		if size > segOrderMaxBytes {
			return nil
		}
	}
	return segOrderSegments(ncols, cols, keys, segSortOrder(keys, rowids))
}

// segOrderCol is a key column of the rows an order is built from, held as a
// segStream holds one, with no pointer in it: a type byte and an 8-byte cell
// a row, the TEXT and BLOB payloads in heap.
type segOrderCol struct {
	typ  []byte
	cell []uint64
	heap []byte
}

// addColumn appends column c of every row of s.
func (k *segOrderCol) addColumn(s *segment, c int) {
	if bl, ok := segCleanInt64Column(s, c); ok {
		for _, x := range bl {
			k.typ = append(k.typ, byte(Int))
			k.cell = append(k.cell, uint64(x))
		}
		return
	}
	for r := range s.nRows {
		v := s.Value(c, r)
		t := byte(v.Typ)
		var cell uint64
		switch v.Typ {
		case Int:
			cell = uint64(v.I)
		case Float:
			cell = floatBits(v.F)
			if v.intReal {
				t |= streamIntReal
			}
		case Text, Blob:
			cell = uint64(len(k.heap)) | uint64(len(v.S))<<32
			k.heap = append(k.heap, v.S...)
		}
		k.typ = append(k.typ, t)
		k.cell = append(k.cell, cell)
	}
}

// addFrom appends o's rows.
func (k *segOrderCol) addFrom(o *segOrderCol) {
	base := uint64(len(k.heap))
	for r, t := range o.typ {
		cell := o.cell[r]
		if vt := ValueType(t); vt == Text || vt == Blob {
			cell += base
		}
		k.typ = append(k.typ, t)
		k.cell = append(k.cell, cell)
	}
	k.heap = append(k.heap, o.heap...)
}

func (k *segOrderCol) bytes(r int32) []byte {
	o, n := uint32(k.cell[r]), uint32(k.cell[r]>>32)
	return k.heap[o : o+n : o+n]
}

func (k *segOrderCol) value(r int32) Value {
	t := k.typ[r]
	v := Value{Typ: ValueType(t &^ streamIntReal)}
	switch v.Typ {
	case Int:
		v.I = int64(k.cell[r])
	case Float:
		v.F = bitsFloat(k.cell[r])
		v.intReal = t&streamIntReal != 0
	case Text, Blob:
		v.S = k.bytes(r)
	}
	return v
}

// segOrderSegments writes items, rows of keys in order, as segments of ncols
// columns holding cols alone: an item's rowid and its value of cols[j], which
// for cols[0] it carries and for another column is keys[j]'s. A column they do
// not hold has no block, which a walk reads from the table's own segments.
func segOrderSegments(ncols int, cols []int, keys []segOrderCol, items []segOrderItem) [][]byte {
	var raws [][]byte
	for from := 0; from < len(items); from += segmentRows {
		part := items[from:min(len(items), from+segmentRows)]
		st := newSegStream(ncols)
		rowids := make([]uint64, len(part))
		for x, it := range part {
			rowids[x] = it.rowid
		}
		st.rowids = chunkedOf(rowids)
		for j, c := range cols {
			k, col := &keys[j], &st.cols[c]
			typ, cell := make([]byte, len(part)), make([]uint64, len(part))
			for x, it := range part {
				t, v := it.typ, it.cell
				if j > 0 {
					t, v = k.typ[it.row], k.cell[it.row]
				}
				if vt := ValueType(t); vt == Text || vt == Blob {
					o, n := uint32(v), uint32(v>>32)
					v = uint64(len(col.heap)) | uint64(n)<<32
					col.heap = append(col.heap, k.heap[o:o+n]...)
				}
				col.census.countCell(t, v)
				typ[x], cell[x] = t, v
			}
			col.typ, col.cell = chunkedOf(typ), chunkedOf(cell)
		}
		raw, err := st.finish()
		if err != nil {
			return nil
		}
		raws = append(raws, raw)
	}
	return raws
}

// segSortOrder is the rows of keys in the order segOrderValueCompare gives
// them column after column, ties in row order, each with its rowid and its
// first column's value. It sorts the first column's classes apart, then each
// by radix on an 8-byte key -- an INTEGER's value, a TEXT or BLOB's first 7
// bytes and its length up to 8 -- and compares values only within a run of
// equal keys that do not decide them.
func segSortOrder(keys []segOrderCol, rowids []uint64) []segOrderItem {
	k0 := &keys[0]
	n := len(k0.typ)
	class := func(t byte) int { return classOrder(Value{Typ: ValueType(t &^ streamIntReal)}) }
	var at [5]int
	allInt := true
	for _, t := range k0.typ {
		at[class(t)+1]++
		allInt = allInt && ValueType(t&^streamIntReal) != Float
	}
	for c := 1; c < 5; c++ {
		at[c] += at[c-1]
	}
	items := make([]segOrderItem, n)
	next := at
	for r, t := range k0.typ {
		c := class(t)
		it := segOrderItem{rowid: rowids[r], cell: k0.cell[r], row: int32(r), typ: t}
		switch {
		case c == 1 && allInt:
			it.key = it.cell ^ 1<<63
		case c >= 2:
			it.key = segOrderBytesKey(k0.bytes(int32(r)))
		}
		items[next[c]] = it
		next[c]++
	}
	tmp := make([]segOrderItem, n)
	for c := 1; c < 4; c++ {
		part := items[at[c]:at[c+1]]
		if c == 1 && !allInt {
			slices.SortStableFunc(part, func(a, b segOrderItem) int { return compareNumeric(k0.value(a.row), k0.value(b.row)) })
			continue
		}
		if sorted := segRadixItems(part, tmp[:len(part)]); len(part) > 0 && &sorted[0] != &part[0] {
			copy(part, sorted)
		}
		if c >= 2 {
			segSortRuns(part, func(a, b segOrderItem) bool { return a.key == b.key && a.key&0xff == 8 },
				func(a, b segOrderItem) int { return bytes.Compare(k0.bytes(a.row), k0.bytes(b.row)) })
		}
	}
	if len(keys) > 1 {
		segSortRuns(items, func(a, b segOrderItem) bool {
			return a.key == b.key && segOrderValueCompare(k0.value(a.row), k0.value(b.row)) == 0
		}, func(a, b segOrderItem) int {
			for j := 1; j < len(keys); j++ {
				if c := segOrderValueCompare(keys[j].value(a.row), keys[j].value(b.row)); c != 0 {
					return c
				}
			}
			return 0
		})
	}
	return items
}

// segOrderItem is a row being ordered: its sort key, rowid and row, and its
// first key column's type byte and cell, carried so writing the rows in order
// reads them in order.
type segOrderItem struct {
	key, rowid, cell uint64
	row              int32
	typ              byte
}

// segOrderBytesKey is the key of a TEXT or BLOB: its first 7 bytes, then its
// length up to 8, which orders two values as bytes.Compare does unless both
// are 8 bytes or longer and begin alike.
func segOrderBytesKey(b []byte) uint64 {
	var p [8]byte
	copy(p[:7], b)
	p[7] = byte(min(len(b), 8))
	return binary.BigEndian.Uint64(p[:])
}

// segRadixItems sorts items by key, stably, skipping a byte every key shares;
// the result is in items or tmp, which is as long.
func segRadixItems(items, tmp []segOrderItem) []segOrderItem {
	if len(items) < 64 {
		slices.SortStableFunc(items, func(a, b segOrderItem) int { return cmp.Compare(a.key, b.key) })
		return items
	}
	var counts [8][256]int
	for _, it := range items {
		for b := range 8 {
			counts[b][byte(it.key>>(8*b))]++
		}
	}
	for b := range 8 {
		c := &counts[b]
		if c[byte(items[0].key>>(8*b))] == len(items) {
			continue
		}
		at := 0
		for i, n := range c {
			c[i] = at
			at += n
		}
		for _, it := range items {
			d := byte(it.key >> (8 * b))
			tmp[c[d]] = it
			c[d]++
		}
		items, tmp = tmp, items
	}
	return items
}

// segSortRuns sorts each run of rows tied, one after the other, by cmp,
// stably; a run already in order is left as it is.
func segSortRuns[T any](rows []T, tied func(a, b T) bool, cmp func(a, b T) int) {
	for i := 0; i < len(rows); {
		j, sorted := i+1, true
		for ; j < len(rows) && tied(rows[j-1], rows[j]); j++ {
			sorted = sorted && cmp(rows[j-1], rows[j]) <= 0
		}
		if !sorted {
			slices.SortStableFunc(rows[i:j], cmp)
		}
		i = j
	}
}

// segOrderValueCompare compares two key values as an index column that
// compares BINARY does, in a UTF-8 database.
func segOrderValueCompare(a, b Value) int {
	if a.Typ == Text && b.Typ == Text {
		return bytes.Compare(a.S, b.S)
	}
	return compareValuesCollatedEnc(a, b, "BINARY", UTF8)
}

// segOrderMaxBytes is the most bytes of key values an order is built from.
var segOrderMaxBytes = 256 << 20

// segKeyColumns is s with no block but its rowids and the clean int64 blocks
// of keys' columns, copied out of s's memory, and the other columns of a key
// that may be ordered whatever it holds, gathered; nil where its rows are not
// all of full width.
func segKeyColumns(s *segment, keys []segOrderKey) (*segment, map[int]*segOrderCol) {
	if !s.fullWidth {
		return nil, nil
	}
	var cols []int
	var vals map[int]*segOrderCol
	for _, key := range keys {
		for _, c := range key.cols {
			if _, clean := segCleanInt64Column(s, c); clean {
				if !slices.Contains(cols, c) {
					cols = append(cols, c)
				}
			} else if key.anyKind && vals[c] == nil {
				if vals == nil {
					vals = map[int]*segOrderCol{}
				}
				k := &segOrderCol{}
				k.addColumn(s, c)
				vals[c] = k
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
		return nil, nil
	}
	return out, vals
}

// segOrderKeys is the column lists of t's indexes that an order may be kept
// for: plain columns of the table, no expression and no WHERE.
func segOrderKeys(t ConvertedTable, cat ConvertedCatalog) []segOrderKey {
	var keys []segOrderKey
	var info []columnInfo
	parsed := false
	for _, o := range cat.Objects {
		if o.Type != "index" || o.SQL == "" || !strings.EqualFold(o.TblName, t.Name) {
			continue
		}
		ix, err := parseCreateIndexStmt(o.SQL)
		if err != nil || ix.exprOrPartial || len(ix.cols) == 0 {
			continue
		}
		if !parsed {
			parsed = true
			if cols, _, _, err := parseCreateTableColumnsAndAutoIndexes(t.SQL, false); err == nil && len(cols) == len(t.Cols) &&
				!hasGeneratedCols(cols) && !sqlTextTableIsWithoutRowid(t.SQL) {
				info = cols
			}
		}
		key := segOrderKey{cols: make([]int, 0, len(ix.cols)), anyKind: info != nil}
		for j, name := range ix.cols {
			c := slices.IndexFunc(t.Cols, func(n string) bool { return strings.EqualFold(n, name) })
			if c < 0 {
				key.cols = nil
				break
			}
			key.cols = append(key.cols, c)
			if !key.anyKind {
				continue
			}
			coll := info[c].Collation
			if j < len(ix.collate) && ix.collate[j] != "" {
				coll = ix.collate[j]
			}
			key.anyKind = c != t.IPK && (coll == "" || strings.EqualFold(coll, "BINARY"))
		}
		if key.cols == nil {
			continue
		}
		if k := slices.IndexFunc(keys, func(k segOrderKey) bool { return slices.Equal(k.cols, key.cols) }); k >= 0 {
			keys[k].anyKind = keys[k].anyKind || key.anyKind
		} else {
			keys = append(keys, key)
		}
	}
	return keys
}

// segOrderKey is the columns of an index an order may be kept for. anyKind
// is set where it may be whatever they hold (segBuildValueOrder): each
// compares BINARY, none is the rowid's alias or generated, and the table has
// rowids.
type segOrderKey struct {
	cols    []int
	anyKind bool
}
