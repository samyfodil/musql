package engine

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/samyfodil/musql/internal/fsio"
)

// CREATING a segment database, and changing its SCHEMA.
//
// The engine does not open SQLite files; they are converted first.
//
// Two capabilities were missing, and neither is the one I first claimed. I said
// the conformance gates forced the SQLite path because they build their databases
// through musql. That was WRONG: the gates compare RESULTS between musql and C
// SQLite -- C writes its own .db, musql writes its own file, nothing is shared --
// so the oracle never needs musql to open a SQLite file. What was actually
// missing:
//
//  1. a way to create an EMPTY segment database, since every segment file came from
//     exporting a .db;
//  2. DDL, because a delta carries ROWS and the catalog lives in the segment
//     file's directory.
//
// ---- the split, and why DDL is allowed to be expensive ----
//
// A row change APPENDS: translate, write one batch, fsync (segment_write.go).
// That is the hot path and it is 61us-2.4ms depending on the durability asked
// for.
//
// A catalog change REWRITES THE WHOLE FILE, unless it leaves the table
// directory as it is: a view, a trigger or a header word is a catalog record in
// the delta instead (segment_delta_catalog.go), since scripts create and drop
// views as they run. Table and index DDL is rarer -- a schema moves once per
// deploy, not once per statement -- so paying O(database) for it buys a much
// simpler and more checkable design than threading directory changes through
// the delta.
//
// It also has to COMPACT first, and that is correctness rather than tidiness: a
// delta record names its table by its INDEX in the directory, so a DROP TABLE
// that removes an entry silently repoints every record after it. Folding the log
// in before the directory moves means there are no records left to repoint.

// CreateFile creates an empty segment database at path, replacing anything
// already there.
func CreateFile(path string) error {
	// Every change to the pair is announced in the lock file's change word
	// (segment_change.go), so a reader's freshness check can skip the stamps.
	endChange, cerr := segChangeBegin(path)
	if cerr != nil {
		return cerr
	}
	defer endChange()
	// A delta beside the old file describes rows that are about to stop existing.
	if err := fsio.Remove(segDeltaPath(path)); err != nil && !os.IsNotExist(err) {
		return err
	}
	// Counter 1, pages 1: a state, not a page count. A segment file has no pages;
	// the pair (counter, pages) exists only so a delta can name the file it
	// extends and so AttachSegments can compare a converted database against it.
	return WriteSegmentFileWithCatalog(path, nil, ConvertedCatalog{}, 1, 1)
}

// Create creates an empty segment database and opens a write session on
// it -- CreateFile followed by OpenWrite.
func Create(path string) (*Session, error) {
	if err := CreateFile(path); err != nil {
		return nil, err
	}
	return OpenWrite(path)
}

// rewriteFile writes the whole database this session holds back out as a new
// segment file: every table's rows from its row store, and the catalog from the
// session's own objects.
//
// It is how a catalog change is persisted, and it is also what makes a segment
// session able to CREATE a table at all -- there is nowhere else for the
// directory entry to come from.
func (n *Session) rewriteFile() error { return n.rewriteFileKeeping(false) }

// rewriteFileKeeping is rewriteFile keeping the stores' indexes (rebase) when
// keepIndexes says the rewrite moves bytes and no row, as a commit's does.
func (n *Session) rewriteFileKeeping(keepIndexes bool) error {
	db := n.DB
	// An append load's rows (insert_append_delta.go) are entries for a delta
	// this rewrite replaces: into the row store, which the rewrite writes from.
	db.settleAppendLoads(true)
	stopMerge(n.segPath)
	// Every change to the pair is announced in the lock file's change word
	// (segment_change.go), so a reader's freshness check can skip the stamps.
	endChange, cerr := segChangeBegin(n.segPath)
	if cerr != nil {
		return cerr
	}
	defer endChange()
	// NOTHING ANOTHER WRITER COMMITTED MAY BE LOST, and nothing of THIS session's
	// transaction may land before the rename does.
	//
	// This function writes the whole file from THIS session's row stores, so a
	// batch another connection appended and this session never loaded would be
	// destroyed by it. That is not theoretical: two replicated nodes share a file
	// between an application connection and a sync connection, and a CREATE TABLE
	// IF NOT EXISTS on one of them deleted the other's committed rows. The
	// stale-image check below refuses the rewrite outright when anyone has
	// committed since this session loaded, so what it writes is the file as it
	// stands plus this transaction -- every table is loaded from the session's own
	// source (segmentFileContentsOf), which nothing has moved.
	//
	// It used to append the transaction's pending rows to the delta first and
	// reload every file table through a reopened source. That made the rewrite TWO
	// commit points: a rewrite that then failed -- or was refused by "PRAGMA
	// max_size", which can only judge the file once it is built -- left the rows
	// durable and the DDL undone. The reload had been how other writers' rows were
	// folded in; the stale-image check made it a no-op, so it is gone, and the
	// rename below is the only commit point.
	//
	// The pairing identity is the FILE's, not this session's. Each session was
	// incrementing its own endCtr, so two writers on one file produced different
	// counters for it and one of them then wrote a delta header naming a base the
	// file no longer had ("delta was built for counter 11 pages 1; this file is
	// counter 7"). Re-read it before appending anything.
	if err := n.refreshPairIdentity(); err != nil {
		return err
	}
	// A REWRITE WRITES THE WHOLE DATABASE from this session's view of it, so a
	// commit by anyone else since this session loaded makes that view the wrong
	// thing to write -- the same stale-image refusal the delta path applies, for a
	// bigger blast radius: without it, an ALTER racing another writer's INSERT
	// would drop that row.
	if n.loadedCtr != n.endCtr || n.loadedPages != n.endPages {
		return fmt.Errorf("%w: another connection committed while this transaction was open", ErrBusy)
	}
	// Write beside the target and rename, so an interruption leaves the previous
	// file intact rather than a half-written directory.
	dir := filepath.Dir(n.segPath)
	if n.commitF != nil && !db.inMemory && !n.swept {
		n.swept = true // once a session: a small rewrite must not list a large directory each time
		removeLeftovers(n.segPath, n.commitF)
	}
	w, werr := newSegFileWriterFor(n.segPath)
	if werr != nil {
		return werr
	}
	defer w.discard()
	tables, cat, berr := db.segmentFileContents(w)
	if berr != nil {
		return berr
	}
	tmp, terr := os.CreateTemp(dir, filepath.Base(n.segPath)+rewriteDDL)
	if terr != nil {
		return terr
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)

	n.endCtr++
	if werr := w.finish(tmpPath, tables, cat, n.endCtr, n.endPages); werr != nil {
		n.endCtr--
		return werr
	}
	// "PRAGMA max_size" (DB.SetMaxSize): the new file replaces segments and delta
	// both, so its size alone is what the database will hold. Refused here,
	// nothing of the transaction is durable -- the temporary file goes with the
	// deferred remove.
	if n.maxSize > 0 {
		if st, serr := os.Stat(tmpPath); serr != nil || st.Size() > n.maxSize {
			n.endCtr--
			if serr != nil {
				return serr
			}
			return ErrDiskFull
		}
	}
	if !db.inMemory { // see commitSync: nothing of an in-memory database outlives it
		if serr := syncSegFile(tmpPath); serr != nil {
			n.endCtr--
			return serr
		}
	}
	// The swap is the rename and its directory sync: the new file holds this
	// commit, which no reader is served before it is durable. The old delta,
	// left beside the new file, names the old file, so no reader replays it;
	// it goes once readers are back, and the next commit replaces it if not.
	renamed := false
	if rerr := n.replaceFiles(n.busyTimeout(), true, func() error {
		if rerr := fsio.Rename(tmpPath, n.segPath); rerr != nil { // see fsio.Rename
			return rerr
		}
		renamed = true
		if !db.inMemory {
			return syncDir(n.segPath)
		}
		return nil
	}); rerr != nil {
		if !renamed {
			n.endCtr--
		}
		return rerr
	}
	// Its rows are in the segments now, and its records named table indexes
	// the new directory may not use.
	fsio.Remove(segDeltaPath(n.segPath))
	if !db.inMemory {
		syncDir(n.segPath)
	}
	// A direct-path load's segments are in the file now. Its table's row store
	// holds none of them, which is right only once rebase below has pointed the
	// session at this file; until then they are kept, for the fallback after it.
	var bulked []*tableMeta
	for _, t := range db.tables {
		if t.bulk != nil && !t.isTemp { // a TEMP table's load is the temp file's (rewriteTempFile)
			bulked = append(bulked, t)
		}
	}
	// The next commit's batch goes into space written now, off its path
	// (segment_delta_tail.go). Not under max_size, which counts the file's
	// bytes, tail included. The rewrite is already durable: a tail that fails
	// to write leaves no delta, and the next commit creates one as before.
	n.deltaEnd = segDeltaHdrSize
	if !db.inMemory && n.maxSize == 0 && deltaTailWanted {
		if st, serr := os.Stat(n.segPath); serr == nil {
			writeDeltaTail(n.segPath, n.endCtr, n.endPages, deltaTailSize(st.Size()))
		}
	}

	// The file's identity moved, so the session's pairing and its append point
	// both start again from it.
	n.baseCtr, n.basePages = n.endCtr, n.endPages
	n.loadedCtr, n.loadedPages = n.endCtr, n.endPages // every row was folded in above
	n.legacyConcat = false                            // the file is this build's version now
	n.appendAt.release()
	f, ferr := OpenSegmentFile(n.segPath)
	if ferr != nil {
		return ferr
	}
	n.tableIndex, n.ipkOf = SegmentFileTableIndex(f)
	n.committed = committedOf(f)
	f.Close()
	// Every row is now IN the segments, so the changes that produced them must not
	// also be appended as a delta batch.
	n.changeLog.reset()
	// AND THE CATALOG IS NOW WRITTEN, which is what stops the next commit rewriting
	// the file again. Losing this line made every commit take the rewrite path: the
	// fingerprint never matched, so an ordinary INSERT rewrote the whole file, and
	// one of those rewrites reloaded a table before its rows had been folded in and
	// wrote it EMPTY.
	n.catalogAtLastWrite = n.catalogFingerprint()
	n.seenStat = n.pairStamp()
	n.changeable = true // this build wrote the file, in its own version
	for _, t := range db.tables {
		if !t.isTemp { // a TEMP table's is the temp file (rewriteTempFile)
			t.inFile = true // every main table is the file's now
		}
	}
	src := n.src
	n.rebase(openSegmentsUnlocked, keepIndexes) // the write lock is held: see openSegmentsUnlocked
	if n.src == src {
		// Not rebased -- a virtual table, an alias, a transaction, or the file
		// would not open -- so the session still reads its row stores, and a
		// bulk-loaded table's would read EMPTY: its rows were never in it. They
		// go in now, from the segments still in hand, as rows the file already
		// holds (an "INSERT INTO log SELECT rtreecheck('r1')" read back nothing
		// in the same session; a reopen saw the row).
		for _, t := range bulked {
			if err := t.bulkIntoRowStore(); err != nil {
				return err
			}
		}
	}
	for _, t := range bulked {
		t.bulk = nil
	}
	db.txBulks = db.txBulks[:0]
	return nil
}

// rebase points the session at the file it has just written -- a rewrite or a
// compaction -- and lets every main table read its rows from there again.
//
// Until then a table this session wrote stayed an in-memory store of ALL its
// rows: fromFile skips a mutated table's reload, rightly while the file lags
// the session, and nothing ever re-read it afterwards. So a connection that
// loaded a table held every row of it for its whole life, and a write scan over
// it could never reach the segments (segWriteFilterPeephole's filter had no
// segments to read): "UPDATE t SET k = k + 1 WHERE sec = ?" through the driver
// scanned all 100k rows at 33ms where the same statement on a reopened session
// took 0.5ms. Once the file IS the session's view -- every row the session
// holds has just been written to it -- reading back from it loses nothing.
//
// Skipped inside an engine transaction (a savepoint's snapshot shares these
// stores) -- but not for a DRIVER-held one (DB.heldTransaction): that one is
// committing right now, and its engine BEGIN, if any, was committed first
// (commitHeldSession), so no snapshot is left. Skipping it too left every
// table a driver transaction loaded in memory for the connection's life, with
// no index to seek: "SELECT * FROM t WHERE sec = ?" after a 100,000-row
// BEGIN...COMMIT sorted the whole table per query, 150 ms against C's 17 us.
//
// Also skipped while a table aliases another's storage (the alias shares its
// owner's store object, which unloading both would split), and while there is a virtual
// table: fts3/fts4/fts5 and rtree write their shadow tables through putRow,
// which assumes a loaded store (fts3StoreSegment on an unloaded one was a nil
// dereference in TestVirtualTableRowsSurviveAReopen).
//
// A deliberate simplification: a database with a virtual table keeps the old in-memory behavior;
// keep its shadow tables loaded and re-base the rest if that ever matters.
//
// keepIndexes moves each table's indexes onto its store over the new file, for
// a rewrite that moves bytes and no row.
func (n *Session) rebase(open func(string) (*ReadOnlyPager, error), keepIndexes bool) {
	db := n.DB
	n.srcBehind = true // until the end: the file moved, and src is of the one before
	if db.txActive || len(db.vtabs) > 0 {
		return
	}
	for _, t := range db.tables {
		if t.aliasOf != "" {
			return
		}
	}
	fresh, err := open(n.segPath)
	if err != nil {
		return // the old view is still correct, only bigger
	}
	var kept map[*tableMeta]*rowStore
	if keepIndexes {
		for _, t := range db.tables {
			if s := t.rows; !t.isTemp && t.bulk == nil && s != nil && (len(s.uqIdx) > 0 || len(s.eqIdx) > 0) {
				if kept == nil {
					kept = map[*tableMeta]*rowStore{}
				}
				kept[t] = s
			}
		}
	}
	// Whatever survives the swap must not alias the mapping being closed: the
	// TEMP tables, which are never reloaded (as in rewriteFile).
	old := n.src
	for _, t := range db.tables {
		if t.isTemp && t.rows != nil {
			detachRowsFromMapping(t, old)
		}
	}
	n.src, db.segments = fresh, fresh
	if old != nil {
		old.Close()
	}
	for _, t := range db.tables {
		if !t.isTemp {
			t.loaded, t.rows, t.rowsMutatedThisSession = false, nil, false
		}
	}
	for t, s := range kept {
		if db.ensureTableLoaded(t) == nil && t.rows != nil {
			t.rows.uqIdx, t.rows.eqIdx = s.uqIdx, s.eqIdx
		}
	}
	// The new delta ends where this session's view does, and its next append
	// goes there.
	if st := deltaStateOf(fresh); st != nil && st.version != 0 && st.bytes == n.deltaEnd {
		n.appendAt.release()
		n.appendAt = SegDeltaAppendState{offset: st.bytes, cksum: st.cksum, version: st.version, known: true}
	}
	db.releaseCommittedColumns() // of the file before, if a commit had left src behind
	n.noteCommittedColumnsStale()
	n.srcBehind = false
}

// segmentFileContents is this session's whole database as a segment file's
// contents: one ConvertedTable per non-TEMP table with its rows, plus the catalog
// of everything else the file records.
//
// Two callers, and they are the same operation seen twice: the file REWRITE a
// catalog change or a compaction performs (Session.rewriteFile above), and
// "VACUUM INTO", which writes exactly this to another path instead of over this
// one (execVacuumInto, vacuum_write.go).
func (db *DB) segmentFileContents(w *segFileWriter) ([]ConvertedTable, ConvertedCatalog, error) {
	return db.segmentFileContentsOf(false, w)
}

// segmentFileContentsOf is one database's file contents: main's (temp false) or
// the TEMP database's own (temp_file.go), which is written the same way. Every
// table's segments go to w as they are built; the tables returned carry only
// their metadata, for w.finish.
func (db *DB) segmentFileContentsOf(temp bool, w *segFileWriter) ([]ConvertedTable, ConvertedCatalog, error) {
	// Every table's rows must be in hand, so a table nothing touched this session
	// is loaded now rather than written out empty.
	for _, t := range db.tables {
		if t.isTemp != temp || temp {
			continue // a TEMP table is always loaded
		}
		if err := db.ensureTableLoaded(t); err != nil {
			return nil, ConvertedCatalog{}, fmt.Errorf("engine: DDL: loading %s: %w", t.name, err)
		}
	}

	// THE LARGEST SPILL BECOMES THE FILE (segFileWriter.adoptSpill): the
	// segments of it this rewrite keeps are then already written. Its other
	// segments, should later writes have broken them up, are dead space in the
	// file until its next rewrite -- the space C's freelist would hold.
	var big *spillFile
	for _, t := range db.tables {
		if t.isTemp == temp && t.rows != nil && t.rows.spill.adoptable() && (big == nil || t.rows.spill.at > big.at) {
			big = t.rows.spill
		}
	}
	if big != nil {
		w.adoptSpill(big)
	}

	var tables []ConvertedTable
	// seqs is every entry's schemaSeq, tables then objects -- the order the
	// file lists them in -- from which catalogRanks derives each one's Rank.
	var seqs []uint64
	aliasRoots := 0
	for _, t := range db.tables {
		if t.isTemp != temp {
			continue
		}
		seqs = append(seqs, t.schemaSeq)
		ct := ConvertedTable{Name: t.name, SQL: t.sql, IPK: t.ipkIndex, Rowid: int64(t.schemaSeq), Root: t.rootPage}
		for _, c := range t.cols {
			ct.Cols = append(ct.Cols, c.Name)
		}
		colInfos := make([]columnInfo, len(t.cols))
		copy(colInfos, t.cols)
		if t.aliasOf != "" {
			// An ALIAS reads its owner's rows, which the owner's own entry writes;
			// its entry stays, empty, like C's orphaned b-tree, and the catalog
			// records whose storage it reads (ConvertedCatalog.RootEdits, below).
			//
			// Its root is a FRESH one, not the owner's it is bound to in memory:
			// two entries recording one root made the reopened load take the
			// OWNER for the alias ("SELECT rootpage" answered t1's own slot for
			// both rows), and the alias's empty entry claimed the owner's
			// segments. replayRootEdits rebinds it by name either way.
			ct.Root = db.nextSegmentRoot(temp) + uint32(aliasRoots)
			aliasRoots++
			tables = append(tables, ct)
			continue
		}

		ti := len(tables)
		// A direct-path load (insert_bulk_direct.go): its rows are already
		// segments, and the row store holds none of them.
		if t.bulk != nil {
			segs, berr := t.bulkSegments()
			for _, raw := range segs {
				if berr != nil {
					break
				}
				berr = w.addSegmentOwned(ti, raw)
			}
			if berr != nil {
				return nil, ConvertedCatalog{}, fmt.Errorf("engine: DDL: %w", berr)
			}
			tables = append(tables, ct)
			continue
		}
		// A table whose rows are still exactly its file's segments -- nothing
		// written, deleted or spilled this session, nothing waiting for it in
		// the delta, the same columns -- is copied segment by segment as the
		// bytes it already is: a rebuild would cut and encode the same rows
		// and rebuild the same column indexes. A VACUUM right after a bulk
		// load paid a whole second rebuild for nothing.
		if segs, ok := pristineSegments(t); ok {
			var aerr error
			for _, sg := range segs {
				if aerr = w.addSegment(ti, sg.buf); aerr != nil {
					break
				}
			}
			if aerr != nil {
				return nil, ConvertedCatalog{}, fmt.Errorf("engine: DDL: %w", aerr)
			}
			w.carryOrders(ti, segs)
			tables = append(tables, ct)
			continue
		}
		// ONE SEGMENT IN HAND at a time (segCutter): the rows are read in rowid
		// order and cut as they fill, so a table this session spilled
		// (row_store_spill.go) is read back a segment at a time, not whole.
		// addSegment is done with a segment's bytes when it returns: it copies
		// them or writes them out. While the writer holds its segments in
		// memory it keeps these bytes instead of a copy, and the next segment
		// is built in memory of its own.
		cut := &segCutter{cols: colInfos, what: t.name, reuse: true}
		cut.emit = func(raw []byte) error {
			if w.scratch == nil {
				cut.buf = nil
				return w.addSegmentOwned(ti, raw)
			}
			return w.addSegment(ti, raw)
		}
		run := spillRun{st: t.rows, cut: cut, nCols: len(colInfos), emit: func(sg *spillSeg) error { return w.addSpilled(ti, sg) }}
		var cerr error
		t.rows.eachSortedRaw(func(rid uint64, vals []Value) bool {
			cerr = run.add(rid, vals)
			return cerr == nil
		})
		if cerr == nil {
			cerr = run.end()
		}
		if cerr == nil {
			cerr = cut.flush()
		}
		if cerr != nil {
			return nil, ConvertedCatalog{}, fmt.Errorf("engine: DDL: %w", cerr)
		}
		tables = append(tables, ct)
	}

	return db.segmentCatalogFor(temp, tables, seqs)
}

// segmentCatalogEntries is main's table entries as a rewrite lays them out,
// without their segments, and the catalog after them: what a catalog record
// says (catalogDeltaRecord), read from the session without loading a row.
func (db *DB) segmentCatalogEntries() ([]ConvertedTable, ConvertedCatalog, error) {
	var tables []ConvertedTable
	var seqs []uint64
	aliasRoots := 0
	for _, t := range db.tables {
		if t.isTemp {
			continue
		}
		seqs = append(seqs, t.schemaSeq)
		ct := ConvertedTable{Name: t.name, SQL: t.sql, IPK: t.ipkIndex, Rowid: int64(t.schemaSeq), Root: t.rootPage}
		for _, c := range t.cols {
			ct.Cols = append(ct.Cols, c.Name)
		}
		if t.aliasOf != "" {
			ct.Root = db.nextSegmentRoot(false) + uint32(aliasRoots)
			aliasRoots++
		}
		tables = append(tables, ct)
	}
	return db.segmentCatalogFor(false, tables, seqs)
}

// segmentCatalogFor is the catalog a rewrite writes after tables, the entries
// it laid out in directory order with seqs their schemaSeq (objects' follow):
// every index, view, trigger and virtual table, the header words, and each
// entry's Rank.
func (db *DB) segmentCatalogFor(temp bool, tables []ConvertedTable, seqs []uint64) ([]ConvertedTable, ConvertedCatalog, error) {
	var cat ConvertedCatalog
	// The schema cookie belongs to the FILE, and on this format the catalog is the
	// only place it can live. Every DDL has already bumped the session's own
	// (bumpSchema, schema_write.go), so writing it here is what makes "PRAGMA
	// schema_version" answer anything but 0 for a segment database.
	cat.SchemaVersion = db.schemaCookie
	// ...and the two words the APPLICATION owns, for the same reason: C SQLite
	// keeps them in the file header and this format has no header. Without them
	// "PRAGMA user_version=11" was forgotten at the next open.
	cat.UserVersion, cat.ApplicationID = db.userVersion, db.applicationID
	if temp {
		h := db.tempHdr()
		cat.SchemaVersion, cat.UserVersion, cat.ApplicationID = h.cookie, h.userVersion, h.applicationID
	}
	// "PRAGMA encoding", and only once there is a SCHEMA to be encoded -- which is
	// C's own model: header byte 56 stays 0 on a database with no schema, so a
	// freshly created one has declared no encoding and an ATTACH of it INHERITS the
	// connection's (attach.go's agreement check reads the zero exactly that way).
	if db.hasSchemaObjects() {
		cat.Encoding = uint32(db.encoding())
	}
	cat.PageSize = db.pageSize                      // see ConvertedCatalog.PageSize
	cat.AutoVacuumPlus1 = uint32(db.autoVacuum) + 1 // see ConvertedCatalog.AutoVacuumPlus1
	if db.segWAL {
		cat.JournalWAL = 1 // see ConvertedCatalog.JournalWAL
	}
	if !temp {
		cat.CaptureGuard = db.captureGuard // see ConvertedCatalog.CaptureGuard
	}
	for _, idx := range db.indexes {
		if idx.sql == "" || idx.isTemp != temp {
			continue // an automatic index: the table's own constraint rebuilds it
		}
		seqs = append(seqs, idx.schemaSeq)
		cat.Objects = append(cat.Objects, ConvertedObject{
			Type: "index", Name: idx.name, TblName: idx.table, SQL: idx.sql, Rowid: int64(idx.schemaSeq),
		})
	}
	for _, v := range db.views {
		if v.isTemp != temp {
			continue
		}
		seqs = append(seqs, v.schemaSeq)
		cat.Objects = append(cat.Objects, ConvertedObject{
			Type: "view", Name: v.name, TblName: v.name, SQL: v.sql, Rowid: int64(v.schemaSeq),
		})
	}
	for _, g := range db.triggers {
		if g.isTemp != temp {
			continue
		}
		seqs = append(seqs, g.schemaSeq)
		cat.Objects = append(cat.Objects, ConvertedObject{
			Type: "trigger", Name: g.name, TblName: g.table, SQL: g.sql, Rowid: int64(g.schemaSeq),
		})
	}
	// VIRTUAL TABLES, which are "table" rows with rootpage 0 in SQLite and were
	// simply not written here at all: a segment-backed session could CREATE VIRTUAL TABLE,
	// use it, and lose the definition at the next rewrite -- the shadow tables
	// survived as ordinary tables with rows and nothing was over them. "PRAGMA
	// table_list" then reported no row for the vtab and typed every shadow "table"
	// instead of "shadow", and table_xinfo answered nothing.
	for _, vt := range db.vtabs {
		if vt.isTemp != temp {
			continue
		}
		seqs = append(seqs, vt.schemaSeq)
		cat.Objects = append(cat.Objects, ConvertedObject{
			Type: "table", Name: vt.name, TblName: vt.name, SQL: vt.sql, Rowid: int64(vt.schemaSeq),
		})
	}
	ranks := catalogRanks(seqs)
	for i := range tables {
		tables[i].Rank = ranks[i]
	}
	for i := range cat.Objects {
		cat.Objects[i].Rank = ranks[len(tables)+i]
	}
	// Every live ALIAS, by the rendered number of the table it reads.
	if temp {
		return tables, cat, nil // no alias roots, no direct catalog edits: main's alone
	}
	if rows := db.segmentSchemaRows(); len(rows) > 0 {
		roots := catalogRootpages(rows)
		for i, r := range rows {
			if r.AliasOf != "" && !r.Temp {
				cat.RootEdits = append(cat.RootEdits, ConvertedRootEdit{Name: r.Name, Root: int64(roots[i])})
			}
		}
	}
	if db.writableSchemaEditsActive() {
		return db.applyCatalogEditsForWrite(tables, cat)
	}
	return tables, cat, nil
}

// applyCatalogEditsForWrite writes the session's direct sqlite_schema edits
// (db.wsEdits) into the catalog the rewrite is about to persist.
//
// C writes a "PRAGMA writable_schema=ON" edit straight into the sqlite_schema
// b-tree: it is durable at COMMIT, and the next connection's schema load reads
// it, while the connection that made it keeps its loaded schema until a RESET or
// a reopen. This format keeps the edit as an overlay until a RESET reloads from
// it -- and a commit without one DROPPED it: the UPDATE reported one row changed
// and a reopen found the old text (TestWritableSchemaWritePersists). The live
// session is left exactly as it was, which is C's same-connection behaviour.
//
// Rows keep their stored shape: a table whose text gains a column reads its
// existing rows as SHORT, i.e. the new column's DEFAULT, as C reads a record
// written before the edit.
//
// A deliberate simplification: only edits the catalog can SAY are written -- sql text, a name, an
// index/view/trigger's tbl_name, a deleted row, an inserted storage-less row. The
// rest (a type change, a table's tbl_name apart from its name, a NULL text column,
// an inserted row naming storage) is what C persists as a CORRUPT catalog, whose
// next load fails "malformed database schema"; those stay unwritten, as every edit
// was before this. The upgrade is a raw-rows catalog field the loader runs C's
// sqlite3InitCallback rules over.
func (db *DB) applyCatalogEditsForWrite(tables []ConvertedTable, cat ConvertedCatalog) ([]ConvertedTable, ConvertedCatalog, error) {
	text := func(v *Value) (string, bool) {
		if v == nil || v.Typ != Text {
			return "", false
		}
		return string(v.S), true
	}
	for key, e := range db.wsEdits {
		if key.temp || key.ins != 0 {
			continue // TEMP is never persisted; inserted rows are appended below
		}
		ti, oi := -1, -1
		for i := range tables {
			if tables[i].Name == key.name {
				ti = i
			}
		}
		for i := range cat.Objects {
			if cat.Objects[i].Name == key.name {
				oi = i
			}
		}
		if ti < 0 && oi < 0 {
			continue // an automatic index's row: its table's DDL rebuilds it
		}
		if e.deleted {
			// The row is gone, so the next load has no such object -- C leaves its
			// b-tree orphaned, unreachable, which is the same database to a reader.
			if ti >= 0 {
				tables = append(tables[:ti], tables[ti+1:]...)
			} else {
				cat.Objects = append(cat.Objects[:oi], cat.Objects[oi+1:]...)
			}
			continue
		}
		curType := "table"
		if oi >= 0 {
			curType = cat.Objects[oi].Type
		}
		if e.set[0] != nil {
			if t, ok := text(e.set[0]); !ok || t != curType {
				continue // unrepresentable: see the simplification note above
			}
		}
		name, sqlText := key.name, ""
		if e.set[1] != nil {
			n, ok := text(e.set[1])
			if !ok {
				continue
			}
			name = n
		}
		tbl, haveTbl := "", false
		if e.set[2] != nil {
			tn, ok := text(e.set[2])
			if !ok || (ti >= 0 && tn != name) {
				continue
			}
			tbl, haveTbl = tn, true
		}
		haveSQL := e.set[4] != nil
		if haveSQL {
			q, ok := text(e.set[4])
			if !ok {
				continue
			}
			sqlText = q
		}
		// set[3], rootpage: an assignment of anything but the row's own number is
		// recorded as the number itself (ConvertedCatalog.RootEdits), which the
		// next load resolves as a RESET would -- C's catalog holds the number and
		// its next load reads whatever it names.
		if e.set[3] != nil && db.segmentRootpageEditPlan(key, e.set[3]) != rootEditNoop {
			root := int64(-1)
			if e.set[3].Typ == Int {
				root = e.set[3].I
			}
			cat.RootEdits = append(cat.RootEdits, ConvertedRootEdit{Name: name, Root: root})
		}
		if ti >= 0 {
			tables[ti].Name = name
			if haveSQL {
				tables[ti].SQL = sqlText
			}
		} else {
			cat.Objects[oi].Name = name
			if haveTbl {
				cat.Objects[oi].TblName = tbl
			}
			if haveSQL {
				cat.Objects[oi].SQL = sqlText
			}
		}
	}
	for _, r := range db.writableSchemaInsertedRows() {
		if len(r.vals) < 5 || r.vals[3].Typ != Int || r.vals[3].I != 0 {
			continue // names storage, or is not a row the catalog can say
		}
		typ, ok1 := text(&r.vals[0])
		name, ok2 := text(&r.vals[1])
		tbl, ok3 := text(&r.vals[2])
		q, ok4 := text(&r.vals[4])
		if !ok1 || !ok2 || !ok3 || !ok4 {
			continue
		}
		cat.Objects = append(cat.Objects, ConvertedObject{Type: typ, Name: name, TblName: tbl, SQL: q})
	}
	return tables, cat, nil
}

// refreshPairIdentity re-reads the segment file's own identity and the state its
// delta brings the pair to, WITHOUT touching this session's rows.
//
// Separate from RefreshIfStale because the two answer different questions: that
// one asks "should I throw my loaded rows away", and must refuse while this
// session has uncommitted work. This one only corrects the bookkeeping a delta
// header is written from, which is safe at any time and REQUIRED before an append
// once more than one writer exists.
func (n *Session) refreshPairIdentity() error {
	baseCtr, basePages, berr := SegmentFileBase(n.segPath)
	if berr != nil {
		return berr
	}
	var endCtr, endPages uint32
	if serr := withPubLimit(n.segPath, func(lim deltaLimit) error {
		var err error
		endCtr, endPages, err = segmentFileStateUnlocked(n.segPath, lim)
		return err
	}); serr != nil {
		return serr
	}
	if baseCtr != n.baseCtr || basePages != n.basePages {
		// A different generation of the file: nothing this session carried about
		// where to append is still true.
		n.appendAt.release()
	}
	n.baseCtr, n.basePages = baseCtr, basePages
	n.endCtr, n.endPages = endCtr, endPages
	f, ferr := OpenSegmentFile(n.segPath)
	if ferr != nil {
		return ferr
	}
	n.tableIndex, n.ipkOf = SegmentFileTableIndex(f)
	f.Close()
	return nil
}

// ownValues returns vals with every byte slice copied, so nothing in it points
// into a segment file's mapping any more.
func ownValues(vals []Value) []Value {
	out := make([]Value, len(vals))
	copy(out, vals)
	for i := range out {
		if out[i].S != nil {
			out[i].S = append([]byte(nil), out[i].S...)
		}
	}
	return out
}

func holdsBytes(vals []Value) bool {
	for i := range vals {
		if vals[i].S != nil {
			return true
		}
	}
	return false
}

// detachRowsFromMapping copies every byte slice a table's rows hold, so they no
// longer point into closing's mapping, which is about to be closed.
//
// One table at a time and only where it is needed: a row that came from a
// segment aliases the mapping (segment.Value hands back a sub-slice, which is
// what makes a scan allocation-free), and anything that outlives the mapping has
// to own its bytes.

func detachRowsFromMapping(t *tableMeta, closing *ReadOnlyPager) {
	type owned struct {
		rowid uint64
		vals  []Value
	}
	// A store reading ANOTHER file (a TEMP table's, temp_file.go) keeps its
	// committed rows there: only the rows written since, in its overlay, can
	// alias the mapping being closed. Loading it whole cost a temp table of 1M
	// rows two seconds at every rewrite of main, and left it an in-memory store.
	if t.rows.seg != nil && t.rows.seg.rp != closing {
		var todo []owned
		for rowid, vals := range t.rows.m {
			if !isSpilled(vals) && holdsBytes(vals) {
				todo = append(todo, owned{rowid, ownValues(vals)})
			}
		}
		for _, o := range todo {
			t.rows.rewrite(o.rowid, o.vals)
		}
		return
	}
	// A store READING the mapping (row_store_seg.go) cannot be detached by
	// rewriting its rows -- they would land in its overlay with the base still
	// on the mapping about to be closed. It becomes an owned in-memory store,
	// which is what every table was before that store existed.
	// A deliberate simplification: a full load, paid only by a table whose catalog entry a rewrite
	// changes; rebasing it onto the new file would avoid it.
	if t.rows.seg != nil {
		m := map[uint64][]Value{}
		for rowid, vals := range t.rows.all() {
			m[rowid] = ownValues(vals)
		}
		t.rows = newRowStore(m, nil)
		return
	}
	var todo []owned
	for rowid, vals := range t.rows.all() {
		todo = append(todo, owned{rowid, ownValues(vals)})
	}
	for _, o := range todo {
		t.rows.rewrite(o.rowid, o.vals)
	}
}

// newTableStore gives a table created this session its key and an empty row
// store.
func (db *DB) newTableStore(tbl *tableMeta) error {
	// A SEGMENT table has no b-tree root to allocate: its identity is its place
	// in the segment file's directory, assigned when the file is written
	// (segment_ddl.go's rewriteFile). A synthetic number is handed out here so
	// the rest of the session -- cursors, the schema it reports, the row store
	// it reads through -- has the stable key it expects.
	tbl.rootPage = db.nextSegmentRoot(tbl.isTemp)
	tbl.rows = newRowStore(map[uint64][]Value{}, nil)
	tbl.loaded = true
	return nil
}

// nextSegmentRoot hands out the next synthetic root in the database a new table
// belongs to: above every root its own database's tables hold, and in the TEMP database's own range for a temp table
// (segTempRootBase), so the two can never collide.
func (db *DB) nextSegmentRoot(isTemp bool) uint32 {
	next := uint32(segRootBase)
	if isTemp {
		next = segTempRootBase
	}
	for _, t := range db.tables {
		if t.isTemp == isTemp && t.rootPage >= next {
			next = t.rootPage + 1
		}
	}
	// ...and above every root main's open file keys, which includes an alias's
	// own empty entry (segmentFileContentsOf) that no table holds in memory.
	if !isTemp && db.segments != nil && db.segments.segs != nil {
		for r := range db.segments.segs.byRoot {
			if r >= next {
				next = r + 1
			}
		}
	}
	return next
}

// checkNewIndex validates a new index against its table's rows, as
// sqlite3RefillIndex (build.c:3450) does while it fills one: a UNIQUE index
// whose rows already collide, or an expression that errors on a row, fails the
// CREATE INDEX.
func (db *DB) checkNewIndex(idx *indexMeta, tbl *tableMeta) error {
	// A SEGMENT file carries an index's SQL and not its data (segment_open.go),
	// so there is no b-tree to fill. The UNIQUE check still has to run -- it is
	// the CONSTRAINT, not the index, and skipping it would accept duplicate
	// rows a later import would reject.
	if idx.unique && !idx.isTablePK {
		if err := validateUniqueIndex(tbl, idx, db.encoding()); err != nil {
			return err
		}
	} else if idx.exprOrPartial {
		// ...and so do its expressions, which sqlite3RefillIndex computes
		// for every row (see checkIndexExprsForRow).
		whereProg, keyProgs := compileIndexExprs(tbl, idx)
		for rowid, vals := range tbl.rows.all() {
			if err := indexExprsEvalErr(tbl, idx, whereProg, keyProgs, rowid, vals); err != nil {
				return err
			}
		}
	}
	return nil
}

// pristineSegments returns t's file segments when its row store has not moved
// off them: no row written or deleted this session, none spilled, no delta
// record for the table, and every segment as wide as the table.
func pristineSegments(t *tableMeta) ([]*segment, bool) {
	st := t.rows
	if st == nil || st.seg == nil || len(st.m) != 0 || len(st.gone) != 0 || st.baseGone || st.spill != nil {
		return nil, false
	}
	rp := st.seg.rp
	if rp == nil || rp.segs == nil {
		return nil, false
	}
	segs, ok := rp.segs.byRoot[st.seg.root]
	if !ok {
		return nil, false
	}
	if rows, dead, clean := rp.segs.overlayFor(st.seg.root); !clean || len(rows) != 0 || len(dead) != 0 {
		return nil, false
	}
	for _, sg := range segs {
		if len(sg.cols) != len(t.cols) {
			return nil, false
		}
	}
	return segs, true
}

// spillRun feeds a table's rows, in rowid order and as its store holds them,
// to a segCutter -- except where a run of them is exactly a segment the store
// spilled (row_store_spill.go): every row of it, in its order, with no other
// row between and the table's column count. Those rows are that segment's
// bytes already, the bytes building them again would produce, so the segment
// goes out as it is and the rows are never read back. A run that breaks
// partway goes to the cutter row by row, as it would have without the spill.
// spillSegsCopied counts spilled segments a commit copied as they were, so a
// test can tell the copy ran.
var spillSegsCopied int64

type spillRun struct {
	st    *rowStore
	cut   *segCutter
	nCols int
	emit  func(sg *spillSeg) error

	sg      *spillSeg // the segment the pending rows are a prefix of, or nil
	rowids  []uint64
	pending [][]Value // the run's sentinels, resolved only if it breaks
}

func (r *spillRun) add(rid uint64, vals []Value) error {
	sg, i := r.st.spilledSegRow(vals)
	if r.sg != nil && (sg != r.sg || i != len(r.rowids)) {
		if err := r.end(); err != nil {
			return err
		}
	}
	if sg != nil && r.sg == nil && i == 0 && len(sg.seg.cols) == r.nCols {
		r.sg = sg
	}
	if r.sg == nil {
		return r.cut.add(rid, r.st.resolve(vals))
	}
	r.rowids = append(r.rowids, rid)
	r.pending = append(r.pending, vals)
	if len(r.rowids) < r.sg.seg.nRows {
		return nil
	}
	// The whole segment: what is cut so far goes out first, then it.
	if err := r.cut.flush(); err != nil {
		return err
	}
	done := r.sg
	r.sg, r.rowids, r.pending = nil, r.rowids[:0], r.pending[:0]
	spillSegsCopied++
	return r.emit(done)
}

// end sends a broken run's rows to the cutter.
func (r *spillRun) end() error {
	for k, rid := range r.rowids {
		if err := r.cut.add(rid, r.st.resolve(r.pending[k])); err != nil {
			return err
		}
	}
	r.sg, r.rowids, r.pending = nil, r.rowids[:0], r.pending[:0]
	return nil
}
