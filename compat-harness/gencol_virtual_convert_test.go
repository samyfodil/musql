package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	sqliteconv "github.com/samyfodil/musql/convert/sqlite"
	"github.com/samyfodil/musql/engine"
)

// A file C wrote with VIRTUAL generated columns, converted: the conversion
// writes each row at full width, every VIRTUAL cell computed, or NULL where the
// expression raises, so the columnar paths answer from the cells as they do for
// a table created here (#705). VIRTUAL columns sit before, between and after
// the stored ones. x and jv raise for row 5: C computes every generated column
// of a row it writes, so only ALTER TABLE ADD COLUMN puts them over a row
// whose j is not JSON, and the CREATE text the conversion reads declares them
// like the rest. d came by ALTER TABLE too, so the older records are short. r
// is REAL, whose integral values C stores as integers. The JIT is set for the
// process (jit_env_test.go), so MUSQL_JIT=0 runs these without it.
func TestGeneratedVirtualConverted(t *testing.T) {
	dir := t.TempDir()
	cpath := filepath.Join(dir, "c.db")
	cdb, err := sql.Open("sqlite3", cpath)
	if err != nil {
		t.Fatal(err)
	}
	defer cdb.Close()
	for _, s := range []string{
		`CREATE TABLE t1(id INTEGER PRIMARY KEY, v0 AS (a + 1) VIRTUAL, a INT, b AS (a * 2 + w) VIRTUAL, w INT, s TEXT,
			st AS (s || '-' || a) STORED, j TEXT, r REAL, rv AS (r / 2) VIRTUAL, last AS (w % 7) VIRTUAL)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<3000)
			INSERT INTO t1(id, a, w, s, j, r) SELECT i, (i * 37) % 1000, i % 97, 's' || (i % 13),
			CASE WHEN i = 5 THEN 'bad' ELSE '{ "k" : ' || (i % 11) || ' }' END,
			CASE WHEN i % 3 = 0 THEN i ELSE i + 0.25 END FROM n`,
		`CREATE INDEX t1b ON t1(b)`,
		`CREATE INDEX t1last ON t1(last, w)`,
		`ALTER TABLE t1 ADD COLUMN x AS (j -> '$.k') VIRTUAL`,
		`ALTER TABLE t1 ADD COLUMN jv AS (json(j)) VIRTUAL`,
		`ALTER TABLE t1 ADD COLUMN d INT DEFAULT 5`,
		`ALTER TABLE t1 ADD COLUMN dd AS (d * 10 + a) VIRTUAL`,
		`WITH RECURSIVE n(i) AS (SELECT 3001 UNION ALL SELECT i+1 FROM n WHERE i<3200)
			INSERT INTO t1(id, a, w, s, j, r, d) SELECT i, i % 50, i % 97, 'z', '[1]', i, i % 4 FROM n`,
		`CREATE TABLE wr(k TEXT PRIMARY KEY, g AS (length(k) + v) VIRTUAL, v INT, h AS (v * 3) VIRTUAL, z INT) WITHOUT ROWID`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1500)
			INSERT INTO wr(k, v, z) SELECT 'k' || i, i % 200, i FROM n`,
		`CREATE TABLE t2(id INTEGER PRIMARY KEY, n INT, j TEXT, jv AS (json(j)) VIRTUAL, ja AS (json_array(n, j)) VIRTUAL)`,
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<500)
			INSERT INTO t2(id, n, j) SELECT i, i % 9, '{ "k" : ' || (i % 9) || ', "a" : [1, 2] }' FROM c`,
		`CREATE TABLE p(id INTEGER PRIMARY KEY, name TEXT)`,
		`WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM c WHERE i<99) INSERT INTO p SELECT i, 'p' || (i % 10) FROM c`,
	} {
		if _, err := cdb.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	// Answered from the cells with the JIT on.
	served := []string{
		"SELECT id, v0 FROM t1 ORDER BY v0 DESC, id LIMIT 5",
		"SELECT id, rv FROM t1 ORDER BY rv DESC LIMIT 3",
		"SELECT id, dd FROM t1 ORDER BY dd DESC, id LIMIT 3",
		"SELECT w, count(*), sum(b) FROM t1 GROUP BY w ORDER BY w LIMIT 5",
		"SELECT sum(b) FROM t1",
		"SELECT count(*) FROM t1 WHERE b > 1000",
		"SELECT count(*) FROM t1 WHERE rv > 100.5",
		"SELECT count(*) FROM (SELECT DISTINCT v0 FROM t1)",
	}
	reads := append(append([]string{}, served...),
		"SELECT id, b FROM t1 ORDER BY b DESC, id LIMIT 5",
		"SELECT count(*) FROM (SELECT DISTINCT last FROM t1)",
		"SELECT id, w FROM t1 ORDER BY w DESC, id LIMIT 3",
		"SELECT id, s FROM t1 ORDER BY s DESC, id LIMIT 3",
		"SELECT id, last FROM t1 ORDER BY last DESC, id LIMIT 3",
		"SELECT id, rv, typeof(rv), r FROM t1 ORDER BY rv LIMIT 4",
		"SELECT id, v0 FROM t1 ORDER BY v0, id LIMIT 2 OFFSET 5",
		"SELECT id, st FROM t1 ORDER BY st, id LIMIT 3",
		"SELECT id, d, dd FROM t1 ORDER BY d DESC, dd, id LIMIT 3",
		"SELECT last, count(*) FROM t1 GROUP BY last",
		"SELECT b % 10, max(r), min(rv) FROM t1 GROUP BY 1",
		"SELECT d, sum(dd), count(*) FROM t1 GROUP BY d",
		"SELECT count(*), count(b), min(b), max(b), sum(rv), total(rv) FROM t1",
		"SELECT min(last), max(last), sum(v0), max(dd) FROM t1",
		"SELECT min(w), max(s), max(st) FROM t1",
		"SELECT DISTINCT last FROM t1 ORDER BY last",
		"SELECT count(DISTINCT b) FROM t1",
		"SELECT count(*) FROM (SELECT DISTINCT w FROM t1)",
		"SELECT count(*) FROM t1 WHERE w = 3",
		"SELECT id FROM t1 WHERE b = 40 ORDER BY id",
		"SELECT count(*) FROM t1 WHERE last = 2 AND w > 50",
		"SELECT id FROM t1 WHERE b BETWEEN 100 AND 110 ORDER BY id",
		"SELECT b FROM t1 INDEXED BY t1b ORDER BY b LIMIT 3",
		"SELECT last, w FROM t1 INDEXED BY t1last WHERE last = 3 ORDER BY w DESC LIMIT 2",
		"SELECT sum(dd), count(*) FROM t1 WHERE d = 5",
		// x and jv raise for row 5.
		"SELECT id FROM t1 ORDER BY x LIMIT 1",
		"SELECT id, jv FROM t1 ORDER BY jv LIMIT 1",
		"SELECT max(x) FROM t1",
		"SELECT w, x FROM t1 GROUP BY w",
		"SELECT count(*) FROM t1 WHERE x = 3",
		"SELECT id, x, jv FROM t1 WHERE id IN (4, 6)",
		"SELECT DISTINCT x FROM t1 WHERE id <> 5 ORDER BY x",
		"SELECT id, typeof(jv), json_array(jv) FROM t1 WHERE id BETWEEN 3 AND 7 AND id <> 5",
		// A JSON subtype.
		"SELECT id, jv, ja FROM t2 ORDER BY n DESC, id LIMIT 2",
		"SELECT json_array(jv) FROM t2 ORDER BY n DESC, id LIMIT 2",
		"SELECT json_group_array(jv) FROM (SELECT jv FROM t2 ORDER BY id LIMIT 3)",
		"SELECT n, json_group_array(jv) FROM t2 WHERE id < 20 GROUP BY n ORDER BY n LIMIT 2",
		"SELECT jv ->> '$.k', ja -> 1 FROM t2 ORDER BY n, id LIMIT 3",
		"SELECT max(jv), min(ja) FROM t2",
		"SELECT DISTINCT json_type(jv) FROM t2",
		"SELECT count(*) FROM t2 WHERE jv = '{\"k\":3,\"a\":[1,2]}'",
		// WITHOUT ROWID.
		"SELECT k, g, h FROM wr ORDER BY g DESC, k LIMIT 3",
		"SELECT k, h FROM wr ORDER BY h DESC, k LIMIT 3",
		"SELECT sum(g), max(h), min(g) FROM wr",
		"SELECT v % 5, count(*), sum(h) FROM wr GROUP BY 1",
		"SELECT count(*) FROM wr WHERE h > 300",
		"SELECT DISTINCT g % 7 FROM wr ORDER BY 1",
		"SELECT * FROM wr WHERE k = 'k77'",
		// Joins.
		"SELECT count(*) FROM t1 JOIN p ON p.id = t1.w",
		"SELECT p.name, sum(t1.b) FROM t1 JOIN p ON p.id = t1.last GROUP BY p.name ORDER BY 1",
		"SELECT count(*) FROM t1 a JOIN t1 c ON c.b = a.w",
		"SELECT a.id, c.id FROM t1 a JOIN t1 c ON c.v0 = a.w ORDER BY 1, 2 LIMIT 5",
		"SELECT count(*), sum(wr.h) FROM wr JOIN t1 ON t1.id = wr.v",
		"SELECT t2.id, t1.b FROM t2 JOIN t1 ON t1.id = t2.n ORDER BY t1.b DESC, t2.id LIMIT 3",
	)
	writes := []string{
		"INSERT INTO t1(id, a, w, s, j, r, d) VALUES(4000, 999, 96, 'new', '{\"k\":42}', 7, 1)",
		"UPDATE t1 SET w = w + 1 WHERE id % 7 = 0",
		"DELETE FROM t1 WHERE id % 11 = 0",
		"UPDATE wr SET v = v + 1000 WHERE z % 13 = 0",
		"INSERT INTO t2(id, n, j) VALUES(501, 100, '{\"k\":100}')",
	}
	mpath := filepath.Join(dir, "m.musq")
	if err := sqliteconv.Import(cpath, mpath, sqliteconv.ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	mdb, err := sql.Open("sqlite", mpath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { mdb.Close() }()
	compare := func(stage string, want, got *sql.DB) {
		t.Helper()
		for _, q := range reads {
			w, werr := queryTyped705(want, q)
			g, gerr := queryTyped705(got, q)
			if (werr != nil) != (gerr != nil) || w != g {
				t.Errorf("%s: %s:\n C:     %s %v\n musql: %s %v", stage, q, w, werr, g, gerr)
			}
		}
	}
	compare("converted", cdb, mdb)
	if engine.JITEnabled() {
		for _, q := range served {
			engine.ResetSegFilterCountersForTest()
			if _, err := queryTyped705(mdb, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			if n, _ := engine.SegFilterCountersForTest(); n == 0 {
				t.Errorf("%s: not answered from the segments", q)
			}
		}
	}
	exportAndCompare := func(stage string) {
		t.Helper()
		if err := mdb.Close(); err != nil {
			t.Fatal(err)
		}
		back := filepath.Join(t.TempDir(), "back.db")
		if err := sqliteconv.Export(mpath, back, 0); err != nil {
			t.Fatalf("%s: export: %v", stage, err)
		}
		bdb, err := sql.Open("sqlite3", back)
		if err != nil {
			t.Fatal(err)
		}
		defer bdb.Close()
		if got, err := queryTyped705(bdb, "PRAGMA integrity_check"); err != nil || got != "[string:ok]" {
			t.Fatalf("%s: exported integrity_check: %s %v", stage, got, err)
		}
		for _, q := range []string{
			"SELECT id, v0, a, b, w, s, st, j, r, rv, last, d, dd FROM t1 ORDER BY id",
			"SELECT id, x, jv FROM t1 WHERE id <> 5 ORDER BY id",
			"SELECT * FROM wr ORDER BY k", "SELECT * FROM t2 ORDER BY id",
			"SELECT type, name, tbl_name, sql FROM sqlite_schema ORDER BY name",
		} {
			w, werr := queryTyped705(cdb, q)
			g, gerr := queryTyped705(bdb, q)
			if werr != nil || gerr != nil || w != g {
				t.Errorf("%s: exported %s differs: %v %v", stage, q, werr, gerr)
			}
		}
		compare(stage+" exported", cdb, bdb)
		if mdb, err = sql.Open("sqlite", mpath); err != nil {
			t.Fatal(err)
		}
	}
	exportAndCompare("converted")
	for _, s := range writes {
		if _, err := cdb.Exec(s); err != nil {
			t.Fatalf("C: %s: %v", s, err)
		}
		if _, err := mdb.Exec(s); err != nil {
			t.Fatalf("musql: %s: %v", s, err)
		}
	}
	compare("written", cdb, mdb)
	for _, db := range []*sql.DB{cdb, mdb} {
		if _, err := db.Exec("VACUUM"); err != nil {
			t.Fatal(err)
		}
	}
	compare("vacuumed", cdb, mdb)
	exportAndCompare("vacuumed")
}

// queryTyped705 renders q's rows with each value's Go type, so an integer and
// a REAL of the same value differ.
func queryTyped705(db *sql.DB, q string) (string, error) {
	rows, err := db.Query(q)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		scan := make([]any, len(cols))
		for i := range vals {
			scan[i] = &vals[i]
		}
		if err := rows.Scan(scan...); err != nil {
			return "", err
		}
		cells := make([]string, len(vals))
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			cells[i] = fmt.Sprintf("%T:%v", v, v)
		}
		out = append(out, "["+strings.Join(cells, " ")+"]")
	}
	return strings.Join(out, ";"), rows.Err()
}
