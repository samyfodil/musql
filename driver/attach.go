// This file implements ATTACH/DETACH DATABASE and the routing that turns a
// single-file engine (engine/) into a multi-database connection.
//
// The engine is strictly one database per open file. A connection's attached
// databases therefore live HERE, as a list of (name -> file) bindings on the
// Conn, and every statement is ROUTED -- whole -- to the single database it
// references: the Conn opens an engine session against THAT database's file
// (with its attach name set as the engine's local schema, so a written
// qualifier like "aux.t" resolves), runs the statement unchanged, and tears it
// down, exactly as the autocommit path already does for the main file. This
// reuses all of the engine's verified single-file query/write machinery.
//
// What is byte-exact: ATTACH/DETACH themselves; schema-qualified and unqualified
// resolution across main + attached databases (SQLite's search order: main,
// then attached in attach order, then temp); and any SELECT/DML/DDL that reads
// or writes tables belonging to ONE database (main OR a single attached one).
//
// What is DECLINED cleanly (an error, never a wrong answer): a genuine
// CROSS-database statement -- one whose referenced tables span two or more
// databases (e.g. "SELECT ... FROM main.a JOIN aux.b", or a DML that copies
// between databases) -- because the engine has no cross-file join/write
// machinery; and ANY attached-database access while an explicit transaction is
// open, because this driver models a transaction as a single held engine
// session on the main file (see Conn's doc comment) and cannot span the atomic
// commit across multiple files. Both are surfaced as errors so they can never
// be a silent wrong result.

package driver

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/samyfodil/musql/engine"
)

// attachedDB is one ATTACH binding on a Conn.
type attachedDB struct {
	name  string // the attach schema name (case preserved; matched case-insensitively)
	path  string // backing file the engine opens for this database
	isMem bool   // true for ATTACH ':memory:' -- path is a private temp file, deleted on DETACH/Close

	// touchedInTxn marks a database the open transaction has read or written: C
	// refuses to DETACH it until the transaction ends ("database aux is locked").
	// Set by route when a statement in a held transaction names the database,
	// cleared when the transaction ends (clearTouched).
	touchedInTxn bool

	// journalMode is Conn's field of the same name for this database: C keeps
	// it per database.
	journalMode string

	// lockingExclusive is this database's "PRAGMA locking_mode", which a new
	// attachment takes from the connection default (attach.c, db->dfltLockMode).
	lockingExclusive bool
}

// attachmentAt is the ATTACHed database whose file is path, nil for main's.
func (c *Conn) attachmentAt(path string) *attachedDB {
	if path != c.path {
		for _, a := range c.attached {
			if a.path == path {
				return a
			}
		}
	}
	return nil
}

// keepFileModes reads back from path's session what it holds per database.
func (c *Conn) keepFileModes(path string, db *engine.DB) {
	// The deferred VACUUM requests are the connection's, whichever database.
	c.pageSizeRequest, c.autoVacuumPendingPlus1 = db.PageSizeRequest(), db.AutoVacuumPending()
	if a := c.attachmentAt(path); a != nil {
		a.journalMode = db.JournalMode()
		return
	}
	c.journalMode = db.JournalMode()
}

// journalModeOfAttached applies an unqualified "PRAGMA journal_mode = <mode>"
// to every attachment too, as C does.
func (c *Conn) journalModeOfAttached(sqlText string) error {
	if len(c.attached) == 0 || !isPragmaStmt(sqlText) {
		return nil
	}
	stmt, err := engine.ParsePragma(sqlText)
	if err != nil || stmt.Name != "journal_mode" || !stmt.HasValue || stmt.Schema != "" {
		return nil
	}
	quote := func(s, q string) string { return q + strings.ReplaceAll(s, q, q+q) + q }
	for _, a := range c.attached {
		if _, err := c.execArgs("PRAGMA "+quote(a.name, `"`)+".journal_mode="+quote(stmt.ValueText, "'"), nil); err != nil {
			return err
		}
	}
	return nil
}

// walLockedByAlias is C's "database is locked" for an unqualified
// "PRAGMA journal_mode=wal" when one file is open under two names: OP_JournalMode
// runs on each database in turn, and the lock the first takes on the file refuses
// the second. C leaves the databases it had already switched in WAL; this refuses
// before switching any.
func (c *Conn) walLockedByAlias(sqlText string) error {
	if len(c.attached) == 0 || c.tx != nil {
		return nil
	}
	stmt, err := engine.ParsePragma(sqlText)
	if err != nil || stmt.Name != "journal_mode" || stmt.Schema != "" ||
		!strings.EqualFold(strings.TrimSpace(stmt.ValueText), "wal") {
		return nil
	}
	if c.aliasedFile(engine.SegmentFileJournalWAL) {
		return errors.New("driver: database is locked")
	}
	return nil
}

// markTouched records that the held transaction used the attachment whose
// schema name is schema ("" is main, which is never detachable anyway).
func (c *Conn) markTouched(schema string) {
	if c.tx == nil || schema == "" {
		return
	}
	for _, a := range c.attached {
		if r33sIdentEq(a.name, schema) {
			a.touchedInTxn = true
		}
	}
}

// clearTouched ends every attachment's hold: the transaction is over.
func (c *Conn) clearTouched() {
	for _, a := range c.attached {
		a.touchedInTxn = false
	}
}

// handleAttachDetach intercepts an "ATTACH ... AS name" / "DETACH name"
// statement and mutates the Conn's attached set. handled is false for any other
// statement (the caller proceeds with normal dispatch). ATTACH/DETACH are
// permitted while a transaction is open (matching modern SQLite, which no
// longer restricts them) -- they touch only the connection-level registry, not
// the held transaction session.
func (c *Conn) handleAttachDetach(sqlText string, args []engine.Value) (res driver.Result, handled bool, err error) {
	if path, name, ok, perr := engine.ParseAttachStmt(sqlText, args); ok {
		if c.confined {
			return nil, true, engine.ErrConfined
		}
		if perr != nil {
			return nil, true, perr
		}
		// engine.ParseAttachStmt resolves a SHARED "file:/name?vfs=memdb" URI
		// to a sentinel string carrying the memdb NAME, not a real filesystem
		// path (see engine.IsMemdbAttachName's own doc comment) -- it must be
		// checked and handled BEFORE path ever reaches c.attach, which treats
		// its argument as a literal path to open/create. The engine-direct
		// ATTACH path (engine/attach.go's execAttach) resolves it through a
		// process-wide registry; that registry, and the read-model reasoning
		// behind what it can and cannot make sound, is specific to
		// execAttach's single ReadOnlyPager-per-binding model (see
		// memdb_registry.go's package comment) and does not carry over
		// automatically to this driver's own per-statement routing (attach()
		// below, and route()/openWriteOrCreatePath elsewhere in this
		// package) -- so this connection declines cleanly rather than
		// silently opening a file literally named after the memdb path.
		if memName, isMemdb := engine.IsMemdbAttachName(path); isMemdb {
			return nil, true, fmt.Errorf("driver: ATTACH URI vfs=memdb (%q): shared in-RAM database sharing is implemented for engine-direct ATTACH (engine/attach.go) only, not yet through this driver's own cross-database routing", memName)
		}
		// Same reasoning, same decline, for the OTHER shared in-RAM ATTACH
		// form: engine.ParseAttachStmt resolves "file:X?mode=memory&cache=
		// shared" to its own sentinel (engine.IsSharedMemAttachName's doc
		// comment), and it too is wired only through execAttach's process-wide
		// registry, not through this driver's per-statement file routing.
		if sharedName, isSharedMem := engine.IsSharedMemAttachName(path); isSharedMem {
			return nil, true, fmt.Errorf("driver: ATTACH URI mode=memory&cache=shared (%q): shared in-RAM database sharing is implemented for engine-direct ATTACH (engine/attach.go) only, not yet through this driver's own cross-database routing", sharedName)
		}
		if err := c.attach(name, path); err != nil {
			return nil, true, err
		}
		return &execResult{lastInsertID: c.lastInsertRowid}, true, nil
	}
	if name, ok, perr := engine.ParseDetachStmt(sqlText, args); ok {
		if perr != nil {
			return nil, true, perr
		}
		if err := c.detach(name); err != nil {
			return nil, true, err
		}
		return &execResult{lastInsertID: c.lastInsertRowid}, true, nil
	}
	return nil, false, nil
}

func (c *Conn) attach(name, path string) error {
	if r33sIdentEq(name, "main") || r33sIdentEq(name, "temp") {
		return fmt.Errorf("driver: database %s is already in use", name)
	}
	for _, a := range c.attached {
		if r33sIdentEq(a.name, name) {
			return fmt.Errorf("driver: database %s is already in use", name)
		}
	}
	ad := &attachedDB{name: name}
	if r33sIdentEq(path, ":memory:") || path == "" {
		// An in-memory attached database is private to this connection and
		// non-durable. A private temp file gives byte-identical OBSERVABLE
		// behavior (this connection sees its own writes; no other connection
		// ever opens this path) while reusing the ordinary file machinery; it
		// is removed on DETACH / Conn.Close.
		f, err := os.CreateTemp("", "musql-attach-mem-*.musq")
		if err != nil {
			return fmt.Errorf("driver: ATTACH ':memory:': %w", err)
		}
		f.Close()
		ad.path = f.Name()
		ad.isMem = true
	} else {
		ad.path = path
		// C OPENS the file at ATTACH time (SQLITE_OPEN_CREATE), so a path it
		// cannot create is an error THERE, not on first use: attach.c:255-269
		// closes the half-open b-tree and reports "unable to open database:
		// %s", with the VFS's own errno text appended. This driver only stored
		// the path, so "ATTACH '/nonexistent/dir/x.db' AS z" reported SUCCESS
		// where 3.53.3 says "unable to open database:
		// /nonexistent/dir/x.db: no such file or directory" -- accepting where
		// C rejects, which is worse than any message difference.
		if err := attachPathOpenable(path); err != nil {
			c.ensurePragmaState().ResetSchemas(false) // attachFunc's failure path
			return err
		}
	}
	if err := c.checkAttachEncoding(ad); err != nil {
		c.ensurePragmaState().ResetSchemas(false)
		return err
	}
	ad.lockingExclusive = c.lockingDefault
	if !ad.isMem {
		// C reads the attached schema at once (sqlite3Init), under SHARED,
		// which exclusive locking mode then keeps.
		if err := c.attachLock(ad); err != nil {
			c.ensurePragmaState().ResetSchemas(false)
			return err
		}
	}
	c.attached = append(c.attached, ad)
	return nil
}

// attachLock takes ATTACH's lock on ad's file: SHARED while its schema is
// read, so another connection's EXCLUSIVE refuses the ATTACH, and held from
// then on in exclusive locking mode.
func (c *Conn) attachLock(ad *attachedDB) error {
	if !ad.lockingExclusive {
		return engine.WaitReadable(ad.path, c.pragmaState.BusyTimeout())
	}
	return c.applyAuxLockingMode(ad)
}

// checkAttachEncoding enforces SQLite's same-text-encoding rule for ATTACH
// (attach.c:207-211). A brand-new or zero-length file has no format yet and
// adopts the attaching connection's encoding instead of being rejected.
func (c *Conn) checkAttachEncoding(ad *attachedDB) error {
	auxEnc, auxInit, err := engine.FileTextEncoding(ad.path)
	if err != nil || !auxInit {
		// Unreadable here means "let the ordinary open path report it" -- this
		// check must never be the thing that turns a real error into a
		// different one. An uninitialized file adopts main's encoding.
		return nil
	}
	mainEnc, _, err := engine.FileTextEncoding(c.path)
	if err != nil {
		return nil
	}
	if auxEnc != mainEnc {
		return errors.New("attached databases must use the same text encoding as main database")
	}
	return nil
}

// attachPathOpenable tests whether a path can be opened for ATTACH (attachment.c).
// It tries read-write first, then read-only if that fails, creating the file
// when absent. URIs are left alone.
func attachPathOpenable(path string) error {
	if strings.HasPrefix(path, "file:") || strings.ContainsAny(path, "?") {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		// A read-only FILE still attaches in C (it retries the open read-only),
		// but a DIRECTORY does not -- "unable to open database: /tmp: is a
		// directory" -- and a bare os.Open succeeds on one, which is why the
		// retry has to insist on a regular file rather than just on opening.
		if f2, err2 := os.Open(path); err2 == nil {
			st, serr := f2.Stat()
			f2.Close()
			if serr == nil && st.Mode().IsRegular() {
				return nil
			}
		}
		msg := err.Error()
		var pe *os.PathError
		if errors.As(err, &pe) {
			msg = pe.Err.Error() // just the errno text, as C's VFS reports it
		}
		return fmt.Errorf("driver: unable to open database: %s: %s", path, msg)
	}
	f.Close()
	return nil
}

func (c *Conn) detach(name string) error {
	if r33sIdentEq(name, "temp") && !c.tempOpened {
		// C's detach loop SKIPS a database whose b-tree is not open --
		// "if( pDb->pBt==0 ) continue" (attach.c:310-311) -- and the temp
		// database has none until something opens it, so the name is simply not
		// found: "no such database: temp". Once anything HAS opened it, i==1
		// and the next test (i<2) gives "cannot detach database temp".
		//
		// Conn.tempOpened is that same bit, and its boundary is the same one:
		// measured against 3.53.3, a temp TABLE or VIEW opens it and so does a
		// plain read of temp.sqlite_master, while "PRAGMA temp_store=2" -- only
		// a preference -- does not.
		return fmt.Errorf("driver: no such database: %s", name)
	}
	if r33sIdentEq(name, "main") || r33sIdentEq(name, "temp") {
		return fmt.Errorf("driver: cannot detach database %s", name)
	}
	for i, a := range c.attached {
		if r33sIdentEq(a.name, name) {
			if c.tx != nil && a.touchedInTxn {
				return fmt.Errorf("driver: database %s is locked", name)
			}
			c.attached = append(c.attached[:i], c.attached[i+1:]...)
			if nw := c.ndbs[a.path]; nw != nil {
				nw.ReleaseLockingMode() // closing C's Btree gives back its locks
			}
			// Per-database settings end with the database.
			c.pragmaState.ForgetDatabase(name)
			if c.ndb != nil {
				c.ndb.SetPragmaTuningValues(c.pragmaState)
			}
			if a.isMem {
				// An in-memory database ends here: its session first (which
				// holds its mapping and its lock), then every file of it.
				if nw := c.ndbs[a.path]; nw != nil {
					nw.Close()
					delete(c.ndbs, a.path)
				}
				engine.RemoveDatabaseFiles(a.path)
			}
			return nil
		}
	}
	return fmt.Errorf("driver: no such database: %s", name)
}

// cleanupAttached forgets the attachments, noting the private temp files
// backing ':memory:' ones for Close to remove once their sessions have closed.
func (c *Conn) cleanupAttached() {
	for _, a := range c.attached {
		if a.isMem {
			c.memGone = append(c.memGone, a.path) // removed once its session closes
		}
	}
	c.attached = nil
}

// errCrossDB is the sentinel decline for a statement whose referenced tables
// span more than one database, or which touches an attached database while a
// transaction is open. It is returned as an ordinary error so the statement
// fails cleanly rather than producing a wrong result.
var errCrossDB = errors.New("driver: cross-database statement is not supported (each statement must reference a single database)")

// route decides which database file a statement runs against, and the schema
// name the engine should answer to for that file. When no databases are
// attached it is the fast, zero-overhead path: the main file, unchanged. With
// attachments it resolves the statement's referenced tables to their owning
// databases (SQLite search order for unqualified names) and returns that single
// database -- or errCrossDB if the statement spans several, or touches an
// attached database inside an open transaction. shown is set when a DDL
// statement's target qualifier was rewritten to "main" (see below): the name an
// error about that database gives it (ddlTargetErr).
func (c *Conn) route(sqlText string) (path, schema, execSQL, shown string, err error) {
	c.routeAux, c.routeMain = c.routeAux[:0], true
	if len(c.attached) == 0 {
		return c.path, "", sqlText, "", nil
	}

	// Determine the set of databases the statement references.
	refs, understood, perr := engine.ReferencedTables(sqlText)
	if perr != nil {
		// A genuine parse error: run it against main so the engine reports the
		// same failure it would without any attachment.
		return c.path, "", sqlText, "", nil
	}

	type target struct{ path, schema string }
	var targets []target
	seen := map[string]bool{}
	addTarget := func(p, s string) {
		key := r33sFoldIdent(s)
		if key == "" {
			key = "main"
		}
		if seen[key] {
			return
		}
		seen[key] = true
		targets = append(targets, target{p, s})
	}

	// VACUUM <attached> runs on that database's session, which answers to the
	// name. Inside a transaction it stays on main, whose engine refuses it, so
	// that nothing joins the transaction.
	if name, ok := engine.VacuumInPlaceSchema(sqlText); ok && c.tx == nil {
		if p, s, ok := c.dbForSchema(name); ok {
			if a := c.attachmentAt(p); a != nil {
				c.routeAux, c.routeMain = append(c.routeAux, a), false
			}
			return p, s, sqlText, "", nil
		}
	}

	execSQL = sqlText
	// A bare ANALYZE writes main and every attachment (analyzeEvery).
	if engine.IsBareAnalyze(sqlText) {
		for _, a := range c.attached {
			c.markTouched(a.name)
			c.routeAux = append(c.routeAux, a)
		}
		return c.path, "", sqlText, "", nil
	}
	if p, s, q, ok := c.routeMaintenance(sqlText); ok {
		c.markTouched(s)
		if a := c.attachmentAt(p); a != nil {
			c.routeAux, c.routeMain = append(c.routeAux, a), false
		}
		return p, s, q, s, nil
	}
	if !understood {
		// Not a SELECT/INSERT/UPDATE/DELETE. A CREATE/DROP/ALTER names a single
		// target database (StatementTargetSchema), as a qualified PRAGMA does;
		// everything else runs against main.
		if sch, isDDL := engine.StatementTargetSchema(sqlText); isDDL {
			typed := sch
			if kind, name, ok := engine.UnqualifiedDropOrAlterTarget(sqlText); ok {
				sch = c.ownerOfObject(kind, name)
			}
			p, s, ok := c.dbForSchema(sch)
			if !ok {
				return c.path, "", sqlText, "", nil // unknown qualifier: let main's engine error
			}
			addTarget(p, s)
			// When a DDL statement is routed to an ATTACHed database, the owning
			// file is already chosen; its session answers to "main", so the
			// "<name>." target qualifier becomes "main.", which still pins every
			// name the statement resolves to that database rather than to a TEMP
			// object of the same name (MainQualifyDDLTarget).
			if s != "" {
				if q, ok := engine.MainQualifyDDLTarget(sqlText); ok {
					execSQL = q
					// C names a DROP or ALTER target's database as written, and
					// the one a CREATE INDEX or TRIGGER is pinned to by its name.
					shown = s
					if verb, _ := engine.LeadingStatementVerb(sqlText); typed != "" && verb != "CREATE" {
						shown = typed
					}
				}
				// ...and CREATE TRIGGER's ON clause may repeat the same
				// qualifier, which the delegated session cannot resolve.
				// See engine.StripCreateTriggerOnSelfQualifier.
				execSQL = engine.StripCreateTriggerOnSelfQualifier(execSQL, s)
				// A qualifier still standing after that names a DIFFERENT
				// database, which a non-TEMP trigger may not reference.
				if terr := engine.CreateTriggerCrossSchemaError(execSQL, s, engine.StatementIsTempTrigger(sqlText)); terr != nil {
					return "", "", "", "", terr
				}
			}
		} else if stmt, p, s, ok := c.attachedPragma(sqlText); !ok {
			addTarget(c.path, "")
		} else if stmt.Name == "database_list" || stmt.Name == "temp_store" || stmt.Name == "encoding" && !stmt.HasValue {
			// About the connection: C ignores the qualifier.
			execSQL = "PRAGMA " + stmt.Name
			if stmt.HasValue {
				execSQL += "='" + strings.ReplaceAll(stmt.ValueText, "'", "''") + "'"
			}
			addTarget(c.path, "")
		} else {
			addTarget(p, s)
		}
	} else {
		for _, r := range refs {
			p, s := c.ownerOf(r)
			addTarget(p, s)
		}
	}

	c.routeMain = len(targets) == 0
	for _, tg := range targets {
		c.markTouched(tg.schema)
		if a := c.attachmentAt(tg.path); a != nil {
			c.routeAux = append(c.routeAux, a)
		} else {
			c.routeMain = true
		}
	}
	switch len(targets) {
	case 0:
		path, schema = c.path, "" // no resolvable base table (e.g. a CTE-only or FROM-less query): main
	case 1:
		path, schema = targets[0].path, targets[0].schema
	default:
		// Several databases in one statement. Outside a transaction the
		// caller runs it against a purpose-built multi-database snapshot
		// (crossDBQuery / crossDBExec). INSIDE one, a READ already has such
		// a surface -- the transaction's own snapshot with every attachment
		// wired onto it (withAttachedReaders) -- so route it to main and let
		// the engine resolve each FROM item to its owner. A cross-database
		// WRITE still needs the cross-file atomic commit this driver has no
		// super-journal for, and keeps declining.
		if c.tx != nil && isSelectStmt(sqlText) {
			path, schema = c.path, ""
			break
		}
		// A cross-database WRITE inside one writes only its target (refs[0]),
		// which joins the transaction (auxTxnDB, or main's own session) with
		// every other database wired on as a reader of the transaction's state.
		if c.tx != nil && understood && len(refs) > 0 {
			path, schema = c.ownerOf(refs[0])
			break
		}
		return "", "", "", "", errCrossDB
	}

	// A READ inside a transaction runs on main's session. queryArgs' held-transaction branch already wires
	// every attachment onto the transaction's own snapshot as a read pager
	// (withAttachedReaders) and the engine routes each FROM item to the file
	// that owns it, which is exactly how an UNQUALIFIED read of the same
	// table already resolves inside a transaction. Declining it meant
	// "BEGIN; SELECT count(*) FROM aux.t" -- a statement C SQLite answers
	// -- was an error, and so was every qualified read in between.
	//
	// A WRITE whose every reference is that one attachment joins the
	// transaction through the attachment's own held session (auxTxnDB), which
	// commits and rolls back with main's.
	if c.tx != nil && path != c.path && isSelectStmt(sqlText) {
		path, schema = c.path, ""
	}
	return path, schema, execSQL, shown, nil
}

// routeMaintenance sends an ANALYZE or REINDEX naming an attached database, or
// an object only one of them holds, to that database. A database name wins for
// ANALYZE (sqlite3Analyze), a collation for REINDEX.
func (c *Conn) routeMaintenance(sqlText string) (path, schema, execSQL string, ok bool) {
	verb, qualifier, name, ok := engine.MaintenanceTarget(sqlText)
	if !ok {
		return "", "", "", false
	}
	namesDatabase := false
	if qualifier == "" {
		switch {
		case verb == "ANALYZE":
			_, _, namesDatabase = c.dbForSchema(name)
		case engine.IsReindexKeyword(name):
			return "", "", "", false
		case c.firstOwner(name, "table", "view") == "main":
			// REINDEX rebuilds that table's indexes, so the statement is
			// main's too, whoever holds an index of the name.
			return "", "", "", false
		}
		if namesDatabase {
			qualifier = name
		} else {
			qualifier = c.ownerOfMaintained(name)
		}
	}
	path, schema, ok = c.dbForSchema(qualifier)
	if !ok || schema == "" {
		return "", "", "", false
	}
	return path, schema, engine.MainQualifyMaintenance(sqlText, namesDatabase), true
}

// analyzeEvery is a bare ANALYZE with databases attached. C analyzes main and
// each of them in one statement, holding every write lock first (sqlite3Analyze):
// in autocommit that is BEGIN IMMEDIATE's transaction, inside one a savepoint.
func (c *Conn) analyzeEvery() (res driver.Result, err error) {
	// A second name for one file finds it locked by the first.
	if c.aliasedFile(func(string) bool { return false }) {
		return nil, fmt.Errorf("%w: one file is attached under two names", engine.ErrBusy)
	}
	const savepoint = "musql_analyze"
	own := c.tx == nil
	if own {
		c.stmtText = "BEGIN IMMEDIATE"
		if _, err := c.execTxnStmt(engine.TxnBegin); err != nil {
			return nil, err
		}
	} else {
		for _, a := range c.attached {
			if _, err := c.auxTxnDB(a.path, a.name); err != nil {
				return nil, err
			}
		}
		if _, err := c.execSavepointStmt(engine.SavepointOpen, savepoint, "SAVEPOINT "+savepoint); err != nil {
			return nil, err
		}
	}
	defer func() {
		switch {
		case c.tx == nil: // the error rolled the transaction back
		case own:
			if err == nil {
				_, err = c.execTxnStmt(engine.TxnCommit)
			}
			if err != nil && c.tx != nil {
				c.abandonTxn()
			}
		default:
			if err != nil {
				if _, rerr := c.execSavepointStmt(engine.SavepointRollbackTo, savepoint, "ROLLBACK TO "+savepoint); rerr != nil {
					err = errors.Join(err, rerr)
				}
			}
			if _, rerr := c.execSavepointStmt(engine.SavepointRelease, savepoint, "RELEASE "+savepoint); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}
		if err != nil {
			res = nil
		}
	}()
	if _, err := c.execHeldTxn("ANALYZE main", nil); err != nil {
		return nil, err
	}
	for _, a := range c.attached {
		if _, err := c.execAuxTxn(a.path, a.name, "ANALYZE main", nil); err != nil {
			return nil, err
		}
	}
	return &execResult{lastInsertID: c.lastInsertRowid}, nil
}

// reindex runs a REINDEX. C begins a write on each database holding an index it
// rebuilds and on no other, and its commit waits for their readers, as one
// that rewrote pages does (sqlite3Reindex).
func (c *Conn) reindex(sqlText string) (res driver.Result, err error) {
	type target struct{ path, schema, sql string }
	targets := []target{{c.path, "", sqlText}}
	if engine.ReindexNamesEveryDatabase(sqlText) {
		for _, a := range c.attached {
			targets = append(targets, target{a.path, a.name, sqlText})
		}
	} else if _, qualifier, name, ok := engine.MaintenanceTarget(sqlText); ok && qualifier == "" && !engine.IsReindexKeyword(name) {
		// The first table of the name and the first index of it, wherever each
		// is (sqlite3Reindex).
		table, index := c.firstOwner(name, "table", "view"), c.firstOwner(name, "index")
		if table != "" || index != "" {
			targets = targets[:0]
			if table == "main" || index == "main" {
				targets = append(targets, target{c.path, "", sqlText})
			}
			for _, a := range c.attached {
				if a.name == table || a.name == index {
					targets = append(targets, target{a.path, a.name, engine.MainQualifyMaintenance(sqlText, false)})
				}
			}
		}
	} else if p, s, q, ok := c.routeMaintenance(sqlText); ok {
		targets[0] = target{p, s, q}
	}
	var writes []target
	var first *engine.DB
	for _, t := range targets {
		db := c.tx
		if db == nil || t.path != c.path {
			if db, err = c.openWriteOrCreatePath(t.path); err != nil {
				return nil, err
			}
		}
		if first == nil {
			first = db
		}
		if own, _ := db.ReindexWrites(t.sql); own {
			writes = append(writes, t)
		}
	}
	done := &execResult{lastInsertID: c.lastInsertRowid}
	if len(writes) == 0 {
		// No file to lock: the engine's own refusals are all that is left.
		if err := first.Exec(targets[0].sql); err != nil {
			return nil, err
		}
		return done, nil
	}
	// A second name for one file finds it locked by the first.
	if len(writes) > 1 && c.aliasedFile(func(p string) bool {
		return !slices.ContainsFunc(writes, func(t target) bool { return t.path == p })
	}) {
		return nil, fmt.Errorf("%w: one file is attached under two names", engine.ErrBusy)
	}
	if c.tx == nil {
		c.stmtText = "BEGIN"
		if _, err := c.execTxnStmt(engine.TxnBegin); err != nil {
			return nil, err
		}
		defer func() {
			if err == nil && c.tx != nil {
				_, err = c.execTxnStmt(engine.TxnCommit)
			}
			if err != nil {
				res = nil
				if c.tx != nil {
					c.abandonTxn()
				}
			}
		}()
	}
	for _, t := range writes {
		c.markTouched(t.schema)
		if t.path == c.path {
			if !c.ndb.WriteTxnHeld() {
				if err := c.lockTxStmt(t.sql); err != nil {
					return nil, err
				}
			}
			if _, err := c.execHeldTxn(t.sql, nil); err != nil {
				return nil, err
			}
			c.ndb.MarkPagesRewritten()
			continue
		}
		db, err := c.auxTxnDB(t.path, t.schema)
		if err != nil {
			return nil, err
		}
		if _, err := c.execAuxTxn(t.path, t.schema, t.sql, nil); err != nil {
			return nil, err
		}
		c.sessionOwning(db).MarkPagesRewritten()
	}
	return done, nil
}

// aliasedFile reports two of the connection's databases being one file,
// ignoring the paths skip accepts.
func (c *Conn) aliasedFile(skip func(path string) bool) bool {
	paths := []string{c.path}
	for _, a := range c.attached {
		paths = append(paths, a.path)
	}
	var seen []os.FileInfo
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !skip(p) && slices.ContainsFunc(seen, func(o os.FileInfo) bool { return os.SameFile(o, fi) }) {
			return true
		}
		seen = append(seen, fi)
	}
	return false
}

// ownerOfMaintained is the attached database an unqualified ANALYZE or REINDEX
// object resolves to, or "": C looks for an index in every database before a
// table (sqlite3Analyze).
func (c *Conn) ownerOfMaintained(name string) string {
	for _, types := range [][]string{{"index"}, {"table", "view"}} {
		switch owner := c.firstOwner(name, types...); owner {
		case "":
		case "main":
			return ""
		default:
			return owner
		}
	}
	return ""
}

// firstOwner is the database holding the first object of one of types named
// name: "main" (TEMP too, on the same session), an attachment, or "".
func (c *Conn) firstOwner(name string, types ...string) string {
	if c.tempHasTable(name, types...) || c.dbHasTable(c.path, name, types...) {
		return "main"
	}
	for _, a := range c.attached {
		if c.dbHasTable(a.path, name, types...) {
			return a.name
		}
	}
	return ""
}

// ddlTargetErr names the attached database in an error about a DDL statement
// route sent there with its target qualified "main" (MainQualifyDDLTarget), as C
// names it: shown. An ALTER's "error in trigger tt: ..." names the trigger's own
// database already, and a TEMP trigger's "main." is the connection's main.
func ddlTargetErr(err error, shown string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, kind := range []string{"table", "index", "view", "trigger"} {
		pre := "no such " + kind + ": main."
		if i := strings.Index(msg, pre); i >= 0 && !strings.Contains(msg[:i], "error in trigger ") {
			return &parityError{msg: msg[:i] + "no such " + kind + ": " + shown + "." + msg[i+len(pre):], cause: err}
		}
	}
	return err
}

// auxTxnDB is the held session of the ATTACHed database at path, joined to the
// open transaction: on first use it gets an engine BEGIN of its own and the
// savepoints already open on main, so ROLLBACK and ROLLBACK TO undo its writes
// as C's do (sqlite3BtreeBeginTrans per written Btree, savepoints opened on
// every one, vdbe.c OP_Savepoint).
//
// COMMIT commits each of these, then main (commitAux). C makes that atomic
// across files with a super-journal; this does not write one. That is a
// deliberate simplification with a known ceiling: a crash between two files'
// commits leaves one committed and the other not, each file still consistent on
// its own, and only for a transaction that wrote more than one file-backed
// database (an in-memory attachment has nothing to recover). The upgrade path is
// the engine's own note in engine/attach_write.go: write the member list, fsync,
// commit each member, delete it, and consult it on recovery.
func (c *Conn) auxTxnDB(path, schema string) (*engine.DB, error) {
	return c.joinAux(path, schema, true)
}

// joinAux is auxTxnDB for a statement that writes the database at path or,
// with write false, only reads it: C's OP_Transaction there takes SHARED at
// the first read (sqlite3PagerSharedLock) and RESERVED at the first write
// (sqlite3PagerBegin), each held until the transaction ends, so the
// transaction reads one state of the file throughout.
func (c *Conn) joinAux(path, schema string, write bool) (*engine.DB, error) {
	for _, db := range c.txAux {
		nw := c.sessionOwning(db)
		if nw == nil || c.ndbs[path] != nw {
			continue
		}
		if write && !nw.WriteTxnHeld() {
			// A write after a read fails at once, as the busy handler runs only
			// for a Btree with no transaction, and fails busy if the file has
			// moved since the read, as WAL's SQLITE_BUSY_SNAPSHOT does.
			if err := nw.BeginWriteTxnWait(false, 0); err != nil {
				return nil, err
			}
			stale, err := nw.TxnStale()
			if err == nil && stale {
				err = fmt.Errorf("%w: another connection committed since this transaction began", engine.ErrBusy)
			}
			if err != nil {
				nw.EndWriteTxn()
				return nil, err
			}
		}
		if err := c.borrowTemp(db); err != nil {
			return nil, err
		}
		return db, nil
	}
	db, err := c.openWriteOrCreatePath(path)
	if err != nil {
		return nil, err
	}
	// The lock first, waiting up to busy_timeout, and then the session
	// re-reads under it, which loses nothing: the transaction has not read
	// this file yet.
	nw := c.sessionOwning(db)
	if write {
		err = nw.BeginWriteTxn(false)
	} else {
		err = nw.BeginReadTxn()
	}
	if err != nil {
		return nil, err
	}
	if db, err = c.openWriteOrCreatePath(path); err != nil {
		nw.EndTxn()
		return nil, err
	}
	db.SetLocalSchema(schema)
	if err := db.Exec(`BEGIN`); err != nil {
		nw.EndTxn()
		return nil, err
	}
	for _, sp := range c.tx.SavepointNames() {
		if err := db.Exec(`SAVEPOINT "` + strings.ReplaceAll(sp, `"`, `""`) + `"`); err != nil {
			db.Exec(`ROLLBACK`) // the session joined nothing yet; its BEGIN goes
			nw.EndTxn()
			return nil, err
		}
	}
	db.MarkHeldTransaction()
	db.MarkDeferredFKCommitter()
	c.txAux = append(c.txAux, db)
	return db, nil
}

// lockAux takes, before a statement runs, the locks C's OP_Transaction takes
// on each attachment it reads or writes, as lockTxStmt does on main. An
// attachment in exclusive locking mode holds SHARED from its first access
// on, which its first write makes EXCLUSIVE (Session.HoldLockingMode), and
// one back in normal mode gives that up at its next access, as refreshOnce
// does for main. In a transaction each attachment the statement reads joins
// it (joinAux); the one a write targets joins through auxTxnDB as that write
// runs.
func (c *Conn) lockAux(sqlText string) error {
	if c.inPreCommit || isPragmaStmt(sqlText) {
		return nil
	}
	path, _, _, _, err := c.route(sqlText)
	if err != nil && !errors.Is(err, errCrossDB) {
		return nil
	}
	reads := isSelectStmt(sqlText)
	// Its write locks are taken without reading first, so that they wait.
	every := engine.IsBareAnalyze(sqlText)
	var buf [4]*attachedDB
	for _, a := range append(buf[:0], c.routeAux...) { // joinAux may route again
		if !a.isMem {
			if err := c.applyAuxLockingMode(a); err != nil {
				return err
			}
		}
		if c.tx == nil || every || a.path == path && !reads {
			continue
		}
		if _, err := c.joinAux(a.path, a.name, false); err != nil {
			return err
		}
	}
	return nil
}

// routeNames reports whether the statement route last saw names the
// attachment at path.
func (c *Conn) routeNames(path string) bool {
	for _, a := range c.routeAux {
		if a.path == path {
			return true
		}
	}
	return false
}

// applyAuxLockingMode is an access to attachment a under its locking_mode.
func (c *Conn) applyAuxLockingMode(a *attachedDB) error {
	nw := c.ndbs[a.path]
	if !a.lockingExclusive {
		if nw != nil && nw.LockingModeHeld() {
			nw.ReleaseLockingMode()
		}
		return nil
	}
	if nw == nil {
		var err error
		if nw, err = c.sessionFor(a.path); err != nil {
			return err
		}
	}
	if err := nw.HoldLockingMode(false); err != nil {
		return err
	}
	if nw.InWALMode() {
		return nw.HoldLockingMode(true)
	}
	return nil
}

// wireTxnReaders wires main (as "main") and every OTHER attachment onto db, a
// joined attachment's session, as readers of the transaction's own state for
// one statement -- crossDBExec's wiring, from the held sessions, so a write
// into one database reads the uncommitted rows of the others.
func (c *Conn) wireTxnReaders(db *engine.DB, selfPath string) (release func(), err error) {
	var opened []*engine.ReadOnlyPager
	closeAll := func() {
		for _, p := range opened {
			p.Close()
		}
	}
	var dbs []engine.AttachedDatabase
	add := func(path, name string) error {
		nw, err := c.sessionFor(path)
		if err != nil {
			return err
		}
		rp, err := nw.ReadPager()
		if err != nil {
			return err
		}
		rp.SetLocalSchema(name)
		rp.SetInMemory(c.memBacked(path))
		c.stampConnState(rp)
		opened = append(opened, rp)
		dbs = append(dbs, engine.AttachedDatabase{Name: name, Pager: rp, Path: path, InMemory: c.memBacked(path)})
		return nil
	}
	if err := add(c.path, "main"); err != nil {
		closeAll()
		return nil, err
	}
	for _, a := range c.attached {
		if a.path == selfPath {
			continue
		}
		if err := add(a.path, a.name); err != nil {
			closeAll()
			return nil, err
		}
	}
	db.SetAttachedDatabases(dbs)
	return func() {
		db.SetAttachedReaders(nil, nil)
		closeAll()
	}, nil
}

// checkAuxDeferredFKs runs COMMIT's deferred foreign-key check on every joined
// attachment, ahead of anything being committed: a violation in any database
// leaves the whole transaction open (vdbe.c's sqlite3VdbeCheckFk counts across
// the connection).
func (c *Conn) checkAuxDeferredFKs() error {
	for _, db := range c.txAux {
		if err := db.CheckDeferredForeignKeys(); err != nil {
			return err
		}
	}
	return nil
}

// commitAux commits every joined attachment and forgets them. When one fails
// the rest are rolled back, and so is main (the caller's db, not yet
// committed): the transaction ends whole rather than half-applied. Every
// database the transaction writes first takes its commit lock and is checked
// for another connection's commit (engine.Session.PrepareCommit), so a busy or
// stale database refuses the COMMIT before any database has committed.
func (c *Conn) commitAux(mainDB *engine.DB) error {
	aux := c.txAux
	c.txAux = nil
	if len(aux) == 0 {
		return nil
	}
	var held []*engine.Session
	for _, db := range append([]*engine.DB{mainDB}, aux...) {
		nw := c.sessionOwning(db)
		if nw == nil {
			continue
		}
		took, err := nw.PrepareCommit()
		if err != nil {
			for _, h := range held {
				h.EndWriteTxn()
			}
			for _, db := range aux {
				c.discardSession(db)
			}
			if mainDB != nil {
				c.discardSession(mainDB)
			}
			return err
		}
		if took {
			held = append(held, nw)
		}
	}
	for i, db := range aux {
		if err := c.commitSession(db); err != nil {
			for _, rest := range aux[i+1:] {
				c.discardSession(rest)
			}
			if mainDB != nil {
				c.discardSession(mainDB)
			}
			return err
		}
	}
	return nil
}

// discardAux rolls back every joined attachment and forgets them.
func (c *Conn) discardAux() {
	aux := c.txAux
	c.txAux = nil
	for _, db := range aux {
		c.discardSession(db)
	}
}

// openCrossDBReaders opens a read-only ReadOnlyPager over the main file
// and every ATTACHed database, wiring attached ones onto the primary via
// SetAttachedReaders so the engine can route each FROM item to the correct file.
// closeAll must be called by the caller (deferred).
func (c *Conn) openCrossDBReaders() (primary *engine.ReadOnlyPager, closeAll func(), err error) {
	if err := c.ensureFileExistsPath(c.path); err != nil {
		return nil, nil, err
	}
	// The held session's own reader, not a fresh open: main is a segment
	// database, and the session's pager answers this connection's uncommitted rows.
	nw, nerr := c.sessionFor(c.path)
	if nerr != nil {
		return nil, nil, nerr
	}
	primary, err = c.readPagerStamped(nw)
	if err != nil {
		return nil, nil, err
	}
	closeAttached, aerr := c.wireAttachedReaders(primary)
	if aerr != nil {
		primary.Close()
		return nil, nil, aerr
	}
	return primary, func() { closeAttached(); primary.Close() }, nil
}

// attachedReaderTarget is anything the ATTACHed databases can be wired onto:
// a read pager or a write session.
type attachedReaderTarget interface {
	SetAttachedReaders(names []string, pagers []*engine.ReadOnlyPager)
	// SetAttachedDatabases is SetAttachedReaders plus each database's file and
	// memory-ness, which "PRAGMA database_list" reports
	// (engine/pragma_database_list.go).
	SetAttachedDatabases(dbs []engine.AttachedDatabase)
	// OwnsTempDatabase reports whether the target already reaches this
	// connection's TEMP database itself -- a write session does, and its own
	// reader carries the current statement's uncommitted temp pages, which a
	// reader opened over the temp FILE would silently replace with whatever
	// was last committed to it.
	OwnsTempDatabase() bool
}

// wireAttachedReaders opens a read-only ReadOnlyPager over every ATTACHed
// database and wires them onto primary, routing each FROM item to the correct
// file. closeAll must be called by the caller (deferred).
func (c *Conn) wireAttachedReaders(primary attachedReaderTarget) (closeAll func(), err error) {
	var opened []*engine.ReadOnlyPager
	cleanup := func() {
		for _, p := range opened {
			p.Close()
		}
	}
	var dbs []engine.AttachedDatabase
	// The TEMP database goes FIRST: it is a database of this connection's own
	// (engine/temp_store.go), with its own file and its own catalog, and an
	// unqualified name resolves against it before main. A connection that never
	// made a temp object has no temp file and adds nothing here.
	if c.temp != nil && !primary.OwnsTempDatabase() {
		// From the SESSION, not from the temp file: the file lags everything this
		// session has written to temp and not yet flushed, and the format it is in
		// is the engine's own business. See engine.Session.TempPager.
		tnw, terr := c.sessionFor(c.path)
		if terr != nil {
			cleanup()
			return nil, terr
		}
		rp, oerr := tnw.TempPager()
		if oerr != nil {
			cleanup()
			return nil, oerr
		}
		if rp != nil {
			rp.SetLocalSchema("temp")
			c.stampConnState(rp)
			opened = append(opened, rp)
			// The TEMP database reports NO file, like C SQLite's
			// (sqlite3BtreeGetFilename over a zero-named pager).
			dbs = append(dbs, engine.AttachedDatabase{Name: "temp", Pager: rp, InMemory: true})
		}
	}
	for _, a := range c.attached {
		if err := c.ensureFileExistsPath(a.path); err != nil {
			cleanup()
			return nil, err
		}
		anw, aerr := c.sessionFor(a.path)
		if aerr != nil && errors.Is(aerr, engine.ErrBusy) && !c.routeNames(a.path) {
			continue // another connection's lock on a database the statement does not name
		}
		if aerr != nil {
			cleanup()
			return nil, aerr
		}
		rp, oerr := anw.ReadPager()
		if oerr != nil {
			cleanup()
			return nil, oerr
		}
		rp.SetLocalSchema(a.name)
		rp.SetInMemory(a.isMem) // see memdb.go's memBacked
		c.stampConnState(rp)    // carries PRAGMA trusted_schema too; see Conn.untrustedSchema
		rp.SetJournalMode(a.journalMode)
		rp.SetLockingModes(c.lockingDefault, a.lockingExclusive)
		opened = append(opened, rp)
		dbs = append(dbs, engine.AttachedDatabase{
			Name: a.name, Pager: rp,
			// A memory-backed attachment has a private temp file underneath and
			// reports no file at all, exactly as ATTACH ':memory:' does.
			Path: a.path, InMemory: c.memBacked(a.path),
		})
	}
	primary.SetAttachedDatabases(dbs)
	return cleanup, nil
}

// withAttachedReaders wires every ATTACHed database onto target as a read
// snapshot for the duration of ONE statement. It is a no-op on a connection with
// no attachments.
//
// Every statement that runs with MAIN as its primary goes through this,
// on the read path AND the write path, because a view or trigger body can
// reference attached databases even if the statement's own SQL text does not.
// Wiring unconditionally adds reach only; route(above) has already ensured every
// table the statement names belongs to main, so the attachments are consulted
// only for lookups inside views/triggers.
func (c *Conn) withAttachedReaders(target attachedReaderTarget) (release func(), err error) {
	// Nothing to wire is a genuine no-op, and it has to be: SetAttachedReaders
	// REPLACES the target's reader list, so wiring an empty one onto a write
	// session's snapshot would take away the TEMP database the session put
	// there itself (SnapshotPager) -- which is why OwnsTempDatabase is part of
	// the test and not just "c.temp == nil".
	if len(c.attached) == 0 && (c.temp == nil || target.OwnsTempDatabase()) {
		return func() {}, nil
	}
	closeAll, err := c.wireAttachedReaders(target)
	if err != nil {
		return nil, err
	}
	return func() {
		target.SetAttachedReaders(nil, nil)
		closeAll()
	}, nil
}

// crossDBQuery runs a genuine cross-database read -- a SELECT whose FROM items
// span two or more databases (e.g. "SELECT * FROM main.a JOIN aux.b ON ...") --
// by opening a reader per database (openCrossDBReaders) and running the
// statement once against the primary, whose resolveFrom routes each table to
// its owning file. It is attempted by queryArgs ONLY when route declined the
// statement as cross-database AND no explicit transaction is open (a
// cross-database read mid-transaction stays declined: this driver models a
// transaction as one held session on the main file). A cross-database shape the
// engine cannot serve (a view whose body itself crosses databases, ...) surfaces
// as an ordinary error from QueryArgs -- never a wrong result.
func (c *Conn) crossDBQuery(sqlText string, args []engine.Value) (driver.Rows, error) {
	primary, closeAll, err := c.openCrossDBReaders()
	if err != nil {
		return nil, err
	}
	defer closeAll()
	cols, rows, err := primary.QueryArgs(sqlText, args)
	if err != nil {
		return nil, err
	}
	r := &Rows{cols: cols, rows: rows}
	c.holdReadLocks(r, sqlText)
	return r, nil
}

// crossDBExec runs a genuine cross-database DML statement -- one whose write
// TARGET is a single database but whose source SELECT / subquery reads span
// others: "INSERT INTO t SELECT ... FROM other.s", "UPDATE t SET x=(SELECT ..
// FROM other.s)", "DELETE FROM t WHERE .. IN (SELECT FROM other.s)". A single
// INSERT/UPDATE/DELETE writes only its own target table, so exactly ONE database
// is ever written; every other referenced database is a read. It opens the
// target for writing, wires each OTHER referenced database onto it as a read
// snapshot (SetAttachedReaders, so the write path's own execSelect routes each
// foreign table to the reader that owns it -- see engine/cross_db.go), runs the
// statement, and commits (autocommit) -- the exact mirror of execArgs's
// autocommit path, extended with the read snapshots.
//
// It is attempted by execArgs ONLY when route declined the statement as
// cross-database AND no explicit transaction is open. A cross-database write
// INSIDE an explicit transaction is DECLINED (route returns errCrossDB and
// execArgs surfaces it): this driver models a transaction as one held session
// on the main file and cannot guarantee an atomic commit across two files, so
// -- rather than fake atomicity -- it refuses cleanly.
func (c *Conn) crossDBExec(sqlText string, args []engine.Value) (driver.Result, error) {
	refs, understood, perr := engine.ReferencedTables(sqlText)
	if perr != nil || !understood || len(refs) == 0 {
		return nil, errCrossDB // not a routable DML: keep declining
	}
	// refs[0] is the DML target (ReferencedTables appends it first); it names the
	// single database this statement writes.
	targetPath, targetSchema := c.ownerOf(refs[0])

	db, err := c.openWriteOrCreatePath(targetPath)
	if err != nil {
		return nil, err
	}
	db.SetLocalSchema(targetSchema)
	if targetPath == c.path && targetSchema != "" {
		defer db.SetLocalSchema("") // see dbForSchema
	}

	// Open a read snapshot for every OTHER referenced database.
	var opened []*engine.ReadOnlyPager
	var dbs []engine.AttachedDatabase
	closeReaders := func() {
		for _, p := range opened {
			p.Close()
		}
	}
	seen := map[string]bool{targetPath: true}
	for _, r := range refs {
		p, s := c.ownerOf(r)
		if seen[p] {
			continue
		}
		seen[p] = true
		if err := c.ensureFileExistsPath(p); err != nil {
			closeReaders()
			db.Discard()
			return nil, err
		}
		// The held session's reader for that file, like every other read on this
		// format: engine.Open cannot read a segment database at all.
		pnw, pnerr := c.sessionFor(p)
		if pnerr != nil {
			closeReaders()
			db.Discard()
			return nil, pnerr
		}
		rp, oerr := pnw.ReadPager()
		if oerr != nil {
			closeReaders()
			db.Discard()
			return nil, oerr
		}
		// The main file's ownerOf schema is "" -- but as a READER (when the write
		// target is an attached database) it must answer to the qualifier "main"
		// so a source reference like "main.dst" resolves to it. Register and set
		// its local schema as "main" in that case.
		name := s
		if name == "" {
			name = "main"
		}
		rp.SetLocalSchema(name)
		rp.SetInMemory(c.memBacked(p)) // see memdb.go's memBacked
		c.stampConnState(rp)           // carries PRAGMA trusted_schema too; see Conn.untrustedSchema
		opened = append(opened, rp)
		dbs = append(dbs, engine.AttachedDatabase{
			Name: name, Pager: rp, Path: p, InMemory: c.memBacked(p),
		})
	}
	db.SetAttachedDatabases(dbs)
	defer closeReaders()

	n, _, err := db.ExecArgs(sqlText, args)
	if err != nil {
		// Mirror execArgs's autocommit error handling: a RAISE(FAIL) trigger
		// error preserves the changes already applied (commit while reporting the
		// error); every other error discards the partial write.
		if engine.ErrorKeepsAutocommitChanges(err) {
			if cerr := c.commitSession(db); cerr != nil {
				c.discardSession(db)
			}
			return nil, err
		}
		c.discardSession(db)
		return nil, err
	}
	c.noteConnState(db) // see Conn.lastInsertRowid / engine/conn_state.go
	if err := c.commitSession(db); err != nil {
		return nil, err
	}
	return &execResult{rowsAffected: n, lastInsertID: c.lastInsertRowid}, nil
}

// ownerOf resolves one table reference to its owning database's (path, schema).
// Qualified references name their database directly; unqualified references
// resolve by SQLite's search order (sqlite3FindTable): temp, then main, then
// each attached database in attach order.
func (c *Conn) ownerOf(r engine.TableRef) (path, schema string) {
	if r.Schema != "" {
		if r33sIdentEq(r.Schema, "main") || r33sIdentEq(r.Schema, "temp") {
			return c.path, ""
		}
		if p, s, ok := c.dbForSchema(r.Schema); ok {
			return p, s
		}
		return c.path, "" // unknown database: main's engine reports it
	}
	// A temp object lives in the session, not in the main file, so dbHasTable
	// cannot see it.
	if c.tempHasTable(r.Table) || c.dbHasTable(c.path, r.Table) {
		return c.path, ""
	}
	for _, a := range c.attached {
		if c.dbHasTable(a.path, r.Table) {
			return a.path, a.name
		}
	}
	return c.path, ""
}

// ownerOfObject is the database an unqualified DROP or ALTER TABLE target of
// kind resolves to, temp first and then main (both "") and each attachment in
// order, or "" when none holds it and main's engine reports it.
func (c *Conn) ownerOfObject(kind, name string) string {
	types := []string{"table", "view"}
	if kind == "INDEX" || kind == "TRIGGER" {
		types = []string{strings.ToLower(kind)}
	}
	if c.tempHasTable(name, types...) || c.dbHasTable(c.path, name, types...) {
		return ""
	}
	for _, a := range c.attached {
		if c.dbHasTable(a.path, name, types...) {
			return a.name
		}
	}
	return ""
}

// tempHasTable reports whether this connection's TEMP database holds an object
// of one of types (a table or view when none is given) named tbl.
func (c *Conn) tempHasTable(tbl string, types ...string) bool {
	if !c.tempOpened {
		return false
	}
	nw, err := c.sessionFor(c.path)
	if err != nil {
		return false
	}
	rp, err := nw.TempPager()
	if err != nil || rp == nil {
		return false
	}
	defer rp.Close()
	return holdsObject(rp, tbl, types)
}

// holdsObject reports whether p's catalog has an object of one of types named
// tbl. No types means a table or a view: a view shadows a later database's
// table of the same name exactly as a table does, since both are in the one
// table hash sqlite3FindTable searches.
func holdsObject(p *engine.ReadOnlyPager, tbl string, types []string) bool {
	if len(types) == 0 {
		types = []string{"table", "view"}
	}
	rows, err := p.Schema()
	return err == nil && engine.CatalogHasObject(rows, tbl, types)
}

// dbForSchema maps a database qualifier to (path, schema). "main"/"temp" map to
// the main file; an attached name maps to its file. ok is false for an unknown
// name. Main's own file attached under another name maps to main's path,
// whose session is main's: a statement routed there takes the name for its
// run only, or "main" would stop resolving after it (#755).
func (c *Conn) dbForSchema(name string) (path, schema string, ok bool) {
	if r33sIdentEq(name, "main") || r33sIdentEq(name, "temp") {
		return c.path, "", true
	}
	for _, a := range c.attached {
		if r33sIdentEq(a.name, name) {
			return a.path, a.name, true
		}
	}
	return "", "", false
}

// attachedPragma parses a PRAGMA whose qualifier names an ATTACHed database
// and returns that database's path and name.
func (c *Conn) attachedPragma(sqlText string) (stmt *engine.PragmaStmt, path, schema string, ok bool) {
	if len(c.attached) == 0 || !isPragmaStmt(sqlText) {
		return nil, "", "", false
	}
	stmt, err := engine.ParsePragma(sqlText)
	if err != nil || stmt.Schema == "" {
		return nil, "", "", false
	}
	path, schema, ok = c.dbForSchema(stmt.Schema)
	return stmt, path, schema, ok && schema != ""
}

// queryAttachedPragma answers a PRAGMA about an ATTACHed database from that
// database's own session, which holds the open transaction's writes to it.
func (c *Conn) queryAttachedPragma(sqlText string, args []engine.Value, path, schema string) (driver.Rows, error) {
	if err := c.ensureFileExistsPath(path); err != nil {
		return nil, err
	}
	nw, err := c.sessionFor(path)
	if err != nil {
		return nil, err
	}
	pager, err := nw.ReadPager()
	if err != nil {
		return nil, err
	}
	defer pager.Close()
	pager.SetLocalSchema(schema)
	c.stampReadPager(pager, path)
	if a := c.attachmentAt(path); a != nil {
		pager.SetJournalMode(a.journalMode)
	}
	cols, rows, err := pager.QueryArgs(sqlText, args)
	if err != nil {
		return nil, err
	}
	return c.rowsWithDeclTypes(pager, sqlText, cols, rows), nil
}

// dbHasTable reports whether the database file at path contains an object of
// one of types (a table or view when none is given) named tbl
// (case-insensitive). A missing or empty file has none.
func (c *Conn) dbHasTable(path, tbl string, types ...string) bool {
	// Inside a transaction the held session's own catalog is the truth: a table
	// it created or dropped is not in the file yet, and resolving against the
	// file sent "BEGIN; CREATE TABLE t2(..); INSERT INTO t2 .." to an
	// attachment's committed t2.
	if c.tx != nil {
		nw := c.ndbs[path]
		if path == c.path {
			nw = c.ndb
		}
		if nw != nil && nw.InTransaction() {
			if rp, err := nw.ReadPager(); err == nil {
				defer rp.Close()
				if _, serr := rp.Schema(); serr == nil {
					return holdsObject(rp, tbl, types)
				}
			}
		}
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() == 0 {
		return false
	}
	p, err := engine.Open(path)
	if err != nil {
		return false
	}
	defer p.Close()
	return holdsObject(p, tbl, types)
}

// r33sIdentEq and r33sFoldIdent fold identifiers the way SQLite does:
// byte-wise through sqlite3UpperToLower (global.c:24), which only maps
// 'A'-'Z' to 'a'-'z'. strings.EqualFold applies Unicode folding, which
// would incorrectly collapse other character pairs SQLite keeps distinct.
func r33sIdentEq(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func r33sFoldIdent(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			b := []byte(s)
			for ; i < len(b); i++ {
				if b[i] >= 'A' && b[i] <= 'Z' {
					b[i] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}
