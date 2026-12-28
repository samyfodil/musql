package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// C applies these pragmas while it prepares them, so an EXPLAIN of one does too.
func TestExplainPragmaAppliesAtPrepare(t *testing.T) {
	var cases []string
	// hard_heap_limit and soft_heap_limit are process-wide, so not here.
	for _, p := range [][3]string{
		{"analysis_limit", "0", "100"}, {"auto_vacuum", "0", "1"}, {"auto_vacuum", "0", "2"},
		{"automatic_index", "1", "0"}, {"busy_timeout", "5000", "100"}, {"cache_size", "-2000", "0"},
		{"cache_size", "-2000", "100"}, {"cache_spill", "1", "0"}, {"cell_size_check", "0", "1"},
		{"checkpoint_fullfsync", "0", "1"}, {"count_changes", "0", "1"}, {"defer_foreign_keys", "0", "1"},
		{"empty_result_callbacks", "0", "1"}, {"encoding", "'UTF-8'", "'UTF-16le'"}, {"foreign_keys", "0", "1"},
		{"full_column_names", "0", "1"}, {"fullfsync", "0", "1"}, {"ignore_check_constraints", "0", "1"},
		{"journal_size_limit", "-1", "100"}, {"legacy_alter_table", "0", "1"}, {"locking_mode", "normal", "exclusive"},
		{"mmap_size", "0", "100"}, {"page_size", "4096", "8192"}, {"query_only", "0", "1"},
		{"read_uncommitted", "0", "1"}, {"recursive_triggers", "0", "1"}, {"reverse_unordered_selects", "0", "1"},
		{"secure_delete", "0", "1"}, {"secure_delete", "0", "fast"}, {"short_column_names", "1", "0"},
		{"synchronous", "2", "0"}, {"temp_store", "0", "1"}, {"temp_store", "0", "memory"}, {"threads", "0", "2"},
		{"trusted_schema", "1", "0"}, {"wal_autocheckpoint", "1000", "5"}, {"writable_schema", "0", "1"},
		// These apply when stepped, so EXPLAIN leaves them alone.
		{"user_version", "0", "5"}, {"application_id", "0", "5"}, {"journal_mode", "delete", "wal"},
		{"schema_version", "0", "5"},
	} {
		get, set := "PRAGMA "+p[0], "PRAGMA "+p[0]+"="+p[2]
		cases = append(cases,
			get+"; EXPLAIN "+set+"; "+get,
			"PRAGMA "+p[0]+"="+p[1]+"; EXPLAIN QUERY PLAN "+set+"; "+get,
			"BEGIN; CREATE TABLE q(a); EXPLAIN "+set+"; "+get+"; COMMIT; "+get,
			"EXPLAIN PRAGMA nosuch."+p[0]+"="+p[2]+"; "+get,
			"EXPLAIN QUERY PLAN PRAGMA nosuch."+p[0],
			"EXPLAIN PRAGMA temp."+p[0]+"="+p[2]+"; PRAGMA database_list",
		)
	}
	const temp = "CREATE TEMP TABLE tt(a); "
	cases = append(cases,
		temp+"EXPLAIN PRAGMA temp_store=2; SELECT name FROM sqlite_temp_master",
		temp+"EXPLAIN QUERY PLAN PRAGMA temp_store=1; PRAGMA temp_store; SELECT name FROM sqlite_temp_master",
		"BEGIN; "+temp+"EXPLAIN PRAGMA temp_store=2; PRAGMA temp_store; SELECT name FROM sqlite_temp_master; COMMIT",
		temp+"EXPLAIN PRAGMA temp.cache_size=5; PRAGMA temp.cache_size",
		temp+"EXPLAIN PRAGMA temp_store=2; EXPLAIN PRAGMA temp.cache_size=5",
		"EXPLAIN PRAGMA temp.user_version; PRAGMA database_list",
		"EXPLAIN QUERY PLAN PRAGMA temp.cache_size; PRAGMA database_list",
		"EXPLAIN PRAGMA nosuch.table_info(x)",
		"EXPLAIN PRAGMA nosuch.nosuchpragma",
		"EXPLAIN PRAGMA /* c */ cache_size(7); PRAGMA cache_size",
		"ATTACH 'DIR/a.db' AS aux; EXPLAIN PRAGMA aux.cache_size=5; PRAGMA aux.cache_size; PRAGMA cache_size",
		"EXPLAIN PRAGMA auto_vacuum=1; CREATE TABLE q(a); PRAGMA auto_vacuum",
		"CREATE TABLE q(a); PRAGMA auto_vacuum=1; EXPLAIN PRAGMA auto_vacuum=2; PRAGMA auto_vacuum; VACUUM; PRAGMA auto_vacuum",
		"PRAGMA auto_vacuum=1; CREATE TABLE q(a); EXPLAIN PRAGMA auto_vacuum=2; SELECT * FROM q; B: PRAGMA auto_vacuum; VACUUM; PRAGMA auto_vacuum",
		"PRAGMA auto_vacuum=2; CREATE TABLE q(a); EXPLAIN PRAGMA auto_vacuum=1; INSERT INTO q VALUES(1); B: PRAGMA auto_vacuum; VACUUM; PRAGMA auto_vacuum",
		"ATTACH 'DIR/a.db' AS aux; PRAGMA aux.auto_vacuum=1; CREATE TABLE aux.n(a); EXPLAIN PRAGMA aux.auto_vacuum=2; SELECT * FROM aux.n; B: ATTACH 'DIR/a.db' AS aux; B: PRAGMA aux.auto_vacuum",
		"PRAGMA auto_vacuum=1; CREATE TABLE q(a); EXPLAIN PRAGMA auto_vacuum=0; PRAGMA auto_vacuum; VACUUM; PRAGMA auto_vacuum",
		"EXPLAIN PRAGMA page_size=8192; CREATE TABLE q(a); PRAGMA page_size",
		"CREATE TABLE q(a); EXPLAIN PRAGMA page_size=8192; VACUUM; PRAGMA page_size",
		"EXPLAIN PRAGMA encoding='UTF-16le'; CREATE TABLE q(a); PRAGMA encoding",
		"CREATE TABLE q(a); EXPLAIN PRAGMA default_cache_size=77; PRAGMA default_cache_size; PRAGMA cache_size; B: PRAGMA default_cache_size",
		"CREATE TABLE q(a); INSERT INTO q VALUES('A'); EXPLAIN PRAGMA case_sensitive_like=1; SELECT a LIKE 'a' FROM q",
		"CREATE TABLE q(a CHECK(a>0)); EXPLAIN PRAGMA ignore_check_constraints=1; INSERT INTO q VALUES(-1); SELECT * FROM q",
		"CREATE TABLE q(a); EXPLAIN PRAGMA query_only=1; INSERT INTO q VALUES(1); SELECT * FROM q",
		"EXPLAIN PRAGMA count_changes=1; CREATE TABLE q(a); INSERT INTO q VALUES(1)",
	)
	// What C reports until main's next transaction, then the file's mode again.
	const av = "PRAGMA auto_vacuum=1; CREATE TABLE q(a); EXPLAIN PRAGMA auto_vacuum=2; "
	for _, keep := range []string{
		"", "PRAGMA auto_vacuum; ", "SELECT 1; ", "VALUES(1); ", "PRAGMA cache_size; ", "PRAGMA page_size; ",
		"PRAGMA journal_mode; ", "BEGIN; COMMIT; ", "SAVEPOINT s; RELEASE s; ", "EXPLAIN PRAGMA cache_size; ",
		"ATTACH 'DIR/b.db' AS b; ", "SELECT * FROM q WHERE; ", "B: SELECT * FROM q; ",
		"SELECT * FROM q; ", "SELECT name FROM sqlite_master; ", "SELECT * FROM nosuch; ", "INSERT INTO q VALUES(1); ",
		"CREATE TABLE r(a); ", "BEGIN IMMEDIATE; COMMIT; ", "PRAGMA user_version; ", "PRAGMA schema_version; ",
		"PRAGMA freelist_count; ", "PRAGMA table_info(q); ", "PRAGMA auto_vacuum=1; ", "ANALYZE; ", "VACUUM; ",
	} {
		cases = append(cases, av+keep+"PRAGMA auto_vacuum; PRAGMA main.auto_vacuum; B: PRAGMA auto_vacuum")
	}
	// Temp-only statements start nothing on main, and a transaction that holds
	// main keeps the mode until a later one starts.
	const get = "PRAGMA auto_vacuum; "
	const temps = "PRAGMA auto_vacuum=1; CREATE TABLE q(a); CREATE TEMP TABLE tt(a); EXPLAIN PRAGMA auto_vacuum=2; "
	for _, s := range []string{
		"CREATE TEMP TABLE u(a); ", "CREATE TABLE temp.u(a); ", "INSERT INTO tt VALUES(1); ", "SELECT * FROM tt; ",
		"UPDATE tt SET a=2; ", "DELETE FROM temp.tt; ", "SELECT * FROM sqlite_temp_master; ", "DROP TABLE tt; ",
		"DROP TABLE temp.tt; ", "PRAGMA temp.user_version; ", "SELECT * FROM tt, q; ", "INSERT INTO tt SELECT a FROM q; ",
		"CREATE TEMP TABLE u AS SELECT * FROM q; ", "DROP TABLE q; ",
	} {
		cases = append(cases, temps+s+get+"SELECT * FROM q; "+get)
	}
	const made = "PRAGMA auto_vacuum=1; CREATE TABLE q(a); "
	const set = "EXPLAIN PRAGMA auto_vacuum=2; "
	for _, begin := range []string{"BEGIN; ", "SAVEPOINT s; "} {
		for _, held := range []string{"SELECT * FROM q; ", "INSERT INTO q VALUES(1); ", "PRAGMA user_version; "} {
			cases = append(cases, made+begin+held+set+get+"SELECT * FROM q; "+get+"PRAGMA schema_version; "+get+
				"COMMIT; "+get+"SELECT 1; "+get+"SELECT * FROM q; "+get)
		}
		cases = append(cases,
			made+begin+set+get+"SELECT * FROM q; "+get+"COMMIT",
			made+begin+"SELECT 1; SELECT * FROM nosuch; "+set+"SELECT * FROM q; "+get+"COMMIT",
			made+begin+"SELECT * FROM q; "+set+"ROLLBACK; "+get+"SELECT * FROM q; "+get,
		)
	}
	cases = append(cases,
		made+"BEGIN IMMEDIATE; "+set+get+"SELECT * FROM q; "+get+"COMMIT; "+get+"SELECT * FROM q; "+get,
		made+set+"BEGIN IMMEDIATE; "+get+"COMMIT",
		made+"BEGIN; SELECT * FROM q; COMMIT; BEGIN; "+set+"SELECT * FROM q; "+get+"COMMIT",
		av+"SELECT * FROM q; PRAGMA auto_vacuum; VACUUM; PRAGMA auto_vacuum",
		av+"EXPLAIN PRAGMA auto_vacuum=1; PRAGMA auto_vacuum; EXPLAIN PRAGMA auto_vacuum=0; PRAGMA auto_vacuum",
		"PRAGMA auto_vacuum=2; CREATE TABLE q(a); EXPLAIN PRAGMA auto_vacuum=1; PRAGMA auto_vacuum; SELECT * FROM q; PRAGMA auto_vacuum",
	)
	diffStatements(t, cases)
}

func TestExecExplainPragma(t *testing.T) {
	var got [2]string
	for i, drv := range []string{"sqlite3", "sqlite"} {
		db, err := sql.Open(drv, filepath.Join(t.TempDir(), "t.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		for _, s := range []string{
			"EXPLAIN PRAGMA temp.cache_size=5",
			"EXPLAIN PRAGMA nosuch.cache_size=5",
			"EXPLAIN PRAGMA cache_size=5",
		} {
			_, err := db.Exec(s)
			got[i] += fmt.Sprint(err != nil, " ")
		}
		for _, s := range []string{"PRAGMA cache_size", "PRAGMA database_list"} {
			_, rows, err := queryAll(db, s)
			got[i] += fmt.Sprint(len(rows), rows[0][0], err != nil, " ")
		}
	}
	if got[0] != got[1] {
		t.Errorf("C %s, musql %s", got[0], got[1])
	}
}

func TestExplainAutoVacuumReopen(t *testing.T) {
	var got [2]string
	for i, drv := range []string{"sqlite3", "sqlite"} {
		path := filepath.Join(t.TempDir(), "t.db")
		for _, stmts := range [][]string{
			{"PRAGMA auto_vacuum=1", "CREATE TABLE q(a)", "EXPLAIN PRAGMA auto_vacuum=2"},
			{"PRAGMA auto_vacuum"},
		} {
			db, err := sql.Open(drv, path)
			if err != nil {
				t.Fatal(err)
			}
			db.SetMaxOpenConns(1)
			for _, s := range stmts {
				_, rows, err := queryAll(db, s)
				if s == "PRAGMA auto_vacuum" {
					got[i] = fmt.Sprint(rows, err)
				}
			}
			db.Close()
		}
	}
	if got[0] != got[1] {
		t.Errorf("C %s, musql %s", got[0], got[1])
	}
}
