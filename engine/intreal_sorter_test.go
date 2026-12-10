package engine

import (
	"errors"
	"path/filepath"
	"testing"
)

type intRealCase struct{ q, want string }

// TestIntRealWithoutSorter holds a REAL VIRTUAL generated column's integral
// value (MEM_IntReal), which only a record stores as an integer, to C's
// answers where C codes no sorter, or another one, than this engine does.
// Measured against C SQLite 3.53.2:
//
//   - an ORDER BY the loop satisfies: a join's path, a GROUP BY whose groups
//     arrive in that order, a DISTINCT C rewrites into such a GROUP BY, a
//     view under a written subquery that C flattens onto the rowid, and a
//     compound's arm of these shapes;
//   - a subquery's ORDER BY that C moves onto the parent, which evaluates
//     the result ahead of the sorter, or deletes beside a join or under the
//     parent's own ORDER BY;
//   - a GROUP BY over a subquery C does not flatten, whose sorter record
//     hands the columns back as integers, a REAL one as a REAL.
//
// Each query runs on the file and in a session over it, with the JIT and
// without.
func TestIntRealWithoutSorter(t *testing.T) {
	setup := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
	}
	intRealAnswers(t, setup, []intRealCase{
		{`SELECT DISTINCT k, coalesce(b,0) y FROM g ORDER BY 1, 2`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT k, max(b) FROM g GROUP BY k ORDER BY 1`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT g.k, coalesce(g.b,0) FROM g JOIN g g2 USING (k) ORDER BY 1, 2`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT k, y FROM (SELECT k, y FROM v) ORDER BY 1, 2`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT k, y FROM v UNION SELECT k+10, y FROM v`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0 11|1 12|2 13|3 14|0 15|2.5 16|4`},
		{`SELECT y/2, z FROM (SELECT k, y, x z FROM v ORDER BY k+10)`, `0.5|1 1.0|2 1.5|3 0| 1.25|2.5 2.0|4`},
		{`SELECT g0.k, y/2, z FROM g g0 JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) USING (k)`, `1|0.5|1.0 2|1.0|2.0 3|1.5|3.0 4|0| 5|1.25|2.5 6|2.0|4.0`},
		{`SELECT quote(v.y/2) || '/' || quote(v.z) FROM (SELECT k, p, coalesce(b,0) y, b z FROM g LIMIT 10) v GROUP BY p`, `0/1.0 1/3.0 2/4.0`},
		{`SELECT k, coalesce(b,0) FROM g ORDER BY 1, 2`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, coalesce(b,0) y FROM g ORDER BY 1`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT DISTINCT coalesce(b,0) y FROM g ORDER BY 1`, `0 1 2 2.5 3 4`},
		{`SELECT DISTINCT k, b FROM g ORDER BY k DESC`, `6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT DISTINCT p, coalesce(b,0) FROM g ORDER BY 1, 2`, `1|1 1|2 2|0 2|2.5 2|3 3|4`},
		{`SELECT DISTINCT k, b FROM g`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT DISTINCT b FROM g`, `1.0 2.0 3.0  2.5 4.0`},
		{`SELECT DISTINCT k, b FROM g ORDER BY b`, `4| 1|1 2|2 5|2.5 3|3 6|4`},
		{`SELECT DISTINCT k, b FROM g ORDER BY p, k`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`SELECT DISTINCT k, b FROM g WHERE k > 1 ORDER BY k LIMIT 3`, `2|2.0 3|3.0 4|`},
		{`SELECT k, max(b) FROM g GROUP BY k`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT k, max(b) FROM g GROUP BY k ORDER BY 1 DESC`, `6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT p, max(b) FROM g GROUP BY p ORDER BY 1`, `1|2.0 2|3.0 3|4.0`},
		{`SELECT k, b FROM g GROUP BY k ORDER BY 1`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT k, coalesce(b,0) FROM g GROUP BY k ORDER BY 2`, `4|0 1|1 2|2 5|2.5 3|3 6|4`},
		{`SELECT k, coalesce(b,0), count(*) FROM g GROUP BY k ORDER BY k`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT k, b FROM g GROUP BY k HAVING count(*) > 0 ORDER BY k`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT k, max(b), min(b) FROM g GROUP BY k ORDER BY max(b)`, `4|| 1|1|1 2|2|2 5|2.5|2.5 3|3|3 6|4|4`},
		{`SELECT k, b FROM g GROUP BY k ORDER BY p`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`SELECT g.k, coalesce(g.b,0) FROM g JOIN g g2 USING (k) ORDER BY 1`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT g.k, coalesce(g.b,0) FROM g JOIN g g2 USING (k) ORDER BY g2.k`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT g.k, g.b FROM g, g g2 WHERE g2.k=g.k ORDER BY g.k DESC`, `6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT g.k, g.b FROM g CROSS JOIN g g2 WHERE g2.k < 3 ORDER BY g.k, g2.k`, `1|1.0 1|1.0 2|2.0 2|2.0 3|3.0 3|3.0 4| 4| 5|2.5 5|2.5 6|4.0 6|4.0`},
		{`SELECT g.k, g.b, g2.b FROM g LEFT JOIN g g2 ON g2.k=g.a ORDER BY g.k`, `1|1.0|1.0 2|2.0|2.0 3|3.0|3.0 4|| 5|2.5| 6|4.0|`},
		{`SELECT g.k, g.b FROM g JOIN g g2 USING (k) ORDER BY g.b`, `4| 1|1 2|2 5|2.5 3|3 6|4`},
		{`SELECT g.k, g.b FROM g JOIN g g2 USING (k) ORDER BY g.p, g.k`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`SELECT g.k, g2.b FROM g JOIN g g2 ON g2.k = g.p ORDER BY g.k`, `1|1.0 2|1.0 3|2.0 4|2.0 5|2.0 6|3.0`},
		{`SELECT g.k, g2.b FROM g JOIN g g2 ON g2.k = g.p ORDER BY g2.k`, `1|1 2|1 3|2 4|2 5|2 6|3`},
		{`SELECT k, y FROM (SELECT k, y FROM v) ORDER BY 1`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT k, y FROM v ORDER BY 1, 2`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT k, y FROM (SELECT k, y FROM v) ORDER BY 1 DESC`, `6|4.0 5|2.5 4|0 3|3.0 2|2.0 1|1.0`},
		{`SELECT k, y FROM (SELECT k, y FROM v) ORDER BY 2`, `4|0 1|1 2|2 5|2.5 3|3 6|4`},
		{`SELECT k, x FROM (SELECT * FROM v) ORDER BY k, x`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT k, y FROM (SELECT k, y FROM v WHERE k > 2) ORDER BY 1, 2`, `3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT k, y FROM v UNION SELECT k+10, y FROM v ORDER BY 1`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0 11|1 12|2 13|3 14|0 15|2.5 16|4`},
		{`SELECT k, x FROM v INTERSECT SELECT k, x FROM v`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT k, y FROM v EXCEPT SELECT k+10, y FROM v`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT DISTINCT k, y FROM v UNION ALL SELECT k, y FROM v`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0 1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT k, max(x) FROM v GROUP BY k UNION ALL SELECT k, y FROM v ORDER BY 1, 2`, `1|1 1|1.0 2|2 2|2.0 3|3 3|3.0 4| 4|0 5|2.5 5|2.5 6|4 6|4.0`},
		{`SELECT k, y FROM (SELECT k, y FROM v) UNION SELECT k+10, y FROM v`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0 11|1 12|2 13|3 14|0 15|2.5 16|4`},
		{`SELECT quote(v.y/2), quote(v.z) FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v GROUP BY p`, `0|1.0 1|3.0 2|4.0`},
		{`SELECT p, sum(y/2), max(z), min(y) FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v GROUP BY p`, `1|1|2.0|1 2|2.25|3.0|0 3|2|4.0|4`},
		{`SELECT p, (SELECT quote(v.y/2)||'/'||quote(v.z)) FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v GROUP BY p`, `1|0/1.0 2|1/3.0 3|2/4.0`},
		{`SELECT sum(y/2), max(y) FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v`, `6.25|4.0`},
		{`SELECT k, y/2, z FROM (SELECT k,p,coalesce(b,0) y,b z FROM g ORDER BY k LIMIT 10) v GROUP BY k`, `1|0.5|1.0 2|1.0|2.0 3|1.5|3.0 4|0| 5|1.25|2.5 6|2.0|4.0`},
		{`SELECT p, y/2 FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v WHERE p = 1 GROUP BY p`, `1|0.5`},
		{`SELECT DISTINCT y/2, z FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v`, `0.5|1.0 1.0|2.0 1.5|3.0 0| 1.25|2.5 2.0|4.0`},
		{`SELECT y/2, z FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v ORDER BY p`, `0.5|1 1.0|2 1.5|3 0| 1.25|2.5 2.0|4`},
		{`SELECT p, y/2 FROM (SELECT DISTINCT k,p,coalesce(b,0) y FROM g) v GROUP BY p`, `1|0 2|1 3|2`},
		{`WITH c AS (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) SELECT p, y/2, z FROM c GROUP BY p`, `1|0|1.0 2|1|3.0 3|2|4.0`},
		{`SELECT p, group_concat(y/2), group_concat(z) FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v GROUP BY p`, `1|0,1|1.0,2.0 2|1,0,1.25|3.0,2.5 3|2|4.0`},
		{`SELECT p, y/2, z FROM (SELECT k,p,coalesce(b,0) y,b z FROM g) v GROUP BY p`, `1|0.5|1.0 2|1.5|3.0 3|2.0|4.0`},
		{`SELECT p, total(y), y FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v GROUP BY p HAVING y/2 >= 0`, `1|3.0|1 2|5.5|3 3|4.0|4`},
		{`SELECT y/2, z FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `0.5|1 1.0|2 1.5|3 0| 1.25|2.5 2.0|4`},
		{`SELECT y/2, z FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k DESC)`, `2.0|4.0 1.25|2.5 0| 1.5|3.0 1.0|2.0 0.5|1.0`},
		{`SELECT y/2, z FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY p, k) ORDER BY k`, `0.5|1.0 1.0|2.0 1.5|3.0 0| 1.25|2.5 2.0|4.0`},
		{`SELECT g0.k, y/2, z FROM g g0 JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k DESC) s ON s.k=g0.k`, `1|0.5|1.0 2|1.0|2.0 3|1.5|3.0 4|0| 5|1.25|2.5 6|2.0|4.0`},
		{`SELECT g0.k, y/2, z FROM g g0, (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10 LIMIT 3) s WHERE s.k=g0.k`, `1|0|1.0 2|1|2.0 3|1|3.0`},
		{`SELECT g0.k, y/2, z FROM g g0 LEFT JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) s USING (k)`, `1|0.5|1.0 2|1.0|2.0 3|1.5|3.0 4|0| 5|1.25|2.5 6|2.0|4.0`},
		{`SELECT y/2, z FROM (SELECT k, y, x z FROM v ORDER BY p DESC, k)`, `2.0|4 1.5|3 0| 1.25|2.5 0.5|1 1.0|2`},
		{`SELECT count(*), max(y/2), min(z) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `6|2|1.0`},
		{`SELECT sum(y/2) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `5.25`},
		{`SELECT y/2, z FROM (SELECT k, y, x z FROM v ORDER BY k+10) ORDER BY 1`, `0| 0.5|1 1.0|2 1.25|2.5 1.5|3 2.0|4`},
		{`SELECT y/2 FROM (SELECT DISTINCT k, y FROM v ORDER BY k+10) JOIN g USING (k)`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT DISTINCT k, b FROM g WHERE k = 1 ORDER BY 1, 2`, `1|1`},
		{`SELECT k, (SELECT b FROM g WHERE k=1) FROM g GROUP BY k ORDER BY k`, `1|1.0 2|1.0 3|1.0 4|1.0 5|1.0 6|1.0`},
		{`SELECT DISTINCT g.k, g2.b FROM g JOIN g g2 USING (k) ORDER BY 1, 2`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT g.k, max(g2.b) FROM g JOIN g g2 USING (k) GROUP BY g.k ORDER BY g.k`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT g.k, g2.b FROM g LEFT JOIN g g2 USING (k) ORDER BY g.k DESC`, `6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT g.k, g2.b FROM g RIGHT JOIN g g2 USING (k) ORDER BY g2.k`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`SELECT k, b FROM g ORDER BY k LIMIT 3`, `1|1.0 2|2.0 3|3.0`},
		{`SELECT k, x FROM (SELECT * FROM (SELECT * FROM v)) ORDER BY k`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`WITH v AS (SELECT k, a x, a y, p FROM g) SELECT k, y FROM (SELECT k, y FROM v) ORDER BY 1, 2`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`SELECT k, y FROM v UNION ALL SELECT k, y FROM v ORDER BY 2, 1`, `4|0 4|0 1|1 1|1 2|2 2|2 5|2.5 5|2.5 3|3 3|3 6|4 6|4`},
		{`SELECT k, x FROM v EXCEPT SELECT k, x FROM v WHERE k > 3 ORDER BY 1 DESC`, `3|3.0 2|2.0 1|1.0`},
		{`SELECT DISTINCT k, b FROM g ORDER BY 1, 2 LIMIT 2 OFFSET 1`, `2|2.0 3|3.0`},
		{`SELECT k, y FROM (SELECT k, y FROM v LIMIT 4) ORDER BY 1`, `1|1.0 2|2.0 3|3.0 4|0`},
		{`SELECT * FROM (SELECT DISTINCT k, y FROM v ORDER BY 1, 2)`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT y/2 FROM (SELECT DISTINCT k, y FROM v ORDER BY 1, 2)`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT k, max(b) OVER () FROM g GROUP BY k ORDER BY k`, `1|4 2|4 3|4 4|4 5|4 6|4`},
		{`SELECT k, b FROM g GROUP BY k HAVING max(a) > 1 ORDER BY k DESC`, `6|4.0 5|2.5 3|3.0 2|2.0`},
		{`SELECT DISTINCT b, k FROM g ORDER BY 1, 2`, `|4 1|1 2|2 2.5|5 3|3 4|6`},
		{`SELECT DISTINCT k, b FROM g ORDER BY 2, 1`, `4| 1|1 2|2 5|2.5 3|3 6|4`},
		{`SELECT k, y FROM (SELECT k, y FROM v ORDER BY 2) ORDER BY 1`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT (SELECT y FROM (SELECT k, y FROM v) ORDER BY k LIMIT 1), k FROM g ORDER BY k`, `1.0|1 1.0|2 1.0|3 1.0|4 1.0|5 1.0|6`},
		{`SELECT k, y FROM (SELECT k, y FROM main.v) ORDER BY 1, 2`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT b, count(*) FROM g GROUP BY b ORDER BY b`, `|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT coalesce(b,0) c, count(*) FROM g GROUP BY 1 ORDER BY 1`, `0|1 1|1 2|1 2.5|1 3|1 4|1`},
		{`SELECT g.k, s.m, s.m/2 FROM g JOIN (SELECT p, max(coalesce(b,0)) m FROM g GROUP BY p ORDER BY p) s ON s.p = g.k`, `1|2.0|1.0 2|3.0|1.5 3|4.0|2.0`},
		{`SELECT g.k, s.m, s.m/2 FROM g JOIN (SELECT p, coalesce(b,0) m FROM g GROUP BY p ORDER BY 2) s ON s.p = g.k`, `1|1.0|0.5 2|3.0|1.5 3|4.0|2.0`},
		{`SELECT s.m, s.m/2 FROM (SELECT p, coalesce(b,0) m FROM g GROUP BY p ORDER BY 2) s ORDER BY p`, `1.0|0.5 3.0|1.5 4.0|2.0`},
		{`SELECT k, y/2 FROM (SELECT k, y FROM v ORDER BY p) s ORDER BY k DESC`, `6|2.0 5|1.25 4|0 3|1.5 2|1.0 1|0.5`},
		{`SELECT k, y/2 FROM (SELECT DISTINCT k, y FROM v ORDER BY p) s ORDER BY k DESC`, `6|2.0 5|1.25 4|0 3|1.5 2|1.0 1|0.5`},
		{`SELECT g0.k, s.y/2 FROM g g0 JOIN (SELECT DISTINCT k, coalesce(b,0) y FROM g ORDER BY k+10) s USING (k)`, `1|0.5 2|1.0 3|1.5 4|0 5|1.25 6|2.0`},
		{`SELECT g0.k, s.y/2 FROM g g0 CROSS JOIN (SELECT k, coalesce(b,0) y FROM g ORDER BY k+10) s WHERE s.k = g0.k`, `1|0.5 2|1.0 3|1.5 4|0 5|1.25 6|2.0`},
		{`SELECT DISTINCT k, b FROM g ORDER BY 1 DESC, 2`, `6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT DISTINCT g.k, g.b FROM g, g g2 WHERE g2.k = g.k ORDER BY 1 DESC, 2 DESC`, `6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT k, b FROM g GROUP BY k ORDER BY k NULLS LAST`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`SELECT p, y/2, z FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v GROUP BY p ORDER BY p DESC`, `3|2|4.0 2|1|3.0 1|0|1.0`},
		{`SELECT p, y/2, z FROM (SELECT k,p,coalesce(b,0) y,b z FROM g ORDER BY p LIMIT 10) v GROUP BY p`, `1|0|1.0 2|1|3.0 3|2|4.0`},
		{`SELECT z, z/2, count(*) FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v GROUP BY z`, `||1 1.0|0.5|1 2.0|1.0|1 2.5|1.25|1 3.0|1.5|1 4.0|2.0|1`},
		{`SELECT b, b/2, count(*) FROM g GROUP BY b`, `||1 1.0|0.5|1 2.0|1.0|1 2.5|1.25|1 3.0|1.5|1 4.0|2.0|1`},
		{`SELECT y+0, count(*) FROM (SELECT k,p,coalesce(b,0) y,b z FROM g LIMIT 10) v GROUP BY y+0`, `0|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT DISTINCT p, b FROM g ORDER BY 1, 2`, `1|1.0 1|2.0 2| 2|2.5 2|3.0 3|4.0`},
		{`SELECT DISTINCT p, coalesce(b,0) FROM g ORDER BY 1, 2`, `1|1 1|2 2|0 2|2.5 2|3 3|4`},
		{`SELECT DISTINCT p, b, coalesce(b,0), b/2 FROM g ORDER BY 1, 2, 3, 4`, `1|1.0|1|0.5 1|2.0|2|1.0 2||0| 2|2.5|2.5|1.25 2|3.0|3|1.5 3|4.0|4|2.0`},
		{`SELECT DISTINCT b FROM g ORDER BY 1`, ` 1.0 2.0 2.5 3.0 4.0`},
		{`SELECT DISTINCT g.p, g2.b FROM g JOIN g g2 USING (k) ORDER BY 1, 2`, `1|1.0 1|2.0 2| 2|2.5 2|3.0 3|4.0`},
		{`SELECT DISTINCT p, x, y FROM v ORDER BY 1, 2, 3`, `1|1.0|1 1|2.0|2 2||0 2|2.5|2.5 2|3.0|3 3|4.0|4`},
		{`SELECT DISTINCT p, +b FROM g ORDER BY 1, 2`, `1|1 1|2 2| 2|2.5 2|3 3|4`},
		{`SELECT DISTINCT p, b COLLATE nocase FROM g ORDER BY 1, 2`, `1|1.0 1|2.0 2| 2|2.5 2|3.0 3|4.0`},
		{`SELECT * FROM (SELECT a y FROM g LIMIT 2) UNION ALL SELECT p FROM g ORDER BY 1 DESC`, `3 2 2 2 2 1 1 1`},
		{`SELECT s.y/2, t.y/2 FROM (SELECT k, y FROM v ORDER BY k+10) s JOIN (SELECT k, y FROM v ORDER BY k+1) t USING (k)`, `0.5|0.5 1.0|1.0 1.5|1.5 0|0 1.25|1.25 2.0|2.0`},
		{`SELECT k, y FROM (SELECT k, y FROM v) s JOIN g USING (k) ORDER BY 1`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
	}, nil)
	// An index that delivers the ORDER BY or the groups.
	intRealAnswers(t, append(setup,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`CREATE INDEX hp ON h(p)`,
		`INSERT INTO h(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
	), []intRealCase{
		{`SELECT k, coalesce(b,0) FROM h ORDER BY p`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT DISTINCT p, coalesce(b,0) FROM h ORDER BY 1, 2`, `1|1 1|2 2|0 2|2.5 2|3 3|4`},
		{`SELECT p, max(b), coalesce(b,0) FROM h GROUP BY p ORDER BY p`, `1|2.0|2.0 2|3.0|3.0 3|4.0|4.0`},
		{`SELECT p, max(b), coalesce(b,0) FROM h GROUP BY p ORDER BY p DESC`, `3|4.0|4.0 2|3.0|3.0 1|2.0|2.0`},
		{`SELECT DISTINCT k, b FROM h ORDER BY 1 DESC, 2 DESC`, `6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT h.p, g.b FROM h JOIN g USING (k) ORDER BY h.p`, `1|1.0 1|2.0 2|3.0 2| 2|2.5 3|4.0`},
		{`SELECT g.k, h.b FROM g JOIN h ON h.p = g.k ORDER BY g.k`, `1|1.0 1|2.0 2|3.0 2| 2|2.5 3|4.0`},
		{`SELECT g.k, h.b FROM g JOIN h ON h.p = g.k ORDER BY g.k, h.k`, `1|1.0 1|2.0 2|3.0 2| 2|2.5 3|4.0`},
		{`SELECT b, coalesce(b,0), (SELECT b FROM g WHERE k=2) FROM h GROUP BY p ORDER BY p`, `1.0|1.0|2.0 3.0|3.0|2.0 4.0|4.0|2.0`},
		{`SELECT k, (SELECT quote(coalesce(b,0)) FROM g g2 WHERE g2.k >= g.k ORDER BY g2.k LIMIT 1) FROM g GROUP BY k`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT max(a), (SELECT quote(coalesce(b,0)) FROM g g2 ORDER BY g2.k LIMIT 1) FROM g`, `4|1.0`},
		{`SELECT k, (SELECT group_concat(quote(c)) FROM (SELECT coalesce(b,0) c FROM g g2 WHERE g2.k <= g.k ORDER BY g2.k)) FROM g`, `1|1.0 2|1.0,2.0 3|1.0,2.0,3.0 4|1.0,2.0,3.0,0 5|1.0,2.0,3.0,0,2.5 6|1.0,2.0,3.0,0,2.5,4.0`},
		{`SELECT count(*) FROM g HAVING (SELECT coalesce(b,0) FROM g g2 ORDER BY g2.k LIMIT 1) IS NOT NULL`, `6`},
		{`SELECT k, (SELECT quote(coalesce(g2.b,0)) FROM g g2, g g3 WHERE g3.k = g2.k AND g2.k >= g.k ORDER BY g2.k LIMIT 1) FROM g`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`WITH v AS (SELECT k, a x, a y, p FROM g) SELECT * FROM (SELECT k, y FROM (SELECT k, y FROM v) ORDER BY 1, 2)`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`WITH w AS (SELECT 1) SELECT k, y FROM (SELECT k, y FROM v) ORDER BY 1, 2`, `1|1.0 2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT k, y FROM (SELECT k, y FROM (WITH v AS (SELECT k, a y FROM g) SELECT k, y FROM v)) ORDER BY 1, 2`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`SELECT DISTINCT p, k, b FROM h ORDER BY 1 DESC, 2, 3`, `3|6|4 2|3|3 2|4| 2|5|2.5 1|1|1 1|2|2`},
		{`SELECT DISTINCT p, k, b FROM h ORDER BY 1 DESC, 2 DESC, 3 DESC`, `3|6|4 2|5|2.5 2|4| 2|3|3 1|2|2 1|1|1`},
		{`SELECT DISTINCT k, b FROM g ORDER BY 1 DESC, 2`, `6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT g.k, max(g.b) FROM g JOIN g g2 USING (k) GROUP BY g.k ORDER BY 1 DESC`, `6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT g.k, coalesce(g.b,0), count(*) FROM g JOIN g g2 USING (k) GROUP BY g.k ORDER BY g.k`, `1|1.0|1 2|2.0|1 3|3.0|1 4|0|1 5|2.5|1 6|4.0|1`},
		{`SELECT g.k, g2.b FROM g RIGHT JOIN g g2 USING (k) ORDER BY g2.k`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`SELECT g2.k, g2.b FROM g RIGHT JOIN g g2 ON g2.k = g.k ORDER BY g.k`, `1|1 2|2 3|3 4| 5|2.5 6|4`},
		{`SELECT DISTINCT p, k, b FROM h ORDER BY 1, 2, 3`, `1|1|1 1|2|2 2|3|3 2|4| 2|5|2.5 3|6|4`},
		{`SELECT DISTINCT p, k, b FROM h WHERE p > 0 ORDER BY 1, 2, 3`, `1|1|1.0 1|2|2.0 2|3|3.0 2|4| 2|5|2.5 3|6|4.0`},
		{`SELECT DISTINCT p, k, b FROM h WHERE p > 0 ORDER BY 1 DESC, 2, 3`, `3|6|4 2|3|3 2|4| 2|5|2.5 1|1|1 1|2|2`},
		{`SELECT DISTINCT p, k, b FROM h WHERE p > 0 ORDER BY 1 DESC, 2 DESC, 3 DESC`, `3|6|4.0 2|5|2.5 2|4| 2|3|3.0 1|2|2.0 1|1|1.0`},
		{`SELECT DISTINCT p, b FROM h INDEXED BY hp ORDER BY 1, 2`, `1|1.0 1|2.0 2| 2|2.5 2|3.0 3|4.0`},
		{`SELECT DISTINCT p, k, b FROM h INDEXED BY hp ORDER BY 1, 2, 3`, `1|1|1.0 1|2|2.0 2|3|3.0 2|4| 2|5|2.5 3|6|4.0`},
		{`SELECT DISTINCT p, k, b FROM h INDEXED BY hp ORDER BY 1 DESC, 2, 3`, `3|6|4.0 2|3|3.0 2|4| 2|5|2.5 1|1|1.0 1|2|2.0`},
	}, nil)
}

func intRealAnswers(t *testing.T, setup []string, answers []intRealCase, declines []string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.musq")
	buildDB(t, path, setup...)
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
	query := map[string]func(string) ([][]Value, error){
		"file": func(q string) ([][]Value, error) {
			_, rows, err := p.Query(q)
			return rows, err
		},
		"session": func(q string) ([][]Value, error) {
			_, rows, err := n.Query(q, nil)
			return rows, err
		},
	}
	saved := vmJITEnabled
	defer func() { vmJITEnabled = saved }()
	for _, jit := range []bool{true, false} {
		vmJITEnabled = jit
		for how, run := range query {
			for _, tc := range answers {
				rows, err := run(tc.q)
				if err != nil {
					t.Errorf("jit=%v %s %s: %v", jit, how, tc.q, err)
					continue
				}
				if got := renderShell(rows); got != tc.want {
					t.Errorf("jit=%v %s %s:\n got  %s\n want %s", jit, how, tc.q, got, tc.want)
				}
			}
			for _, q := range declines {
				if rows, err := run(q); !errors.Is(err, errVDBEUnsupported) {
					t.Errorf("jit=%v %s %s: got %v, %v; want a decline", jit, how, q, renderShell(rows), err)
				}
			}
		}
	}
}
