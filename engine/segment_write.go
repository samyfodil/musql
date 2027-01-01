package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/samyfodil/musql/internal/fsio"
	"github.com/samyfodil/musql/internal/fsstamp"
)

// Writing this format: a commit is an append. The rows a transaction changed
// are already recorded (RowChange, rowhook.go), so committing translates them,
// appends one batch to the delta and fsyncs: no image, journal or page diff.
//
// The write path (VDBE, triggers, FKs, constraints, upserts) works against
// rowStore (row_store.go), a map or segments with the session's changes on top
// (row_store_seg.go); this file owns where rows come from and what a commit
// does. A catalog change rewrites the whole file (Session.rewriteFile,
// segment_ddl.go).
//
// A segment file carries an index's SQL, not its data (segment_open.go): UNIQUE
// is enforced against the session's rows (row_store_uniqindex.go), and an index
// seek uses a posting map over the rows (row_store_eqindex.go) or a scan.

// Session is a write session on a segment file.
//
// It is a distinct type rather than DB itself because DB is the engine state and
// this is the file: Commit appends a delta batch and never touches the segments,
// and a catalog change rewrites the file.
type Session struct {
	// *DB is the engine state this session commits: its statements, pragmas,
	// attached readers and connection state. Embedded, so the session IS the
	// connection handle; Session's own Exec, Commit and Close shadow DB's.
	*DB
	src     *ReadOnlyPager // the segment read side: schema, segments, delta
	segPath string
	// deltaPath is segDeltaPath(deltaFor), kept so the per-statement staleness
	// check (pairStamp) does not build the string every time.
	deltaPath, deltaFor string

	baseCtr, basePages uint32 // the segment file's identity, for pairing
	endCtr, endPages   uint32 // the state the pair is at, which each commit moves

	// loadedCtr/loadedPages are the file state this session's rows reflect, unlike
	// endCtr, which is where the file is (refreshPairIdentity re-reads it before
	// every append, so another writer's append raises it). Comparing the file
	// against endCtr made a session permanently stale, missing every later commit
	// (seen as replicated nodes that never converged). These move only with the
	// rows: open, rebuild, file rewrite, or an append by a session that was
	// current.
	loadedCtr, loadedPages uint32

	tableIndex map[string]int
	ipkOf      map[string]int

	// pagesRewritten is MarkPagesRewritten's, until the transaction ends.
	pagesRewritten bool

	// schemaMoved is a rebuild finding the schema cookie another connection
	// moved (TakeSchemaMoved).
	schemaMoved bool

	// lockFile is the descriptor this session's HELD locks live on, on the
	// SESSION rather than its *DB because a refresh replaces the *DB and the
	// locks belong to the connection. ONE descriptor for both holders below:
	// OFD locks conflict across descriptors even within a process, so a second
	// one would block against the first.
	//
	// modeHeld is "PRAGMA locking_mode=exclusive" (HoldLockingMode), and
	// lockExclusive its strength: SHARED after a read, EXCLUSIVE after a write
	// or in WAL mode. txnLock is a BEGIN IMMEDIATE/EXCLUSIVE's write transaction
	// (BeginWriteTxn), txnExclusive an EXCLUSIVE one's hold on the state byte.
	// txnRead is a transaction that has read main (BeginReadTxn), and txnShared
	// its SHARED lock, which a rollback-journal file alone takes. applyLocks
	// turns them into the lock file's bytes; exclMarked says it stored the
	// change word's EXCLUSIVE mark (markExclusive). mainAccess, when set, says
	// whether the statement about to run reads main, which another
	// connection's EXCLUSIVE then keeps it from (SetMainAccess).
	lockFile                *os.File
	modeHeld, lockExclusive bool
	txnLock, txnExclusive   bool
	txnRead, txnShared      bool
	exclMarked              bool
	mainAccess              func() bool
	// stmtReads counts the autocommit statements whose rows are open on a
	// rollback-journal file, each holding SHARED (BeginStmtRead).
	stmtReads int
	// idleLock is lockFile with its locks given back, kept open for the next
	// lock (takeIdleLock).
	idleLock *os.File

	// appendAt is where this session's last batch ended, carried so a commit does
	// not re-read the whole delta to find its own tail. See SegDeltaAppendState.
	appendAt SegDeltaAppendState
	// dirKept is a descriptor of the delta whose directory entry the session
	// made durable, set by Close for an ATTACHed database's owner to carry to
	// its next write session (attachedDB.dirKeep).
	dirKept       *os.File
	keepDirSynced bool

	// commitLock is the lock file held open for this session's autocommit
	// commits (withCommitLock), and commitLockFI what it was when opened. Its
	// own descriptor, never shared: OFD locks belong to the open description, so
	// two sessions sharing one would not exclude each other.
	commitLock   *os.File
	commitLockFI os.FileInfo

	// segStat and deltaStat stamp the segment file and its delta (pairStamp).
	segStat, deltaStat heldStamp
	// change is the lock file's change word, mapped, and changeSeen the even
	// value it held at the last full check that found the session current
	// (RefreshIfStale, segment_change.go). nil where it cannot be trusted.
	change       *changeWord
	changeSeen   uint64
	changeSeenOK bool
	// changeable is "the file is a version the word may be trusted on", kept
	// so a session that opened before any word was written can map it later
	// (mapChangeWordLate).
	changeable bool

	recBuf []SegDeltaRecord // the delta records of a commit, reused (segDeltaRecordsInto)

	// catalogAtLastWrite is the catalog fingerprint as of the last time the FILE
	// was written. Commit compares against it rather than trusting Exec to have
	// noticed, because a caller may drive DB() directly -- a database/sql driver
	// does, since its whole execution path is written against *DB -- and then no
	// Exec of ours ever sees the statement. Detecting at the commit makes it
	// impossible to miss: whoever ran the DDL, the catalog either moved or it did
	// not.
	catalogAtLastWrite catalogPrint
	fpScratch          catalogPrint // catalogMoved's buffers
	// committed is the table directory and catalog the file holds as this
	// session last read or wrote it, which a catalog record is checked against
	// (catalogDeltaRecord). Not the read source's: a rewrite does not always
	// move the session onto the file it wrote (rebase).
	committed segCommitted

	// seenStat is the (size, mtime) of the segment file and its delta as of the
	// last time this session looked. The freshness check compares THESE first,
	// because the authoritative check -- reading the pair's committed state --
	// replays the delta, and doing that per statement is O(delta) per statement
	// and quadratic over a run of them. That cost is not hypothetical: it made a
	// two-node CRDT convergence test time out.
	seenStat [2]fileStamp
	// deltaEnd is where this session's view of the delta ends: the byte the next
	// batch would start at. pairStamp probes the delta there, because a batch
	// written into a written-ahead tail moves neither the size nor, within the
	// filesystem's timestamp granularity, the mtime (segment_delta_tail.go).
	// 0 when unknown, which makes every stamp distrusted.
	deltaEnd int64

	// pubFile is "the file this session reads is at segPubVersion or later":
	// its commits publish (segment_publish.go), and viewPub is the publication
	// its rows are at. live is the lock file holding the session's share of the
	// publication's lifetime (joinLive), and commitF the one holding the writer
	// byte while a commit runs; commitPinned says it holds the state byte
	// exclusive too.
	pubFile      bool
	viewPub      pubRecord
	live         *os.File
	commitF      *os.File
	commitPinned bool
	// pubShared says lockFile holds the publication byte shared, for
	// locking_mode=exclusive (applyLocks), so it is not taken again: taking it
	// waits for a commit in flight, which may be waiting for this hold.
	pubShared bool

	// legacyConcat is "the file this session opened holds generated columns
	// recomputed as it opened" (SegmentFile.legacyConcat): the first commit
	// compacts it, so the file holds the recomputed values and is of a version
	// that is never recomputed again.
	legacyConcat bool

	// NoSyncOnCommit drops the fsync from every commit, which is the durability
	// contract C SQLite's WAL runs at by DEFAULT (synchronous=NORMAL): the batch
	// is still atomic, it is just not yet on the platter. Off by default -- a
	// segment commit is FULL by default, which is stricter than C's default and the
	// reason a like-for-like comparison has to say which it measured.
	NoSyncOnCommit bool

	// poisoned marks a session whose in-memory state can no longer be trusted:
	// its COMMIT failed with the rows already applied. The next freshness check
	// rebuilds it from the file (RefreshIfStale), which is the point where the
	// lock the commit could not get is free again.
	//
	// A flag rather than an immediate rebuild because the rebuild READS the file,
	// which takes the very lock whose unavailability poisoned the session -- so
	// rebuilding here would fail busy and leave the bad state exactly where it
	// was. And a flag rather than discarding the session, because the TEMP
	// database is the CONNECTION's and a discard would take it along
	// (adoptTempFrom).
	poisoned bool

	closed bool
}

// Poison marks this session's in-memory state untrustworthy, so the next
// statement rebuilds it from the file.
//
// Its caller is a COMMIT that failed after the statement had already applied its
// rows: the caller is told the statement failed, so those rows must not be
// committed by the NEXT statement -- this project's "halted statement still
// publishes" class. See the driver's commitHeldSession, which found it as a lost
// row under N4. Until the rebuild, Commit refuses and Close drops them.
func (n *Session) Poison() { n.poisoned = true }

// OpenWrite opens a segment file for writing.
//
// Rows load LAZILY, per table, the first time a statement touches one -- so a
// point UPDATE against one table of many pays for that table alone, exactly as
// the SQLite-format path does.
func OpenWrite(segPath string) (*Session, error) {
	return OpenWriteWait(segPath, BusyTimeout)
}

// OpenWriteWait is OpenWrite waiting at most wait for another connection's lock
// on the file -- the opening connection's busy_timeout.
func OpenWriteWait(segPath string, wait time.Duration) (*Session, error) {
	n, _, err := openWrite(segPath, wait, nil, nil)
	return n, err
}

// openWrite is OpenWriteWait catching prev's delta up to the file where it can
// (Session.caughtUp); caught reports that it did. If the open then fails,
// prev's state is no longer its view, so prev is poisoned.
func openWrite(segPath string, wait time.Duration, prev *Session, before func([]deltaBatch)) (*Session, bool, error) {
	// ONE READ, UNDER ONE SHARED LOCK. The rows, the file's base identity and the
	// STATE those rows are at must all come from the same look at the pair, and
	// getting that wrong was a lost-row bug, not a tidiness point: this opened the
	// pair (rows as of state S1), then called SegmentFileState separately (state S2
	// -- possibly many commits later), and took S2 as "the state my rows are at".
	// A session that had loaded an EMPTY table therefore believed it was current,
	// so the stale-image check passed, and it allocated rowids from 1 -- over rows
	// another connection had already committed at those rowids. Two writers'
	// rows collapsed onto one rowid and one row was gone
	// (TestSegmentConcurrentWritersLoseNothing).
	var src *ReadOnlyPager
	var baseCtr, basePages, endCtr, endPages uint32
	var tableIndex map[string]int
	var ipkOf map[string]int
	var committed segCommitted
	var rootEdits []ConvertedRootEdit
	var stamp [2]fileStamp
	var deltaEnd int64
	var appendAt SegDeltaAppendState
	var change *changeWord
	changeable, caught := false, false
	var pubFile, legacyConcat bool
	var viewPub pubRecord
	// The session's share of the publication's lifetime: a rebuilt one keeps
	// its own, a new one joins (joinLive), recovering the files if it is the
	// only connection.
	var live *os.File
	if prev != nil {
		live = prev.live
	}
	ownLive := live == nil
	if ownLive {
		lf, err := openSegmentLockFile(segPath)
		if err != nil {
			return nil, false, err
		}
		if err := joinLive(segPath, lf, wait); err != nil {
			lf.Close()
			return nil, false, err
		}
		live = lf
	}
	fail := func(err error) (*Session, bool, error) {
		if caught {
			prev.poisoned = true
		}
		if ownLive {
			live.Close()
		}
		return nil, false, err
	}
	var recover func() error
	if prev != nil {
		recover = prev.ownRecovery(wait)
	}
	if lerr := withSegmentReadLockOn(segPath, live, recover, wait, func(lim deltaLimit) error {
		// The pair's stamp, taken under the same lock as the read and before it,
		// so it describes no newer a file than the rows: the first statement's
		// freshness check (RefreshIfStale) then answers from it, where a zero
		// stamp sent every new connection to map and replay the pair a second
		// time -- most of a cold first read, and with twelve connections opening
		// at once, a queue on the process's mmap lock.
		stamp = [2]fileStamp{stampOf(segPath), stampOf(segDeltaPath(segPath))}
		var f *SegmentFile
		var st *segDeltaState
		if prev != nil {
			f, st, caught = prev.caughtUp(segPath, before, lim)
		}
		if !caught {
			var rerr error
			if f, st, rerr = readSegmentPairUnlocked(segPath, lim); rerr != nil {
				return rerr
			}
		}
		if pubFile = f.version >= segPubVersion; pubFile {
			viewPub = lim.rec
		}
		legacyConcat = len(f.legacyConcat) > 0
		// The change word, mapped under the same lock: trusted only on a file
		// this format wrote, since an older build may write an older file
		// without keeping it (segment_change.go).
		if changeable = f.version >= changeWordVersion; changeable {
			change = mapChangeWord(segPath)
		}
		tableIndex, ipkOf = SegmentFileTableIndex(f)
		committed = committedOf(f)
		rootEdits = append([]ConvertedRootEdit(nil), f.Catalog().RootEdits...)
		baseCtr, basePages = f.srcChangeCounter, f.srcPageCount
		endCtr, endPages = st.endCtr, st.endPages // the replay's own result, not a second read
		deltaEnd = st.bytes
		stamp[1].at = deltaEnd
		// The next append starts where the replay ended; carried, the commit
		// checks it rather than replaying the delta (appendSegmentDeltaAt).
		if st.version != 0 {
			appendAt = SegDeltaAppendState{offset: st.bytes, cksum: st.cksum, version: st.version, known: true}
		}
		p, perr := buildSegmentPager(segPath, f, st) // takes ownership of f
		if perr != nil {
			return perr
		}
		src = p
		return nil
	}); lerr != nil {
		return fail(lerr)
	}

	schema, scerr := src.Schema()
	if scerr != nil {
		src.Close()
		change.close()
		return fail(scerr)
	}
	db := &DB{
		path:              segPath,
		textEncoding:      UTF8,
		pageSize:          4096,
		usable:            4096,
		walAutoCheckpoint: walDefaultAutoCheckpoint,
		segments:          src,
	}
	db.schemaCookie = src.meta.schemaCookie // see ConvertedCatalog.SchemaVersion
	db.userVersion, db.applicationID = src.meta.userVersion, src.meta.applicationID
	db.segWAL = src.meta.wal         // see ConvertedCatalog.JournalWAL
	db.textEncoding = src.encoding() // see ConvertedCatalog.Encoding
	if ps := src.meta.pageSize; ps != 0 {
		db.pageSize, db.usable = ps, ps
	}
	db.autoVacuum = src.segAutoVacuum
	db.captureGuard = src.meta.captureGuard // see ConvertedCatalog.CaptureGuard
	if lerr := db.loadSchemaObjects(src, schema, "OpenWrite", false); lerr != nil {
		src.Close()
		change.close()
		return fail(lerr)
	}
	// The open already rendered this catalog as the file's sqlite_master; the
	// session's first statement renders the same rows.
	if segs := src.segs.byRoot[schemaRootPage]; len(segs) == 1 && !schemaSegSeedOffForTest {
		db.schemaSeg, db.schemaSegKey = segs[0], schemaRowsFingerprint(src.schemaRows)
	}
	// Opening the schema loads its statistics (sqlite3InitOne ->
	// sqlite3AnalysisLoad): what sqlite_stat1 holds NOW is what plans use until
	// the next load, whatever is written into it meanwhile.
	db.loadAnalysisFresh()
	db.enableDeltaRowCapture()
	n := &Session{
		DB: db, src: src, segPath: segPath,
		baseCtr: baseCtr, basePages: basePages,
		endCtr: endCtr, endPages: endPages,
		loadedCtr: endCtr, loadedPages: endPages, // the state just read
		seenStat:   stamp,
		deltaEnd:   deltaEnd,
		appendAt:   appendAt,
		change:     change,
		changeable: changeable,
		pubFile:    pubFile,
		viewPub:    viewPub,
		live:       live,

		legacyConcat: legacyConcat,

		tableIndex: tableIndex, ipkOf: ipkOf,
		committed: committed,
	}
	if len(rootEdits) > 0 {
		if rerr := db.replayRootEdits(rootEdits); rerr != nil {
			src.Close()
			change.close()
			return fail(rerr)
		}
	}
	n.catalogAtLastWrite = n.catalogFingerprint()
	return n, caught, nil
}

// PragmaHasNoMeaningHere refuses a pragma naming a SQLite-format mechanism this
// engine does not have (pages, rollback journal, write-ahead log). Declining
// rather than accepting as a no-op is invariant 2: an ignored pragma
// desynchronizes the next statement. Each entry says what the pragma meant, so
// anything later given a meaning on this format is removed deliberately.
func PragmaHasNoMeaningHere(name string) error {
	why, bad := pragmasWithNoMeaningHere[strings.ToLower(name)]
	if !bad {
		return nil
	}
	return fmt.Errorf("%w: PRAGMA %s has no meaning on this format (%s); it names a "+
		"SQLite-format mechanism this engine no longer uses", errVDBEUnsupported, name, why)
}

var pragmasWithNoMeaningHere = map[string]string{
	// page_count and freelist_count ANSWER (segment_read.go's segFilePages); this
	// one cannot, because its whole observable is a write FAILING. Our pages are not
	// C's pages, so the INSERT that fills C's ceiling leaves ours far from it:
	// accepting without enforcing is the accept-and-silently-ignore trap, and
	// enforcing against our own count makes every "fill until full" sequence
	// disagree with C.
	"max_page_count": "a page ceiling is observable only by making a write FAIL, and our pages are not C SQLite's pages -- the same INSERT that fills C's ceiling leaves ours far from it",
}

// Exec runs one statement.
//
// A statement that changes the SCHEMA is noted rather than refused: the catalog
// lives in the segment file's DIRECTORY, not in the delta, so the next Commit
// rewrites the file instead of appending a batch. See segment_ddl.go for why DDL
// is allowed to be the expensive path.
func (n *Session) Exec(sql string) error {
	if n.closed {
		return fmt.Errorf("engine: write session is closed")
	}
	if perr := pragmaDeclineFor(sql); perr != nil {
		return perr
	}
	return n.DB.Exec(sql)
}

// pragmaDeclineFor is PragmaHasNoMeaningHere applied to a statement, for the
// session entry points a caller reaches directly. Parsing only when the text
// could be a pragma at all keeps it off the hot path.
func pragmaDeclineFor(sql string) error {
	if len(sql) < 6 || !strings.EqualFold(strings.TrimLeft(sql, " \t\r\n")[:min(6, len(strings.TrimLeft(sql, " \t\r\n")))], "PRAGMA") {
		return nil
	}
	p, perr := ParsePragma(sql)
	if perr != nil || p == nil {
		return nil
	}
	return PragmaHasNoMeaningHere(p.Name)
}

// catalogPrint is a catalog fingerprint: the header words, as text, and every
// schema object's kind, name and text, each its own string. The strings are
// the catalog's own, shared rather than copied, so a print costs a slice
// header a part, not the schema's text.
type catalogPrint struct {
	head  []byte
	parts []string
}

func (a catalogPrint) equal(b catalogPrint) bool {
	return bytes.Equal(a.head, b.head) && slices.Equal(a.parts, b.parts)
}

// catalogFingerprint is every schema object's name and text, so a statement that
// moved the catalog can be caught rather than half-applied.
func (n *Session) catalogFingerprint() catalogPrint {
	return n.appendCatalogFingerprint(catalogPrint{})
}

// catalogMoved reports whether the catalog differs from catalogAtLastWrite. It
// builds the fingerprint into buffers the session keeps, so the check every
// commit makes allocates nothing once they have grown, and compares every
// part, which stays exact.
func (n *Session) catalogMoved() bool {
	n.fpScratch = n.appendCatalogFingerprint(catalogPrint{head: n.fpScratch.head[:0], parts: n.fpScratch.parts[:0]})
	return !n.fpScratch.equal(n.catalogAtLastWrite)
}

// catalogDeltaRecord is the catalog record (segDeltaCatalog) a commit appends
// for a catalog change that leaves the table directory as the file has it --
// the same tables in the same order, each with its SQL, columns, INTEGER
// PRIMARY KEY and root, and the same indexes and virtual tables, encoding,
// page size, auto_vacuum, journal mode, capture guard and root edits -- so
// that only views, triggers and the header words moved. false sends the
// commit to the rewrite, which can write any catalog.
func (n *Session) catalogDeltaRecord() ([]byte, segCommitted, bool) {
	db := n.DB
	if n.committed.tables == nil || db.writableSchemaEditsActive() {
		return nil, segCommitted{}, false
	}
	tables, cat, err := db.segmentCatalogEntries()
	if err != nil || len(tables) != len(n.committed.tables) {
		return nil, segCommitted{}, false
	}
	for i, t := range tables {
		ft := n.committed.tables[i]
		if t.Name != ft.Name || t.SQL != ft.SQL || t.IPK != ft.IPK || t.Root != ft.Root || !slices.Equal(t.Cols, ft.Cols) {
			return nil, segCommitted{}, false
		}
	}
	fc := n.committed.cat
	if cat.Encoding != fc.Encoding || cat.PageSize != fc.PageSize || cat.AutoVacuumPlus1 != fc.AutoVacuumPlus1 ||
		cat.JournalWAL != fc.JournalWAL || cat.CaptureGuard != fc.CaptureGuard ||
		len(cat.RootEdits) != 0 || len(fc.RootEdits) != 0 {
		return nil, segCommitted{}, false
	}
	// Indexes and virtual tables: the same ones, in the same order.
	fixed := func(objs []ConvertedObject) []ConvertedObject {
		var out []ConvertedObject
		for _, o := range objs {
			if o.Type != "view" && o.Type != "trigger" {
				out = append(out, ConvertedObject{Type: o.Type, Name: o.Name, TblName: o.TblName, SQL: o.SQL})
			}
		}
		return out
	}
	if !slices.Equal(fixed(cat.Objects), fixed(fc.Objects)) {
		return nil, segCommitted{}, false
	}
	return encodeDeltaCatalog(tables, cat), segCommitted{tables: committedTables(tables), cat: cat}, true
}

// segCommitted is the table directory and catalog a file holds (see
// Session.committed): each table's name, SQL, columns, INTEGER PRIMARY KEY and
// routing root, and the catalog after them. tables is nil when unknown.
type segCommitted struct {
	tables []ConvertedTable
	cat    ConvertedCatalog
}

// committedOf is what f holds, the catalog record its delta carries applied.
func committedOf(f *SegmentFile) segCommitted {
	tables := make([]ConvertedTable, len(f.tables))
	for i, t := range f.tables {
		tables[i] = ConvertedTable{Name: t.Name, SQL: t.SQL, Cols: t.Cols, IPK: t.IPK, Root: f.RootOf(i)}
	}
	return segCommitted{tables: tables, cat: f.Catalog()}
}

// committedTables is tables as segCommitted keeps them: without their segments
// or catalog order, which a catalog record does not compare.
func committedTables(tables []ConvertedTable) []ConvertedTable {
	out := make([]ConvertedTable, len(tables))
	for i, t := range tables {
		out[i] = ConvertedTable{Name: t.Name, SQL: t.SQL, Cols: t.Cols, IPK: t.IPK, Root: t.Root}
	}
	return out
}

// appendCatalogFingerprint appends the fingerprint to p.
func (n *Session) appendCatalogFingerprint(p catalogPrint) catalogPrint {
	// The application-owned header words (user_version etc.) live in the
	// catalog on this format (ConvertedCatalog.UserVersion), so changing one
	// changes the catalog and the commit must rewrite the file; a delta
	// batch carries no catalog. The schema cookie is one of them: "PRAGMA
	// schema_version=777" alone was forgotten at reopen.
	b := p.head
	b = append(b, 'C')
	b = strconv.AppendUint(b, uint64(n.schemaCookie), 10)
	b = append(b, 'U')
	b = strconv.AppendUint(b, uint64(n.userVersion), 10)
	b = append(b, 'A')
	b = strconv.AppendUint(b, uint64(n.applicationID), 10)
	b = append(b, 'E')
	b = strconv.AppendUint(b, uint64(n.encoding()), 10)
	b = append(b, 'P')
	b = strconv.AppendUint(b, uint64(n.pageSize), 10)
	b = append(b, 'V')
	b = strconv.AppendUint(b, uint64(n.autoVacuum), 10)
	b = append(b, 'W')
	b = strconv.AppendBool(b, n.segWAL)
	b = append(b, 'G')
	b = append(b, n.captureGuard...)
	p.head = b
	// MAIN's objects only: the TEMP database is its own file (temp_file.go), so
	// a temp object moving is no reason to rewrite main's -- which also turned
	// every temp table back into a whole in-memory store (rebase).
	s := p.parts
	for _, t := range n.tables {
		if !t.isTemp {
			s = append(s, "T", t.name, t.sql, t.aliasOf)
		}
	}
	// A direct catalog edit changes what the file must say without changing the
	// live schema (applyCatalogEditsForWrite), so the overlay is part of it.
	if n.writableSchemaEditsActive() {
		for _, r := range n.wsCatalogWithOverlay() {
			s = append(s, "W", fmt.Sprint(r.vals))
		}
	}
	for _, i := range n.indexes {
		if !i.isTemp {
			s = append(s, "I", i.name)
		}
	}
	// Views and triggers too. Leaving them out let CREATE VIEW through, which is
	// exactly the shape this exists to stop: accepted, visible for the session,
	// gone at the next open.
	for _, v := range n.views {
		if !v.isTemp {
			s = append(s, "V", v.name)
		}
	}
	for _, g := range n.triggers {
		if !g.isTemp {
			s = append(s, "G", g.name)
		}
	}
	// ...and VIRTUAL TABLES, for exactly the reason views and triggers are here. A
	// module with SHADOW TABLES (fts5, rtree) changed the table list above and so
	// survived by accident; one with NO storage of its own did not. "CREATE VIRTUAL
	// TABLE vrow USING fts5vocab(t, row)" worked in its own session and was GONE at
	// the next open -- the fingerprint never moved, so the commit appended a delta
	// batch and the catalog holding that definition was never written.
	for _, vt := range n.vtabs {
		if !vt.isTemp {
			s = append(s, "X", vt.name, vt.sql)
		}
	}
	p.parts = s
	return p
}

// ExecArgsNoRet runs one statement and discards its counts, which is what a
// benchmark's inner loop wants.
func (n *Session) ExecArgsNoRet(sql string) error { return n.Exec(sql) }

// ExecArgs runs one statement with bound arguments.
func (n *Session) ExecArgs(sql string, args []Value) (int64, int64, error) {
	if n.closed {
		return 0, 0, fmt.Errorf("engine: write session is closed")
	}
	return n.DB.ExecArgs(sql, args)
}

// ExecArgsOwned is ExecArgs handing args' bytes over (DB.ExecArgsOwned).
func (n *Session) ExecArgsOwned(sql string, args []Value) (int64, int64, error) {
	if n.closed {
		return 0, 0, fmt.Errorf("engine: write session is closed")
	}
	return n.DB.ExecArgsOwned(sql, args)
}

// Commit appends everything executed since the last Commit as ONE delta batch
// and fsyncs it. That batch's trailer is the commit point.
//
// It reports whether anything was written: a session that changed no row appends
// nothing, which is what makes a read-only statement cost no I/O.
func (n *Session) Commit() (bool, error) {
	if n.closed {
		return false, fmt.Errorf("engine: write session is closed")
	}
	if n.poisoned {
		return false, fmt.Errorf("engine: a failed commit left this session's rows; it must be rebuilt from the file first")
	}
	var wrote bool
	// ALREADY HELD? Then commit under it rather than taking a second one.
	// withSegmentWriteLock's lock is an OFD lock, which conflicts across
	// DESCRIPTORS even inside one process -- that is exactly what makes it work
	// between two connections here -- so a session holding the exclusive lock for
	// "PRAGMA locking_mode=exclusive" would block against ITSELF.
	//
	// COMPACTION RUNS UNDER THE SAME LOCK. It renames a new file over the segments
	// and deletes the delta; unlocked, another writer could refresh its pairing
	// first and then create a fresh delta naming the replaced file, or append a
	// batch the deletion then threw away.
	commit := func() error {
		var cerr error
		wrote, cerr = n.commitLocked()
		if cerr == nil && wrote {
			n.compactIfWorthIt()
			n.mapChangeWordLate()
			if commitHook != nil && !n.DB.inMemory {
				commitHook(CommitInfo{Path: n.segPath, Counter: n.endCtr, DeltaEnd: n.deltaEnd})
			}
		}
		return cerr
	}
	err := n.commitUnderLock(commit)
	if errors.Is(err, errPromotedToPub) {
		// Nothing was written: commit again, under the publication's locks.
		err = n.commitUnderLock(commit)
	}
	if !n.InTransaction() {
		n.EndTxn() // the transaction is over, and its locks with it
	}
	return wrote, err
}

// errPromotedToPub says a commit found its file rewritten into the
// publication's version since the session opened it (promotedToPub), before
// writing anything. Commit runs it again under that protocol's locks.
var errPromotedToPub = errors.New("engine: segment file now under the publication")

// commitUnderLock runs commit under the lock this session's commit takes.
func (n *Session) commitUnderLock(commit func() error) error {
	var err error
	if (n.txnShared || n.stmtReads != 0) && !n.txnLock && !n.modeHeld && n.fileWorkPending() {
		// The transaction's SHARED is on lockFile, which the commit's check of
		// the publication, on another descriptor, would wait for: RESERVED
		// first, as C's commit holds it before EXCLUSIVE, gives it back.
		if err = n.BeginWriteTxn(false); err != nil {
			return err
		}
	}
	if n.modeHeld && n.DB != nil && !n.fileWorkPending() {
		// Nothing for main's file, TEMP alone or a statement on another
		// database: C's pager stays as it was.
		if !n.nothingToCommit() {
			err = n.commitTemp(n.takeTempChanges())
			n.DB.recycleChangeLog(n.takeChangeLog())
		}
	} else if n.modeHeld {
		// A WRITE under the held lock escalates it to EXCLUSIVE and KEEPS it, which
		// is what C's pager does in exclusive locking mode (pager.c:5228/5405 keep
		// what a transaction took): after this, another connection can neither
		// write nor read.
		if err = n.HoldLockingMode(true); err == nil {
			n.commitF, n.commitPinned = n.lockFile, true
			err = commit()
		}
	} else if n.txnLock {
		err = n.yieldLockingModeLock(func() error { return n.txnCommit(commit) })
	} else if n.DB != nil && n.segLockFile != nil && n.pubFile {
		err = n.withLockingModeCommit(commit)
	} else if n.DB != nil && n.segLockFile != nil {
		err = commit()
	} else if !n.nothingToCommit() {
		if n.DB != nil && !n.fileWorkPending() {
			// TEMP alone, the connection's own: C locks only the databases a
			// statement writes (sqlite3BeginWriteOperation), so this waits for
			// no other connection's lock on main. What main's log still holds
			// is DDL records, which commitMainLocked would drop.
			err = n.commitTemp(n.takeTempChanges())
			n.DB.recycleChangeLog(n.takeChangeLog())
		} else {
			err = n.withCommitLock(commit)
		}
	}
	n.commitF, n.commitPinned = nil, false
	return err
}

// txnCommit runs commit for a write transaction (BeginWriteTxn), whose writer
// byte is this session's already.
func (n *Session) txnCommit(commit func() error) error {
	if n.pubFile {
		// Under the publication a commit holds readers off for nothing but a
		// replacement's install.
		n.commitF, n.commitPinned = n.lockFile, n.txnExclusive
		return commit()
	}
	// Only the state byte is taken -- on OUR descriptor, which a second one
	// would block against -- and handed back after, unless EXCLUSIVE keeps it.
	wasExcl := n.txnExclusive
	n.txnExclusive = true
	err := n.applyLocks()
	if err == nil {
		n.commitF, n.commitPinned = n.lockFile, true
		err = commit()
	} else {
		err = segmentLockBusy(err, "write")
	}
	n.txnExclusive = wasExcl
	n.applyLocks()
	return err
}

// yieldLockingModeLock runs fn, a write transaction's commit on the session's
// own lock file, with the engine-direct locking-mode lock (holdLockingModeLock)
// given back: OFD locks conflict between descriptors, so that lock's SHARED
// would refuse the commit its own connection makes. Nothing else commits
// meanwhile, since the transaction holds the writer byte, and the lock is
// retaken before that is released.
func (n *Session) yieldLockingModeLock(fn func() error) error {
	if n.DB == nil || n.segLockFile == nil {
		return fn()
	}
	f := n.segLockFile
	releaseLock(f, segPubByte, 1)
	releaseLock(f, segStateByte, 1)
	err := fn()
	lerr := acquireLock(f, segStateByte, 1, false, n.busyTimeout())
	if lerr == nil && n.pubFile {
		lerr = lockPubShared(f, n.busyTimeout())
	}
	if lerr != nil && err == nil {
		err = segmentLockBusy(lerr, "read")
	}
	return err
}

// writerHeld is the lock file this session holds the writer byte on, if any:
// a commit's, or a write transaction's or exclusive locking mode's.
func (n *Session) writerHeld() *os.File {
	if n.commitF != nil {
		return n.commitF
	}
	if n.lockFile != nil && (n.txnLock || n.modeHeld && n.lockExclusive) {
		return n.lockFile
	}
	return nil
}

// pubHolder is the lock file this session holds the publication byte shared
// on, for locking_mode=exclusive, if any: its own (applyLocks), or the
// engine-direct one (holdLockingModeLock), except while a commit on it has
// given the byte back (withLockingModeCommit).
func (n *Session) pubHolder() *os.File {
	if n.pubShared {
		return n.lockFile
	}
	if n.DB != nil && n.segLockFile != nil && n.pubFile && n.commitF != n.segLockFile {
		return n.segLockFile
	}
	return nil
}

// ownRecovery is how this session recovers a record that does not describe
// the files (withSegmentReadLockOn) when its own lock files hold what a
// recovery on another descriptor would wait for: the writer byte, or the
// publication byte shared. It recovers through that descriptor, and a
// publication hold comes back as it was. nil when the session holds neither.
func (n *Session) ownRecovery(wait time.Duration) func() error {
	writer, holder := n.writerHeld(), n.pubHolder()
	if writer == nil && holder == nil {
		return nil
	}
	return func() error {
		f := writer
		if f == nil {
			f = holder
			if err := acquireLock(f, segReservedByte, 1, true, wait); err != nil {
				return segmentLockBusy(err, "read")
			}
			defer releaseLock(f, segReservedByte, 1)
		}
		err := pubRecover(n.segPath, f, false, wait, f == holder)
		if errors.Is(err, errPubHoldLost) && f == n.lockFile {
			n.pubShared = false
		}
		return err
	}
}

// promotedToPub reports that the file this session opened before
// segPubVersion has since been rewritten into it by another connection (a
// compaction, which need not move the counter), and switches the session to
// the publication; its view is then unknown, so the next commit or refresh
// re-reads the published state. Only a file before the publication pays for
// the header read: no build writes one back from a later version.
func (n *Session) promotedToPub() bool {
	if n.pubFile || n.DB == nil || n.DB.inMemory {
		return false
	}
	if v, _, _, err := segHead(n.segPath); err != nil || v < segPubVersion {
		return false
	}
	n.pubFile, n.viewPub = true, pubRecord{}
	return true
}

// nothingToCommit reports, without the commit lock, that a commit would write
// nothing: no row, catalog, VACUUM or TEMP change is pending. Every connection
// that only read commits on Close, and taking the EXCLUSIVE commit lock for it
// made a connection opening at that moment -- whose read lock conflicts --
// sleep a whole poll interval (acquireLock): 12 connections closing and
// opening at once ran first reads of 10-20ms.
func (n *Session) nothingToCommit() bool {
	db := n.DB
	if db == nil || n.segmentVacuumPending || db.changeLog.len() != 0 || len(db.txBulks) != 0 ||
		(!db.tempBorrowed && (db.tempPair != nil || db.holdsAnyTempObject())) {
		return false
	}
	for _, t := range db.tables {
		if t.rowsWrittenSinceCommit {
			return false
		}
	}
	return !n.catalogMoved()
}

// commitSync is how this session's commits reach the disk: not at all under
// NoSyncOnCommit, F_FULLFSYNC under "PRAGMA fullfsync=ON", a plain fsync
// otherwise -- C's own choice (sqlite3PagerSetFlags, pager.c:3686-3690).
func (n *Session) commitSync() syncMode {
	switch {
	case n.NoSyncOnCommit, n.DB.inMemory:
		// An in-memory database's file is this connection's alone and gone
		// with it, so a crash takes the database whether the bytes reached
		// the disk or not: C writes a ":memory:" database nowhere at all.
		return syncNone
	case n.pragmaState.FullFsync():
		return syncFull
	}
	return syncNormal
}

// commitLocked is Commit with the segment-file write lock already held.
func (n *Session) commitLocked() (bool, error) {
	// Under the commit's lock, so the version cannot change before the append:
	// an older file's commit appends past every byte and publishes nothing,
	// which under the publication is a batch no reader sees and the next
	// commit writes over.
	if n.promotedToPub() {
		return false, errPromotedToPub
	}
	// The temp database is committed to its own file (commitTempFile),
	// since it belongs to the connection and a rebuilt session must recover
	// it from the file; it is committed even when main produced no delta.
	//
	// Main first, then temp: main's commit can still fail on another
	// connection (stale image, busy lock), and C takes every written
	// database's lock before any commits (vdbeCommit, vdbeaux.c:2948-2975),
	// so a failed COMMIT leaves nothing behind. Temp first left a failed
	// COMMIT half-durable ("table already exists" on retry). The temp
	// changes are taken out first so main's commit sees only its own.
	tempChanges := n.takeTempChanges()
	wrote, err := n.commitMainLocked()
	if err != nil {
		return false, err
	}
	// Still under the segment lock, so two writers' commits are reported in the
	// order they landed (CommitOrderHookForTest).
	if wrote && CommitOrderHookForTest != nil {
		CommitOrderHookForTest(n.lastExecSQL, n.lastExecArgs)
	}
	return wrote, n.commitTemp(tempChanges)
}

// commitTemp is commitLocked's TEMP half.
func (n *Session) commitTemp(changes *changeLog) error {
	if n.tempBorrowed {
		return nil // the TEMP database is committed by the session it is borrowed from
	}
	if err := n.commitTempFile(changes); err != nil {
		return err
	}
	// ...and this is the state a later failed commit returns temp to.
	n.noteTempCommitted()
	return nil
}

// commitMainLocked is commitLocked's main-database half.
func (n *Session) commitMainLocked() (bool, error) {
	// A VACUUM ASKED FOR THE REWRITE (execVacuum's segment branch): it is the same
	// whole-file re-lay a catalog change takes, for the same reason -- fold the
	// delta in, write one segment per table, drop the log.
	if n.segmentVacuumPending {
		n.segmentVacuumPending = false
		if err := n.rewriteFile(); err != nil {
			return false, err
		}
		n.clearWrittenSinceCommit()
		n.noteCommittedColumnsStale()
		return true, nil
	}
	// A CATALOG CHANGE that leaves the table directory as it is -- a view, a
	// trigger, a header word -- is a catalog record in this commit's batch
	// (catalogDeltaRecord). Any other cannot be a delta record, and it also
	// invalidates every record already in the log: a record names its table by
	// its INDEX in the directory, which a DROP moves. rewriteFile folds the log
	// in and writes the new directory in one step. See segment_ddl.go.
	var catRec []byte
	var nowCommitted segCommitted
	if n.catalogMoved() {
		rec, now, ok := n.catalogDeltaRecord()
		if !ok {
			if err := n.rewriteFile(); err != nil {
				return false, err
			}
			n.clearWrittenSinceCommit()
			n.noteCommittedColumnsStale()
			return true, nil
		}
		catRec, nowCommitted = rec, now
	}
	// Same reason rewriteFile does it: the delta header names the FILE's identity,
	// and another writer may have moved it since this session last looked.
	//
	// ONLY WHEN SOMETHING TOUCHED THE PAIR, though, because this is not cheap: it
	// re-reads the base, re-reads the state, and MAPS the segment file to re-derive
	// the table directory -- per commit, for a value that only a rewrite by someone
	// else can change. The stat pair is the same two syscalls RefreshIfStale uses
	// for the same question, and our own appends update seenStat, so a single
	// writer's run of commits skips it entirely. Measured on the 500-commit
	// segment-vs-C write bench: 955us per commit with it unconditional.
	// The stamp is taken under the commit's write lock, so it stays the files'
	// stamp until this commit writes: the compaction check below reuses it
	// rather than stat'ing both files again.
	lockedStamp := n.pairStamp()
	moved, merr := n.pubMoved(false)
	if merr != nil {
		return false, merr
	}
	if moved || !n.sameStamp(lockedStamp) {
		if rerr := n.refreshPairIdentity(); rerr != nil {
			return false, rerr
		}
	}
	n.drainSmallLoads(lockedStamp)
	changes := n.takeChangeLog()
	// Handed back for the next statement once this commit is done with it, so
	// the log does not regrow from nothing every statement. Not under full
	// capture, whose changes may be held past the commit.
	defer n.DB.recycleChangeLog(changes)
	// A ROW WRITE THE CHANGE LOG DOES NOT DESCRIBE cannot become a delta record,
	// and appending the log and stopping LOSES it. Fall back to the whole-file
	// rewrite, which writes every table's live rows and so cannot miss one.
	// An append load's rows (insert_append_delta.go): one segment record per
	// table, written after the log's records in the same batch.
	segRecs, segTables, serr := n.appendLoadRecords()
	if serr != nil {
		return false, serr
	}
	if n.mutatedOutsideChangeLog(changes) {
		if err := n.rewriteFile(); err != nil {
			return false, err
		}
		n.clearWrittenSinceCommit()
		n.noteCommittedColumnsStale()
		return true, nil
	}
	if changes.len() == 0 && len(segRecs) == 0 && catRec == nil {
		return false, nil
	}
	// A BULK LOAD TOO BIG FOR THE DELTA, known before its records are built:
	// every record is at least segDeltaMinRecord bytes, so a log of this many
	// changes takes the delta past the compaction threshold whatever the rows
	// hold, and the rewrite below would follow. Building the records only to
	// measure them was 10% of a 10M-row load. Same order as below: a stale image
	// is refused before anything is written.
	if !compactionOffForTest && lockedStamp[0].there && n.maxSize == 0 &&
		int64(changes.len())*segDeltaMinRecord+segDeltaBatchBytes(segRecs) > compactionThreshold(lockedStamp[0].size)-n.deltaLogicalSize(lockedStamp[1]) {
		if n.loadedCtr != n.endCtr || n.loadedPages != n.endPages {
			return false, fmt.Errorf("%w: another connection committed while this transaction was open", ErrBusy)
		}
		if err := n.rewriteFileKeeping(true); err != nil {
			return false, err
		}
		n.clearWrittenSinceCommit()
		n.noteCommittedColumnsStale()
		return true, nil
	}
	// CONSUMING, when nothing else reads the log -- see segDeltaRecordsInto.
	recs, err := segDeltaRecordsInto(n.recBuf, changes.len(), changes.all(), n.effectiveTableIndex(), n.ipkOf, n.storeOf(false))
	// Kept for the next commit, and emptied on the way out so it pins no row.
	// Only [0:len) was written: every commit clears what it wrote, and an
	// error returns nil, dropping the buffer. Clearing the whole capacity cost
	// a one-row commit megabytes of memclr once a bulk load had grown it, so a
	// buffer that large is dropped instead of kept.
	defer func() {
		if cap(recs) > 1<<14 {
			n.recBuf = nil
			return
		}
		clear(recs)
		n.recBuf = recs[:0]
	}()
	if err != nil {
		return false, err
	}
	recs = append(recs, segRecs...)
	if catRec != nil {
		recs = append(recs, SegDeltaRecord{Catalog: catRec})
	}
	if len(recs) == 0 {
		// Every change was to a table this file does not hold -- a TEMP table,
		// say. Nothing to append, and nothing lost.
		return false, nil
	}
	// The change counter moves one per commit (Open and RefreshIfStale
	// compare against it); the page count is carried unchanged, as identity
	// only.
	// Stale image: these records were computed from rows loaded at
	// loadedCtr, and the file has moved past that. Appending would be a lost
	// update, so it is refused with ErrBusy and the driver's busyRetry
	// re-runs the statement. The delta is absolute puts and kills, so a
	// record built from a stale image is wrong about what it replaces
	// (replicated nodes lost committed rows to an "INSERT OR REPLACE" on a
	// stale image).
	if n.loadedCtr != n.endCtr || n.loadedPages != n.endPages {
		return false, fmt.Errorf("%w: another connection committed while this transaction was open", ErrBusy)
	}
	// If this session's rows were current before this batch they still are
	// after it (the batch is its own work); if not, appending does not make
	// them current, since other writers' batches are still unread.
	// "PRAGMA max_size" (DB.SetMaxSize): if appending would exceed the
	// limit, rewrite instead, one file of the live rows, dropping dead
	// records (this transaction's deletes included, so deleting makes room),
	// judged whole by rewriteFile: it fits or nothing is written.
	// A BULK LOAD: when this batch takes the delta past the size the commit's
	// own compaction check (compactIfWorthIt) rewrites at, appending it first
	// only writes the rows twice -- once into the delta, once more into the
	// file the compaction then builds. Rewrite now, once.
	if !compactionOffForTest && compactionDueAfter(lockedStamp[0], n.deltaLogicalSize(lockedStamp[1]), recs) {
		if err := n.rewriteFileKeeping(true); err != nil {
			return false, err
		}
		n.clearWrittenSinceCommit()
		n.noteCommittedColumnsStale()
		return true, nil
	}
	if n.maxSize > 0 && n.deltaAppendExceeds(recs) {
		if err := n.rewriteFileKeeping(true); err != nil {
			return false, err
		}
		n.clearWrittenSinceCommit()
		n.noteCommittedColumnsStale()
		return true, nil
	}
	wasCurrent := n.loadedCtr == n.endCtr && n.loadedPages == n.endPages
	n.endCtr++
	n.appendAt.pubCheck, n.appendAt.pubWait = true, n.busyTimeout()
	aerr := appendSegmentDeltaAt(n.segPath, n.baseCtr, n.basePages, recs, n.endCtr, n.endPages, &n.appendAt, n.commitSync(), n.pubFile)
	if aerr != nil {
		n.endCtr-- // the append failed, so the state did not move
		if errors.Is(aerr, errDeltaPredatesSegments) || errors.Is(aerr, errDeltaPredatesCatalog) {
			// A delta older than segment or catalog records: the rewrite takes
			// the load's rows from the row store and the catalog from the
			// session, and leaves a current delta behind.
			if err := n.rewriteFile(); err != nil {
				return false, err
			}
			n.clearWrittenSinceCommit()
			n.noteCommittedColumnsStale()
			return true, nil
		}
		return false, aerr
	}
	if wasCurrent {
		n.loadedCtr, n.loadedPages = n.endCtr, n.endPages
		if n.pubFile {
			n.viewPub = n.appendAt.pub
		}
	}
	n.deltaEnd = n.appendAt.offset
	n.seenStat = n.pairStamp()
	n.clearWrittenSinceCommit()
	// The catalog is written, which is what stops the next commit writing it
	// again; and the committed view, which read the old one, is read afresh.
	nCat := 0
	if catRec != nil {
		n.catalogAtLastWrite = n.catalogFingerprint()
		n.committed = nowCommitted
		nCat = 1
	}
	// The log's records extend the columnar view as before; the segments are
	// published to it whole, below. The batch is only the log's records when
	// no segment went out with them.
	batch, logRecs := n.appendAt.lastBatch, recs[:len(recs)-len(segRecs)-nCat]
	if len(segRecs) > 0 {
		batch = nil
	}
	if catRec != nil || !wasCurrent || !n.extendCommittedColumns(batch, logRecs) {
		n.noteCommittedColumnsStale()
	}
	if len(segRecs) > 0 {
		// The load's rows are the file's now, as segments: both read views
		// take them as such.
		if err := n.publishAppendLoads(segTables, segRecs); err != nil {
			return true, err
		}
	}
	n.appendAt.lastBatch = nil
	return true, nil
}

// extendCommittedColumns brings the committed read view (DB.segColumns) past
// the batch this commit just appended, by replaying that one batch into it
// (applyBatch, the replay's own step), instead of marking it stale -- which
// re-read the whole segment file and replayed the whole delta on the next
// statement: 90% of a single-row write loop in wasm, where reading the file is
// a copy of all of it, and 1.9 ms a statement for a DELETE with a subquery.
//
// Only a view that was current just before this commit is extended: any
// other connection's commit reopens the session (RefreshIfStale) with a view
// of its own, and every commit of this session either extends the view or
// marks it stale, so a view not marked stale is the file as of this session's
// previous commit. The caller passes wasCurrent too. false leaves the caller
// to mark it stale: no view, a stale one, or a batch too big to have been kept.
func (n *Session) extendCommittedColumns(batch []byte, recs []SegDeltaRecord) bool {
	db := n.DB
	cols := db.segColumns
	if cols == nil || db.segColumnsStale || cols.segs == nil {
		return false
	}
	st := cols.segs.delta
	if st == nil {
		st = &segDeltaState{live: map[int]map[int64][]Value{}, dead: map[int]map[int64]bool{}, version: segDeltaVersion}
	}
	// QUEUED, not applied, when every record carries its row: nothing may read
	// the view before the next commit, or ever (a run of writes with no
	// columnar read between them), and committedColumns applies the queue
	// when something does. A run of writes that outgrows the queue leaves the
	// view stale instead (false): the queue's rows are let go, every later
	// commit skips this until the view is read, and that read rebuilds it
	// from the file, as a commit too big to keep always made it.
	if deferrable(recs) {
		if len(db.colsPending)+len(recs) > colsPendingMax {
			return false
		}
		for i := range recs {
			r := &recs[i]
			db.colsPending = append(db.colsPending, pendingRec{table: int32(r.Table), kill: r.Kill, patch: r.patch != nil, rowid: r.Rowid, vals: r.Vals})
		}
	} else if db.flushColsPending(st); !st.applyRecs(recs) {
		if batch == nil {
			return false
		}
		if err := st.applyBatch(batch); err != nil {
			return false
		}
	}
	st.endCtr, st.endPages = n.endCtr, n.endPages
	st.batches++
	cols.segs.delta = st
	// A read source built over the view before this commit may hold a nil
	// delta where there is one now, and its cache key need not have moved
	// (the written flags are back to what they were): build the next afresh.
	db.segSrcCache = nil
	// The catalog-corruption verdict is keyed on the same generation a stale
	// mark bumps; the rows moved, so it moves too.
	db.schemaCorruptGen++
	return true
}

// drainSmallLoads moves a load into an empty table to the change log when the
// delta can take its rows, so they commit as a delta batch rather than by a
// whole-file rewrite (one row into an empty table rewrote a gigabyte). A load
// that would take the delta past compaction keeps the rewrite.
func (n *Session) drainSmallLoads(stamp [2]fileStamp) {
	db := n.DB
	if compactionOffForTest || !stamp[0].there {
		return
	}
	room := compactionThreshold(stamp[0].size) - n.deltaLogicalSize(stamp[1]) - int64(db.changeLog.len())*segDeltaMinRecord
	// Logging a row costs far more per byte than the rewrite's copy (a million
	// rows on a 1 GiB file: 4.4 s drained, 3.1 s rewritten), so only a load
	// small beside the file drains.
	room = min(room, compactionThreshold(stamp[0].size)/8)
	for _, t := range db.tables {
		bl := t.bulk
		if t.isTemp || bl == nil || bl.stream != nil || bl.rows == 0 {
			continue
		}
		if err := bl.cut.wait(); err != nil {
			continue
		}
		need := int64(bl.rows)*(segDeltaMinRecord+4) + bl.cut.bytes
		for _, raw := range bl.segs {
			need += int64(len(raw))
		}
		if need > room {
			continue
		}
		room -= need
		db.drainTxBulk(t)
	}
}

// deltaAppendExceeds reports whether appending recs could leave main's segment
// file and delta over maxSize. It over-counts -- a torn tail the append would
// overwrite, the wider length prefix -- and that is safe: the cost of a false
// "yes" is the exact check rewriteFile makes.
func (n *Session) deltaAppendExceeds(recs []SegDeltaRecord) bool {
	size := segDeltaBatchBytes(recs)
	if st, err := os.Stat(n.segPath); err == nil {
		size += st.Size()
	}
	if st, err := os.Stat(segDeltaPath(n.segPath)); err == nil {
		size += st.Size()
	} else {
		size += segDeltaHdrSize // the append creates it
	}
	return size > n.maxSize
}

// mutatedOutsideChangeLog reports whether this session wrote some table's rows
// without the change log describing it, which a delta batch cannot express.
// Virtual tables do this: fts3/fts4/fts5 and rtree rewrite their shadow tables
// wholesale after each mutation (fts5SyncShadows) through putRow/dropRow,
// noting no RowChange. Committing only the log lost their data ("CREATE VIRTUAL
// TABLE v USING fts5(c); INSERT INTO v VALUES('apple')" reopened empty).
//
// A deliberate simplification: the answer is the whole-file rewrite. Turning shadow rows into
// records needs the pre-mutation rowid set the wholesale rewrite discards, so
// the vtab layer would have to record its own writes; do that if vtab-heavy
// write loads matter.
func (db *DB) mutatedOutsideChangeLog(changes *changeLog) bool {
	described := map[string]bool{}
	last := ""
	for c := range changes.all() {
		// A commit's changes come in runs of one table: fold each name once
		// per run, not once per row.
		if c.Temp || c.Table == last {
			continue
		}
		described[strings.ToLower(c.Table)] = true
		last = c.Table
	}
	for _, t := range db.tables {
		if t.isTemp || !t.rowsWrittenSinceCommit || t.rows == nil || t.hasAppendLoad() {
			continue
		}
		// A direct-path load's rows are never in the log: a transaction that
		// emptied the table and inserted again lost them when only its kills
		// were appended.
		if t.bulk != nil || !described[strings.ToLower(t.name)] {
			return true
		}
	}
	return false
}

// clearWrittenSinceCommit resets the per-commit half of the written flag, for
// every table this commit has just made durable.
func (db *DB) clearWrittenSinceCommit() {
	db.appendSeen = nil
	for _, t := range db.tables {
		if !t.isTemp { // the TEMP file's commit clears its own (temp_file.go)
			t.rowsWrittenSinceCommit = false
		}
	}
}

// Close commits and releases the session.
func (n *Session) Close() error {
	if n.closed {
		return nil
	}
	// Attached databases this session wrote into are committed first, so
	// main's file moves last (attach_write.go). Session.Close does not go
	// through DB.Close, so without this an engine-direct session's attached
	// writes were never committed.
	//
	// An explicit transaction still open is not committed: closing the
	// connection rolls it back (sqlite3LeaveMutexAndCloseZombie,
	// main.c:1398; sqlite3RollbackAll; TestSavepointClosePersistence). Only
	// autocommit work, which an engine-direct session batches until here, is
	// committed.
	//
	// A poisoned session holds a failed commit's rows and commits nothing.
	var err error
	if n.InTransaction() {
		_, _, err = n.DB.ExecArgs("ROLLBACK", nil)
	}
	if n.poisoned {
		n.discardAttachedWrites()
	} else {
		if aerr := n.commitAttachedWrites(); aerr != nil && err == nil {
			err = aerr
		}
		if _, cerr := n.Commit(); cerr != nil && err == nil {
			err = cerr
		}
	}
	n.closeAttached()
	n.stmtReads = 0
	n.EndTxn()
	n.applyLocks()
	n.ReleaseLockingMode()
	n.releaseSegmentLockingModeLock() // the engine-direct pragma's lock (holdLockingModeLock)
	n.holdDirSynced()
	n.appendAt.release()
	n.releaseCommitLock()
	n.releaseIdleLock()
	n.releaseLive()
	n.segStat.release()
	n.deltaStat.release()
	n.change.close()
	n.change = nil
	n.closed = true
	n.dropTempFileIfUnclaimed() // C's temp database is OPEN_DELETEONCLOSE
	n.DB.closed = true
	if err == nil && !n.poisoned {
		poolPlans(n.DB.path, n.DB.plans)
		n.DB.plans = nil
	}
	n.releaseCommittedColumns()
	if cerr := n.src.Close(); cerr != nil && err == nil {
		err = cerr
	}
	return err
}

// HoldLockingMode takes the lock "PRAGMA locking_mode=exclusive" holds between
// statements, or strengthens it to EXCLUSIVE; it never weakens one. The driver
// calls it at every access while the connection is in exclusive mode, because
// that is when C takes it ("the change does not actually take effect until the
// next time the database file is accessed"): SHARED on a read, so another
// connection may read but not write; EXCLUSIVE on a write, and at once in WAL
// mode, where C gives up the shared-memory wal-index and holds the file.
//
// It is the lock every commit and every read-state check takes
// (withSegmentWriteLock/withSegmentReadLock), on the sidecar lock file, held on
// a descriptor of this session's own.
func (n *Session) HoldLockingMode(exclusive bool) error {
	if n.modeHeld && (n.lockExclusive || !exclusive) {
		return nil
	}
	wasHeld, wasExcl := n.modeHeld, n.lockExclusive
	n.modeHeld, n.lockExclusive = true, exclusive || n.lockExclusive
	if err := n.applyLocks(); err != nil {
		n.modeHeld, n.lockExclusive = wasHeld, wasExcl
		n.applyLocks() // only gives back what the failed step took
		kind := "read"
		if exclusive {
			kind = "write"
		}
		return segmentLockBusy(err, kind)
	}
	return nil
}

// ReleaseLockingMode drops what HoldLockingMode holds -- the "=normal" half,
// which C performs at the next access rather than at the pragma.
func (n *Session) ReleaseLockingMode() {
	if !n.modeHeld {
		return
	}
	n.modeHeld, n.lockExclusive = false, false
	n.applyLocks()
}

// BeginWriteTxn takes a write transaction's lock at its BEGIN, as C's
// sqlite3BeginTransaction does for IMMEDIATE and EXCLUSIVE (build.c:5258-5271,
// OP_Transaction with a write flag on every database): the RESERVED byte, so
// no other connection can commit until this transaction ends and its own
// COMMIT can never find the file moved under it -- and for exclusive, the
// state byte too, which keeps readers out as C's EXCLUSIVE lock does. The
// caller refreshes AFTER this, so the transaction starts from the newest
// state. EndWriteTxn gives it back.
func (n *Session) BeginWriteTxn(exclusive bool) error {
	return n.BeginWriteTxnWait(exclusive, n.busyTimeout())
}

// BeginWriteTxnWait is BeginWriteTxn waiting at most wait for the lock: none
// for a transaction that has read already, as btreeBeginTrans runs the busy
// handler only for a Btree with no transaction. A failure leaves a read
// transaction's SHARED held.
func (n *Session) BeginWriteTxnWait(exclusive bool, wait time.Duration) error {
	n.txnLock, n.txnExclusive = true, exclusive
	if err := n.applyLocksWait(wait); err != nil {
		n.txnLock, n.txnExclusive = false, false
		n.applyLocks()
		return segmentLockBusy(err, "write")
	}
	return nil
}

// BeginReadTxn takes main's read lock at a transaction's first read, as
// OP_Transaction does on a Btree with no transaction (sqlite3BtreeBeginTrans,
// sqlite3PagerSharedLock): on a rollback-journal file, SHARED until the
// transaction ends (EndTxn), so no other connection commits under it. A WAL
// file's readers lock nothing, as they never block a commit.
func (n *Session) BeginReadTxn() error {
	if n.txnRead {
		return nil
	}
	n.txnRead = true
	if n.DB == nil || n.DB.inWALMode() {
		return nil
	}
	n.txnShared = true
	if err := n.applyLocks(); err != nil {
		n.txnRead, n.txnShared = false, false
		n.applyLocks()
		return segmentLockBusy(err, "read")
	}
	return nil
}

// BeginStmtRead takes SHARED on a rollback-journal file for an autocommit
// statement whose rows are still being read, as C holds it until the
// statement ends (sqlite3PagerSharedLock, pager_unlock), so no other
// connection commits meanwhile. It reports whether it took one, which
// EndStmtRead gives back: a WAL file needs none, nor a session holding a lock
// already.
func (n *Session) BeginStmtRead() (bool, error) {
	if n.closed || n.DB == nil || n.modeHeld || n.txnRead || n.txnLock || n.segLockFile != nil || n.DB.inWALMode() {
		return false, nil
	}
	n.stmtReads++
	if n.stmtReads > 1 {
		return true, nil
	}
	if err := n.applyLocks(); err != nil {
		n.stmtReads--
		n.applyLocks()
		return false, segmentLockBusy(err, "read")
	}
	return true, nil
}

// InWALMode reports whether the session's file is in WAL mode as it last
// read it.
func (n *Session) InWALMode() bool { return n.DB != nil && n.DB.inWALMode() }

// EndStmtRead gives back what BeginStmtRead took.
func (n *Session) EndStmtRead() {
	if n.closed || n.stmtReads == 0 {
		return
	}
	if n.stmtReads--; n.stmtReads == 0 {
		n.applyLocks()
	}
}

// ReadTxnHeld and WriteTxnHeld report what a transaction holds on main: C's
// TRANS_READ (BeginReadTxn) and TRANS_WRITE (BeginWriteTxn).
func (n *Session) ReadTxnHeld() bool  { return n.txnRead }
func (n *Session) WriteTxnHeld() bool { return n.txnLock }

// EndTxn gives back every lock a transaction took, read and write. Idempotent;
// every end of a transaction reaches it (Commit, Discard, Close, and the
// driver's ROLLBACK).
func (n *Session) EndTxn() {
	n.pagesRewritten = false
	if !n.txnLock && !n.txnRead {
		return
	}
	n.txnLock, n.txnExclusive, n.txnRead, n.txnShared = false, false, false, false
	n.applyLocks()
}

// TouchWriteLock is the RESERVED lock of an autocommit write that changed
// nothing in main's file, which its commit skips: C takes it at the
// statement's OP_Transaction whether or not a row then changes, so the
// statement waits for, and fails busy past, another connection's write
// transaction as one that wrote does.
func (n *Session) TouchWriteLock() error {
	if n.closed || n.DB == nil || n.modeHeld || n.txnLock || n.segLockFile != nil || n.fileWorkPending() {
		return nil
	}
	if n.stmtReads != 0 {
		// Its own open rows' SHARED is on lockFile, where RESERVED goes too.
		if err := n.BeginWriteTxn(false); err != nil {
			return err
		}
		n.EndWriteTxn()
		return nil
	}
	err := n.withCommitLock(func() error { return nil })
	n.commitF, n.commitPinned = nil, false
	return err
}

// SetMainAccess gives the session the question RefreshIfStale asks when
// another connection holds EXCLUSIVE: does the statement about to run read
// main? One that does not, a BEGIN or a TEMP table's, runs, as C's takes no
// lock on main for it.
func (n *Session) SetMainAccess(f func() bool) { n.mainAccess = f }

// Unmoved reports, without a system call, that no change to the files has
// begun since this session last found its view current: the change word is
// the even value it recorded then (segment_change.go). false is "maybe".
func (n *Session) Unmoved() bool {
	return n.change != nil && n.changeSeenOK && n.change.load() == n.changeSeen
}

// TxnStale reports whether another connection has committed since this
// session's rows were read: what its COMMIT would refuse (PrepareCommit). C
// refuses it at the write itself in WAL mode (SQLITE_BUSY_SNAPSHOT); in
// rollback mode a read's SHARED keeps it from happening. It changes nothing
// the open transaction reads through.
func (n *Session) TxnStale() (bool, error) {
	if n.Unmoved() {
		return false, nil
	}
	moved, err := n.pubMoved(false)
	if err != nil {
		return false, err
	}
	if !moved && n.sameStamp(n.pairStamp()) {
		return false, nil
	}
	baseCtr, basePages, err := SegmentFileBase(n.segPath)
	if err != nil {
		return false, err
	}
	var endCtr, endPages uint32
	err = withPubLimit(n.segPath, func(lim deltaLimit) error {
		var err error
		endCtr, endPages, err = segmentFileStateUnlocked(n.segPath, lim)
		return err
	})
	stale := baseCtr != n.baseCtr || basePages != n.basePages || endCtr != n.loadedCtr || endPages != n.loadedPages
	return stale, err
}

// MarkPagesRewritten says the open write transaction rewrote pages of the file
// without changing a row, as C's REINDEX does: its commit waits for readers.
func (n *Session) MarkPagesRewritten() { n.pagesRewritten = true }

// WaitCommit takes, ahead of a COMMIT, the locks its commit waits for, so
// that one it cannot get fails the COMMIT with the transaction still open, as
// C's does (OP_AutoCommit): RESERVED, then every other connection's SHARED
// let go, new ones held off meanwhile as PENDING does
// (sqlite3PagerExclusiveLock). It holds neither past the wait: a reader that
// starts in between makes the commit itself wait.
func (n *Session) WaitCommit() error {
	if n.closed || n.poisoned || n.DB == nil || n.modeHeld || n.segLockFile != nil || !n.fileWorkPending() {
		return nil
	}
	if !n.txnLock {
		if err := n.BeginWriteTxn(false); err != nil {
			return err
		}
	}
	return n.waitReaders()
}

// waitReaders waits, under RESERVED, for every other connection's SHARED to
// go, holding new ones off meanwhile.
func (n *Session) waitReaders() error {
	if !n.pubFile {
		return nil
	}
	if err := acquireLock(n.lockFile, segCommitByte, 1, true, n.busyTimeout()); err != nil {
		return segmentLockBusy(err, "write")
	}
	defer releaseLock(n.lockFile, segCommitByte, 1)
	_, err := pubLoadAs(n.lockFile, true, n.busyTimeout())
	return err
}

// PrepareCommit is phase one of a commit that spans several databases, as
// vdbeCommit runs every Btree's sqlite3BtreeCommitPhaseOne before any phase two
// (vdbeaux.c): when this session has its own file to write, it takes the
// RESERVED byte a BEGIN IMMEDIATE takes, so no other connection commits to the
// file before this session's Commit (or EndWriteTxn), waits for every other
// connection's SHARED to go, and refuses with ErrBusy, writing nothing, when
// another connection has committed since its rows were read -- the refusals
// its Commit would otherwise make after the other databases had already
// committed. took reports whether it took the lock.
func (n *Session) PrepareCommit() (took bool, err error) {
	if n.closed || n.poisoned || n.DB == nil || n.modeHeld || n.segLockFile != nil || !n.fileWorkPending() {
		return false, nil
	}
	if n.txnLock {
		return false, n.waitReaders()
	}
	if err := n.BeginWriteTxn(false); err != nil {
		return false, err
	}
	moved, err := n.pubMoved(true)
	if err != nil {
		n.EndWriteTxn()
		return false, err
	}
	if moved || !n.sameStamp(n.pairStamp()) {
		if err := n.refreshPairIdentity(); err != nil {
			n.EndWriteTxn()
			return false, err
		}
	}
	if n.loadedCtr != n.endCtr || n.loadedPages != n.endPages {
		n.EndWriteTxn()
		return false, fmt.Errorf("%w: another connection committed while this transaction was open", ErrBusy)
	}
	return true, nil
}

// fileWorkPending reports whether a commit would write this session's own
// file, not only its TEMP database.
func (n *Session) fileWorkPending() bool {
	db := n.DB
	if n.segmentVacuumPending || n.pagesRewritten || len(db.txBulks) != 0 {
		return true
	}
	// The change log first: a write to main ends the search at its first
	// record, before the catalog's fingerprint is built. A DDL's own record
	// (RowSchema, TEMP's too) writes nothing: its catalog change is what does.
	found := false
	for ch := range db.changeLog.all() {
		if !ch.Temp && ch.Kind != RowSchema {
			found = true
			break
		}
	}
	if found {
		return true
	}
	for _, t := range db.tables {
		if !t.isTemp && t.rowsWrittenSinceCommit {
			return true
		}
	}
	return n.catalogMoved()
}

// EndWriteTxn releases BeginWriteTxn's lock, keeping a read transaction's
// SHARED. Idempotent.
func (n *Session) EndWriteTxn() {
	if !n.txnLock {
		return
	}
	n.txnLock, n.txnExclusive = false, false
	n.applyLocks()
}

// applyLocks sets the lock file's two bytes to what the holders want, taking
// the stronger lock first so a failure leaves nothing half-taken beyond what
// the caller's rollback of its flags gives back. A lock on a range this
// descriptor already holds is converted in place (fcntl's F_SETLK semantics).
func (n *Session) applyLocks() error { return n.applyLocksWait(n.busyTimeout()) }

// applyLocksWait is applyLocks waiting at most wait for each byte. A read
// transaction's SHARED is the locking mode's, given up under RESERVED, which
// keeps every other commit out by itself.
func (n *Session) applyLocksWait(wait time.Duration) error {
	stateExcl := (n.modeHeld && n.lockExclusive) || n.txnExclusive
	stateShared := (n.modeHeld || (n.txnShared || n.stmtReads != 0) && !n.txnLock) && !stateExcl
	reserved := (n.modeHeld && n.lockExclusive) || n.txnLock
	if n.exclMarked && !stateExcl {
		n.markExclusive(false)
	}
	if !stateExcl && !stateShared && !reserved {
		if n.lockFile != nil {
			releaseLock(n.lockFile, segStateByte, 2)
			releaseLock(n.lockFile, segPubByte, 1)
			if fsstamp.FileStamps && n.idleLock == nil {
				n.idleLock = n.lockFile
			} else {
				n.lockFile.Close()
			}
			n.lockFile, n.pubShared = nil, false
		}
		return nil
	}
	if n.lockFile == nil {
		n.lockFile = n.takeIdleLock()
	}
	if n.lockFile == nil {
		f, err := openSegmentLockFile(n.segPath)
		if err != nil {
			return err
		}
		n.lockFile = f
	}
	if reserved {
		if err := acquireLock(n.lockFile, segReservedByte, 1, true, wait); err != nil {
			return err
		}
	} else {
		releaseLock(n.lockFile, segReservedByte, 1)
	}
	var err error
	switch {
	case stateExcl:
		err = acquireLock(n.lockFile, segStateByte, 1, true, wait)
		if err == nil && !n.exclMarked {
			err = n.markExclusive(true)
		}
	case stateShared:
		err = acquireLock(n.lockFile, segStateByte, 1, false, wait)
	default:
		err = releaseLock(n.lockFile, segStateByte, 1)
	}
	if err != nil {
		return err
	}
	// Under the publication a commit does not take the state byte, so the
	// locking mode's SHARED holds the publication byte too: another
	// connection's commit then cannot publish, as it cannot take EXCLUSIVE
	// past C's SHARED.
	if stateShared && (n.pubFile || n.promotedToPub()) {
		if n.pubShared {
			return nil
		}
		if err := lockPubShared(n.lockFile, wait); err != nil {
			return err
		}
		n.pubShared = true
		return nil
	}
	n.pubShared = false
	return releaseLock(n.lockFile, segPubByte, 1)
}

// takeIdleLock is idleLock while its file is still linked, so the path still
// names it: an open per lock costs the descriptor's allocations.
func (n *Session) takeIdleLock() *os.File {
	f := n.idleLock
	if f == nil {
		return nil
	}
	n.idleLock = nil
	if _, _, linked, ok := fsstamp.OfFile(f.Fd()); ok && linked {
		return f
	}
	f.Close()
	return nil
}

func (n *Session) releaseIdleLock() {
	if n.idleLock != nil {
		n.idleLock.Close()
		n.idleLock = nil
	}
}

// AccessesMainFile reports whether C would open main's file for sqlText -- a read
// transaction on main, mainReadTxnOf's measured table -- which is when a pending
// "PRAGMA locking_mode=exclusive" takes its lock. An unclassified statement
// counts as an access: the lock it takes can only turn another connection's
// statement into a BUSY, never answer anything wrong.
func (n *Session) AccessesMainFile(sqlText string) bool {
	return n.mainReadTxnOf(sqlText) != mainReadTxnNo
}

// effectiveTableIndex is tableIndex with every ALIAS (tableMeta.aliasOf) routed
// to its owner's directory entry: the two share one row store, so a change made
// through either name is a change to the owner's rows.
func (n *Session) effectiveTableIndex() map[string]int {
	var out map[string]int
	for _, t := range n.tables {
		if t.aliasOf == "" || t.isTemp {
			continue
		}
		ti, ok := n.tableIndex[t.aliasOf]
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string]int, len(n.tableIndex))
			for k, v := range n.tableIndex {
				out[k] = v
			}
		}
		out[t.name] = ti
	}
	if out == nil {
		return n.tableIndex
	}
	return out
}

// LockingModeHeld reports whether HoldLockingMode's lock is held.
func (n *Session) LockingModeHeld() bool { return n.modeHeld }

// Discard abandons the session without committing, which loses every change
// made through it -- the delta is append-only and nothing was appended.
func (n *Session) Discard() error {
	if n.closed {
		return nil
	}
	// The CONNECTION is being thrown away, so every attached write session goes
	// with it uncommitted -- what DB.Discard does, and the counterpart to Close's
	// commitAttachedWrites above.
	n.discardAttachedWrites()
	n.closeAttached()
	n.stmtReads = 0
	n.EndTxn()
	n.applyLocks()
	n.ReleaseLockingMode()
	n.releaseSegmentLockingModeLock() // the engine-direct pragma's lock (holdLockingModeLock)
	n.appendAt.release()
	n.releaseCommitLock()
	n.releaseIdleLock()
	n.releaseLive()
	n.segStat.release()
	n.deltaStat.release()
	n.closed = true
	n.dropTempFileIfUnclaimed() // C's temp database is OPEN_DELETEONCLOSE
	n.DB.closed = true
	n.releaseCommittedColumns()
	return n.src.Close()
}

// CompactIfLargerThan folds the delta back into columnar segments once it
// exceeds nBytes. It is a policy separate from the commit, which stays "append
// and fsync"; a caller that never calls it keeps a growing log and correct
// answers. Nothing calls it.
//
// The columnar fast paths merge the log (segment_delta_merge.go) at O(delta):
// "count(*) WHERE v < ?" over 100,000 rows takes 2.78ms with the table in the
// log and 88us folded (C: 2.12ms). Wiring it into autocommit failed: a
// compaction rewrites the file and the triggering session reloads, so a
// 100,000-row autocommit load at a 256 KiB threshold compacted every ~5,000 rows
// and ran for minutes (262ms without). It needs a session to survive its own
// compaction without reloading every table.
func (n *Session) CompactIfLargerThan(nBytes int64) (bool, error) {
	return n.compactIfLargerThanAt(n.pairStamp(), nBytes)
}

// compactIfLargerThanAt is CompactIfLargerThan given the pair's stamp, for a
// caller that holds a current one.
func (n *Session) compactIfLargerThanAt(pair [2]fileStamp, nBytes int64) (bool, error) {
	if st := pair[1]; !st.there || n.deltaLogicalSize(st) < nBytes {
		return false, nil
	}
	tail := !n.DB.inMemory && n.maxSize == 0 && deltaTailWanted
	var did bool
	var cerr error
	if n.commitF != nil {
		// After a commit, whose writer byte is still held: readers are waited
		// for not at all, and a compaction they hold off is left for later.
		did, cerr = compactSegmentFile(n.segPath, tail, n.commitF, func(install func() error) error {
			return n.replaceFiles(0, false, install)
		})
	} else {
		cerr = withSegmentWriterWait(n.segPath, n.busyTimeout(), func(lf *os.File, pin func(func() error) error) error {
			var err error
			did, err = compactSegmentFile(n.segPath, tail, lf, func(install func() error) error {
				return pin(func() error {
					if err := pubReplaceAlone(n.segPath, lf, install); err != nil {
						return err
					}
					n.pubFile = true
					n.viewPub, _ = readPub(lf)
					return nil
				})
			})
			return err
		})
	}
	if did {
		// The blocks moved, so the columnar read handle has to be rebuilt before
		// the next fast path reads one (DB.segColumns).
		n.noteCommittedColumnsStale()
	}
	return did, cerr
}

// ReadPager is a read handle on this session's current state, committed rows
// plus uncommitted changes. The session already holds the merged rows, so the
// pager points at them (a map lookup per table) rather than materializing an
// image. Every table is loaded first, a one-time cost for a held connection.
func (n *Session) ReadPager() (*ReadOnlyPager, error) {
	if n.closed {
		return nil, fmt.Errorf("engine: write session is closed")
	}
	return n.segmentReadPager()
}

// ReadPagerReusing is ReadPager built in prev's memory rather than a new
// allocation: a pager per statement was most of a point read's garbage, and a
// connection's GC cost with it. prev must be a pager this session returned that
// no statement still uses; nil allocates.
func (n *Session) ReadPagerReusing(prev *ReadOnlyPager) (*ReadOnlyPager, error) {
	if n.closed {
		return nil, fmt.Errorf("engine: write session is closed")
	}
	return n.segmentPagerInto(prev, false)
}

// segmentReadPager is ReadPager without the session wrapper, so the WRITE path can
// take the same snapshot.
//
// It has to be reachable from *DB, because every sub-read a write statement
// performs goes through DB.SnapshotPager -- an "INSERT ... SELECT", a trigger
// body, ALTER TABLE's own scans, RETURNING's captured rows, a pragma that reads.
// SnapshotPager used to materialize a SQLite IMAGE, which a segment-backed
// session does not have, so all of them failed with "SnapshotPager: engine: page
// store: invalid argument". "INSERT INTO t5 SELECT * FROM t4" was the visible one:
// it errored, t5 stayed empty, and then "2 IN t5" answered 0 where C answers 1 --
// 60 divergences in the corpus's own in1.test from one missing seam.
func (db *DB) segmentReadPager() (*ReadOnlyPager, error) { return db.segmentPager(false) }

// segmentSnapshotPager is segmentReadPager frozen: its rows are a copy taken
// now, so a statement writing while reading through it sees the table as it was.
// C evaluates every row's WHERE before writing any when the WHERE has a subquery
// (delete.c:497-498; update.c:723-737, reason (5)). Reading live rows,
//
//	INSERT INTO t2(x) VALUES(1),(2),(3),(4),(5);
//	DELETE FROM t2 WHERE EXISTS(SELECT 1 FROM t2 AS v WHERE v.x=t2.x-1);
//
// left 1,3,5 where C leaves 1 (also delete.test, update.test, delete4.test).
//
// A deliberate simplification: every loaded table is copied up front. Copy-on-write would copy
// only written tables but needs the frozen pager's lifetime to be explicit;
// writeSubqueryPager's call site (vdbe_write.go) is where to make it lazier.
func (db *DB) segmentSnapshotPager() (*ReadOnlyPager, error) { return db.segmentPager(true) }

// segmentPager builds the read pager over this session's rows, live or frozen.
func (db *DB) segmentPager(freeze bool) (*ReadOnlyPager, error) {
	return db.segmentPagerInto(nil, freeze)
}

// segmentPagerInto is segmentPager reset into p, or a new pager when p is nil.
func (db *DB) segmentPagerInto(p *ReadOnlyPager, freeze bool) (*ReadOnlyPager, error) {
	// A read sees a transaction's direct-path loads as the rows they hold.
	db.drainTxBulks(nil)
	if p == nil {
		p = newReadOnlyPager()
	} else {
		*p = ReadOnlyPager{meta: pagerMeta{encoding: UTF8, pageSize: 4096}}
	}
	p.interrupt = db.interrupt
	// The schema this session can name, and the handle its committed column
	// blocks come from. Both are inputs to the source below AND to its cache key.
	rows := db.segmentSchemaRowsShared()
	cols := db.committedColumns()
	// ONE fingerprint per statement, shared by the two things that want one: the
	// read source's cache key below, and the plan cache's validity check later
	// (ReadOnlyPager.schemaFingerprint, which memoises on this field).
	p.schemaFP = db.schemaRowsMemo.fingerprint(rows)
	src, serr := db.cachedSegSource(rows, cols, freeze, p.schemaFP)
	if serr != nil {
		return nil, serr
	}
	p.segs = src
	p.schemaRows = rows
	p.schemaLoaded = true
	if len(db.views) != 0 {
		p.schemaMemo = &db.schemaRowsMemo
	}
	// THE ATTACHED DATABASES AND TEMP, exactly as DB.SnapshotPager wires them
	// (writer.go): a statement this session runs may name a table another database
	// owns, and this is the pager that has to resolve it. Without them an
	// ATTACHed database was invisible to every read a segment-backed session did --
	// "SELECT ... FROM aux.b" answered "no such table: aux.b" for a database the
	// same session had just attached, which is how the mined corpus (engine-direct)
	// sees ATTACH at all.
	p.attachedReaders = db.attachedReaders
	p.originReadersBefore = db.originReadersBefore
	// The temp reader is built from the session's live temp objects, catalog
	// included, rather than from the temp FILE, which nothing writes until the
	// commit: "SELECT name FROM temp.sqlite_master" answered zero rows for a temp
	// table the same session had just created, and a read cannot wait for one.
	if tr, terr := db.tempReader(freeze); terr != nil {
		return nil, terr
	} else if tr != nil {
		// TEMP goes FIRST, and reaches main and the attachments through readers of
		// its own -- see SnapshotPager's own note for the rule and its citation.
		tr.pager.attachedReaders = append([]attachedReader{{name: "main", pager: p}}, p.attachedReaders...)
		p.attachedReaders = append([]attachedReader{*tr}, p.attachedReaders...)
		p.originReadersBefore++
	}
	// EVERY piece of connection state a read answers from, through the SAME list
	// SnapshotPager uses (stampPager, writer.go). This pager grew its own partial
	// copy and the gaps were wrong answers: changes() read 0 after a statement that
	// changed two rows, and "PRAGMA automatic_index=OFF" never reached the plan, so
	// a transient index set the inner loop's visit order and an order-sensitive
	// aggregate over a join came out in the wrong one.
	db.stampPager(p)
	// The schema cookie is the one thing stampPager cannot carry: the image-backed
	// pager reads it out of the image's own header, and a segment file keeps it in
	// its catalog instead (ConvertedCatalog.SchemaVersion). The session bumps its
	// copy on every DDL, and a read in the same session must see that rather than
	// the last rewrite's value, or "PRAGMA schema_version" answers stale.
	p.meta.schemaCookie = db.schemaCookie
	p.meta.userVersion, p.meta.applicationID = db.userVersion, db.applicationID
	p.meta.wal = db.segWAL
	p.meta.captureGuard = db.captureGuard
	p.meta.encoding = db.encoding()
	p.meta.pageSize = db.pageSize
	p.segAutoVacuum = db.autoVacuum
	return p, nil
}

// segmentSchemaRows renders this session's schema as sqlite_master rows: one per
// table, index, virtual table, view and trigger, in that order, with each
// table's SYNTHETIC root page and everything else's 0.
//
// One renderer, because there are two readers of it now -- the read pager
// (segmentPager, which also wires each table's live rows) and the direct
// catalog write's own view of the catalog it is about to edit
// (segmentNaturalCatalog, segment_schema_write.go). A row present in one and
// not the other would make an UPDATE of sqlite_schema edit a row no reader can
// see, or miss one it can.
func (db *DB) segmentSchemaRows() []SchemaRow {
	return db.renderSchemaRows(nil, nil, nil)
}

// segmentSchemaRowsShared is segmentSchemaRows for the read pager, which renders
// it once per statement: the rows of the last render when THIS render, done
// into scratch, is the same, element for element -- the key is the whole
// input, not a generation counter (cachedSchemaSegment's lesson). They are
// shared by every pager since and so are never written: capacity is length, so
// an append copies, and no read path edits a pager's rows in place. A point
// read's rendering, sorting and ranking were a quarter of what it allocated.
func (db *DB) segmentSchemaRowsShared() []SchemaRow {
	m := &db.schemaRowsMemo
	m.scratch, m.seqScratch = m.scratch[:0], m.seqScratch[:0]
	db.renderSchemaRows(&m.scratch, &m.seqScratch, nil)
	if m.out != nil && slices.Equal(m.scratch, m.raw) && slices.Equal(m.seqScratch, m.seqs) {
		return m.out
	}
	raw, seqs := slices.Clone(m.scratch), slices.Clone(m.seqScratch)
	out := db.renderSchemaRows(nil, nil, &raw)
	m.raw, m.seqs, m.out, m.fp, m.viewCyclic = raw, seqs, out[:len(out):len(out)], 0, nil
	clear(m.scratch)
	return m.out
}

// schemaRowsMemo is segmentSchemaRowsShared's last render: raw, the rows as
// rendered and before sorting, seqs their creation sequence, and out the sorted
// rows handed out. scratch and seqScratch are the next render's buffers.
type schemaRowsMemo struct {
	raw, out, scratch []SchemaRow
	seqs, seqScratch  []uint64
	// fp is out's schemaRowsFingerprint, 0 until asked: a statement's pager
	// asks once, and a new render replaces out with a new slice.
	fp uint64
	// viewCyclic is viewReachesCycle's answers over out, by view, for a pager
	// named viewCyclicLocal, the two things a view's parsed body depends on:
	// every such pager fills and reads the one map, and a new render or a new
	// name starts another.
	viewCyclic      map[viewCyclicKey]bool
	viewCyclicLocal string
}

// viewCyclicFor is the memo's viewCyclic while rows is its own out, nil
// otherwise.
func (m *schemaRowsMemo) viewCyclicFor(rows []SchemaRow, local string) map[viewCyclicKey]bool {
	if len(rows) == 0 || len(m.out) != len(rows) || &m.out[0] != &rows[0] {
		return nil
	}
	if m.viewCyclic == nil || m.viewCyclicLocal != local {
		m.viewCyclic, m.viewCyclicLocal = make(map[viewCyclicKey]bool), local
	}
	return m.viewCyclic
}

// fingerprint is schemaRowsFingerprint(rows), memoised while rows is the
// memo's own out -- the same slice, so the same rows.
func (m *schemaRowsMemo) fingerprint(rows []SchemaRow) uint64 {
	if len(rows) == 0 || len(m.out) != len(rows) || &m.out[0] != &rows[0] {
		return schemaRowsFingerprint(rows)
	}
	if m.fp == 0 {
		m.fp = schemaRowsFingerprint(rows)
	}
	return m.fp
}

// renderSchemaRows renders the catalog's rows and creation sequences. Into
// *rowsInto and *seqsInto when given, stopping there; otherwise it sorts and
// returns them -- from *rendered when given, already rendered.
func (db *DB) renderSchemaRows(rowsInto *[]SchemaRow, seqsInto *[]uint64, rendered *[]SchemaRow) []SchemaRow {
	if rendered != nil {
		return db.sortSchemaRows(*rendered)
	}
	var rows []SchemaRow
	if rowsInto != nil {
		rows = *rowsInto
	} else {
		rows = make([]SchemaRow, 0, len(db.tables)+len(db.indexes)+len(db.views)+len(db.triggers)+len(db.vtabs))
	}
	for _, t := range db.tables {
		// TEMP tables INCLUDED, unlike the file rewrite which must exclude them:
		// a temp table is session-private and never persisted, but it is very much
		// readable -- leaving it out made "SELECT ... FROM temp.t" report "no such
		// table" for a table the same session had just created.
		rows = append(rows, SchemaRow{
			Type: "table", Name: t.name, TblName: t.name, RootPage: t.rootPage,
			SQL: t.sql, Temp: t.isTemp, Rowid: int64(t.schemaSeq), AliasOf: t.aliasOf,
		})
	}
	for _, idx := range db.indexes {
		// AN AUTOMATIC INDEX IS LISTED TOO, with no SQL -- which is exactly what C
		// writes for one (a sqlite_schema row whose sql is NULL). Skipping them made
		// "SELECT type, name, tbl_name, sql FROM sqlite_schema" omit
		// sqlite_autoindex_t1_1 for a table with a UNIQUE column, where C reports it.
		//
		// A WITHOUT ROWID table's PRIMARY KEY index is the exception: C names it but
		// writes no row for it at all (see segment_open.go's own note, and
		// pragmaIndexInfo's withoutRowidAutoPKOwner).
		if idx.sql == "" && idx.isTablePK {
			continue
		}
		rows = append(rows, SchemaRow{
			Type: "index", Name: idx.name, TblName: idx.table, RootPage: 0,
			SQL: idx.sql, Temp: idx.isTemp, Rowid: int64(idx.schemaSeq),
		})
	}
	// VIRTUAL TABLES, as "table" rows with rootpage 0 -- what C writes for one.
	// Missing them made a vtab invisible to every read in its own session: an rtree
	// created, filled and reopened answered "no such table: t" while its three
	// shadow tables sat right there in the file.
	for _, vt := range db.vtabs {
		rows = append(rows, SchemaRow{Type: "table", Name: vt.name, TblName: vt.name,
			RootPage: 0, SQL: vt.sql, Temp: vt.isTemp, Rowid: int64(vt.schemaSeq)})
	}
	for _, v := range db.views {
		rows = append(rows, SchemaRow{Type: "view", Name: v.name, TblName: v.name,
			SQL: v.sql, Temp: v.isTemp, Rowid: int64(v.schemaSeq)})
	}
	for _, g := range db.triggers {
		rows = append(rows, SchemaRow{Type: "trigger", Name: g.name, TblName: g.table,
			SQL: g.sql, Temp: g.isTemp, Rowid: int64(g.schemaSeq)})
	}
	if rowsInto != nil {
		*rowsInto = rows
		*seqsInto = db.appendSchemaSeqs(*seqsInto)
		return nil
	}
	return db.sortSchemaRows(rows)
}

// sortSchemaRows puts rendered rows in creation order.
func (db *DB) sortSchemaRows(rows []SchemaRow) []SchemaRow {
	// ...and then into CREATION order, which is C's: sqlite_schema is read in
	// rowid order and every CREATE appends. Grouped by kind, "SELECT
	// group_concat(name) FROM sqlite_schema" answered "a,b,c,sqlite_autoindex_a_1,bi"
	// where C answers "a,sqlite_autoindex_a_1,b,bi,c".
	//
	// MAIN's rows before TEMP's: each catalog numbers its own rows from 1
	// (nextSchemaSeq), so the two sequences say nothing about each other, and a
	// TEMP object sorted in among main's made a first-match lookup of
	// "main.trial" find the TEMP "trial".
	ranks := catalogRanks(db.appendSchemaSeqs(make([]uint64, 0, len(rows))))
	keys := make([]catalogOrderKey, len(ranks))
	for i, r := range ranks {
		keys[i] = catalogOrderKey{rank: r}
	}
	return sortCatalogRows(rows, keys)
}

// appendSchemaSeqs appends each rendered row's creation sequence, in the order
// renderSchemaRows renders them.
func (db *DB) appendSchemaSeqs(seqs []uint64) []uint64 {
	seqOf := func(temp bool, seq uint64) uint64 {
		if temp {
			return seq | 1<<62
		}
		return seq
	}
	for _, t := range db.tables {
		seqs = append(seqs, seqOf(t.isTemp, t.schemaSeq))
	}
	for _, idx := range db.indexes {
		if idx.sql == "" && idx.isTablePK {
			continue
		}
		seqs = append(seqs, seqOf(idx.isTemp, idx.schemaSeq))
	}
	for _, vt := range db.vtabs {
		seqs = append(seqs, seqOf(vt.isTemp, vt.schemaSeq))
	}
	for _, v := range db.views {
		seqs = append(seqs, seqOf(v.isTemp, v.schemaSeq))
	}
	for _, g := range db.triggers {
		seqs = append(seqs, seqOf(g.isTemp, g.schemaSeq))
	}
	return seqs
}

// Insert, Update and Delete run one statement and return the row count
// (insert_write.go, write_update_delete.go).
//
// Thin on purpose: they exist so a caller that holds a session does not have to
// know which format it has, which is what the engine's own tests were relying on
// when their fixtures moved to this format.
func (n *Session) Insert(sql string) (int, error) { return n.countingExec(sql) }

// Update runs one UPDATE and returns the number of rows it changed.
func (n *Session) Update(sql string) (int, error) { return n.countingExec(sql) }

// Delete runs one DELETE and returns the number of rows it removed.
func (n *Session) Delete(sql string) (int, error) { return n.countingExec(sql) }

// countingExec is the three above: run it, commit if this is autocommit, report
// how many rows it touched.
func (n *Session) countingExec(sql string) (int, error) {
	if n.closed {
		return 0, fmt.Errorf("engine: write session is closed")
	}
	nRows, _, err := n.DB.ExecArgs(sql, nil)
	if err != nil {
		// An OR FAIL halt KEEPS the rows it wrote before the offending one, and in
		// autocommit C commits them and counts them: "UPDATE t SET b=b+10" over a
		// UNIQUE ON CONFLICT FAIL column reports changes()=2 with rows 1 and 2
		// updated. The driver's finishAutocommit already does this; returning 0
		// here and skipping the commit left those rows reported as unchanged and
		// sitting uncommitted in the session. Any other error undid the statement.
		if !ErrorKeepsAutocommitChanges(err) {
			return 0, err
		}
		if _, cerr := n.CommitIfAutocommit(); cerr != nil {
			return int(nRows), cerr
		}
		return int(nRows), err
	}
	if _, cerr := n.CommitIfAutocommit(); cerr != nil {
		return int(nRows), cerr
	}
	return int(nRows), nil
}

// The remaining *DB pass-throughs a caller holding a session needs, delegated
// rather than reached through DB(): the statement forms with arguments, the
// connection-level flags whose getters a test reads back, and the two RETURNING
// entry points.
//
// They are one-liners because the session's job is the STORAGE contract (commit
// by appending a batch, refuse a stale image); what a statement MEANS is the same
// on either format and belongs to *DB.
func (n *Session) ExecReturningArgs(sql string, args []Value) ([]string, [][]Value, error) {
	return n.DB.ExecReturningArgs(sql, args)
}

// InsertArgs, UpdateArgs and DeleteArgs are the bound-parameter forms.
func (n *Session) InsertArgs(sql string, args []Value) (int, error) {
	return n.DB.InsertArgs(sql, args)
}

// UpdateArgs runs one parameterised UPDATE.
func (n *Session) UpdateArgs(sql string, args []Value) (int, error) {
	return n.DB.UpdateArgs(sql, args)
}

// DeleteArgs runs one parameterised DELETE.
func (n *Session) DeleteArgs(sql string, args []Value) (int, error) {
	return n.DB.DeleteArgs(sql, args)
}

// DeferForeignKeys / SetDeferForeignKeys and TrustedSchema are connection state a
// reader answers from, so a caller that sets them on a session must be able to
// read them back.
func (n *Session) DeferForeignKeys() bool     { return n.DB.DeferForeignKeys() }
func (n *Session) SetDeferForeignKeys(v bool) { n.DB.SetDeferForeignKeys(v) }
func (n *Session) TrustedSchema() bool        { return n.DB.TrustedSchema() }
func (n *Session) MarkHeldTransaction()       { n.DB.MarkHeldTransaction() }
func (n *Session) JournalMode() string        { return n.DB.JournalMode() }

// TempPath and SetTempPath are the connection's TEMP database file, delegated so
// a caller that holds a session does not have to reach through DB() for it.
// TempDatabase and SetTempDatabase hand the connection's TEMP database out of
// and into this session (temp_store.go).
func (n *Session) TempDatabase() *TempDatabase     { return n.DB.TempDatabase() }
func (n *Session) SetTempDatabase(t *TempDatabase) { n.DB.SetTempDatabase(t) }

// SnapshotPager is this session's read pager, named as DB.SnapshotPager so a
// caller need not know the format. It is the read path's top-level entry, so it
// deposits the provisional wal-index note QueryArgs resolves
// (resolveWalIndexRead): a read that opens the WAL ("SELECT * FROM
// sqlite_master" under journal_mode=wal) must count, or a later exclusive-mode
// write opens it in heap memory and "PRAGMA locking_mode=normal" answers
// exclusive where C answers normal (wal2.test wal2-7, walnoshm.test).
func (n *Session) SnapshotPager() (*ReadOnlyPager, error) {
	if n.stmtDepth == 0 {
		n.noteWalIndexStatement(mainReadTxnUnknown)
	}
	// ...and corruptSchema's latch refuses the read, as DB.SnapshotPager's own
	// check does: a RESET (or a load) that failed the schema leaves every
	// statement answering "malformed database schema", reads included.
	if cerr := n.schemaCorruptErr(); cerr != nil {
		return nil, cerr
	}
	return n.ReadPager()
}

// ExecReturning runs a write that RETURNS ROWS -- an INSERT/UPDATE/DELETE with a
// RETURNING clause -- and commits it unless a transaction is open.
//
// It is separate from Query because a RETURNING statement is a WRITE: handing it
// to ReadPager's read-only pager fails, which is exactly what happened when the
// driver's query path was pointed at a segment-backed session without this
// ("INSERT ... RETURNING" reached a pager that cannot write).
func (n *Session) ExecReturning(sql string, args []Value) ([]string, [][]Value, error) {
	if n.closed {
		return nil, nil, fmt.Errorf("engine: write session is closed")
	}
	cols, rows, err := n.DB.ExecReturningArgs(sql, args)
	if err != nil {
		return nil, nil, err
	}
	if _, cerr := n.CommitIfAutocommit(); cerr != nil {
		return nil, nil, cerr
	}
	return cols, rows, nil
}

// Query runs a read against this session's current state.
func (n *Session) Query(sql string, args []Value) ([]string, [][]Value, error) {
	rp, err := n.ReadPager()
	if err != nil {
		return nil, nil, err
	}
	defer rp.Close()
	return rp.QueryArgs(sql, args)
}

// ---- the surface a database/sql driver needs from a held session ----
//
// A driver holding ONE session per connection does not have to bridge
// connection state across sessions, which is what the SQLite-format path spends
// a good deal of Conn on: an autocommit statement there opens a throwaway *DB,
// so changes(), total_changes() and last_insert_rowid() have to be seeded into
// it and read back out again. Here there is one session, so the engine's own
// state IS the connection's.

// InTransaction reports whether an explicit BEGIN or SAVEPOINT is open.
//
// It is what tells a driver whether a statement it just ran should be COMMITTED
// (autocommit) or left in memory for a later COMMIT. The engine answers it
// because the engine is what processed the BEGIN.
func (n *Session) InTransaction() bool { return n.HasActiveTransaction() }

// CommitIfAutocommit commits unless an explicit transaction is open -- the
// autocommit rule in one call, so a driver cannot get the order wrong.
func (n *Session) CommitIfAutocommit() (bool, error) {
	if n.InTransaction() {
		return false, nil
	}
	return n.Commit() // Commit compacts; see compactIfWorthIt
}

// compactIfWorthIt folds the log into columnar segments once it exceeds a
// fraction of the file, so the columnar fast paths read blocks instead of
// merging the log at O(delta) per query. On a 20,000-row "count(*) WHERE v < ?":
//
//	whole table in the log      571.6us
//	after the log is folded in   13.2us
//	...and once the session re-reads the file  4.9us
//
// A quarter of the file, with a floor: at threshold == file size the log never
// catches up after one early compaction; a quarter bounds write amplification at
// 4x. The floor stops a small database compacting every commit.
//
// Failure is not propagated: a compaction that cannot run leaves a correct
// database with a longer log. compactionOffForTest holds the delta in place for
// tests.
var compactionOffForTest bool

// compactionThreshold is the delta size compactIfWorthIt rewrites the file
// at: a quarter of the segment file, and never under 1 MiB.
func compactionThreshold(segSize int64) int64 {
	return max(segSize/4, 1<<20)
}

// compactionDueAfter reports whether appending recs would take the delta past
// compactionThreshold, so the compaction after the commit would rewrite the
// file anyway.
func compactionDueAfter(seg fileStamp, deltaSize int64, recs []SegDeltaRecord) bool {
	if !seg.there {
		return false
	}
	return segDeltaBatchBytesExceed(recs, compactionThreshold(seg.size)-deltaSize)
}

// deltaLogicalSize is how much of the delta stamped d holds batches: its size,
// less a written-ahead tail (segment_delta_tail.go), which the compaction
// policy must not count -- it is space, not log. It trusts deltaEnd, which is
// this session's last view: after another writer's append that view is short,
// and a compaction comes a commit later than it might, which costs nothing
// but time.
func (n *Session) deltaLogicalSize(d fileStamp) int64 {
	if !d.there {
		return 0
	}
	if n.deltaEnd >= segDeltaHdrSize && n.deltaEnd < d.size {
		return n.deltaEnd
	}
	return d.size
}

func (n *Session) compactIfWorthIt() {
	if compactionOffForTest {
		return
	}
	// Runs right after this session's own commit, under the same write lock:
	// seenStat is the stamp that commit just took of what it wrote, so the
	// files are not stat'ed a third and fourth time.
	pair := n.seenStat
	st := pair[0]
	if !st.there {
		return
	}
	threshold := compactionThreshold(st.size)
	if n.legacyConcat {
		threshold = 0 // see Session.legacyConcat
	}
	did, cerr := n.compactIfLargerThanAt(pair, threshold)
	if !did || cerr != nil {
		return
	}
	n.legacyConcat = false
	n.changeable = true // this build wrote the file, in its own version
	// The file this session extends was rewritten, so re-read its identity
	// before appending. Otherwise every later delta header names the old
	// file ("segment delta was built for counter 2 pages 1; this file is
	// counter 24971"), replaySegDelta refuses it, and a reopen loses every
	// row committed after the compaction (TestCompactionKeepsTheFastPathFed).
	if rerr := n.refreshPairIdentity(); rerr != nil {
		return
	}
	n.loadedCtr, n.loadedPages = n.endCtr, n.endPages
	n.deltaEnd = segDeltaHdrSize // a written-ahead tail, or no delta at all
	// ...and this session must not treat its OWN compaction as another
	// connection's commit: RefreshIfStale compares the file's stat pair, which a
	// compaction moves, and reopening would throw away a view that is still
	// correct -- compaction preserves content, only the bytes moved.
	n.seenStat = n.pairStamp()
	n.rebase(openSegmentsUnlocked, true) // the commit's write lock is still held
}

// ConnState is sqlite3_changes / sqlite3_total_changes /
// sqlite3_last_insert_rowid, and which of the last two a virtual-table write has
// put out of reach.
func (n *Session) ConnState() (changes, totalChanges, lastInsertRowid int64, totalChangesOpaque, lastRowidOpaque bool) {
	return n.DB.ConnState()
}

// SetConnState restores what ConnState reported -- for a driver that has to seed
// a session, and for tests.
func (n *Session) SetConnState(changes, totalChanges, lastInsertRowid int64, totalChangesOpaque, lastRowidOpaque bool) {
	n.DB.SetConnState(changes, totalChanges, lastInsertRowid, totalChangesOpaque, lastRowidOpaque)
}

// LastInsertRowid is sqlite3_last_insert_rowid() for this session.
func (n *Session) LastInsertRowid() int64 { return n.DB.LastInsertRowid() }

// Path is the segment file this session writes.
func (n *Session) Path() string { return n.segPath }

// OpenOrCreate opens a write session on dbPath, creating an empty
// database there when the file does not exist -- which is what a database/sql
// driver's Open has to do (sql.Open on a path that is not there yet is an empty
// database, not an error).
//
// A file that IS there but is not one of this engine's databases is an ERROR,
// never an implicit conversion; converting is an explicit step.
func OpenOrCreate(dbPath string) (*Session, error) {
	return OpenOrCreateWait(dbPath, BusyTimeout)
}

// OpenOrCreateWait is OpenOrCreate waiting at most wait on another connection's
// lock -- see OpenWriteWait.
func OpenOrCreateWait(dbPath string, wait time.Duration) (*Session, error) {
	fi, err := os.Stat(dbPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		return Create(dbPath)
	}
	if fi.Size() == 0 {
		// A ZERO-LENGTH file is an empty database, exactly as it is for real
		// SQLite -- and it is what a ":memory:" DSN leaves behind
		// (driver/memdb.go's os.CreateTemp) and what a pre-touched path is. Read
		// as a segment file it is "not a segment file", which is a confusing
		// error for the most ordinary case there is.
		return Create(dbPath)
	}
	return OpenWriteWait(dbPath, wait)
}

// ---- FRESHNESS: a held session has to notice another connection's commits ----
//
// A held session keeps the catalog and loaded rows, which makes staleness
// possible: two connections on one file each holding a session did not see each
// other (replication's oplog writer and reader disagreed). So every statement
// checks first, and a session whose file moved is rebuilt: dropped and reopened,
// re-reading the catalog and reloading rows lazily. Rebuilding rather than
// reconciling is deliberate (the file may have gained or dropped tables, or been
// compacted; see engine/session.go). A session inside a transaction is never
// refreshed (isolation).

// fileStamp is a file's size and modification time, or the zero value when it
// does not exist.
type fileStamp struct {
	size  int64
	mtime int64
	there bool
	// next is the delta's 8 bytes at the session's deltaEnd, where another
	// writer's batch would begin (pairStamp); bad is "they could not be read,
	// or deltaEnd is unknown", and a bad stamp never matches. at is the
	// deltaEnd next was read at: the same 8 bytes at another offset say nothing
	// (a reopen stamps before its deltaEnd moves, and two batches of one length
	// begin with the same word).
	next uint64
	at   int64
	bad  bool
}

func stampOf(path string) fileStamp {
	size, mtime, ok := fsstamp.Of(path)
	if !ok {
		return fileStamp{}
	}
	return fileStamp{size: size, mtime: mtime, there: true}
}

// pairStamp is the segment file's stamp and its delta's.
func (n *Session) pairStamp() [2]fileStamp {
	if n.deltaFor != n.segPath || n.deltaPath == "" {
		n.deltaPath, n.deltaFor = segDeltaPath(n.segPath), n.segPath
		n.segStat.release()
		n.deltaStat.release()
	}
	d := n.deltaStat.stamp(n.deltaPath)
	d.at = n.deltaEnd
	if d.there && d.size > n.deltaEnd {
		d.next, d.bad = n.deltaStat.probe(n.deltaPath, n.deltaEnd)
	}
	return [2]fileStamp{n.segStat.stamp(n.segPath), d}
}

// sameStamp reports whether s says nothing has touched the pair since seenStat.
func (n *Session) sameStamp(s [2]fileStamp) bool {
	return s == n.seenStat && !s[1].bad
}

// heldStamp stamps a file through a descriptor held open for the purpose. A
// statement stamps both files several times, and a path stat costs a lookup
// and an allocation (the path's NUL-terminated copy); fstat on a held
// descriptor costs neither. The descriptor is trusted only while its file is
// still linked: renamed over or deleted, it no longer describes the path, and
// the path is stat'ed and the descriptor reopened. A file opened just after
// its path was stat'ed can only be newer than that stamp, so the next check
// reports a change it may not need to -- never misses one.
//
// Only where fsstamp.FileStamps (Linux and macOS): not on Windows, where a held
// handle stops another process renaming or deleting the file.
type heldStamp struct {
	f *os.File
	// fd is f.Fd(), taken once: on js/wasm each Fd() call also resets the
	// descriptor's blocking mode through syscall/js, a round trip per stamp.
	fd uintptr
}

func (h *heldStamp) stamp(path string) fileStamp {
	if h.f != nil {
		if size, mtime, linked, ok := fsstamp.OfFile(h.fd); ok && linked {
			return fileStamp{size: size, mtime: mtime, there: true}
		}
		h.release()
	}
	st := stampOf(path)
	if st.there && fsstamp.FileStamps {
		if h.f, _ = os.Open(path); h.f != nil {
			h.fd = h.f.Fd()
		}
	}
	return st
}

// probe reads the 8 bytes at off -- fewer at the end of the file -- through
// the held descriptor where there is one. bad is true when they could not be
// read or off is not a place a batch can begin.
func (h *heldStamp) probe(path string, off int64) (v uint64, bad bool) {
	if off < segDeltaHdrSize {
		return 0, true
	}
	f := h.f
	if f == nil {
		var err error
		if f, err = os.Open(path); err != nil {
			return 0, true
		}
		defer f.Close()
	}
	var b [8]byte
	if k, err := fsio.ReadAt(f, b[:], off); k == 0 || (err != nil && k < len(b) && !errors.Is(err, io.EOF)) {
		return 0, true
	}
	return binary.LittleEndian.Uint64(b[:]), false
}

func (h *heldStamp) release() {
	if h.f != nil {
		h.f.Close()
		h.f = nil
	}
}

// TakeSchemaMoved reports, once, that a rebuild found the schema cookie moved by
// another connection, which C finds when a statement next verifies it.
func (n *Session) TakeSchemaMoved() bool {
	moved := n.schemaMoved
	n.schemaMoved = false
	return moved
}

// RefreshIfStale rebuilds this session when the file it is reading has moved
// under it. It reports whether a rebuild happened.
//
// TWO CHECKS, cheapest first. A stat of the segment file and its delta answers
// "has anything touched these at all", which is two syscalls and is the answer
// almost every time. Only when that says yes does it read the pair's committed
// state, which replays the delta.
func (n *Session) RefreshIfStale() (bool, error) {
	if n.closed || n.DB == nil {
		return false, nil
	}
	if n.poisoned {
		// Ahead of BOTH guards below, deliberately: a poisoned session's pending
		// changes are exactly what must NOT survive, and a transaction it may still
		// think is open ended when its commit ran. It stays poisoned until a
		// rebuild succeeds.
		if err := n.reopen(true); err != nil {
			return true, err
		}
		n.poisoned = false
		return true, nil
	}
	if n.InTransaction() {
		return false, nil // isolation: a transaction keeps the state it began with
	}
	if (n.modeHeld && n.lockExclusive) || n.txnExclusive {
		// Nobody else can have committed while this session holds EXCLUSIVE, and
		// SegmentFileState's own SHARED lock would block against it (OFD locks
		// conflict across descriptors, even this process's own).
		return false, nil
	}
	if n.HasUncommittedChanges() {
		// Uncommitted work of our own outranks freshness: dropping it would lose a
		// write, and the caller has not asked to commit yet.
		return false, nil
	}
	// THE CHANGE WORD FIRST (segment_change.go): the even value seen at the last
	// full check, still there, means no change has begun since -- no stamp
	// needed. It is read before the stamps, so a change that begins after it
	// moves it and is caught by the next statement.
	word, wordOK := uint64(0), false
	if n.change != nil {
		word, wordOK = n.change.load(), true
		if n.changeSeenOK && word == n.changeSeen {
			return false, nil
		}
	} else {
		word = n.unmappedWord()
	}
	if word&changeExclusive == changeExclusive && (n.mainAccess == nil || n.mainAccess()) {
		if err := n.waitExclusive(); err != nil {
			return false, err
		}
	}
	now := n.pairStamp()
	if n.pubFile {
		// THE PUBLICATION, not the delta's stamp: a commit writes its batch
		// before it syncs and publishes it, so a stamp taken in between already
		// covers a batch this session must not read yet, and nothing changes
		// the files when it is published. The segment file's stamp still
		// catches a file replaced by something else.
		if n.live != nil && now[0] == n.seenStat[0] {
			if n.viewIs(pubLoad(n.live)) {
				n.seenStat = now
				n.noteChangeSeen(word, wordOK)
				return false, nil
			}
		}
		if rerr := n.reopen(false); rerr != nil {
			return true, rerr
		}
		n.noteChangeSeen(word, wordOK && n.change != nil)
		return true, nil
	}
	if n.sameStamp(now) {
		n.noteChangeSeen(word, wordOK)
		return false, nil // nothing has touched either file
	}
	// deltaMoved answers from the bytes past this session's view; only
	// otherwise is the pair's state read.
	var ctr, pages uint32
	moved, known := false, false
	err := withSegmentReadLockWait(n.segPath, n.busyTimeout(), func(lim deltaLimit) error {
		if moved, known = n.deltaMoved(now); known {
			return nil
		}
		var serr error
		ctr, pages, serr = segmentFileStateUnlocked(n.segPath, lim)
		return serr
	})
	if err != nil {
		return false, err
	}
	if (known && !moved || !known && ctr == n.loadedCtr && pages == n.loadedPages) && !n.promotedToPub() {
		// Touched but not MOVED -- our own append, or a stat granularity artefact.
		// Record the stamp so the cheap check answers next time.
		n.seenStat = now
		n.noteChangeSeen(word, wordOK)
		return false, nil
	}
	if rerr := n.reopen(false); rerr != nil {
		return true, rerr
	}
	n.noteChangeSeen(word, wordOK && n.change != nil)
	return true, nil
}

// mapChangeWordLate maps the change word for a session that opened before any
// was written -- the connection that created the database, say -- once its own
// commit has written one.
func (n *Session) mapChangeWordLate() {
	if n.change == nil && n.changeable {
		n.change = mapChangeWord(n.segPath)
	}
}

// noteChangeSeen records the change word read before a full check that found
// the session current, so the next statement can trust it -- only an EVEN one:
// an odd word is a change still in progress, or one whose writer died, and the
// state the check saw may not be its last.
func (n *Session) noteChangeSeen(word uint64, ok bool) {
	n.changeSeen, n.changeSeenOK = word, ok && word&1 == 0
}

// adoptConnSettingsFrom carries a connection's PRAGMA settings from old (the DB
// a refresh replaces) onto db, since C keeps them on the connection, not the
// file; otherwise another connection's commit reset e.g. foreign_keys. The
// driver re-stamps its own copies before each write (openWriteOrCreatePath);
// this list is the same, for engine API callers, and the interrupt flag, which
// the driver sets once. Left out: deferred-FK counters (transaction state; no
// refresh mid-transaction), the schema-corruption verdict (recomputed), the
// TEMP database (adoptTempFrom), and main's journal mode (its WAL half lives in
// the file).
func (db *DB) adoptConnSettingsFrom(old *DB) {
	db.fkEnforce, db.deferFKs = old.fkEnforce, old.deferFKs
	db.caseSensitiveLike = old.caseSensitiveLike
	db.writableSchema = old.writableSchema
	db.recursiveTriggers = old.recursiveTriggers
	db.untrustedSchema = old.untrustedSchema
	db.rtreeConns = old.rtreeConns
	db.vec1Conns = old.vec1Conns
	db.queryOnly = old.queryOnly
	db.confined, db.queryOnlyLocked = old.confined, old.queryOnlyLocked
	db.writeLock = old.writeLock
	db.maxSize = old.maxSize
	db.pragmaState = old.pragmaState
	db.noAutoIndex = old.noAutoIndex
	db.fullColumnNames, db.shortColumnNamesOff = old.fullColumnNames, old.shortColumnNamesOff
	db.lockingDefault, db.lockingMain = old.lockingDefault, old.lockingMain
	db.fts3AutomergeCache = old.fts3AutomergeCache
	db.walAutoCheckpoint = old.walAutoCheckpoint
	db.autoVacuumPendingPlus1 = old.autoVacuumPendingPlus1
	db.secureDelete = old.secureDelete
	db.tempJournalMode, db.tempStore = old.tempJournalMode, old.tempStore
	db.inMemory = old.inMemory
	db.interrupt = old.interrupt
}

// ReopenedHookForTest runs right after a reopen's read of the file, where
// another connection's commit is the race the stamp order closes.
var ReopenedHookForTest func()

// reopen rebuilds the session's read side, catalog and row stores from the file
// as it stands now, keeping this Session's identity so a caller's handle stays
// valid. afterFailedCommit rebuilds the TEMP database from its file too: the
// failed commit ended temp's half of the transaction in memory as well.
func (n *Session) reopen(afterFailedCommit bool) error {
	// THE STAMP BEFORE THE STATE. The cheap freshness check trusts seenStat to
	// describe a file no newer than what this session loaded; stamped AFTER the
	// open, a commit landing in between was in the stamp and not in the rows,
	// and the session served the old state from then on -- every later check
	// saw "nothing touched". The open's own stamp is taken under its lock,
	// before its read, at the delta end that read reached.
	//
	// The open catches this session's delta up where it can (caughtUp) and
	// moves the store indexes over (carryOut, carryIn), so a reopen costs what
	// the file gained. Not after a failed commit: the indexes hold its rows,
	// and a row it put and dropped again leaves no trace to undo.
	var carried []carriedTable
	var tail []deltaBatch
	viewed := false
	fresh, caught, err := openWrite(n.segPath, n.busyTimeout(), n, func(batches []deltaBatch) {
		var rows map[int][]int64
		var segs map[int]bool
		if tail, rows, segs, viewed = n.caughtUpTouched(batches); viewed && !afterFailedCommit {
			carried = n.carryOut(rows, segs)
		}
	})
	if err != nil {
		return err
	}
	if caught && viewed {
		n.carryColumns(fresh, tail)
	}
	if !caught && !afterFailedCommit {
		if rows, segs, ok := n.reopenedTouched(fresh); ok {
			carried = n.carryOut(rows, segs)
		}
	}
	if ReopenedHookForTest != nil {
		ReopenedHookForTest()
	}
	// Connection state is the CALLER's, not the file's, so it survives the rebuild
	// -- changes(), total_changes() and last_insert_rowid() are per connection and
	// another connection's commit must not reset them.
	ch, tot, last, totOpaque, lastOpaque := n.DB.ConnState()
	fresh.DB.SetConnState(ch, tot, last, totOpaque, lastOpaque)
	// ...and so is the TEMP database, which belongs to the connection and not to
	// the file another connection just moved. See adoptTempFrom.
	if afterFailedCommit {
		fresh.adoptTempCommittedFrom(n.DB)
	} else {
		fresh.adoptTempFrom(n.DB)
	}
	// ...and every PRAGMA setting the connection made. See adoptConnSettingsFrom.
	fresh.adoptConnSettingsFrom(n.DB)
	// ...and the statistics this connection loaded, unless the schema moved:
	// C reloads its schema -- and sqlite_stat1 with it -- only when another
	// connection changed the schema cookie, so an ANALYZE elsewhere that merely
	// rewrote the rows changes no plan here.
	if fresh.schemaCookie == n.schemaCookie && n.stat1Loaded {
		fresh.stat1 = n.stat1
	}
	n.schemaMoved = n.schemaMoved || !afterFailedCommit && fresh.schemaCookie != n.schemaCookie
	fresh.carryIn(carried)
	// ...and the compiled reads, which bind no rows; the write programs hold
	// the old session's *tableMeta and stay behind.
	fresh.plans = n.plans

	old := n.src
	n.DB, n.src = fresh.DB, fresh.src
	n.baseCtr, n.basePages = fresh.baseCtr, fresh.basePages
	n.endCtr, n.endPages = fresh.endCtr, fresh.endPages
	n.loadedCtr, n.loadedPages = fresh.loadedCtr, fresh.loadedPages
	n.tableIndex, n.ipkOf = fresh.tableIndex, fresh.ipkOf
	n.appendAt.handTo(&fresh.appendAt)
	n.appendAt = fresh.appendAt
	n.catalogAtLastWrite = fresh.catalogAtLastWrite
	n.committed = fresh.committed
	n.seenStat = fresh.seenStat
	n.deltaEnd = fresh.deltaEnd
	n.pubFile, n.viewPub = fresh.pubFile, fresh.viewPub
	// The rebuilt file may be another version: its own word mapping, or none.
	n.change.close()
	n.change, n.changeSeenOK, n.changeable = fresh.change, false, fresh.changeable
	if old != nil {
		if caught {
			old.detachDelta() // the reopened pager reads it now
		}
		old.Close()
	}
	return nil
}

// pendingRec is one record of a commit queued for the committed view
// (extendCommittedColumns): a put of vals, or a kill.
type pendingRec struct {
	table int32
	kill  bool
	patch bool // the put was a patch (SegDeltaRecord.patch): see applyRecs
	rowid int64
	vals  []Value
}

// colsPendingMax is how many queued records the committed view may lag by,
// about one bulk statement's: past it the view goes stale instead.
const colsPendingMax = 1 << 14

// deferrable reports whether recs can be queued for the committed view: every
// put carries its row (no segment, no row read from a spilled store).
func deferrable(recs []SegDeltaRecord) bool {
	for i := range recs {
		if recs[i].Seg != nil || !recs[i].Kill && recs[i].src != nil {
			return false
		}
	}
	return true
}

// flushColsPending applies the queued records to st, the committed view's
// delta, in the order they were committed.
func (db *DB) flushColsPending(st *segDeltaState) {
	if len(db.colsPending) == 0 {
		return
	}
	recs := make([]SegDeltaRecord, len(db.colsPending))
	for i, p := range db.colsPending {
		recs[i] = SegDeltaRecord{Table: int(p.table), Rowid: p.rowid, Kill: p.kill, Vals: p.vals}
		if p.patch {
			recs[i].patch = []bool{} // marks it a patch for applyRecs; its columns do not matter there
		}
	}
	st.applyRecs(recs)
	db.dropColsPending()
}

// dropColsPending empties the queue, so it holds no row.
func (db *DB) dropColsPending() {
	clear(db.colsPending)
	db.colsPending = db.colsPending[:0]
}

// committedColumns is the COMMITTED-state read handle the columnar fast paths get
// their blocks from, rebuilt on the first call after a commit marked it stale.
//
// nil is a complete answer, not a failure: the fast paths then find no blocks and
// decline, and the scan answers from the live row store. So a file that cannot be
// re-opened costs speed and never correctness.
func (db *DB) committedColumns() *ReadOnlyPager {
	if db.segColumns != nil && !db.segColumnsStale {
		if len(db.colsPending) > 0 && db.segColumns.segs != nil && db.segColumns.segs.delta != nil {
			db.flushColsPending(db.segColumns.segs.delta)
		}
		return db.segColumns
	}
	db.dropColsPending() // the view is read again from the file, which has them
	p, err := openSegmentColumnsUnlocked(db.path)
	if err != nil {
		// Leave whatever is cached alone rather than dropping it: a stale handle
		// is never READ (the rowsWrittenSinceCommit gate is what admits a table),
		// and re-trying the open on the next query is cheaper than declining
		// forever.
		return nil
	}
	if db.segColumns != nil {
		db.segColumns.Close()
	}
	db.segColumns, db.segColumnsStale = p, false
	return p
}

// releaseCommittedColumns closes the columnar read handle, its own mapping of
// the committed file. A closing session must: nothing else does, so every
// closed connection left that mapping -- and the file's disk space, the whole
// database for a ":memory:" one -- behind until the process exited.
func (db *DB) releaseCommittedColumns() {
	db.dropColsPending()
	if db.segColumns != nil {
		db.segColumns.Close()
		db.segColumns = nil
	}
}

// noteCommittedColumnsStale marks the columnar handle for a rebuild. Called by
// every commit, of either kind, because either kind moves what is committed.
func (db *DB) noteCommittedColumnsStale() {
	db.segColumnsStale = true
	db.dropColsPending() // a rebuild reads the file, which has them
	// ...and the catalog-corruption verdict, whose key this is the second half of.
	db.schemaCorruptGen++
}

// cachedSchemaSegment renders the catalog once per schema rather than per
// statement (it was 67% of a held connection's per-statement pager cost). Keyed
// on the catalog itself, never a generation counter: a savepoint rollback once
// restored a schema without moving the guarding counters and "SELECT *" got the
// wrong table's columns (savepoint.test). Segments are immutable, so sharing is
// safe. The writable-schema overlay does not come through here.
func (db *DB) cachedSchemaSegment(rows []SchemaRow) (*segment, error) {
	key := schemaRowsFingerprint(rows)
	if db.schemaSeg != nil && db.schemaSegKey == key {
		schemaSegHits.Add(1)
		return db.schemaSeg, nil
	}
	seg, err := buildSchemaSegment(rows)
	if err != nil {
		return nil, err
	}
	db.schemaSeg, db.schemaSegKey = seg, key
	return seg, nil
}

// schemaSegSeedOffForTest leaves the session's catalog segment unseeded at
// open; schemaSegHits counts the statements served a rendered one, and
// schemaSegBuilds the catalogs rendered.
var (
	schemaSegSeedOffForTest bool
	schemaSegHits           atomic.Int64
	schemaSegBuilds         atomic.Int64
)

// buildSegSource is the read source a statement sees: the live row store behind
// every table, the committed column blocks beside it, and the catalog rendered
// as sqlite_master. Split out of segmentPager so it can be CACHED -- see
// cachedSegSource.
func (db *DB) buildSegSource(rows []SchemaRow, cols *ReadOnlyPager, freeze bool) (*segSource, error) {
	src := &segSource{
		byRoot:  map[uint32][]*segment{},
		tableOf: map[uint32]int{},
		live:    map[uint32]*rowStore{},
		session: db,
		frozen:  freeze,
		// The rows every table this session has not loaded still has; see
		// segSource.frozen.
		frozenSegs: db.segments,
	}
	// The live row store behind each table.
	for _, t := range db.tables {
		// TEMP tables INCLUDED, unlike the file rewrite which must exclude them:
		// a temp table is session-private and never persisted, but it is very much
		// readable -- leaving it out made "SELECT ... FROM temp.t" report "no such
		// table" for a table the same session had just created.
		live := t.rows
		if freeze {
			live = t.rows.clone(t)
		}
		if !t.loaded {
			if src.unloaded == nil {
				src.unloaded = map[uint32]bool{}
			}
			src.unloaded[t.rootPage] = true
		} else {
			src.live[t.rootPage] = live
		}
		// ...and the committed column blocks beside it, for a table this
		// session has not written since its last commit, so the columnar fast
		// paths (count, sum, group, order) have blocks to read for a held
		// connection's reads ("count(*) WHERE v < ?" went from 11.67ms to tens of
		// microseconds; C: 2.16ms). Gated on rowsWrittenSinceCommit, cleared by
		// every commit (clearWrittenSinceCommit) and set by every row write:
		// false means file plus delta are the table's rows; true leaves the
		// table out and the scan reads the live store. live still wins for row
		// reads (scanSegments), so this only adds a capability.
		if !t.rowsWrittenSinceCommit && cols != nil && cols.segs != nil {
			if csegs, have := cols.segs.byRoot[t.rootPage]; have {
				src.byRoot[t.rootPage] = csegs
				if ti, known := cols.segs.tableOf[t.rootPage]; known {
					src.tableOf[t.rootPage] = ti
				}
			}
		}
	}
	// The committed log, so the fast paths' delta merge has something to correct
	// against (segment_delta_merge.go). Only meaningful alongside byRoot above.
	if cols != nil && cols.segs != nil && len(src.tableOf) > 0 {
		src.delta = cols.segs.delta
	}
	// sqlite_master as a table, mirroring the rows above -- see segment_open.go --
	// but MAIN's rows only.
	//
	// A TEMP object is not in main's sqlite_schema in C SQLite; it is in the
	// temp database's own (sqlite_temp_schema, answered by the temp reader --
	// Session.TempPager). Putting every row in this one segment made "SELECT type,
	// name FROM sqlite_schema" list a connection's TEMP view and TEMP trigger as if
	// they were main's, which is a wrong answer about what the database contains.
	//
	// p.schemaRows above keeps them, with Temp set: that list is what the RESOLVER
	// walks, and it has to see every object this session can name.
	mainRows := make([]SchemaRow, 0, len(rows))
	for _, r := range rows {
		if !r.Temp {
			mainRows = append(mainRows, r)
		}
	}
	src.byRoot[schemaRootPage] = []*segment{}
	// AND THE OVERLAY, when a direct sqlite_schema write is outstanding: the rows
	// a SCAN of sqlite_master reads are the EDITED ones, exactly as C's are once
	// the statement has written them into the b-tree. p.schemaRows above keeps the
	// PRE-edit list on purpose, so table resolution keeps running on the schema
	// this session still holds -- the same split stampPager's
	// writableSchemaCleanRows makes (writer.go). Without it
	// "SELECT name FROM sqlite_master WHERE sql LIKE '%collate%'" answered zero
	// rows right after the UPDATE that put that text there (parser1.test#0).
	//
	// From the overlay's RAW VALUES rather than through SchemaRow, which cannot
	// carry a NULL in type/name/tbl_name -- see buildSchemaSegmentFromValues.
	if db.writableSchemaEditsActive() {
		crows := db.wsCatalogWithOverlay()
		rowids := make([]uint64, 0, len(crows))
		stored := make([][]Value, 0, len(crows))
		// Each row under its own rowid, and a row the session INSERTed (rowid 0)
		// under max+1 -- OP_NewRowid on the schema b-tree, as C gives it.
		var top int64
		for _, r := range crows {
			rid := r.rowid
			if rid <= top {
				rid = top + 1
			}
			top = rid
			rowids = append(rowids, uint64(rid))
			stored = append(stored, r.vals)
		}
		if len(stored) > 0 {
			seg, serr := buildSchemaSegmentFromValues(rowids, stored)
			if serr != nil {
				return nil, serr
			}
			src.byRoot[schemaRootPage] = []*segment{seg}
		}
	} else if len(mainRows) > 0 {
		seg, serr := db.cachedSchemaSegment(mainRows)
		if serr != nil {
			return nil, serr
		}
		src.byRoot[schemaRootPage] = []*segment{seg}
	}
	return src, nil
}

// cachedSegSource builds the segSource once per distinct input rather than per
// statement (its rootPage-keyed maps cost 851 bytes and 8 allocations each). A
// segSource is immutable once built (byRoot, tableOf and live are written only in
// constructors), so statements can share one; liveRows loading a table on first
// touch drops the source from this cache.
//
// The key is the input set: each table's root page, live store identity and
// written-since-commit flag, the committed-block handle, whether a sqlite_schema
// edit is outstanding, and the catalog fingerprint. A counter-keyed cache once
// answered savepoint.test's "SELECT *" with the wrong column count.
//
// Not for freeze: a frozen source clones row stores on purpose.
func (db *DB) cachedSegSource(rows []SchemaRow, cols *ReadOnlyPager, freeze bool, schemaFP uint64) (*segSource, error) {
	if freeze {
		return db.buildSegSource(rows, cols, freeze)
	}
	const prime64 = 1099511628211
	h := schemaFP
	mix := func(v uint64) { h ^= v; h *= prime64 }
	for _, t := range db.tables {
		mix(uint64(t.rootPage))
		mix(uint64(uintptr(unsafe.Pointer(t.rows))))
		if t.rowsWrittenSinceCommit {
			mix(1)
		}
	}
	mix(uint64(uintptr(unsafe.Pointer(cols))))
	if cols != nil {
		mix(uint64(uintptr(unsafe.Pointer(cols.segs))))
	}
	if db.writableSchemaEditsActive() {
		// The overlay's CONTENT is not hashed -- an outstanding direct
		// sqlite_schema edit simply refuses the cache, which is the shape this
		// takes maybe once in a corpus.
		return db.buildSegSource(rows, cols, freeze)
	}
	if db.segSrcCache != nil && db.segSrcKey == h {
		return db.segSrcCache, nil
	}
	src, err := db.buildSegSource(rows, cols, freeze)
	if err != nil {
		return nil, err
	}
	db.segSrcCache, db.segSrcKey = src, h
	return src, nil
}

// withCommitLock is withSegmentWriteLockWait on a lock file this session keeps
// open, so a commit costs the lock and its release rather than an open, the
// runtime's poller registration, the lock, the release and a close. The path is
// checked against the file the descriptor was opened on, so a lock file
// replaced underneath is reopened rather than locked stale.
func (n *Session) withCommitLock(fn func() error) error {
	if n.commitLock != nil {
		// Through the held descriptor when the platform can (no path, no
		// allocation): still linked means the path still names it.
		if _, _, linked, ok := fsstamp.OfFile(n.commitLock.Fd()); ok {
			if !linked {
				n.releaseCommitLock()
			}
		} else if fi, err := os.Stat(n.segPath + segmentLockSuffix); err != nil || !os.SameFile(fi, n.commitLockFI) {
			n.releaseCommitLock()
		}
	}
	if n.commitLock == nil {
		f, oerr := openSegmentLockFile(n.segPath)
		if oerr != nil {
			return oerr
		}
		ofi, serr := f.Stat()
		if serr != nil {
			f.Close()
			return serr
		}
		n.commitLock, n.commitLockFI = f, ofi
	}
	// Under the publication the writer byte alone: readers go on reading the
	// last published state while the commit syncs.
	start, length := int64(segStateByte), int64(2)
	if n.pubFile {
		start, length = segReservedByte, 1
	}
	if lerr := acquireLock(n.commitLock, start, length, true, n.busyTimeout()); lerr != nil {
		return segmentLockBusy(lerr, "write")
	}
	defer releaseLock(n.commitLock, start, length)
	n.commitF, n.commitPinned = n.commitLock, !n.pubFile
	return fn()
}

// withLockingModeCommit commits under the engine-direct locking-mode lock
// (holdLockingModeLock) on a file under the publication: the writer byte is
// taken on that descriptor, so two such connections never commit at once, and
// its held publication byte is given back meanwhile, so the commit's own
// publication does not wait on it.
func (n *Session) withLockingModeCommit(fn func() error) error {
	f := n.segLockFile
	if err := acquireLock(f, segReservedByte, 1, true, n.busyTimeout()); err != nil {
		return segmentLockBusy(err, "write")
	}
	releaseLock(f, segPubByte, 1)
	n.commitF, n.commitPinned = f, false
	err := fn()
	if lerr := acquireLock(f, segPubByte, 1, false, n.busyTimeout()); lerr != nil && err == nil {
		err = segmentLockBusy(lerr, "read")
	}
	releaseLock(f, segReservedByte, 1)
	return err
}

// installPin runs install, a replacement's swap of the files, holding the
// state byte exclusive on the commit's lock file -- for install alone when the
// commit does not hold it already, so the replacement files are prepared and
// synced while readers read on. wait bounds the wait for readers to finish.
//
// readers says a commit rides on the install. Under the publication its
// readers hold the pin only while they read the files, so they are waited
// for whatever the session's timeout, and wait governs only a
// locking_mode=exclusive connection, which holds the publication byte shared
// besides the pin and refuses the commit, as C's SHARED does, before the pin
// is waited for.
func (n *Session) installPin(wait time.Duration, readers bool) func(install func() error) error {
	return func(install func() error) error {
		f := n.commitF
		if n.commitPinned || f == nil {
			return install()
		}
		shared := f == n.segLockFile // locking mode's SHARED, given back after
		pinWait := wait
		if readers && n.pubFile && !shared {
			if _, err := pubLoadAs(f, true, wait); err != nil {
				return err
			}
			pinWait = max(wait, BusyTimeout)
		}
		if shared {
			releaseLock(f, segStateByte, 1)
		}
		if err := acquireLock(f, segStateByte, 1, true, pinWait); err != nil {
			if shared {
				acquireLock(f, segStateByte, 1, false, n.busyTimeout())
			}
			return segmentLockBusy(err, "write")
		}
		err := install()
		releaseLock(f, segStateByte, 1)
		if shared {
			if lerr := acquireLock(f, segStateByte, 1, false, n.busyTimeout()); lerr != nil && err == nil {
				err = segmentLockBusy(lerr, "read")
			}
		}
		return err
	}
}

// replaceFiles runs install, which renames a segment file the session wrote
// over its own, under exclusive ownership (installPin), publishes that file
// alone (pubReplaceAlone), and takes that publication as the session's view.
// wait and readers are installPin's.
func (n *Session) replaceFiles(wait time.Duration, readers bool, install func() error) error {
	return n.installPin(wait, readers)(func() error {
		lf := n.commitF
		if lf == nil {
			f, err := openSegmentLockFile(n.segPath)
			if err != nil {
				return err
			}
			defer f.Close()
			lf = f
		}
		if err := pubReplaceAlone(n.segPath, lf, install); err != nil {
			return err
		}
		v, _, _, err := segHead(n.segPath)
		if err != nil {
			return err
		}
		n.pubFile = v >= segPubVersion
		n.viewPub, _ = readPub(lf)
		return nil
	})
}

// pubMoved reports whether the publication is no longer the one this
// session's rows are at: another connection committed, or replaced the files.
// Under the writer byte. excl reads it with the publication byte exclusive,
// for a caller about to write: a connection holding it for
// locking_mode=exclusive refuses the write then, before anything is written,
// as C's SHARED lock refuses a writer's EXCLUSIVE.
func (n *Session) pubMoved(excl bool) (bool, error) {
	if !n.pubFile {
		return false, nil
	}
	lf := n.commitF
	if lf == nil {
		lf = n.lockFile
	}
	if lf == nil {
		f, err := openSegmentLockFile(n.segPath)
		if err != nil {
			return false, err
		}
		defer f.Close()
		lf = f
	}
	lim, err := pubLoadAs(lf, excl, n.busyTimeout())
	if err != nil {
		return false, err
	}
	return !n.viewIs(lim), nil
}

// releaseLive gives back the session's share of the publication's lifetime.
func (n *Session) releaseLive() {
	if n.live != nil {
		n.live.Close()
		n.live = nil
	}
}

// releaseCommitLock closes the commit lock file, if this session holds one.
func (n *Session) releaseCommitLock() {
	if n.commitLock != nil {
		n.commitLock.Close()
		n.commitLock, n.commitLockFI = nil, nil
	}
}

// holdDirSynced opens the delta again as dirKept when a commit made its
// directory entry durable through the held descriptor.
func (n *Session) holdDirSynced() {
	if !dirSyncs || !n.keepDirSynced || n.appendAt.dirSynced == nil {
		return
	}
	h, err := os.Open(segDeltaPath(n.segPath))
	if err != nil {
		return
	}
	if !sameOpenFile(h, n.appendAt.dirSynced) {
		h.Close()
		return
	}
	n.dirKept = h
}
