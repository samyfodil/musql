package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTempCacheSizeAfterTempStore(t *testing.T) {
	const (
		table  = "CREATE TEMP TABLE x(a); "
		reset  = table + "PRAGMA temp_store=2; "
		onMain = reset + "SELECT count(*) FROM sqlite_master; "
		size   = "PRAGMA temp.cache_size"
		tvf    = "SELECT * FROM pragma_cache_size('temp')"
		opened = "SELECT count(*) FROM temp.sqlite_master; "
	)
	cases := []string{
		size + "; " + tvf,
		reset + size + "; " + tvf + "; SELECT * FROM x",
		table + "PRAGMA temp_store=1; " + size + "; " + tvf,
		table + "PRAGMA temp_store=0; " + size,
		"PRAGMA temp_store=2; " + size,
		"PRAGMA temp_store=2; " + table + "PRAGMA temp_store=0; " + size,
		opened + "PRAGMA temp_store=2; " + size,
		opened + "PRAGMA temp_store=2; " + table + size + "; " + tvf,
		opened + "PRAGMA temp_store=2; " + size + "; " + table + size + "; " + tvf,
		opened + "PRAGMA temp_store=2; SELECT count(*) FROM sqlite_master; " + table + size,
		"PRAGMA temp.user_version; PRAGMA temp_store=2; SELECT count(*) FROM sqlite_master; " + opened + size,
		"PRAGMA temp.page_count; PRAGMA temp_store=2; " + size,
		reset + "PRAGMA temp_store=1; " + size,
		reset + size + "; PRAGMA temp_store=1; " + size,

		"PRAGMA temp.cache_size=55; " + reset + size + "; " + tvf,
		"PRAGMA temp.cache_size=55; " + onMain + table + size,
		"PRAGMA temp.cache_size=0; " + reset + size,
		"PRAGMA cache_size=77; " + reset + size + "; PRAGMA cache_size",
		reset + "PRAGMA temp.cache_size=10; PRAGMA temp_store=1; " + size,
		reset + "PRAGMA temp.cache_size=0; " + size + "; " + table + size + "; PRAGMA temp_store=1; " + size,
		reset + "PRAGMA temp.cache_spill; " + size + "; PRAGMA temp.cache_spill",

		reset + tvf + "; " + size,
		reset + "SELECT cache_size FROM pragma_cache_size WHERE schema='temp'",
		onMain + tvf + "; " + size,
		onMain + size + "; " + table + size,
		onMain + "CREATE TEMP VIEW v AS SELECT 1; " + size,
		onMain + "CREATE TABLE temp.y(a); " + size,
		onMain + "SELECT * FROM temp.sqlite_master; " + size,
		reset + "SELECT * FROM temp.sqlite_master; " + size,
		onMain + "PRAGMA temp.user_version=3; " + size,

		reset + "SELECT 1; " + size,
		reset + "VALUES(1); " + size,
		reset + "SELECT (SELECT 1); " + size,
		reset + "WITH c(x) AS (SELECT 1) SELECT * FROM c; " + size,
		reset + "SELECT * FROM json_each('[1]'); " + size,
		reset + "SELECT * FROM nosuch; " + size,
		reset + "CREATE TABLE m(a); " + size,
		reset + "ATTACH ':memory:' AS aa; " + size,
		reset + "ANALYZE; " + size,
		reset + "PRAGMA table_info(zz); " + size,
		reset + "PRAGMA temp.table_info(zz); " + size,
		reset + "PRAGMA synchronous; " + size,
		reset + "PRAGMA journal_mode; " + size,
		reset + "PRAGMA cache_size; " + size,
		reset + "PRAGMA integrity_check; " + size,
		reset + "PRAGMA user_version; " + size,
		reset + "PRAGMA foreign_keys; " + size,
		reset + "SELECT name FROM pragma_database_list; " + size,

		reset + "BEGIN; " + size + "; COMMIT",
		reset + "BEGIN; COMMIT; " + size,
		reset + "SAVEPOINT s; RELEASE s; " + size,
		reset + "BEGIN; SELECT count(*) FROM sqlite_master; COMMIT; " + size,
		reset + "BEGIN; PRAGMA temp_store=1; " + size + "; PRAGMA temp_store; COMMIT",
		table + "BEGIN; PRAGMA temp_store=2; " + size + "; COMMIT; " + size,
		"BEGIN; " + table + "COMMIT; PRAGMA temp_store=2; " + size,
		reset + "SELECT name FROM pragma_database_list",
		reset + "PRAGMA database_list; " + size,
	}
	diffStatements(t, cases)
}

// diffStatements runs each case's "; "-separated statements on both engines and
// compares every statement's answer. DIR names a directory of the engine's own.
// A statement prefixed "B: " runs on a second connection to the same file. A
// case holding one of declines may answer a cache_size getter with an error
// where C answers.
func diffStatements(t *testing.T, cases []string, declines ...string) {
	for _, c := range cases {
		declined := slices.ContainsFunc(declines, func(d string) bool { return strings.Contains(c, "; "+d+"; ") })
		t.Run("", func(t *testing.T) {
			var dbs [2][2]*sql.DB
			var dirs [2]string
			for i, drv := range []string{"sqlite3", "sqlite"} {
				dirs[i] = t.TempDir()
				for j := range dbs[i] {
					db, err := sql.Open(drv, filepath.Join(dirs[i], "t.db"))
					if err != nil {
						t.Fatal(err)
					}
					defer db.Close()
					db.SetMaxOpenConns(1)
					dbs[i][j] = db
				}
			}
			for _, stmt := range strings.Split(c, "; ") {
				conn := 0
				if s, ok := strings.CutPrefix(stmt, "B: "); ok {
					stmt, conn = s, 1
				}
				var got [2]string
				for i := range dbs {
					_, rows, err := queryAll(dbs[i][conn], strings.ReplaceAll(stmt, "DIR", dirs[i]))
					// Each engine has its own file, and lists its own program.
					if stmt == "PRAGMA database_list" {
						for _, r := range rows {
							r[2] = ""
						}
					}
					if strings.HasPrefix(stmt, "EXPLAIN PRAGMA") {
						rows = nil
					}
					got[i] = fmt.Sprint(rows, err != nil)
				}
				if declined && strings.HasSuffix(stmt, "cache_size") && got[1] == "[] true" {
					continue
				}
				if got[0] != got[1] {
					t.Errorf("%s\n  at %s: C %s, musql %s", c, stmt, got[0], got[1])
				}
			}
		})
	}
}
