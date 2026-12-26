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
// row 4 (its w is not JSON), and so does z, an INTEGER one; y never raises.
// The rows sit in segments, in the log, or both (#696). The JIT is set for the
// process (jit_env_test.go), so MUSQL_JIT=0 runs these without it.
func TestGeneratedVirtualColumnarReads(t *testing.T) {
	const (
		create = "CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, u INT)"
		fill   = "WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<40) INSERT INTO h(id, w, u) SELECT i, CASE WHEN i=4 THEN 'x' ELSE '[1,' || (i%7) || ']' END, i%3 FROM c"
		more   = "INSERT INTO h(id, w, u) VALUES(41,'[1,9]',1),(42,'[1,0]',2)"
		addX   = "ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL"
		addY   = "ALTER TABLE h ADD COLUMN y AS (u * 10 + id) VIRTUAL"
		addZ   = "ALTER TABLE h ADD COLUMN z AS (CASE WHEN id = 4 THEN w -> 1 ELSE u END) VIRTUAL"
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
		// A bare column, an ORDER BY or a window over the groups reads the
		// group's row whole, not through an OpColumn.
		"SELECT u, x FROM h GROUP BY u",
		"SELECT x FROM h GROUP BY u",
		"SELECT u, x FROM h GROUP BY u ORDER BY u LIMIT 1",
		"SELECT u, count(*), x FROM h GROUP BY u ORDER BY 1 LIMIT 2",
		"SELECT u FROM h GROUP BY u ORDER BY x",
		"SELECT u, count(*) FROM h GROUP BY u ORDER BY x LIMIT 1",
		"SELECT u, count(*) FROM h GROUP BY u HAVING x IS NULL",
		"SELECT u, row_number() OVER (ORDER BY x) FROM h GROUP BY u",
		"SELECT u, sum(u) OVER (ORDER BY x) FROM h GROUP BY u",
		"SELECT count(*) FROM (SELECT u, x FROM h GROUP BY u)",
		"SELECT u, (SELECT x) FROM h GROUP BY u",
		"SELECT a.u, b.x FROM h a JOIN h b ON a.id = b.id GROUP BY a.u",
		"SELECT a.u, count(*) FROM h a JOIN h b ON a.id = b.id GROUP BY a.u ORDER BY b.x",
		"SELECT u, z FROM h GROUP BY u",
		"SELECT z, count(*) FROM h GROUP BY z",
		"SELECT u, sum(z) FROM h GROUP BY u",
		"SELECT count(*) FROM h a JOIN h b ON b.z = a.u",
		"SELECT count(*) FROM h a JOIN h b ON a.z = b.z",
		"SELECT id FROM h WHERE z = 1 ORDER BY id LIMIT 2",
		// MIN/MAX and the other aggregates one program answers (#704).
		"SELECT min(z), max(z) FROM h",
		"SELECT max(z) FROM h",
		"SELECT count(z) FROM h",
		"SELECT sum(z) FROM h",
		"SELECT min(x), max(x), count(x) FROM h",
		"SELECT min(z), max(z) FROM h WHERE id <> 4",
		"SELECT max(x) FROM h WHERE id > 4",
		"SELECT min(z) FROM h WHERE u = 1",
		"SELECT count(*) FROM h WHERE z > 0",
		"SELECT max(y), min(u) FROM h",
		"SELECT min(y), max(y) FROM h WHERE u = 1",
		"SELECT min(y), max(y) FROM h WHERE y > 100",
		"SELECT max(y) FROM h WHERE id < 20",
		"SELECT count(y), sum(y), total(y), avg(y) FROM h WHERE u > 0",
		"SELECT count(DISTINCT y), count(*) FROM h WHERE y > 50",
		"SELECT min(y), id FROM h",
		"SELECT max(y) FROM h UNION SELECT 0",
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
		"SELECT min(b), max(b), count(b), sum(b) FROM k WHERE a > 3",
		"SELECT max(b) FROM k WHERE b < 10",
		"SELECT count(*) FROM k WHERE b > 8",
		"SELECT min(s), max(s) FROM k WHERE a > 2",
		"SELECT min(r), max(r), typeof(max(r)), sum(r) FROM k",
		"SELECT max(r) FROM k UNION SELECT 0",
		"SELECT max(r) FROM k UNION ALL SELECT min(r) FROM k ORDER BY 1",
		"SELECT m FROM (SELECT max(r) AS m FROM k) ORDER BY m",
		"SELECT max(a), r FROM k",
		"SELECT max(a), r FROM k UNION SELECT 0, 0",
		"SELECT count(DISTINCT b), count(*) FROM k",
		"SELECT m, r FROM (SELECT max(a) AS m, r FROM k) ORDER BY r",
		"SELECT a % 3 AS g, max(r) AS m FROM k GROUP BY g ORDER BY m",
		"SELECT m FROM (SELECT a % 3 AS g, max(r) AS m FROM k GROUP BY g) ORDER BY m",
		"SELECT m FROM (SELECT max(r + 0) AS m FROM k) ORDER BY m",
		"SELECT m FROM (SELECT max(r) AS m FROM k WHERE a < 5) ORDER BY m",
		"CREATE TABLE q(id INTEGER PRIMARY KEY, a INT, j AS (json_array(a)) VIRTUAL, jt TEXT AS (json_object('k', a)) VIRTUAL)",
		"INSERT INTO q(id, a) SELECT id, a FROM k",
		"VACUUM",
		"SELECT max(j), min(jt) FROM q",
		"SELECT json_array(max(j)), json_array(min(jt)) FROM q",
		"SELECT json_array(m) FROM (SELECT max(j) AS m FROM q)",
		"SELECT json_object('x', max(j)) FROM q WHERE a > 2",
		"SELECT a % 2, json_array(max(j)) FROM q GROUP BY 1",
		"ALTER TABLE k ADD COLUMN c AS (a + 1) VIRTUAL",
		"SELECT id, c FROM k ORDER BY c DESC, id LIMIT 3",
		"SELECT min(c), max(c) FROM k",
		"SELECT min(c), max(c), min(b) FROM k WHERE a < 9",
		"INSERT INTO k(id, a, t) VALUES(31, 100, 'z'), (32, NULL, NULL)",
		"SELECT id, b, c FROM k ORDER BY c DESC LIMIT 2",
		"SELECT id, b FROM k ORDER BY b DESC LIMIT 2",
		"SELECT min(b), max(b), min(c), max(c), count(c), count(s) FROM k",
		"SELECT max(b), max(s) FROM k WHERE a > 5",
		"SELECT min(r), max(r) FROM k",
		"UPDATE k SET a = -5 WHERE id = 3",
		"SELECT min(b), max(c), min(r) FROM k",
	}
	setups := map[string][]string{
		"segments":            {create, fill, "VACUUM", addX, addY, addZ},
		"segments-after-add":  {create, fill, addX, addY, addZ, "VACUUM"},
		"log":                 {create, fill, addX, addY, addZ},
		"segments-and-log":    {create, fill, "VACUUM", more, addX, addY, addZ},
		"segments-update-log": {create, fill, "VACUUM", addX, addY, addZ, "UPDATE h SET u = u + 1 WHERE id > 30"},
		// Rows in the log written after the columns were: x is NULL for 43, z
		// for 44, each the value its expression computes.
		"segments-then-log": {create, fill, "VACUUM", addX, addY, addZ, more, "INSERT INTO h(id, w, u) VALUES(43,'[5]',2),(44,'[1,3]',NULL)"},
	}
	for name, setup := range setups {
		differ(t, "gencol-columnar "+name, append(append([]string{}, setup...), reads...))
	}
	differ(t, "gencol-columnar declared", declared)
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
	mdb, err := sql.Open("sqlite", importedForMusql(t, cpath))
	if err != nil {
		t.Fatal(err)
	}
	defer mdb.Close()
	for _, q := range []string{
		"SELECT id, c FROM k ORDER BY c DESC LIMIT 2",
		"SELECT id, b FROM k ORDER BY b DESC LIMIT 2",
		"SELECT id, w FROM k ORDER BY w LIMIT 2",
		"SELECT c, count(*) FROM k GROUP BY c ORDER BY c DESC LIMIT 2",
		"SELECT count(*) FROM (SELECT DISTINCT b FROM k)",
		"SELECT count(*) FROM k WHERE c > 60",
		"SELECT max(c), min(b) FROM k",
		"SELECT min(b), max(b), count(b), sum(b) FROM k",
		"SELECT max(b) FROM k WHERE a > 50",
		"SELECT min(x), max(x) FROM k",
		"SELECT count(x) FROM k",
		"SELECT max(x) FROM k WHERE id > 4",
		"SELECT id, x FROM k ORDER BY x LIMIT 1",
		"SELECT count(*) FROM (SELECT DISTINCT x FROM k)",
		"SELECT a, x FROM k GROUP BY a LIMIT 2",
		"SELECT count(*) FROM k p JOIN k q ON q.b = p.a",
		"SELECT count(*) FROM k p JOIN k q ON q.c = p.c + 0",
		"SELECT p.id, q.id FROM k p JOIN k q ON q.c = p.id ORDER BY 1, 2 LIMIT 4",
	} {
		want, werr := queryRows634(cdb, q)
		got, gerr := queryRows634(mdb, q)
		if (werr != nil) != (gerr != nil) || fmt.Sprint(want) != fmt.Sprint(got) {
			t.Errorf("%s:\n C:     %v %v\n musql: %v %v", q, want, werr, got, gerr)
		}
	}
}
