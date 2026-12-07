package engine

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestWindowSubSelectLimit holds a window over a subquery with a LIMIT to C's
// answers (windowSubSelectLimit): C flattens the subquery into the sub-select
// the window makes of its FROM clause, ordered by the innermost window's
// keys, and the LIMIT counts the sorted rows. Measured against C SQLite
// 3.53.2.
//
// The LIMIT stays where C does not flatten: an OFFSET (14), a WHERE on the
// statement (19) or one pushed into it from the enclosing query, a join (8),
// an aggregate (9), an ORDER BY in the subquery under a keyed window (11), a
// DISTINCT subquery (4), a MATERIALIZED CTE (28).
//
// Rows of h that tie across the cut are the ones C's walk of h's index
// reaches first (windowFlattenScan, windowFollowScanPlan).
//
// Declined: a LIMIT that is not an integer literal; a CTE whose column list
// renames a "*"; a WHERE whose push-down is not followed; an integer window
// key over a compound.
func TestWindowSubSelectLimit(t *testing.T) {
	setup := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t VALUES (1,3,9,'x'),(2,1,8,'y'),(3,3,1,'x'),(4,2,7,'z'),(5,1,2,'y'),(6,2,3,'x'),(7,5,4,'w'),(8,4,6,'v'),(9,6,5,'u')`,
		`CREATE TABLE h(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`CREATE INDEX hcb ON h(c, b)`,
		`INSERT INTO h SELECT * FROM t`,
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, r REAL GENERATED ALWAYS AS (a) VIRTUAL)`,
		`INSERT INTO g(k, a) VALUES (1,3),(2,1),(3,3),(4,2),(5,1),(6,2)`,
		`CREATE VIEW vl AS SELECT id k, a w FROM t LIMIT 5`,
		`CREATE VIEW vw AS SELECT k, w, sum(k) OVER (PARTITION BY w ORDER BY k DESC) r FROM (SELECT id k, a w FROM t LIMIT 4)`,
	}
	intRealAnswers(t, setup, []intRealCase{
		{`SELECT quote(lag(y) OVER (ORDER BY z DESC)), z FROM (SELECT id k, c y, c||'!' z, a w FROM t LIMIT 3)`, `NULL|z! 'z'|y! 'y'|y!`},
		{`SELECT sum(w) OVER (ORDER BY z), z FROM (SELECT id k, c y, c||'!' z, a w FROM t LIMIT 4)`, `6|u! 10|v! 15|w! 18|x!`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5)`, `2|1 5|2 4|3 6|4 1|5`},
		{`SELECT k, row_number() OVER (PARTITION BY w) FROM (SELECT id k, a w FROM t LIMIT 5)`, `2|1 5|2 4|1 6|2 1|1`},
		{`SELECT DISTINCT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5)`, `2|1 5|2 4|3 6|4 1|5`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5) ORDER BY k`, `1|5 2|1 4|3 5|2 6|4`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5) ORDER BY k DESC LIMIT 2`, `6|4 5|2`},
		{`SELECT k, row_number() OVER (ORDER BY w), sum(k) OVER (ORDER BY k DESC) FROM (SELECT id k, a w FROM t LIMIT 5)`, `5|1|35 6|2|30 8|3|17 7|4|24 9|5|9`},
		{`SELECT k, sum(k) OVER (ORDER BY k DESC), row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5)`, `6|6|4 5|11|2 4|15|3 2|17|1 1|18|5`},
		{`SELECT k, row_number() OVER (ORDER BY w), count(*) OVER () FROM (SELECT id k, a w FROM t LIMIT 5)`, `2|1|5 5|2|5 4|3|5 1|4|5 3|5|5`},
		{`SELECT k, row_number() OVER win FROM (SELECT id k, a w FROM t LIMIT 5) WINDOW win AS (ORDER BY w DESC)`, `9|1 7|2 8|3 1|4 3|5`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT * FROM (SELECT id k, a w FROM t LIMIT 5))`, `2|1 5|2 4|3 6|4 1|5`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT k, w FROM (SELECT id k, a w FROM t) LIMIT 5)`, `2|1 5|2 4|3 6|4 1|5`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT * FROM (SELECT id k, a w FROM t ORDER BY b) LIMIT 5)`, `5|1 2|2 6|3 4|4 3|5`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM vl`, `2|1 5|2 4|3 6|4 1|5`},
		{`SELECT x.k, row_number() OVER (ORDER BY x.w) FROM vl x`, `2|1 5|2 4|3 6|4 1|5`},
		{`WITH x AS (SELECT id k, a w FROM t LIMIT 5) SELECT k, row_number() OVER (ORDER BY w) FROM x`, `2|1 5|2 4|3 6|4 1|5`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t UNION ALL SELECT id, a FROM t LIMIT 5)`, `2|1 5|2 2|3 5|4 4|5`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5) UNION ALL SELECT 1, 2`, `2|1 5|2 4|3 6|4 1|5 1|2`},
		{`SELECT (SELECT group_concat(k||':'||r) FROM (SELECT k, row_number() OVER (ORDER BY w) r FROM (SELECT id k, a w FROM t LIMIT 5)))`, `2:1,5:2,4:3,6:4,1:5`},
		{`SELECT k, rank() OVER (ORDER BY r) FROM (SELECT k, r FROM g LIMIT 3)`, `2|1 5|1 4|3`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 0)`, ``},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT -1)`, `2|1 5|2 4|3 6|4 1|5 3|6 8|7 7|8 9|9`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5 OFFSET 1)`, `2|1 5|2 4|3 6|4 3|5`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5) WHERE k>0`, `2|1 5|2 4|3 1|4 3|5`},
		{`SELECT k, row_number() OVER (ORDER BY w), u.id FROM (SELECT id k, a w FROM t LIMIT 5), t u WHERE u.id=1`, `2|1|1 5|2|1 4|3|1 1|4|1 3|5|1`},
		{`SELECT count(*), row_number() OVER (ORDER BY max(w)) FROM (SELECT id k, a w FROM t LIMIT 5)`, `5|1`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t ORDER BY b LIMIT 5)`, `5|1 6|2 3|3 7|4 9|5`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT DISTINCT id k, a w FROM t LIMIT 5)`, `2|1 5|2 4|3 1|4 3|5`},
		{`WITH x AS MATERIALIZED (SELECT id k, a w FROM t LIMIT 5) SELECT k, row_number() OVER (ORDER BY w) FROM x`, `2|1 5|2 4|3 1|4 3|5`},
		{`SELECT k, row_number() OVER (), count(*) OVER () FROM (SELECT id k, a w FROM t LIMIT 5)`, `1|1|5 2|2|5 3|3|5 4|4|5 5|5|5`},
		{`SELECT group_concat(k) FROM vw`, `5,2,6,4`},
		{`SELECT group_concat(k) FROM vw WHERE w=1`, `2`},
		{`SELECT group_concat(k) FROM vw WHERE k>0`, `5,2,6,4`},
		{`SELECT group_concat(k) FROM vw WHERE r>0`, `5,2,6,4`},
		{`SELECT group_concat(k) FROM vw WHERE 1`, `2,4,3,1`},
		{`SELECT group_concat(k) FROM (SELECT k, w, sum(k) OVER (PARTITION BY w ORDER BY k DESC) r FROM (SELECT id k, a w FROM t LIMIT 4)) x JOIN t u ON x.w=1 AND u.id=1`, `2`},
		{`SELECT group_concat(k) FROM (SELECT k, w, sum(k) OVER (ORDER BY w, k DESC) r FROM (SELECT id k, a w FROM t LIMIT 4)) WHERE w=1`, `5,2`},
		{`SELECT group_concat(k) FROM (SELECT k, w, sum(k) OVER (PARTITION BY w ORDER BY k DESC) r, count(*) OVER (PARTITION BY k) FROM (SELECT id k, a w FROM t LIMIT 4)) WHERE w=1`, `2`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM h LIMIT 5)`, `2|1 5|2 4|3 6|4 1|5`},
		{`WITH x(q, w) AS (SELECT id, a FROM t LIMIT 5) SELECT q, row_number() OVER (ORDER BY w) FROM x`, `2|1 5|2 4|3 6|4 1|5`},
		{`SELECT k, w, sum(k) OVER (PARTITION BY c) FROM (SELECT id k, a w, c FROM h LIMIT 4)`, `9|6|9 8|4|8 7|5|7 3|3|3`},
		{`SELECT k, w, sum(k) OVER (PARTITION BY c) FROM (SELECT id k, a w, c FROM h LIMIT 5)`, `9|6|9 8|4|8 7|5|7 3|3|9 6|2|9`},
		{`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 1+2)`, `2|1 5|2 4|3`},
	}, []string{
		`WITH x(q, w, e, f) AS (SELECT * FROM t LIMIT 5) SELECT q, row_number() OVER (ORDER BY w) FROM x`,
		`SELECT group_concat(k) FROM (SELECT * FROM vw) WHERE w=1`,
		`SELECT group_concat(k) FROM vw WHERE abs(w)=1`,
		`SELECT group_concat(k) FROM vw WHERE k=2 AND k IS NOT NULL`,
		`SELECT k, row_number() OVER (ORDER BY w), count(*) OVER (ORDER BY 1) FROM (SELECT id k, a w FROM t UNION ALL SELECT id, a FROM t LIMIT 5)`,
	})
}

// TestWindowSubSelectLimitWindowInKey: C SQLite 3.53.2 refuses a window
// function in a window's keys, which may name its own window. These error or
// decline, and must not recurse through the named window.
func TestWindowSubSelectLimitWindowInKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.musq")
	buildDB(t, path, `CREATE TABLE t1(a, b, c, d)`, `INSERT INTO t1 VALUES (1,2,3,4)`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, q := range []string{
		`SELECT a, rank() OVER w1 FROM t1 WINDOW w1 AS (PARTITION BY b, percent_rank() OVER w1)`,
		`SELECT a, rank() OVER w1 FROM (SELECT * FROM t1 LIMIT 3) WINDOW w1 AS (PARTITION BY b, percent_rank() OVER w1 ORDER BY d)`,
		`SELECT a, rank() OVER (ORDER BY b, percent_rank() OVER (ORDER BY c)) FROM (SELECT * FROM t1 LIMIT 3)`,
	} {
		if _, _, err := p.Query(q); err == nil || !errors.Is(err, errVDBEUnsupported) && !strings.Contains(err.Error(), "misuse of window function percent_rank()") {
			t.Errorf("%s: %v", q, err)
		}
	}
}
