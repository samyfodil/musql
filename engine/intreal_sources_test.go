package engine

import "testing"

// TestIntRealOtherSources holds a REAL VIRTUAL generated column's integral
// value (MEM_IntReal), which only a record stores as an integer, to C's
// answers over four sources whose plan was not followed. Measured against C
// SQLite 3.53.2:
//
//   - a WITHOUT ROWID table: C's verdicts on its GROUP BY and ORDER BY are
//     taken from the planner (TestIntRealPlannedSources follows its loop);
//   - a RIGHT or FULL join under a GROUP BY, which C always sorts, and whose
//     USING column is the right-hand table's column where the last such
//     join is a RIGHT JOIN;
//   - a subquery C runs as a co-routine: the read of its REAL column makes
//     the value a REAL, so a sorter's record stores it as one;
//   - a subquery, view or CTE joined with USING or NATURAL, which C
//     flattens: so does this engine, which rewrites the join into ON terms
//     and the "*" and unqualified names into the columns C expands them to.
//
// Each query runs on the file and in a session over it, with the JIT and
// without.
func TestIntRealOtherSources(t *testing.T) {
	setup := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`CREATE INDEX hp ON h(p)`,
		`INSERT INTO h(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW vl AS SELECT k, p, coalesce(b,0) y, b z FROM g LIMIT 10`,
		`CREATE TABLE w(k INT PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT) WITHOUT ROWID`,
		`INSERT INTO w(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
	}
	intRealAnswers(t, setup, []intRealCase{
		{`SELECT coalesce(b,0) c, coalesce(b,0)/2, count(*) FROM w GROUP BY 1`, `0|0|1 1|0.5|1 2|1.0|1 2.5|1.25|1 3|1.5|1 4|2.0|1`},
		{`SELECT coalesce(b,0) c, count(*) FROM w GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT k, b FROM w WHERE k = 1 GROUP BY k ORDER BY k`, `1|1`},
		{`SELECT p, b, (SELECT b FROM w WHERE k=2) FROM w GROUP BY p ORDER BY p`, `1|1.0|2.0 2|3.0|2.0 3|4.0|2.0`},
		{`SELECT p, b, (SELECT b FROM g WHERE k=2) FROM w GROUP BY p ORDER BY p`, `1|1.0|2.0 2|3.0|2.0 3|4.0|2.0`},
		{`SELECT b, count(*) FROM w GROUP BY 1 ORDER BY 1`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT k, b FROM w WHERE k = 1 GROUP BY k`, `1|1.0`},
		{`SELECT k, b FROM w GROUP BY k ORDER BY k`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT coalesce(b,0) c, count(*) FROM w GROUP BY 1 ORDER BY 2`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT k, b FROM w ORDER BY k LIMIT 3`, `1|1.0 2|2.0 3|3.0`},
		{`SELECT k, b FROM w WHERE k = 1 ORDER BY k`, `1|1.0`},
		{`SELECT DISTINCT k, b FROM w ORDER BY k DESC`, `6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT DISTINCT k, coalesce(b,0) y FROM w ORDER BY 1`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, b FROM w ORDER BY 1 NULLS LAST`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT k, b FROM w UNION ALL SELECT k, b FROM w ORDER BY 1`, `1|1.0 1|1.0 2|2.0 2|2.0 3|3.0 3|3.0 4| 4| 5|2.5 5|2.5 6|4.0 6|4.0`},
		{`SELECT b, coalesce(b,0) FROM w ORDER BY p`, `1|1 2|2 3|3 |0 2.5|2.5 4|4`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) GROUP BY b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT h.b, count(*) FROM g RIGHT JOIN h USING (b) GROUP BY h.b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT g.b, count(*) FROM g RIGHT JOIN h USING (b) GROUP BY g.b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g NATURAL RIGHT JOIN h GROUP BY b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) GROUP BY 1`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) GROUP BY b ORDER BY b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) GROUP BY b ORDER BY 2, 1`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, max(h.b), max(g.b) FROM g RIGHT JOIN h USING (b) GROUP BY b`, `|| 1.0|1.0|1.0 2.0|2.0|2.0 2.5|2.5|2.5 3.0|3.0|3.0 4.0|4.0|4.0`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) GROUP BY b HAVING b > 1`, `2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b+0, count(*) FROM g RIGHT JOIN h USING (b) GROUP BY b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT coalesce(b,0), count(*) FROM g RIGHT JOIN h USING (b) GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT b, count(*) FROM g FULL JOIN h USING (b) GROUP BY b`, `|2 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT b, count(*) FROM g LEFT JOIN h USING (b) GROUP BY b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) FULL JOIN w USING (b) GROUP BY b`, `|2 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) LEFT JOIN w USING (b) GROUP BY b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN w USING (b) GROUP BY b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT b, count(*) FROM w RIGHT JOIN h USING (b) GROUP BY b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT coalesce(w.b,0), coalesce(g.b,0), count(*) FROM w RIGHT JOIN g USING (k) GROUP BY 1, 2`, `0|0|1 1|1|1 2|2|1 2.5|2.5|1 3|3|1 4|4|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN h USING (b) WHERE h.k > 1 GROUP BY b`, `|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT v.y, v.z, count(*) FROM vl v RIGHT JOIN g USING (k) GROUP BY 1, 2`, `0||1 1|1.0|1 2|2.0|1 2.5|2.5|1 3|3.0|1 4|4.0|1`},
		{`SELECT s.y, count(*) FROM (SELECT k, coalesce(b,0) y, b z FROM h) s FULL JOIN g USING (k) GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT s.y, s.z, g.b, count(*) FROM (SELECT k, coalesce(b,0) y, b z FROM h) s RIGHT JOIN g USING (k) GROUP BY 1, 2, 3`, `0|||1 1|1.0|1.0|1 2|2.0|2.0|1 2.5|2.5|2.5|1 3|3.0|3.0|1 4|4.0|4.0|1`},
		{`SELECT v.y, v.z, h.b FROM h JOIN vl v ON h.k = v.k ORDER BY h.k`, `1|1.0|1 2|2.0|2 3|3.0|3 0|| 2.5|2.5|2.5 4|4.0|4`},
		{`SELECT v.y, v.z, h.b FROM h JOIN vl v ON h.k = v.k ORDER BY h.p, h.k`, `1|1.0|1 2|2.0|2 3|3.0|3 0|| 2.5|2.5|2.5 4|4.0|4`},
		{`SELECT v.y, v.z, h.b FROM h JOIN vl v ON h.k = v.k ORDER BY v.k DESC`, `4|4.0|4 2.5|2.5|2.5 0|| 3|3.0|3 2|2.0|2 1|1.0|1`},
		{`SELECT v.y, v.z, h.b FROM vl v JOIN h ON h.k = v.k ORDER BY v.p`, `1|1.0|1 2|2.0|2 3|3.0|3 0|| 2.5|2.5|2.5 4|4.0|4`},
		{`SELECT v.y, v.z, h.b FROM vl v LEFT JOIN h ON h.k = v.k ORDER BY h.p`, `1|1.0|1 2|2.0|2 3|3.0|3 0|| 2.5|2.5|2.5 4|4.0|4`},
		{`SELECT v.z, v.y, h.b, v.z FROM h JOIN vl v ON h.k = v.k ORDER BY v.z`, `|0|| 1.0|1|1|1.0 2.0|2|2|2.0 2.5|2.5|2.5|2.5 3.0|3|3|3.0 4.0|4|4|4.0`},
		{`SELECT DISTINCT v.y, v.z, h.b FROM h JOIN vl v ON h.k = v.k ORDER BY h.k`, `1|1.0|1 2|2.0|2 3|3.0|3 0|| 2.5|2.5|2.5 4|4.0|4`},
		{`SELECT v.y, v.z, w.b FROM w JOIN vl v ON w.k = v.k ORDER BY w.p`, `1|1.0|1 2|2.0|2 3|3.0|3 0|| 2.5|2.5|2.5 4|4.0|4`},
		{`SELECT v.y, v.z, h.b FROM h JOIN vl v ON h.k = v.k ORDER BY h.k LIMIT 3`, `1|1.0|1 2|2.0|2 3|3.0|3`},
		{`SELECT v.y, v.z, h.b FROM h JOIN (SELECT DISTINCT k, p, coalesce(b,0) y, b z FROM g) v ON h.k = v.k ORDER BY h.k`, `1|1.0|1 2|2.0|2 3|3.0|3 0|| 2.5|2.5|2.5 4|4.0|4`},
		{`SELECT v.y, v.z, h.b FROM h JOIN (SELECT k, p, coalesce(b,0) y, b z FROM g GROUP BY k) v ON h.k = v.k ORDER BY h.k`, `1|1.0|1 2|2.0|2 3|3.0|3 0|| 2.5|2.5|2.5 4|4.0|4`},
		{`SELECT v.y, v.z FROM vl v WHERE k > 0 ORDER BY p DESC`, `4|4.0 3|3.0 0| 2.5|2.5 1|1.0 2|2.0`},
		{`SELECT v.y, v.z+0, v.z FROM vl v WHERE k > 0 ORDER BY p DESC`, `4|4.0|4.0 3|3.0|3.0 0|| 2.5|2.5|2.5 1|1.0|1.0 2|2.0|2.0`},
		{`SELECT v.y, v.z FROM (SELECT DISTINCT k, p, coalesce(b,0) y, b z FROM g) v ORDER BY p DESC`, `4|4.0 3|3.0 0| 2.5|2.5 1|1.0 2|2.0`},
		{`SELECT v.y, v.z FROM (SELECT k, p, coalesce(b,0) y, b z FROM g UNION ALL SELECT k, p, coalesce(b,0) y, b z FROM g) v ORDER BY p DESC, k`, `4|4.0 4|4.0 3|3.0 3|3.0 0| 0| 2.5|2.5 2.5|2.5 1|1.0 1|1.0 2|2.0 2|2.0`},
		{`SELECT v.z, v.y FROM vl v WHERE k > 0 ORDER BY z`, `|0 1.0|1 2.0|2 2.5|2.5 3.0|3 4.0|4`},
		{`SELECT v.y, v.z, h.b FROM h JOIN vl v ON h.k = v.k`, `1.0|1.0|1.0 2.0|2.0|2.0 3.0|3.0|3.0 0|| 2.5|2.5|2.5 4.0|4.0|4.0`},
		{`SELECT v.y, v.z FROM vl v ORDER BY v.k DESC`, `4.0|4.0 2.5|2.5 0| 3.0|3.0 2.0|2.0 1.0|1.0`},
		{`SELECT v.z, count(*) OVER () FROM vl v WHERE k > 0 ORDER BY v.p DESC`, `4.0|6 3.0|6 |6 2.5|6 1.0|6 2.0|6`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y, count(*) FROM c c1 JOIN c c2 USING (k) GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT c1.y, count(*) FROM (SELECT k,p,coalesce(b,0) y,b z FROM g) c1 JOIN (SELECT k,p,coalesce(b,0) y,b z FROM g) c2 USING (k) GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y, count(*) FROM c c1 JOIN g c2 USING (k) GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y, count(*) FROM g c2 JOIN c c1 USING (k) GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y, c2.z, count(*) FROM c c1 JOIN c c2 USING (k) GROUP BY 1, 2`, `0||1 1|1.0|1 2|2.0|1 2.5|2.5|1 3|3.0|1 4|4.0|1`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y, c2.z FROM c c1 JOIN c c2 USING (k) ORDER BY c1.k`, `1.0|1.0 2.0|2.0 3.0|3.0 0| 2.5|2.5 4.0|4.0`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y, count(*) FROM c c1 JOIN c c2 USING (k) GROUP BY 1 ORDER BY 2, 1`, `0|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y+0, count(*) FROM c c1 JOIN c c2 USING (k) GROUP BY c1.y`, `0|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y, max(c2.y), max(c2.z), min(c1.z) FROM c c1 JOIN c c2 USING (k) GROUP BY 1`, `0|0|| 1|1.0|1.0|1.0 2|2.0|2.0|2.0 2.5|2.5|2.5|2.5 3|3.0|3.0|3.0 4|4.0|4.0|4.0`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y, count(*) FROM c c1 JOIN c c2 USING (k) GROUP BY 1 HAVING c1.y > 1`, `2|1 2.5|1 3|1 4|1`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM w) SELECT c1.y, count(*) FROM c c1 JOIN c c2 USING (k) GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT v.y, count(*) FROM (SELECT k, coalesce(b,0) y FROM g) v JOIN h USING (k) WHERE v.k = 1 GROUP BY 1`, `1.0|1`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) SELECT c1.y, count(*) FROM c c1 JOIN c c2 USING (k) GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT h.b, g.b, count(*) FROM g FULL JOIN h USING (b) GROUP BY h.b, g.b`, `||2 1.0|1.0|1 2.0|2.0|1 2.5|2.5|1 3.0|3.0|1 4.0|4.0|1`},
		{`SELECT b, count(*) FROM g RIGHT JOIN w USING (b) GROUP BY b ORDER BY b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT k, c1.p FROM c c1 JOIN c c2 USING (k) ORDER BY k`, `1|1 2|1 3|2 4|2 5|2 6|3`},
		{`WITH c AS (SELECT k, p FROM g) SELECT * FROM c c1 JOIN c c2 USING (k) ORDER BY 1`, `1|1|1 2|1|1 3|2|2 4|2|2 5|2|2 6|3|3`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.z, count(*) FROM c c1 JOIN c c2 USING (k) JOIN c c3 USING (k) GROUP BY 1`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT w.p, max(w.b), (SELECT b FROM g WHERE k=2) FROM g RIGHT JOIN w USING (k) GROUP BY w.p ORDER BY w.p`, `1|2.0|2.0 2|3.0|2.0 3|4.0|2.0`},
		{`SELECT w.p, max(w.b), (SELECT b FROM g WHERE k=2) FROM g RIGHT JOIN w USING (k) GROUP BY w.p ORDER BY w.p DESC`, `3|4.0|2.0 2|3.0|2.0 1|2.0|2.0`},
		{`SELECT w.p, max(w.b), (SELECT b FROM g WHERE k=2) FROM g RIGHT JOIN w USING (k) GROUP BY w.p ORDER BY 2`, `1|2.0|2 2|3.0|2 3|4.0|2`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y, count(*) FROM c c1 LEFT JOIN c c2 USING (k) GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT v.y, count(*) FROM h LEFT JOIN (SELECT k, coalesce(b,0) y FROM g) v USING (k) GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y, count(*) FROM c c1 JOIN c c2 USING (k) JOIN c c3 USING (k) GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g) SELECT c1.y, count(*) FROM c c1 JOIN c c2 USING (k) JOIN c c3 USING (k) GROUP BY 1 ORDER BY 2, 1`, `0|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT v.y, count(*) FROM (SELECT k, coalesce(b,0) y FROM g) v NATURAL JOIN (SELECT k FROM h) u GROUP BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT v.y, count(*) FROM (SELECT k, coalesce(b,0) y FROM g) v NATURAL JOIN (SELECT k FROM h) u GROUP BY 1 ORDER BY 2, 1`, `0|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT * FROM (SELECT k, coalesce(b,0) y FROM g) v NATURAL JOIN (SELECT k, p FROM h) u ORDER BY 1`, `1|1.0|1 2|2.0|1 3|3.0|2 4|0|2 5|2.5|2 6|4.0|3`},
	}, nil)
}
