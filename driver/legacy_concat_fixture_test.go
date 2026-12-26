package driver

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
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

// testdata/legacy-concat-v10 is that fixture after a build writing version 10
// (origin/main at 7b5a827c, which parsed "||" as C does but did not recompute
// an older file's values) compacted it, ran legacyConcatV10Setup's first
// statement and compacted again -- copying the segment of rows 1 to 10002 as
// its bytes -- and then committed the rest to the delta: a version-10 file
// holding the old precedence's values.
const legacyConcatV10FixtureDir = "testdata/legacy-concat-v10"

// legacyConcatV10Setup is what the version-10 build ran on the fixture.
var legacyConcatV10Setup = []string{
	"INSERT INTO g(id,a,b,c,w,j) VALUES (-5,3,4,'2','','[2,8]')",
	"UPDATE g SET a = 3 WHERE id = -5",
	"INSERT INTO g(id,a,b,c,w,j) VALUES (-6,1,2,'3',' ','[5,6]')",
}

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
	testLegacyConcatFixture(t, legacyConcatFixtureDir, 9, legacyConcatSetup)
}

// TestLegacyConcatV10Fixture is TestLegacyConcatFixture for a version-10 file
// holding the old precedence's values, which a version-10 build compacted
// from the fixture.
func TestLegacyConcatV10Fixture(t *testing.T) {
	testLegacyConcatFixture(t, legacyConcatV10FixtureDir, 10, append(slices.Clone(legacyConcatSetup), legacyConcatV10Setup...))
}

func legacyConcatExec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// copyLegacyConcatFixture copies the fixture in dir to a temporary directory,
// checks it is of version, and returns its path and its segment file's bytes.
func copyLegacyConcatFixture(t *testing.T, dir string, version byte) (string, []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.musq")
	var orig []byte
	for _, suffix := range []string{"", ".delta"} {
		data, err := os.ReadFile(filepath.Join(dir, "fixture.musq"+suffix))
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
	if orig[4] != version {
		t.Fatalf("%s is version %d, want %d", dir, orig[4], version)
	}
	return path, orig
}

func openLegacyConcatFixture(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open(DriverName, path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1) // query_only is the connection's
	return db
}

func testLegacyConcatFixture(t *testing.T, dir string, version byte, setup []string) {
	answers := func(db *sql.DB) string {
		var b strings.Builder
		for _, q := range legacyConcatQueries {
			b.WriteString(q + "\n" + formatAnswer(db, q) + "\n")
		}
		return b.String()
	}
	fresh, err := sql.Open(DriverName, filepath.Join(t.TempDir(), "fresh.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	legacyConcatExec(t, fresh, setup...)
	want := answers(fresh)

	path, orig := copyLegacyConcatFixture(t, dir, version)
	db := openLegacyConcatFixture(t, path)
	legacyConcatExec(t, db, "PRAGMA query_only = 1")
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
	legacyConcatExec(t, fresh, write)
	want = answers(fresh)
	db = openLegacyConcatFixture(t, path)
	legacyConcatExec(t, db, write)
	if got := answers(db); got != want {
		t.Errorf("after a write: the fixture answers differently from a fresh database:\n%s", lineDiff(want, got))
	}
	db.Close()
	if data, err := os.ReadFile(path); err != nil {
		t.Fatal(err)
	} else if data[4] != formatVersionWritten {
		t.Errorf("after a write the fixture is version %d, want %d", data[4], formatVersionWritten)
	}
	db = openLegacyConcatFixture(t, path)
	defer db.Close()
	if got := answers(db); got != want {
		t.Errorf("reopened after a write: the fixture answers differently from a fresh database:\n%s", lineDiff(want, got))
	}
}

// testdata/legacy-concat-raise is a database the same build as the first
// fixture wrote, from legacyConcatRaiseSetup: x, a VIRTUAL column, and xs, a
// STORED one, whose new parse raises ("malformed JSON") on a row where w is
// 'x', y reading x, an index on x, rows in the segments and in the delta. C
// would refuse every such row, so it has no database to compare with: the new
// parse is what C runs on any read of x or y, and it raises.
const legacyConcatRaiseFixtureDir = "testdata/legacy-concat-raise"

// legacyConcatRaiseSetup is what testdata/legacy-concat-raise was written from.
var legacyConcatRaiseSetup = []string{
	"CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, j TEXT, x AS (w || j -> 1) VIRTUAL, y AS (x || 'y') VIRTUAL, xs AS (w || j -> 1) STORED, u AS (w || 'u') VIRTUAL)",
	"WITH RECURSIVE n(k) AS (SELECT 1 UNION ALL SELECT k+1 FROM n WHERE k < 40) INSERT INTO h(id,w,j) SELECT k, CASE k % 4 WHEN 0 THEN 'x' WHEN 1 THEN ' ' ELSE '' END, json_array(k % 3, k % 5) FROM n",
	"CREATE INDEX h_x ON h(x)",
	"VACUUM",
	"INSERT INTO h(id,w,j) VALUES (101,'x','[7,8]'), (102,' ','[7,9]')",
	"UPDATE h SET w = 'x' WHERE id = 2",
	"UPDATE h SET w = '' WHERE id = 4",
}

// legacyConcatRaiseAnswers are what C answers over the fixture's rows: a
// VIRTUAL value is computed on every read, so a read of x or y over a row
// whose x raises raises, whichever plan serves it, and a row whose x computes
// answers its new value; a STORED value is read as it is, so xs keeps the old
// parse's where the new one raises.
var legacyConcatRaiseAnswers = []struct{ q, want string }{
	{"SELECT id, x, y, typeof(x) FROM h WHERE id IN (1, 3, 4, 102) ORDER BY id", "int64(1) | string(1) | string(1y) | string(text)\nint64(3) | string(3) | string(3y) | string(text)\nint64(4) | string(4) | string(4y) | string(text)\nint64(102) | string(9) | string(9y) | string(text)\n"},
	{"SELECT id, xs, u FROM h WHERE id IN (2, 4, 8, 101) ORDER BY id", "int64(2) | string(x2) | string(xu)\nint64(4) | string(4) | string(u)\nint64(8) | string(x3) | string(xu)\nint64(101) | string(x8) | string(xu)\n"},
	{"SELECT count(*), count(xs), sum(length(w)) FROM h", "int64(42) | int64(42) | int64(22)\n"},
	{"SELECT count(*) FROM h WHERE xs = 'x2'", "int64(3)\n"},
	{"SELECT x FROM h WHERE id = 8", "error: malformed JSON\n"},
	{"SELECT x FROM h WHERE id = 2", "error: malformed JSON\n"},
	{"SELECT x FROM h WHERE id = 101", "error: malformed JSON\n"},
	{"SELECT y FROM h WHERE id = 8", "error: malformed JSON\n"},
	{"SELECT count(*) FROM h WHERE x IS NULL", "error: malformed JSON\n"},
	{"SELECT count(*) FROM h WHERE x = 'x2'", "error: malformed JSON\n"},
	{"SELECT count(*) FROM h WHERE x > ''", "error: malformed JSON\n"},
	{"SELECT count(*) FROM h NOT INDEXED WHERE x > ''", "error: malformed JSON\n"},
	{"SELECT count(*) FROM h INDEXED BY h_x WHERE x > ''", "error: malformed JSON\n"},
	{"SELECT id FROM h INDEXED BY h_x WHERE x = 'x2'", "error: malformed JSON\n"},
	{"SELECT x FROM h INDEXED BY h_x WHERE x > ''", "error: malformed JSON\n"},
	{"SELECT id FROM h ORDER BY x LIMIT 1", "error: malformed JSON\n"},
	{"SELECT x, count(*) FROM h GROUP BY x", "error: malformed JSON\n"},
	{"SELECT count(x), max(x), sum(length(x)) FROM h", "error: malformed JSON\n"},
	{"SELECT count(x) FROM h", "error: malformed JSON\n"},
	{"SELECT min(x), max(x) FROM h", "error: malformed JSON\n"},
	{"SELECT max(x) FROM h WHERE id > 100", "error: malformed JSON\n"},
	{"SELECT count(y), max(y) FROM h", "error: malformed JSON\n"},
	{"SELECT count(*) FROM h WHERE y = 'x2y'", "error: malformed JSON\n"},
}

// TestLegacyConcatRaiseFixture reads the fixture without writing, after one
// write, which leaves a file of the current version, and reopened: a VIRTUAL
// column whose new parse raises raises on every plan, never answering the
// value the old parse left in its slot.
func TestLegacyConcatRaiseFixture(t *testing.T) {
	path, orig := copyLegacyConcatFixture(t, legacyConcatRaiseFixtureDir, 9)
	check := func(stage string, db *sql.DB) {
		t.Helper()
		for _, a := range legacyConcatRaiseAnswers {
			if got := formatAnswer(db, a.q); got != a.want {
				t.Errorf("%s: %s\n  want %q\n  got  %q", stage, a.q, a.want, got)
			}
		}
	}
	db := openLegacyConcatFixture(t, path)
	legacyConcatExec(t, db, "PRAGMA query_only = 1")
	check("read", db)
	db.Close()
	if data, err := os.ReadFile(path); err != nil {
		t.Fatal(err)
	} else if !bytes.Equal(data, orig) {
		t.Errorf("reading the fixture rewrote it")
	}

	db = openLegacyConcatFixture(t, path)
	legacyConcatExec(t, db, "INSERT INTO h(id,w,j) VALUES (-1,'','[0,0]')")
	legacyConcatExec(t, db, "DELETE FROM h WHERE id = -1")
	check("after a write", db)
	db.Close()
	if data, err := os.ReadFile(path); err != nil {
		t.Fatal(err)
	} else if data[4] != formatVersionWritten {
		t.Errorf("after a write the fixture is version %d, want %d", data[4], formatVersionWritten)
	}
	db = openLegacyConcatFixture(t, path)
	defer db.Close()
	check("reopened after a write", db)
}
