package engine

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestIntRealMoreShapes holds a REAL VIRTUAL generated column's integral
// value (MEM_IntReal), which only a record stores as an integer, to C's
// answers in five more shapes. Measured against C SQLite 3.53:
//
//   - a CTE whose body reads a CTE with an ORDER BY, under a keyless window:
//     C flattens both into the window's sub-select, which evaluates the
//     operands ahead of that sorter;
//   - an aggregate query over a subquery C does not flatten, read by a window
//     query nested in it: the read of its REAL column makes the value a REAL;
//   - a window nested in an aggregate query over a view and keyed by a column
//     of it: C flattens the view, and so does this engine where the key
//     becomes a column. Where it does not, a column of the view that is a
//     subquery is evaluated again past C's sorter and keeps the value;
//   - a compound with an operator other than UNION ALL whose ORDER BY names
//     a collating sequence: C codes it as a subquery of a SELECT that takes
//     the ORDER BY, which reads a REAL column of it as a REAL, an integer
//     from a literal arm included;
//   - an arm joining a view to a table whose column it names unqualified,
//     which C flattens.
//
// The declines pin what is not followed: a chain of three such CTEs or one
// over a view, a view whose column a nested window key reads as an expression,
// a sorted join holding a subquery this engine did not flatten, and a column
// of such a compound that is not REAL where an enclosing query reads it.
//
// Each query runs on the file and in a session over it, with the JIT and
// without.
func TestIntRealMoreShapes(t *testing.T) {
	setup := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`CREATE TABLE gc(k INTEGER PRIMARY KEY, t TEXT COLLATE NOCASE, b REAL GENERATED ALWAYS AS (k) VIRTUAL)`,
		`INSERT INTO gc(k,t) VALUES (1,'a'),(2,'B')`,
		`CREATE VIEW v2 AS SELECT k, y, x z FROM v`,
		`CREATE TABLE gn(k INTEGER PRIMARY KEY, t TEXT COLLATE NOCASE, u TEXT COLLATE RTRIM, b REAL GENERATED ALWAYS AS (k) VIRTUAL)`,
		`INSERT INTO gn(k,t,u) VALUES (1,'a','x '),(2,'B','x'),(3,'b','y')`,
		`CREATE TABLE t(a)`,
		`INSERT INTO t VALUES (1),(2),(3),(4),(5)`,
		`CREATE TABLE u(b)`,
		`INSERT INTO u VALUES (10),(20)`,
		`CREATE TABLE r(k INTEGER PRIMARY KEY, t TEXT COLLATE NOCASE, b REAL, i INT)`,
		`INSERT INTO r VALUES (1,'a',1,10),(2,'B',2.5,20)`,
	}
	intRealAnswers(t, setup, []intRealCase{
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT * FROM c) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM d`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT DISTINCT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `1.0|6`},
		{`SELECT (SELECT quote(max(v.y/2) OVER (ORDER BY v.x)) FROM g LIMIT 1) FROM v GROUP BY k`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT k,t,b FROM gc UNION SELECT k,t,b FROM gc ORDER BY t COLLATE NOCASE`, `1|a|1.0 2|B|2.0`},
		{`SELECT v.k,x,y,p,t,b FROM v JOIN gc USING (k) UNION SELECT v.k,x,y,p,t,b FROM v JOIN gc USING (k)`, `1|1.0|1.0|1|a|1.0 2|2.0|2.0|1|B|2.0`},
		{`SELECT * FROM (SELECT k,t,b FROM gc UNION SELECT k,t,b FROM gc) ORDER BY t COLLATE NOCASE`, `1|a|1.0 2|B|2.0`},
		{`SELECT b FROM gc UNION SELECT 5 ORDER BY b COLLATE NOCASE`, `1.0 2.0 5.0`},
		{`SELECT * FROM (SELECT b FROM gc UNION SELECT 5) ORDER BY b COLLATE NOCASE`, `1.0 2.0 5.0`},
		{`SELECT b FROM gc UNION SELECT 5 ORDER BY b`, `1 2 5`},
		{`SELECT 5 UNION SELECT b FROM gc ORDER BY 1 COLLATE NOCASE`, `1.0 2.0 5.0`},
		{`SELECT b FROM gc UNION SELECT 'x' ORDER BY b COLLATE NOCASE`, `1 2 x`},
		{`SELECT b+0 FROM gc UNION SELECT b FROM gc ORDER BY 1 COLLATE NOCASE`, `1.0 2.0`},
		{`SELECT b, k FROM gc EXCEPT SELECT 5, 6 ORDER BY b COLLATE NOCASE LIMIT 1`, `1.0|1`},
		{`SELECT b FROM r UNION SELECT 5 ORDER BY b COLLATE NOCASE`, `1.0 2.5 5.0`},
		{`SELECT b FROM r UNION SELECT 5 ORDER BY b`, `1.0 2.5 5`},
		{`SELECT 5 UNION SELECT b FROM r ORDER BY 1 COLLATE NOCASE`, `1.0 2.5 5.0`},
		{`SELECT i x FROM r UNION SELECT b FROM r ORDER BY 1 COLLATE NOCASE`, `1.0 2.5 10 20`},
		{`SELECT b FROM r UNION SELECT i FROM r ORDER BY 1 COLLATE NOCASE`, `1.0 2.5 10.0 20.0`},
		{`SELECT b FROM r UNION SELECT i FROM r UNION ALL SELECT 7 ORDER BY 1 COLLATE NOCASE LIMIT 4 OFFSET 1`, `2.5 7.0 10.0 20.0`},
		{`SELECT quote(b) FROM (SELECT b FROM r UNION SELECT i FROM r ORDER BY 1 COLLATE NOCASE)`, `1.0 2.5 10.0 20.0`},
		{`SELECT (SELECT b FROM r UNION SELECT 7 ORDER BY 1 COLLATE NOCASE DESC)`, `7.0`},
		{`SELECT b COLLATE nocase, i FROM r UNION SELECT 5,6 ORDER BY 1 COLLATE NOCASE`, `1.0|10 2.5|20 5.0|6`},
		{`SELECT v.k,x,p,b FROM v JOIN gc ON v.k=gc.k ORDER BY 1,2,3,4`, `1|1.0|1|1.0 2|2.0|1|2.0`},
		{`SELECT x b, v.k FROM v JOIN gc ON v.k=gc.k ORDER BY b`, `1|1 2|2`},
		{`SELECT x, v.k FROM v JOIN gc ON v.k=gc.k ORDER BY b`, `1|1 2|2`},
		{`SELECT x, v.k, b FROM v JOIN gc ON v.k=gc.k WHERE b>1 ORDER BY b`, `2|2|2`},
		{`SELECT x, v.k, b FROM v JOIN gc ON v.k=gc.k GROUP BY b`, `1.0|1|1.0 2.0|2|2.0`},
		{`SELECT x, v.k, sum(b) OVER (ORDER BY b) FROM v JOIN gc ON v.k=gc.k ORDER BY 2`, `1.0|1|1 2.0|2|3`},
		{`SELECT quote(b), quote(x) FROM gc JOIN v ON v.k=gc.k`, `1.0|1.0 2.0|2.0`},
		{`SELECT max(b), x FROM gc JOIN v ON v.k=gc.k GROUP BY p`, `2.0|2.0`},
		{`SELECT DISTINCT b, x FROM gc JOIN v ON v.k=gc.k`, `1.0|1.0 2.0|2.0`},
		{`SELECT x, v.k, (SELECT x) FROM v JOIN gc ON v.k=gc.k ORDER BY 2`, `1.0|1|1.0 2.0|2|2.0`},
		{`SELECT x, v.k, (SELECT x) FROM v JOIN gc ON v.k=gc.k ORDER BY 1`, `1|1|1 2|2|2`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM c)`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g), d AS (SELECT * FROM c) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM d`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT * FROM c) SELECT quote(y/2), quote(z) FROM d`, `0|1.0 1|2.0 1|3.0 0|NULL 1.25|2.5 2|4.0`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT k,y,z FROM c) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM d`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH d AS (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM d`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10))`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT * FROM c) SELECT quote(lag(y/2) OVER (ORDER BY k)), quote(lag(z) OVER ()) FROM d`, `NULL|NULL 0|1 1|2 1|3 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT * FROM c WHERE k>1) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM d`, `NULL|NULL 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10 LIMIT 3), d AS (SELECT * FROM c) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM d`, `NULL|NULL 0.5|1 1.0|2`},
		{`WITH d AS (SELECT * FROM c), c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM d`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH d AS (SELECT * FROM v ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(x) OVER ()) FROM d`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT * FROM c) SELECT quote(lag(y/2) OVER (ORDER BY z)), quote(lag(z) OVER (ORDER BY z)) FROM d`, `NULL|NULL 0|NULL 0|1.0 1|2.0 1.25|2.5 1|3.0`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT * FROM c) SELECT quote(max(y/2) OVER (PARTITION BY k)), quote(sum(z) OVER ()) FROM d`, `0|12.5 1|12.5 1|12.5 0|12.5 1.25|12.5 2|12.5`},
		{`WITH c AS MATERIALIZED (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT * FROM c) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM d`, `NULL|NULL 0|1.0 1|2.0 1|3.0 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS MATERIALIZED (SELECT * FROM c) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM d`, `NULL|NULL 0|1.0 1|2.0 1|3.0 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT * FROM c) SELECT quote(lag(y/2) OVER ()), (SELECT count(*) FROM c) FROM d`, `NULL|6 0.5|6 1.0|6 1.5|6 0|6 1.25|6`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT * FROM c) SELECT quote(lag(y/2) OVER ()), (SELECT count(*) FROM d) FROM d`, `NULL|6 0.5|6 1.0|6 1.5|6 0|6 1.25|6`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1) FROM (SELECT DISTINCT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `1.0 2.0 3.0 NULL 2.5 4.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT DISTINCT k, b s FROM g) w`, `1.0|6`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT DISTINCT k, coalesce(b,0) s FROM g) w`, `1|6`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1) FROM (SELECT DISTINCT k, coalesce(b,0) s FROM g) w`, `1 2 3 0 2.5 4`},
		{`SELECT (SELECT quote(max(w.s/2) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT DISTINCT k, coalesce(b,0) s FROM g) w`, `0.5|6`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT k, b s FROM g LIMIT 5) w`, `1.0|5`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT k, b s FROM g ORDER BY p) w`, `1.0|6`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT k, b s FROM g ORDER BY p LIMIT 4) w`, `1.0|4`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT k, b s FROM g) w`, `1|6`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT DISTINCT k, b s FROM g) w GROUP BY k`, `1.0|1 2.0|1 3.0|1 NULL|1 2.5|1 4.0|1`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT DISTINCT k, b s FROM g) w GROUP BY s`, `NULL|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT DISTINCT k, b s FROM g) w JOIN gc ON gc.k=w.k`, `1.0|2`},
		{`SELECT (SELECT quote(max(w.s) OVER (ORDER BY w.k)) FROM g LIMIT 1), max(w.s) FROM (SELECT DISTINCT k, b s FROM g) w`, `4.0|4.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), quote(max(s) OVER ()) FROM (SELECT DISTINCT k, b s FROM g) w`, `1.0|4.0 2.0|4.0 3.0|4.0 NULL|4.0 2.5|4.0 4.0|4.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT k, b s FROM g UNION SELECT k, b FROM g) w`, `1.0|6`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT k, max(b) s FROM g GROUP BY k) w`, `1|6`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT k, lag(b) OVER () s FROM g) w`, `NULL|6`},
		{`SELECT (SELECT quote(max(w.x) OVER ()) FROM g LIMIT 1), count(*) FROM v w`, `1|6`},
		{`SELECT (SELECT quote(max(w.x) OVER ()) FROM g LIMIT 1), quote(sum(x)) FROM (SELECT DISTINCT x FROM v) w`, `1.0|12.5`},
		{`SELECT (SELECT quote(max(v.y/2) OVER ()) FROM g LIMIT 1) FROM v GROUP BY k`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT (SELECT quote(max(v.y/2) OVER (ORDER BY v.k)) FROM g LIMIT 1) FROM v GROUP BY k`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT (SELECT quote(max(v.y/2) OVER (ORDER BY g.k)) FROM g LIMIT 1) FROM v GROUP BY k`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT (SELECT quote(max(v.y/2) OVER (PARTITION BY v.x)) FROM g LIMIT 1) FROM v GROUP BY k`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT (SELECT quote(max(g.b/2) OVER (ORDER BY g.b)) FROM gc LIMIT 1) FROM g GROUP BY k`, `0.5 1.0 1.5 NULL 1.25 2.0`},
		{`SELECT (SELECT quote(max(v.x) OVER (ORDER BY v.x)) FROM g LIMIT 1) FROM v GROUP BY k`, `1 2 3 NULL 2.5 4`},
		{`SELECT (SELECT quote(max(v.y) OVER (ORDER BY v.x)) FROM g LIMIT 1) FROM v GROUP BY k`, `1 2 3 0 2.5 4`},
		{`SELECT (SELECT quote(max(v.y/2) OVER (ORDER BY v.x)) FROM g LIMIT 1) FROM v GROUP BY p`, `0.5 1.5 2.0`},
		{`SELECT (SELECT quote(max(v.y/2) OVER (ORDER BY v.x)) FROM g LIMIT 1) FROM v`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT (SELECT quote(max(v.y/2) OVER (ORDER BY v.x)) FROM g LIMIT 1), count(*) FROM v`, `0.5|6`},
		{`SELECT (SELECT quote(max(v.y/2) OVER (ORDER BY v.x, g.k)) FROM g LIMIT 1) FROM v GROUP BY k`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT (SELECT quote(max(v.y/2) OVER (ORDER BY v.x) || min(v.y/2) OVER ()) FROM g LIMIT 1) FROM v GROUP BY k`, `'0.50.5' '1.01.0' '1.51.5' '00' '1.251.25' '2.02.0'`},
		{`SELECT (SELECT quote(max(v.y/2) OVER (ORDER BY v.x ROWS 1 PRECEDING)) FROM g LIMIT 1) FROM v GROUP BY k`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT (SELECT quote(max(g.a + v.y/2) OVER (ORDER BY v.x)) FROM g LIMIT 1) FROM v GROUP BY k`, `4.5 5.0 5.5 4 5.25 6.0`},
		{`SELECT quote(v.y/2), (SELECT max(1) OVER (ORDER BY v.y) FROM g LIMIT 1) FROM v ORDER BY k`, `0.5|1 1.0|1 1.5|1 0|1 1.25|1 2.0|1`},
		{`SELECT quote(v.y/2), (SELECT max(1) OVER (ORDER BY v.y) FROM g LIMIT 1) FROM v ORDER BY p`, `0.5|1 1.0|1 1.5|1 0|1 1.25|1 2.0|1`},
		{`SELECT quote(v.y/2), (SELECT max(1) OVER (ORDER BY v.y) FROM g LIMIT 1), count(*) FROM v`, `0.5|1|6`},
		{`SELECT DISTINCT quote(v.y/2), (SELECT max(1) OVER (ORDER BY v.y) FROM g LIMIT 1) FROM v`, `0.5|1 1.0|1 1.5|1 0|1 1.25|1 2.0|1`},
		{`SELECT * FROM gn UNION SELECT * FROM gn ORDER BY u COLLATE NOCASE, 1`, `2|B|x|2.0 1|a|x |1.0 3|b|y|3.0`},
		{`SELECT u, * FROM gn UNION SELECT t, * FROM gn ORDER BY 1 COLLATE NOCASE, 2`, `a|1|a|x |1.0 B|2|B|x|2.0 b|3|b|y|3.0 x|2|B|x|2.0 x |1|a|x |1.0 y|3|b|y|3.0`},
		{`SELECT * FROM gn UNION SELECT k+10, t, u, b FROM gn ORDER BY 2 COLLATE RTRIM, 1`, `2|B|x|2.0 12|B|x|2.0 1|a|x |1.0 11|a|x |1.0 3|b|y|3.0 13|b|y|3.0`},
		{`SELECT quote(b) FROM (SELECT k, b FROM gn INTERSECT SELECT k, b FROM gn ORDER BY 2 COLLATE RTRIM, 1 LIMIT 2)`, `1.0 2.0`},
		{`SELECT (SELECT b FROM gn WHERE gn.k=g.k UNION SELECT 9 ORDER BY 1 COLLATE NOCASE) FROM g`, `1.0 2.0 3.0 9.0 9.0 9.0`},
		{`SELECT k, coalesce(b,0) c FROM gn UNION SELECT k, 7 FROM gn ORDER BY c COLLATE RTRIM, 1`, `1|1 2|2 3|3 1|7 2|7 3|7`},
		{`SELECT k, coalesce(b,0) FROM gn UNION SELECT k, 7 FROM gn ORDER BY 2 COLLATE RTRIM, 1`, `1|1 2|2 3|3 1|7 2|7 3|7`},
		{`SELECT k, b FROM gn EXCEPT SELECT k, 7 FROM gn ORDER BY 2 COLLATE RTRIM, 1 LIMIT 2`, `1|1.0 2|2.0`},
		{`SELECT t, k FROM gn UNION SELECT 'A', 7 FROM gn`, `a|1 A|7 B|2 b|3`},
		{`SELECT t, i FROM r UNION SELECT 'A', 7 FROM r`, `A|7 a|10 B|20`},
		{`SELECT t, i FROM r UNION SELECT 'A', 7 FROM r ORDER BY 1 COLLATE NOCASE`, `A|7 a|10 B|20`},
		{`SELECT k, coalesce(b,0) c FROM gn UNION SELECT k, 7.5 FROM gn ORDER BY c COLLATE RTRIM, 1`, `1|1 2|2 3|3 1|7.5 2|7.5 3|7.5`},
		{`SELECT k, coalesce(b,0) c FROM gn UNION SELECT k+10, coalesce(b,0) FROM gn ORDER BY c COLLATE RTRIM, 1`, `1|1 11|1 2|2 12|2 3|3 13|3`},
		{`SELECT k, coalesce(b,0) c FROM gn UNION SELECT k+10, coalesce(b,0) FROM gn ORDER BY c, 1`, `1|1 11|1 2|2 12|2 3|3 13|3`},
		{`SELECT * FROM gn UNION SELECT * FROM gn ORDER BY t COLLATE BINARY`, `2|B|x|2.0 1|a|x |1.0 3|b|y|3.0`},
		{`SELECT quote(w.s), (SELECT max(1) OVER (ORDER BY w.s) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w GROUP BY k`, `1.0|1 2.0|1 3.0|1 NULL|1 2.5|1 4.0|1`},
		{`SELECT quote(w.s), (SELECT max(1) OVER (ORDER BY w.s) FROM g LIMIT 1) FROM (SELECT k, p, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w GROUP BY p`, `1.0|1 3.0|1 4.0|1`},
		{`SELECT quote(w.s), (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w GROUP BY k`, `1.0|1/1 2.0|2/2 3.0|3/3 NULL|NULL/NULL 2.5|2.5/2.5 4.0|4/4`},
		{`SELECT quote(w.s), (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, p, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w GROUP BY p`, `1.0|1/1 3.0|3/3 4.0|4/4`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w GROUP BY k`, `1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4`},
		{`SELECT * FROM gc a JOIN gc b USING (k) UNION SELECT *, 1, 1 FROM gc`, `1|a|1.0|1|1 1|a|1.0|a|1.0 2|B|2.0|1|1 2|B|2.0|B|2.0`},
		{`WITH c AS (SELECT * FROM v), d AS (SELECT * FROM c ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(x) OVER ()) FROM d`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT * FROM v), d AS (SELECT * FROM c ORDER BY k+10) SELECT quote(y/2), quote(x) FROM d`, `0|1.0 1|2.0 1|3.0 0|NULL 1.25|2.5 2|4.0`},
		{`SELECT * FROM v JOIN gc USING (k) ORDER BY 1`, `1|1.0|1.0|1|a|1.0 2|2.0|2.0|1|B|2.0`},
	}, []string{
		`SELECT x, v.k, (SELECT b) FROM v JOIN gc ON v.k=gc.k ORDER BY 2`,
		`SELECT y, v.k, (SELECT b) FROM v JOIN gc ON v.k=gc.k ORDER BY v.k`,
		`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT * FROM c), e AS (SELECT * FROM d) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM e`,
		`WITH c AS (SELECT * FROM v ORDER BY k+10), d AS (SELECT * FROM c) SELECT quote(lag(y/2) OVER ()), quote(lag(x) OVER ()) FROM d`,
		`SELECT (SELECT quote(max(v.y/2) OVER (ORDER BY v.y)) FROM g LIMIT 1) FROM v GROUP BY k`,
		`SELECT quote(v.y/2), (SELECT max(1) OVER (ORDER BY v.y) FROM g LIMIT 1) FROM v GROUP BY k`,
		`SELECT quote(v.y/2), (SELECT max(1) OVER (ORDER BY v.y) FROM g LIMIT 1) FROM v GROUP BY p`,
		`SELECT * FROM v JOIN gc USING (k) UNION SELECT * FROM v JOIN gc USING (k)`,
		`SELECT quote(c) FROM (SELECT k, coalesce(b,0) c FROM gn UNION SELECT k, 7 FROM gn ORDER BY c COLLATE RTRIM, 1)`,
		`SELECT quote(c) FROM (SELECT k, coalesce(b,0) c FROM gn UNION SELECT k+10, coalesce(b,0) FROM gn ORDER BY c COLLATE RTRIM, 1)`,
		`WITH z AS (SELECT k, coalesce(b,0) c FROM gn UNION SELECT k+10, coalesce(b,0) FROM gn ORDER BY c COLLATE RTRIM, 1) SELECT quote(c) FROM z`,
		`SELECT quote(c), count(*) FROM (SELECT k, coalesce(b,0) c FROM gn UNION SELECT k+10, coalesce(b,0) FROM gn ORDER BY c COLLATE RTRIM, 1)`,
	})
	// With an index in the database the first declines, on the order of a
	// keyless window's rows. The bare column's row is the DISTINCT body's
	// first, in the order C's plan of the body makes them.
	indexed := append(setup[:len(setup):len(setup)], `CREATE INDEX gp ON g(p)`, `CREATE INDEX gct ON gc(t)`)
	intRealAnswers(t, indexed, []intRealCase{
		{`SELECT (SELECT quote(max(w.s) OVER ()) FROM g LIMIT 1), count(*) FROM (SELECT DISTINCT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `1.0|6`},
		{`SELECT (SELECT quote(max(v.y/2) OVER (ORDER BY v.x)) FROM g LIMIT 1) FROM v GROUP BY k`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT k,t,b FROM gc UNION SELECT k,t,b FROM gc ORDER BY t COLLATE NOCASE`, `1|a|1.0 2|B|2.0`},
		{`SELECT v.k,x,y,p,t,b FROM v JOIN gc USING (k) UNION SELECT v.k,x,y,p,t,b FROM v JOIN gc USING (k)`, `1|1.0|1.0|1|a|1.0 2|2.0|2.0|1|B|2.0`},
	}, []string{
		`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10), d AS (SELECT * FROM c) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM d`,
	})
}

// TestCompoundSubqueryColumnNames holds the column names of a compound C
// codes as "SELECT * FROM (compound) ORDER BY ..." to C's: the subquery's,
// where a repeated name takes ":N" and TRUE or FALSE is "columnN"
// (sqlite3ColumnsFromExprList). A compound C leaves as it is keeps its own.
func TestCompoundSubqueryColumnNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.musq")
	buildDB(t, path,
		`CREATE TABLE gn(k INTEGER PRIMARY KEY, t TEXT COLLATE NOCASE, u TEXT COLLATE RTRIM, b REAL GENERATED ALWAYS AS (k) VIRTUAL)`,
		`INSERT INTO gn(k,t,u) VALUES (1,'a','x '),(2,'B','x'),(3,'b','y')`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	for _, tc := range []struct{ q, want string }{
		{`SELECT u, * FROM gn UNION SELECT t, * FROM gn ORDER BY 1 COLLATE NOCASE, 2`, `u|k|t|u:1|b`},
		{`SELECT k, k, k "k:1", t x, t x, k+1, k+1 FROM gn UNION SELECT 1,2,3,4,5,6,7 ORDER BY 4 COLLATE NOCASE`, `k|k:1|k:2|x|x:1|k+1|k+1:1`},
		{`SELECT t COLLATE nocase, t, true, TRUE FROM gn UNION SELECT 1,2,3,4 ORDER BY 2 COLLATE NOCASE`, `t|t:1|column3|column4`},
		{`SELECT "k:1", k, k FROM (SELECT k "k:1", k FROM gn) UNION SELECT 1,2,3 ORDER BY 1 COLLATE NOCASE`, `k:1|k|k:2`},
		{`SELECT k, k FROM gn UNION ALL SELECT 1,2 ORDER BY 1 COLLATE NOCASE`, `k|k`},
		{`SELECT k, k FROM gn UNION SELECT 1,2 ORDER BY 1`, `k|k`},
	} {
		cols, _, err := p.Query(tc.q)
		if got := strings.Join(cols, "|"); err != nil || got != tc.want {
			t.Errorf("file %s: got %s, %v; want %s", tc.q, got, err, tc.want)
		}
		cols, _, err = n.Query(tc.q, nil)
		if got := strings.Join(cols, "|"); err != nil || got != tc.want {
			t.Errorf("session %s: got %s, %v; want %s", tc.q, got, err, tc.want)
		}
	}
}
