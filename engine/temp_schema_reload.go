package engine

import "strings"

// "PRAGMA temp.cache_size" is Schema.cache_size of db->aDb[1]. It starts at 0
// and only sqlite3InitOne gives it the default, when it reads the temp schema
// with the temp database open (prepare.c). A temp_store change closes the
// database and resets the schema (invalidateTempStorage), so that read happens
// again: at the next statement that calls sqlite3ReadSchema, which keeps 0 if
// temp is still closed then. The reset keeps the old schema cookie, so a
// statement that later verifies the new database's cookie finds a mismatch and
// reads the schema once more, with temp open.

// The other resets of every schema (VACUUM, a rollback over a schema change,
// writable_schema=RESET) leave temp open and lead to the same read.
//
// Every reset reaches main and the attached databases too, which are always
// open: the same read gives a cache_size of 0 the default there as well.

// ResetSchemas records sqlite3ResetAllSchemasOfConnection. hadCookie says it
// closed the temp database and its schema cookie was not 0.
func (st *PragmaConnState) ResetSchemas(hadCookie bool) {
	st.tempUnloaded, st.othersUnloaded = true, true
	st.tempStaleCookie = st.tempStaleCookie || hadCookie
}

// ReloadSchema reads the schema of database schema, then temp's, at once:
// ALTER TABLE's OP_ParseSchema of each (renameReloadSchema, alter.c), or the
// reprepare after OP_Transaction found main's cookie stale and reset the two
// (sqlite3ResetOneSchema).
func (st *PragmaConnState) ReloadSchema(schema string, tempOpen bool) {
	if key := pragmaTuningKey(schema, "cache_size"); key != pragmaTuningKey("temp", "cache_size") {
		st.defaultCacheSize(key)
		st.mainStaleCookie = st.mainStaleCookie && key != pragmaTuningKey("main", "cache_size")
	}
	st.tempUnloaded = true
	st.loadSchemas(tempOpen)
}

// StaleMainCookie records that main's schema cookie no longer matches the one
// its schema was read with: "PRAGMA schema_version=N" stores N-1 as that one
// (pragma.c gives OP_SetCookie P5 1), and another connection's schema change
// moves the file's.
func (st *PragmaConnState) StaleMainCookie() { st.mainStaleCookie = true }

// MainCookieStale reports whether main's schema cookie is stale.
func (st *PragmaConnState) MainCookieStale() bool { return st != nil && st.mainStaleCookie }

// CheckMainCookie applies a statement that ran while main's cookie was stale.
// checked says it verified that cookie, which resets main's and temp's schemas
// for its reprepare to read; known says whether that could be told.
func (st *PragmaConnState) CheckMainCookie(checked, known, tempOpen bool) {
	switch {
	case checked:
		st.ReloadSchema("main", tempOpen)
	case !known:
		st.mainStaleCookie = false
	}
}

// PrepareTempSchema applies what preparing sqlText does to a reset temp schema.
// tempOpen says the temp database was open before the statement.
func (st *PragmaConnState) PrepareTempSchema(sqlText string, tempOpen bool) {
	if st == nil || !st.tempUnloaded && !st.tempStaleCookie {
		return
	}
	text, _ := splitExplain(strings.TrimSpace(sqlText))
	if stmt, err := ParsePragma(text); err == nil {
		if !pragmaNeedsSchema[stmt.Name] {
			return
		}
		st.loadSchemas(tempOpen || isTempSchemaQualifier(stmt.Schema))
		if stmt.Schema == "" && (stmt.Name == "integrity_check" || stmt.Name == "quick_check") {
			st.verifyTempSchema()
		}
		return
	}
	// CREATE TEMP reads the schema before it opens temp, like any other.
	switch {
	case st.tempStaleCookie && r35aStatementOpensTempDatabase(text):
		st.verifyTempSchema()
	case statementReadsSchema(text):
		st.loadSchemas(tempOpen)
	}
}

// loadSchemas is sqlite3Init: it reads every schema that was reset, main and
// the attached databases first, temp last.
func (st *PragmaConnState) loadSchemas(tempOpen bool) {
	if !st.tempUnloaded {
		return
	}
	st.tempUnloaded = false
	tempKey := pragmaTuningKey("temp", "cache_size")
	if st.othersUnloaded {
		st.othersUnloaded, st.mainStaleCookie = false, false
		for key := range st.Values {
			if key != tempKey && strings.HasSuffix(key, ".cache_size") {
				st.defaultCacheSize(key)
			}
		}
	}
	if !tempOpen {
		return
	}
	st.tempStaleCookie = false
	st.defaultCacheSize(tempKey)
}

// defaultCacheSize is sqlite3InitOne giving a cache_size of 0 the default.
// Only temp's starts at 0; any other database's is 0 only when set so.
func (st *PragmaConnState) defaultCacheSize(key string) {
	v, set := st.Values[key]
	if v != 0 || !set && key != pragmaTuningKey("temp", "cache_size") {
		return
	}
	if st.Values == nil {
		st.Values = map[string]int64{}
	}
	st.Values[key] = pragmaTuningDefault("cache_size", false, false)
}

func (st *PragmaConnState) verifyTempSchema() {
	if st.tempStaleCookie {
		st.tempUnloaded = true
		st.loadSchemas(true)
	}
}

// pragmaNeedsSchema is pragma.c's PragFlg_NeedSchema (tool/mkpragmatab.tcl).
var pragmaNeedsSchema = map[string]bool{
	"auto_vacuum": true, "cache_size": true, "default_cache_size": true,
	"foreign_key_check": true, "foreign_key_list": true, "incremental_vacuum": true,
	"index_info": true, "index_list": true, "index_xinfo": true,
	"integrity_check": true, "journal_mode": true, "max_page_count": true,
	"optimize": true, "page_count": true, "quick_check": true, "stats": true,
	"synchronous": true, "table_info": true, "table_list": true,
	"table_xinfo": true, "wal_checkpoint": true,
}

// statementReadsSchema reports whether preparing sqlText, not a PRAGMA, calls
// sqlite3ReadSchema: it names a table, or is DDL.
func statementReadsSchema(sqlText string) bool {
	if refs, understood, err := ReferencedTables(sqlText); understood {
		return err == nil && len(refs) > 0
	}
	toks, err := lex(sqlText)
	if err != nil || len(toks) == 0 {
		return false
	}
	for _, kw := range []string{"CREATE", "DROP", "ALTER", "ATTACH", "DETACH", "ANALYZE", "REINDEX"} {
		if toks[0].isKw(kw) {
			return true
		}
	}
	return false
}

// MainCookieChecked reports whether sqlText, which ended with failed, had C
// verify main's schema cookie: sqlite3FinishCoding codes OP_Transaction with P5
// for each database whose tables the statement reads or writes (build.c). known
// is false where the text and this catalog cannot tell.
func (db *DB) MainCookieChecked(sqlText string, failed error) (checked, known bool) {
	trimmed := strings.TrimSpace(sqlText)
	verb, ok := db.leadingVerb(trimmed)
	if !ok {
		return false, false
	}
	if failed != nil {
		return mainCookieCheckedOnError(verb, trimmed, failed.Error())
	}
	switch verb {
	case "SELECT", "VALUES":
		toks, err := lex(trimmed)
		if err != nil {
			return false, false
		}
		hasFrom := false
		for i, t := range toks {
			// "x IN tbl" names a table without a FROM.
			if t.kind == tkIdent && !t.quoted && t.isKw("IN") && i+1 < len(toks) && toks[i+1].text != "(" {
				return false, false
			}
			hasFrom = hasFrom || t.kind == tkIdent && !t.quoted && t.isKw("FROM")
		}
		if !hasFrom {
			return false, true
		}
		stmt, err := ParseSelect(trimmed)
		if err != nil || len(stmt.CTEs) != 0 || len(stmt.From) == 0 {
			return false, false
		}
		// The first FROM item: no join optimization drops it.
		it := stmt.From[0]
		if it.Subquery == nil && !it.TableFunc && db.namesMainObject(it.Schema, it.Table, true) {
			return true, true
		}
	case "INSERT", "REPLACE", "UPDATE", "DELETE":
		refs, understood, err := ReferencedTables(trimmed)
		if understood && err == nil && len(refs) > 0 && db.namesMainObject(refs[0].Schema, refs[0].Table, false) {
			return true, true
		}
	case "CREATE":
		// sqlite3StartTable and sqlite3CreateIndex begin a write on the
		// database they create in, an index's being its table's.
		toks, err := lex(trimmed)
		if err != nil || len(toks) < 3 {
			return false, false
		}
		i, index := 1, toks[1].isKw("UNIQUE")
		if index {
			i++
		}
		switch {
		case toks[i].isKw("INDEX"):
			index = true
		case index || !toks[i].isKw("TABLE") && !toks[i].isKw("VIEW"):
			return false, false
		}
		i++
		if i < len(toks) && toks[i].isKw("IF") {
			i += 3
		}
		schema := ""
		if i+1 < len(toks) && toks[i+1].kind == tkPunct && toks[i+1].text == "." {
			schema, i = toks[i].text, i+2
		}
		switch {
		case schema != "" && !equalFoldName(schema, "main"):
			return false, false
		case !index:
			return true, true
		case i+2 >= len(toks) || !toks[i+1].isKw("ON") || toks[i+2].kind != tkIdent:
			return false, false
		case db.namesMainObject(schema, toks[i+2].text, false):
			return true, true
		case schema == "" && db.findTableMetaIn(scopeTemp, toks[i+2].text) != nil:
			return false, true
		}
	case "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE", "ATTACH", "DETACH":
		return false, true
	case "PRAGMA":
		// No transaction on main (mainReadTxnPragmaNo), or one without P5.
		stmt, err := ParsePragma(trimmed)
		if err != nil {
			return false, false
		}
		switch stmt.Name {
		case "schema_version", "user_version", "application_id", "data_version":
			return false, true
		}
		return false, mainReadTxnPragmaNo[stmt.Name] || unknownPragmaIsNoop(stmt.Name)
	}
	return false, false
}

// mainCookieCheckedOnError answers MainCookieChecked for a statement that
// failed to prepare, which ran no OP_Transaction. C checks every cookie after an
// error only when a stale schema may explain it (Parse.checkSchema, then
// schemaIsValid in prepare.c): an unknown name, or a table or view name taken.
func mainCookieCheckedOnError(verb, sqlText, msg string) (checked, known bool) {
	for _, s := range []string{"no such table: ", "no such view: ", "no such index: ", "no such trigger: "} {
		if strings.Contains(msg, s) {
			return true, true
		}
	}
	switch verb {
	case "SELECT", "VALUES", "INSERT", "REPLACE", "UPDATE", "DELETE":
		for _, s := range []string{"no such column: ", "ambiguous column name: ", " has no column named "} {
			if strings.Contains(msg, s) {
				return true, true
			}
		}
		for _, s := range []string{"syntax error", "incomplete input", "unrecognized token", "no such function: ",
			"wrong number of arguments to function ", " values were supplied", "misuse of aggregate"} {
			if strings.Contains(msg, s) {
				return false, true
			}
		}
	case "CREATE":
		// sqlite3StartTable's begin_table_error.
		toks, err := lex(sqlText)
		if err != nil || len(toks) < 3 {
			return false, false
		}
		kind := toks[1]
		if kind.isKw("TEMP") || kind.isKw("TEMPORARY") {
			kind = toks[2]
		}
		if (kind.isKw("TABLE") || kind.isKw("VIEW")) &&
			(strings.Contains(msg, " already exists") || strings.Contains(msg, "there is already an index named")) {
			return true, true
		}
	}
	return false, false
}

// namesMainObject reports whether schema.name resolves to one of main's tables
// (or views), or to main's schema table: unqualified, temp is searched first.
func (db *DB) namesMainObject(schema, name string, views bool) bool {
	switch {
	case schema == "":
		if db.findTableMetaIn(scopeTemp, name) != nil || db.findViewMetaIn(scopeTemp, name) != nil || db.findVtabMetaIn(scopeTemp, name) != nil {
			return false
		}
	case !equalFoldName(schema, "main"):
		return false
	}
	return isMainSchemaCatalogName(name) || db.findTableMetaIn(scopeMain, name) != nil ||
		views && db.findViewMetaIn(scopeMain, name) != nil
}
