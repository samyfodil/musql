package compat

import "testing"

// TestWindowIntRealColumnParity holds a window query's reads of a VIRTUAL
// generated column of REAL affinity, whose integral values are MEM_IntReal, to
// C's answers. The projection reads a column through the window sub-select's
// result column, with that column's affinity, so a REAL column is a REAL there
// (b/4 is 0.25, not 0), while a derived table's column that is not REAL (a
// coalesce() or "+" of it) reads back as the integer a record holds.
func TestWindowIntRealColumnParity(t *testing.T) {
	driverParity(t, "window-intreal", []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2)`,
		`CREATE VIEW v AS SELECT k, coalesce(b, 0) x, b y FROM g`,
		`SELECT b, b/4, typeof(b), count(*) OVER () FROM g ORDER BY k`,
		`SELECT k, typeof(b), quote(b), row_number() OVER (ORDER BY k) FROM g ORDER BY k`,
		`SELECT quote(coalesce(b, 0)), quote(+b), quote(b + 0), count(*) OVER () FROM g ORDER BY k`,
		`SELECT quote(b), row_number() OVER (ORDER BY k) FROM g ORDER BY b DESC`,
		`SELECT quote(b), quote(sum(a) OVER (PARTITION BY p ORDER BY k)) FROM g ORDER BY k`,
		`SELECT quote(b), (SELECT quote(b)), count(*) OVER () FROM g ORDER BY k`,
		`SELECT quote(x) FROM (SELECT k, b x, count(*) OVER () FROM g) ORDER BY k`,
		`SELECT quote(x), count(*) OVER () FROM (SELECT k, coalesce(b, 0) x FROM g) ORDER BY k`,
		`SELECT quote(x), count(*) OVER () FROM (SELECT k, b x FROM g) ORDER BY k`,
		`SELECT quote(x), count(*) OVER () FROM (SELECT k, +b x FROM g) ORDER BY k`,
		`SELECT quote(x), quote(y), count(*) OVER () FROM v ORDER BY k`,
		`WITH c AS (SELECT k, coalesce(b, 0) x FROM g) SELECT quote(x), count(*) OVER () FROM c ORDER BY k`,
		`WITH c AS MATERIALIZED (SELECT k, coalesce(b, 0) x FROM g) SELECT quote(x), count(*) OVER () FROM c ORDER BY k`,
		`SELECT quote(b), count(*) OVER () FROM g UNION ALL SELECT 9, 9`,
		`SELECT quote(sum(b)), count(*) OVER () FROM g`,
	})
}

// TestWindowIntRealOperandParity holds a window function's operands over such
// a column to C's answers: an operand reads as the integer the innermost
// window sub-select's buffer holds and as a REAL in any other, so lag(b) alone
// is 1 while max(b) OVER (ORDER BY k) beside a min(b) OVER () is 1.0
// (engine.TestWindowIntRealOperands).
func TestWindowIntRealOperandParity(t *testing.T) {
	driverParity(t, "window-intreal-operand", []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER ()) FROM g`,
		`SELECT quote(min(b) OVER ()), quote(max(b) OVER (ORDER BY k)) FROM g`,
		`SELECT quote(lead(b) OVER (ORDER BY k)), quote(lag(b + 0) OVER (ORDER BY k)) FROM g`,
		`SELECT group_concat(b) OVER (ORDER BY k), group_concat(b, '|') OVER (ORDER BY k ROWS 1 PRECEDING) FROM g`,
		`SELECT quote(b), quote(lag(b) OVER (ORDER BY k)) FROM g`,
		`SELECT quote(b), quote(row_number() OVER (PARTITION BY b)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER (ORDER BY g.k)), quote(sum(b) OVER (ORDER BY rowid)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER (ORDER BY k ROWS UNBOUNDED PRECEDING)) FROM g`,
		`SELECT quote(lag(a, 1, b) OVER (ORDER BY k)), quote(first_value(b) OVER (PARTITION BY p)) FROM g`,
		`SELECT quote(max(coalesce(b, a)) OVER (ORDER BY k)), quote(min(ifnull(b, 0)) OVER ()) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), json_group_array(b) OVER () FROM g`,
		`SELECT CASE WHEN quote(max(b) OVER (ORDER BY k)) LIKE quote(min(b) OVER ()) THEN 'eq' ELSE quote(max(b) OVER (ORDER BY k)) || '/' || quote(min(b) OVER ()) END FROM g`,
		`SELECT quote(max(y/2) OVER (ORDER BY k)) FROM v`,
	})
}

// TestWindowIntRealShapesParity holds such operands to C's answers across the
// places C evaluates them: the innermost window sub-select, which reads the
// FROM clause itself, and every other, which reads the buffer below. The
// shapes are a view or subquery C flattens, runs as a co-routine or
// materializes; a subquery in the operand; an enclosing query's column; an
// aggregate query; a join's merged column; and an ORDER BY term that stands
// for a result column, whose window C computes a second time one sub-select
// further in. The values run past the six bytes a MEM_IntReal holds and the
// 2^53 a REAL holds exactly (engine.TestWindowIntRealOperands).
func TestWindowIntRealShapesParity(t *testing.T) {
	driverParity(t, "window-intreal-shapes", []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3),(7,140737488355327,3),(8,140737488355328,3),(9,-140737488355328,4),(10,-140737488355329,4),(11,9007199254740993,4)`,
		`CREATE TABLE s(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) STORED, p INT)`,
		`INSERT INTO s(k,a,p) SELECT k,a,p FROM g`,
		`CREATE TABLE o(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL)`,
		`INSERT INTO o(k,a) VALUES (1,7),(2,NULL),(3,8)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`CREATE VIEW vd AS SELECT DISTINCT k, b x, coalesce(b,0) y, p FROM g`,
		`CREATE VIEW vg AS SELECT k, max(b) x, max(coalesce(b,0)) y, p FROM g GROUP BY k`,
		`SELECT quote(max(y/2) OVER (ORDER BY k)), quote(min(y) OVER ()) FROM v`,
		`SELECT quote(max(y/2) OVER (ORDER BY k)), count(*) OVER () FROM v`,
		`SELECT quote(max(y) OVER (ORDER BY k)) FROM v`,
		`SELECT quote(max(x) OVER (ORDER BY k)) FROM v`,
		`SELECT quote(max(x) OVER (ORDER BY k)), quote(min(x) OVER ()) FROM v`,
		`SELECT quote(max(y) OVER (ORDER BY k)), quote(min(y) OVER ()) FROM v`,
		`SELECT quote(min(y) OVER ()), quote(max(y) OVER (ORDER BY k)), quote(max(x/2) OVER (ORDER BY k)), quote(max(y/2) OVER (ORDER BY k)) FROM v`,
		`SELECT quote(lag(y) OVER (ORDER BY k)), quote(x), quote(y) FROM v`,
		`SELECT quote(lag(y) OVER (ORDER BY k)) FROM (SELECT k, coalesce(b,0) y FROM g)`,
		`SELECT quote(lag(y) OVER (ORDER BY k)), quote(min(y) OVER ()) FROM (SELECT k, coalesce(b,0) y FROM g)`,
		`SELECT quote(lag(y) OVER (ORDER BY k)), quote(min(y/2) OVER ()) FROM (SELECT k, b y FROM g)`,
		`SELECT quote(lag(y) OVER (ORDER BY k)), quote(min(y/2) OVER ()) FROM (SELECT k, b y FROM g LIMIT 10)`,
		`SELECT quote(lag(y) OVER (ORDER BY k)), quote(min(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 10)`,
		`SELECT quote(lag(y) OVER (ORDER BY k)), quote(min(y/2) OVER ()), quote(y) FROM (SELECT k, max(b) y FROM g GROUP BY k)`,
		`SELECT quote(lag(y) OVER (ORDER BY k)), quote(y) FROM (SELECT k, max(b) y FROM g GROUP BY k)`,
		`WITH c AS MATERIALIZED (SELECT k, coalesce(b, 0) y FROM g) SELECT quote(lag(y) OVER (ORDER BY k)), quote(min(y/2) OVER ()) FROM c`,
		`SELECT quote(lag((SELECT b FROM g g2 WHERE g2.k=g.k)) OVER (ORDER BY k)), quote(min(b) OVER ()) FROM g`,
		`SELECT quote(lag((SELECT b FROM g g2 WHERE g2.k=g.k)) OVER (ORDER BY k)) FROM g`,
		`SELECT quote(lag((SELECT g.b)) OVER (ORDER BY k)) FROM g`,
		`SELECT quote(lag((SELECT g.b)) OVER (ORDER BY k)), quote(min(b) OVER ()) FROM g`,
		`SELECT (SELECT quote(lag(g.b) OVER ()) FROM g g2 LIMIT 1) FROM g`,
		`SELECT (SELECT quote(max(g.b) OVER ()) || quote(min(g.b) OVER (ORDER BY k)) FROM g g2 LIMIT 1) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY abs(k))), quote(min(b) OVER (ORDER BY abs(k))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY abs(k))), quote(min(b) OVER (ORDER BY abs(p))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k ROWS 1.0 PRECEDING)), quote(min(b) OVER (ORDER BY k ROWS 1 PRECEDING)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING)), quote(min(b) OVER (ORDER BY k ROWS BETWEEN 1 PRECEDING AND 2 FOLLOWING)) FROM g`,
		`SELECT quote(max(b) OVER w), quote(min(b) OVER w), quote(lag(b) OVER w) FROM g WINDOW w AS (ORDER BY k)`,
		`SELECT quote(max(b) OVER (ORDER BY CASE WHEN k>2 THEN k END)), quote(min(b) OVER (ORDER BY CASE WHEN k>2 THEN k END)) FROM g`,
		`SELECT quote(b+0), quote(lag(b) OVER (ORDER BY k)), quote(sum(b) OVER ()) FROM g ORDER BY b`,
		`SELECT quote(lag(b) OVER (ORDER BY k)) FROM g GROUP BY k`,
		`SELECT quote(lag(b) OVER (ORDER BY k)), quote(b), quote(max(b)) FROM g GROUP BY k`,
		`SELECT quote(lag(b) OVER (ORDER BY k)), quote(first_value(b) OVER ()) FROM g GROUP BY p`,
		`SELECT DISTINCT quote(lag(b) OVER (ORDER BY k)), quote(first_value(b) OVER ()) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER ()), quote(lag(b) OVER ()) FROM s`,
		`SELECT quote(lag(g.b) OVER (ORDER BY g.k)), quote(min(s.b) OVER ()), quote(max(g.b) OVER (ORDER BY s.k)) FROM g JOIN s USING(k)`,
		`SELECT quote(lag(g.b) OVER (ORDER BY g.k)), quote(min(g.b) OVER ()) FROM s LEFT JOIN g ON g.k=s.k+1`,
		`SELECT quote(sum(b) OVER (ORDER BY k)), quote(total(b) OVER ()), quote(avg(b) OVER (ORDER BY k ROWS 1 PRECEDING)), quote(nth_value(b,2) OVER ()), quote(last_value(b) OVER (ORDER BY k)) FROM g`,
		`SELECT quote(max(b) FILTER (WHERE b > 1) OVER (ORDER BY k)), quote(min(b) FILTER (WHERE typeof(b)='real') OVER ()) FROM g`,
		`SELECT quote(max(b) OVER (PARTITION BY b)), quote(min(b) OVER (ORDER BY b)), quote(first_value(b) OVER (ORDER BY b RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING)) FROM g`,
		`SELECT typeof(lag(b) OVER (ORDER BY k)), lag(b) OVER (ORDER BY k) / 2, lag(b) OVER (ORDER BY k) = 1, printf('%s', lag(b) OVER (ORDER BY k)) FROM g`,
		`SELECT quote(min(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 10)`,
		`SELECT quote(min(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y FROM g)`,
		`SELECT quote(min(y/2) OVER (ORDER BY k)) FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 10)`,
		`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 10)`,
		`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(y/2) OVER ()) FROM (SELECT DISTINCT k, coalesce(b,0) y, b z FROM g)`,
		`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k)`,
		`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(y/2) OVER ()) FROM (SELECT k, max(coalesce(b,0)) y, max(b) z, coalesce(b,0) w FROM g GROUP BY k)`,
		`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(y/2) OVER ()), quote(lag(w/2) OVER ()), quote(lag(w) OVER ()) FROM (SELECT k, max(coalesce(b,0)) y, max(b) z, coalesce(b,0) w FROM g GROUP BY k)`,
		`SELECT quote(lag(y) OVER ()), quote(lag(y/2) OVER ()) FROM (SELECT max(coalesce(b,0)) y FROM g)`,
		`WITH c AS MATERIALIZED (SELECT k, coalesce(b, 0) y, b z FROM g) SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(y/2) OVER ()) FROM c`,
		`SELECT quote(lag((SELECT max(b) FROM g g2 WHERE g2.k=g.k)) OVER ()), quote(lag((SELECT b FROM g g2 WHERE g2.k=g.k)) OVER ()), quote(lag((SELECT g.b)) OVER ()), quote(lag((SELECT g.b FROM g g2 LIMIT 1)) OVER ()), quote(lag((SELECT coalesce(g.b, g2.b) FROM g g2 ORDER BY g2.k DESC LIMIT 1)) OVER ()) FROM g`,
		`SELECT quote(lag(b) OVER (ORDER BY p)), quote(first_value(b) OVER ()), quote(first_value(max(b)) OVER (ORDER BY p DESC)), quote(sum(max(b)) OVER (ORDER BY p)) FROM g GROUP BY p`,
		`SELECT quote(lag(max(b)) OVER (ORDER BY p)), quote(first_value(max(b)) OVER ()) FROM g GROUP BY p`,
		`SELECT quote(lag(max(b)) OVER ()), quote(max(b)) FROM g`,
		`SELECT typeof(lag(b) OVER (ORDER BY k)), typeof(max(b) OVER ()), lag(b) OVER (ORDER BY k)/2, max(b) OVER ()/2, lag(b) OVER (ORDER BY k) = k-1, printf('%s|%d', lag(b) OVER (ORDER BY k), max(b) OVER ()) FROM g`,
		`SELECT typeof(lag(b) OVER (ORDER BY k)), lag(b) OVER (ORDER BY k)/2, quote(lag(b,1,b) OVER (ORDER BY k)), quote(lead(b,2,a) OVER (ORDER BY k)) FROM g`,
		`SELECT quote(sum(b) OVER (ORDER BY k)), quote(total(b) OVER (ORDER BY k)), quote(avg(b) OVER (ORDER BY k ROWS 1 PRECEDING)), quote(min(b) OVER (ORDER BY k ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING)), quote(max(b) OVER (ORDER BY k ROWS 2 PRECEDING)) FROM g`,
		`SELECT quote(first_value(b) OVER (ORDER BY k ROWS 1 PRECEDING)), quote(last_value(b) OVER (ORDER BY k ROWS 1 PRECEDING)), quote(nth_value(b,2) OVER (ORDER BY k ROWS 1 PRECEDING)) FROM g`,
		`SELECT quote(first_value(b) OVER (PARTITION BY p ORDER BY b)), quote(max(b) OVER (PARTITION BY b)), quote(lag(b) OVER (PARTITION BY p ORDER BY b DESC)), row_number() OVER (ORDER BY b), rank() OVER (ORDER BY b) FROM g ORDER BY k`,
		`SELECT quote(first_value(b) OVER (ORDER BY b RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING)), quote(sum(b) OVER (ORDER BY b RANGE BETWEEN 1.5 PRECEDING AND CURRENT ROW)), quote(max(b) OVER (ORDER BY b GROUPS 1 PRECEDING EXCLUDE TIES)) FROM g WHERE k < 7`,
		`SELECT quote(group_concat(b) OVER (ORDER BY k ROWS 1 PRECEDING)), quote(group_concat(b,'|') OVER ()), quote(json_group_array(b) OVER (ORDER BY k ROWS 1 PRECEDING)) FROM g WHERE k < 7`,
		`SELECT quote(max(b) FILTER (WHERE b > 1) OVER (ORDER BY k)), quote(min(b) FILTER (WHERE typeof(b)='real') OVER ()), quote(sum(b) FILTER (WHERE b/2 > 0.6) OVER (ORDER BY k)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER ()), quote(lag(b) OVER ()), quote(lag(coalesce(b,0)/2) OVER ()) FROM s`,
		`SELECT quote(max(y/2) OVER (ORDER BY k)), quote(min(y) OVER ()), quote(x), quote(y) FROM v`,
		`SELECT quote(lag(x) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)), quote(lag(x/2) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)), quote(first_value(x) OVER ()), quote(first_value(y) OVER ()), quote(first_value(x/2) OVER ()), quote(first_value(y/2) OVER ()) FROM v`,
		`SELECT quote(first_value(x) OVER ()), quote(first_value(y) OVER ()), quote(first_value(x/2) OVER ()), quote(first_value(y/2) OVER ()), quote(lag(x) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)), quote(lag(x/2) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)) FROM v`,
		`SELECT quote(lag(x) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)), quote(lag(x/2) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)), quote(first_value(x) OVER ()), quote(first_value(y) OVER ()), quote(first_value(x/2) OVER ()), quote(first_value(y/2) OVER ()) FROM vd`,
		`SELECT quote(first_value(x) OVER ()), quote(first_value(y) OVER ()), quote(first_value(x/2) OVER ()), quote(first_value(y/2) OVER ()), quote(lag(x) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)), quote(lag(x/2) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)) FROM vd`,
		`SELECT quote(lag(x) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)), quote(lag(x/2) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)), quote(first_value(x) OVER ()), quote(first_value(y) OVER ()), quote(first_value(x/2) OVER ()), quote(first_value(y/2) OVER ()) FROM vg`,
		`SELECT quote(first_value(x) OVER ()), quote(first_value(y) OVER ()), quote(first_value(x/2) OVER ()), quote(first_value(y/2) OVER ()), quote(lag(x) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)), quote(lag(x/2) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)) FROM vg`,
		`WITH c AS MATERIALIZED (SELECT k, b x, coalesce(b,0) y FROM g) SELECT quote(lag(x) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)), quote(lag(x/2) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)), quote(first_value(x) OVER ()), quote(first_value(y) OVER ()), quote(first_value(x/2) OVER ()), quote(first_value(y/2) OVER ()) FROM c`,
		`WITH c AS MATERIALIZED (SELECT k, b x, coalesce(b,0) y FROM g) SELECT quote(first_value(x) OVER ()), quote(first_value(y) OVER ()), quote(first_value(x/2) OVER ()), quote(first_value(y/2) OVER ()), quote(lag(x) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)), quote(lag(x/2) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)) FROM c`,
		`WITH c AS NOT MATERIALIZED (SELECT k, b x, coalesce(b,0) y FROM g) SELECT quote(first_value(x) OVER ()), quote(first_value(y/2) OVER ()), quote(lag(x) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)) FROM c`,
		`SELECT quote(first_value(x) OVER ()), quote(first_value(y/2) OVER ()), quote(lag(x) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)) FROM (SELECT k, b x, coalesce(b,0) y FROM g LIMIT 20)`,
		`SELECT quote(first_value(x) OVER ()), quote(first_value(y/2) OVER ()), quote(lag(x) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)) FROM (SELECT k, b x, coalesce(b,0) y FROM g WHERE k > 0)`,
		`SELECT quote(lag(y) OVER (PARTITION BY y/2 ORDER BY k)), quote(first_value(y) OVER (ORDER BY y/2, k)), quote(sum(y) OVER (ORDER BY y/2 RANGE 1 PRECEDING)) FROM v WHERE k < 7`,
		`SELECT quote(first_value(y) OVER (ORDER BY y/2, k)), quote(lag(y) OVER (PARTITION BY y/2 ORDER BY k)), quote(max(x) FILTER (WHERE y/2 >= 1) OVER (ORDER BY k)), quote(min(y) FILTER (WHERE y/2 >= 1) OVER ()) FROM v WHERE k < 7`,
		`SELECT quote(lag((SELECT b FROM g g2 WHERE g2.k=g.k)) OVER (ORDER BY k)), quote(min((SELECT b FROM g g2 WHERE g2.k=g.k)) OVER ()), quote(lag((SELECT g.b)) OVER (ORDER BY k)), quote(min((SELECT g.b)) OVER ()) FROM g`,
		`SELECT quote(lag((SELECT g.b)) OVER (ORDER BY k)), quote(lag((SELECT g.b/2)) OVER (ORDER BY k)), quote(lag((SELECT coalesce(g.b, g2.b) FROM g g2 WHERE g2.k=1)) OVER (ORDER BY k)), quote(min((SELECT coalesce(g.b, g2.b) FROM g g2 WHERE g2.k=1)) OVER ()) FROM g`,
		`SELECT quote(lag((SELECT v.y/2)) OVER (ORDER BY k)), quote(min((SELECT v.y/2)) OVER ()), quote(lag((SELECT v.y)) OVER (ORDER BY k)), quote(min((SELECT v.x)) OVER ()) FROM v`,
		`SELECT quote(lag(b IN (SELECT b FROM g)) OVER (ORDER BY k)), quote(lag(EXISTS (SELECT 1 WHERE g.b > 1)) OVER (ORDER BY k)), quote(max(CASE WHEN g.b > 2 THEN (SELECT g.b) ELSE b END) OVER ()) FROM g`,
		`SELECT (SELECT quote(lag(o.b) OVER (ORDER BY k)) FROM g LIMIT 1 OFFSET 1), (SELECT quote(max(o.b) OVER ()) || '/' || quote(min(o.b) OVER (ORDER BY k)) || '/' || quote(o.b) FROM g LIMIT 1) FROM o`,
		`SELECT (SELECT quote((SELECT o.b)) || quote(count(*) OVER ()) || quote((SELECT o.b/2)) || quote(o.b) FROM g LIMIT 1) FROM o`,
		`SELECT quote(lag(g.b) OVER (ORDER BY g.k)), quote(min(s.b) OVER ()), quote(max(g.b) OVER (ORDER BY s.k)), quote(b) FROM g JOIN s USING(k, b) ORDER BY g.k`,
		`SELECT quote(b), quote(lag(b) OVER (ORDER BY k)), quote(min(b) OVER ()) FROM g NATURAL JOIN s ORDER BY k`,
		`SELECT quote(g.b), quote(lag(g.b) OVER (ORDER BY s.k)), quote(min(g.b) OVER ()), quote(g.b/2) FROM g RIGHT JOIN s ON g.k=s.k+1 ORDER BY s.k`,
		`SELECT quote(b), quote(lag(b) OVER (ORDER BY k)), quote(min(b) OVER ()), quote(b/2) FROM g FULL JOIN o USING(k, b) ORDER BY k`,
		`SELECT quote(g.b), quote(lag(g.b) OVER (ORDER BY s.k)), quote(min(g.b) OVER ()) FROM s LEFT JOIN g ON g.k=s.k+1 ORDER BY s.k`,
		`SELECT quote(v.y), quote(lag(v.y) OVER (ORDER BY s.k)), quote(min(v.y/2) OVER ()), quote(max(v.x) OVER ()) FROM s LEFT JOIN v ON v.k=s.k+1 ORDER BY s.k`,
		`SELECT quote(max(b) OVER (ORDER BY abs(k))), quote(min(b) OVER (ORDER BY abs(p), k)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k BETWEEN 1 AND 3, k)), quote(min(b) OVER (ORDER BY k BETWEEN 1 AND 3, k)), quote(lag(b) OVER (ORDER BY k BETWEEN 1 AND 4, k)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY iif(k>2,k,0), k)), quote(min(b) OVER (ORDER BY IIF(k>2,k,0), k)), quote(min(b) OVER (ORDER BY ABS(k))), quote(min(b) OVER (ORDER BY abs(k))) FROM g`,
		`SELECT quote(max(b) OVER w), quote(min(b) OVER w), quote(lag(b) OVER w), quote(lag(coalesce(b,0)/2) OVER w), quote(max(coalesce(b,0)/2) OVER w) FROM g WINDOW w AS (PARTITION BY p ORDER BY k)`,
		`SELECT (SELECT quote(max((SELECT v.y/2)) OVER ()) || '/' || quote(min((SELECT v.y/2)) OVER (ORDER BY k)) FROM o LIMIT 1) FROM v`,
		`SELECT quote(b), quote(lag(b) OVER (ORDER BY k)), quote(min(b) OVER ()), quote((SELECT b/2)) FROM g NATURAL JOIN s ORDER BY k`,
		`SELECT quote(y), quote(y/2), quote((SELECT y/2)), quote(lag(y/2) OVER (ORDER BY k)), quote(min(y/2) OVER ()) FROM v JOIN s USING(k) ORDER BY k`,
		`SELECT quote(g.b), quote(o.b), quote(lag(g.b) OVER (ORDER BY g.k)), quote(min(o.b) OVER ()), quote(g.b/2) FROM g FULL JOIN o USING(k) ORDER BY k`,
		`SELECT quote(max(y) OVER (PARTITION BY y/2 > 1)), quote(lag(y) OVER (PARTITION BY y/2 > 1.5 ORDER BY k)) FROM v`,
		`SELECT quote(max(y) OVER (PARTITION BY y ORDER BY k)), quote(lag(y) OVER (PARTITION BY y ORDER BY k, p)), quote(max(x) OVER (PARTITION BY x/2 > 1 ORDER BY k)), quote(lag(x) OVER (PARTITION BY x/2 > 1 ORDER BY k, p)) FROM v`,
		`SELECT quote(max(b) OVER (PARTITION BY coalesce(b,0)/2 > 1 ORDER BY k)), quote(lag(b) OVER (PARTITION BY coalesce(b,0)/2 > 1 ORDER BY k, p)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY iif(k>2,k,0), k)), quote(min(b) OVER (ORDER BY if(k>2,k,0), k)), quote(min(b) OVER (ORDER BY CASE WHEN k>2 THEN k ELSE 0 END, k)) FROM g`,
		`SELECT quote(lb), quote(mb) FROM (SELECT k, lag(b) OVER (ORDER BY k) lb, max(b) OVER () mb FROM g) ORDER BY k`,
		`SELECT quote(max(lb) OVER ()), quote(lag(lb) OVER (ORDER BY k)), quote(lag(lb/2) OVER (ORDER BY k)), quote(max(lb/2) OVER ()) FROM (SELECT k, lag(b) OVER (ORDER BY k) lb FROM g)`,
		`SELECT quote(max(lb) OVER ()), quote(lag(lb) OVER (ORDER BY k)), quote(lag(lb/2) OVER (ORDER BY k)), quote(max(lb/2) OVER ()) FROM (SELECT k, max(b) OVER (ORDER BY k) lb, min(a) OVER () FROM g)`,
		`SELECT (SELECT quote(max(v.x/2) OVER ()) || min(k) OVER (ORDER BY k) FROM o LIMIT 1), (SELECT quote(v.x) || '/' || count(*) OVER () FROM o LIMIT 1), (SELECT quote(max(v.x) OVER ()) || min(k) OVER (ORDER BY k) FROM o LIMIT 1) FROM v`,
		`SELECT quote(b), quote(lag(b) OVER (ORDER BY k)), quote(min(b) OVER ()), quote(b/2) FROM g RIGHT JOIN o USING(k, b) ORDER BY k`,
		`SELECT quote(max(b) OVER (ORDER BY k IN (1,2), k)), quote(min(b) OVER (ORDER BY k IN (1,2), k)), quote(min(b) OVER (ORDER BY k LIKE '1%', k)), quote(max(b) OVER (ORDER BY k LIKE '1%', k)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER (ORDER BY +k)), quote(min(b) OVER (ORDER BY k COLLATE nocase)), quote(max(b) OVER (ORDER BY k NULLS LAST)), quote(max(b) OVER (ORDER BY k ASC)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER (ORDER BY k+0)), quote(min(b) OVER (ORDER BY abs(k))), quote(max(b) OVER (ORDER BY 1)), quote(max(b) OVER (ORDER BY (SELECT 1))), quote(min(b) OVER (ORDER BY p, k)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k BETWEEN 2 AND 4, k)), quote(min(b) OVER (ORDER BY k NOT BETWEEN 2 AND 4, k)), quote(lag(b) OVER (ORDER BY k IS NULL, k)), quote(lead(b) OVER (ORDER BY k IS NOT NULL, k)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k * 1)), quote(min(b) OVER (ORDER BY k - 0)), quote(sum(b) OVER (ORDER BY k * 1)), quote(lag(b) OVER (ORDER BY k = 3, k)), quote(lag(b) OVER (ORDER BY k == 3, k)) FROM g WHERE k < 7`,
		`SELECT quote(max(y) OVER (PARTITION BY y/2 > 1 ORDER BY k)), quote(lag(y) OVER (PARTITION BY y/2 > 1 ORDER BY k DESC)) FROM v`,
		`SELECT quote(max(y) OVER (PARTITION BY y/2 > 1 ORDER BY k)), quote(first_value(y) OVER ()), quote(lag(y) OVER (PARTITION BY y/2 > 1 ORDER BY k, p)) FROM v`,
		`SELECT quote(y), quote(lag(y) OVER (ORDER BY k)), quote(min(y/2) OVER ()), quote(y/2) FROM v FULL JOIN o USING(k) ORDER BY k`,
		`SELECT (SELECT quote((SELECT v.y/2)) || '/' || count(*) OVER () FROM o LIMIT 1), (SELECT quote(max(v.y/2) OVER ()) FROM o LIMIT 1), (SELECT quote(lag(v.y) OVER (ORDER BY k)) FROM o LIMIT 1 OFFSET 1) FROM v`,
		`SELECT k, quote(lag(b) OVER (ORDER BY k)) lb, quote(max(b) OVER ()) mb FROM g WHERE b IS NOT NULL ORDER BY mb, lb DESC, k`,
		`SELECT quote(sum(b) OVER (PARTITION BY p ORDER BY k)), quote(total(b) OVER (PARTITION BY p)), quote(avg(b) OVER (PARTITION BY p ORDER BY k)), quote(count(b) OVER ()), quote(min(b) OVER (PARTITION BY p ORDER BY k DESC)) FROM g WHERE k < 7`,
		`SELECT quote(lag(b, 2) OVER (ORDER BY k)), quote(lead(b, 1, -1) OVER (ORDER BY k)), quote(nth_value(b, 3) OVER (ORDER BY k ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)), quote(last_value(b) OVER (ORDER BY k ROWS BETWEEN CURRENT ROW AND 1 FOLLOWING)) FROM g`,
		`SELECT quote(lag(b) OVER w1), quote(max(b) OVER w2), quote(first_value(b) OVER w3) FROM g WINDOW w1 AS (ORDER BY k), w2 AS (PARTITION BY p), w3 AS (w2 ORDER BY k DESC)`,
		`SELECT typeof(lag(y) OVER (ORDER BY k)), typeof(max(y) OVER ()), typeof(lag(x) OVER (ORDER BY k)), typeof(max(x) OVER ()), lag(y) OVER (ORDER BY k) / 2, max(x) OVER () / 2, lag(x) OVER (ORDER BY k) = 1, lag(y) OVER (ORDER BY k) IS 1.0 FROM v`,
		`SELECT quote(lag(y) OVER ()), quote(lag(x) OVER ()), quote(lag(y/2) OVER ()), quote(lag(x/2) OVER ()), quote(y), quote(x) FROM (SELECT k, b x, coalesce(b,0) y FROM g ORDER BY k)`,
		`SELECT quote(lag(y) OVER (ORDER BY k)), quote(lag(x) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)), quote(max(x) OVER ()), quote(max(y/2) OVER ()) FROM (SELECT k, b x, coalesce(b,0) y FROM g WHERE k IN (SELECT k FROM o))`,
		`SELECT (SELECT quote(g.b) || '/' || quote(count(*) OVER ()) FROM g g2 LIMIT 1) FROM g`,
		`SELECT (SELECT quote((SELECT g.b)) || '/' || quote(g.b) || '/' || quote(count(*) OVER ()) FROM g g2 LIMIT 1) FROM g`,
		`SELECT quote(b), quote(count(*) OVER ()) FROM g JOIN g g2 USING(k, b)`,
		`SELECT quote(b), quote(b/2), quote(count(*) OVER ()), quote(lag(b) OVER (ORDER BY k)) FROM g LEFT JOIN o USING(k, b) ORDER BY k`,
		`INSERT INTO o(k,a) SELECT k+10, lag(b) OVER (ORDER BY k) FROM g WHERE k < 4`,
		`SELECT k, typeof(a), quote(a), quote(b) FROM o ORDER BY k`,
		`SELECT quote(lag(b) OVER (ORDER BY k)) lb FROM g ORDER BY lb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY 1`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY quote(max(b) OVER (ORDER BY k))`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY quote(max(b) OVER (ORDER BY k)) || ''`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mn, mb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mn, k`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(max(b) OVER (ORDER BY k)) || '' x, quote(min(b) OVER ()) FROM g ORDER BY mb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(sum(b) OVER (ORDER BY k)) sb, quote(min(b) OVER ()) FROM g ORDER BY mb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(sum(b) OVER (ORDER BY k)) sb, quote(min(b) OVER ()) FROM g ORDER BY mb, sb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn, quote(lag(b) OVER (ORDER BY k)) lb FROM g ORDER BY mb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn, quote(lag(b) OVER (ORDER BY k)) lb FROM g ORDER BY lb, mb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn, quote(lag(b) OVER (ORDER BY k)) lb FROM g ORDER BY min(b) OVER (ORDER BY k DESC), mb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb LIMIT 3`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY k`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY k, mb`,
		`SELECT k, quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY 1, 2`,
		`SELECT quote(max(y/2) OVER (ORDER BY k)) mb, quote(min(y) OVER ()) FROM v ORDER BY mb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb COLLATE nocase`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb FROM g GROUP BY k ORDER BY mb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(max(b)) OVER ()) FROM g GROUP BY k ORDER BY mb`,
		`SELECT max(b) OVER (ORDER BY k) mb, quote(min(b) OVER ()) FROM g ORDER BY mb`,
		`SELECT typeof(max(b) OVER (ORDER BY k)) t, quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb DESC`,
	})
}

// TestWindowIntRealSpellingParity holds such operands to C's answers where
// what C reads turns on a token's spelling or on its flattener: two windows
// that are one only if a REAL literal, a large integer or a CAST's type name
// is written the same; an enclosing query's view or subquery C flattens,
// whose columns a nested window query then reads as their expressions; and a
// UNION ALL under a window with keys, which C does not flatten
// (engine.TestWindowIntRealOperands).
func TestWindowIntRealSpellingParity(t *testing.T) {
	driverParity(t, "window-intreal-spelling", []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3),(7,140737488355327,3),(8,140737488355328,3),(9,-140737488355328,4),(10,-140737488355329,4),(11,9007199254740993,4)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k+0.5)), quote(min(b) OVER (ORDER BY k+0.5)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k+0.5)), quote(min(b) OVER (ORDER BY k+.5)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k+1e0)), quote(min(b) OVER (ORDER BY k+1E0)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k+1_6.5)), quote(min(b) OVER (ORDER BY k+16.5)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k+4294967296)), quote(min(b) OVER (ORDER BY k+4294967296)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k+4294967296)), quote(min(b) OVER (ORDER BY k+0x100000000)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k RANGE BETWEEN 1.5 PRECEDING AND CURRENT ROW)), quote(min(b) OVER (ORDER BY k RANGE BETWEEN 1.5 PRECEDING AND CURRENT ROW)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k RANGE BETWEEN 1.5 PRECEDING AND CURRENT ROW)), quote(min(b) OVER (ORDER BY k RANGE BETWEEN 1.50 PRECEDING AND CURRENT ROW)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS INT))), quote(min(b) OVER (ORDER BY CAST(k AS INT))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS INT))), quote(min(b) OVER (ORDER BY CAST(k AS int))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS INT))), quote(min(b) OVER (ORDER BY CAST(k AS "INT"))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS BIG INT))), quote(min(b) OVER (ORDER BY CAST(k AS BIG  INT))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS VARCHAR(10)))), quote(min(b) OVER (ORDER BY CAST(k AS VARCHAR(10)))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS VARCHAR(10)))), quote(min(b) OVER (ORDER BY CAST(k AS VARCHAR (10)))) FROM g`,
		`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM v`,
		`SELECT (SELECT quote(max(v.y/2) OVER ()) || min(k) OVER (ORDER BY k) FROM g LIMIT 1) FROM v`,
		`SELECT (SELECT quote(max(v.y) OVER ()) || '/' || quote(min(v.y) OVER (ORDER BY k)) || '/' || quote(v.y) FROM g LIMIT 1) FROM v`,
		`SELECT (SELECT quote(max(v.y) OVER (PARTITION BY v.y)) || '/' || quote(min(v.y) OVER (ORDER BY v.y, k)) || '/' || quote(v.x) FROM g LIMIT 1) FROM v`,
		`WITH c AS (SELECT k, ifnull(b, a) y FROM g WHERE k < 5) SELECT (SELECT quote(max(c.y) OVER ()) || '/' || quote(min(c.y) OVER (ORDER BY k)) || '/' || quote(c.y/2) FROM g LIMIT 1) FROM c`,
		`SELECT (SELECT quote(max(w.y) OVER ()) || '/' || quote(min(w.y) OVER (ORDER BY k)) || '/' || quote(w.y/2) FROM g LIMIT 1) FROM g g0 JOIN (SELECT k, coalesce(b,0) y FROM g) w USING (k)`,
		`SELECT quote(lag(y/2) OVER (ORDER BY k)) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g)`,
		`SELECT quote(lag(y) OVER (ORDER BY k)), quote(lag(z) OVER (ORDER BY k)), quote(lag(z/2) OVER (PARTITION BY k)) FROM (SELECT k, coalesce(b,0) y, b z FROM g UNION ALL SELECT k+10, coalesce(b,0), b FROM g)`,
		`SELECT quote(lag(z) OVER (ORDER BY k)), quote(lag(z/2) OVER (ORDER BY k)) FROM (SELECT k, a z FROM g UNION ALL SELECT k+10, b FROM g)`,
		`SELECT quote(lag(y/2) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)) FROM (SELECT k, y FROM v UNION ALL SELECT DISTINCT k+10, y FROM v UNION ALL VALUES (30, 1))`,
	})
}

// TestWindowIntRealSpellingStaysDeclined pins the neighbours of those shapes
// that still decline a row holding a MEM_IntReal: C answers each.
func TestWindowIntRealSpellingStaysDeclined(t *testing.T) {
	ddl := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3),(9,-140737488355328,4)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
	}
	for _, q := range []string{
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`,
		`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 10) v`,
		`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM (SELECT DISTINCT k, coalesce(b,0) y FROM g) v`,
		`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM g g0 LEFT JOIN v ON v.k=g0.k`,
		`SELECT (SELECT quote(max(w.y) OVER ()) || '/' || quote(min(w.y) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, y FROM v) w`,
		`SELECT quote(lag(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g)`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k)) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c USING (k)`,
	} {
		assertStaysDeclined(t, ddl, q)
	}
}

// TestWindowIntRealGroupOrderStaysDeclined pins the declines of windows over
// the groups of a GROUP BY of several terms, where such a column holds a
// MEM_IntReal: C answers, and the order this engine's groups come out in is
// not known to be C's (engine.windowGroupOrderOpen).
func TestWindowIntRealGroupOrderStaysDeclined(t *testing.T) {
	ddl := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3),(9,-140737488355328,4)`,
	}
	for _, q := range []string{
		`SELECT quote(lag(coalesce(b,0)) OVER (ORDER BY k)), quote(first_value(coalesce(b,0)/2) OVER ()), quote(coalesce(b,0)) FROM g GROUP BY coalesce(b,0), k`,
		`SELECT quote(first_value(b) OVER ()), quote(b) FROM g GROUP BY coalesce(b,0), k`,
		`SELECT quote(first_value(max(b)) OVER ()), quote(lag(b) OVER ()) FROM g GROUP BY p, k`,
		`SELECT quote(max(b) OVER (PARTITION BY p)), quote(max(max(b)) OVER (PARTITION BY p ORDER BY k)), quote(min(max(b)/2) OVER (PARTITION BY p ORDER BY k)) FROM g GROUP BY k, p`,
	} {
		assertStaysDeclined(t, ddl, q)
	}
}
