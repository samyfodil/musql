// A database written before #671, whose generated columns hold values
// computed with the old "||" precedence (driver/testdata/legacy-concat), read
// by this build answers as C SQLite does over the same schema and rows: read
// as it is, exported to C's format, and after a write, which rewrites it. So
// does that database after a build writing version 10 compacted it into a
// version-10 file (driver/testdata/legacy-concat-v10).
package compat

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	sqliteconv "github.com/samyfodil/musql/convert/sqlite"
	"github.com/samyfodil/musql/driver"
)

// legacyConcatSetup is driver/legacy_concat_fixture_test.go's: what the
// fixture was written from, and what C runs to hold the same database.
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

// legacyConcatV10Setup is driver/legacy_concat_fixture_test.go's: what the
// version-10 build ran on the fixture.
var legacyConcatV10Setup = []string{
	"INSERT INTO g(id,a,b,c,w,j) VALUES (-5,3,4,'2','','[2,8]')",
	"UPDATE g SET a = 3 WHERE id = -5",
	"INSERT INTO g(id,a,b,c,w,j) VALUES (-6,1,2,'3',' ','[5,6]')",
}

var legacyConcatQueries = []string{
	"SELECT id, s, typeof(s), si, typeof(si), v, typeof(v), sv, sw, typeof(sw), u FROM g ORDER BY id",
	"SELECT count(*) FROM g WHERE s = 62",
	"SELECT count(*) FROM g WHERE s = '61'",
	"SELECT count(*) FROM g WHERE si = 62",
	"SELECT count(*) FROM g WHERE si > 100",
	"SELECT sum(si), max(si), min(si), sum(u), count(sw) FROM g",
	"SELECT si, count(*) FROM g GROUP BY si ORDER BY 2 DESC, 1",
	"SELECT sw, count(*) FROM g GROUP BY sw ORDER BY 2 DESC, 1",
	"SELECT sv, count(*) FROM g GROUP BY sv ORDER BY 2 DESC, 1",
	"SELECT count(DISTINCT s), count(DISTINCT si), count(DISTINCT sv), count(DISTINCT sw) FROM g",
	"SELECT si FROM g ORDER BY si DESC LIMIT 3",
	"SELECT id, si FROM g ORDER BY si, id LIMIT 3",
	"SELECT id FROM g WHERE a * b || c = 62 ORDER BY id",
	"SELECT count(*) FROM g WHERE a * b || c > 100",
	"SELECT id, a * b || c FROM g ORDER BY a * b || c, id LIMIT 5",
	"SELECT count(*) FROM g WHERE sv = '33x'",
	"SELECT count(*) FROM g WHERE sw = ' 3'",
	"SELECT count(*) FROM g WHERE v = 51",
	"PRAGMA integrity_check",
}

func TestLegacyConcatFixtureAgainstC(t *testing.T) {
	testLegacyConcatAgainstC(t, "legacy-concat", legacyConcatSetup)
}

func TestLegacyConcatV10FixtureAgainstC(t *testing.T) {
	testLegacyConcatAgainstC(t, "legacy-concat-v10", append(slices.Clone(legacyConcatSetup), legacyConcatV10Setup...))
}

// copyLegacyConcatFixture copies driver/testdata/<name> to dir.
func copyLegacyConcatFixture(t *testing.T, name, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "fixture.musq")
	for _, suffix := range []string{"", ".delta"} {
		data, err := os.ReadFile(filepath.Join("..", "driver", "testdata", name, "fixture.musq"+suffix))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func openLegacyConcat(t *testing.T, driverName, p string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driverName, p)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	return db
}

func testLegacyConcatAgainstC(t *testing.T, name string, setup []string) {
	dir := t.TempDir()
	cdb := openLegacyConcat(t, "sqlite3", filepath.Join(dir, "c.db"))
	defer cdb.Close()
	for _, s := range setup {
		if _, err := cdb.Exec(s); err != nil {
			t.Fatalf("C: %s: %v", s, err)
		}
	}
	path := copyLegacyConcatFixture(t, name, dir)
	compare := func(stage string, db *sql.DB) {
		t.Helper()
		for _, q := range legacyConcatQueries {
			if got, want := renderQuery(db, q), renderQuery(cdb, q); got != want {
				t.Errorf("%s: %s\n  C:     %s\n  musql: %s", stage, q, want, got)
			}
		}
	}

	db := openLegacyConcat(t, driver.DriverName, path)
	compare("read", db)
	db.Close()

	exported := filepath.Join(dir, "exported.db")
	if err := sqliteconv.Export(path, exported, 0); err != nil {
		t.Fatal(err)
	}
	edb := openLegacyConcat(t, "sqlite3", exported)
	compare("exported, read by C", edb)
	edb.Close()

	const write = "INSERT INTO g(id,a,b,c,w,j) VALUES (20001,5,6,'2',' ','[4,5]')"
	if _, err := cdb.Exec(write); err != nil {
		t.Fatal(err)
	}
	db = openLegacyConcat(t, driver.DriverName, path)
	if _, err := db.Exec(write); err != nil {
		t.Fatal(err)
	}
	compare("after a write", db)
	db.Close()
	db = openLegacyConcat(t, driver.DriverName, path)
	defer db.Close()
	compare("reopened after a write", db)
}

// TestLegacyConcatRaiseFixtureExport exports driver/testdata/legacy-concat-raise,
// whose VIRTUAL x, which h_x indexes, raises under the new parse where w is
// 'x'. C writing that index computes each row's key (sqlite3RefillIndex), and
// raises, so the export refuses with the same error rather than writing a
// key for those rows.
func TestLegacyConcatRaiseFixtureExport(t *testing.T) {
	dir := t.TempDir()
	path := copyLegacyConcatFixture(t, "legacy-concat-raise", dir)
	exported := filepath.Join(dir, "exported.db")
	if err := sqliteconv.Export(path, exported, 0); err == nil || !strings.Contains(err.Error(), "malformed JSON") {
		t.Errorf("export: %v, want malformed JSON", err)
	}
	// Without the index C has the rows: x is computed on every read.
	db := openLegacyConcat(t, driver.DriverName, path)
	if _, err := db.Exec("DROP INDEX h_x"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := sqliteconv.Export(path, exported, 0); err != nil {
		t.Fatal(err)
	}
	edb := openLegacyConcat(t, "sqlite3", exported)
	defer edb.Close()
	db = openLegacyConcat(t, driver.DriverName, path)
	defer db.Close()
	for _, q := range []string{
		"SELECT id, x, y FROM h WHERE id IN (1, 3, 4, 102) ORDER BY id",
		"SELECT id, xs, u FROM h ORDER BY id",
		"SELECT x FROM h WHERE id = 8",
		"SELECT count(*) FROM h WHERE x = 'x2'",
		"SELECT count(*) FROM h WHERE x > ''",
		"SELECT x, count(*) FROM h GROUP BY x",
		"SELECT id FROM h ORDER BY x",
	} {
		if got, want := renderQuery(db, q), renderQuery(edb, q); got != want {
			t.Errorf("%s\n  C over the export: %s\n  musql:             %s", q, want, got)
		}
	}
}
