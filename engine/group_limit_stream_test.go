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
		{`SELECT id, x FROM h GROUP BY id HAVING id <> 1 LIMIT 1`, nil, `2|2`},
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
