package engine

import (
	"errors"
	"slices"
	"strings"
)

// Which schema cookies a statement verifies, for the statements whose
// programs do not say (CookieTrace does for SELECT, VALUES, WITH and the
// writes): C codes the check in sqlite3BeginWriteOperation and
// sqlite3CodeVerifySchema, which the DDL entry points (build.c), ANALYZE,
// REINDEX and pragma.c call case by case. A mismatch resets that database's
// schema and temp's (sqlite3ResetOneSchema) before the statement runs.

// CookieCatalog is the connection's attached databases, which names resolve
// to after temp and main.
type CookieCatalog interface {
	// AttachedNames lists them in attach order.
	AttachedNames() []string
	// HasObject reports whether attached database schema holds an object of
	// one of types ("table", "view", "index", "trigger") named name; an empty
	// name asks for any.
	HasObject(schema, name string, types ...string) bool
	// TempOpen reports whether the temp database is open.
	TempOpen() bool
}

// CookieVerdict is which databases' cookies a statement verifies when it
// prepares: Sure ones whenever it runs, Maybe ones unless C optimizes the
// code naming them away. All is a statement this cannot read, which may
// verify any. Names are lower case.
type CookieVerdict struct {
	Sure, Maybe []string
	All         bool
}

func (v *CookieVerdict) add(name string, sure bool) {
	name = r33sFoldIdent(name)
	if sure {
		if !containsName(v.Sure, name) {
			v.Sure = append(v.Sure, name)
		}
		return
	}
	if !containsName(v.Maybe, name) {
		v.Maybe = append(v.Maybe, name)
	}
}

func containsName(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// CookieErrCheck is what a statement that failed did to the schema cookies.
type CookieErrCheck uint8

const (
	// CookieErrRan failed at run time, after its OP_Transactions.
	CookieErrRan CookieErrCheck = iota
	// CookieErrPrepare failed to prepare, checking nothing.
	CookieErrPrepare
	// CookieErrAll failed to prepare with Parse.checkSchema set, so
	// schemaIsValid (prepare.c) checks every database's cookie.
	CookieErrAll
	// CookieErrUnknown cannot be told.
	CookieErrUnknown
	// CookieErrPerhapsRan is CookieErrRan or CookieErrPrepare.
	CookieErrPerhapsRan
)

type cookieWalker struct {
	db   *DB
	cat  CookieCatalog
	v    CookieVerdict
	post bool // classifying after the statement ran, against the catalog it left
}

// CookieProgramVerb reports whether the programs sqlText compiles to say what
// it verifies (CookieTrace): a query, a write, or the SELECT of a CREATE
// TABLE ... AS.
func CookieProgramVerb(sqlText string) bool {
	switch verb, _ := LeadingStatementVerb(strings.TrimSpace(sqlText)); verb {
	case "SELECT", "VALUES", "WITH", "INSERT", "REPLACE", "UPDATE", "DELETE":
		return true
	case "CREATE":
		return cookieCreatesTableAs(sqlText)
	}
	return false
}

// cookieCreatesTableAs reports a CREATE TABLE ... AS SELECT.
func cookieCreatesTableAs(text string) bool {
	toks, err := cookieLex(strings.TrimSpace(text))
	if err != nil || !slices.ContainsFunc(toks[1:min(len(toks), 3)], func(t token) bool { return cookieKw(t, "TABLE") }) {
		return false
	}
	for j := 2; j+1 < len(toks); j++ {
		if toks[j].kind == tkPunct && toks[j].text == "(" {
			return false
		}
		if cookieKw(toks[j], "AS") {
			return cookieKw(toks[j+1], "SELECT") || cookieKw(toks[j+1], "VALUES") || cookieKw(toks[j+1], "WITH")
		}
	}
	return false
}

// CookiesVerified classifies sqlText, a statement CookieProgramVerb leaves
// out, against this catalog and cat's. after says it has already run.
func (db *DB) CookiesVerified(sqlText string, cat CookieCatalog, after bool) CookieVerdict {
	w := &cookieWalker{db: db, cat: cat, post: after}
	w.statement(strings.TrimSpace(sqlText))
	return w.v
}

func (w *cookieWalker) statement(text string) {
	verb, ok := LeadingStatementVerb(text)
	if !ok {
		w.v.All = true
		return
	}
	switch verb {
	case "SELECT", "VALUES", "WITH", "INSERT", "REPLACE", "UPDATE", "DELETE":
	case "CREATE":
		w.create(text)
	case "DROP":
		w.drop(text)
	case "ALTER":
		toks, err := cookieLex(text)
		if err != nil || len(toks) < 3 || !cookieKw(toks[1], "TABLE") {
			w.v.All = true
			return
		}
		schema, name, _ := cookieTwoPart(toks, 2)
		if db, kind := w.resolve(schema, name); kind == "table" {
			w.v.add(db, true)
		} else {
			w.v.All = true
		}
	case "ANALYZE":
		w.analyze(text)
	case "REINDEX":
		w.reindex(text)
	case "PRAGMA":
		stmt, err := ParsePragma(text)
		if err != nil {
			w.v.All = true
			return
		}
		w.pragma(stmt)
	case "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE", "ATTACH", "DETACH", "VACUUM", "EXPLAIN":
		// No OP_Transaction with P5, or no program run (EXPLAIN).
	default:
		w.v.All = true
	}
}

// databases lists every open database: main, temp when open, the attached.
func (w *cookieWalker) databases(tempOpen bool) []string {
	out := []string{"main"}
	if tempOpen {
		out = append(out, "temp")
	}
	if w.cat != nil {
		out = append(out, w.cat.AttachedNames()...)
	}
	return out
}

// verifyNamed is sqlite3CodeVerifyNamedSchema: the database schema, or every
// open one. Temp is named even when closed, where it has no stale cookie.
func (w *cookieWalker) verifyNamed(schema string, sure bool) {
	if schema != "" {
		if db, ok := w.database(schema); ok {
			w.v.add(db, sure)
		}
		return
	}
	for _, d := range w.databases(true) {
		w.v.add(d, sure)
	}
}

// database maps a qualifier to the database it names.
func (w *cookieWalker) database(schema string) (string, bool) {
	switch {
	case equalFoldName(schema, "main"):
		return "main", true
	case isTempSchemaQualifier(schema):
		return "temp", true
	}
	if w.cat != nil {
		for _, a := range w.cat.AttachedNames() {
			if equalFoldName(a, schema) {
				return a, true
			}
		}
	}
	return "", false
}

// resolve finds what schema.name names among tables, views and virtual
// tables, searching temp, main, then the attached databases (sqlite3FindTable).
// kind is "table" (a table or virtual table), "view", "eponymous", or "".
func (w *cookieWalker) resolve(schema, name string) (db, kind string) {
	if schema != "" {
		d, ok := w.database(schema)
		switch {
		case ok && (isMainSchemaCatalogName(name) || isTempSchemaCatalogName(name)):
			return d, "table"
		case ok:
			if k := w.kindIn(d, name); k != "" {
				return d, k
			}
		}
		// sqlite3LocateTable finds an eponymous table whatever the qualifier.
		if cookieEponymous(name) {
			return "main", "eponymous"
		}
		return "", ""
	}
	switch {
	case isTempSchemaCatalogName(name):
		return "temp", "table"
	case isMainSchemaCatalogName(name):
		return "main", "table"
	}
	for _, d := range []string{"temp", "main"} {
		if k := w.kindIn(d, name); k != "" {
			return d, k
		}
	}
	if w.cat != nil {
		for _, a := range w.cat.AttachedNames() {
			if k := w.kindIn(a, name); k != "" {
				return a, k
			}
		}
	}
	if cookieEponymous(name) {
		return "main", "eponymous"
	}
	return "", ""
}

func (w *cookieWalker) kindIn(d, name string) string {
	switch d {
	case "main", "temp":
		scope := scopeMain
		if d == "temp" {
			scope = scopeTemp
		}
		switch {
		case w.db == nil:
		case w.db.findTableMetaIn(scope, name) != nil, w.db.findVtabMetaIn(scope, name) != nil:
			return "table"
		case w.db.findViewMetaIn(scope, name) != nil:
			return "view"
		}
		return ""
	}
	if w.cat != nil {
		if w.cat.HasObject(d, name, "table") {
			return "table"
		}
		if w.cat.HasObject(d, name, "view") {
			return "view"
		}
	}
	return ""
}

// cookieEponymous reports a module whose eponymous table lives in main's
// schema (sqlite3VtabEponymousTableInit): json_each, json_tree, and the
// pragma virtual tables.
func cookieEponymous(name string) bool {
	n := r33sFoldIdent(name)
	return n == "json_each" || n == "json_tree" || strings.HasPrefix(n, "pragma_")
}

// cookieLex is lex without the end token and a closing semicolon.
func cookieLex(text string) ([]token, error) {
	toks, err := lex(text)
	for len(toks) > 0 && (toks[len(toks)-1].kind == tkEOF || toks[len(toks)-1].kind == tkPunct && toks[len(toks)-1].text == ";") {
		toks = toks[:len(toks)-1]
	}
	if err == nil && len(toks) == 0 {
		err = errors.New("empty statement")
	}
	return toks, err
}

func cookieKw(t token, kw string) bool { return t.kind == tkIdent && !t.quoted && t.isKw(kw) }

// cookieTwoPart reads "[schema.]name" at toks[i].
func cookieTwoPart(toks []token, i int) (schema, name string, next int) {
	if i >= len(toks) {
		return "", "", i
	}
	if i+2 < len(toks) && toks[i+1].kind == tkPunct && toks[i+1].text == "." {
		return toks[i].text, toks[i+2].text, i + 3
	}
	return "", toks[i].text, i + 1
}

func (w *cookieWalker) create(text string) {
	toks, err := cookieLex(text)
	if err != nil || len(toks) < 3 {
		w.v.All = true
		return
	}
	i, temp := 1, false
	if cookieKw(toks[i], "TEMP") || cookieKw(toks[i], "TEMPORARY") {
		i, temp = i+1, true
	}
	if cookieKw(toks[i], "UNIQUE") || cookieKw(toks[i], "VIRTUAL") {
		i++
	}
	if i >= len(toks) {
		w.v.All = true
		return
	}
	kind := strings.ToUpper(toks[i].text)
	i++
	ifNotExists := i+2 < len(toks) && cookieKw(toks[i], "IF")
	if ifNotExists {
		i += 3
	}
	schema, name, next := cookieTwoPart(toks, i)
	if name == "" {
		w.v.All = true
		return
	}
	d := "main"
	if schema != "" {
		var ok bool
		if d, ok = w.database(schema); !ok {
			w.v.All = true
			return
		}
	}
	if temp {
		d = "temp"
	}
	switch kind {
	case "TABLE":
		// Its SELECT, if any, is a program (CookieProgramVerb).
		w.v.add(d, true)
	case "VIEW":
		w.v.add(d, true)
	case "INDEX", "TRIGGER":
		// The index or trigger goes to its table's database when that is temp
		// and the name is unqualified (sqlite3CreateIndex, sqlite3BeginTrigger).
		for j := next; j+1 < len(toks); j++ {
			if cookieKw(toks[j], "ON") {
				tschema, tname, _ := cookieTwoPart(toks, j+1)
				if schema == "" && !temp && tschema == "" && w.kindIn("temp", tname) != "" {
					d = "temp"
				}
				break
			}
		}
		w.v.add(d, true)
	default:
		w.v.All = true
	}
}

// cookieTail is text from tok on.
func cookieTail(text string, tok token) string {
	if tok.Start >= 0 && tok.Start <= len(text) {
		return text[tok.Start:]
	}
	return text
}

func (w *cookieWalker) drop(text string) {
	toks, err := cookieLex(text)
	if err != nil || len(toks) < 3 {
		w.v.All = true
		return
	}
	kind := strings.ToUpper(toks[1].text)
	i := 2
	ifExists := i+1 < len(toks) && cookieKw(toks[i], "IF")
	if ifExists {
		i += 2
	}
	schema, name, _ := cookieTwoPart(toks, i)
	if w.post {
		// The object is gone, and with it which database held it.
		only := w.cat == nil || len(w.cat.AttachedNames()) == 0 && !w.cat.TempOpen()
		w.verifyNamed(schema, schema != "" || only)
		return
	}
	var d string
	switch kind {
	case "TABLE", "VIEW":
		var k string
		d, k = w.resolve(schema, name)
		if k != "table" && k != "view" {
			d = ""
		}
	case "INDEX":
		d = w.findNamed(schema, name, "index")
	case "TRIGGER":
		d = w.findNamed(schema, name, "trigger")
	default:
		w.v.All = true
		return
	}
	switch {
	case d != "":
		w.v.add(d, true)
	case ifExists:
		w.verifyNamed(schema, true)
	}
}

// findNamed is the database holding an index or trigger named name.
func (w *cookieWalker) findNamed(schema, name, typ string) string {
	has := func(d string) bool {
		switch d {
		case "main", "temp":
			if w.db == nil {
				return false
			}
			scope := scopeMain
			if d == "temp" {
				scope = scopeTemp
			}
			if typ == "index" {
				return w.db.findIndexMetaIn(scope, name) != nil
			}
			return w.db.findTriggerMetaIn(scope, name) != nil
		}
		return w.cat != nil && w.cat.HasObject(d, name, typ)
	}
	if schema != "" {
		if d, ok := w.database(schema); ok && has(d) {
			return d
		}
		return ""
	}
	for _, d := range w.databases(true) {
		if has(d) {
			return d
		}
	}
	return ""
}

// analyze is sqlite3Analyze: every database but temp, one named database, or
// the database of one table or index.
func (w *cookieWalker) analyze(text string) {
	toks, err := cookieLex(text)
	if err != nil {
		w.v.All = true
		return
	}
	if len(toks) == 1 {
		for _, d := range w.databases(false) {
			w.v.add(d, true)
		}
		return
	}
	schema, name, _ := cookieTwoPart(toks, 1)
	if schema == "" {
		if d, ok := w.database(name); ok {
			w.v.add(d, true)
			return
		}
	}
	if d := w.findNamed(schema, name, "index"); d != "" {
		w.v.add(d, true)
		return
	}
	if d, k := w.resolve(schema, name); k == "table" {
		w.v.add(d, true)
		return
	}
	w.v.All = true
}

// reindex is sqlite3Reindex: a write on each database holding an index it
// rebuilds. An unqualified name is a collation first.
func (w *cookieWalker) reindex(text string) {
	toks, err := cookieLex(text)
	if err != nil {
		w.v.All = true
		return
	}
	// has reports whether d holds an index on table (any, for "") using
	// collation coll (any, for "").
	has := func(d, table, coll string) (yes, known bool) {
		if d != "main" && d != "temp" || w.db == nil {
			return false, false
		}
		for _, ix := range w.db.indexes {
			if ix.isTemp != (d == "temp") || table != "" && !equalFoldName(ix.table, table) {
				continue
			}
			if coll == "" || slices.ContainsFunc(ix.colCollation, func(c string) bool { return equalFoldName(c, coll) }) {
				return true, true
			}
		}
		return false, true
	}
	addIf := func(d, table, coll string) {
		switch yes, known := has(d, table, coll); {
		case !known:
			w.v.add(d, false)
		case yes:
			w.v.add(d, true)
		}
	}
	if len(toks) == 1 {
		for _, d := range w.databases(true) {
			addIf(d, "", "")
		}
		return
	}
	schema, name, _ := cookieTwoPart(toks, 1)
	if schema == "" && (equalFoldName(name, "binary") || equalFoldName(name, "nocase") || equalFoldName(name, "rtrim")) {
		for _, d := range w.databases(true) {
			addIf(d, "", name)
		}
		return
	}
	if d, k := w.resolve(schema, name); k == "table" {
		addIf(d, name, "")
		return
	}
	if d := w.findNamed(schema, name, "index"); d != "" {
		w.v.add(d, true)
		return
	}
	w.v.All = true
}

// pragma is pragma.c's sqlite3CodeVerifySchema and
// sqlite3CodeVerifyNamedSchema calls, per pragma.
func (w *cookieWalker) pragma(stmt *PragmaStmt) {
	d := "main"
	if stmt.Schema != "" {
		var ok bool
		if d, ok = w.database(stmt.Schema); !ok {
			w.v.All = true
			return
		}
	}
	arg := strings.TrimSpace(stmt.ValueText)
	switch stmt.Name {
	case "page_count", "max_page_count", "incremental_vacuum":
		w.v.add(d, true)
	case "table_info", "table_xinfo":
		if stmt.HasValue {
			w.verifyNamed(stmt.Schema, true)
		}
	case "table_list":
		w.verifyNamed(stmt.Schema, true)
	case "integrity_check", "quick_check":
		if stmt.Schema != "" {
			w.v.add(d, true)
		} else {
			w.verifyNamed("", true)
		}
	case "optimize":
		if stmt.Schema != "" {
			if d != "temp" {
				w.v.add(d, true)
			}
		} else {
			for _, x := range w.databases(false) {
				w.v.add(x, true)
			}
		}
	case "index_info", "index_xinfo":
		if !stmt.HasValue {
			return
		}
		if x := w.findNamed(stmt.Schema, arg, "index"); x != "" {
			w.v.add(x, true)
		} else if x, k := w.resolve(stmt.Schema, arg); k == "table" && w.withoutRowid(x, arg) {
			w.v.add(x, true)
		}
	case "index_list":
		if !stmt.HasValue {
			return
		}
		if x, k := w.resolve(stmt.Schema, arg); k == "table" || k == "view" {
			w.v.add(x, true)
		}
	case "foreign_key_list":
		if !stmt.HasValue {
			return
		}
		if x, k := w.resolve(stmt.Schema, arg); k == "table" {
			w.foreignKeysOf(x, arg, true)
		}
	case "foreign_key_check":
		if stmt.HasValue {
			if x, k := w.resolve(stmt.Schema, arg); k == "table" {
				w.foreignKeysOf(x, arg, true)
			}
			return
		}
		w.foreignKeysOf(d, "", true)
	}
}

func (w *cookieWalker) withoutRowid(d, name string) bool {
	if w.db == nil || d != "main" && d != "temp" {
		return false
	}
	scope := scopeMain
	if d == "temp" {
		scope = scopeTemp
	}
	t := w.db.findTableMetaIn(scope, name)
	return t != nil && t.withoutRowid
}

// foreignKeysOf adds d when table (any table of d, for "") declares a
// foreign key.
func (w *cookieWalker) foreignKeysOf(d, table string, sure bool) {
	if w.db == nil || d != "main" && d != "temp" {
		w.v.add(d, false)
		return
	}
	for _, t := range w.db.tables {
		if t.isTemp != (d == "temp") || table != "" && !equalFoldName(t.name, table) {
			continue
		}
		if len(w.db.fkOf(t)) > 0 {
			w.v.add(d, sure)
			return
		}
		if r35aContainsFold(t.sql, "references") {
			w.v.add(d, false)
		}
	}
}

// CookieCheckOfError classifies a statement that failed with err.
func CookieCheckOfError(sqlText string, err error) CookieErrCheck {
	verb, _ := LeadingStatementVerb(strings.TrimSpace(sqlText))
	declined := errors.Is(err, errVDBEUnsupported) || strings.Contains(err.Error(), "unsupported")
	if verb == "PRAGMA" {
		// No pragma sets checkSchema, and one this declines is one C runs.
		switch {
		case declined:
			return CookieErrRan
		case cookieMessageIn(err.Error(), cookiePrepareErrors):
			return CookieErrPrepare
		}
		return CookieErrPerhapsRan
	}
	if declined {
		return CookieErrUnknown
	}
	if _, ok := asRaiseError(err); ok {
		return CookieErrRan
	}
	var cf *conflictFailErr
	var st *strictTypeError
	if errors.As(err, &cf) || errors.As(err, &st) {
		return CookieErrRan
	}
	msg := err.Error()
	if cookieMessageIn(msg, cookieRunErrors) {
		return CookieErrRan
	}
	for _, s := range []string{"no such table: ", "no such view: ", "no such index: ", "no such trigger: ",
		"ambiguous column name: ", " has no column named "} {
		if strings.Contains(msg, s) {
			return CookieErrAll
		}
	}
	if strings.Contains(msg, "no such column: ") {
		if verb == "ALTER" {
			return CookieErrPrepare
		}
		return CookieErrAll
	}
	if verb == "CREATE" && cookieCreatesTable(sqlText) {
		// sqlite3StartTable's begin_table_error.
		for _, s := range []string{" already exists", "there is already an index named", "object name reserved for internal use"} {
			if strings.Contains(msg, s) {
				return CookieErrAll
			}
		}
	}
	for _, s := range cookiePrepareErrors {
		if strings.Contains(msg, s) {
			return CookieErrPrepare
		}
	}
	return CookieErrUnknown
}

func cookieMessageIn(msg string, list []string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return strings.Contains(msg, s) })
}

func cookieCreatesTable(text string) bool {
	toks, err := cookieLex(strings.TrimSpace(text))
	if err != nil {
		return false
	}
	for _, t := range toks[1:min(len(toks), 4)] {
		if cookieKw(t, "TABLE") || cookieKw(t, "VIEW") {
			return true
		}
	}
	return false
}

// cookieRunErrors are errors a statement raises while it runs.
var cookieRunErrors = []string{
	"constraint failed", "datatype mismatch", "integer overflow", "too big", "cannot store ",
	"malformed JSON", "JSON path", "JSON cannot", "bad JSON", "error in ",
	"too many levels of trigger recursion", "must be a non-negative integer", "must be a positive integer",
	"Cannot add a REFERENCES column", "Cannot add a NOT NULL column", "Cannot add a column with non-constant default",
	"cannot add a STORED column",
}

// cookiePrepareErrors are errors sqlite3_prepare reports without
// Parse.checkSchema.
var cookiePrepareErrors = []string{
	"syntax error", "incomplete input", "unrecognized token", "no such function: ",
	"wrong number of arguments to function ", "misuse of aggregate", "misuse of window function",
	" values were supplied", "values for ", "already exists", "there is already ", "duplicate column name",
	"no such collation sequence", "too many columns", "term out of range",
	"does not match any column", "do not have the same number of result columns", "row value misused",
	"sub-select returns", "unknown database", "no such database", "may not be", "cannot ", "Cannot ",
	"temporary table name must be unqualified", "not authorized", "is not a function",
	"only a single result allowed", "a GROUP BY clause is required", "aggregate functions are not allowed",
	"HAVING clause on a non-aggregate query", "DISTINCT aggregates must have exactly one argument",
	"no tables specified", "parser stack overflow", "ON clause references tables to its right",
	"a NATURAL join may not have", "too many terms in", "Expression tree is too large",
	"variable number must be between", "too many SQL variables", "unable to identify the object to be reindexed",
	"use DROP ", "AUTOINCREMENT is only allowed", "foreign key mismatch", "too many arguments on ", "has more than one primary key", "unknown table option",
}
