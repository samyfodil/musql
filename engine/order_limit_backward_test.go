package engine

import (
	"path/filepath"
	"testing"
)

// TestOrderLimitBackwardRowid: C walks the rowid backward for ORDER BY id
// DESC and computes the result columns of the rows its LIMIT lets out only,
// past the OFFSET, so row 1's raising VIRTUAL column stays uncomputed unless
// row 1 is let out. Answers measured against C SQLite 3.53.3.
func TestOrderLimitBackwardRowid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path,
		`CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, u INT)`,
		`INSERT INTO h VALUES(1,'x',1),(2,'[0,2]',0),(3,'[1,1]',1),(4,'[4,4]',5),(5,'[5,5]',2)`,
		`ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL`,
		`CREATE TABLE t4(a, b)`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	two := []Value{{Typ: Int, I: 2}}
	for _, s := range []string{
		`CREATE TABLE t2 AS SELECT id, x FROM h ORDER BY id DESC LIMIT 2`,
		`INSERT INTO t4(a, b) SELECT id, x FROM h ORDER BY id DESC LIMIT 4`,
	} {
		if err := n.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	checkOrderLimitDest(t, n, []orderLimitDestCase{
		{`SELECT id, x FROM h ORDER BY id DESC LIMIT 2`, nil, `5|5 4|4`},
		{`SELECT id, x FROM h ORDER BY id DESC LIMIT 4`, nil, `5|5 4|4 3|1 2|2`},
		{`SELECT id, x FROM h ORDER BY id DESC LIMIT 5`, nil, `ERR`},
		{`SELECT id, x FROM h ORDER BY id DESC LIMIT 2 OFFSET 2`, nil, `3|1 2|2`},
		{`SELECT id, x FROM h ORDER BY id DESC LIMIT 2 OFFSET 3`, nil, `ERR`},
		{`SELECT id, x FROM h ORDER BY id DESC LIMIT 0`, nil, ``},
		{`SELECT id, x FROM h ORDER BY id DESC LIMIT -1`, nil, `ERR`},
		{`SELECT id, x FROM h ORDER BY id DESC LIMIT ?`, two, `5|5 4|4`},
		{`SELECT id, x FROM h ORDER BY rowid DESC, x LIMIT 2`, nil, `5|5 4|4`},
		{`SELECT x, id FROM h ORDER BY 2 DESC LIMIT 2`, nil, `5|5 4|4`},
		{`SELECT id, w -> 1 FROM h WHERE u > 0 ORDER BY id DESC LIMIT 3`, nil, `5|5 4|4 3|1`},
		{`SELECT id, x FROM h WHERE id < 3 ORDER BY id DESC LIMIT 2`, nil, `ERR`},
		{`SELECT id, x FROM h ORDER BY id LIMIT 2`, nil, `ERR`},
		{`SELECT id, (SELECT x FROM h AS q WHERE q.id = h.id) FROM h ORDER BY id DESC LIMIT 2`, nil, `5|5 4|4`},
		{`SELECT (SELECT x FROM h ORDER BY id DESC LIMIT 1 OFFSET 3)`, nil, `2`},
		{`SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY id DESC LIMIT 2) ORDER BY id`, nil, `4 5`},
		{`SELECT * FROM t2`, nil, `5|5 4|4`},
		{`SELECT * FROM t4`, nil, `5|5 4|4 3|1 2|2`},
	})
}

// The row a reload reads again is not counted twice: the rows read are the
// scan's, as for a result read from the sorter.
func TestOrderLimitBackwardRowidReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path,
		`CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, u INT)`,
		`INSERT INTO h VALUES(1,'x',1),(2,'[0,2]',0),(3,'[1,1]',1),(4,'[4,4]',5),(5,'[5,5]',2)`,
		`ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL`)
	read := func(q string) int64 {
		_, n := offsetSkipAsk(t, path, q)
		return n
	}
	for _, q := range [][2]string{
		{`SELECT id, x FROM h ORDER BY id DESC LIMIT 2`, `SELECT id, w FROM h ORDER BY id DESC LIMIT 2`},
		{`SELECT id, x FROM h ORDER BY id DESC LIMIT 2 OFFSET 1`, `SELECT id, w FROM h ORDER BY id DESC LIMIT 2 OFFSET 1`},
		{`SELECT id, x FROM h WHERE u > 0 ORDER BY id DESC LIMIT 2`, `SELECT id, w FROM h WHERE u > 0 ORDER BY id DESC LIMIT 2`},
	} {
		if got, want := read(q[0]), read(q[1]); got != want {
			t.Errorf("%s: %d rows read, %d for %s", q[0], got, want, q[1])
		}
	}
}

// The drain that reads sorted rows again is the order kernel's shape too:
// with every VIRTUAL cell its value, the rows come from the segments, and
// with one that is not, from the loop, which raises.
func TestOrderLimitBackwardRowidServed(t *testing.T) {
	if !JITEnabled() {
		t.Skip("the columnar paths are the JIT's")
	}
	path := filepath.Join(t.TempDir(), "v.musq")
	buildDB(t, path, `CREATE TABLE k(id INTEGER PRIMARY KEY, a INT, j TEXT, b AS (a * 2) VIRTUAL)`,
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<300) INSERT INTO k(id, a, j) SELECT i, i % 50, CASE WHEN i = 7 THEN 'bad' ELSE i END FROM c`)
	execDB(t, path, `VACUUM`)
	served := func(q, want string) {
		t.Helper()
		before, declined := segFilterServed.Load(), segVirtualDeclined.Load()
		wantGenRows(t, path, q, want)
		if segFilterServed.Load() == before || segVirtualDeclined.Load() != declined {
			t.Fatalf("%s: not answered from the segments", q)
		}
	}
	served(`SELECT id, b FROM k ORDER BY id DESC LIMIT 2`, "300,0;299,98")
	served(`SELECT b, id, a FROM k ORDER BY id DESC LIMIT 2 OFFSET 1`, "98,299,49;96,298,48")
	// A drain run before, which opened its cursor, leaves nothing the next
	// statement's columnar answer reads.
	execDB(t, path, `CREATE TABLE o(id INTEGER PRIMARY KEY, s TEXT)`, `INSERT INTO o VALUES(1, 'a'), (2, 'b')`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	if _, _, err := n.Query(`SELECT id, s || 'z' FROM o ORDER BY id DESC LIMIT 1`, nil); err != nil {
		t.Fatal(err)
	}
	before := segFilterServed.Load()
	if _, _, err := n.Query(`SELECT id, b FROM k ORDER BY id DESC LIMIT 1`, nil); err != nil {
		t.Fatal(err)
	}
	if segFilterServed.Load() == before {
		t.Fatal("not answered from the segments after another statement's drain")
	}
	execDB(t, path, `ALTER TABLE k ADD COLUMN g AS (json_extract(j, '$')) VIRTUAL`)
	wantGenRows(t, path, `SELECT id, g FROM k ORDER BY id DESC LIMIT 2`, "300,300;299,299")
	_, err = genRows(t, path, `SELECT id, g FROM k ORDER BY id DESC LIMIT 294`)
	wantGenRaise(t, err, "LIMIT 294")
}
