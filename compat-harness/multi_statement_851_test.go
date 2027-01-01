package compat

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/samyfodil/musql/engine"
)

// TestEngineExecEmptyStatements851 runs a statement among empty ones straight
// on the engine, which skips them as sqlite3_exec does.
func TestEngineExecEmptyStatements851(t *testing.T) {
	setup := []string{
		"CREATE TABLE n(x,y)", "CREATE INDEX ni ON n(x)", "INSERT INTO n VALUES(1,1)",
	}
	queries := []string{
		"SELECT group_concat(sql, '|') FROM sqlite_master",
		"SELECT group_concat(x||','||y, '|') FROM n",
		"SELECT group_concat(tbl||','||stat, '|') FROM sqlite_stat1",
		"SELECT ''||user_version FROM pragma_user_version",
	}
	for _, stmt := range []string{
		"ANALYZE n;;", ";;ANALYZE n", "ANALYZE n ; ; ", "REINDEX;;", ";", ";;", " ; ; ",
		"INSERT INTO n VALUES(2,';');;", ";INSERT INTO n VALUES(3,3)", "UPDATE n SET y=9;;", "DELETE FROM n; ;",
		"CREATE TABLE q(a) /* c */ ;;", "CREATE INDEX j ON n(y);;", "CREATE VIEW v AS SELECT 1 ;;",
		"CREATE TABLE q(a); -- c\n;", ";;CREATE TRIGGER tr AFTER INSERT ON n BEGIN SELECT 1; END;;",
		"DROP TABLE n;;", "ALTER TABLE n ADD z;;", "PRAGMA user_version=4;;", "VACUUM;;", "BEGIN;;", "ANALYZE nosuch;;",
	} {
		dir := t.TempDir()
		cdb, err := sql.Open("sqlite3", filepath.Join(dir, "c.db"))
		if err != nil {
			t.Fatal(err)
		}
		cdb.SetMaxOpenConns(1)
		godb, err := engine.Create(filepath.Join(dir, "go.db"))
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range setup {
			if _, err := cdb.Exec(q); err != nil {
				t.Fatal(err)
			}
			if err := godb.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		_, cerr := cdb.Exec(stmt)
		gerr := godb.Exec(stmt)
		if (cerr == nil) != (gerr == nil) {
			t.Errorf("%q: engine %v, C %v", stmt, gerr, cerr)
		}
		for _, q := range queries {
			var want sql.NullString
			werr := cdb.QueryRow(q).Scan(&want)
			p, err := godb.SnapshotPager()
			if err != nil {
				t.Fatal(err)
			}
			_, rows, gerr := p.QueryArgs(q, nil)
			got := ""
			if gerr == nil && rows[0][0].Typ != engine.Null {
				got = string(rows[0][0].S)
			}
			if (werr == nil) != (gerr == nil) || got != want.String {
				t.Errorf("%q then %q: engine %q %v, C %q %v", stmt, q, got, gerr, want.String, werr)
			}
		}
		godb.Close()
		cdb.Close()
	}
}

// TestDriverAlterOpensTemp851 lists the databases after an ALTER TABLE, failed
// ones included: C has temp open once its nested statements have been compiled.
func TestDriverAlterOpensTemp851(t *testing.T) {
	run := func(t *testing.T, driverName, schema, stmt string) string {
		dir := t.TempDir()
		db, err := sql.Open(driverName, filepath.Join(dir, "m.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		setup := []string{}
		if schema != "" {
			setup = append(setup, "ATTACH '"+filepath.Join(dir, "a.db")+"' AS aux")
		}
		setup = append(setup,
			"CREATE TABLE "+schema+"t(x, y, z, pk PRIMARY KEY, w)",
			"CREATE TABLE "+schema+"t2(a)",
			"CREATE INDEX "+schema+"iw ON t(w)",
			"CREATE VIEW "+schema+"v AS SELECT x FROM t")
		for _, q := range setup {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %s: %v", driverName, q, err)
			}
		}
		_, err = db.Exec(strings.ReplaceAll(stmt, "%", schema))
		var list string
		if lerr := db.QueryRow("SELECT group_concat(name) FROM pragma_database_list").Scan(&list); lerr != nil {
			t.Fatal(lerr)
		}
		return list + " failed=" + strconv.FormatBool(err != nil)
	}
	withAndWithoutJIT(t, func(t *testing.T) {
		for _, schema := range []string{"", "aux."} {
			for _, stmt := range []string{
				"ALTER TABLE %t RENAME x TO y", "ALTER TABLE %t RENAME x TO k", "ALTER TABLE %t RENAME nosuch TO k", "ALTER TABLE nosuch RENAME x TO k",
				"ALTER TABLE %t RENAME TO u", "ALTER TABLE %t RENAME TO t2", "ALTER TABLE %v RENAME TO u",
				"ALTER TABLE %t DROP COLUMN z", "ALTER TABLE %t DROP COLUMN x", "ALTER TABLE %t DROP COLUMN w",
				"ALTER TABLE %t DROP COLUMN pk", "ALTER TABLE %t DROP COLUMN nosuch",
				"ALTER TABLE %t ADD q", "ALTER TABLE %t ADD x",
			} {
				if want, got := run(t, "sqlite3", schema, stmt), run(t, "sqlite", schema, stmt); got != want {
					t.Errorf("%q in %q: got %s, want %s", stmt, schema, got, want)
				}
			}
		}
	})
}

// TestDriverPrepareMultiStatement851 prepares a text of several statements,
// which runs the first only.
func TestDriverPrepareMultiStatement851(t *testing.T) {
	run := func(t *testing.T, driverName, text, mode string) []string {
		db, err := sql.Open(driverName, filepath.Join(t.TempDir(), "m.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		if _, err := db.Exec("CREATE TABLE t(a)"); err != nil {
			t.Fatal(err)
		}
		var tx *sql.Tx
		prepare := db.Prepare
		if mode == "tx" {
			if tx, err = db.Begin(); err != nil {
				t.Fatal(err)
			}
			prepare = tx.Prepare
		}
		var out []string
		func() {
			st, err := prepare(text)
			if err != nil {
				out = append(out, err.Error())
				return
			}
			defer st.Close()
			var args []any
			if strings.Contains(text, "?") {
				args = []any{5}
			}
			if mode != "query" {
				r, err := st.Exec(args...)
				if err != nil {
					out = append(out, err.Error())
					return
				}
				n, _ := r.RowsAffected()
				out = append(out, "changes "+strconv.FormatInt(n, 10))
				return
			}
			rows, err := st.Query(args...)
			if err != nil {
				out = append(out, err.Error())
				return
			}
			defer rows.Close()
			cols, _ := rows.Columns()
			out = append(out, "columns "+strconv.Itoa(len(cols)))
			for rows.Next() {
				var v sql.NullString
				if err := rows.Scan(&v); err != nil {
					out = append(out, err.Error())
				}
				out = append(out, v.String)
			}
			if err := rows.Err(); err != nil {
				out = append(out, err.Error())
			}
		}()
		if tx != nil {
			if err := tx.Commit(); err != nil {
				out = append(out, err.Error())
			}
		}
		var s sql.NullString
		if err := db.QueryRow("SELECT ifnull((SELECT group_concat(a) FROM t),'')||'/'||(SELECT group_concat(name) FROM sqlite_master)").Scan(&s); err != nil {
			t.Fatal(err)
		}
		return append(out, s.String)
	}
	withAndWithoutJIT(t, func(t *testing.T) {
		for _, text := range []string{
			";;SELECT 7", "SELECT 7;;", "SELECT 7; SELECT 8", "SELECT 7; garbage '", ";SELECT 7; 'open", "SELECT ';'; \"open",
			"SELECT 1; nonsense", "nonsense; SELECT 1", "SELECT ?; SELECT ?,?",
			"INSERT INTO t VALUES(1); INSERT INTO t VALUES(2)", "INSERT INTO t VALUES(?); INSERT INTO t VALUES(?)",
			"CREATE TABLE q(a); CREATE TABLE r(a)", "BEGIN; INSERT INTO t VALUES(1)",
			"CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT 1; END; DROP TABLE t",
		} {
			for _, mode := range []string{"exec", "query", "tx"} {
				if want, got := run(t, "sqlite3", text, mode), run(t, "sqlite", text, mode); !slices.Equal(got, want) {
					t.Errorf("%q %s:\n got %q\nwant %q", text, mode, got, want)
				}
			}
		}
	})
}
