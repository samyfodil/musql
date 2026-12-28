package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/samyfodil/musql/internal/fsio"
)

// THE TEMP DATABASE'S FILE.
//
// The temp database is a segment file and delta in the temp directory, written by
// the same code as main's, with committed rows read through the same row store.
// Commits after main's: appending changes or rewriting on catalog changes.
// Failed main commits leave the temp file untouched (atomic). The connection claims
// and removes the file; otherwise it's removed at session close.

// tempStoreDirForTest overrides temp file location for tests; empty uses system temp.
var tempStoreDirForTest string

// tempPair is the TEMP database's file pair.
type tempPair struct {
	path string
	// src is the committed pair, read by every temp table's row store.
	src *ReadOnlyPager
	// tableIndex and ipkOf are the file's table directory.
	tableIndex map[string]int
	ipkOf      map[string]int
	// fp is the temp catalog; commit rewrites if it differs.
	fp string
	// Identity and append point, as Session keeps main's.
	baseCtr, endCtr uint32
	appendAt        SegDeltaAppendState
	// claimed: connection owns this pair and removes it.
	claimed bool
	// cols is the pair read again after a commit appended to its delta, which
	// src predates; appended says src is stale. See tempColumns.
	cols     *ReadOnlyPager
	appended bool
}

// tempColumns is the TEMP file's committed segments and delta as the columnar
// fast paths read them -- committedColumns' counterpart: the pair's own pager
// until a commit appends to its delta, then a reading of the pair taken after
// it. nil when there is no file or it will not open.
func (db *DB) tempColumns() *ReadOnlyPager {
	tp := db.tempPair
	// An empty fp is a commit that failed part way: the next one rewrites the
	// file from the live rows, and until then the file is not theirs.
	if tp == nil || tp.src == nil || tp.fp == "" {
		return nil
	}
	if !tp.appended {
		return tp.src
	}
	if tp.cols == nil {
		p, err := openSegmentColumnsUnlocked(tp.path)
		if err != nil {
			return nil
		}
		tp.cols = p
	}
	return tp.cols
}

// fileSize is path's size, 0 when it cannot be read.
func fileSize(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size()
	}
	return 0
}

// dropTempColumns closes the reading tempColumns took after an append.
func (tp *tempPair) dropTempColumns() {
	if tp.cols != nil {
		tp.cols.Close()
		tp.cols = nil
	}
}

// tempCommittedColumns gives src, the TEMP reader's source, the committed
// segments of every temp table not written since the temp file's last commit,
// as buildSegSource does for main's: the table's file and delta are then its
// rows, and the columnar paths (count, sum, DISTINCT, GROUP BY, the JIT's
// scans) read them where they would otherwise walk the row store. Its row
// store still answers row reads.
func (db *DB) tempCommittedColumns(src *segSource) {
	if db.tempBorrowed {
		return
	}
	var cols *ReadOnlyPager
	for _, t := range db.tables {
		if !t.isTemp || !t.inFile || t.rowsWrittenSinceCommit || t.bulk != nil || t.aliasOf != "" || t.rows == nil {
			continue
		}
		if cols == nil {
			if cols = db.tempColumns(); cols == nil || cols.segs == nil || cols.segs.file == nil {
				return
			}
		}
		// The file's entry of its name, as the table still is: an ALTER since
		// the last rewrite leaves the file describing the table it was.
		ti, ok := db.tempPair.tableIndex[t.name]
		if !ok || ti >= len(cols.segs.file.tables) || cols.segs.file.tables[ti].SQL != t.sql {
			continue
		}
		root := cols.segs.file.RootOf(ti)
		if segs, have := cols.segs.byRoot[root]; have {
			src.byRoot[t.rootPage] = segs
			if fti, known := cols.segs.tableOf[root]; known {
				src.tableOf[t.rootPage] = fti
			}
		}
	}
	if cols != nil && len(src.tableOf) > 0 {
		src.delta = cols.segs.delta
	}
}

// tempInFile reports whether TEMP is a file (true) or in-memory (false).
func (db *DB) tempInFile() bool { return db.tempStore != 2 }

// takeTempChanges removes the TEMP tables' changes from the change log, leaving
// main's in order, and returns them -- the temp commit's input.
func (db *DB) takeTempChanges() *changeLog {
	temp := new(changeLog)
	allTemp := true
	for ch := range db.changeLog.all() {
		if !ch.Temp {
			allTemp = false
			break
		}
	}
	// A commit that wrote only TEMP rows hands its log over whole: copying a
	// million-row load's records out one by one was a fifth of its commit.
	if allTemp {
		*temp, db.changeLog = db.changeLog, changeLog{}
		for ch := range temp.all() {
			ch.Temp = false // a record of the TEMP file names its table plainly
		}
		return temp
	}
	db.changeLog.compact(func(ch *RowChange) bool { return !ch.Temp }, func(ch RowChange) {
		ch.Temp = false
		temp.push(ch)
	})
	return temp
}

// tempCatalogFingerprint is the TEMP catalog as a string: every temp object and
// the temp header. The file is rewritten whenever it moves.
func (db *DB) tempCatalogFingerprint() string {
	var b strings.Builder
	h := db.tempHdr()
	b.WriteString("C" + strconv.FormatUint(uint64(h.cookie), 10) + "U" + strconv.FormatUint(uint64(h.userVersion), 10) +
		"A" + strconv.FormatUint(uint64(h.applicationID), 10))
	for _, r := range db.segmentSchemaRows() {
		if r.Temp {
			b.WriteString("\x00" + r.Type + "\x01" + r.Name + "\x01" + r.SQL)
		}
	}
	return b.String()
}

// tempMutatedOutsideChangeLog is mutatedOutsideChangeLog for the TEMP tables: a
// temp row written without a change record cannot become a delta record.
func (db *DB) tempMutatedOutsideChangeLog(changes *changeLog) bool {
	described := map[string]bool{}
	last := ""
	for c := range changes.all() {
		if c.Table != last { // runs of one table: fold each name once per run
			described[strings.ToLower(c.Table)] = true
			last = c.Table
		}
	}
	for _, t := range db.tables {
		if t.isTemp && t.rowsWrittenSinceCommit && t.rows != nil && (t.bulk != nil || !described[strings.ToLower(t.name)] || db.engineWrote(t)) {
			return true
		}
	}
	return false
}

// commitTempFile writes this commit's TEMP changes to the temp file. It runs after
// main's commit succeeded.
func (db *DB) commitTempFile(changes *changeLog) (err error) {
	if !db.tempInFile() || (db.tempPair == nil && !db.holdsAnyTempObject()) {
		return nil
	}
	defer func() {
		// A commit that failed part way leaves a file that is not the rows: the
		// next one rewrites it from them, and tempColumns serves none of it.
		if err != nil && db.tempPair != nil {
			db.tempPair.fp = ""
		}
		for _, t := range db.tables {
			if t.isTemp {
				t.rowsWrittenSinceCommit, t.rowsOutsideLog = false, false
			}
		}
	}()
	fp := db.tempCatalogFingerprint()
	tp := db.tempPair
	if tp == nil || tp.fp != fp || db.tempMutatedOutsideChangeLog(changes) {
		return db.rewriteTempFile(fp)
	}
	// Main's compaction rule (commitMainLocked): a batch that takes the delta
	// past compactionThreshold rewrites the file instead, which costs less than
	// the log and leaves reads nothing to merge. A temp file never compacted, so
	// a million-row INSERT left every later read replaying a million records.
	limit := compactionThreshold(fileSize(tp.path)) - fileSize(segDeltaPath(tp.path))
	if int64(changes.len())*segDeltaMinRecord > limit {
		return db.rewriteTempFile(fp)
	}
	recs, err := segDeltaRecordsInto(nil, changes.len(), changes.all(), tp.tableIndex, tp.ipkOf, db.storeOf(true))
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		return nil
	}
	if segDeltaBatchBytesExceed(recs, limit) {
		return db.rewriteTempFile(fp)
	}
	// Whatever the append does, src's delta no longer is the file's.
	tp.appended = true
	tp.dropTempColumns()
	tp.endCtr++
	// No fsync: temp database doesn't outlive the connection.
	aerr := appendSegmentDeltaAt(tp.path, tp.baseCtr, 0, recs, tp.endCtr, 0, &tp.appendAt, syncNone, true)
	// The temp file is deleted when its connection closes, so its delta is not
	// held open between commits.
	if tp.appendAt.f != nil {
		tp.appendAt.f.Close()
		tp.appendAt.f, tp.appendAt.fi = nil, nil
	}
	if aerr != nil {
		tp.endCtr--
		return fmt.Errorf("engine: TEMP database: %w", aerr)
	}
	return nil
}

// rewriteTempFile writes the whole TEMP database to its file and rebases every
// temp table onto it: their committed rows are the file's now, and nothing of
// theirs is held in memory.
func (db *DB) rewriteTempFile(fp string) error {
	tp := db.tempPair
	if tp == nil {
		f, cerr := os.CreateTemp(tempStoreDirForTest, "musql-temp-*.musq")
		if cerr != nil {
			return fmt.Errorf("engine: TEMP database: %w", cerr)
		}
		f.Close()
		tp = &tempPair{path: f.Name()}
		db.tempPair = tp
	}
	w, werr := newSegFileWriter(filepath.Dir(tp.path))
	if werr != nil {
		return fmt.Errorf("engine: TEMP database: %w", werr)
	}
	defer w.discard()
	tables, cat, err := db.segmentFileContentsOf(true, w)
	if err != nil {
		return err
	}
	ctr := tp.endCtr + 1
	tmp := tp.path + ".new"
	if werr := w.finish(tmp, tables, cat, ctr, 0); werr != nil {
		os.Remove(tmp)
		tp.fp = ""
		return fmt.Errorf("engine: TEMP database: %w", werr)
	}
	if rerr := fsio.Rename(tmp, tp.path); rerr != nil { // see fsio.Rename
		os.Remove(tmp)
		tp.fp = ""
		return fmt.Errorf("engine: TEMP database: %w", rerr)
	}
	os.Remove(segDeltaPath(tp.path))
	src, oerr := openSegmentsUnlocked(tp.path)
	if oerr != nil {
		tp.fp = ""
		return fmt.Errorf("engine: TEMP database: %w", oerr)
	}
	tableIndex, ipkOf := SegmentFileTableIndex(src.segs.file)
	for _, t := range db.tables {
		if !t.isTemp || t.aliasOf != "" {
			continue
		}
		t.inFile = false
		if ti, ok := tableIndex[t.name]; ok {
			t.rows = newSegRowStoreAt(src, src.segs.file.RootOf(ti), t)
			t.bulk = nil // its direct-path load is the file's segments now
			t.inFile = true
		}
	}
	old := tp.src
	tp.dropTempColumns()
	tp.src, tp.tableIndex, tp.ipkOf, tp.fp, tp.appended = src, tableIndex, ipkOf, fp, false
	tp.appendAt.release()
	tp.baseCtr, tp.endCtr = ctr, ctr
	if old != nil {
		old.Close()
	}
	return nil
}

// removeTempFile deletes the TEMP database's files.
func (tp *tempPair) remove() {
	if tp == nil {
		return
	}
	tp.dropTempColumns()
	if tp.src != nil {
		tp.src.Close()
		tp.src = nil
	}
	os.Remove(tp.path)
	os.Remove(segDeltaPath(tp.path))
	os.Remove(tp.path + ".new")
}

// Close removes the connection's TEMP database file -- the connection is
// closing, and C deletes its temp database with it.
func (t *TempDatabase) Close() {
	if t != nil && t.pair != nil {
		t.pair.remove()
		t.pair = nil
	}
}

// dropTempFileIfUnclaimed removes the temp file of a session closing with no
// connection to hand it to.
func (db *DB) dropTempFileIfUnclaimed() {
	if db.tempPair != nil && !db.tempPair.claimed {
		db.tempPair.remove()
		db.tempPair = nil
	}
}
