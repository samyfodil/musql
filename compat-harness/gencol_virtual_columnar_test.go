package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// A VIRTUAL generated column read by a statement the columnar paths could
// answer (ORDER BY ... LIMIT, MIN/MAX, DISTINCT, GROUP BY, joins): its stored
// cell is not its value, so a row written before ALTER TABLE ADD COLUMN, or one
// whose expression raises, must be computed by the VDBE's read. x raises for
// row 4 (its w is not JSON); y never raises. The rows sit in segments, in the
// log, or both, and each runs with the JIT on and off (#696).
func TestGeneratedVirtualColumnarReads(t *testing.T) {
	const (
		create = "CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, u INT)"
		fill   = "WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<40) INSERT INTO h(id, w, u) SELECT i, CASE WHEN i=4 THEN 'x' ELSE '[1,' || (i%7) || ']' END, i%3 FROM c"
		more   = "INSERT INTO h(id, w, u) VALUES(41,'[1,9]',1),(42,'[1,0]',2)"
		addX   = "ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL"
		addY   = "ALTER TABLE h ADD COLUMN y AS (u * 10 + id) VIRTUAL"
	)
	reads := []string{
		"SELECT id, x FROM h ORDER BY x LIMIT 1",
		"SELECT id FROM h ORDER BY x LIMIT 1",
		"SELECT x FROM h ORDER BY x LIMIT 1",
		"SELECT id, x FROM h ORDER BY x DESC LIMIT 1",
		"SELECT id, x FROM h ORDER BY x LIMIT 2 OFFSET 3",
		"SELECT id FROM h ORDER BY x, id LIMIT 3",
		"SELECT id, x FROM h ORDER BY x COLLATE NOCASE LIMIT 1",
		"SELECT id, x FROM h ORDER BY x",
		"SELECT id, x FROM h WHERE u = 1 ORDER BY x LIMIT 1",
		"SELECT id FROM h WHERE id < 3 ORDER BY x LIMIT 1",
		"SELECT id, x FROM h WHERE id = 1",
		"SELECT min(x) FROM h",
		"SELECT max(x) FROM h",
		"SELECT count(x) FROM h",
		"SELECT DISTINCT x FROM h",
		"SELECT count(DISTINCT x) FROM h",
		"SELECT x, count(*) FROM h GROUP BY x",
		"SELECT u, max(x) FROM h GROUP BY u",
		"SELECT id FROM h WHERE x = '2' LIMIT 1",
		"SELECT count(*) FROM h WHERE x IS NULL",
		"SELECT id, row_number() OVER (ORDER BY x) FROM h LIMIT 1",
		"SELECT a.id FROM h a JOIN h b ON a.id = b.id ORDER BY a.x LIMIT 1",
		"SELECT count(*) FROM (SELECT x FROM h ORDER BY x LIMIT 5)",
		"SELECT id FROM h ORDER BY y LIMIT 1",
		"SELECT id, y FROM h ORDER BY y DESC LIMIT 2",
		"SELECT id, y FROM h ORDER BY y LIMIT 2 OFFSET 3",
		"SELECT y FROM h ORDER BY y LIMIT 2",
		"SELECT min(y), max(y), count(y), sum(y) FROM h",
		"SELECT DISTINCT y FROM h ORDER BY y LIMIT 3",
		"SELECT count(*) FROM h GROUP BY y LIMIT 2",
		"SELECT u, max(y) FROM h GROUP BY u",
		"SELECT count(*) FROM h WHERE y > 30",
		"SELECT id FROM h WHERE y > 30 ORDER BY id LIMIT 2",
		"SELECT id, u FROM h ORDER BY u, id LIMIT 2",
		"SELECT id FROM h ORDER BY id DESC LIMIT 2",
	}
	declared := []string{
		"CREATE TABLE k(id INTEGER PRIMARY KEY, a INT, t TEXT, b AS (a * 2) VIRTUAL, r REAL AS (a) VIRTUAL, s AS (t || '!') VIRTUAL)",
		"WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<30) INSERT INTO k(id, a, t) SELECT i, (i * 7) % 11, 'v' || (i % 5) FROM c",
		"VACUUM",
		"SELECT id, b FROM k ORDER BY b LIMIT 3",
		"SELECT id, b FROM k ORDER BY b DESC, id LIMIT 3",
		"SELECT r FROM k ORDER BY a LIMIT 3",
		"SELECT id, s FROM k ORDER BY s DESC, id LIMIT 3",
		"SELECT min(b), max(b), max(s) FROM k",
		"SELECT b, count(*) FROM k GROUP BY b ORDER BY b LIMIT 3",
		"SELECT DISTINCT s FROM k ORDER BY s",
		"ALTER TABLE k ADD COLUMN c AS (a + 1) VIRTUAL",
		"SELECT id, c FROM k ORDER BY c DESC, id LIMIT 3",
		"SELECT min(c), max(c) FROM k",
		"INSERT INTO k(id, a, t) VALUES(31, 100, 'z')",
		"SELECT id, b, c FROM k ORDER BY c DESC LIMIT 2",
		"SELECT id, b FROM k ORDER BY b DESC LIMIT 2",
	}
	setups := map[string][]string{
		"segments":            {create, fill, "VACUUM", addX, addY},
		"segments-after-add":  {create, fill, addX, addY, "VACUUM"},
		"log":                 {create, fill, addX, addY},
		"segments-and-log":    {create, fill, "VACUUM", more, addX, addY},
		"segments-update-log": {create, fill, "VACUUM", addX, addY, "UPDATE h SET u = u + 1 WHERE id > 30"},
	}
	for _, jit := range []string{"1", "0"} {
		t.Run("jit="+jit, func(t *testing.T) {
			t.Setenv("MUSQL_JIT", jit)
			for name, setup := range setups {
				differ(t, "gencol-columnar "+name, append(append([]string{}, setup...), reads...))
			}
			differ(t, "gencol-columnar declared", declared)
		})
	}
}

// A file C wrote, converted: its records hold no VIRTUAL column, so the
// segments hold each row by its stored slots, and the cells from b on are not
// in their places; x was added over a row whose x raises.
func TestGeneratedVirtualColumnarImported(t *testing.T) {
	cpath := filepath.Join(t.TempDir(), "c.db")
	cdb, err := sql.Open("sqlite3", cpath)
	if err != nil {
		t.Fatal(err)
	}
	defer cdb.Close()
	for _, s := range []string{
		"CREATE TABLE k(id INTEGER PRIMARY KEY, a INT, b AS (a * 2) VIRTUAL, c INT, w TEXT)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<40) INSERT INTO k(id, a, c, w) SELECT i, 100 - i, i * 3, CASE WHEN i = 4 THEN 'x' ELSE '[1,' || i || ']' END FROM n",
		"ALTER TABLE k ADD COLUMN x AS (w -> 1) VIRTUAL",
	} {
		if _, err := cdb.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	mpath := importedForMusql(t, cpath)
	for _, jit := range []string{"1", "0"} {
		t.Setenv("MUSQL_JIT", jit)
		mdb, err := sql.Open("sqlite", mpath)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			"SELECT id, c FROM k ORDER BY c DESC LIMIT 2",
			"SELECT id, b FROM k ORDER BY b DESC LIMIT 2",
			"SELECT id, w FROM k ORDER BY w LIMIT 2",
			"SELECT c, count(*) FROM k GROUP BY c ORDER BY c DESC LIMIT 2",
			"SELECT count(*) FROM (SELECT DISTINCT b FROM k)",
			"SELECT count(*) FROM k WHERE c > 60",
			"SELECT max(c), min(b) FROM k",
			"SELECT id, x FROM k ORDER BY x LIMIT 1",
			"SELECT count(*) FROM (SELECT DISTINCT x FROM k)",
		} {
			want, werr := queryRows634(cdb, q)
			got, gerr := queryRows634(mdb, q)
			if (werr != nil) != (gerr != nil) || fmt.Sprint(want) != fmt.Sprint(got) {
				t.Errorf("jit=%s %s:\n C:     %v %v\n musql: %v %v", jit, q, want, werr, got, gerr)
			}
		}
		mdb.Close()
	}
}
