package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

type orderLimitDestCase struct {
	q    string
	args []Value
	want string
}

// orderLimitDestSession is a session over h, whose row 3 has a VIRTUAL column
// that raises; row 3 sorts third by u.
func orderLimitDestSession(t *testing.T) *Session {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path,
		`CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, u INT)`,
		`INSERT INTO h VALUES(1,'[1,1]',1),(2,'[0,2]',0),(3,'x',1),(4,'[4,4]',5),(5,'[5,5]',2)`,
		`ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL`,
		`CREATE VIEW v2 AS SELECT id, x FROM h ORDER BY u LIMIT 2`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	return n
}

// checkOrderLimitDest runs each case, "ERR" standing for any error.
func checkOrderLimitDest(t *testing.T, n *Session, cases []orderLimitDestCase) {
	t.Helper()
	for _, tc := range cases {
		_, rows, err := n.Query(tc.q, tc.args)
		got := "ERR"
		if err == nil {
			out := make([]string, len(rows))
			for i, r := range rows {
				cells := make([]string, len(r))
				for j, v := range r {
					switch v.Typ {
					case Int:
						cells[j] = fmt.Sprint(v.I)
					case Null:
						cells[j] = "NULL"
					default:
						cells[j] = string(v.S)
					}
				}
				out[i] = strings.Join(cells, "|")
			}
			got = strings.Join(out, " ")
		}
		if got != tc.want {
			t.Errorf("%s %v:\n got  %s (err %v)\n want %s", tc.q, tc.args, got, err, tc.want)
		}
	}
}

// TestOrderLimitDeferredDestinations holds the rows an ORDER BY ... LIMIT
// hands to an IN list, a FROM item C runs as a co-routine, CREATE TABLE AS or
// an INSERT that moves its columns to C's answers: C computes a row's result
// columns only once it passes the LIMIT test there too, so row 3's VIRTUAL
// column is never computed unless row 3 enters the top N. Answers measured
// against C SQLite 3.53.3.
func TestOrderLimitDeferredDestinations(t *testing.T) {
	n := orderLimitDestSession(t)
	for _, s := range []string{
		`CREATE TABLE t2 AS SELECT id, x FROM h ORDER BY u LIMIT 2`,
		`CREATE TABLE t4(a, b)`,
		`INSERT INTO t4(b, a) SELECT id, x FROM h ORDER BY u LIMIT 2`,
	} {
		if err := n.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	for _, s := range []string{
		`CREATE TABLE t3 AS SELECT id, x FROM h ORDER BY u LIMIT 3`,
		`INSERT INTO t4(a, b) SELECT id, x FROM h ORDER BY u LIMIT 2`,
	} {
		if err := n.Exec(s); err == nil {
			t.Errorf("%s: no error, C raises", s)
		}
	}
	checkOrderLimitDest(t, n, []orderLimitDestCase{
		{`SELECT count(*) FROM (SELECT id, x FROM h ORDER BY u LIMIT 2)`, nil, `2`},
		{`SELECT count(*) FROM (SELECT id, x FROM h)`, nil, `5`},
		{`SELECT max(x) FROM (SELECT id, x FROM h ORDER BY u LIMIT 2)`, nil, `2`},
		{`SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 2) WHERE id > 0`, nil, `2|2 1|1`},
		{`SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 3) WHERE id > 0`, nil, `ERR`},
		{`SELECT (SELECT x FROM (SELECT id, x FROM h ORDER BY u LIMIT 1))`, nil, `2`},
		{`SELECT count(*) FROM v2`, nil, `2`},
		{`SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u LIMIT 1)`, nil, `2`},
		{`SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u LIMIT 2) ORDER BY id`, nil, `1 2`},
		{`SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u LIMIT 3)`, nil, `ERR`},
		{`SELECT id FROM h WHERE id IN (SELECT DISTINCT x FROM h ORDER BY u LIMIT 1)`, nil, `ERR`},
		{`SELECT * FROM t2`, nil, `2|2 1|1`},
		{`SELECT a, b FROM t4`, nil, `2|2 1|1`},
	})
}

// TestOrderLimitParamBound: a LIMIT or OFFSET a parameter gives a subquery
// bounds its sorter at run time, each run by its own arguments, so the load
// defers as under a literal.
func TestOrderLimitParamBound(t *testing.T) {
	n := orderLimitDestSession(t)
	one, two, three := []Value{{Typ: Int, I: 1}}, []Value{{Typ: Int, I: 2}}, []Value{{Typ: Int, I: 3}}
	checkOrderLimitDest(t, n, []orderLimitDestCase{
		{`SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT ?)`, one, `2|2`},
		{`SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT ?)`, two, `2|2 1|1`},
		{`SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT ?)`, three, `ERR`},
		{`SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT ?)`, []Value{{Typ: Int, I: 0}}, ``},
		{`SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT ?)`, one, `2|2`},
		{`SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT ? OFFSET ?) WHERE id > 0`, []Value{{Typ: Int, I: 1}, {Typ: Int, I: 1}}, `1|1`},
		{`SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT ? OFFSET ?) WHERE id > 0`, []Value{{Typ: Int, I: 2}, {Typ: Int, I: 1}}, `ERR`},
		{`SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 1 OFFSET ?) WHERE id > 0`, one, `1|1`},
		{`SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u LIMIT ?) ORDER BY id`, two, `1 2`},
		{`SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u LIMIT ?) ORDER BY id`, three, `ERR`},
	})
}
