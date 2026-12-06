package engine

import (
	"path/filepath"
	"testing"
)

// TestLeftJoinFlatPlan pins rows whose order follows C's plan of the FROM
// clause its flattener leaves: a subquery beside a LEFT JOIN flattened onto
// its table, a LEFT JOIN's right operand C flattens and this engine keeps, a
// window's sub-select holding both kept and flattened subqueries, a compound
// that keeps its ORDER BY, groups the loop delivers under an ORDER BY of the
// GROUP BY's length, a subquery's WHERE naming a result alias nothing
// else reads, a LEFT JOIN's right operand walked by the index C picks, a
// pass-through CTE or view inside a window's sub-select, a subquery's
// ORDER BY the sub-select takes, groups a descending subquery delivers under
// an ascending ORDER BY, and a term pushed into an ordered compound. Every
// answer is C SQLite 3.53.3's.
func TestLeftJoinFlatPlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path,
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE t(a INT)`,
		`INSERT INTO t VALUES (1),(2),(3),(4),(5)`,
		`CREATE VIEW vg AS SELECT k, b z, a y FROM g ORDER BY k DESC`,
		`CREATE VIEW vt AS SELECT a FROM t ORDER BY a DESC`,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, p INT)`,
		`CREATE INDEX hp ON h(p)`,
		`INSERT INTO h VALUES (1,5,2),(2,4,1),(3,3,2),(4,2,1),(5,1,3),(6,NULL,1),(7,3,NULL)`,
		`CREATE VIEW vh AS SELECT k, a, p FROM h ORDER BY p, k DESC`,
	)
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
		{`SELECT x.k, quote(x.v), quote(y.v) FROM (SELECT DISTINCT k, b v FROM g WHERE v IS NOT NULL ORDER BY v) x LEFT JOIN (SELECT a+0 k, a v FROM t ORDER BY k DESC) y ON y.v = x.k ORDER BY x.v LIMIT 4`, `1|1.0|1 2|2.0|2 5|2.5|5 3|3.0|3`},
		{`WITH c_y AS NOT MATERIALIZED (SELECT a+0 k, a v FROM t ORDER BY k DESC LIMIT 10) SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM (SELECT k, coalesce(b,0) v FROM g UNION SELECT a, a FROM t ORDER BY 1 DESC) x LEFT JOIN c_y y ON x.k = y.k+0 WHERE y.v IS NOT NULL ORDER BY x.k`, `1|0|null 2|3|integer 3|1|null 4|5|integer 4|0|integer 5|2|null 5|2.5|integer`},
		{`SELECT quote(coalesce(y.v,0)), quote(x.k) FROM (SELECT k, a v FROM vh) x LEFT JOIN (SELECT a k, a v FROM t LIMIT 3 OFFSET 1) y ON x.k = y.k LEFT JOIN t z ON z.a = x.k ORDER BY y.v/2, y.k`, `0|7 0|6 0|1 0|5 2|2 3|3 4|4`},
		{`WITH c AS MATERIALIZED (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k DESC) SELECT quote(y/2/2), typeof(lag(z) OVER (PARTITION BY z ORDER BY y)), typeof(first_value(ifnull(y,z)) OVER (ORDER BY t.a DESC ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING)), lead(z*1) OVER (ORDER BY t.a) FROM (SELECT a FROM t) t LEFT JOIN c ON t.a >= c.k WHERE y/2 = 0.5 OR c.k > 1`, `0|null|real|3.0 0|null|integer|3.0 0|null|integer| 0|real|integer|2.5 0|real|integer| 0|real|integer|3.0 0.625|null|real| 0|null|integer|2.0 0|real|integer|2.0 0|real|integer|2.0`},
		{`SELECT last_value(y) OVER (), z+y, total(z+y) OVER (ORDER BY y) FROM (SELECT a FROM t ORDER BY a DESC) t LEFT JOIN (SELECT k, coalesce(b,0) y, b z FROM g NOT INDEXED) c ON t.a = c.k WHERE z IS NOT NULL LIMIT 3`, `3|2.0|2.0 3|4.0|6.0 3|5.0|11.0`},
		{`WITH c_x AS (SELECT k, max(b,0) v FROM g WHERE v IS NOT NULL LIMIT 3 OFFSET 1) SELECT x.k, quote(x.v), quote(y.v) FROM c_x x LEFT JOIN (SELECT a k, a v FROM t) y ON x.k = y.k+0 ORDER BY y.v/2, y.k`, `2|2.0|2 3|3.0|3 5|2.5|5`},
		{`SELECT x.k, count(y.k), group_concat(y.v) FROM (SELECT k, p v FROM g NOT INDEXED) x LEFT JOIN (SELECT DISTINCT a+0 k, a v FROM t WHERE a>1 LIMIT 3 OFFSET 1) y ON y.v = x.k GROUP BY x.k ORDER BY y.k DESC`, `5|1|5 4|1|4 3|1|3 1|0| 2|0| 6|0|`},
		{`SELECT x.k, y.k, count(*) FROM (SELECT k, coalesce(b,0) v FROM g ORDER BY v) x LEFT JOIN (SELECT k, coalesce(b,0) v FROM g WHERE v IS NOT NULL ORDER BY k DESC LIMIT 10) y ON x.v = y.k`, `1|1|6`},
		{`SELECT x.k, y.k, count(*) FROM g x LEFT JOIN (SELECT k, coalesce(b,0) v FROM g WHERE v IS NOT NULL ORDER BY k DESC LIMIT 10) y ON coalesce(x.b,0) = y.k`, `1|1|6`},
		{`SELECT x.k, y.k FROM g x LEFT JOIN (SELECT k, coalesce(b,0) v FROM g WHERE v IS NOT NULL ORDER BY k DESC LIMIT 10) y ON coalesce(x.b,0) = y.k`, `1|1 2|2 3|3 4| 5| 6|4`},
		{`SELECT x.k, y.k, count(*) FROM g x LEFT JOIN (SELECT k, coalesce(b,0) v FROM g WHERE v IS NOT NULL ORDER BY k DESC LIMIT 10) y ON x.a = y.k`, `1|1|6`},
		{`SELECT x.k, y.k, count(*) FROM (SELECT k, a v FROM g ORDER BY v) x LEFT JOIN (SELECT k, coalesce(b,0) v FROM g WHERE v IS NOT NULL ORDER BY k DESC LIMIT 10) y ON x.v = y.k`, `1|1|6`},
		{`SELECT x.k, y.k, count(*) FROM (SELECT k, coalesce(b,0) v FROM g) x LEFT JOIN (SELECT k, v FROM (SELECT k, coalesce(b,0) v FROM g LIMIT 10)) y ON x.v = y.k`, `1|1|6`},
		{`SELECT x.k, y.k, count(*) FROM (SELECT k, coalesce(b,0) v FROM g ORDER BY v) x JOIN (SELECT k, coalesce(b,0) v FROM g WHERE v IS NOT NULL ORDER BY k DESC LIMIT 10) y ON x.v = y.k`, `1|1|4`},
		{`SELECT x.k, y.k FROM g x LEFT JOIN (SELECT k, coalesce(b,0) v FROM g WHERE v IS NOT NULL LIMIT 10) y ON x.k = y.k`, `1|1 2|2 3|3 4|4 5|5 6|6`},
		{`SELECT x.k, y.k FROM g x LEFT JOIN (SELECT k, a v FROM g WHERE v IS NOT NULL LIMIT 10) y ON x.k = y.k`, `1|1 2|2 3|3 4| 5|5 6|6`},
		{`SELECT x.k, y.k FROM g x LEFT JOIN (SELECT k, a v FROM g WHERE a IS NOT NULL LIMIT 10) y ON x.k = y.k`, `1|1 2|2 3|3 4| 5|5 6|6`},
		{`SELECT x.a, y.k FROM t x LEFT JOIN (SELECT k, a v FROM g WHERE v IS NOT NULL LIMIT 10) y ON x.a = y.k`, `1|1 2|2 3|3 4| 5|5`},
		{`SELECT x.a, y.k FROM t x LEFT JOIN (SELECT k, a+0 v FROM h WHERE v IS NOT NULL LIMIT 10) y ON x.a = y.k`, `1|1 2|2 3|3 4|4 5|5`},
		{`SELECT x.a, y.k FROM t x JOIN (SELECT k, a+0 v FROM h WHERE v IS NOT NULL LIMIT 10) y ON x.a = y.k`, `1|1 2|2 3|3 4|4 5|5`},
		{`SELECT x.a, y.k FROM t x JOIN (SELECT k, a+0 v FROM h WHERE v IS NOT NULL) y ON x.a = y.k`, `1|1 2|2 3|3 4|4 5|5`},
		{`SELECT y.k FROM (SELECT k, a+0 v FROM h WHERE v IS NOT NULL LIMIT 10) y`, `1 2 3 4 5 7`},
		{`WITH c_x AS (SELECT k, max(b,0) v FROM g WHERE v IS NOT NULL LIMIT 3 OFFSET 1) SELECT x.k, quote(x.v), quote(y.a) FROM c_x x LEFT JOIN t y ON x.k = y.a+0 ORDER BY y.a/2, y.a`, `2|2.0|2 3|3.0|3 5|2.5|5`},
		{`WITH c_x AS (SELECT k, max(b,0) v FROM g LIMIT 3 OFFSET 1) SELECT x.k, quote(x.v), quote(y.v) FROM c_x x LEFT JOIN (SELECT a k, a v FROM t) y ON x.k = y.k+0 ORDER BY y.v/2, y.k`, `2|2.0|2 3|3.0|3 4|NULL|4`},
		{`WITH c_x AS (SELECT k, max(b,0) v FROM g LIMIT 3 OFFSET 1) SELECT x.k, quote(x.v), quote(y.v) FROM c_x x LEFT JOIN (SELECT a k, a v FROM t) y ON x.k = y.k+0`, `2|2.0|2 3|3.0|3 4|NULL|4`},
		{`WITH c_x AS (SELECT k, max(b,0) v FROM g LIMIT 3 OFFSET 1) SELECT x.k, quote(x.v), quote(y.a) FROM c_x x LEFT JOIN t y ON x.k = y.a+0`, `2|2.0|2 3|3.0|3 4|NULL|4`},
		{`WITH c_x AS (SELECT k, max(b,0) v FROM g LIMIT 3 OFFSET 1) SELECT x.k, quote(x.v) FROM c_x x`, `2|2.0 3|3.0 4|NULL`},
		{`WITH c_x AS (SELECT k, max(b,0) v FROM g LIMIT 3 OFFSET 1) SELECT x.k, quote(x.v) FROM c_x x ORDER BY x.k+0`, `2|2.0 3|3.0 4|NULL`},
		{`SELECT x.k, count(y.k), group_concat(y.v) FROM g x NOT INDEXED LEFT JOIN (SELECT DISTINCT a+0 k, a v FROM t WHERE a>1 LIMIT 3 OFFSET 1) y ON y.v = x.k GROUP BY x.k ORDER BY y.k DESC`, `5|1|5 4|1|4 3|1|3 1|0| 2|0| 6|0|`},
		{`SELECT x.k, count(y.k), group_concat(y.v) FROM g x LEFT JOIN (SELECT DISTINCT a+0 k, a v FROM t WHERE a>1 LIMIT 3 OFFSET 1) y ON y.v = x.k GROUP BY x.k ORDER BY y.k DESC`, `5|1|5 4|1|4 3|1|3 1|0| 2|0| 6|0|`},
		{`SELECT x.k, count(y.k), group_concat(y.v) FROM (SELECT k, p v FROM g) x LEFT JOIN (SELECT DISTINCT a+0 k, a v FROM t WHERE a>1 LIMIT 3 OFFSET 1) y ON y.v = x.k GROUP BY x.k ORDER BY y.k DESC`, `5|1|5 4|1|4 3|1|3 1|0| 2|0| 6|0|`},
		{`SELECT x.k, count(y.k), group_concat(y.v) FROM (SELECT k, p v FROM g) x LEFT JOIN (SELECT DISTINCT a+0 k, a v FROM t WHERE a>1 LIMIT 3 OFFSET 1) y ON y.v = x.k GROUP BY x.k`, `1|0| 2|0| 3|1|3 4|1|4 5|1|5 6|0|`},
		{`SELECT k, count(*) FROM g GROUP BY k ORDER BY p DESC`, `6|1 3|1 4|1 5|1 1|1 2|1`},
		{`SELECT x.k, count(*) FROM g x LEFT JOIN t y ON y.a = x.k GROUP BY x.k ORDER BY x.p DESC`, `6|1 3|1 4|1 5|1 1|1 2|1`},
		{`SELECT x.k, count(y.a) FROM g x LEFT JOIN t y ON y.a = x.k+10 GROUP BY x.k ORDER BY y.a DESC`, `1|0 2|0 3|0 4|0 5|0 6|0`},
		{`SELECT x.k, count(y.a) FROM g x LEFT JOIN (SELECT a FROM t LIMIT 9) y ON y.a = x.k+10 GROUP BY x.k ORDER BY y.a DESC`, `1|0 2|0 3|0 4|0 5|0 6|0`},
		{`SELECT x.k, count(y.a) FROM g x LEFT JOIN (SELECT a FROM t LIMIT 9) y ON y.a = x.k+10 GROUP BY x.k ORDER BY x.p DESC`, `6|0 3|0 4|0 5|0 1|0 2|0`},
		{`SELECT x.k, count(y.a) FROM g x JOIN (SELECT a FROM t LIMIT 9) y ON y.a = x.k GROUP BY x.k ORDER BY y.a/9 DESC`, `5|1 4|1 3|1 2|1 1|1`},
		{`SELECT x.k, count(y.a) FROM g x, t y WHERE y.a = x.k GROUP BY x.k ORDER BY y.a/9 DESC`, `5|1 4|1 3|1 2|1 1|1`},
		{`SELECT p, count(*) FROM g GROUP BY p ORDER BY count(*) DESC`, `2|3 1|2 3|1`},
		{`SELECT p, count(*) FROM h GROUP BY p ORDER BY count(*) DESC`, `1|3 2|2 |1 3|1`},
		{`SELECT p, count(*) FROM h GROUP BY p ORDER BY p DESC`, `3|1 2|2 1|3 |1`},
		{`SELECT k, count(*) FROM h GROUP BY k ORDER BY k DESC`, `7|1 6|1 5|1 4|1 3|1 2|1 1|1`},
		{`SELECT k, count(*) FROM h GROUP BY k ORDER BY p DESC`, `5|1 1|1 3|1 2|1 4|1 6|1 7|1`},
		{`SELECT k, count(*) FROM h GROUP BY k ORDER BY p%2 DESC`, `2|1 4|1 5|1 6|1 1|1 3|1 7|1`},
		{`SELECT p, count(*) FROM h GROUP BY p ORDER BY p%2 DESC`, `1|3 3|1 2|2 |1`},
		{`SELECT p, count(*) FROM h GROUP BY p ORDER BY p%2`, `|1 2|2 1|3 3|1`},
		{`SELECT a, count(*) FROM h GROUP BY a ORDER BY a%2 DESC`, `5|1 3|2 1|1 4|1 2|1 |1`},
		{`SELECT a, p, count(*) FROM h GROUP BY a, p ORDER BY p DESC, a%2 DESC`, `1|3|1 5|2|1 3|2|1 4|1|1 2|1|1 |1|1 3||1`},
		{`SELECT k, p, count(*) FROM h GROUP BY k, p ORDER BY p DESC, a%2 DESC`, `5|3|1 1|2|1 3|2|1 2|1|1 4|1|1 6|1|1 7||1`},
		{`SELECT p, k, count(*) FROM h GROUP BY p, k ORDER BY p%2 DESC, 1 DESC`, `3|5|1 1|2|1 1|4|1 1|6|1 2|1|1 2|3|1 |7|1`},
		{`SELECT x.k, count(*) FROM h x JOIN t y ON y.a = x.k GROUP BY x.k ORDER BY x.p DESC`, `5|1 3|1 1|1 4|1 2|1`},
		{`SELECT x.p, count(*) FROM h x JOIN t y ON y.a = x.k GROUP BY x.p ORDER BY x.p%2 DESC`, `3|1 1|2 2|2`},
		{`SELECT y.a, count(*) FROM h x JOIN t y ON y.a = x.k GROUP BY y.a ORDER BY x.p DESC`, `5|1 3|1 1|1 4|1 2|1`},
		{`SELECT y.rowid, count(*) FROM t y LEFT JOIN h x ON y.a = x.p GROUP BY y.rowid ORDER BY y.a%2 DESC`, `1|3 3|1 5|1 2|2 4|1`},
		{`SELECT k, count(*) FROM g WHERE k > 1 GROUP BY k ORDER BY p DESC LIMIT 4`, `6|1 3|1 4|1 5|1`},
		{`SELECT k, count(*) FROM h WHERE p = 2 GROUP BY k ORDER BY a%2 DESC`, `1|1 3|1`},
		{`SELECT p, count(*) FROM h WHERE p > 0 GROUP BY p ORDER BY count(*) DESC`, `1|3 2|2 3|1`},
		{`SELECT p, max(k) FROM h GROUP BY p ORDER BY max(k)%2 DESC`, `|7 2|3 3|5 1|6`},
		{`SELECT DISTINCT p, count(*) FROM h GROUP BY p ORDER BY count(*) DESC`, `1|3 2|2 |1 3|1`},
		{`SELECT k, count(*) FROM (SELECT k, p FROM h) GROUP BY k ORDER BY p DESC`, `5|1 1|1 3|1 2|1 4|1 6|1 7|1`},
		{`SELECT k, count(*) FROM vh GROUP BY k ORDER BY p DESC`, `5|1 1|1 3|1 2|1 4|1 6|1 7|1`},
		{`SELECT k, sum(a) FROM g GROUP BY k ORDER BY b IS NULL DESC`, `4| 1|1 2|2 3|3 5|2.5 6|4`},
		{`SELECT x.k, quote(x.v), quote(y.v) FROM (SELECT k, p v FROM h ORDER BY v) x LEFT JOIN (SELECT k, a v FROM vh) y ON x.k = y.k+0 WHERE x.v < 4 OR y.k = 2`, `2|1|4 4|1|2 6|1|NULL 1|2|5 3|2|3 5|3|1`},
		{`SELECT x.k, quote(x.v), quote(y.v) FROM (SELECT k, v FROM (SELECT k, p v FROM h ORDER BY k DESC) ORDER BY v DESC) x LEFT JOIN (SELECT k, p v FROM h NOT INDEXED ORDER BY k DESC) y ON x.k = y.k+0 WHERE x.v < 4 OR y.k = 2`, `2|1|1 4|1|1 6|1|1 1|2|2 3|2|2 5|3|3`},
		{`SELECT x.k, y.k FROM (SELECT k, p v FROM vh) x LEFT JOIN (SELECT a k, p v FROM h ORDER BY k%2, k) y ON x.k = y.k+0 LIMIT 3`, `7| 2|2 4|4`},
		{`WITH c_x AS MATERIALIZED (SELECT k, p v FROM h UNION ALL SELECT a, a FROM t ORDER BY 1 DESC) SELECT x.k, y.k, lag(y.k) OVER () FROM c_x x, (SELECT k, a v FROM vh) y WHERE x.k = y.k AND ( y.k IS NULL) ORDER BY x.v LIMIT 4`, ``},
		{`WITH c_x AS NOT MATERIALIZED (SELECT k, v FROM (SELECT a k, a*2 v FROM t WHERE a>1 ORDER BY v, k DESC)) SELECT x.k, y.k, count(*) FROM c_x x LEFT JOIN (SELECT DISTINCT k, a v FROM g WHERE k>1 ORDER BY v) y ON y.v = x.k ORDER BY y.k DESC`, `2|2|4`},
		{`WITH c_y AS MATERIALIZED (SELECT DISTINCT k, p v FROM h WHERE k>1 ORDER BY k%2, k) SELECT x.k, y.k, count(*) FROM (SELECT k, p v FROM h ORDER BY k DESC) x LEFT JOIN c_y y ON y.v = x.k ORDER BY y.v/2, y.k`, `7||9`},
		{`SELECT x.k, y.k FROM (SELECT k, a v FROM h) x LEFT JOIN (SELECT p k, a v FROM h ORDER BY v, k DESC LIMIT 10) y ON 1 LIMIT 3`, `7|1 7|3 7|1`},
		{`SELECT group_concat(x.k), group_concat(y.k) FROM (SELECT k, a v FROM h) x LEFT JOIN (SELECT DISTINCT k, coalesce(b,0) v FROM g WHERE v IS NOT NULL ORDER BY k DESC) y ON x.k >= y.k ORDER BY y.v/2, y.k`, `7,7,7,7,7,7,2,2,4,4,4,4,6,6,6,6,6,6,1,3,3,3,5,5,5,5,5|6,5,4,3,2,1,2,1,4,3,2,1,6,5,4,3,2,1,1,3,2,1,5,4,3,2,1`},
		{`SELECT quote(coalesce(y.v,0)), quote(x.k) FROM (SELECT k, a v FROM h) x LEFT JOIN (SELECT a k, a v FROM vt) y ON x.k = y.v+0 ORDER BY y.k DESC`, `5|5 4|4 3|3 2|2 1|1 0|7 0|6`},
		{`SELECT typeof(x.v), typeof(y.v), x.k FROM (SELECT k, b v FROM g ORDER BY k DESC) x LEFT JOIN (SELECT k, a v FROM h WHERE v IS NOT NULL ORDER BY v, k DESC LIMIT 10) y ON x.k >= y.k ORDER BY x.v LIMIT 4`, `null|integer|4 null|integer|4 null|integer|4 null|integer|4`},
		{`WITH c_y AS (SELECT k, b v FROM g ORDER BY k%2, k) SELECT x.k, y.k FROM (SELECT k, a v FROM h) x LEFT JOIN c_y y ON x.k = y.k`, `7| 2|2 4|4 6|6 1|1 3|3 5|5`},
		{`SELECT x.k, y.k, count(*) FROM (SELECT k, p v FROM h) x LEFT JOIN (SELECT k, a v FROM g) y ON x.v = y.k LEFT JOIN t z ON z.a = x.k WHERE y.k > 1 ORDER BY x.k`, `1|2|3`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT k, a v FROM h ORDER BY v) SELECT quote(coalesce(y.v,0)), quote(x.k) FROM c_x x LEFT JOIN (SELECT k, a v FROM g WHERE v IS NOT NULL ORDER BY k%2, k LIMIT 3 OFFSET 1) y ON 1`, `4|7 1|7 3|7 4|2 1|2 3|2 4|4 1|4 3|4 4|6 1|6 3|6 4|1 1|1 3|1 4|3 1|3 3|3 4|5 1|5 3|5`},
		{`WITH c_y AS (SELECT p k, a v FROM h ORDER BY 2 DESC LIMIT 4) SELECT x.k, y.k, count(*) FROM (SELECT k, a v FROM h) x LEFT JOIN c_y y ON x.k = y.k`, `7||8`},
		{`SELECT x.k, y.k FROM (SELECT k, a v FROM h ORDER BY k DESC) x LEFT JOIN (SELECT a k, a v FROM t) y ON x.k = y.k`, `7| 2|2 4|4 6| 1|1 3|3 5|5`},
		{`SELECT quote(coalesce(y.v,0)), quote(x.k) FROM (SELECT DISTINCT a k, a*2 v FROM t ORDER BY 2 DESC LIMIT 3 OFFSET 1) x LEFT JOIN (SELECT p k, a v FROM h WHERE v IS NOT NULL ORDER BY k%2, k) y ON x.k >= y.k LIMIT 3`, `4|4 2|4 5|4`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT DISTINCT k, p v FROM g ORDER BY k%2, k) SELECT x.k, y.k, first_value(y.k) OVER (PARTITION BY x.v%2 ORDER BY y.k>2) FROM c_x x LEFT JOIN (SELECT a k, a v FROM vt) y ON x.k >= y.k WHERE y.v IS NOT NULL ORDER BY y.v/2, y.k`, `4|1|2 3|1|2 5|1|2 2|1|2 6|1|2 1|1|2 4|2|2 3|2|2 5|2|2 2|2|2 6|2|2 4|3|2 3|3|2 5|3|2 6|3|2 4|4|2 5|4|2 6|4|2 5|5|2 6|5|2`},
		{`WITH c_x AS (SELECT k, v FROM (SELECT DISTINCT k, max(b,0) v FROM g ORDER BY v)) SELECT x.k, y.k FROM c_x x JOIN (SELECT k, a v FROM g) y ON 1 WHERE y.v IS NOT NULL ORDER BY x.k`, `1|1 1|2 1|3 1|5 1|6 2|1 2|2 2|3 2|5 2|6 3|1 3|2 3|3 3|5 3|6 4|1 4|2 4|3 4|5 4|6 5|1 5|2 5|3 5|5 5|6 6|1 6|2 6|3 6|5 6|6`},
		{`SELECT lag(z,1,0) OVER ()+0, quote(group_concat(y+0) OVER ()), abs(y), z, typeof(max(ifnull(y,z)) OVER (ORDER BY c.k DESC)) FROM t LEFT JOIN (SELECT k, b AS z, a AS y FROM g ORDER BY k) c ON c.k = t.a WHERE y/2 = 0.5 OR c.k > 1 ORDER BY 1`, `|'2.5,3,2'|2.5|2.5|real 0|'2.5,3,2'|2|2.0|integer 2|'2.5,3,2'|3|3.0|integer 3|'2.5,3,2'|||real`},
		{`SELECT lag(z+0) OVER ()+0, y/2, y+0 FROM (SELECT a FROM t) t LEFT JOIN (SELECT k, b y, b z, p FROM g NOT INDEXED ORDER BY p) c ON t.a = c.k WHERE y/2 = 0.5 OR c.k > 1`, `|0.5|1.0 1.0|1.0|2.0 2.0|1.5|3.0 3.0|| |1.25|2.5`},
		{`WITH c_x AS (SELECT k, v FROM (SELECT DISTINCT k, max(b,0) v FROM g)) SELECT x.k, y.k FROM c_x x JOIN (SELECT k, a v FROM g) y ON 1 WHERE y.v IS NOT NULL ORDER BY x.k`, `1|1 1|2 1|3 1|5 1|6 2|1 2|2 2|3 2|5 2|6 3|1 3|2 3|3 3|5 3|6 4|1 4|2 4|3 4|5 4|6 5|1 5|2 5|3 5|5 5|6 6|1 6|2 6|3 6|5 6|6`},
		{`WITH c_x AS (SELECT k, v FROM (SELECT DISTINCT k, max(b,0) v FROM g ORDER BY v)) SELECT x.k, y.k FROM c_x x JOIN g y ON 1 WHERE y.a IS NOT NULL ORDER BY x.k`, `1|1 1|2 1|3 1|5 1|6 2|1 2|2 2|3 2|5 2|6 3|1 3|2 3|3 3|5 3|6 4|1 4|2 4|3 4|5 4|6 5|1 5|2 5|3 5|5 5|6 6|1 6|2 6|3 6|5 6|6`},
		{`WITH c_x AS (SELECT k, v FROM (SELECT DISTINCT k, max(b,0) v FROM g ORDER BY v)) SELECT x.k, y.k FROM c_x x JOIN (SELECT k, a v FROM g) y WHERE y.v IS NOT NULL ORDER BY x.k`, `1|1 1|2 1|3 1|5 1|6 2|1 2|2 2|3 2|5 2|6 3|1 3|2 3|3 3|5 3|6 4|1 4|2 4|3 4|5 4|6 5|1 5|2 5|3 5|5 5|6 6|1 6|2 6|3 6|5 6|6`},
		{`SELECT x.k, y.k FROM (SELECT k, v FROM (SELECT DISTINCT k, max(b,0) v FROM g ORDER BY v)) x JOIN (SELECT k, a v FROM g) y ON 1 WHERE y.v IS NOT NULL ORDER BY x.k`, `1|1 1|2 1|3 1|5 1|6 2|1 2|2 2|3 2|5 2|6 3|1 3|2 3|3 3|5 3|6 4|1 4|2 4|3 4|5 4|6 5|1 5|2 5|3 5|5 5|6 6|1 6|2 6|3 6|5 6|6`},
		{`WITH c_x AS (SELECT k, v FROM (SELECT DISTINCT k, max(b,0) v FROM g ORDER BY v)) SELECT x.k, y.k FROM c_x x JOIN g y ORDER BY x.k`, `1|1 1|2 1|3 1|4 1|5 1|6 2|1 2|2 2|3 2|4 2|5 2|6 3|1 3|2 3|3 3|4 3|5 3|6 4|1 4|2 4|3 4|4 4|5 4|6 5|1 5|2 5|3 5|4 5|5 5|6 6|1 6|2 6|3 6|4 6|5 6|6`},
		{`WITH c_x AS (SELECT k, v FROM (SELECT DISTINCT k, max(b,0) v FROM g ORDER BY v)) SELECT x.k, y.k FROM c_x x JOIN g y ON 1 ORDER BY x.k`, `1|1 1|2 1|3 1|4 1|5 1|6 2|1 2|2 2|3 2|4 2|5 2|6 3|1 3|2 3|3 3|4 3|5 3|6 4|1 4|2 4|3 4|4 4|5 4|6 5|1 5|2 5|3 5|4 5|5 5|6 6|1 6|2 6|3 6|4 6|5 6|6`},
		{`WITH c_x AS (SELECT k, v FROM (SELECT DISTINCT k, max(b,0) v FROM g ORDER BY v)) SELECT x.k, y.k FROM c_x x JOIN g y WHERE y.a IS NOT NULL ORDER BY x.k`, `1|1 1|2 1|3 1|5 1|6 2|1 2|2 2|3 2|5 2|6 3|1 3|2 3|3 3|5 3|6 4|1 4|2 4|3 4|5 4|6 5|1 5|2 5|3 5|5 5|6 6|1 6|2 6|3 6|5 6|6`},
		{`WITH c_x AS (SELECT k, v FROM (SELECT DISTINCT k, max(b,0) v FROM g)) SELECT x.k, y.k FROM c_x x JOIN g y ON 1 WHERE y.a IS NOT NULL ORDER BY x.k`, `1|1 1|2 1|3 1|5 1|6 2|1 2|2 2|3 2|5 2|6 3|1 3|2 3|3 3|5 3|6 4|1 4|2 4|3 4|5 4|6 5|1 5|2 5|3 5|5 5|6 6|1 6|2 6|3 6|5 6|6`},
		{`SELECT x.k, y.k, row_number() OVER () FROM (SELECT a k, a v FROM t) x LEFT JOIN (SELECT k, v FROM (SELECT a+0 k, a v FROM t WHERE a>1 ORDER BY v, k DESC)) y ON x.k = y.v+0 WHERE y.k > 1 ORDER BY x.v LIMIT 4`, `2|2|1 3|3|2 4|4|3 5|5|4`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT a k, a*2 v FROM t ORDER BY k DESC LIMIT 10) SELECT x.k, count(y.k), group_concat(y.v) FROM c_x x, (SELECT k, v FROM (SELECT a+0 k, a v FROM t ORDER BY k DESC LIMIT 10)) y WHERE 1 AND ( x.k > 1) GROUP BY x.k ORDER BY x.k`, `5|5|5,4,3,2,1 4|5|5,4,3,2,1 3|5|5,4,3,2,1 2|5|5,4,3,2,1`},
		{`SELECT group_concat(x.k), group_concat(y.k) FROM (SELECT a+0 k, a v FROM t ORDER BY k DESC LIMIT 10) x LEFT JOIN (SELECT k, v FROM (SELECT DISTINCT k, a v FROM h LIMIT 4) ORDER BY v DESC) y ON y.v = x.k WHERE y.v/2 = 0.5 OR y.k > 1 LIMIT 3`, `4,3,2|2,3,4`},
		{`SELECT x.k, y.k, lag(y.k) OVER () FROM (SELECT k, a v FROM h) x LEFT JOIN (SELECT k, b v FROM g UNION ALL SELECT a, a FROM t ORDER BY 2) y ON x.k = y.k WHERE y.v/2 = 0.5 OR y.k > 1 ORDER BY x.k`, `1|1|4 2|2|1 2|2|2 3|3|5 3|3|3 4|4| 4|4|6 5|5|2 5|5|4 6|6|3`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT a k, a*2 v FROM t ORDER BY k DESC LIMIT 10) SELECT x.k, count(y.k), group_concat(y.v) FROM c_x x, (SELECT k, v FROM (SELECT a+0 k, a v FROM t ORDER BY k DESC LIMIT 10)) y WHERE x.k > 1 GROUP BY x.k ORDER BY x.k`, `5|5|5,4,3,2,1 4|5|5,4,3,2,1 3|5|5,4,3,2,1 2|5|5,4,3,2,1`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT a k, a*2 v FROM t ORDER BY k DESC LIMIT 10) SELECT x.k, count(y.k), group_concat(y.v) FROM c_x x, (SELECT a+0 k, a v FROM t ORDER BY k DESC LIMIT 10) y WHERE x.k > 1 GROUP BY x.k ORDER BY x.k`, `5|5|5,4,3,2,1 4|5|5,4,3,2,1 3|5|5,4,3,2,1 2|5|5,4,3,2,1`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT a k, a*2 v FROM t ORDER BY k DESC LIMIT 10) SELECT x.k, count(y.k), group_concat(y.v) FROM c_x x, (SELECT a k, a v FROM t) y WHERE x.k > 1 GROUP BY x.k ORDER BY x.k`, `5|5|1,2,3,4,5 4|5|1,2,3,4,5 3|5|1,2,3,4,5 2|5|1,2,3,4,5`},
		{`SELECT x.k, count(y.k), group_concat(y.v) FROM (SELECT a k, a*2 v FROM t ORDER BY k DESC LIMIT 10) x, (SELECT k, v FROM (SELECT a+0 k, a v FROM t ORDER BY k DESC LIMIT 10)) y WHERE x.k > 1 GROUP BY x.k ORDER BY x.k`, `5|5|5,4,3,2,1 4|5|5,4,3,2,1 3|5|5,4,3,2,1 2|5|5,4,3,2,1`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT a k, a*2 v FROM t ORDER BY k DESC LIMIT 10) SELECT x.k, count(y.k), group_concat(y.v) FROM c_x x, (SELECT k, v FROM (SELECT a+0 k, a v FROM t ORDER BY k DESC LIMIT 10)) y WHERE x.k > 1 GROUP BY x.k`, `5|5|5,4,3,2,1 4|5|5,4,3,2,1 3|5|5,4,3,2,1 2|5|5,4,3,2,1`},
		{`SELECT x.k, y.k FROM (SELECT k, a v FROM h) x LEFT JOIN (SELECT k, b v FROM g UNION ALL SELECT a, a FROM t ORDER BY 2) y ON x.k = y.k WHERE y.v/2 = 0.5 OR y.k > 1 ORDER BY x.k`, `1|1 2|2 2|2 3|3 3|3 4|4 4|4 5|5 5|5 6|6`},
		{`SELECT x.k, y.k, lag(y.k) OVER () FROM h x JOIN (SELECT k, b v FROM g UNION ALL SELECT a, a FROM t ORDER BY 2) y ON x.k = y.k WHERE y.v/2 = 0.5 OR y.k > 1 ORDER BY x.k`, `1|1|4 2|2|1 2|2|2 3|3|5 3|3|3 4|4| 4|4|6 5|5|2 5|5|4 6|6|3`},
		{`SELECT y.k, lag(y.k) OVER () FROM (SELECT k, b v FROM g UNION ALL SELECT a, a FROM t ORDER BY 2) y WHERE y.v/2 = 0.5 OR y.k > 1`, `4| 1|4 2|1 2|2 5|2 3|5 3|3 6|3 4|6 5|4`},
		{`SELECT x.k, y.k, typeof(y.v), lag(y.k) OVER () FROM h x JOIN (SELECT k, b v FROM g UNION ALL SELECT a, a FROM t) y ON x.k = y.k WHERE y.v/2 = 0.5 OR y.k > 1 ORDER BY x.k`, `1|1|real| 2|2|real|1 2|2|real|6 3|3|real|2 3|3|real|2 4|4|null|3 4|4|real|3 5|5|real|4 5|5|real|4 6|6|real|5`},
		{`SELECT x.k, y.k, typeof(y.v) FROM h x JOIN (SELECT k, b v FROM g UNION ALL SELECT a, a FROM t ORDER BY 2) y ON x.k = y.k WHERE y.v/2 = 0.5 OR y.k > 1 ORDER BY x.k`, `1|1|real 2|2|real 2|2|real 3|3|real 3|3|real 4|4|null 4|4|real 5|5|real 5|5|real 6|6|real`},
	} {
		_, rows, err := p.Query(tc.q)
		if err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		if got := renderShell(rows); got != tc.want {
			t.Errorf("%s:\n got  %s\n want %s", tc.q, got, tc.want)
		}
		_, rows, err = n.Query(tc.q, nil)
		if err != nil {
			t.Errorf("session: %s: %v", tc.q, err)
			continue
		}
		if got := renderShell(rows); got != tc.want {
			t.Errorf("session: %s:\n got  %s\n want %s", tc.q, got, tc.want)
		}
	}
}

// TestFlatPlanIndexWalk pins a bare column's group row where C flattens a
// subquery this engine keeps and walks its table by an index, under a bare
// "*" over unnamed subqueries. Every answer is C SQLite 3.53.3's.
func TestFlatPlanIndexWalk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path,
		`CREATE TABLE t1(c PRIMARY KEY, a TEXT(10000), b TEXT(10000))`,
		`INSERT INTO t1(c) VALUES (5),(1),(9),(3)`,
		`CREATE VIEW v1 AS SELECT c+222 AS y FROM t1`,
	)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, tc := range []struct{ q, want string }{
		{`SELECT * FROM (SELECT 111 AS x) LEFT JOIN (SELECT c+222 AS y FROM t1) WHERE y > 200 GROUP BY 1`, `111|223`},
		{`SELECT * FROM (SELECT 111 AS x) LEFT JOIN (SELECT c+222 AS y FROM t1) WHERE y > 224 GROUP BY 1`, `111|225`},
		{`SELECT * FROM (SELECT 111 AS x) JOIN (SELECT c+222 AS y FROM t1) WHERE y > 200 GROUP BY 1`, `111|223`},
		{`SELECT * FROM (SELECT 111 AS x) LEFT JOIN v1 WHERE y > 200 GROUP BY 1`, `111|223`},
	} {
		_, rows, err := p.Query(tc.q)
		if err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		if got := renderShell(rows); got != tc.want {
			t.Errorf("%s:\n got  %s\n want %s", tc.q, got, tc.want)
		}
	}
}

// TestLeftJoinOnTermLeavesLeftTable pins the rowid walk of a LEFT JOIN's
// left table whose column an ON term compares with a constant: the term
// drives no index there (whereexpr.c:1574). The answer is C SQLite 3.53.3's.
func TestLeftJoinOnTermLeavesLeftTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path,
		`CREATE TABLE t(a, b, c)`,
		`INSERT INTO t VALUES (3,'x',10),(1,'Y',20),(2,'x',30),(2,'z',40),(NULL,'w',50),(1.0,'X',60)`,
		`CREATE INDEX i1 ON t(a,b,c)`,
	)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, q := range []string{
		`SELECT u.c FROM t AS u LEFT JOIN t AS d ON u.a=99`,
		`SELECT u.c FROM t AS u LEFT JOIN (SELECT * FROM t) AS d ON u.a=99`,
		`SELECT u.c FROM t AS u LEFT JOIN t AS d ON u.a IN (98,99)`,
	} {
		_, rows, err := p.Query(q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
			continue
		}
		if got, want := renderShell(rows), `10 20 30 40 50 60`; got != want {
			t.Errorf("%s:\n got  %s\n want %s", q, got, want)
		}
	}
}
