package engine

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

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
	st.tempUnloaded, st.othersUnloaded, st.staleCookies = true, true, nil
	st.tempStaleCookie = st.tempStaleCookie || hadCookie
}

// ReloadSchema reads the schema of database schema, then temp's, at once:
// ALTER TABLE's OP_ParseSchema of each (renameReloadSchema, alter.c), or the
// reprepare after OP_Transaction found that database's cookie stale and reset
// the two (sqlite3ResetOneSchema). The read takes each cookie from its file.
func (st *PragmaConnState) ReloadSchema(schema string, tempOpen bool) {
	if key := pragmaTuningKey(schema, "cache_size"); key != pragmaTuningKey("temp", "cache_size") {
		st.defaultCacheSize(key)
		delete(st.staleCookies, r33sFoldIdent(strings.TrimSpace(schema)))
	}
	st.tempUnloaded = true
	st.loadSchemas(tempOpen)
}

const (
	cookieStale      uint8 = 1
	cookieMaybeStale uint8 = 2 // a statement may have reset the schema already
)

// cacheSizeUnsure marks, beside a cache_size key, a value of 0 that a schema
// reset this cannot tell happened may have made the default. It rides in
// Values so every copy of them carries it. unsureTracks lists, per marked key,
// the databases whose cookie is still stale for as long as the value is 0.
const cacheSizeUnsure = "?"

// StaleCookie records that database schema's schema cookie no longer matches
// the one its schema was read with: "PRAGMA schema_version=N" stores N-1 as
// that one (pragma.c gives OP_SetCookie P5 1), and another connection's schema
// change moves the file's.
func (st *PragmaConnState) StaleCookie(schema string) {
	if st.staleCookies == nil {
		st.staleCookies = map[string]uint8{}
	}
	st.staleCookies[cookieDatabase(schema)] = cookieStale
}

func cookieDatabase(schema string) string {
	s := r33sFoldIdent(strings.TrimSpace(schema))
	if s == "" {
		return "main"
	}
	return s
}

// CookiesStale reports whether any database's schema cookie may be stale.
func (st *PragmaConnState) CookiesStale() bool { return st != nil && len(st.staleCookies) > 0 }

// CheckCookies applies a statement that ran while a cookie was stale: v is
// what it verifies and e what its error did. Each OP_Transaction that finds a
// stale cookie resets that database's schema and temp's
// (sqlite3ResetOneSchema), which the reprepare reads again.
func (st *PragmaConnState) CheckCookies(v CookieVerdict, e CookieErrCheck, tempOpen bool) {
	if st == nil || len(st.staleCookies) == 0 {
		return
	}
	level := func(d string) uint8 {
		switch {
		case e == CookieErrAll:
			return 2
		case e == CookieErrPrepare:
			return 0
		case e == CookieErrUnknown:
			return 1
		case slices.Contains(v.Sure, d):
			if e == CookieErrPerhapsRan {
				return 1
			}
			return 2
		case v.All || slices.Contains(v.Maybe, d):
			return 1
		}
		return 0
	}
	// reset is 2 when the schema is reset for sure, 1 when perhaps; verified
	// says the cookie is current after the statement either way.
	type outcome struct {
		d               string
		reset, verified uint8
		wasStale        bool
	}
	var out []outcome
	for d, s := range st.staleCookies {
		l := level(d)
		r := l
		if s == cookieMaybeStale {
			r = min(r, 1)
		}
		out = append(out, outcome{d, r, l, s == cookieStale})
	}
	for _, o := range out {
		switch o.reset {
		case 2:
			st.ReloadSchema(o.d, tempOpen)
		case 1:
			keys := []string{pragmaTuningKey(o.d, "cache_size")}
			if o.d != "temp" {
				keys = append(keys, pragmaTuningKey("temp", "cache_size"))
			}
			for _, key := range keys {
				switch {
				case o.verified == 2 && slices.Contains(st.unsureTracks[key], o.d):
					// Reset now if it was not before: the default either way.
					st.defaultCacheSize(key)
				case st.unsureCacheSize(key, tempOpen) && o.wasStale:
					// Still 0 only while o.d's cookie is still stale.
					if st.unsureTracks == nil {
						st.unsureTracks = map[string][]string{}
					}
					st.unsureTracks[key] = append(st.unsureTracks[key], o.d)
				}
			}
			if s, stale := st.staleCookies["temp"]; stale && o.d != "temp" && s == cookieStale {
				st.staleCookies["temp"] = cookieMaybeStale
			}
		}
		if _, stale := st.staleCookies[o.d]; !stale {
			continue
		}
		switch {
		case o.verified == 2:
			delete(st.staleCookies, o.d)
		case o.reset == 1:
			st.staleCookies[o.d] = cookieMaybeStale
		}
	}
}

// CookieMark is the state CheckCookies changes, to put back.
type CookieMark struct {
	values                                        map[string]int64
	stale                                         map[string]uint8
	tracks                                        map[string][]string
	tempUnloaded, tempStaleCookie, othersUnloaded bool
}

func (st *PragmaConnState) MarkCookies() CookieMark {
	tracks := maps.Clone(st.unsureTracks)
	for k, v := range tracks {
		tracks[k] = slices.Clone(v)
	}
	return CookieMark{maps.Clone(st.Values), maps.Clone(st.staleCookies), tracks, st.tempUnloaded, st.tempStaleCookie, st.othersUnloaded}
}

func (st *PragmaConnState) RestoreCookies(m CookieMark) {
	st.Values, st.staleCookies, st.unsureTracks = m.values, m.stale, m.tracks
	st.tempUnloaded, st.tempStaleCookie, st.othersUnloaded = m.tempUnloaded, m.tempStaleCookie, m.othersUnloaded
}

// unsureCacheSize marks key's 0 as perhaps given the default, reporting
// whether it is 0.
func (st *PragmaConnState) unsureCacheSize(key string, tempOpen bool) bool {
	temp := key == pragmaTuningKey("temp", "cache_size")
	if temp && !tempOpen {
		return false
	}
	if v, set := st.Values[key]; v != 0 || !set && !temp {
		return false
	}
	if st.Values == nil {
		st.Values = map[string]int64{}
	}
	st.Values[key+cacheSizeUnsure] = 1
	return true
}

// forgetUnsure drops key's mark: its value is known again.
func (st *PragmaConnState) forgetUnsure(key string) {
	delete(st.Values, key+cacheSizeUnsure)
	delete(st.unsureTracks, key)
}

func errCacheSizeUnsure(schema string) error {
	return fmt.Errorf("%w: PRAGMA %scache_size after a statement that may or may not have verified that database's stale schema cookie", errVDBEUnsupported, pragmaCacheSpillQualifier(schema))
}

// cacheSizeIsUnsure reports whether key's value cannot be told.
func (st *PragmaConnState) cacheSizeIsUnsure(key string) bool {
	_, unsure := st.Values[key+cacheSizeUnsure]
	return unsure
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
		st.othersUnloaded, st.staleCookies = false, nil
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
	delete(st.staleCookies, "temp")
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
	st.forgetUnsure(key)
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
