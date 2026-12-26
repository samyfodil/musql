package driver

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testdata/legacy-concat holds a database written by a build before #671,
// which parsed "||" looser than arithmetic and "->" tighter than "||" (the
// parent of 07b60eb9, segment file version 9), from legacyConcatSetup: its
// generated columns hold the values of the old parse, in the segments and in
// the delta. It cannot be written again by this build, which parses as C
// does; it is regenerated, if ever, by running legacyConcatSetup through the
// driver of that build.
const legacyConcatFixtureDir = "testdata/legacy-concat"

// legacyConcatSetup is what the fixture was written from: STORED and VIRTUAL
// columns whose two parses differ, one that reads such a column, one with
// "||" before "->", one unaffected; an expression index, a partial index and
// indexes on the STORED columns; then, past the VACUUM, delta rows, patches
// and a removal. compat-harness/legacy_concat_test.go holds the same list.
var legacyConcatSetup = []string{
	"CREATE TABLE g(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT, w TEXT, j TEXT, s AS (a * b || c) STORED, si INT AS (a * b || c) STORED, v AS (a + b || c) VIRTUAL, sv AS (v || 'x') STORED, sw AS (w || j -> 1) STORED, u AS (a * b) STORED)",
	"WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 300) INSERT INTO g(id,a,b,c,w,j) SELECT x, x % 7, x % 5, CAST(x % 3 AS TEXT), CASE x % 2 WHEN 0 THEN ' ' ELSE '' END, json_array(x % 4, x % 9) FROM n",
	"CREATE INDEX g_e ON g(a * b || c)",
	"CREATE INDEX g_p ON g(id) WHERE a * b || c = 62",
	"CREATE INDEX g_s ON g(s)",
	"CREATE INDEX g_si ON g(si)",
	"VACUUM",
	"INSERT INTO g(id,a,b,c,w,j) VALUES (10001,2,3,'1',' ','[1,2]'), (10002,4,4,'4','','[0,7]')",
	"UPDATE g SET a = 2, b = 3, c = '1' WHERE id = 5",
	"UPDATE g SET j = '[3,3]' WHERE id = 6",
	"DELETE FROM g WHERE id = 7",
}

// legacyConcatQueries read the generated columns every way a plan can: rows,
// equality seeks on the indexed columns, aggregates, groups and orders.
var legacyConcatQueries = []string{
	"SELECT id, s, typeof(s), si, v, sv, sw, u FROM g WHERE id IN (1,2,5,6,7,8,10001,10002) ORDER BY id",
	"SELECT count(*) FROM g WHERE s = 62",
	"SELECT count(*) FROM g WHERE s = '61'",
	"SELECT count(*) FROM g WHERE si = 62",
	"SELECT count(*) FROM g WHERE si > 100",
	"SELECT sum(si), max(si), min(si), sum(u), count(sw) FROM g",
	"SELECT si, count(*) FROM g GROUP BY si ORDER BY 2 DESC, 1 LIMIT 4",
	"SELECT sw, count(*) FROM g GROUP BY sw ORDER BY 2 DESC, 1 LIMIT 4",
	"SELECT sv, count(*) FROM g GROUP BY sv ORDER BY 2 DESC, 1 LIMIT 4",
	"SELECT count(DISTINCT s), count(DISTINCT si), count(DISTINCT sv), count(DISTINCT sw) FROM g",
	"SELECT si FROM g ORDER BY si DESC LIMIT 3",
	"SELECT id, si FROM g ORDER BY si, id LIMIT 3",
	"SELECT id FROM g WHERE a * b || c = 62 ORDER BY id",
	"SELECT count(*) FROM g WHERE a * b || c > 100",
	"SELECT count(*) FROM g WHERE sv = '33x'",
	"SELECT count(*) FROM g WHERE sw = ' 3'",
	"SELECT count(*) FROM g WHERE v = 51",
	"PRAGMA integrity_check",
}

// TestLegacyConcatFixture opens the fixture and answers as a database this
// build writes from the same statements: read without writing, the file left
// as it was; then after one write, which leaves a file of the current version
// holding the recomputed values, and after reopening it.
func TestLegacyConcatFixture(t *testing.T) {
	answers := func(db *sql.DB) string {
		var b strings.Builder
		for _, q := range legacyConcatQueries {
			b.WriteString(q + "\n" + formatAnswer(db, q) + "\n")
		}
		return b.String()
	}
	exec := func(db *sql.DB, stmts ...string) {
		t.Helper()
		for _, s := range stmts {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	dir := t.TempDir()
	fresh, err := sql.Open(DriverName, filepath.Join(dir, "fresh.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	exec(fresh, legacyConcatSetup...)
	want := answers(fresh)

	path := filepath.Join(dir, "fixture.musq")
	var orig []byte
	for _, suffix := range []string{"", ".delta"} {
		data, err := os.ReadFile(filepath.Join(legacyConcatFixtureDir, "fixture.musq"+suffix))
		if err != nil {
			t.Fatal(err)
		}
		if suffix == "" {
			orig = data
		}
		if err := os.WriteFile(path+suffix, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if orig[4] != 9 {
		t.Fatalf("the fixture is version %d, want 9", orig[4])
	}

	open := func() *sql.DB {
		t.Helper()
		db, err := sql.Open(DriverName, path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1) // query_only is the connection's
		return db
	}
	db := open()
	exec(db, "PRAGMA query_only = 1")
	if got := answers(db); got != want {
		t.Errorf("read: the fixture answers differently from a fresh database:\n%s", lineDiff(want, got))
	}
	db.Close()
	if data, err := os.ReadFile(path); err != nil {
		t.Fatal(err)
	} else if !bytes.Equal(data, orig) {
		t.Errorf("reading the fixture rewrote it")
	}

	const write = "INSERT INTO g(id,a,b,c,w,j) VALUES (20001,5,6,'2',' ','[4,5]')"
	exec(fresh, write)
	want = answers(fresh)
	db = open()
	exec(db, write)
	if got := answers(db); got != want {
		t.Errorf("after a write: the fixture answers differently from a fresh database:\n%s", lineDiff(want, got))
	}
	db.Close()
	if data, err := os.ReadFile(path); err != nil {
		t.Fatal(err)
	} else if data[4] != formatVersionWritten {
		t.Errorf("after a write the fixture is version %d, want %d", data[4], formatVersionWritten)
	}
	db = open()
	defer db.Close()
	if got := answers(db); got != want {
		t.Errorf("reopened after a write: the fixture answers differently from a fresh database:\n%s", lineDiff(want, got))
	}
}
