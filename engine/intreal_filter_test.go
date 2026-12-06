package engine

import "testing"

// TestIntRealFilters holds a WHERE term, a window operand and a join over a
// subquery, view or CTE column carrying a REAL VIRTUAL generated column's
// integral value (MEM_IntReal) to C's answers, measured against C SQLite
// 3.53.2. y/2 is 1.5 on the value as the body made it and 1 on what a record
// gave back, so which rows "y/2 <> 1" keeps says where C read it:
//
//   - outer join strength reduction runs first: a LEFT JOIN whose NULL row
//     the WHERE rejects is an inner join, whose subquery is then flattened, or
//     a co-routine an automatic index may stand behind;
//   - a window's sub-select keeps every subquery's ORDER BY, whose sorter
//     stores the value as an integer, and the plan of that sub-select reads
//     the subquery in the order it carries;
//   - a term C pushes down is evaluated twice, in the subquery on the value
//     as made and in the query on the value as read, and a row passes both;
//   - a CTE whose ORDER BY C deletes stores nothing in a sorter, and one over
//     a view is flattened with it.
func TestIntRealFilters(t *testing.T) {
	setup := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE t(a INT)`,
		`INSERT INTO t VALUES (1),(2),(3),(4),(5)`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		`CREATE INDEX ua ON u(a)`,
		`CREATE VIEW v AS SELECT k, coalesce(b,0) y, b z, p FROM g`,
	}
	intRealAnswers(t, setup, []intRealCase{
		{`SELECT typeof(nullif(z,2)), sum(z) OVER (ORDER BY t.a DESC RANGE BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING), quote(y+0) FROM (SELECT k, y, z FROM v AS g2 ORDER BY p) c LEFT JOIN (SELECT a FROM t ORDER BY a DESC) t ON t.a = c.k+0 WHERE y/2 <> 1 LIMIT 3`, `real|7.5|2.5 null|7.5|0 real|7.5|1`},
		{`SELECT y/2.0+0 FROM t LEFT JOIN (SELECT k, b z, coalesce(b,0) y FROM g LIMIT 5) c ON t.a+0 = c.k WHERE y/2 <> 1`, `0.5 1.5 0.0 1.25`},
		{`SELECT quote(lead(y/2.0) OVER (ORDER BY t.a DESC)), quote(coalesce(z,0)), quote(min(max(y,z)) OVER ()/2), quote(last_value(c.k) OVER ()/2) FROM t LEFT JOIN (SELECT k, b z, coalesce(b,0) y FROM g ORDER BY k LIMIT 3 OFFSET 1) c ON t.a = c.z WHERE y/2 <> 1`, `NULL|3.0|1|1`},
		{`WITH c AS NOT MATERIALIZED (SELECT k, b z, coalesce(b,0) y FROM g WHERE k <> 4 ORDER BY k) SELECT coalesce(y,-1)+0, lag(z) OVER (PARTITION BY z ORDER BY t.a DESC), quote(coalesce(y,-1)) FROM t JOIN c ON c.k = t.a WHERE y/2 <> 1`, `1||1 2.5||2.5`},
		{`WITH c AS NOT MATERIALIZED (SELECT k, y, z, p FROM v AS g2 ORDER BY p) SELECT y+0+0 FROM t LEFT JOIN c ON t.a >= c.k`, `1.0 1.0 2.0 1.0 2.0 3.0 1.0 2.0 3.0 0 1.0 2.0 3.0 0 2.5`},
		{`SELECT typeof(y/2.0), coalesce(z,0), typeof(min(y) OVER (ORDER BY y)) FROM (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY y DESC, k) c JOIN t ON t.a >= c.k WHERE y/2 <> 1`, `real|0|integer real|0|integer real|1.0|integer real|1.0|integer real|1.0|integer real|1.0|integer real|1.0|integer real|2.5|integer`},
		{`WITH c AS NOT MATERIALIZED (SELECT k, y, z, p FROM v AS g2) SELECT y+0+0 FROM t LEFT JOIN c ON t.a >= c.k`, `1.0 1.0 2.0 1.0 2.0 3.0 1.0 2.0 3.0 0 1.0 2.0 3.0 0 2.5`},
		{`SELECT y+0+0 FROM t LEFT JOIN (SELECT k, y, z, p FROM v AS g2 ORDER BY p) c ON t.a >= c.k`, `1.0 1.0 2.0 1.0 2.0 3.0 1.0 2.0 3.0 0 1.0 2.0 3.0 0 2.5`},
		{`SELECT y+0+0 FROM t LEFT JOIN v c ON t.a >= c.k`, `1.0 1.0 2.0 1.0 2.0 3.0 1.0 2.0 3.0 0 1.0 2.0 3.0 0 2.5`},
		{`WITH c AS NOT MATERIALIZED (SELECT k, y, z, p FROM v AS g2 ORDER BY p) SELECT y+0+0 FROM t JOIN c ON t.a >= c.k`, `1.0 1.0 2.0 1.0 2.0 3.0 1.0 2.0 3.0 0 1.0 2.0 3.0 0 2.5`},
		{`WITH c AS NOT MATERIALIZED (SELECT k, coalesce(b,0) y FROM g ORDER BY p) SELECT y+0+0 FROM t LEFT JOIN c ON t.a >= c.k`, `1.0 1.0 2.0 1.0 2.0 3.0 1.0 2.0 3.0 0 1.0 2.0 3.0 0 2.5`},
		{`SELECT quote(coalesce(z,0)), quote(coalesce(z,0)), typeof(min(z+y) OVER (ORDER BY c.k)), quote(group_concat(coalesce(z,0)) OVER (PARTITION BY c.k)/2) FROM (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY 2) c WHERE coalesce(y,z)/2 < 1.2 ORDER BY 1`, `0|0|real|0 1.0|1.0|real|0.5 2.0|2.0|real|1.0`},
		{`SELECT quote(first_value(coalesce(y,-1)) OVER ()), quote(avg(z) OVER (ORDER BY t.a)), quote(sum(nullif(z,2)) OVER (ORDER BY c.k ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING)/2), z+y FROM (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY 2) c LEFT JOIN (SELECT a FROM t) t ON t.a >= c.k WHERE y/2 IN (0, 1, 1.5)`, `2|2.0|NULL|4.0 2|2.3333333333333335|NULL|4.0 2|2.3333333333333335|3.0|6.0 2|2.4|NULL|4.0 2|2.4|4.5|6.0 2|2.4|1.5| 2|2.4285714285714284|1.5|4.0 2|2.4285714285714284|3.0|6.0 2|2.4285714285714284|NULL|`},
		{`SELECT quote(avg(y/2.0) OVER (ORDER BY c.k DESC)/2), quote(z) FROM t JOIN (SELECT k, b z, coalesce(b,0) y FROM g ORDER BY y DESC, k) c ON c.k = t.a WHERE typeof(y) = 'integer' ORDER BY y/2, c.k`, `0.0|NULL`},
		{`SELECT min(c.k) OVER (PARTITION BY y/2)+0, typeof(z*1), nth_value(nullif(z,2),2) OVER ()+0, quote(nth_value(ifnull(y,z),2) OVER (ORDER BY c.k)) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY y DESC, k) c WHERE coalesce(y,z)/2 < 1.2 ORDER BY y/2, c.k`, `1|real||NULL 1|null||2 2|real||2`},
		{`SELECT typeof(coalesce(z,0)), typeof(min(abs(y)) OVER (PARTITION BY c.k)), quote(abs(y)) FROM t JOIN (SELECT k, b z, coalesce(b,0) y FROM g WHERE k < 6 ORDER BY k+0) c ON t.a = c.k+0 WHERE typeof(y) = 'integer'`, `integer|integer|0`},
		{`SELECT quote(coalesce(z,0)), quote(z+y/2), group_concat(z) OVER (ORDER BY c.k DESC RANGE BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)+0 FROM u JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY p, k) c ON c.k = u.a WHERE coalesce(y,z)/2 < 1.2`, `2.0|3.0|2.0 1.0|1.0|2.0 1.0|1.0|2.0`},
		{`SELECT min(ifnull(y,z)) OVER (PARTITION BY y/2 ORDER BY t.a DESC), quote(z/2), quote(max(y/2.0) OVER (PARTITION BY c.k)) FROM t LEFT JOIN (SELECT k, y, z, p FROM v AS g2 ORDER BY k) c ON t.a = c.k WHERE y/2 <> 1`, `0|NULL|0.0 0|0.5|0.5 3|1.5|1.5 2.5|1.25|1.25`},
		{`SELECT quote(z+y/2), quote(z+0), last_value(coalesce(y,-1)) OVER (ORDER BY c.k)+0 FROM (SELECT a FROM t ORDER BY a DESC) t LEFT JOIN (SELECT k, b z, coalesce(b,0) y FROM g ORDER BY k) c ON t.a = c.z WHERE y/2 IN (0, 1, 1.5)`, `3.0|2.0|2 4.0|3.0|3`},
		{`SELECT quote(max(y/2) OVER (PARTITION BY c.k)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k`, `0.5 1.0 1.5 0 1.25`},
		{`SELECT quote(max(y/2) OVER (PARTITION BY c.k)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g) c ON t.a = c.k`, `0.5 1.0 1.5 0 1.25`},
		{`SELECT quote(max(y/2) OVER (ORDER BY c.k)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k`, `0.5 1.0 1.5 1.5 1.5`},
		{`SELECT quote(max(y/2) OVER ()) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k`, `1.5 1.5 1.5 1.5 1.5`},
		{`SELECT quote(max(y/2) OVER (PARTITION BY c.k)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k WHERE y/2 <> 1`, `0.5 1.5 0 1.25`},
		{`SELECT quote(max(y/2) OVER (ORDER BY c.k)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k WHERE y/2 <> 1`, `0.5 1.5 1.5 1.5`},
		{`SELECT quote(max(y/2) OVER ()) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k WHERE y/2 <> 1`, `1.5 1.5 1.5 1.5`},
		{`SELECT quote(max(y/2) OVER (ORDER BY y)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k WHERE y/2 <> 1`, `0 0 1.25`},
		{`SELECT quote(max(y/2) OVER (ORDER BY t.a)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k WHERE y/2 <> 1`, `0 0 1.25`},
		{`SELECT quote(y), lag(z) OVER (PARTITION BY z ORDER BY t.a DESC) FROM t JOIN (SELECT k, max(coalesce(b,0)) y, b z FROM g GROUP BY k) c ON c.k = t.a WHERE y/2 <> 1`, `0| 1| 2.5|`},
		{`SELECT quote(y) FROM t JOIN (SELECT k, max(coalesce(b,0)) y, b z FROM g GROUP BY k) c ON c.k = t.a WHERE y/2 <> 1`, `1 0 2.5`},
		{`SELECT quote(y) FROM t JOIN (SELECT DISTINCT k, coalesce(b,0) y, b z FROM g) c ON c.k = t.a WHERE y/2 <> 1`, `1 0 2.5`},
		{`SELECT quote(y), lag(z) OVER (PARTITION BY z ORDER BY t.a DESC) FROM t JOIN (SELECT DISTINCT k, coalesce(b,0) y, b z FROM g) c ON c.k = t.a WHERE y/2 <> 1`, `0| 1| 2.5|`},
		{`SELECT quote(y) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY y) c WHERE y/2 <> 1 ORDER BY z`, `0 1.0 2.5 3.0 4.0`},
		{`SELECT quote(y) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY y) c WHERE y/2 <> 1`, `0 1 2.5 4`},
		{`SELECT quote(y) FROM (SELECT k, coalesce(b,0) y, b z FROM g UNION ALL SELECT k, coalesce(b,0), b FROM g ORDER BY 1) c WHERE y/2 <> 1`, `1.0 1.0 3.0 3.0 0 0 2.5 2.5 4.0 4.0`},
		{`SELECT quote(y) FROM t JOIN (SELECT k, coalesce(b,0) y, b z FROM g UNION SELECT k, coalesce(b,0), b FROM g) c ON c.k = t.a WHERE y/2 <> 1`, `1 0 2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY y) SELECT quote(c.y), sum(c.y) OVER (ORDER BY c.k) FROM c JOIN t ON t.a = c.k WHERE y/2 <> 1`, `1|1 0|1 2.5|3.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY y) SELECT quote(c.y), quote(d.y) FROM c JOIN c d ON d.k = c.k WHERE c.y/2 <> 1 AND d.y/2 <> 1`, `1.0|1.0 3.0|3.0 0|0 2.5|2.5 4.0|4.0`},
		{`SELECT quote(y), sum(y) OVER (ORDER BY c.k) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY y) c WHERE typeof(y) = 'integer' AND y/2 <> 1`, `0|0`},
		{`SELECT quote(y), sum(y) OVER (ORDER BY c.k) FROM t LEFT JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY y) c ON c.k = t.a AND c.y/2 <> 1`, `NULL| NULL| 1|1 0|1 2.5|3.5`},
		{`SELECT quote(y) FROM t LEFT JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY y LIMIT 9) c ON c.k = t.a AND c.y/2 <> 1`, `1 NULL NULL 0 2.5`},
		{`SELECT quote(y), count(*) FROM t JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY y) c ON c.k = t.a WHERE y/2 <> 1 GROUP BY y`, `0|1 1.0|1 2.5|1 3.0|1`},
		{`SELECT quote(y) FROM u JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) c ON c.k = u.a WHERE y/2 <> 1`, `1.0 1.0 3.0`},
		{`SELECT quote(y) FROM t, (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k) c, u WHERE c.k = t.a AND u.a = c.y AND y/2 <> 1`, `1.0 1.0 3.0`},
		{`SELECT quote(y), max(y/2) OVER () FROM t, (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k) c, u WHERE c.k = t.a AND u.a = c.y AND y/2 <> 1`, `1|1.5 1|1.5 3|1.5`},
		{`SELECT min(ifnull(y,z)) OVER (PARTITION BY y/2 ORDER BY t.a DESC), quote(z/2), quote(max(y/2.0) OVER (PARTITION BY c.k)) FROM t LEFT JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k WHERE y/2 <> 1`, `0|NULL|0.0 0|0.5|0.5 3|1.5|1.5 2.5|1.25|1.25`},
		{`SELECT quote(z/2), quote(max(y/2.0) OVER (PARTITION BY c.k)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k WHERE y/2 <> 1`, `0.5|0.5 1.5|1.5 NULL|0.0 1.25|1.25`},
		{`SELECT quote(z/2), quote(max(y/2.0) OVER (PARTITION BY c.k)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k`, `0.5|0.5 1.0|1.0 1.5|1.5 NULL|0.0 1.25|1.25`},
		{`SELECT quote(y/2), quote(max(y/2.0) OVER (ORDER BY c.k)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k`, `0|0.5 1|1.0 1|1.5 0|1.5 1.25|1.5`},
		{`SELECT quote(z/2), quote(max(y/2.0) OVER (PARTITION BY c.k)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k WHERE c.y <> 1`, `1.0|1.0 1.5|1.5 NULL|0.0 1.25|1.25`},
		{`SELECT quote(z/2), quote(max(y/2.0) OVER (PARTITION BY c.k)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k) c ON t.a = c.k WHERE c.z <> 1`, `1.0|1.0 1.5|1.5 1.25|1.25`},
		{`SELECT quote(z/2), quote(max(y/2.0) OVER (PARTITION BY c.k)) FROM t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g WHERE b <> 1 ORDER BY k) c ON t.a = c.k`, `1.0|1.0 1.5|1.5 1.25|1.25`},
		// The statement's ORDER BY names a column of the sub-select, whose
		// plan puts no automatic index behind the co-routine.
		{`SELECT z+0, quote(min(y/2) OVER (ORDER BY y/2)/2) FROM (SELECT a FROM t) t JOIN (SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k LIMIT 10) c ON t.a = c.y ORDER BY z`, `1.0|0.25 2.0|0.25 3.0|0.25 4.0|0.25`},
	}, []string{
		// A term over a "*" body is one whose push-down is not followed.
		`SELECT quote(y), lag(z) OVER (PARTITION BY z ORDER BY t.a DESC) FROM t JOIN (SELECT *, coalesce(b,0) y, b z FROM g ORDER BY k) c ON c.k = t.a WHERE y/2 <> 1`,
	})
}
