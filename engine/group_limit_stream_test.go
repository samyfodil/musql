package engine

import (
	"path/filepath"
	"testing"
)

// groupLimitStreamDB is h with row 3's VIRTUAL x raising; by u, row 3 is the
// second row of the group u = 1.
func groupLimitStreamDB(t *testing.T) string {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path,
		`CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, u INT)`,
		`INSERT INTO h VALUES(1,'[1,1]',1),(2,'[0,2]',0),(3,'x',1),(4,'[4,4]',5),(5,'[5,5]',2)`,
		`ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL`,
		`CREATE INDEX hu ON h(u)`)
	return path
}

// TestGroupLimitStream: a GROUP BY whose loop delivers its groups stops
// reading where its LIMIT is used up, as C's sort-free GROUP BY loop does, so
// a VIRTUAL column of a row past it is never computed. Answers measured
// against C SQLite 3.53.3.
func TestGroupLimitStream(t *testing.T) {
	n, err := OpenWrite(groupLimitStreamDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	two := []Value{{Typ: Int, I: 2}}
	checkOrderLimitDest(t, n, []orderLimitDestCase{
		{`SELECT id, x FROM h GROUP BY id LIMIT 2`, nil, `1|1 2|2`},
		{`SELECT id, x FROM h GROUP BY id LIMIT 3`, nil, `ERR`},
		{`SELECT id, x FROM h GROUP BY id LIMIT ?`, two, `1|1 2|2`},
		{`SELECT id, count(*), x FROM h GROUP BY id LIMIT 2`, nil, `1|1|1 2|1|2`},
		{`SELECT id, x FROM h GROUP BY id LIMIT 1 OFFSET 1`, nil, `2|2`},
		{`SELECT id, w -> 1 FROM h GROUP BY id LIMIT 1 OFFSET 3`, nil, `4|4`},
		{`SELECT id FROM h WHERE x IS NOT NULL GROUP BY id LIMIT 2`, nil, `ERR`},
		{`SELECT DISTINCT x FROM h GROUP BY id LIMIT 2`, nil, `1 2`},
		{`SELECT (SELECT x FROM h GROUP BY id)`, nil, `1`},
		{`SELECT EXISTS (SELECT x FROM h GROUP BY id)`, nil, `1`},
		{`SELECT u, x FROM h GROUP BY u LIMIT 2`, nil, `0|2 1|1`},
		{`SELECT u, count(x) FROM h GROUP BY u LIMIT 2`, nil, `ERR`},
		{`SELECT u, max(id), x FROM h GROUP BY u LIMIT 1`, nil, `0|2|2`},
		{`SELECT u, max(id), x FROM h GROUP BY u LIMIT 2`, nil, `ERR`},
		{`SELECT u, x FROM h GROUP BY u ORDER BY u DESC LIMIT 2`, nil, `5|4 2|5`},
		{`SELECT u, x FROM h GROUP BY u ORDER BY u DESC LIMIT 3`, nil, `ERR`},
		{`SELECT u, sum(id) FROM h GROUP BY u HAVING sum(id) > 3 LIMIT 1`, nil, `1|4`},
		{`SELECT id, x FROM h GROUP BY id ORDER BY id DESC LIMIT 2`, nil, `5|5 4|4`},
		{`SELECT id, x FROM h GROUP BY id ORDER BY id DESC LIMIT 3`, nil, `ERR`},
		{`SELECT DISTINCT w -> 0 FROM h GROUP BY id LIMIT 2`, nil, `1 0`},
		{`SELECT u, sum(CASE WHEN u = 1 THEN 9223372036854775807 ELSE 1 END) FROM h GROUP BY u LIMIT 1`, nil, `0|1`},
		{`SELECT u, sum(CASE WHEN u = 1 THEN 9223372036854775807 ELSE 1 END) FROM h GROUP BY u LIMIT 2`, nil, `ERR`},
		{`SELECT (SELECT sum(CASE WHEN u = 1 THEN 9223372036854775807 ELSE 1 END) FROM h GROUP BY u)`, nil, `1`},
	})
}

// groupLimitBatchDB is q, whose group u = 3 raises in abs(v), and whose last
// group's 400 rows make a batch leave enough of them unread to be taken
// (segGroupsCut).
func groupLimitBatchDB(t *testing.T) string {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path,
		`CREATE TABLE q(id INTEGER PRIMARY KEY, u INT, v INT)`,
		`INSERT INTO q VALUES(1,0,1),(2,1,2),(3,1,3),(4,2,4),(5,3,-9223372036854775808)`,
		`WITH RECURSIVE n(i) AS (SELECT 6 UNION ALL SELECT i + 1 FROM n WHERE i < 405) INSERT INTO q SELECT i, 4, i FROM n`,
		`CREATE INDEX qu ON q(u)`)
	return path
}

// TestGroupLimitBatches: a hashed GROUP BY that stops at its LIMIT takes its
// groups a batch at a time. Answers measured against C SQLite 3.53.3.
func TestGroupLimitBatches(t *testing.T) {
	n, err := OpenWrite(groupLimitBatchDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	checkOrderLimitDest(t, n, []orderLimitDestCase{
		{`SELECT u, sum(abs(v)) FROM q GROUP BY u LIMIT 3`, nil, `0|1 1|5 2|4`},
		{`SELECT u, sum(abs(v)) FROM q GROUP BY u LIMIT ?`, []Value{{Typ: Int, I: 3}}, `0|1 1|5 2|4`},
		{`SELECT u, sum(abs(v)) FROM q GROUP BY u LIMIT 4`, nil, `ERR`},
		{`SELECT u, sum(abs(v)) FROM q GROUP BY u LIMIT 2 OFFSET 1`, nil, `1|5 2|4`},
		{`SELECT u, sum(abs(v)) FROM q GROUP BY u LIMIT 1 OFFSET 3`, nil, `ERR`},
		{`SELECT u, json_group_array(abs(v)) FROM q GROUP BY u LIMIT 2`, nil, `0|[1] 1|[2,3]`},
	})
	if _, got := offsetSkipAsk(t, groupLimitBatchDB(t), `SELECT u, sum(abs(v)) FROM q GROUP BY u LIMIT 2 OFFSET 1`); got != 5 {
		t.Errorf("%d rows read, want 5", got)
	}
}

// TestGroupLimitBatchesWeighed: the batches are taken only where they leave
// a quarter of the rows unread (segGroupsCut), and never under a WHERE or
// HAVING, which may leave the cap unmet (groupCutOf); elsewhere the loop
// reads every row, as with no LIMIT, and answers the same.
func TestGroupLimitBatchesWeighed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path,
		`CREATE TABLE r(id INTEGER PRIMARY KEY, u INT, v INT)`,
		`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 99) INSERT INTO r SELECT i + 1, i / 10, i FROM n`,
		`CREATE INDEX ru ON r(u)`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	for _, tc := range []struct {
		q       string
		want    string
		batched bool
	}{
		{`SELECT u, sum(abs(v)) FROM r GROUP BY u LIMIT 2`, `0 45|1 145`, true},
		{`SELECT u, sum(abs(v)) FROM r GROUP BY u ORDER BY u DESC LIMIT 1`, `9 945`, true},
		{`SELECT u, sum(abs(v)) FROM r GROUP BY u LIMIT 1 OFFSET 5`, `5 545`, true},
		{`SELECT u, sum(abs(v)) FROM r GROUP BY u LIMIT 1 OFFSET 6`, `6 645`, true},
		{`SELECT u, sum(abs(v)) FROM r GROUP BY u LIMIT 1 OFFSET 7`, `7 745`, false},
		{`SELECT u, sum(abs(v)) FROM r WHERE v >= 0 GROUP BY u LIMIT 2`, `0 45|1 145`, false},
		{`SELECT u, sum(abs(v)) FROM r GROUP BY u HAVING count(*) > 0 LIMIT 2`, `0 45|1 145`, false},
		{`SELECT id, sum(abs(v)) FROM r GROUP BY id LIMIT 75`, ``, true},
		{`SELECT id, sum(abs(v)) FROM r GROUP BY id LIMIT 76`, ``, false},
		{`SELECT u, sum(abs(v)) FROM r GROUP BY u LIMIT 1 OFFSET 8`, `8 845`, false},
		{`SELECT u, sum(abs(v)) FROM r GROUP BY u LIMIT 9 OFFSET 8`, `8 845|9 945`, false},
		{`SELECT u, sum(abs(v)) FROM r GROUP BY u ORDER BY u DESC LIMIT 9`, `9 945|8 845|7 745|6 645|5 545|4 445|3 345|2 245|1 145`, false},
	} {
		before := segGroupCuts.Load()
		_, rows, err := n.Query(tc.q, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if got := renderPlain(rows); tc.want != "" && got != tc.want {
			t.Errorf("%s: %s, want %s", tc.q, got, tc.want)
		}
		if got := segGroupCuts.Load() > before; got != tc.batched {
			t.Errorf("%s: batched %v, want %v", tc.q, got, tc.batched)
		}
	}
	if err := n.Exec(`INSERT INTO r VALUES(101, 0, 1)`); err != nil {
		t.Fatal(err)
	}
	before := segGroupCuts.Load()
	if _, rows, err := n.Query(`SELECT u, sum(abs(v)) FROM r GROUP BY u LIMIT 1`, nil); err != nil || renderPlain(rows) != `0 46` {
		t.Errorf("after a write: %v %v", rows, err)
	}
	if segGroupCuts.Load() != before {
		t.Errorf("a table with a row written since it was read whole took its groups a batch at a time")
	}
}

// The rows read are the ones the loop lands on before the LIMIT stops it:
// those of the groups let out and the first row of the next.
func TestGroupLimitStreamReads(t *testing.T) {
	path := groupLimitStreamDB(t)
	for _, tc := range []struct {
		q    string
		want int64
	}{
		{`SELECT id, x FROM h GROUP BY id LIMIT 2`, 3},
		{`SELECT u, x FROM h GROUP BY u LIMIT 2`, 4},
		{`SELECT u, count(*) FROM h GROUP BY u LIMIT 1 OFFSET 1`, 4},
	} {
		if _, got := offsetSkipAsk(t, path, tc.q); got != tc.want {
			t.Errorf("%s: %d rows read, want %d", tc.q, got, tc.want)
		}
	}
}
