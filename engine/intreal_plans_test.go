package engine

import "testing"

// TestIntRealPlannedSources holds a REAL VIRTUAL generated column's integral
// value (MEM_IntReal), which only a record stores as an integer, to C's
// answers where the answer follows from C's plan of a source this engine did
// not plan. Measured against C SQLite 3.53.2:
//
//   - a WITHOUT ROWID table is planned like any other, its CREATE INDEX
//     indexes included: its rows are read in the order of the loop C chose
//     (an index, or the PRIMARY KEY walked either way), so a bare column
//     comes from C's row of its group, and C's verdicts on the GROUP BY and
//     ORDER BY sorters are the planner's. One with a UNIQUE constraint is
//     still not planned;
//   - a join holding a subquery C does not flatten takes the planner's
//     verdict that its path delivers the ORDER BY, so C codes no sorter; and
//     the CROSS of a join to a view is kept;
//   - a RIGHT JOIN the WHERE reduces to an inner join is planned and run as
//     one, and one it cannot reduce keeps the sorter C always codes for it,
//     an unqualified USING column in the WHERE being the right-hand table's.
//
// Each query runs on the file and in a session over it, with the JIT and
// without.
func TestIntRealPlannedSources(t *testing.T) {
	setup := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`CREATE INDEX hp ON h(p)`,
		`INSERT INTO h(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW vl AS SELECT k, p, coalesce(b,0) y, b z FROM g LIMIT 10`,
		`CREATE TABLE w2(k INT PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT) WITHOUT ROWID`,
		`CREATE INDEX w2p ON w2(p)`,
		`INSERT INTO w2(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE w3(p INT, k INT, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, PRIMARY KEY (p, k DESC)) WITHOUT ROWID`,
		`INSERT INTO w3(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE w4(p INT, k INT, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, PRIMARY KEY (p, k)) WITHOUT ROWID`,
		`INSERT INTO w4(k,a,p) VALUES (4,NULL,2),(1,1,1),(6,4,3),(3,3,2),(2,2,1),(5,2.5,2)`,
		`CREATE TABLE w5(p INT, k INT, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, PRIMARY KEY (p DESC, k)) WITHOUT ROWID`,
		`INSERT INTO w5(k,a,p) VALUES (4,NULL,2),(1,1,1),(6,4,3),(3,3,2),(2,2,1),(5,2.5,2)`,
		`CREATE TABLE w6(k INT, t TEXT COLLATE NOCASE, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT, q INT, PRIMARY KEY (k DESC, t)) WITHOUT ROWID`,
		`CREATE INDEX w6p ON w6(p DESC, a)`,
		`CREATE INDEX w6t ON w6(t COLLATE BINARY, k)`,
		`CREATE UNIQUE INDEX w6q ON w6(q)`,
		`INSERT INTO w6(k,t,a,p,q) VALUES (4,'d',NULL,2,40),(1,'B',1,1,10),(6,'a',4,3,60),(3,'c',3,2,30),(2,'A',2,1,20),(5,'b',2.5,2,50),(5,'C',7,1,55),(1,'e',9,3,11)`,
		`CREATE TABLE w7(k TEXT PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT, UNIQUE (p, a)) WITHOUT ROWID`,
		`INSERT INTO w7(k,a,p) VALUES ('d',NULL,2),('B',1,1),('a',4,3),('c',3,2)`,
	}
	intRealAnswers(t, setup, []intRealCase{
		{`SELECT coalesce(b,0) c, count(*) FROM w2 GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT v.y, v.z, h.b FROM h LEFT JOIN vl v ON h.k = v.k ORDER BY h.k`, `1|1.0|1.0 2|2.0|2.0 3|3.0|3.0 0|| 2.5|2.5|2.5 4|4.0|4.0`},
		{`SELECT h.k, h.b, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY h.k`, `1|1.0|1 2|2.0|1 3|3.0|1 4||1 5|2.5|1 6|4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) WHERE b > 1 GROUP BY b`, `2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT p, b, (SELECT b FROM w3 WHERE k=2) FROM w3 GROUP BY p ORDER BY p DESC`, `3|4.0|2.0 2|3.0|2.0 1|1.0|2.0`},
		{`SELECT p, b, count(*) FROM w2 GROUP BY p`, `1|1.0|2 2|3.0|3 3|4.0|1`},
		{`SELECT p, b, count(*) FROM w2 GROUP BY p ORDER BY p DESC`, `3|4.0|1 2|2.5|3 1|2.0|2`},
		{`SELECT b, p FROM w2 ORDER BY p DESC`, `4.0|3 2.5|2 |2 3.0|2 2.0|1 1.0|1`},
		{`SELECT b, p FROM w2 WHERE p > 1 ORDER BY p`, `3.0|2 |2 2.5|2 4.0|3`},
		{`SELECT k, b FROM w2 WHERE p IN (3,1) ORDER BY p`, `1|1.0 2|2.0 6|4.0`},
		{`SELECT k, b FROM w2 WHERE p = 2 OR k = 1`, `3|3.0 4| 5|2.5 1|1.0`},
		{`SELECT max(p), b, k FROM w2`, `3|4.0|6`},
		{`SELECT k, b FROM w2 NOT INDEXED ORDER BY p`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT b+0, count(*) FROM w2 GROUP BY p, k`, `1.0|1 2.0|1 3.0|1 |1 2.5|1 4.0|1`},
		{`SELECT DISTINCT b, p FROM w2 ORDER BY p`, `1.0|1 2.0|1 3.0|2 |2 2.5|2 4.0|3`},
		{`SELECT p, b FROM w3 GROUP BY p`, `1|2.0 2|2.5 3|4.0`},
		{`SELECT p, k, b FROM w3 GROUP BY p, k`, `1|2|2.0 1|1|1.0 2|5|2.5 2|4| 2|3|3.0 3|6|4.0`},
		{`SELECT p, k, b, group_concat(k) FROM w3 GROUP BY p ORDER BY p DESC`, `3|6|4.0|6 2|3|3.0|3,4,5 1|1|1.0|1,2`},
		{`SELECT b, p, k FROM w3 ORDER BY p DESC`, `4.0|3|6 3.0|2|3 |2|4 2.5|2|5 1.0|1|1 2.0|1|2`},
		{`SELECT DISTINCT p, b FROM w3 ORDER BY p DESC`, `3|4.0 2|3.0 2| 2|2.5 1|1.0 1|2.0`},
		{`SELECT p, k, b FROM w3 GROUP BY p ORDER BY p DESC LIMIT 2`, `3|6|4.0 2|3|3.0`},
		{`SELECT k, b FROM w3 WHERE p > 1 ORDER BY p DESC LIMIT 2`, `6|4.0 3|3.0`},
		{`SELECT p, group_concat(k) FROM w4 GROUP BY p`, `1|1,2 2|3,4,5 3|6`},
		{`SELECT p, k, b FROM w4 GROUP BY p ORDER BY p DESC`, `3|6|4.0 2|5|2.5 1|2|2.0`},
		{`SELECT k, b, p FROM w4 ORDER BY p DESC`, `6|4.0|3 5|2.5|2 4||2 3|3.0|2 2|2.0|1 1|1.0|1`},
		{`SELECT a%2, group_concat(k) FROM w4 GROUP BY 1`, `|4 0|2,5,6 1|1,3`},
		{`SELECT p, k, b FROM w5 GROUP BY p`, `3|6|4.0 2|3|3.0 1|1|1.0`},
		{`SELECT p, k, b FROM w5 GROUP BY k, p`, `3|6|4.0 2|3|3.0 2|4| 2|5|2.5 1|1|1.0 1|2|2.0`},
		{`SELECT k, b, p FROM w5 ORDER BY p`, `2|2.0|1 1|1.0|1 5|2.5|2 4||2 3|3.0|2 6|4.0|3`},
		{`SELECT k, t, b FROM w6 ORDER BY p DESC, a`, `6|a|4.0 1|e|9.0 4|d| 5|b|2.5 3|c|3.0 1|B|1.0 2|A|2.0 5|C|7.0`},
		{`SELECT k, t, b FROM w6 ORDER BY t COLLATE BINARY DESC`, `1|e|9.0 4|d| 3|c|3.0 5|b|2.5 6|a|4.0 5|C|7.0 1|B|1.0 2|A|2.0`},
		{`SELECT k, t, b FROM w6 ORDER BY q DESC`, `6|a|4.0 5|C|7.0 5|b|2.5 4|d| 3|c|3.0 2|A|2.0 1|e|9.0 1|B|1.0`},
		{`SELECT q FROM w6`, `10 11 20 30 40 50 55 60`},
		{`SELECT p, a FROM w6`, `3|4 3|9 2| 2|2.5 2|3 1|1 1|2 1|7`},
		{`SELECT k, t, b FROM w6 WHERE p IN (3, 1) ORDER BY p`, `5|C|7.0 2|A|2.0 1|B|1.0 1|e|9.0 6|a|4.0`},
		{`SELECT k, t, b FROM w6 WHERE q = 10 OR p = 2`, `1|B|1.0 4|d| 5|b|2.5 3|c|3.0`},
		{`SELECT p, a, group_concat(k), b, t FROM w6 GROUP BY a, p`, `3|4|6|4.0|a 3|9|1|9.0|e 2||4||d 2|2.5|5|2.5|b 2|3|3|3.0|c 1|1|1|1.0|B 1|2|2|2.0|A 1|7|5|7.0|C`},
		{`SELECT t, group_concat(k), b FROM w6 GROUP BY t COLLATE BINARY`, `A|2|2.0 B|1|1.0 C|5|7.0 a|6|4.0 b|5|2.5 c|3|3.0 d|4| e|1|9.0`},
		{`SELECT coalesce(b,0), count(*) FROM w6 GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1 7|1 9|1`},
		{`SELECT max(q), k, t FROM w6`, `60|6|a`},
		{`SELECT k, t, b FROM w6 INDEXED BY w6t ORDER BY p`, `2|A|2 1|B|1 5|C|7 5|b|2.5 3|c|3 4|d| 6|a|4 1|e|9`},
		{`SELECT p, group_concat(k) FROM w6 INDEXED BY w6p GROUP BY p`, `3|6,1 2|4,5,3 1|1,2,5`},
		{`SELECT x.k, y.k, x.b, y.b FROM h y JOIN w6 x ON x.p = y.p`, `6|6|4.0|4.0 1|6|9.0|4.0 4|3||3.0 4|4|| 4|5||2.5 5|3|2.5|3.0 5|4|2.5| 5|5|2.5|2.5 3|3|3.0|3.0 3|4|3.0| 3|5|3.0|2.5 1|1|1.0|1.0 1|2|1.0|2.0 2|1|2.0|1.0 2|2|2.0|2.0 5|1|7.0|1.0 5|2|7.0|2.0`},
		{`SELECT y.k, (SELECT group_concat(x.k) FROM w6 x WHERE x.p = y.p) FROM h y`, `1|1,2,5 2|1,2,5 3|4,5,3 4|4,5,3 5|4,5,3 6|6,1`},
		{`SELECT x.p, group_concat(y.k), x.b FROM w6 x JOIN h y ON x.p = y.p GROUP BY x.p`, `3|6,6|4.0 2|3,4,5,3,4,5,3,4,5| 1|1,2,1,2,1,2|1.0`},
		{`SELECT w2.k, h.k, w2.b, h.b FROM h LEFT JOIN w2 ON w2.p = h.k ORDER BY h.k`, `1|1|1.0|1.0 2|1|2.0|1.0 3|2|3.0|2.0 4|2||2.0 5|2|2.5|2.0 6|3|4.0|3.0 |4|| |5||2.5 |6||4.0`},
		{`SELECT a.k, b.k, a.b, count(*) FROM w3 a JOIN w2 b ON a.p = b.p GROUP BY a.p ORDER BY a.p DESC`, `6|6|4.0|1 3|3|3.0|9 1|1|1.0|4`},
		{`SELECT v.z, w2.b FROM w2 LEFT JOIN vl v ON w2.k = v.k ORDER BY w2.p`, `1.0|1.0 2.0|2.0 3.0|3.0 | 2.5|2.5 4.0|4.0`},
		{`SELECT v.z, w3.b FROM w3 LEFT JOIN vl v ON w3.k = v.k ORDER BY w3.p DESC`, `4.0|4.0 3.0|3.0 | 2.5|2.5 1.0|1.0 2.0|2.0`},
		{`SELECT v.y, v.z, h.b FROM h LEFT JOIN vl v ON h.k = v.k ORDER BY h.k DESC`, `4|4.0|4.0 2.5|2.5|2.5 0|| 3|3.0|3.0 2|2.0|2.0 1|1.0|1.0`},
		{`SELECT v.y, v.z, h.b FROM h CROSS JOIN vl v ON h.k = v.k ORDER BY h.k`, `1|1.0|1.0 2|2.0|2.0 3|3.0|3.0 0|| 2.5|2.5|2.5 4|4.0|4.0`},
		{`SELECT v.y, v.z, h.b FROM h CROSS JOIN (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 10) v WHERE h.k = v.k ORDER BY h.k`, `1|1.0|1.0 2|2.0|2.0 3|3.0|3.0 0|| 2.5|2.5|2.5 4|4.0|4.0`},
		{`SELECT h.k, v.k FROM h CROSS JOIN vl v WHERE v.k < 3`, `1|1 1|2 2|1 2|2 3|1 3|2 4|1 4|2 5|1 5|2 6|1 6|2`},
		{`SELECT v.y, v.z, h.b FROM h LEFT JOIN vl v ON h.k = v.k ORDER BY h.p, h.k`, `1|1.0|1.0 2|2.0|2.0 3|3.0|3.0 0|| 2.5|2.5|2.5 4|4.0|4.0`},
		{`SELECT v.y, v.z, h.b FROM h LEFT JOIN vl v ON h.k = v.k WHERE h.p > 1 ORDER BY h.k`, `3|3.0|3.0 0|| 2.5|2.5|2.5 4|4.0|4.0`},
		{`SELECT DISTINCT v.y, v.z, h.b FROM h LEFT JOIN vl v ON h.k = v.k ORDER BY h.k`, `1|1.0|1.0 2|2.0|2.0 3|3.0|3.0 0|| 2.5|2.5|2.5 4|4.0|4.0`},
		{`SELECT v.y, v.z, h.b FROM h LEFT JOIN (SELECT k, max(b) y, b z FROM g GROUP BY k) v ON h.k = v.k ORDER BY h.k`, `1|1.0|1.0 2|2.0|2.0 3|3.0|3.0 || 2.5|2.5|2.5 4|4.0|4.0`},
		{`WITH c AS MATERIALIZED (SELECT k, coalesce(b,0) y, b z FROM g) SELECT c.y, c.z, h.b FROM h LEFT JOIN c ON h.k = c.k ORDER BY h.k`, `1|1.0|1.0 2|2.0|2.0 3|3.0|3.0 0|| 2.5|2.5|2.5 4|4.0|4.0`},
		{`WITH c AS MATERIALIZED (SELECT k, coalesce(b,0) y, b z FROM g) SELECT c.y, c.z, h.b FROM h CROSS JOIN c ON h.k = c.k ORDER BY h.k`, `1|1.0|1.0 2|2.0|2.0 3|3.0|3.0 0|| 2.5|2.5|2.5 4|4.0|4.0`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 9) SELECT c.y, c.z, h.b, c2.z FROM h LEFT JOIN c ON h.k = c.k LEFT JOIN c c2 ON c2.k = h.k ORDER BY h.k`, `1|1.0|1.0|1.0 2|2.0|2.0|2.0 3|3.0|3.0|3.0 0||| 2.5|2.5|2.5|2.5 4|4.0|4.0|4.0`},
		{`SELECT v.y, v.z, h.b, g.b FROM h LEFT JOIN vl v ON h.k = v.k JOIN g ON g.k = h.k ORDER BY g.k`, `1|1.0|1.0|1.0 2|2.0|2.0|2.0 3|3.0|3.0|3.0 0||| 2.5|2.5|2.5|2.5 4|4.0|4.0|4.0`},
		{`SELECT h.k, h.b, g.b FROM g RIGHT JOIN h USING (k) WHERE g.p > 1 ORDER BY h.p`, `3|3.0|3.0 4|| 5|2.5|2.5 6|4.0|4.0`},
		{`SELECT h.p, h.b, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY h.p ORDER BY h.p DESC`, `3|4.0|1 2|2.5|3 1|2.0|2`},
		{`SELECT k, h.b, g.b, count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY k`, `1|1.0|1.0|1 2|2.0|2.0|1 3|3.0|3.0|1 4|||1 5|2.5|2.5|1 6|4.0|4.0|1`},
		{`SELECT coalesce(h.b,0), count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY h.k`, `1.0|1 2.0|1 3.0|1 0|1 2.5|1 4.0|1`},
		{`SELECT coalesce(h.b,0), count(*) FROM g RIGHT JOIN h USING (k) WHERE g.p > 0 GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT g.k, h.b, group_concat(h.k) FROM g RIGHT JOIN h ON g.p = h.p WHERE g.p > 0 GROUP BY g.k`, `1|1.0|1,2 2|1.0|1,2 3|3.0|3,4,5 4|3.0|3,4,5 5|3.0|3,4,5 6|4.0|6`},
		{`SELECT h.k, g.k, w.k FROM w3 w LEFT JOIN g ON w.k = g.k + 3 RIGHT JOIN h ON g.p = h.p WHERE w.p > 1`, `1|1|4 2|1|4 1|2|5 2|2|5 3|3|6 4|3|6 5|3|6`},
		{`SELECT h.k, v.k, v.y, count(*) FROM h RIGHT JOIN vl v ON v.p = h.p WHERE h.p > 1 GROUP BY v.y`, `3|4|0|3 3|5|2.5|3 3|3|3|3 6|6|4|1`},
		{`SELECT h.b, g.k FROM g RIGHT JOIN h ON g.k = h.k + 2 WHERE g.k IS NOT 4`, `1.0|3 3.0|5 |6 2.5| 4.0|`},
		{`SELECT h.b, g.k FROM g RIGHT JOIN h ON g.k = h.k + 2 WHERE g.k = 4 OR h.k = 1`, `1.0|3 2.0|4`},
		{`SELECT h.b, g.k FROM g RIGHT JOIN h ON g.k = h.k + 2 WHERE coalesce(g.k, 1) > 0`, `1.0|3 2.0|4 3.0|5 |6 2.5| 4.0|`},
		{`SELECT h.b, count(*) FROM g RIGHT JOIN h ON g.k = h.k + 2 WHERE g.k BETWEEN 3 AND 5 GROUP BY h.b`, `1.0|1 2.0|1 3.0|1`},
		{`SELECT count(*), h.b FROM g RIGHT JOIN h ON g.p = h.p WHERE g.p > 0`, `14|1.0`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) WHERE g.b > 1 GROUP BY b`, `2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) WHERE b > 1 OR g.p > 1 GROUP BY b`, `2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) WHERE b > 1 AND g.p > 1 GROUP BY b`, `2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) WHERE b > 1 GROUP BY b ORDER BY b DESC`, `4.0|1 3.0|1 2.5|1 2.0|1`},
		{`SELECT b, sum(b) FROM g RIGHT JOIN h USING (b) WHERE b >= 1 GROUP BY b`, `1.0|1.0 2.0|2.0 2.5|2.5 3.0|3.0 4.0|4.0`},
		{`SELECT b+0, count(*) FROM g RIGHT JOIN h USING (b) WHERE b > 1 GROUP BY b`, `2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT coalesce(b,0), count(*) FROM g RIGHT JOIN h USING (b) WHERE b > 1 GROUP BY 1`, `2|1 2.5|1 3|1 4|1`},
		{`SELECT b, count(*) FROM g NATURAL RIGHT JOIN h WHERE b > 1 GROUP BY b`, `2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT k, h.b, g.b, count(*) FROM g RIGHT JOIN h USING (k) WHERE k > 1 GROUP BY k`, `2|2.0|2.0|1 3|3.0|3.0|1 4|||1 5|2.5|2.5|1 6|4.0|4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) RIGHT JOIN w2 USING (b) WHERE b > 1 GROUP BY b`, `2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) JOIN w3 USING (b) WHERE b > 1 GROUP BY b`, `2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) WHERE b > (SELECT 1) GROUP BY b`, `2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) WHERE g.k IN (SELECT k FROM w3) GROUP BY b`, `1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g FULL JOIN h USING (b) WHERE b > 1 GROUP BY b`, `2|1 2.5|1 3|1 4|1`},
	}, []string{
		`SELECT p, k, b FROM w7 GROUP BY p`,
	})
}
