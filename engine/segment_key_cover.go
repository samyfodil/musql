package engine

import (
	"bytes"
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
	segs []*segment
	// rev is segs last to first, for a descending walk.
	rev []*segment
	// binary is set where a key column holds more than int64s: the rows are
	// in the order of an index whose columns compare BINARY over UTF-8.
	binary bool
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
		c := &segKeyCover{src: src}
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
// segment holds them. nil where src's rowids do not follow each other, its
// rows are short, or its key values pass segOrderMaxBytes.
func segBuildValueOrder(src []*segment, cols []int) [][]byte {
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
	keys := make([]Value, 0, n*k)
	size := n * (8 + 4 + k*int(unsafe.Sizeof(Value{})))
	for _, s := range src {
		for r := range s.nRows {
			rowids = append(rowids, s.Rowid(r))
			for _, c := range cols {
				v := s.Value(c, r)
				size += len(v.S)
				keys = append(keys, v)
			}
		}
		if size > segOrderMaxBytes {
			return nil
		}
	}
	perm := segSortValues(keys, k, n)
	return segValueSegments(n, ncols, cols, func(x int) uint64 { return rowids[perm[x]] },
		func(x, j int) Value { return keys[int(perm[x])*k+j] })
}

// segValueSegments writes n rows as segments of ncols columns holding cols
// alone: row x's rowid and its value of cols[j] are rowid(x) and value(x, j).
// A segment is built from about 16 MB of Values at a time.
func segValueSegments(n, ncols int, cols []int, rowid func(x int) uint64, value func(x, j int) Value) [][]byte {
	step := max(1024, min(segmentRows, (16<<20)/(ncols*int(unsafe.Sizeof(Value{})))))
	infos := make([]columnInfo, ncols)
	rids := make([]uint64, min(step, n))
	rows := make([][]Value, len(rids))
	cells := make([]Value, len(rids)*ncols)
	for x := range rows {
		rows[x] = cells[x*ncols : (x+1)*ncols]
	}
	var raws [][]byte
	for from := 0; from < n; from += step {
		m := min(step, n-from)
		for x := range m {
			rids[x] = rowid(from + x)
			for j, c := range cols {
				rows[x][c] = value(from+x, j)
			}
		}
		raw, err := buildSegmentWith(nil, infos, rids[:m], rows[:m], false)
		if err != nil {
			return nil
		}
		raws = append(raws, raw)
	}
	return raws
}

// segSortValues is the n rows of keys, k values a row, in the order
// segOrderValueCompare gives them column after column, ties in row order. It
// sorts on the first column by class, then the INTEGERs by radix and TEXT and
// BLOBs by radix on their first 8 bytes, and compares values only within a
// run those leave tied.
func segSortValues(keys []Value, k, n int) []int32 {
	first := func(r int32) Value { return keys[int(r)*k] }
	var classes [4][]int32
	allInt := true
	for r := range int32(n) {
		v := first(r)
		c := classOrder(v)
		classes[c] = append(classes[c], r)
		allInt = allInt && (c != 1 || v.Typ == Int)
	}
	if allInt {
		classes[1], _ = radixSortByKeyWith(classes[1], nil, func(r int32) int64 { return first(r).I })
	} else {
		slices.SortStableFunc(classes[1], func(a, b int32) int { return compareNumeric(first(a), first(b)) })
	}
	prefix := func(r int32) int64 {
		var b [8]byte
		copy(b[:], first(r).S)
		return int64(binary.BigEndian.Uint64(b[:]) ^ 1<<63)
	}
	for c := 2; c < 4; c++ {
		classes[c], _ = radixSortByKeyWith(classes[c], nil, prefix)
		segSortRuns(classes[c], func(a, b int32) bool { return prefix(a) == prefix(b) },
			func(a, b int32) int { return bytes.Compare(first(a).S, first(b).S) })
	}
	perm := slices.Concat(classes[:]...)
	if k > 1 {
		segSortRuns(perm, func(a, b int32) bool { return segOrderValueCompare(first(a), first(b)) == 0 },
			func(a, b int32) int {
				for j := 1; j < k; j++ {
					if c := segOrderValueCompare(keys[int(a)*k+j], keys[int(b)*k+j]); c != 0 {
						return c
					}
				}
				return 0
			})
	}
	return perm
}

// segSortRuns sorts each run of rows tied, one after the other, by cmp,
// stably; a run already in order is left as it is.
func segSortRuns(rows []int32, tied func(a, b int32) bool, cmp func(a, b int32) int) {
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

// segKeyColumns is s with no block but its rowids and the columns of keys,
// copied out of s's memory: the clean int64 blocks among them, and every
// column of a key that may be ordered whatever it holds, then in segments of
// their own; nil where its rows are not all of full width.
func segKeyColumns(s *segment, keys []segOrderKey) []*segment {
	if !s.fullWidth {
		return nil
	}
	var cols []int
	values := false
	for _, key := range keys {
		for _, c := range key.cols {
			_, clean := segCleanInt64Column(s, c)
			if (clean || key.anyKind) && !slices.Contains(cols, c) {
				cols = append(cols, c)
			}
			values = values || !clean && key.anyKind
		}
	}
	if values {
		raws := segValueSegments(s.nRows, len(s.cols), cols, func(x int) uint64 { return s.Rowid(x) },
			func(x, j int) Value { return s.Value(cols[j], x) })
		if raws == nil {
			return nil
		}
		out := make([]*segment, len(raws))
		for i, raw := range raws {
			var err error
			if out[i], err = openSegment(raw); err != nil {
				return nil
			}
		}
		return out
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
	return []*segment{out}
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
