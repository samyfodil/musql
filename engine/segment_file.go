package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/samyfodil/musql/internal/fsio"
	"github.com/samyfodil/musql/internal/mmapfile"
)

// A segment FILE: the columnar side of docs/format-design.md on disk, and the
// half of "mmap + JIT" that the format needs to be worth anything.
//
// A segment's int64 column block is only free to read if the bytes behind it
// are already in the address space and 8-byte aligned. A mapping gives both; a
// read into a fresh buffer gives neither for free. So every segment in this
// file starts at an 8-byte boundary, and OpenSegmentFile hands the mapped bytes
// straight to openSegment without copying them.
//
// Layout, all integers little-endian:
//
//	header      32 bytes: magic, version, table count, directory length, the
//	            SOURCE database's change counter and page count, and the
//	            directory's offset
//	segments    each 8-byte aligned, from byte 32
//	directory   one entry per table: name, CREATE text, column names, the index
//	            of the INTEGER PRIMARY KEY column (-1 for none), and the
//	            (offset, length) of each of its segments; then the CATALOG --
//	            every index, view and trigger, and every AUTOINCREMENT counter
//
// Version 4, which this build still reads, had a 24-byte header with the
// directory right after it and the segments last. Version 5 moved the
// directory to the end so a writer can put each segment where it finally
// lives as it is built: the directory's length, which version 4 needed before
// the first segment's offset, is known only once every segment is. Version 4's
// writer staged the segments in a scratch file and copied them in after the
// directory -- every rewrite wrote its whole database twice.
//
// Version 6 keeps version 5's file layout and lets a SEGMENT leave out what it
// can derive: consecutive rowids, a width block of full rows, and a TEXT or
// BLOB column's 8-byte cells, replaced by 4-byte heap bounds; its TEXT and
// BLOB indexes keep only 3-byte row positions (segment.go, buildSegmentInto;
// segment_index_ondisk.go, segIdxCodecBytesPerm). A segment says which in its
// own flags, so a version 6 file may hold version 5 segments -- a verbatim
// compaction copies them -- and the reader takes either.
//
// Version 7 adds the PhysNumeric column (segFlagNumeric): INTEGERs and REALs in
// one double block. A version 7 file may hold segments of every earlier one.
//
// Version 8 adds each table's ORDERS, last in the directory: for an index on
// plain int64 columns, the table's rows in the index's order, as segments of
// the rowid and those columns alone (segFileOrder). A walk in that order
// scans them; with none -- an older file, another kind of key, a table past
// segOrderMaxRows -- it merges the table's segments, as every walk did.
//
// Version 9 also orders an index whose columns hold anything else -- TEXT,
// REAL, BLOB, NULL or a mix -- and compare BINARY: the order's segments hold
// those columns as a table's segment would, the rows in the index's order over
// UTF-8 (segBuildValueOrder). A version 8 file's orders are int64 blocks alone.
//
// Version 10 keeps version 9's layout and changes how its delta is committed:
// a commit no longer holds the state byte across its fsync, and a reader
// replays the delta only as far as the lock file publishes
// (segment_publish.go). A build before it would read a batch still syncing,
// so it must not open the file, and the version is what stops it. A file of
// an earlier version is committed and read as before, and moves to this one
// at its next rewrite, which holds both bytes exclusive.
//
// Version 11 keeps version 10's layout and holds generated-column values
// computed with C's "||" precedence. Builds writing version 10 parsed as C
// does but did not recompute what an older file held, so one compacting or
// rewriting a file from before #671 carried its values into version 10 (a
// compaction copies an untouched segment as its bytes). A file before version
// 11 has them recomputed as it opens (legacy_concat.go), so this build writes
// only recomputed ones.
//
// segFileVersion is the format this build writes, and segFileMinVersion the
// oldest it reads: a file is readable from every build after the one that
// wrote it. A change to what a reader sees takes a new version, and the reader
// goes on decoding every version back to segFileMinVersion -- branching on the
// file's own, as the delta log does on segDeltaVersion -- so an old file opens
// as it was and is written back in the current format by its next compaction.
// driver/testdata/format holds a database of each version, and
// TestFormatFixture fails a change that cannot read one. Raising
// segFileMinVersion drops files people may have; it needs a converter first.
const (
	segFileMagic      = "MQSF"
	segFileVersion    = 11
	segFileMinVersion = 4
	segFileHdrSize    = 24 // version 4's header, and the fields every version starts with
	segFileHdrSizeV5  = 32 // version 5's: those, and the directory's offset
)

// SegmentFile is a mapped segment file.
type SegmentFile struct {
	m      *mmapfile.File
	tables []SegmentFileTable

	// shared is the process-wide mapping this handle is one of
	// (segment_file_share.go), and closed whether this handle let go of it.
	shared *sharedSegFile
	closed bool

	// srcChangeCounter and srcPageCount are the source database's, as it stood
	// when this file was written. A segment file is DERIVED data, and derived
	// data that has silently fallen behind its source is not slow, it is
	// WRONG -- so AttachSegments refuses one whose source has moved on rather
	// than answering from it. See errSegmentsStale.
	srcChangeCounter uint32
	srcPageCount     uint32
	// version is the format version the file was written in.
	version uint32

	// catalog is every index, view and trigger, and every AUTOINCREMENT counter.
	// Without it the file holds rows and no schema, which is why a round trip
	// used to drop half a database -- see segment_catalog.go.
	catalog ConvertedCatalog

	// legacyConcat is, in a file before concatFixVersion, each table whose
	// generated columns were recomputed as the file opened, by its index
	// (legacy_concat.go); nil in every other file.
	legacyConcat map[int]*legacyConcatTable
}

// Catalog is the non-table half of the schema this file carries.
func (f *SegmentFile) Catalog() ConvertedCatalog { return f.catalog }

// errSegmentsStale is returned when a segment file was built from a different
// state of the database than the one being read.
var errSegmentsStale = errors.New("engine: segment file is stale: the database has changed since it was written")

// SegmentFileTable is one table's entry: what it was, and where its segments
// are in the mapping.
type SegmentFileTable struct {
	Name string
	SQL  string
	Cols []string
	// IPK is the INTEGER PRIMARY KEY column's index, or -1. See
	// ConvertedTable.IPK for why it has to be stored rather than derived.
	IPK int
	// Rank is ConvertedTable.Rank, as the file recorded it.
	Rank uint32
	// Rowid is ConvertedTable.Rowid, as the file recorded it.
	Rowid int64
	// Root is ConvertedTable.Root, as the file recorded it.
	Root   uint32
	segs   [][]byte
	orders []segFileOrder
}

// segFileOrder is a table's rows in the ascending order of cols, rows equal
// on them in rowid order: segments whose only blocks are the rowids and
// those columns', each an int64 in every row -- or, in a file from version 9
// on (anyKind), whatever the columns hold, in BINARY order.
type segFileOrder struct {
	cols    []int
	segs    [][]byte
	anyKind bool
}

// RootOf is the synthetic root table ti is keyed by: the one the session that
// wrote the file held it under, or its directory position for a file that
// recorded none (the converter's, or one written before the field existed).
//
// It has to be the session's. A rewrite used to re-key every table to its
// position, and a session holding a table across it kept the old number: after
// "CREATE TABLE a; CREATE TABLE b; DROP TABLE a" b's place was 0 while the
// session still held it at 1, so the next table created was handed 2, the
// rewrite after it put that one at place 1, and b's reload read its rows --
// "CREATE TABLE c(y); INSERT INTO c VALUES(1); SELECT count(*) FROM b" answered
// 1, through the driver, which holds one session across autocommit statements.
func (f *SegmentFile) RootOf(ti int) uint32 {
	if r := f.tables[ti].Root; r != 0 {
		return r
	}
	return uint32(segRootBase + ti)
}

// committedRows is a delta replay's view of the file's own rows
// (segDeltaState.base): table ti's row at rowid, each table's segments opened
// the first time it is asked for. The rows alias the file's mapping.
func (f *SegmentFile) committedRows() func(ti int, rowid int64) ([]Value, bool) {
	opened := map[int][]*segment{}
	return func(ti int, rowid int64) ([]Value, bool) {
		if ti < 0 || ti >= len(f.tables) {
			return nil, false
		}
		segs, ok := opened[ti]
		if !ok {
			segs, _ = f.tables[ti].openSegments() // a table that will not open has no row to find
			opened[ti] = segs
		}
		for _, sg := range segs {
			if i, hit := sg.findRowid(rowid); hit {
				return sg.rowAt(i), true
			}
		}
		return nil, false
	}
}

// Segments is the number of segments this table was written as.
func (t SegmentFileTable) Segments() int { return len(t.segs) }

// Tables is every table in the file.
func (f *SegmentFile) Tables() []SegmentFileTable { return f.tables }

// Mapped reports whether the bytes came from a mapping rather than a read.
func (f *SegmentFile) Mapped() bool { return f != nil && f.m.Mapped() }

// Close releases the mapping -- this handle's hold on it, when the mapping is
// shared (segment_file_share.go). Safe to call more than once.
func (f *SegmentFile) Close() error {
	if f == nil || f.closed {
		return nil
	}
	f.closed = true
	f.tables = nil
	if f.shared != nil {
		return f.shared.release()
	}
	return f.m.Close()
}

// WriteSegmentFileWithCatalog writes converted tables and the rest of the
// database's schema out as one segment file. It is segFileWriter over segments
// already in memory; a caller producing them one at a time streams them in
// instead (CompactSegmentFile).
func WriteSegmentFileWithCatalog(path string, tables []ConvertedTable, cat ConvertedCatalog, srcChangeCounter, srcPageCount uint32) error {
	// Every change to the pair is announced in the lock file's change word
	// (segment_change.go), so a reader's freshness check can skip the stamps.
	endChange, cerr := segChangeBegin(path)
	if cerr != nil {
		return cerr
	}
	defer endChange()
	w, err := newSegFileWriter(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer w.discard()
	for ti, t := range tables {
		for _, raw := range t.Segments {
			if err := w.addSegment(ti, raw); err != nil {
				return err
			}
		}
	}
	return w.finish(path, tables, cat, srcChangeCounter, srcPageCount)
}

// segFileWriter builds a segment file holding ONE segment in memory at a time.
//
// The directory records every segment's offset and comes before them, and how
// many segments each table has is not known until the last is built -- so the
// segments go to a scratch file beside the target as they arrive, each 8-byte
// aligned there, and finish writes the header and directory and then copies
// the scratch in after them. The layout is exactly the in-memory writer's:
// segments start at the 8-aligned end of the directory, each 8-aligned.
//
// It exists because the in-memory writer held every segment of the database and
// then a whole second image of the file: compacting a 600 MB delta peaked at
// 5 GB of RSS, a 2.83 GB one (bigsort.test 1.0) at 23 GB.
//
// Up to segWriterMemBytes the segments are simply held -- most rewrites are a
// small database's DDL, and a scratch file per CREATE TABLE cost the engine
// suite 8% -- and the scratch file only takes over past that.
type segFileWriter struct {
	dir     string
	base    string       // the scratch's name starts with it (newSegFileWriterFor)
	scratch *os.File     // nil while the segments fit in mem
	mem     []segMemPart // the segments so far, each where the scratch would hold it
	at      int64
	segs    [][][2]int64 // per table: each segment's (offset, length) in mem or the scratch
	orders  [][]segWriterOrder
	// carried is, per table, the orders of the file it was copied from
	// segment for segment (carryOrders).
	carried [][]*segKeyCover

	// spill is the spill file adopted as the scratch (adoptSpill): the file
	// this writer completes is that one, so it is neither closed nor removed
	// here, and its segments that the new file keeps are not written again.
	spill *spillFile

	// stop, when not nil, ends the writing once set, and says the file is
	// written beside commits: synced is how much of it has been synced.
	stop   *atomic.Bool
	synced int64
}

// segWriterOrder is a segFileOrder being written: its segments' (offset,
// length), as segs holds a table's.
type segWriterOrder struct {
	cols []int
	segs [][2]int64
}

// segMemPart is one segment a writer holds in memory, at its offset from the
// end of the file header. Held whole rather than appended to one buffer: a
// buffer that grows to 16 MB copies what it holds every time it does.
type segMemPart struct {
	at  int64
	raw []byte
}

// spillsAdopted counts spill files a rewrite made its file, for a test.
var spillsAdopted int64

// adoptSpill makes sf, a spill file of segments, the file this writer writes:
// what it adds goes after sf's segments, and addSpilled names one of those in
// place. Only before anything was added, and only a file that can be named.
func (w *segFileWriter) adoptSpill(sf *spillFile) bool {
	if w.scratch != nil || w.at != 0 || len(w.mem) != 0 || !sf.adoptable() {
		return false
	}
	w.scratch, w.spill = sf.f, sf
	w.at = sf.at - segFileHdrSizeV5
	return true
}

// addSpilled appends one of table ti's segments from a spill: recorded where
// it is when it is in the adopted file, written like any other otherwise.
func (w *segFileWriter) addSpilled(ti int, sg *spillSeg) error {
	if w.spill == nil || sg.f != w.scratch {
		return w.addSegment(ti, sg.seg.buf)
	}
	for len(w.segs) <= ti {
		w.segs = append(w.segs, nil)
	}
	w.segs[ti] = append(w.segs[ti], [2]int64{sg.off - segFileHdrSizeV5, int64(len(sg.seg.buf))})
	return nil
}

// segWriterMemBytes is how many bytes of segments a writer holds before it
// moves them to a scratch file.
var segWriterMemBytes int64 = 16 << 20

func newSegFileWriter(dir string) (*segFileWriter, error) {
	return &segFileWriter{dir: dir}, nil
}

// newSegFileWriterFor is newSegFileWriter for a rewrite of segPath under its
// writer byte or its merge byte: the scratch is named after the file, so the
// next rewrite can tell a crash's leftover (removeLeftovers).
func newSegFileWriterFor(segPath string) (*segFileWriter, error) {
	return &segFileWriter{dir: filepath.Dir(segPath), base: filepath.Base(segPath)}, nil
}

// addSegment appends one of table ti's segments, in order.
func (w *segFileWriter) addSegment(ti int, raw []byte) error {
	return w.addSegmentBytes(ti, raw, false)
}

// addSegmentOwned is addSegment for bytes nothing will change or unmap before
// finish: held as they are rather than copied. A direct-path load's segments
// (insert_bulk_direct.go), built in memory of their own, are.
func (w *segFileWriter) addSegmentOwned(ti int, raw []byte) error {
	return w.addSegmentBytes(ti, raw, true)
}

func (w *segFileWriter) addSegmentBytes(ti int, raw []byte, owned bool) error {
	for len(w.segs) <= ti {
		w.segs = append(w.segs, nil)
	}
	sg, err := w.place(raw, owned)
	if err != nil {
		return err
	}
	w.segs[ti] = append(w.segs[ti], sg)
	return nil
}

// place puts raw after what the writer holds and returns its (offset, length).
func (w *segFileWriter) place(raw []byte, owned bool) ([2]int64, error) {
	if w.stop != nil && w.stop.Load() {
		return [2]int64{}, errMergeStopped
	}
	at := segAlign8Int64(w.at)
	if w.scratch == nil && at+int64(len(raw)) > segWriterMemBytes {
		// The scratch is the file itself, segments at their final offsets
		// (segFileHdrSizeV5 on); finish adds the directory and the header and
		// renames it into place.
		name := ".segments-*"
		if w.base != "" {
			name = w.base + rewriteScratch
		}
		f, err := os.CreateTemp(w.dir, name)
		if err != nil {
			return [2]int64{}, err
		}
		for _, p := range w.mem {
			if _, err := f.WriteAt(p.raw, segFileHdrSizeV5+p.at); err != nil {
				f.Close()
				os.Remove(f.Name())
				return [2]int64{}, err
			}
		}
		w.scratch, w.mem = f, nil
	}
	if w.scratch != nil {
		if _, err := w.scratch.WriteAt(raw, segFileHdrSizeV5+at); err != nil {
			return [2]int64{}, err
		}
	} else {
		if !owned {
			raw = bytes.Clone(raw)
		}
		w.mem = append(w.mem, segMemPart{at: at, raw: raw})
	}
	w.at = at + int64(len(raw))
	// A file built beside commits is synced as it grows: left to one sync at
	// the end, hundreds of megabytes queue ahead of a commit's own.
	if w.stop != nil && w.scratch != nil && w.at-w.synced >= segWriterMemBytes {
		if err := w.scratch.Sync(); err != nil {
			return [2]int64{}, err
		}
		w.synced = w.at
	}
	return [2]int64{at, int64(len(raw))}, nil
}

// carryOrders keeps the orders the file segs come from holds over them, segs
// being every segment of table ti, written as they are: addOrders writes such
// an order as its bytes instead of building it again.
func (w *segFileWriter) carryOrders(ti int, segs []*segment) {
	var src []*segment
	for _, s := range segs {
		if s.nRows > 0 {
			src = append(src, s)
		}
	}
	if len(src) == 0 {
		return
	}
	for len(w.carried) <= ti {
		w.carried = append(w.carried, nil)
	}
	for _, c := range src[0].keyCovers {
		if slices.Equal(c.src, src) {
			w.carried[ti] = append(w.carried[ti], c)
		}
	}
}

// addOrders writes the orders of every table that has an index one may be
// kept for (segOrderKeys, segBuildKeyOrder), after the tables' segments.
func (w *segFileWriter) addOrders(tables []ConvertedTable, cat ConvertedCatalog) error {
	w.orders = make([][]segWriterOrder, len(tables))
	for ti, t := range tables {
		if ti >= len(w.segs) || len(w.segs[ti]) == 0 {
			continue
		}
		keys := segOrderKeys(t, cat)
		if len(keys) == 0 {
			continue
		}
		var src []*segment
		var vals []map[int]*segOrderCol
		read := false
		for _, key := range keys {
			if w.stop != nil && w.stop.Load() {
				return errMergeStopped
			}
			var o segWriterOrder
			var raws [][]byte
			owned := true
			if c := w.carriedOrder(ti, key); c != nil {
				for _, s := range c.segs {
					raws = append(raws, s.buf)
				}
				owned = false
				segOrdersCarried.Add(1)
			} else {
				if !read {
					var err error
					if src, vals, err = w.orderSource(w.segs[ti], keys); err != nil {
						return err
					}
					read = true
				}
				if src == nil {
					continue
				}
				raws = segBuildKeyOrder(src, key.cols)
				if raws == nil && key.anyKind {
					raws = segBuildValueOrder(src, vals, key.cols)
				}
			}
			for _, raw := range raws {
				sg, err := w.place(raw, owned)
				if err != nil {
					return err
				}
				o.cols, o.segs = key.cols, append(o.segs, sg)
			}
			if o.cols != nil {
				w.orders[ti] = append(w.orders[ti], o)
			}
		}
	}
	return nil
}

// carriedOrder is the order carried for table ti (carryOrders) that is key's:
// over its columns, and in an order it may be kept in -- of int64 blocks
// alone, unless key may be ordered whatever it holds.
func (w *segFileWriter) carriedOrder(ti int, key segOrderKey) *segKeyCover {
	if ti >= len(w.carried) {
		return nil
	}
	for _, c := range w.carried[ti] {
		if slices.Equal(c.cols, key.cols) && (key.anyKind || !c.binary) {
			return c
		}
	}
	return nil
}

// orderSource is a table's segments with rows, for segBuildKeyOrder to order
// by keys; nil where one does not open or they pass segOrderMaxRows or
// segOrderMaxBytes. A segment in the scratch file is read one at a time and
// only its rowids and the keys' columns are held: their clean int64 blocks in
// the segment, the other columns of a key ordered whatever it holds in vals,
// one map a segment.
func (w *segFileWriter) orderSource(segs [][2]int64, keys []segOrderKey) (src []*segment, vals []map[int]*segOrderCol, err error) {
	rows, held := 0, 0
	var buf []byte
	for _, sg := range segs {
		var raw []byte
		if w.scratch != nil {
			buf = slices.Grow(buf[:0], int(sg[1]))[:sg[1]]
			if _, err := w.scratch.ReadAt(buf, segFileHdrSizeV5+sg[0]); err != nil {
				return nil, nil, err
			}
			raw = buf
		} else {
			for _, p := range w.mem {
				if p.at == sg[0] {
					raw = p.raw
				}
			}
		}
		s, err := openSegment(raw)
		if err != nil {
			return nil, nil, nil
		}
		if s.nRows == 0 {
			continue
		}
		if rows += s.nRows; rows > segOrderMaxRows {
			return nil, nil, nil
		}
		if w.scratch == nil {
			src = append(src, s)
			continue
		}
		cols, v := segKeyColumns(s, keys)
		if cols == nil {
			return nil, nil, nil
		}
		held += len(cols.buf)
		for _, k := range v {
			held += 9*len(k.typ) + len(k.heap)
		}
		if held > segOrderMaxBytes {
			return nil, nil, nil
		}
		if v != nil && vals == nil {
			vals = make([]map[int]*segOrderCol, len(src), len(segs))
		}
		if vals != nil {
			vals = append(vals, v)
		}
		src = append(src, cols)
	}
	return src, vals, nil
}

// finish writes the file at path: tables' metadata (their Segments are not
// read -- addSegment supplied them), the catalog, and the scratch's segments.
func (w *segFileWriter) finish(path string, tables []ConvertedTable, cat ConvertedCatalog, srcChangeCounter, srcPageCount uint32) error {
	if err := w.addOrders(tables, cat); err != nil {
		return err
	}
	var dir []byte
	dir = binary.LittleEndian.AppendUint32(dir, uint32(len(tables)))
	// The directory records each segment's offset, which is not known until the
	// directory's own length is -- so lay the directory out first with zeroed
	// offsets, remember where each one sits, then fill them in.
	type patch struct {
		at      int
		scratch int64
	}
	var patches []patch
	for ti, t := range tables {
		dir = appendLenString(dir, t.Name)
		dir = appendLenString(dir, t.SQL)
		dir = binary.LittleEndian.AppendUint32(dir, uint32(len(t.Cols)))
		for _, c := range t.Cols {
			dir = appendLenString(dir, c)
		}
		// The IPK column, which version 2 did not record and could not
		// reconstruct. It is not a convenience: that column is the ROWID under
		// another name and the stored record holds a NULL in it (see
		// ConvertedTable.IPK), so a file without it cannot be converted back to
		// SQLite, and COMPACTION cannot rebuild its own segments. "The format is
		// self-sufficient" was false for exactly this field.
		dir = binary.LittleEndian.AppendUint64(dir, uint64(int64(t.IPK)))
		var segs [][2]int64
		if ti < len(w.segs) {
			segs = w.segs[ti]
		}
		dir = binary.LittleEndian.AppendUint32(dir, uint32(len(segs)))
		for _, sg := range segs {
			patches = append(patches, patch{at: len(dir), scratch: sg[0]})
			dir = binary.LittleEndian.AppendUint64(dir, 0) // offset, patched below
			dir = binary.LittleEndian.AppendUint64(dir, uint64(sg[1]))
		}
	}

	// The CATALOG, after every table entry: what the file needs to be restored
	// from, and to be opened as a database at all.
	dir = binary.LittleEndian.AppendUint32(dir, uint32(len(cat.Objects)))
	for _, o := range cat.Objects {
		dir = appendLenString(dir, o.Type)
		dir = appendLenString(dir, o.Name)
		dir = appendLenString(dir, o.TblName)
		dir = appendLenString(dir, o.SQL)
	}
	dir = binary.LittleEndian.AppendUint32(dir, uint32(len(cat.Sequences)))
	for _, sq := range cat.Sequences {
		dir = appendLenString(dir, sq.Table)
		dir = binary.LittleEndian.AppendUint64(dir, uint64(sq.Seq))
	}
	// The schema cookie, after the sequences so a v4 reader that predates it stops
	// at a clean boundary rather than mid-record. The two application-owned words
	// follow it on the same terms -- see ConvertedCatalog.UserVersion.
	dir = binary.LittleEndian.AppendUint32(dir, cat.SchemaVersion)
	dir = binary.LittleEndian.AppendUint32(dir, cat.UserVersion)
	dir = binary.LittleEndian.AppendUint32(dir, cat.ApplicationID)
	dir = binary.LittleEndian.AppendUint32(dir, cat.Encoding)
	dir = binary.LittleEndian.AppendUint32(dir, cat.PageSize)
	dir = binary.LittleEndian.AppendUint32(dir, cat.AutoVacuumPlus1)
	// THE CATALOG ORDER: every table's Rank, then every object's -- the one
	// thing the split into a table list and an object list loses. C lists
	// sqlite_schema in rowid order, which is creation order ("SELECT
	// group_concat(name) FROM sqlite_schema"), and a reader rebuilds that
	// order from these (segment_open.go). Last, like every field before it,
	// so a reader that predates it stops at a clean boundary.
	dir = binary.LittleEndian.AppendUint32(dir, uint32(len(tables)+len(cat.Objects)))
	for _, t := range tables {
		dir = binary.LittleEndian.AppendUint32(dir, t.Rank)
	}
	for _, o := range cat.Objects {
		dir = binary.LittleEndian.AppendUint32(dir, o.Rank)
	}
	// ...and every entry's sqlite_schema ROWID, which is not its rank: C numbers a
	// new row max(rowid)+1, so a DROP leaves a gap the rank closes (SchemaRow.Rowid).
	dir = binary.LittleEndian.AppendUint32(dir, uint32(len(tables)+len(cat.Objects)))
	for _, t := range tables {
		dir = binary.LittleEndian.AppendUint64(dir, uint64(t.Rowid))
	}
	for _, o := range cat.Objects {
		dir = binary.LittleEndian.AppendUint64(dir, uint64(o.Rowid))
	}
	dir = binary.LittleEndian.AppendUint32(dir, cat.JournalWAL)
	// ...and the catalog rows whose rootpage names storage other than their own
	// (ConvertedCatalog.RootEdits), last, on the same terms.
	dir = binary.LittleEndian.AppendUint32(dir, uint32(len(cat.RootEdits)))
	for _, re := range cat.RootEdits {
		dir = appendLenString(dir, re.Name)
		dir = binary.LittleEndian.AppendUint64(dir, uint64(re.Root))
	}
	// ...and every table's ROUTING ROOT (SegmentFile.RootOf), on the same terms.
	dir = binary.LittleEndian.AppendUint32(dir, uint32(len(tables)))
	for _, t := range tables {
		dir = binary.LittleEndian.AppendUint32(dir, t.Root)
	}
	// ...and the capture guard (ConvertedCatalog.CaptureGuard).
	dir = appendLenString(dir, cat.CaptureGuard)
	// ...and every table's orders (segFileOrder), last.
	dir = binary.LittleEndian.AppendUint32(dir, uint32(len(tables)))
	for ti := range tables {
		dir = binary.LittleEndian.AppendUint32(dir, uint32(len(w.orders[ti])))
		for _, o := range w.orders[ti] {
			dir = binary.LittleEndian.AppendUint32(dir, uint32(len(o.cols)))
			for _, c := range o.cols {
				dir = binary.LittleEndian.AppendUint32(dir, uint32(c))
			}
			dir = binary.LittleEndian.AppendUint32(dir, uint32(len(o.segs)))
			for _, sg := range o.segs {
				patches = append(patches, patch{at: len(dir), scratch: sg[0]})
				dir = binary.LittleEndian.AppendUint64(dir, 0)
				dir = binary.LittleEndian.AppendUint64(dir, uint64(sg[1]))
			}
		}
	}

	// Segments from byte 32, the directory after the last of them.
	const base = segFileHdrSizeV5
	dirOff := segAlign8Int64(base + w.at)
	for _, p := range patches {
		binary.LittleEndian.PutUint64(dir[p.at:], uint64(base+p.scratch))
	}
	head := make([]byte, segFileHdrSizeV5)
	copy(head, segFileMagic)
	binary.LittleEndian.PutUint32(head[4:], segFileVersion)
	binary.LittleEndian.PutUint32(head[8:], uint32(len(tables)))
	binary.LittleEndian.PutUint32(head[12:], uint32(len(dir)))
	binary.LittleEndian.PutUint32(head[16:], srcChangeCounter)
	binary.LittleEndian.PutUint32(head[20:], srcPageCount)
	binary.LittleEndian.PutUint64(head[24:], uint64(dirOff))
	if w.scratch != nil {
		// The segments are already in place: the directory and the header
		// complete the file, and it takes path's name.
		f := w.scratch
		if _, err := f.WriteAt(dir, dirOff); err != nil {
			return err
		}
		if _, err := f.WriteAt(head, 0); err != nil {
			return err
		}
		if err := f.Chmod(0o644); err != nil { // CreateTemp's 0600 is not what a database file gets
			return err
		}
		if sf := w.spill; sf != nil {
			return w.nameSpill(sf, path, dirOff+int64(len(dir)))
		}
		if err := f.Close(); err != nil {
			return err
		}
		w.scratch = nil
		if err := fsio.Rename(f.Name(), path); err != nil { // see fsio.Rename
			os.Remove(f.Name())
			return err
		}
		return nil
	}
	out, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	// Each part at its offset, rather than one image of the file built first:
	// the alignment between two reads as the zeros of the truncated file.
	if _, err := out.WriteAt(head, 0); err != nil {
		out.Close()
		return err
	}
	for _, p := range w.mem {
		if _, err := out.WriteAt(p.raw, base+p.at); err != nil {
			out.Close()
			return err
		}
	}
	if _, err := out.WriteAt(dir, dirOff); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// nameSpill completes an adopted spill file as path: it takes the name, or,
// across filesystems, where it cannot, its bytes are copied there. Either way
// it is a database file from here, and spills go on in another.
func (w *segFileWriter) nameSpill(sf *spillFile, path string, size int64) error {
	w.scratch, w.spill = nil, nil
	if err := sf.nameAs(path); err == nil {
		sf.adopted = true
		spillsAdopted++
		return nil
	}
	out, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	// A LimitedReader over the file, so os.File.ReadFrom can hand the copy to
	// copy_file_range on Linux; every other access to the spill is positioned.
	if _, err := sf.f.Seek(0, io.SeekStart); err != nil {
		out.Close()
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(sf.f, size)); err != nil {
		out.Close()
		return err
	}
	// Its tail is this writer's: a spill writes past what it holds, from at.
	return out.Close()
}

// discard removes the scratch file, if there is one; it is safe after finish.
// An adopted spill file stays: it is its store's.
func (w *segFileWriter) discard() {
	w.mem = nil
	if w.spill != nil {
		w.scratch, w.spill = nil, nil
		return
	}
	if w.scratch == nil {
		return
	}
	name := w.scratch.Name()
	w.scratch.Close()
	os.Remove(name)
}

func segAlign8Int64(n int64) int64 { return (n + 7) &^ 7 }

// OpenSegmentFile maps a segment file. The segments it hands back alias the
// mapping, so they cost nothing to open and are invalid after Close.
func OpenSegmentFile(path string) (*SegmentFile, error) {
	fd, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	key, keyed := segFileKeyOf(fd)
	if keyed {
		if f := sharedSegFileFor(key); f != nil {
			fd.Close()
			return f, nil
		}
	}
	m, err := mmapfile.OpenFile(fd)
	if err != nil {
		return nil, err
	}
	f, err := parseSegmentFile(m)
	if err != nil || !keyed || !m.Mapped() {
		return f, err
	}
	return shareSegFile(key, f), nil
}

// parseSegmentFile reads the header and directory of a mapped segment file,
// closing the mapping when it is not one.
func parseSegmentFile(m *mmapfile.File) (*SegmentFile, error) {
	buf := m.Data()
	if len(buf) < segFileHdrSize || string(buf[:4]) != segFileMagic {
		m.Close()
		return nil, fmt.Errorf("segment file: not a segment file")
	}
	switch v := binary.LittleEndian.Uint32(buf[4:]); {
	case v > segFileVersion:
		m.Close()
		return nil, fmt.Errorf("segment file: format version %d is from a newer musql; this build reads versions %d to %d", v, segFileMinVersion, segFileVersion)
	case v < segFileMinVersion:
		m.Close()
		return nil, fmt.Errorf("segment file: format version %d is older than this build reads (%d to %d)", v, segFileMinVersion, segFileVersion)
	}
	nTables := int(binary.LittleEndian.Uint32(buf[8:]))
	dirLen := int(binary.LittleEndian.Uint32(buf[12:]))
	// Version 4's directory follows its header; version 5's is wherever the
	// header says, after the segments.
	dirOff := uint64(segFileHdrSize)
	if binary.LittleEndian.Uint32(buf[4:]) >= 5 {
		if len(buf) < segFileHdrSizeV5 {
			m.Close()
			return nil, fmt.Errorf("segment file: header truncated")
		}
		dirOff = binary.LittleEndian.Uint64(buf[24:])
	}
	if dirOff > uint64(len(buf)) || uint64(dirLen) > uint64(len(buf))-dirOff {
		m.Close()
		return nil, fmt.Errorf("segment file: directory overruns the file")
	}
	d := &segDirReader{buf: buf[dirOff : dirOff+uint64(dirLen)]}
	if got := int(d.u32()); got != nTables {
		m.Close()
		return nil, fmt.Errorf("segment file: header says %d tables, directory says %d", nTables, got)
	}
	f := &SegmentFile{m: m, version: binary.LittleEndian.Uint32(buf[4:]),
		srcChangeCounter: binary.LittleEndian.Uint32(buf[16:]),
		srcPageCount:     binary.LittleEndian.Uint32(buf[20:])}
	for i := 0; i < nTables; i++ {
		t := SegmentFileTable{Name: d.str(), SQL: d.str()}
		nCols := int(d.u32())
		for c := 0; c < nCols; c++ {
			t.Cols = append(t.Cols, d.str())
		}
		t.IPK = int(int64(d.u64()))
		nSegs := int(d.u32())
		for sgi := 0; sgi < nSegs; sgi++ {
			off, ln := d.u64(), d.u64()
			if d.err != nil || off+ln > uint64(len(buf)) {
				m.Close()
				return nil, fmt.Errorf("segment file: table %q segment %d overruns the file", t.Name, sgi)
			}
			t.segs = append(t.segs, buf[off:off+ln])
		}
		f.tables = append(f.tables, t)
	}
	nObjs := int(d.u32())
	for i := 0; i < nObjs; i++ {
		f.catalog.Objects = append(f.catalog.Objects, ConvertedObject{
			Type: d.str(), Name: d.str(), TblName: d.str(), SQL: d.str(),
		})
	}
	nSeqs := int(d.u32())
	for i := 0; i < nSeqs; i++ {
		f.catalog.Sequences = append(f.catalog.Sequences, ConvertedSequence{
			Table: d.str(), Seq: int64(d.u64()),
		})
	}
	// The trailing words may be absent in a file written before they existed; a
	// short read leaves each 0, which is what those files meant.
	if d.remaining() >= 4 {
		f.catalog.SchemaVersion = d.u32()
	}
	if d.remaining() >= 4 {
		f.catalog.UserVersion = d.u32()
	}
	if d.remaining() >= 4 {
		f.catalog.ApplicationID = d.u32()
	}
	if d.remaining() >= 4 {
		f.catalog.Encoding = d.u32()
	}
	if d.remaining() >= 4 {
		f.catalog.PageSize = d.u32()
	}
	if d.remaining() >= 4 {
		f.catalog.AutoVacuumPlus1 = d.u32()
	}
	if d.remaining() >= 4 {
		if n := int(d.u32()); n == len(f.tables)+len(f.catalog.Objects) {
			for i := range f.tables {
				f.tables[i].Rank = d.u32()
			}
			for i := range f.catalog.Objects {
				f.catalog.Objects[i].Rank = d.u32()
			}
		}
	}
	if d.remaining() >= 4 {
		if n := int(d.u32()); n == len(f.tables)+len(f.catalog.Objects) {
			for i := range f.tables {
				f.tables[i].Rowid = int64(d.u64())
			}
			for i := range f.catalog.Objects {
				f.catalog.Objects[i].Rowid = int64(d.u64())
			}
		}
	}
	if d.remaining() >= 4 {
		f.catalog.JournalWAL = d.u32()
	}
	if d.remaining() >= 4 {
		n := int(d.u32())
		for i := 0; i < n && d.err == nil; i++ {
			name := d.str()
			f.catalog.RootEdits = append(f.catalog.RootEdits, ConvertedRootEdit{Name: name, Root: int64(d.u64())})
		}
	}
	if d.remaining() >= 4 {
		if n := int(d.u32()); n == len(f.tables) {
			for i := range f.tables {
				f.tables[i].Root = d.u32()
			}
		}
	}
	if d.remaining() >= 4 {
		f.catalog.CaptureGuard = d.str()
	}
	if f.version >= 8 && d.remaining() >= 4 {
		if n := int(d.u32()); n == len(f.tables) {
			for i := range f.tables {
				t := &f.tables[i]
				for range int(d.u32()) {
					o := segFileOrder{anyKind: f.version >= 9}
					for range int(d.u32()) {
						c := int(d.u32())
						if d.err == nil && c >= len(t.Cols) {
							m.Close()
							return nil, fmt.Errorf("segment file: table %q is ordered by column %d of %d", t.Name, c, len(t.Cols))
						}
						o.cols = append(o.cols, c)
					}
					for range int(d.u32()) {
						off, ln := d.u64(), d.u64()
						if d.err != nil || off+ln > uint64(len(buf)) {
							m.Close()
							return nil, fmt.Errorf("segment file: table %q order overruns the file", t.Name)
						}
						o.segs = append(o.segs, buf[off:off+ln])
					}
					if d.err != nil {
						break
					}
					t.orders = append(t.orders, o)
				}
			}
		}
	}
	if d.err != nil {
		m.Close()
		return nil, fmt.Errorf("segment file: directory is malformed: %w", d.err)
	}
	if f.version < concatFixVersion {
		if err := f.fixLegacyConcat(); err != nil {
			m.Close()
			return nil, fmt.Errorf("segment file: recomputing generated columns: %w", err)
		}
	}
	return f, nil
}

// openSegments opens every segment of one table, over the mapped bytes.
func (t SegmentFileTable) openSegments() ([]*segment, error) {
	out := make([]*segment, 0, len(t.segs))
	for i, raw := range t.segs {
		s, err := openSegment(raw)
		if err != nil {
			return nil, fmt.Errorf("table %q segment %d: %w", t.Name, i, err)
		}
		out = append(out, s)
	}
	attachKeyOrders(out, t.orders)
	return out, nil
}

func appendLenString(b []byte, s string) []byte {
	b = binary.LittleEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

// segDirReader walks the directory, remembering the first overrun rather than
// panicking on it: a malformed file is an error at open, never a fault in a
// scan.
type segDirReader struct {
	buf []byte
	pos int
	err error
}

func (d *segDirReader) need(n int) bool {
	if d.err != nil || d.pos+n > len(d.buf) {
		if d.err == nil {
			d.err = fmt.Errorf("directory truncated at byte %d", d.pos)
		}
		return false
	}
	return true
}

// remaining is how many bytes of the directory are still unread, so a field
// APPENDED to the format can be read when present and defaulted when not.
func (d *segDirReader) remaining() int {
	if d.err != nil {
		return 0
	}
	return len(d.buf) - d.pos
}

func (d *segDirReader) u32() uint32 {
	if !d.need(4) {
		return 0
	}
	v := binary.LittleEndian.Uint32(d.buf[d.pos:])
	d.pos += 4
	return v
}

func (d *segDirReader) u64() uint64 {
	if !d.need(8) {
		return 0
	}
	v := binary.LittleEndian.Uint64(d.buf[d.pos:])
	d.pos += 8
	return v
}

func (d *segDirReader) str() string {
	n := int(d.u32())
	if !d.need(n) {
		return ""
	}
	s := string(d.buf[d.pos : d.pos+n])
	d.pos += n
	return s
}
