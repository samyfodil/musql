package engine

import "testing"

// TestIntRealRestPlans holds a REAL VIRTUAL generated column's integral value
// (MEM_IntReal), which only a record stores as an integer, to C's answers
// where they follow from a coding of C's this engine did not follow.
// Measured against C SQLite 3.53.2:
//
//   - a GROUP BY whose groups C's loop delivers opens no sorter, so a key
//     keeps the value: a RIGHT JOIN the WHERE reduces, grouped by the
//     right-hand table's rowid and an expression of the column. An
//     unqualified USING column of a RIGHT JOIN is the right-hand table's;
//   - a DISTINCT whose ORDER BY is as long as its result set and differs
//     from it is not the GROUP BY of tag-select-0500: where an index
//     delivers the ORDER BY, C codes no sorter;
//   - a subquery C runs as a co-routine and reads through an automatic
//     index is stored in that index's record, an integer in any column that
//     is not REAL;
//   - a WITHOUT ROWID table planned for its verdicts alone still gives its
//     row estimate, which the plan of a join to a subquery over it needs.
//
// Each query runs on the file and in a session over it, with the JIT and
// without.
func TestIntRealRestPlans(t *testing.T) {
	setup := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`CREATE INDEX hp ON h(p)`,
		`INSERT INTO h(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE w2(k INT PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT) WITHOUT ROWID`,
		`CREATE INDEX w2p ON w2(p)`,
		`INSERT INTO w2(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE w3(p INT, k INT, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, PRIMARY KEY (p, k DESC)) WITHOUT ROWID`,
		`INSERT INTO w3(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
	}
	intRealAnswers(t, setup, []intRealCase{
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY h.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT g.k, coalesce(g.b,0) c, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY g.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT DISTINCT k, b FROM w2 ORDER BY p, k`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT w3.k, s.m, s.m/2 FROM w3 JOIN (SELECT p, max(coalesce(b,0)) m FROM w3 GROUP BY p ORDER BY p) s ON s.p = w3.k`, `2|3|1 1|2|1 3|4|2`},
		{`SELECT g0.k, s.y/2 FROM w3 g0 JOIN (SELECT DISTINCT k, coalesce(b,0) y FROM w3 ORDER BY k+10) s USING (k)`, `2|1 1|0 5|1.25 4|0 3|1 6|2`},
		{`SELECT g0.k, y/2, z FROM w3 g0, (SELECT k, coalesce(b,0) y, b z FROM w3 ORDER BY k+10 LIMIT 3) s WHERE s.k=g0.k`, `1|0|1.0 2|1|2.0 3|1|3.0`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM g JOIN h USING (k) WHERE g.p > 0 GROUP BY h.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM h JOIN g USING (k) WHERE g.p > 0 GROUP BY h.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM g CROSS JOIN h USING (k) WHERE g.p > 0 GROUP BY h.k, c`, `1|1|1 2|2|1 3|3|1 4|0|1 5|2.5|1 6|4|1`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM g RIGHT JOIN h ON g.k=h.k WHERE g.p > 0 GROUP BY h.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY h.k`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, h.b c, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY h.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4||1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, coalesce(h.b,0) c FROM g RIGHT JOIN h USING (k) WHERE g.p > 0`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT g.k, coalesce(g.b,0) c, count(*) FROM g JOIN h USING (k) WHERE g.p > 0 GROUP BY g.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT k, coalesce(b,0) c, count(*) FROM g GROUP BY k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM h, g WHERE g.k=h.k GROUP BY h.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, h.b c, count(*) FROM g RIGHT JOIN h ON g.k=h.k WHERE g.p > 0 GROUP BY h.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4||1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, h.b c, count(*) FROM g JOIN h USING(k) WHERE g.p > 0 GROUP BY h.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4||1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM g LEFT JOIN h USING(k) WHERE h.p > 0 GROUP BY h.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*), group_concat(g.a) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY h.k, c`, `1|1.0|1|1 2|2.0|1|2 3|3.0|1|3 4|0|1| 5|2.5|1|2.5 6|4.0|1|4`},
		{`SELECT k, coalesce(h.b,0) c, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY h.k, c ORDER BY h.k, c`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY h.k, c ORDER BY c`, `4|0|1 1|1|1 2|2|1 5|2.5|1 3|3|1 6|4|1`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY h.k, c HAVING c > 1`, `2|2.0|1 3|3.0|1 5|2.5|1 6|4.0|1`},
		{`SELECT h.k, coalesce(h.b,0) c, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY h.p, c`, `1|1|1 2|2|1 4|0|1 5|2.5|1 3|3|1 6|4|1`},
		{`SELECT k, b FROM w2 ORDER BY p, k`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, b FROM w2 ORDER BY p`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, b FROM w2 ORDER BY k`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, b FROM w2`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, b FROM h ORDER BY p, k`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, b FROM h ORDER BY p`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, b, p FROM w2 ORDER BY p, k`, `1|1.0|1 2|2.0|1 3|3.0|2 4||2 5|2.5|2 6|4.0|3`},
		{`SELECT DISTINCT b FROM w2 ORDER BY p, k`, `1.0 2.0 3.0  2.5 4.0`},
		{`SELECT DISTINCT p, b FROM w2 ORDER BY p, k`, `1|1.0 1|2.0 2|3.0 2| 2|2.5 3|4.0`},
		{`SELECT DISTINCT k, b FROM w2 ORDER BY p DESC, k DESC`, `6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT DISTINCT k, b FROM w2 ORDER BY p, k DESC`, `2|2 1|1 5|2.5 4| 3|3 6|4`},
		{`SELECT DISTINCT k, b FROM w2 WHERE p > 1 ORDER BY p, k`, `3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, b FROM w2 ORDER BY p, k LIMIT 3`, `1|1.0 2|2.0 3|3.0`},
		{`SELECT DISTINCT k, b FROM w2 ORDER BY a`, `4| 1|1 2|2 5|2.5 3|3 6|4`},
		{`SELECT DISTINCT k, b FROM g ORDER BY p, k`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`SELECT DISTINCT k, b FROM w3 ORDER BY p, k`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`SELECT DISTINCT k, b FROM w3 ORDER BY p, k DESC`, `2|2.0 1|1.0 5|2.5 4| 3|3.0 6|4.0`},
		{`SELECT DISTINCT p, k, b FROM w3 ORDER BY a`, `2|4| 1|1|1 1|2|2 2|5|2.5 2|3|3 3|6|4`},
		{`SELECT DISTINCT k, b FROM w3 ORDER BY p`, `2|2.0 1|1.0 5|2.5 4| 3|3.0 6|4.0`},
		{`SELECT DISTINCT w2.k, b FROM w2 ORDER BY k, b`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, b FROM w2 ORDER BY k, b`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, b FROM h ORDER BY h.k, b`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT DISTINCT p, b FROM h ORDER BY p, k`, `1|1.0 1|2.0 2|3.0 2| 2|2.5 3|4.0`},
		{`SELECT DISTINCT p, b FROM h ORDER BY p, k DESC`, `1|2 1|1 2|2.5 2| 2|3 3|4`},
		{`SELECT DISTINCT p, b FROM h ORDER BY k, p`, `1|1.0 1|2.0 2|3.0 2| 2|2.5 3|4.0`},
		{`SELECT DISTINCT p, b+0 FROM h ORDER BY p, k`, `1|1.0 1|2.0 2|3.0 2| 2|2.5 3|4.0`},
		{`SELECT DISTINCT p, coalesce(b,0) c FROM h ORDER BY p, k`, `1|1.0 1|2.0 2|3.0 2|0 2|2.5 3|4.0`},
		{`SELECT DISTINCT p, coalesce(b,0) c FROM w2 ORDER BY c, k`, `2|0 1|1 1|2 2|2.5 2|3 3|4`},
		{`SELECT DISTINCT p, b FROM h ORDER BY p, k LIMIT 2 OFFSET 1`, `1|2.0 2|3.0`},
		{`SELECT DISTINCT p, b FROM h WHERE p IN (1,3) ORDER BY p, k`, `1|1.0 1|2.0 3|4.0`},
		{`SELECT DISTINCT h.p, g.b FROM h JOIN g USING(k) ORDER BY h.p, h.k`, `1|1.0 1|2.0 2|3.0 2| 2|2.5 3|4.0`},
		{`SELECT DISTINCT h.p, g.b FROM h JOIN g USING(k) ORDER BY h.k, g.p`, `1|1.0 1|2.0 2|3.0 2| 2|2.5 3|4.0`},
		{`SELECT DISTINCT p, b FROM h ORDER BY 2, k`, `2| 1|1 1|2 2|2.5 2|3 3|4`},
		{`SELECT DISTINCT p, b FROM h ORDER BY b, p`, `2| 1|1 1|2 2|2.5 2|3 3|4`},
		{`SELECT DISTINCT a, b FROM h ORDER BY p, 2`, `1|1 2|2 | 2.5|2.5 3|3 4|4`},
		{`SELECT DISTINCT p/2, b FROM h ORDER BY p, k`, `0|1.0 0|2.0 1|3.0 1| 1|2.5 1|4.0`},
		{`SELECT DISTINCT k, b FROM w3 ORDER BY p DESC, k`, `6|4.0 3|3.0 4| 5|2.5 1|1.0 2|2.0`},
		{`SELECT DISTINCT b, k FROM w3 ORDER BY p DESC, a`, `4|6 |4 2.5|5 3|3 1|1 2|2`},
		{`SELECT g.k, s.m, s.m/2 FROM g JOIN (SELECT p, max(coalesce(b,0)) m FROM w3 GROUP BY p ORDER BY p) s ON s.p = g.k`, `1|2.0|1.0 2|3.0|1.5 3|4.0|2.0`},
		{`SELECT w3.k, s.m, s.m/2 FROM w3 JOIN (SELECT p, max(coalesce(b,0)) m FROM g GROUP BY p ORDER BY p) s ON s.p = w3.k`, `2|3.0|1.5 1|2.0|1.0 3|4.0|2.0`},
		{`SELECT w3.k, s.m, s.m/2 FROM w3 JOIN (SELECT p, max(coalesce(b,0)) m FROM w3 GROUP BY p) s ON s.p = w3.k`, `2|3|1 1|2|1 3|4|2`},
		{`SELECT w2.k, s.m, s.m/2 FROM w2 JOIN (SELECT p, max(coalesce(b,0)) m FROM w3 GROUP BY p ORDER BY p) s ON s.p = w2.k`, `1|2.0|1.0 2|3.0|1.5 3|4.0|2.0`},
		{`SELECT h.k, s.m, s.m/2 FROM h JOIN (SELECT p, max(coalesce(b,0)) m FROM h GROUP BY p ORDER BY p) s ON s.p = h.k`, `1|2.0|1.0 2|3.0|1.5 3|4.0|2.0`},
		{`SELECT g0.k, s.y/2 FROM w3 g0 JOIN (SELECT DISTINCT k, coalesce(b,0) y FROM g ORDER BY k+10) s USING (k)`, `2|1 1|0 5|1.25 4|0 3|1 6|2`},
		{`SELECT g0.k, s.y/2 FROM w3 g0 JOIN (SELECT DISTINCT k, coalesce(b,0) y FROM w3) s USING (k)`, `2|1 1|0 5|1.25 4|0 3|1 6|2`},
		{`SELECT g0.k, s.y/2 FROM w3 g0 JOIN (SELECT k, coalesce(b,0) y FROM w3 ORDER BY k+10) s USING (k)`, `2|1.0 1|0.5 5|1.25 4|0 3|1.5 6|2.0`},
		{`SELECT g0.k, s.y/2 FROM w2 g0 JOIN (SELECT DISTINCT k, coalesce(b,0) y FROM w2 ORDER BY k+10) s USING (k)`, `1|0.5 2|1.0 3|1.5 4|0 5|1.25 6|2.0`},
		{`SELECT g0.k, y/2, z FROM g g0, (SELECT k, coalesce(b,0) y, b z FROM w3 ORDER BY k+10 LIMIT 3) s WHERE s.k=g0.k`, `1|0|1.0 2|1|2.0 3|1|3.0`},
		{`SELECT g0.k, y/2, z FROM w3 g0, (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10 LIMIT 3) s WHERE s.k=g0.k`, `1|0|1.0 2|1|2.0 3|1|3.0`},
		{`SELECT g0.k, y/2, z FROM w2 g0, (SELECT k, coalesce(b,0) y, b z FROM w2 ORDER BY k+10 LIMIT 3) s WHERE s.k=g0.k`, `1|0|1.0 2|1|2.0 3|1|3.0`},
		{`SELECT g.k, s.m, s.m/2 FROM g JOIN (SELECT p, max(coalesce(b,0)) m FROM g GROUP BY p ORDER BY p) s ON s.p = g.a`, `1|2.0|1.0 2|3.0|1.5 3|4.0|2.0`},
		{`SELECT g.k, s.m, s.m/2 FROM g JOIN (SELECT p, max(coalesce(b,0)) m FROM g GROUP BY p) s ON s.p = g.a`, `1|2.0|1.0 2|3.0|1.5 3|4.0|2.0`},
		{`SELECT g.k, s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y FROM g) s ON s.a = g.a`, `1|1.0|0.5 2|2.0|1.0 3|3.0|1.5 5|2.5|1.25 6|4.0|2.0`},
		{`SELECT g.k, s.y, s.y/2 FROM g JOIN (SELECT DISTINCT a, coalesce(b,0) y FROM g) s ON s.a = g.a`, `1|1|0 2|2|1 3|3|1 5|2.5|1.25 6|4|2`},
		{`SELECT g.k, s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y FROM g LIMIT 10) s ON s.a = g.a`, `1|1|0 2|2|1 3|3|1 5|2.5|1.25 6|4|2`},
		{`SELECT g.k, s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y FROM g ORDER BY a LIMIT 10) s ON s.a = g.a`, `1|1|0 2|2|1 3|3|1 5|2.5|1.25 6|4|2`},
		{`SELECT g.k, s.y, s.y/2, s.b, s.b/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g LIMIT 10) s ON s.a = g.a`, `1|1|0|1.0|0.5 2|2|1|2.0|1.0 3|3|1|3.0|1.5 5|2.5|1.25|2.5|1.25 6|4|2|4.0|2.0`},
		{`SELECT g.k, s.y, s.y/2, s.b, s.b/2 FROM g JOIN (SELECT DISTINCT a, coalesce(b,0) y, b FROM g) s ON s.a = g.p`, `1|1|0|1.0|0.5 2|1|0|1.0|0.5 3|2|1|2.0|1.0 4|2|1|2.0|1.0 5|2|1|2.0|1.0 6|3|1|3.0|1.5`},
		{`SELECT g.k, s.y, s.y/2, s.b, s.b/2 FROM g, (SELECT DISTINCT a, coalesce(b,0) y, b FROM g) s WHERE s.a = g.p AND s.y > 0`, `1|1|0|1.0|0.5 2|1|0|1.0|0.5 3|2|1|2.0|1.0 4|2|1|2.0|1.0 5|2|1|2.0|1.0 6|3|1|3.0|1.5`},
		{`SELECT g.k, s.y, s.y/2, s.b, s.b/2 FROM g LEFT JOIN (SELECT DISTINCT a, coalesce(b,0) y, b FROM g) s ON s.a = g.p`, `1|1|0|1.0|0.5 2|1|0|1.0|0.5 3|2|1|2.0|1.0 4|2|1|2.0|1.0 5|2|1|2.0|1.0 6|3|1|3.0|1.5`},
		{`SELECT g.k, s.y, s.y/2, s.b, s.b/2 FROM (SELECT DISTINCT a, coalesce(b,0) y, b FROM g) s JOIN g ON s.a = g.p`, `1|1|0|1.0|0.5 2|1|0|1.0|0.5 3|2|1|2.0|1.0 4|2|1|2.0|1.0 5|2|1|2.0|1.0 6|3|1|3.0|1.5`},
		{`SELECT g.k, s.y, s.y/2, s.b, s.b/2 FROM (SELECT DISTINCT a, coalesce(b,0) y, b FROM g) s JOIN g ON s.a = g.k`, `1|1.0|0.5|1.0|0.5 2|2.0|1.0|2.0|1.0 3|3.0|1.5|3.0|1.5 4|4.0|2.0|4.0|2.0`},
		{`SELECT g.k, s.y, s.b FROM g JOIN (SELECT DISTINCT a, coalesce(b,0) y, b FROM g) s ON s.y = g.p`, `1|1.0|1.0 2|1.0|1.0 3|2.0|2.0 4|2.0|2.0 5|2.0|2.0 6|3.0|3.0`},
		{`SELECT g.k, s.y, s.b FROM g JOIN (SELECT DISTINCT a, coalesce(b,0) y, b FROM g) s ON s.b = g.p`, `1|1|1.0 2|1|1.0 3|2|2.0 4|2|2.0 5|2|2.0 6|3|3.0`},
		{`SELECT g.k, s.y, sum(s.y), s.b FROM g JOIN (SELECT DISTINCT a, coalesce(b,0) y, b FROM g) s ON s.a = g.p GROUP BY g.k, s.y`, `1|1|1|1.0 2|1|1|1.0 3|2|2|2.0 4|2|2|2.0 5|2|2|2.0 6|3|3|3.0`},
		{`SELECT g.k, s.y, s.b FROM g JOIN (SELECT DISTINCT a, coalesce(b,0) y, b FROM g) s ON s.a = g.p ORDER BY g.k, s.y`, `1|1|1.0 2|1|1.0 3|2|2.0 4|2|2.0 5|2|2.0 6|3|3.0`},
		{`SELECT g.k, s.y, s.b FROM g JOIN (SELECT DISTINCT a, coalesce(b,0) y, b FROM g) s ON s.a = g.p ORDER BY s.y`, `1|1|1.0 2|1|1.0 3|2|2.0 4|2|2.0 5|2|2.0 6|3|3.0`},
		{`SELECT g.k, s.y, typeof(s.y), s.b FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p`, `1|1|integer|1.0 2|1|integer|1.0 3|2|integer|2.0 4|2|integer|2.0 5|2|integer|2.0 6|3|integer|3.0`},
		{`SELECT g.k, s.y, typeof(s.y), s.b FROM g JOIN (SELECT a, lag(coalesce(b,0)) OVER (ORDER BY k) y, b FROM g) s ON s.a = g.p`, `1||null|1.0 2||null|1.0 3|1|integer|2.0 4|1|integer|2.0 5|1|integer|2.0 6|2|integer|3.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`, `NULL|NULL 1.25|2.5 0|NULL 1.5|3.0 1.0|2.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 5) ORDER BY k+10 LIMIT 4))`, `NULL|NULL 0.5|1.0 1.0|2.0 1.5|3.0`},
		{`SELECT g.k, s.y, typeof(s.y), s.b FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p`, `1|1.0|real|1.0 2|1.0|real|1.0 3|2.0|real|2.0 4|2.0|real|2.0 5|2.0|real|2.0 6|3.0|real|3.0 1|1.0|real|1.0 2|1.0|real|1.0 3|2.0|real|2.0 4|2.0|real|2.0 5|2.0|real|2.0 6|3.0|real|3.0`},
	}, nil)
}

// TestIntRealRestWindows holds the same value to C's answers under a window
// over nested subqueries. C flattens each "SELECT * FROM (subquery)" into the
// sub-select sqlite3WindowRewrite builds, down to the one subquery it keeps
// as a co-routine: the operands are evaluated over that co-routine's
// registers, a REAL column of it as a REAL, ahead of any ORDER BY sorter a
// body between them brought along. Measured against C SQLite 3.53.2.
func TestIntRealRestWindows(t *testing.T) {
	setup := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW vo AS SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10`,
		`CREATE VIEW vl AS SELECT k, p, coalesce(b,0) y, b z FROM g LIMIT 10`,
		`CREATE TABLE t(a)`,
		`INSERT INTO t VALUES (1),(2),(3)`,
		`CREATE TABLE gc(k INTEGER PRIMARY KEY, t TEXT COLLATE NOCASE, b REAL GENERATED ALWAYS AS (k) VIRTUAL)`,
		`INSERT INTO gc(k,t) VALUES (1,'a'),(2,'B')`,
	}
	intRealAnswers(t, setup, []intRealCase{
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`, `NULL|NULL 1.25|2.5 0|NULL 1.5|3.0 1.0|2.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 5) ORDER BY k+10 LIMIT 4))`, `NULL|NULL 0.5|1.0 1.0|2.0 1.5|3.0`},
		{`SELECT quote(y/2), quote(z) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`, `1.25|2.5 0|NULL 1|3.0 1|2.0 0|1.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC)`, `NULL|NULL 1.25|2.5 0|NULL 1.5|3.0 1.0|2.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5)`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5)))`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 5) ORDER BY k+10))`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 5) ORDER BY k+10 LIMIT 4)`, `NULL|NULL 0.5|1.0 1.0|2.0 1.5|3.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g) ORDER BY k+10 LIMIT 4))`, `NULL|NULL 0.5|1 1.0|2 1.5|3`},
		{`SELECT quote(y/2), quote(z) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 5) ORDER BY k+10 LIMIT 4))`, `0|1.0 1|2.0 1|3.0 0|NULL`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()), quote(lag(w) OVER ()) FROM (SELECT k, y, z, z+0 w FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC)`, `NULL|NULL|NULL 1.25|2.5|2.5 0|NULL|NULL 1.5|3.0|3.0 1.0|2.0|2.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, y+0 y, z+0 z FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC)`, `NULL|NULL 1.25|2.5 0|NULL 1.5|3.0 1.0|2.0`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY k)), quote(lag(z) OVER (ORDER BY k)) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`, `NULL|NULL 0|1.0 1|2.0 1|3.0 0|NULL`},
		{`SELECT quote(lag(y/2) OVER (PARTITION BY z ORDER BY y)), quote(sum(z) OVER (ORDER BY y)) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`, `NULL|NULL NULL|1.0 NULL|3.0 NULL|5.5 NULL|8.5`},
		{`SELECT quote(y), quote(z), quote(lag(y) OVER ()), quote(first_value(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`, `2.5|2.5|NULL|2.5 0|NULL|2.5|2.5 3|3.0|0|2.5 2|2.0|3|2.5 1|1.0|2|2.5`},
		{`SELECT quote(y), quote(z), quote(lag(y) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC) x`, `2.5|2.5|NULL 0|NULL|2.5 3|3.0|0 2|2.0|3 1|1.0|2`},
		{`SELECT quote(x.y), quote(lag(x.y/2) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) i ORDER BY k DESC) m) x`, `2.5|NULL 0|1.25 3|0 2|1.5 1|1.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC)) WHERE k > 1`, `NULL|NULL 1.25|2.5 0|NULL 1.5|3.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC)) LIMIT 3`, `NULL|NULL 1.25|2.5 0|NULL`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT DISTINCT k, coalesce(b,0) y, b z FROM g) ORDER BY k DESC))`, `NULL|NULL 2.0|4.0 1.25|2.5 0|NULL 1.5|3.0 1.0|2.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, max(coalesce(b,0)) y, max(b) z FROM g GROUP BY k) ORDER BY k DESC))`, `NULL|NULL 2.0|4 1.25|2.5 0|NULL 1.5|3 1.0|2`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM vl ORDER BY k DESC))`, `NULL|NULL 2.0|4 1.25|2.5 0|NULL 1.5|3 1.0|2`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM vo))`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5 OFFSET 1) ORDER BY k DESC))`, `NULL|NULL 2.0|4.0 1.25|2.5 0|NULL 1.5|3.0`},
		{`SELECT quote(lag(y/2) OVER win), quote(lag(z) OVER win) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC)) WINDOW win AS (ORDER BY z)`, `NULL|NULL 0|NULL 0|1.0 1|2.0 1.25|2.5`},
		{`SELECT quote(max(y/2) OVER ()), quote(max(z) OVER ()), count(*) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`, `1.25|2.5|5`},
		{`SELECT c.y/2, t.a FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c LEFT JOIN t ON t.a = c.k`, `0.5|1 1.0|2 1.5|3 0| 1.25|`},
		{`SELECT c.y/2, t.a FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c LEFT JOIN t ON t.a = c.k ORDER BY c.k DESC`, `1.25| 0| 1.5|3 1.0|2 0.5|1`},
		{`SELECT c.y/2, t.a, count(*) FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c LEFT JOIN t ON t.a = c.k GROUP BY 1, 2`, `0||1 0.5|1|1 1.0|2|1 1.25||1 1.5|3|1`},
		{`SELECT DISTINCT c.y/2, t.a FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c LEFT JOIN t ON t.a = c.k ORDER BY 1, 2`, `0| 0.5|1 1.0|2 1.25| 1.5|3`},
		{`SELECT c.y/2, t.a FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c CROSS JOIN t WHERE t.a = c.k`, `0.5|1 1.0|2 1.5|3`},
		{`SELECT c.y/2, t.a FROM (SELECT DISTINCT k, coalesce(b,0) y FROM g) c LEFT JOIN t ON t.a = c.k LEFT JOIN gc ON gc.k = t.a`, `0.5|1 1.0|2 1.5|3 0| 1.25| 2.0|`},
		{`SELECT c.y/2, t.a FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c LEFT JOIN t ON t.a = c.k WHERE c.y = 2`, `1.0|2`},
		{`SELECT c.y/2, t.a, sum(c.y) OVER () FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c LEFT JOIN t ON t.a = c.k`, `0|1|8.5 1|2|8.5 1|3|8.5 0||8.5 1.25||8.5`},
		{`SELECT c.y/2, t.a, sum(c.y) OVER () FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c JOIN t ON t.a = c.k`, `0|1|6 1|2|6 1|3|6`},
		{`SELECT c.y/2, max(t.a) FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c LEFT JOIN t ON t.a = c.k GROUP BY c.y`, `0| 0|1 1|2 1.25| 1|3`},
		{`SELECT c.y/2, t.a FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c LEFT JOIN t ON t.a = c.k ORDER BY random() LIMIT 0`, ``},
		{`SELECT c.y/2, (SELECT max(a) FROM t WHERE a <= c.k) FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c LEFT JOIN t ON t.a = c.k`, `0.5|1 1.0|2 1.5|3 0|3 1.25|3`},
	}, []string{
		// Another FROM item beside the subquery, or a body between the
		// window and the co-routine that is more than its columns, whose
		// sorter the operands are not known to be evaluated ahead of.
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC)), t`,
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()), quote(lag(c) OVER ()) FROM (SELECT *, 1 c FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`,
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT z, y FROM (SELECT y, z, k FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`,
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT z AS y, y AS z FROM (SELECT y, z, k FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`,
	})
}
