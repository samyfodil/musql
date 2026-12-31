// This file implements VACUUM and REINDEX.
//
// REINDEX is a no-op here: indexes store no entries on this format (their
// answers derive from the rows), so there is nothing to rebuild. Its parsing
// must still accept exactly C's forms, since accepting one C rejects would be
// a wrong answer:
//   - bare "REINDEX";
//   - "REINDEX <collation>" for BINARY/NOCASE/RTRIM, or "REINDEX expressions"
//     (a bare name is tried as these first, then as an object);
//   - "REINDEX <table-index-view-or-vtab>" existing in any database;
//   - "REINDEX <schema>.<object>" existing in that schema only.
//
// Otherwise: "unable to identify the object to be reindexed", or "unknown
// database <name>" for an unknown qualifier.
//
// VACUUM's one observable effect is renumbering rowids: a table's rowids
// become 1..N (ascending old rowid, signed) iff it is a rowid table with no
// INTEGER PRIMARY KEY and no index of any kind. Any index makes C keep the
// rowids. Since that means there is never an index to fix up, rekeying the row
// store is the whole operation.
//
// "VACUUM INTO 'file'" is a separate statement that does not renumber rowids
// (execVacuumInto).
//
// VACUUM inside a transaction is "cannot VACUUM from within a transaction";
// a name that is no database is "unknown database <name>", which C reports when
// it prepares the statement, so it wins over the transaction. "VACUUM temp" is
// accepted as a no-op.
package engine

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// isVacuumReindexSchemaName reports whether name is one of the two schema
// names VACUUM and a qualified REINDEX accept -- "main" and "temp" are always
// valid schema names in C SQLite regardless of ATTACH/TEMP state.
func isVacuumReindexSchemaName(name string) bool {
	return equalFoldName(name, "main") || equalFoldName(name, "temp")
}

// isReindexCollationName reports whether name (case-insensitively) is one of
// C SQLite's three built-in collating sequences. A bare "REINDEX <name>"
// resolves name as a collation before trying it as a table/index, and these
// are the only collations the oracle (and this engine) has, so any other bare
// name must resolve to an existing object or be rejected.
func isReindexCollationName(name string) bool {
	switch strings.ToUpper(name) {
	case "BINARY", "NOCASE", "RTRIM":
		return true
	}
	return false
}

// IsReindexKeyword reports whether a bare REINDEX name selects indexes in every
// database by what they hold, before any object of that name: a collation, or
// "expressions" (sqlite3Reindex).
func IsReindexKeyword(name string) bool {
	return isReindexCollationName(name) || equalFoldName(name, "expressions")
}

// execReindex parses and "executes" (validates, then does nothing -- see this
// file's package doc comment) a single REINDEX statement. A table, view,
// virtual table or index is found as ANALYZE finds one (analyzeTargetScope); a
// view or virtual table has nothing to rebuild.
func (db *DB) execReindex(sqlText string) error {
	m, err := parseMaintenance(sqlText, "REINDEX")
	if err != nil {
		return err
	}
	if m.name.Start == m.name.End {
		// Bare "REINDEX": rebuild every index -- a no-op here.
		db.reindexDatabases("")
		return nil
	}
	name := nameText(m.name)
	unidentified := fmt.Errorf("engine: unable to identify the object to be reindexed")
	if m.schema.Start != m.schema.End {
		q := nameText(m.schema)
		scope, ok := scopeOfQualifier(q)
		if !ok || q == "" {
			ad := db.attachedNamed(q)
			if ad == nil {
				return fmt.Errorf("engine: unknown database %s", sqlText[m.schema.Start:m.schema.End])
			}
			return db.reindexAttached(ad.name, name)
		}
		// Strict: C rejects "REINDEX main.<temp object>" and "REINDEX
		// temp.<main object>".
		if _, ok := db.analyzeTargetScope(scope, name); !ok {
			return unidentified
		}
		db.reindexVerify(db.reindexedByName(scope, name))
		return nil
	}
	// A bare name is a collation FIRST ("REINDEX main.NOCASE" is rejected,
	// "REINDEX NOCASE" is not), then an object in any database.
	if IsReindexKeyword(name) {
		db.reindexDatabases(name)
		return nil
	}
	if q, ok := db.attachedObjectOwner(name, []string{"table", "view"}, []string{"index"}); ok {
		return db.reindexAttached(q, name)
	}
	if _, ok := db.analyzeTargetScope(scopeAny, name); !ok {
		return unidentified
	}
	db.reindexVerify(db.reindexedByName(scopeAny, name))
	return nil
}

// reindexAttached is REINDEX of an object in ATTACHed database q.
func (db *DB) reindexAttached(q, name string) error {
	w, err := db.attachedWriteSession(q)
	if err != nil {
		return err
	}
	if _, ok := w.analyzeTargetScope(scopeMain, name); !ok {
		return fmt.Errorf("engine: unable to identify the object to be reindexed")
	}
	db.trace().verifyMaybe(nil, q)
	return nil
}

// ReindexNamesEveryDatabase reports a REINDEX that selects indexes by what they
// hold, in every database: a bare one, or one naming a collation or
// "expressions".
func ReindexNamesEveryDatabase(sqlText string) bool {
	m, err := parseMaintenance(sqlText, "REINDEX")
	return err == nil && m.schema.Start == m.schema.End && (m.name.Start == m.name.End || IsReindexKeyword(nameText(m.name)))
}

// ReindexWrites reports whether a REINDEX begins a write on this session's own
// database, and on TEMP: C does for each database holding an index it rebuilds
// (sqlite3Reindex).
func (db *DB) ReindexWrites(sqlText string) (own, temp bool) {
	m, err := parseMaintenance(sqlText, "REINDEX")
	if err != nil {
		return false, false
	}
	name := nameText(m.name)
	if m.schema.Start == m.schema.End {
		switch {
		case m.name.Start == m.name.End:
			return db.reindexedByContent("")
		case IsReindexKeyword(name):
			return db.reindexedByContent(name)
		}
		return db.reindexedByName(scopeAny, name)
	}
	scope, ok := scopeOfQualifier(nameText(m.schema))
	if !ok {
		return false, false
	}
	return db.reindexedByName(scope, name)
}

// reindexedByContent is which of main and TEMP hold an index "REINDEX what"
// rebuilds: every one for "", those on an expression for "expressions", else
// those using that collation. An attached database's are not in this catalog.
func (db *DB) reindexedByContent(what string) (own, temp bool) {
	for _, ix := range db.indexes {
		var match bool
		switch {
		case what == "":
			match = true
		case equalFoldName(what, "expressions"):
			match = slices.ContainsFunc(ix.keys, func(k indexKey) bool { return k.expr != nil })
		default:
			match = indexUsesCollation(ix, what)
		}
		if match {
			own, temp = own || !ix.isTemp, temp || ix.isTemp
		}
	}
	return own, temp
}

// reindexedByName is reindexedByContent for a table or index name: a table's
// when it has an index, and an index of that name too, which may be in the
// other catalog (sqlite3Reindex looks up both).
func (db *DB) reindexedByName(scope schemaScope, name string) (own, temp bool) {
	if t := db.findTableMetaIn(scope, name); t != nil && slices.ContainsFunc(db.indexes, func(ix *indexMeta) bool { return ix.isTemp == t.isTemp && equalFoldName(ix.table, t.name) }) {
		own, temp = !t.isTemp, t.isTemp
	}
	if ix := db.findIndexMetaIn(scope, name); ix != nil {
		own, temp = own || !ix.isTemp, temp || ix.isTemp
	}
	return own, temp
}

// reindexVerify records the databases a REINDEX writes.
func (db *DB) reindexVerify(own, temp bool) {
	if own {
		db.trace().verify(nil, db.cookieName())
	}
	if temp {
		db.trace().verify(nil, "temp")
	}
}

// reindexDatabases is reindexDatabases (build.c).
func (db *DB) reindexDatabases(what string) {
	if db.trace() == nil {
		return
	}
	db.reindexVerify(db.reindexedByContent(what))
	db.trace().verifyMaybe(nil, db.trace().attached()...)
}

// indexUsesCollation is collationMatch (build.c): a column of ix, not an
// expression, compares with coll.
func indexUsesCollation(ix *indexMeta, coll string) bool {
	if ix.exprOrPartial {
		return slices.ContainsFunc(ix.keys, func(k indexKey) bool { return k.expr == nil && equalFoldName(effectiveCollation(k.collation), coll) })
	}
	return slices.ContainsFunc(ix.colCollation, func(c string) bool { return equalFoldName(c, coll) })
}

// parseVacuumHead consumes "VACUUM [schema] [INTO]": the schema name, its
// spelling as written (what C's error quotes) and whether INTO follows. The
// name is C's "nm", so 'aux' names a database as "aux" does.
func parseVacuumHead(p *parser) (schema, written string, into bool, ok bool) {
	if !p.consumeKeyword("VACUUM") {
		return "", "", false, false
	}
	isInto := func(t token) bool { return t.kind == tkIdent && !t.quoted && equalFoldName(t.text, "INTO") }
	if t := p.peek(); (t.kind == tkIdent && !isInto(t)) || t.kind == tkString {
		p.next()
		schema = t.text
		if t.kind == tkString {
			schema = t.str
		}
		written = p.src[t.Start:t.End]
	}
	if isInto(p.peek()) {
		p.next()
		into = true
	}
	return schema, written, into, true
}

// VacuumInPlaceSchema returns the database a "VACUUM <schema>" (no INTO)
// names. The driver uses it to run the statement on that database's session.
func VacuumInPlaceSchema(sqlText string) (schema string, ok bool) {
	toks, err := lex(sqlText)
	if err != nil {
		return "", false
	}
	schema, _, into, ok := parseVacuumHead(newParser(sqlText, toks))
	return schema, ok && !into && schema != ""
}

// vacuumSchema resolves VACUUM's schema name. self is this session's own
// database (main, temp, or the name an attachment's session answers to);
// otherwise path is the attached database's file.
func (db *DB) vacuumSchema(name string) (self bool, path string, ok bool) {
	if name == "" || isVacuumReindexSchemaName(name) || equalFoldName(name, localSchemaOr(db.localSchema)) {
		return true, "", true
	}
	if ad := db.attachedNamed(name); ad != nil {
		return false, ad.path, true
	}
	fold := r33sFoldIdent(name)
	for _, a := range db.attachedReaders {
		if a.name == fold {
			return false, a.path, true
		}
	}
	return false, "", false
}

// execVacuum parses and executes a single VACUUM statement. In place, it
// renumbers the rowids of every eligible table exactly as C SQLite's VACUUM
// does and rewrites the file.
func (db *DB) execVacuum(sqlText string, params []Value) error {
	toks, err := lex(sqlText)
	if err != nil {
		return err
	}
	p := newParser(sqlText, toks)
	schema, written, into, ok := parseVacuumHead(p)
	if !ok {
		return fmt.Errorf("engine: VACUUM: expected VACUUM, got %q", p.tokenDesc(p.peek()))
	}
	// "VACUUM [schema] INTO <expr>" writes a separate database copy -- see
	// execVacuumInto, which owns every rule that form has of its own.
	if into {
		return db.execVacuumInto(p, schema, written, params)
	}
	if err := expectDropTrailer(p, "engine: VACUUM"); err != nil {
		return err
	}
	// Prepare-time in C (sqlite3TwoPartName), so ahead of the transaction check.
	self, _, known := db.vacuumSchema(schema)
	if !known {
		return fmt.Errorf("engine: unknown database %s", written)
	}
	// inTransaction() rather than txActive alone: a transaction a DRIVER holds
	// open across statements is as much an open transaction.
	if db.inTransaction() {
		return fmt.Errorf("engine: cannot VACUUM from within a transaction")
	}
	if !self {
		if ad := db.attachedNamed(schema); ad != nil {
			db.resetSchemas()
			return db.execVacuumAttached(ad)
		}
		// An attachment the driver wired on as a reader: the driver runs this
		// statement on that database's own session instead.
		return fmt.Errorf("%w: VACUUM %s on another database's session", errVDBEUnsupported, written)
	}
	// "VACUUM temp": there is nothing of the temp database's to compact.
	if equalFoldName(schema, "temp") {
		return nil
	}
	db.resetSchemas() // sqlite3RunVacuum's end, however it went
	// VACUUM is where C applies a "PRAGMA auto_vacuum = MODE" it had silently
	// ignored, in both directions:
	//
	//	CREATE TABLE t(a); INSERT...; PRAGMA auto_vacuum=1  -> 0, page_count 2
	//	                                            VACUUM  -> 1, page_count 3
	//	PRAGMA auto_vacuum=2; CREATE TABLE t(a); ...=0      -> 2
	//	                                            VACUUM  -> 0, page_count 2
	//
	// See DB.autoVacuumPendingPlus1.
	if db.autoVacuumPendingPlus1 != 0 {
		db.autoVacuum = db.autoVacuumPendingPlus1 - 1
	}
	return db.vacuumInPlace()
}

// vacuumInPlace is VACUUM of this session's own database. It is the file
// rewrite: C re-lays the database from its logical content (vacuum.c:209-212),
// and Session.rewriteFile does the same -- one segment per table, no delta. The
// statement records the request and the next commit performs it (in autocommit,
// its own), which keeps a rename from happening under a live read.
func (db *DB) vacuumInPlace() error {
	// Rowids are renumbered first (vacuumRenumberTable), since a rewrite keeps
	// rows under their existing keys: "DELETE FROM t4 WHERE x='y'; VACUUM;
	// SELECT rowid, x FROM t4" must answer rowid 2 (e_vacuum.test#1).
	if err := db.vacuumRenumberMainSchema(); err != nil {
		return err
	}
	db.vacuumRenumberSchemaRowids()
	// A VACUUM is where a "PRAGMA page_size=N" on an existing database takes
	// effect (vacuum.c:209-212, db->nextPagesize); the page size is a catalog
	// field the rewrite writes. A database in WAL mode keeps its size, and the
	// request is dropped (vacuum.c:273-278).
	if db.inWALMode() {
		db.pageSizeRequest = 0
	} else {
		db.pageSize = db.vacuumIntoPageSize()
	}
	db.segmentVacuumPending = true
	// The schema cookie moves by one (vacuum.c:359).
	db.bumpSchema(false)
	return nil
}

func (db *DB) execVacuumAttached(ad *attachedDB) error {
	// forWrite=true: a "VACUUM <attached>" always genuinely compacts the
	// attachment's own file -- see attachedWriteSessionFor's doc comment.
	w, err := db.attachedWriteSessionFor(ad.name, true)
	if err != nil {
		return err
	}
	// "VACUUM <attached>" always genuinely compacts and renumbers that
	// database's own file -- see attachedDB.wroteData's own doc comment.
	ad.wroteData = true
	// The connection's own deferred requests apply to whichever database is
	// vacuumed.
	if db.autoVacuumPendingPlus1 != 0 {
		w.autoVacuum = db.autoVacuumPendingPlus1 - 1
	}
	if db.pageSizeRequest != 0 {
		w.pageSizeRequest = db.pageSizeRequest
	}
	if err := w.vacuumInPlace(); err != nil {
		ad.discardWrite()
		return err
	}
	if w.inWALMode() {
		db.pageSizeRequest = 0 // the connection's request; see vacuumInPlace
	}

	// Committed through the Session that owns w, like every attached write
	// (closeWrite): w.Close alone is the SQLite-format commit, which on a
	// segment session takes the lock ladder on a file it never opened.
	if cerr := ad.closeWrite(); cerr != nil {
		return fmt.Errorf("engine: VACUUM %s: %w", ad.name, cerr)
	}
	// The attachment's READ pager is a snapshot from before this write;
	// reopen it from the just-flushed file, the same way
	// rollbackTxnAttachedWrites does after discarding a session.
	rp, oerr := openAttachedRead(ad.path)
	if oerr != nil {
		return fmt.Errorf("engine: VACUUM %s: reopening after vacuum: %w", ad.name, oerr)
	}
	rp.SetLocalSchema(ad.name)
	if ad.pager != nil {
		ad.pager.Close()
	}
	ad.pager = rp
	db.refreshAttachedReaders()
	return nil
}

// execVacuumInto runs "VACUUM [schema] INTO '<file>'": it writes a compacted
// copy of this database to <file> and leaves the source alone. The parser is
// positioned just past INTO.
//
// VACUUM INTO does not renumber table rowids:
//
//	CREATE TABLE r(a); INSERT INTO r VALUES('x'),('y'),('z'),('w')
//	DELETE FROM r WHERE a IN ('y','z')      -> rowids 1,4
//	VACUUM INTO 'copy.db'; SELECT rowid FROM copy.r  -> 1,4   (PRESERVED)
//	VACUUM;                SELECT rowid FROM r       -> 1,2   (RENUMBERED)
//
// The catalog's rowids are renumbered, since C rebuilds the copy by re-running
// each CREATE (vacuumIntoContents). The copy is what a file rewrite writes
// (segmentFileContents), sent to the target. Its schema cookie is the
// source's plus one (vacuum.c aCopy[]) and the source's does not move.
//
// Errors, in C's order (the qualifier resolves at prepare time, then the
// transaction check, then the target):
//
//	VACUUM nosuch INTO ...        "unknown database nosuch"
//	BEGIN; VACUUM INTO <anything> "cannot VACUUM from within a transaction"
//	                              (including a target that is NULL, or a file
//	                              that already exists)
//	target is a non-empty database   "output file already exists"
//	target is a non-empty non-database "file is not a database"
//	target is a ZERO-LENGTH file  accepted, and overwritten
//	target is this database        "output file already exists" (it exists)
//	target is NULL or a number    "non-text filename"
//	a relative path               resolved against the process directory
//
// ':memory:' and '' are a real no-op: VACUUM INTO commits into a private
// btree (vacuum.c:226, 382) that is never copied back (the copy is gated on
// pOut==0, vacuum.c:378-379) and is closed at end_of_vacuum (vacuum.c:417).
// db->flags, nChange and nTotalChange are saved and restored (vacuum.c:193,
// 195, 401-403) and lastRowid is untouched, so nothing is observable.
//
// Declined:
//
//   - "VACUUM temp INTO 'f'": C reports success and writes no file.
//   - a deferred "PRAGMA auto_vacuum = MODE": C applies it to the copy only;
//     this engine applies a pending mode at VACUUM only. (A pending page_size
//     is honoured; see notePageSizeRequest.)
func (db *DB) execVacuumInto(p *parser, schema, written string, params []Value) error {
	if db.confined {
		return ErrConfined
	}
	target, terr := p.parseExpr()
	if terr != nil {
		return terr
	}
	if err := expectDropTrailer(p, "engine: VACUUM INTO"); err != nil {
		return err
	}
	// Prepare-time in C SQLite, so it wins over everything below.
	self, srcPath, known := db.vacuumSchema(schema)
	if !known {
		return fmt.Errorf("engine: unknown database %s", written)
	}
	if db.inTransaction() { // see execVacuum for why it is not txActive alone
		return fmt.Errorf("engine: cannot VACUUM from within a transaction")
	}
	if equalFoldName(schema, "temp") {
		return fmt.Errorf("%w: VACUUM temp INTO (C SQLite reports success and writes no file at all, even with a populated temp table present)", errVDBEUnsupported)
	}
	db.resetSchemas() // VACUUM INTO ends the same way
	// Resolve the target before evaluating it, under the zeroed NameContext
	// sqlite3Vacuum gives it (vacuum.c:128, "    if( pInto &&
	// sqlite3ResolveSelfReference(pParse,0,0,pInto,0)==0 ){"), so an aggregate
	// or window call is "misuse of ... function": "VACUUM INTO min('mn.db')"
	// must not write mn.db. See requireZeroedNameContext.
	//
	// Below the temp check, as in C (the resolve is inside "if( iDb!=1 )",
	// vacuum.c:126). One ordering difference stands: C's transaction check
	// is a runtime one in OP_Vacuum, so "BEGIN; VACUUM INTO min('x.db')" is
	// the misuse error there and the transaction error here. Both reject.
	if err := requireZeroedNameContext(target); err != nil {
		return err
	}
	// vacuum.c:177-183: the target is evaluated and must have type
	// SQLITE_TEXT -- a strict type check, so a number is refused -- after the
	// transaction and schema checks. pager is needed because the target may
	// be a scalar subquery ("VACUUM INTO (SELECT name FROM t2)"). It is
	// compiled (selectExprValue), as C codes it into a register for
	// OP_Vacuum (vacuum.c:130, 132).
	pager, perr := db.SnapshotPager()
	if perr != nil {
		return perr
	}
	tv, everr := pager.selectExprValueIn(target, nil, params)
	if everr != nil {
		return everr
	}
	if tv.Typ != Text {
		return fmt.Errorf("engine: non-text filename")
	}
	path := cString(string(tv.S))
	if path == "" || path == ":memory:" {
		// A private, discarded copy (see the function comment), so the other
		// target rules do not apply. Case-sensitive on purpose: btree.c:2556
		// recognizes ":memory:" with a plain strcmp, so ":MEMORY:" is an
		// ordinary file name and C writes a real file by that name.
		return nil
	}
	if err := vacuumIntoTargetUsable(path); err != nil {
		return err
	}
	src := db
	if !self {
		attached, done, serr := db.vacuumSource(schema, srcPath)
		if serr != nil {
			return fmt.Errorf("engine: VACUUM %s: %w", written, serr)
		}
		defer done()
		src = attached
	}

	// ON THE SEGMENT FORMAT the copy is a segment file, written from the same
	// contents a rewrite writes (segmentFileContents) -- which is what VACUUM
	// INTO means: this database's logical content, re-laid, somewhere else.
	w, werr := newSegFileWriter(filepath.Dir(path))
	if werr != nil {
		return werr
	}
	defer w.discard()
	tables, cat, berr := src.vacuumIntoContents(w)
	if berr != nil {
		return berr
	}
	// ...but the copy's header fields are the COPY's, not this database's. A
	// deferred page_size and auto_vacuum request sizes it (vacuum.c:281-282,
	// :290 -- the WAL guard at :275 applies only when pOut==0), and it is a
	// fresh file in the default rollback mode: vacuum.c never carries the
	// journal mode across, so C's copy of a wal database answers "delete".
	cat.PageSize = src.vacuumIntoPageSize()
	cat.AutoVacuumPlus1 = uint32(src.vacuumIntoAutoVacuum()) + 1
	cat.JournalWAL = 0
	// "Add one to the old schema cookie" (vacuum.c:359), so a connection that
	// knew the source re-reads the copy's schema.
	cat.SchemaVersion++
	// Counter 1, pages 1 for the same reason CreateFile uses them: a state, not
	// a page count (segment_ddl.go). The copy is a database of its own, so it
	// starts at the beginning of its own history rather than inheriting this
	// one's.
	endChange, cerr := segChangeBegin(path) // see segment_change.go
	if cerr != nil {
		return cerr
	}
	defer endChange()
	if werr := w.finish(path, tables, cat, 1, 1); werr != nil {
		return werr
	}
	return syncSegFile(path)
}

// vacuumSource is the attached database a "VACUUM <name> INTO" copies, carrying
// the connection's deferred page_size and auto_vacuum requests until done. An
// attachment this session has written holds those rows in its write session
// until COMMIT/Close; otherwise the file holds all of it (VACUUM is in
// autocommit here).
func (db *DB) vacuumSource(name, path string) (src *DB, done func(), err error) {
	if ad := db.attachedNamed(name); ad != nil && ad.wdb != nil {
		src, done = ad.wdb, func() {}
	} else {
		sess, err := OpenOrCreate(path)
		if err != nil {
			return nil, nil, err
		}
		src, done = sess.DB, func() { sess.Discard() }
	}
	pending, size, release := src.autoVacuumPendingPlus1, src.pageSizeRequest, done
	if db.autoVacuumPendingPlus1 != 0 {
		src.autoVacuumPendingPlus1 = db.autoVacuumPendingPlus1
	}
	if db.pageSizeRequest != 0 {
		src.pageSizeRequest = db.pageSizeRequest
	}
	return src, func() {
		src.autoVacuumPendingPlus1, src.pageSizeRequest = pending, size
		release()
	}, nil
}

// vacuumIntoContents is the copy's contents: this database's, with the catalog
// renumbered the way VACUUM renumbers it (vacuumRenumberSchemaRowids), because
// C builds the copy by the same rebuild (vacuum.c:297-337) -- after a non-tail
// DROP, "SELECT rowid FROM sqlite_master" on C's copy starts again from 1. This
// database's own numbering is put back: VACUUM INTO leaves the source alone.
func (db *DB) vacuumIntoContents(w *segFileWriter) ([]ConvertedTable, ConvertedCatalog, error) {
	var seqs []*uint64
	for _, t := range db.tables {
		seqs = append(seqs, &t.schemaSeq)
	}
	for _, ix := range db.indexes {
		seqs = append(seqs, &ix.schemaSeq)
	}
	for _, v := range db.views {
		seqs = append(seqs, &v.schemaSeq)
	}
	for _, g := range db.triggers {
		seqs = append(seqs, &g.schemaSeq)
	}
	for _, vt := range db.vtabs {
		seqs = append(seqs, &vt.schemaSeq)
	}
	old := make([]uint64, len(seqs))
	for i, p := range seqs {
		old[i] = *p
	}
	tables := slices.Clone(db.tables) // the renumbering may drop sqlite_sequence
	defer func() {
		db.tables = tables
		for i, p := range seqs {
			*p = old[i]
		}
	}()
	db.vacuumRenumberSchemaRowids()
	return db.segmentFileContents(w)
}

// vacuumIntoAutoVacuum is the copy's auto_vacuum mode: a deferred
// "PRAGMA auto_vacuum = MODE" request applies to the COPY and leaves this
// database on its old one, exactly as vacuum.c:290 reads it
// ("db->nextAutovac>=0 ? db->nextAutovac : sqlite3BtreeGetAutoVacuum(pMain)").
func (db *DB) vacuumIntoAutoVacuum() int {
	if db.autoVacuumPendingPlus1 != 0 {
		return db.autoVacuumPendingPlus1 - 1
	}
	return db.autoVacuum
}

// vacuumIntoTargetUsable applies C SQLite's two target-file refusals: a
// target that already holds a database is "output file already exists", and
// one that holds anything else is "file is not a database" (vacuum.c's
// sqlite3RunVacuum through sqlite3BtreeOpen). A file of length zero is neither
// -- SQLite treats it as an empty database and overwrites it (probed: a 0-byte
// file is accepted and comes back full-size, while a 5-byte one is
// SQLITE_NOTADB). A database here is one of this engine's.
func vacuumIntoTargetUsable(path string) error {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() == 0 {
		return nil // absent, unreadable, or empty: let the write itself report
	}
	f, oerr := os.Open(path)
	if oerr != nil {
		return nil
	}
	head := make([]byte, len(segFileMagic))
	n, _ := io.ReadFull(f, head)
	f.Close()
	if n == len(head) && string(head) == segFileMagic {
		return fmt.Errorf("engine: output file already exists")
	}
	return fmt.Errorf("engine: file is not a database")
}

// tableHasAnyIndex reports whether any index (of any kind: a UNIQUE/PRIMARY KEY
// auto-index, an explicit CREATE INDEX, or an expression/partial index) is registered against the named table. Its presence is exactly what
// makes C SQLite's VACUUM preserve, rather than renumber, that table's
// rowids (see vacuumRenumberTable).
func (db *DB) tableHasAnyIndex(tableName string) bool {
	for _, ix := range db.indexes {
		if equalFoldName(ix.table, tableName) {
			return true
		}
	}
	return false
}

// vacuumRenumberMainSchema applies VACUUM's rowid renumbering to every eligible
// main-schema table.
func (db *DB) vacuumRenumberMainSchema() error {
	for _, t := range db.tables {
		if t.isTemp {
			continue
		}
		if err := db.vacuumRenumberTable(t); err != nil {
			return err
		}
	}
	return nil
}

// vacuumRenumberTable reassigns t's rowids to a contiguous 1..N in ascending
// (signed) old-rowid order -- but only for a table C SQLite's VACUUM would
// renumber: an ordinary rowid table (not WITHOUT ROWID) with no INTEGER PRIMARY
// KEY alias and no index of any kind. For every other table (WITHOUT ROWID, an
// IPK/rowid-alias table, or any table carrying an index) C SQLite preserves
// the existing rowids, so this does nothing. Because renumbering only ever
// happens when the table has NO index, reassigning the live row store's map
// keys is the entire operation -- there is no index b-tree to rebuild, and the
// next auto-assigned rowid (nextRowidForTable, one past the new maximum N)
// follows automatically.
func (db *DB) vacuumRenumberTable(t *tableMeta) error {
	if t.withoutRowid || t.ipkIndex >= 0 || db.tableHasAnyIndex(t.name) {
		return nil
	}
	// See table_load.go's package doc comment: VACUUM renumbers every
	// eligible table's rowids, so it inherently needs every table's rows
	// loaded, the same way ANALYZE does -- this is not a laziness win for
	// VACUUM specifically, just correctness for a Stage-0 session.
	if err := db.ensureTableLoaded(t); err != nil {
		return err
	}
	if t.rows.len() == 0 {
		return nil
	}
	rowids := make([]uint64, 0, t.rows.len())
	for rid := range t.rows.all() {
		rowids = append(rowids, rid)
	}
	// Signed order: a rowid is a SQLite INTEGER stored bit-for-bit in a uint64
	// (see btree_write.go's rowidLess), so a negative explicit rowid sorts
	// before any positive one -- matching C SQLite's ascending-rowid copy
	// order (verified: rowids -100,-5,3,100 renumber to 1,2,3,4 in that order).
	sort.Slice(rowids, func(i, j int) bool { return rowidLess(rowids[i], rowids[j]) })
	newRows := make(map[uint64][]Value, t.rows.len())
	for i, rid := range rowids {
		newRows[uint64(i+1)] = t.rows.row(rid)
	}
	// A new store: neither cache of the old one (its maximum, its order)
	// describes the renumbered key set. replaceRows, so the rewrite at commit
	// keeps it rather than reloading the table from the file (segment_ddl.go).
	t.replaceRows(newRowStore(newRows, nil))
	return nil
}

// IsVacuumStatement reports whether sqlText is a VACUUM, in either form (bare,
// schema-qualified, or VACUUM INTO).
//
// Exported for the driver, which declines the whole family on this format:
// VACUUM rebuilds a SQLite-format file page by page, and the counterpart on a
// format with no pages is COMPACTION (segment_compact.go). Lexing rather than
// matching a prefix, for the reason every other statement-kind helper here does:
// "VACUUMED" is an identifier, not a VACUUM.
func IsVacuumStatement(sqlText string) bool {
	toks, err := lex(sqlText)
	if err != nil {
		return false
	}
	p := newParser(sqlText, toks)
	return p.consumeKeyword("VACUUM")
}

// vacuumRenumberSchemaRowids gives MAIN's catalog the rowids C's VACUUM leaves
// it with. C rebuilds the schema into a fresh database and copies that back, so
// every row is renumbered in the order vacuum.c recreates them:
//
//   - each ordinary table (not sqlite_sequence, not a virtual table), in rowid
//     order, by re-running its CREATE -- which writes the table's row, then its
//     automatic indexes', and, for the first AUTOINCREMENT table, sqlite_sequence
//     (vacuum.c:298-303);
//   - each explicit index, in rowid order (vacuum.c:305-309; an automatic
//     index's NULL sql is skipped by execSql's "CRE"/"INS" filter, :47-48);
//   - every view, trigger and virtual table, appended in rowid order by
//     "INSERT INTO vacuum_db.sqlite_schema SELECT*FROM ..." (vacuum.c:333-338).
func (db *DB) vacuumRenumberSchemaRowids() {
	byOld := func(a, b uint64) int { return cmp.Compare(a, b) }
	var tables []*tableMeta
	var seqTable *tableMeta
	for _, t := range db.tables {
		switch {
		case t.isTemp:
		case equalFoldName(t.name, sqliteSequenceTableName):
			seqTable = t
		default:
			tables = append(tables, t)
		}
	}
	slices.SortStableFunc(tables, func(a, b *tableMeta) int { return byOld(a.schemaSeq, b.schemaSeq) })
	var explicit []*indexMeta
	autoOf := map[string][]*indexMeta{}
	for _, ix := range db.indexes {
		if ix.isTemp {
			continue
		}
		if ix.sql != "" {
			explicit = append(explicit, ix)
		} else {
			autoOf[r33sFoldIdent(ix.table)] = append(autoOf[r33sFoldIdent(ix.table)], ix)
		}
	}
	slices.SortStableFunc(explicit, func(a, b *indexMeta) int { return byOld(a.schemaSeq, b.schemaSeq) })
	type other struct {
		old uint64
		set func(uint64)
	}
	var others []other
	for _, v := range db.views {
		if !v.isTemp {
			others = append(others, other{v.schemaSeq, func(n uint64) { v.schemaSeq = n }})
		}
	}
	for _, g := range db.triggers {
		if !g.isTemp {
			others = append(others, other{g.schemaSeq, func(n uint64) { g.schemaSeq = n }})
		}
	}
	for _, vt := range db.vtabs {
		if !vt.isTemp {
			others = append(others, other{vt.schemaSeq, func(n uint64) { vt.schemaSeq = n }})
		}
	}
	slices.SortStableFunc(others, func(a, b other) int { return byOld(a.old, b.old) })

	var n uint64
	seqPlaced := false
	for _, t := range tables {
		n++
		t.schemaSeq = n
		autos := autoOf[r33sFoldIdent(t.name)]
		slices.SortStableFunc(autos, func(a, b *indexMeta) int { return byOld(a.schemaSeq, b.schemaSeq) })
		for _, ix := range autos {
			if ix.isTablePK {
				ix.schemaSeq = t.schemaSeq // a WITHOUT ROWID PRIMARY KEY writes no row
				continue
			}
			n++
			ix.schemaSeq = n
		}
		if t.autoIncrement && seqTable != nil && !seqPlaced {
			n++
			seqTable.schemaSeq = n
			seqPlaced = true
		}
	}
	for _, ix := range explicit {
		n++
		ix.schemaSeq = n
	}
	for _, o := range others {
		n++
		o.set(n)
	}
	if seqTable != nil && !seqPlaced {
		// No AUTOINCREMENT table re-creates it, and step 1 skips it by name, so
		// C's rebuilt database has NO sqlite_sequence: its counters for dropped
		// tables go with it (verified: "CREATE TABLE a(... AUTOINCREMENT); DROP
		// TABLE a; CREATE TABLE b(x); VACUUM" leaves b alone in sqlite_master).
		db.tables = slices.DeleteFunc(db.tables, func(t *tableMeta) bool { return t == seqTable })
	}
}
