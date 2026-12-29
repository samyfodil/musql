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

// ResetTempSchema records a reset of the temp schema. hadCookie says it closed
// the temp database and its schema cookie was not 0.
func (st *PragmaConnState) ResetTempSchema(hadCookie bool) {
	st.tempUnloaded = true
	st.tempStaleCookie = st.tempStaleCookie || hadCookie
}

// ReloadTempSchema is ALTER TABLE's OP_ParseSchema of the temp database, which
// reads its schema at once.
func (st *PragmaConnState) ReloadTempSchema(tempOpen bool) {
	st.tempUnloaded = true
	st.loadTempSchema(tempOpen)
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
		st.loadTempSchema(tempOpen || isTempSchemaQualifier(stmt.Schema))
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
		st.loadTempSchema(tempOpen)
	}
}

func (st *PragmaConnState) loadTempSchema(tempOpen bool) {
	if !st.tempUnloaded {
		return
	}
	st.tempUnloaded = false
	if !tempOpen {
		return
	}
	st.tempStaleCookie = false
	if key := pragmaTuningKey("temp", "cache_size"); st.Values[key] == 0 {
		if st.Values == nil {
			st.Values = map[string]int64{}
		}
		st.Values[key] = pragmaTuningDefault("cache_size", false, false)
	}
}

func (st *PragmaConnState) verifyTempSchema() {
	if st.tempStaleCookie {
		st.tempUnloaded = true
		st.loadTempSchema(true)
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
