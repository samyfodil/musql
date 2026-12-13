package engine

import "testing"

// TestWindowBodyPlans holds a window over a subquery of an indexed table to
// C's answers where the rows the window's keys leave tied, or the ones a
// LIMIT counts, follow the plan C makes. Measured against C SQLite 3.53.3
// (#542).
//
// C flattens a plain body into the sub-select the window makes of its FROM
// clause and plans the table there, reading the columns the statement names:
// the body is taken into the statement (windowFlattenScan) and scanned
// through the index C walks (windowFollowScanPlan), a LIMIT the flattener
// moved counting those rows.
//
// A body C does not flatten, one with an OFFSET, a DISTINCT, an ORDER BY
// under a window with keys or a MATERIALIZED CTE, is coded by a plan of its
// own, which the body's own compile follows (windowUnflattenedBodyProved).
// An ORDER BY body under a window with no keys is flattened with its ORDER
// BY and LIMIT (select.c:4640), and answers where that plan walks the table
// as the body's own does (windowSubSelectPlanProved). Measured against C
// SQLite 3.53.3 (#593).
//
// An unflattened body with a column the statement does not name is planned
// with that column as written, as C plans it. Declined: such a body under a
// WHERE. A correlated subquery beside the window reads its columns of the
// FROM clause off the sub-select, which plans them as used. With an index on an expression, a body computing an
// expression is left a subquery, which answers where C walks that index as
// the body does on its own, or where the window is keyed on the expression
// and the index walk is the keys then the rowid, as the window's sort of the
// body's rowid scan leaves the rows; walked backwards it declines. A sort or
// WHERE term on the indexed expression follows the
// walk the planner matches it to.
// The right operand of a LEFT JOIN that C reads
// through an automatic index carrying another column is sorted by that column
// (windowFlatPlan).
func TestWindowBodyPlans(t *testing.T) {
	base := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		`CREATE INDEX ta ON t(a)`,
		`CREATE INDEX tcb ON t(c,b)`,
		`CREATE INDEX ub ON u(a)`,
	}
	t.Run("columns", func(t *testing.T) {
		intRealAnswers(t, base, []intRealCase{
			{`SELECT row_number() OVER (), v, s FROM (SELECT id k, a w, b v, c s, b*2 z, a q FROM t LIMIT 2)`, `1|9| 2|1|X`},
			{`SELECT row_number() OVER (), k FROM (SELECT id k, a w, b v, c s, b*2 z, a q FROM t LIMIT 2)`, `1|2 2|3`},
			{`SELECT row_number() OVER (), k, w FROM (SELECT id k, a w, b v, c s, b*2 z, a q FROM t LIMIT 2)`, `1|2|1 2|3|1`},
			{`SELECT row_number() OVER (), z FROM (SELECT id k, a w, b v, c s, b*2 z, a q FROM t LIMIT 2)`, `1|18 2|2`},
			{`SELECT lag(s) OVER (), v, s FROM (SELECT id k, a w, b v, c s FROM t LIMIT 5)`, `|9| |1|X X|2|X X|2|X X|6|X`},
			{`SELECT k, w, sum(k) OVER (PARTITION BY s) FROM (SELECT id k, a w, c s FROM t LIMIT 5)`, `13|3|13 10|2|29 2|1|29 14|2|29 3|1|29`},
			{`SELECT lag(z) OVER (), w FROM (SELECT z, w FROM (SELECT b z, c, a w FROM t))`, `|3 3|1 2|1 6|1 9|1 2|4 2|1 9|1 2|1 7|2 1|2 5|2 9|3 9|2`},
			{`SELECT lag(v) OVER (ORDER BY a), s FROM (SELECT b v, c s, a FROM t WHERE a>1)`, `|X 1|w 5|x 9|X 2|w 3| 9|y`},
			{`SELECT lag(s) OVER (ORDER BY s COLLATE NOCASE), s FROM (SELECT c s, a, b FROM t)`, `| |w w|w w|w w|w w|X X|X X|X X|X X|x x|x x|y y|y y|y`},
			{`SELECT lag(s) OVER (), v, s FROM (SELECT id k, a w, b v, c s FROM t LIMIT 5 OFFSET 2)`, `|6|X X|9|y y|2|w w|2|y y|9|w`},
			{`SELECT lag(s) OVER (), v, s FROM (SELECT b v, c s FROM t LIMIT 5 OFFSET 2)`, `|2|X X|2|X X|6|X X|2|w w|3|w`},
			{`SELECT row_number() OVER (ORDER BY s), v, s FROM (SELECT id k, a w, b v, c s FROM t LIMIT 9 OFFSET 2)`, `1|6|X 2|1|X 3|2|w 4|9|w 5|5|w 6|7|x 7|9|y 8|2|y 9|2|y`},
			{`SELECT row_number() OVER (ORDER BY v), v, s FROM (SELECT b v, c s FROM t LIMIT 9 OFFSET 2)`, `1|2|X 2|2|X 3|2|w 4|3|w 5|5|w 6|6|X 7|7|x 8|9|w 9|9|x`},
			{`SELECT lag(v) OVER (PARTITION BY w), v, w FROM (SELECT a w, b v FROM t LIMIT 12 OFFSET 1)`, `|2|1 2|6|1 6|9|1 9|2|1 2|9|1 9|2|1 2|7|1 |1|2 1|5|2 5|9|2 |9|3 |2|4`},
			{`SELECT lag(v) OVER (), v, s FROM (SELECT b v, c s FROM t WHERE c>'X' LIMIT 9 OFFSET 1)`, `|3|w 3|5|w 5|9|w 9|7|x 7|9|x 9|2|y 2|2|y 2|9|y`},
			{`SELECT lag(z) OVER (), z FROM (SELECT b*2 z, a w FROM t LIMIT 9 OFFSET 1)`, `|4 4|12 12|18 18|4 4|4 4|18 18|4 4|14 14|2`},
			{`WITH x AS MATERIALIZED (SELECT b v, c s FROM t) SELECT row_number() OVER (), v, s FROM x`, `1|9| 2|1|X 3|2|X 4|2|X 5|6|X 6|2|w 7|3|w 8|5|w 9|9|w 10|7|x 11|9|x 12|2|y 13|2|y 14|9|y`},
			{`SELECT row_number() OVER (), v, r FROM (SELECT b v, rowid r FROM t LIMIT 5)`, `1|9|13 2|1|10 3|2|2 4|2|14 5|6|3`},
			{`SELECT row_number() OVER (), s FROM (SELECT c s, rowid r FROM t ORDER BY a)`, `1|X 2|X 3|y 4|w 5|w 6|y 7|x 8|X 9|w 10|x 11|X 12|w 13| 14|y`},
			{`SELECT row_number() OVER (), v FROM (SELECT b v FROM t UNION ALL SELECT a FROM u)`, `1|9 2|1 3|2 4|2 5|6 6|2 7|3 8|5 9|9 10|7 11|9 12|2 13|2 14|9 15|1 16|1 17|2 18|3`},
			{`WITH x AS (SELECT a w FROM t) SELECT row_number() OVER (), w, (SELECT count(*) FROM x) FROM x`, `1|1|14 2|1|14 3|1|14 4|1|14 5|1|14 6|1|14 7|1|14 8|2|14 9|2|14 10|2|14 11|2|14 12|3|14 13|3|14 14|4|14`},
			{`SELECT row_number() OVER (), v, (SELECT max(a) FROM u) FROM (SELECT b v FROM t LIMIT 5)`, `1|9|3 2|1|3 3|2|3 4|2|3 5|6|3`},
			{`SELECT lag(v) OVER (ORDER BY s), s FROM (SELECT * FROM (SELECT b v, c s FROM t LIMIT 8) LIMIT 6)`, `| 9|X 1|X 2|X 2|X 6|w`},
			{`SELECT row_number() OVER (ORDER BY s), v, s FROM (SELECT * FROM (SELECT b v, c s FROM t ORDER BY a LIMIT 8) LIMIT 6)`, `1|2|X 2|6|X 3|1|X 4|2|w 5|9|w 6|7|x`},
			{`SELECT row_number() OVER (), v FROM (SELECT a v FROM t UNION ALL SELECT a FROM t)`, `1|1 2|1 3|1 4|1 5|1 6|1 7|1 8|2 9|2 10|2 11|2 12|3 13|3 14|4 15|1 16|1 17|1 18|1 19|1 20|1 21|1 22|2 23|2 24|2 25|2 26|3 27|3 28|4`},
			{`WITH x AS MATERIALIZED (SELECT id k, a w, b v, c s FROM t) SELECT lag(s) OVER (), v FROM x`, `|3 w|2 X|6 X|9 y|2 w|2 y|9 w|2 y|7 x|1 X|5 w|9 x|9 |2`},
			{`WITH x AS MATERIALIZED (SELECT b v, c s FROM t) SELECT row_number() OVER (ORDER BY v), v, s FROM x`, `1|1|X 2|2|X 3|2|X 4|2|w 5|2|y 6|2|y 7|3|w 8|5|w 9|6|X 10|7|x 11|9| 12|9|w 13|9|x 14|9|y`},
			{`WITH x AS MATERIALIZED (SELECT b v, c s FROM t LIMIT 6) SELECT row_number() OVER (ORDER BY v), v, s FROM x`, `1|1|X 2|2|X 3|2|X 4|2|w 5|6|X 6|9|`},
			{`WITH x AS MATERIALIZED (SELECT b v, c s FROM t) SELECT row_number() OVER (), v, s FROM x WHERE s>'X'`, `1|2|w 2|3|w 3|5|w 4|9|w 5|7|x 6|9|x 7|2|y 8|2|y 9|9|y`},
			{`SELECT lag(s) OVER (), s, v FROM (SELECT a+0 y, b v, c s FROM t LIMIT 9 OFFSET 1)`, `|X|2 X|X|6 X|y|9 y|w|2 w|y|2 y|w|9 w|y|2 y|x|7 x|X|1`},
			{`SELECT row_number() OVER (), v, (SELECT max(a) FROM u WHERE u.a=v) FROM (SELECT b v FROM t LIMIT 5)`, `1|9| 2|1|1 3|2|2 4|2|2 5|6|`},
			{`SELECT lag(v) OVER (), (SELECT max(d) FROM u WHERE u.a=v) FROM (SELECT b v, c s FROM t WHERE c>'X')`, `|q 2|p 3| 5| 9| 7| 9|q 2|q 2|`},
		}, nil)
	})
	t.Run("distinct and ordered", func(t *testing.T) {
		setup := append(append([]string{}, base...),
			`CREATE VIEW vd AS SELECT DISTINCT b v, c s FROM t`,
			`CREATE VIEW vs AS SELECT b v, c s FROM t ORDER BY a`,
			`CREATE VIEW vo AS SELECT b v, c s FROM t LIMIT 6 OFFSET 2`,
		)
		intRealAnswers(t, setup, []intRealCase{
			{`SELECT row_number() OVER (), w FROM (SELECT DISTINCT a w FROM t)`, `1|1 2|2 3|3 4|4`},
			{`SELECT row_number() OVER (), v, s FROM (SELECT DISTINCT b v, c s FROM t)`, `1|9| 2|1|X 3|2|X 4|6|X 5|2|w 6|3|w 7|5|w 8|9|w 9|7|x 10|9|x 11|2|y 12|9|y`},
			{`SELECT row_number() OVER (), v, s FROM (SELECT b v, c s FROM t ORDER BY a)`, `1|2|X 2|6|X 3|9|y 4|2|w 5|9|w 6|2|y 7|7|x 8|1|X 9|5|w 10|9|x 11|2|X 12|3|w 13|9| 14|2|y`},
			{`SELECT row_number() OVER (), v, s FROM (SELECT b v, c s FROM t ORDER BY a LIMIT 3)`, `1|2|X 2|6|X 3|9|y`},
			{`SELECT row_number() OVER (), v, s FROM (SELECT b v, c s FROM t ORDER BY a LIMIT 1+2)`, `1|2|X 2|6|X 3|9|y`},
			{`SELECT row_number() OVER (), s FROM (SELECT b v, c s FROM t ORDER BY a DESC)`, `1|y 2| 3|w 4|X 5|x 6|w 7|X 8|x 9|y 10|w 11|w 12|y 13|X 14|X`},
			{`SELECT lag(s) OVER (), v FROM (SELECT b v, c s FROM t ORDER BY c DESC, b)`, `|2 y|2 y|9 y|7 x|9 x|2 w|3 w|5 w|9 w|1 X|2 X|2 X|6 X|9`},
			{`SELECT row_number() OVER (ORDER BY s), v, s FROM (SELECT b v, c s FROM t ORDER BY a)`, `1|9| 2|2|X 3|6|X 4|1|X 5|2|X 6|2|w 7|9|w 8|5|w 9|3|w 10|7|x 11|9|x 12|9|y 13|2|y 14|2|y`},
			{`SELECT lag(v) OVER (PARTITION BY s), v, s FROM (SELECT DISTINCT a v, c s FROM t LIMIT 6 OFFSET 2)`, `|2|X |1|w 1|2|w |1|x |1|y 1|4|y`},
			{`SELECT row_number() OVER (ORDER BY v DESC), v, s FROM (SELECT DISTINCT b v, c s FROM t WHERE a=1)`, `1|9|y 2|9|w 3|7|x 4|6|X 5|2|X 6|2|w 7|2|y`},
			{`SELECT row_number() OVER (), v, s FROM (SELECT b v, c s FROM t ORDER BY a LIMIT 5 OFFSET 3)`, `1|2|w 2|9|w 3|2|y 4|7|x 5|1|X`},
			{`SELECT row_number() OVER (), v, s FROM vd`, `1|9| 2|1|X 3|2|X 4|6|X 5|2|w 6|3|w 7|5|w 8|9|w 9|7|x 10|9|x 11|2|y 12|9|y`},
			{`SELECT row_number() OVER (), v, s FROM vs`, `1|2|X 2|6|X 3|9|y 4|2|w 5|9|w 6|2|y 7|7|x 8|1|X 9|5|w 10|9|x 11|2|X 12|3|w 13|9| 14|2|y`},
			{`SELECT row_number() OVER (ORDER BY s), v, s FROM vo`, `1|2|X 2|2|X 3|6|X 4|2|w 5|3|w 6|5|w`},
			{`WITH x AS (SELECT b v, c s FROM t ORDER BY a LIMIT 4) SELECT lag(s) OVER (), v FROM x`, `|2 X|6 X|9 y|2`},
			{`SELECT row_number() OVER (), v, s FROM (SELECT * FROM (SELECT DISTINCT b v, c s FROM t))`, `1|9| 2|1|X 3|2|X 4|6|X 5|2|w 6|3|w 7|5|w 8|9|w 9|7|x 10|9|x 11|2|y 12|9|y`},
			{`SELECT row_number() OVER (), v FROM (SELECT DISTINCT a v FROM t ORDER BY a DESC)`, `1|4 2|3 3|2 4|1`},
		}, []string{
			`SELECT row_number() OVER (), v FROM (SELECT DISTINCT c COLLATE NOCASE v FROM t ORDER BY 1)`,
		})
	})
	t.Run("no index", func(t *testing.T) {
		intRealAnswers(t, base[:4], []intRealCase{
			{`SELECT row_number() OVER (), u.id, x.a FROM u LEFT JOIN (SELECT a, b v FROM t) x ON x.a=u.a`, `1|1|1 2|1|1 3|1|1 4|1|1 5|1|1 6|1|1 7|1|1 8|2|2 9|2|2 10|2|2 11|2|2 12|3|3 13|3|3 14|4|1 15|4|1 16|4|1 17|4|1 18|4|1 19|4|1 20|4|1`},
			{`SELECT row_number() OVER (), u.id, x.v FROM u LEFT JOIN (SELECT a, b v FROM t) x ON x.a=u.a`, `1|1|2 2|1|2 3|1|2 4|1|6 5|1|7 6|1|9 7|1|9 8|2|1 9|2|2 10|2|5 11|2|9 12|3|3 13|3|9 14|4|2 15|4|2 16|4|2 17|4|6 18|4|7 19|4|9 20|4|9`},
		}, nil)
	})
	t.Run("descending expression index", func(t *testing.T) {
		setup := append(append([]string{}, base[:4]...), `CREATE INDEX ted ON t(b*2 DESC)`)
		intRealAnswers(t, setup, []intRealCase{
			{`SELECT row_number() OVER (ORDER BY a), a, c FROM t WHERE a>1`, `1|2|X 2|2|w 3|2|x 4|2|X 5|3|w 6|3| 7|4|y`},
			{`SELECT row_number() OVER (), s FROM (SELECT b v, c s FROM t ORDER BY a+0)`, `1|X 2|X 3|y 4|w 5|w 6|y 7|x 8|X 9|w 10|x 11|X 12|w 13| 14|y`},
			{`SELECT row_number() OVER (ORDER BY b*2), b, c FROM t`, `1|1|X 2|2|X 3|2|y 4|2|y 5|2|w 6|2|X 7|3|w 8|5|w 9|6|X 10|7|x 11|9| 12|9|x 13|9|w 14|9|y`},
			{`SELECT lag(c) OVER (), b FROM t WHERE b*2>3`, `|9 y|9 w|9 x|9 |7 x|6 X|5 w|3 w|2 X|2 w|2 y|2 y|2`},
			{`SELECT row_number() OVER (ORDER BY v DESC), v, s FROM (SELECT b*2 v, c s FROM t ORDER BY v)`, `1|18| 2|18|x 3|18|w 4|18|y 5|14|x 6|12|X 7|10|w 8|6|w 9|4|X 10|4|y 11|4|y 12|4|w 13|4|X 14|2|X`},
			{`SELECT lag(s) OVER (), z FROM (SELECT b*2 z, c s FROM t WHERE b*2>3 LIMIT 9 OFFSET 1)`, `|18 w|18 x|18 |14 x|12 X|10 w|6 w|4 X|4`},
			{`SELECT row_number() OVER (), v, s FROM (SELECT b*2 v, c s FROM t ORDER BY v)`, `1|2|X 2|4|X 3|4|y 4|4|y 5|4|w 6|4|X 7|6|w 8|10|w 9|12|X 10|14|x 11|18| 12|18|x 13|18|w 14|18|y`},
			{`SELECT row_number() OVER (ORDER BY z), z, s FROM (SELECT b*2 z, c s FROM t)`, `1|2|X 2|4|X 3|4|y 4|4|y 5|4|w 6|4|X 7|6|w 8|10|w 9|12|X 10|14|x 11|18| 12|18|x 13|18|w 14|18|y`},
		}, nil)
	})
	t.Run("expression index", func(t *testing.T) {
		setup := append(append([]string{}, base...),
			`CREATE VIEW vv AS SELECT b v, c s, a FROM t`,
			`CREATE VIEW vlo AS SELECT b v, c s, a FROM t LIMIT 6 OFFSET 1`,
			`CREATE TABLE w(k TEXT PRIMARY KEY, a INT, b INT) WITHOUT ROWID`,
			`INSERT INTO w SELECT c||id, a, b FROM t WHERE c IS NOT NULL`,
			`CREATE TABLE e(x INT, y TEXT COLLATE NOCASE)`,
			`INSERT INTO e SELECT b, c FROM t`,
			`CREATE INDEX ey ON e(y)`,
			`CREATE INDEX tpart ON t(b) WHERE a>1`,
			`CREATE INDEX texpr ON t(a+b)`,
		)
		intRealAnswers(t, setup, []intRealCase{
			{`SELECT lag(z) OVER (), z FROM (SELECT a+b z FROM t)`, `|3 3|3 3|3 3|3 3|4 4|6 6|6 6|7 7|7 7|8 8|10 10|10 10|11 11|12`},
			{`WITH x AS MATERIALIZED (SELECT b v, c s FROM t LIMIT 6 OFFSET 1) SELECT lag(v) OVER (ORDER BY s), s FROM x`, `|X 1|X 2|X 2|X 6|w 2|w`},
			{`WITH x AS MATERIALIZED (SELECT b v, a FROM t WHERE a>1) SELECT lag(v) OVER (), a FROM x`, `|2 1|2 5|2 9|2 2|3 3|3 9|4`},
			{`SELECT lag(v) OVER (), s FROM (SELECT * FROM (SELECT b v, c s FROM t LIMIT 9 OFFSET 1))`, `|X 1|X 2|X 2|X 6|w 2|w 3|w 5|w 9|x`},
			{`SELECT u.id, lag(x.v) OVER (ORDER BY u.d), x.s FROM u JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`, `1||X 1|2|X 1|6|y 1|9|w 1|2|w 1|9|y 1|2|x 3|7|w 3|3| 2|9|X 2|1|w 2|5|x 2|9|X 4|2|X 4|2|X 4|6|y 4|9|w 4|2|w 4|9|y 4|2|x`},
			{`SELECT row_number() OVER (), z FROM (SELECT a+b z FROM t LIMIT 4)`, `1|3 2|3 3|3 4|3`},
			{`SELECT row_number() OVER (), z FROM (SELECT a+b z FROM t ORDER BY z DESC LIMIT 4)`, `1|12 2|11 3|10 4|10`},
			{`SELECT row_number() OVER (ORDER BY z), z, s FROM (SELECT a+b z, c s FROM t)`, `1|3|X 2|3|w 3|3|y 4|3|X 5|4|X 6|6|w 7|6|y 8|7|X 9|7|w 10|8|x 11|10|y 12|10|w 13|11|x 14|12|`},
		}, []string{
			`SELECT lag(v) OVER (), s FROM (SELECT b v, c s FROM t LIMIT 9 OFFSET 1) WHERE s>'X'`,
		})
	})
}
