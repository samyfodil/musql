package engine

import (
	"errors"
	"path/filepath"
	"testing"
)

// TestSubqueryOrderOmitted pins rows whose order follows from C deleting a
// FROM-clause subquery's ORDER BY (tag-select-0230) and from a LEFT JOIN a
// WHERE term turns into an inner join before the plan. The first four are
// issue #556's; every answer is C SQLite 3.53.3's.
func TestSubqueryOrderOmitted(t *testing.T) {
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
		{`SELECT typeof(y) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY z) c LEFT JOIN t ON t.a = c.z LIMIT 3`, `real real real`},
		{`WITH c AS NOT MATERIALIZED (SELECT k, coalesce(b,0) y, b z, p FROM g LIMIT 5) SELECT quote(coalesce(z,0)), quote(c.k) FROM (SELECT a FROM t ORDER BY a DESC) t LEFT JOIN c ON t.a >= c.k LIMIT 3`, `1.0|1 1.0|1 2.0|2`},
		{`SELECT quote(y) FROM (SELECT a FROM t ORDER BY a DESC) t LEFT JOIN (SELECT k, max(b,0) y, b z FROM g NOT INDEXED ORDER BY 2 LIMIT 4) c ON c.k = t.a LIMIT 3`, `1 2 NULL`},
		{`SELECT typeof(lag(z*1) OVER (PARTITION BY y/2)), lag(z+0,1,0) OVER ()+0, quote(y/2), quote(abs(y)) FROM t LEFT JOIN (SELECT k, b AS z, a AS y FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0 WHERE y/2 = 0.5 OR c.k > 1 ORDER BY y/2, c.k`, `null|2.5|NULL|NULL real|3.0|1|2 null||1|3 null|0|1.25|2.5`},
		{`SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb), g g2 WHERE g2.k=1`, `1.0|1|1|1|1.0|1 2.0|1|1|1|1.0|1 3.0|1|1|1|1.0|1 3.0|1|1|1|1.0|1 3.0|1|1|1|1.0|1 4.0|1|1|1|1.0|1`},
		{`SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb) ORDER BY 1 DESC`, `4.0|1 3.0|1 3.0|1 3.0|1 2.0|1 1.0|1`},
		{`SELECT * FROM (SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb)) x, g g2 WHERE g2.k=1`, `1.0|1|1|1|1.0|1 2.0|1|1|1|1.0|1 3.0|1|1|1|1.0|1 3.0|1|1|1|1.0|1 3.0|1|1|1|1.0|1 4.0|1|1|1|1.0|1`},
		{`SELECT * FROM (SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb)) x ORDER BY 1`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c, c c2 WHERE c.mb=c2.mb`, `1.0|1|1.0|1 2.0|1|2.0|1 3.0|1|3.0|1 3.0|1|3.0|1 3.0|1|3.0|1 3.0|1|3.0|1 3.0|1|3.0|1 3.0|1|3.0|1 3.0|1|3.0|1 3.0|1|3.0|1 3.0|1|3.0|1 4.0|1|4.0|1`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY k DESC) c, t LIMIT 3`, `1|1 1|2 1|3`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY k DESC) c LEFT JOIN t ON t.a=c.k LIMIT 3`, `1|1 2|2 3|3`},
		{`SELECT c.k, t.a FROM (SELECT k, b z FROM g ORDER BY k DESC) c LEFT JOIN t ON t.a=c.z LIMIT 3`, `1|1 2|2 3|3`},
		{`SELECT c.k, t.a FROM (SELECT k, coalesce(b,0) y FROM g ORDER BY k DESC) c LEFT JOIN t ON t.a=c.k LIMIT 3`, `1|1 2|2 3|3`},
		{`SELECT typeof(y) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY z) c LEFT JOIN t ON t.a = c.k LIMIT 3`, `real real real`},
		{`SELECT typeof(y) FROM (SELECT k, coalesce(a,0) y, a z FROM g ORDER BY z) c LEFT JOIN t ON t.a = c.z LIMIT 3`, `integer integer integer`},
		{`SELECT y FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY z) c LEFT JOIN t ON t.a = c.z LIMIT 3`, `1.0 2.0 3.0`},
		{`SELECT typeof(y) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY z) c JOIN t ON t.a = c.z LIMIT 3`, `real real real`},
		{`SELECT t.a FROM (SELECT a FROM t ORDER BY a DESC) t LEFT JOIN g c ON t.a >= c.k LIMIT 3`, `1 2 2`},
		{`SELECT t.a FROM (SELECT a FROM t ORDER BY a DESC) t LEFT JOIN (SELECT k FROM g LIMIT 5) c ON t.a >= c.k LIMIT 3`, `1 2 2`},
		{`SELECT t.a FROM (SELECT a FROM t ORDER BY a DESC) t JOIN (SELECT k FROM g LIMIT 5) c ON t.a >= c.k LIMIT 3`, `1 2 3`},
		{`SELECT t.a FROM (SELECT a FROM t ORDER BY a DESC) t, (SELECT k FROM g LIMIT 5) c LIMIT 3`, `1 2 3`},
		{`SELECT t.a, c.k FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0 WHERE c.k > 1`, `5|5 4|4 3|3 2|2`},
		{`SELECT t.a, c.k FROM t JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0 WHERE c.k > 1`, `5|5 4|4 3|3 2|2`},
		{`SELECT t.a, c.k FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0`, `1|1 2|2 3|3 4|4 5|5`},
		{`SELECT t.a, c.k FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k WHERE c.k > 1`, `2|2 3|3 4|4 5|5`},
		{`SELECT t.a, c.k FROM t LEFT JOIN (SELECT k, a y FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0 WHERE y/2 = 0.5 OR c.k > 1`, `5|5 4|4 3|3 2|2`},
		{`SELECT t.a, c.k, lag(c.k) OVER () FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0 WHERE c.k > 1`, `5|5| 4|4|5 3|3|4 2|2|3`},
		{`SELECT c.k, t.a FROM (SELECT DISTINCT k FROM g ORDER BY k DESC) c, t LIMIT 3`, `1|1 1|2 1|3`},
		{`SELECT c.k, t.a FROM (SELECT DISTINCT k FROM g ORDER BY k DESC) c LEFT JOIN t ON t.a=c.k LIMIT 3`, `1|1 2|2 3|3`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY k DESC) c LEFT JOIN t ON t.a=c.k`, `1|1 2|2 3|3 4|4 5|5 6|`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY k DESC) c LEFT JOIN t ON t.a=c.k ORDER BY t.a`, `6| 1|1 2|2 3|3 4|4 5|5`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY p DESC) c LEFT JOIN t ON t.a=c.k`, `1|1 2|2 3|3 4|4 5|5 6|`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g WHERE a>1 ORDER BY p DESC) c LEFT JOIN t ON 1`, `2|1 2|2 2|3 2|4 2|5 3|1 3|2 3|3 3|4 3|5 5|1 5|2 5|3 5|4 5|5 6|1 6|2 6|3 6|4 6|5`},
		{`SELECT c.a, t.k FROM (SELECT a FROM t ORDER BY a DESC) c LEFT JOIN g t ON t.k=c.a`, `1|1 2|2 3|3 4|4 5|5`},
		{`SELECT c.a, t.k FROM (SELECT a FROM t ORDER BY a DESC) c LEFT JOIN g t ON t.k=c.a LEFT JOIN t u ON u.a=t.k`, `1|1 2|2 3|3 4|4 5|5`},
		{`SELECT c.a, t.k FROM g t LEFT JOIN (SELECT a FROM t ORDER BY a DESC) c ON t.k>=c.a`, `1|1 1|2 2|2 1|3 2|3 3|3 1|4 2|4 3|4 4|4 1|5 2|5 3|5 4|5 5|5 1|6 2|6 3|6 4|6 5|6`},
		{`SELECT c.a, t.k FROM g t LEFT JOIN (SELECT a+1 a FROM t ORDER BY a DESC) c ON t.k>=c.a`, `|1 2|2 2|3 3|3 2|4 3|4 4|4 2|5 3|5 4|5 5|5 2|6 3|6 4|6 5|6 6|6`},
		{`SELECT c.a, t.k FROM g t JOIN (SELECT a+1 a FROM t ORDER BY a DESC) c ON t.k>=c.a`, `2|2 2|3 2|4 2|5 2|6 3|3 3|4 3|5 3|6 4|4 4|5 4|6 5|5 5|6 6|6`},
		{`SELECT c.k, t.a FROM vg c LEFT JOIN t ON t.a=c.k`, `1|1 2|2 3|3 4|4 5|5 6|`},
		{`SELECT c.k, t.a FROM t LEFT JOIN vg c ON t.a>=c.k`, `1|1 1|2 2|2 1|3 2|3 3|3 1|4 2|4 3|4 4|4 1|5 2|5 3|5 4|5 5|5`},
		{`SELECT c.k, t.a FROM vt t LEFT JOIN g c ON t.a>=c.k`, `1|1 1|2 2|2 1|3 2|3 3|3 1|4 2|4 3|4 4|4 1|5 2|5 3|5 4|5 5|5`},
		{`SELECT c.k, t.a FROM vt t LEFT JOIN vg c ON t.a>=c.k`, `1|1 1|2 2|2 1|3 2|3 3|3 1|4 2|4 3|4 4|4 1|5 2|5 3|5 4|5 5|5`},
		{`WITH c AS (SELECT k FROM g ORDER BY k DESC) SELECT c.k, t.a FROM c LEFT JOIN t ON t.a=c.k`, `1|1 2|2 3|3 4|4 5|5 6|`},
		{`WITH c AS (SELECT k FROM g ORDER BY k DESC) SELECT c.k, t.a FROM t LEFT JOIN c ON t.a>=c.k`, `1|1 1|2 2|2 1|3 2|3 3|3 1|4 2|4 3|4 4|4 1|5 2|5 3|5 4|5 5|5`},
		{`WITH c AS MATERIALIZED (SELECT k FROM g ORDER BY k DESC) SELECT c.k, t.a FROM c LEFT JOIN t ON t.a=c.k`, `6| 5|5 4|4 3|3 2|2 1|1`},
		{`WITH c AS NOT MATERIALIZED (SELECT k FROM g ORDER BY k DESC) SELECT c.k, t.a FROM c LEFT JOIN t ON t.a=c.k`, `1|1 2|2 3|3 4|4 5|5 6|`},
		{`WITH c AS (SELECT k FROM g ORDER BY k DESC) SELECT c.k, t.a, d.k FROM c LEFT JOIN t ON t.a=c.k LEFT JOIN c d ON d.k=t.a+1`, `1|1|2 2|2|3 3|3|4 4|4|5 5|5|6 6||`},
		{`WITH c AS (SELECT k FROM g ORDER BY k DESC) SELECT c.k, d.k FROM c LEFT JOIN c d ON d.k>=c.k+3`, `1|4 1|5 1|6 2|5 2|6 3|6 4| 5| 6|`},
		{`WITH c AS (SELECT k FROM g ORDER BY k DESC) SELECT c.k, d.k FROM c, c d WHERE d.k>=c.k+3`, `1|4 1|5 1|6 2|5 2|6 3|6`},
		{`SELECT c.k FROM (SELECT k FROM g ORDER BY p DESC) c ORDER BY c.k>3`, `1 2 3 4 5 6`},
		{`SELECT c.k FROM (SELECT DISTINCT k FROM g ORDER BY p DESC) c ORDER BY c.k>3`, `1 2 3 4 5 6`},
		{`SELECT c.k FROM (SELECT k, random() FROM g ORDER BY p DESC) c ORDER BY c.k>3`, `1 2 3 4 5 6`},
		{`SELECT c.k, sum(t.a) FROM (SELECT k FROM g ORDER BY k DESC) c LEFT JOIN t ON t.a<=c.k GROUP BY c.k>3`, `3|10 6|40`},
		{`SELECT c.k, group_concat(t.a) FROM (SELECT k FROM g ORDER BY k DESC) c LEFT JOIN t ON t.a=c.k`, `6|5,4,3,2,1`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY k DESC) c RIGHT JOIN t ON t.a=c.k`, `1|1 2|2 3|3 4|4 5|5`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY k DESC) c FULL JOIN t ON t.a=c.k`, `1|1 2|2 3|3 4|4 5|5 6|`},
		{`SELECT c.k, t.a FROM t FULL JOIN (SELECT k FROM g ORDER BY k DESC) c ON t.a=c.k`, `1|1 2|2 3|3 4|4 5|5 6|`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY k DESC) c CROSS JOIN t WHERE t.a=c.k`, `1|1 2|2 3|3 4|4 5|5`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g UNION ALL SELECT a FROM t ORDER BY 1 DESC) c LEFT JOIN t ON t.a=c.k`, `1|1 2|2 3|3 4|4 5|5 6| 1|1 2|2 3|3 4|4 5|5`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g UNION SELECT a FROM t ORDER BY 1 DESC) c LEFT JOIN t ON t.a=c.k`, `1|1 2|2 3|3 4|4 5|5 6|`},
		{`SELECT c.k, t.a FROM (SELECT max(k) k FROM g GROUP BY p ORDER BY 1 DESC) c LEFT JOIN t ON t.a=c.k`, `6| 5|5 2|2`},
		{`SELECT c.k, t.a FROM (SELECT k FROM (SELECT k FROM g ORDER BY k DESC) ORDER BY k%2) c LEFT JOIN t ON t.a=c.k`, `1|1 2|2 3|3 4|4 5|5 6|`},
		{`SELECT c.k, t.a, row_number() OVER () FROM (SELECT k FROM g ORDER BY k DESC) c LEFT JOIN t ON t.a=c.k`, `6||1 5|5|2 4|4|3 3|3|4 2|2|5 1|1|6`},
		{`SELECT t.a, c.k, lag(c.k) OVER () FROM t JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0 WHERE c.k > 1`, `5|5| 4|4|5 3|3|4 2|2|3`},
		{`SELECT t.a, c.k, lag(c.k) OVER () FROM t JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0`, `5|5| 4|4|5 3|3|4 2|2|3 1|1|2`},
		{`SELECT t.a, c.k, lag(c.k) OVER () FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0`, `1|1| 2|2|1 3|3|2 4|4|3 5|5|4`},
		{`SELECT t.a, c.k FROM t JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0`, `5|5 4|4 3|3 2|2 1|1`},
		{`SELECT t.a, c.k, lag(c.k) OVER () FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC) c ON t.a = c.k+0 WHERE c.k > 1`, `5|5| 4|4|5 3|3|4 2|2|3`},
		{`SELECT t.a, c.k, lag(c.k) OVER () FROM t LEFT JOIN (SELECT k FROM g LIMIT 10) c ON t.a = c.k+0 WHERE c.k > 1`, `2|2| 3|3|2 4|4|3 5|5|4`},
		{`SELECT t.a, c.k, lag(c.k) OVER () FROM t LEFT JOIN g c ON t.a = c.k+0 WHERE c.k > 1`, `2|2| 3|3|2 4|4|3 5|5|4`},
		{`SELECT t.a, c.k, lag(c.k) OVER () FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k WHERE c.k > 1`, `2|2| 3|3|2 4|4|3 5|5|4`},
		{`SELECT t.a, c.k, lag(c.k) OVER (ORDER BY t.a) FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0 WHERE c.k > 1`, `2|2| 3|3|2 4|4|3 5|5|4`},
		{`SELECT t.a, c.k, lag(c.k) OVER (PARTITION BY c.k>3) FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0 WHERE c.k > 1`, `3|3| 2|2|3 5|5| 4|4|5`},
		{`SELECT t.a, c.k, count(*) FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0 WHERE c.k > 1`, `5|5|4`},
		{`SELECT t.a, c.k, count(*) FROM t JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0 WHERE c.k > 1`, `5|5|4`},
		{`SELECT t.a, c.k, count(*) FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0`, `1|1|5`},
		{`SELECT x.* FROM (SELECT t.a, c.k FROM t LEFT JOIN (SELECT k FROM g ORDER BY k DESC LIMIT 10) c ON t.a = c.k+0 WHERE c.k > 1 ORDER BY c.k>3) x, t u WHERE u.a=1`, `5|5 4|4 3|3 2|2`},
		{`SELECT x.k, y.k FROM (SELECT a k, a v FROM vt) x JOIN (SELECT a+0 k, a v FROM t WHERE a>1 ORDER BY k DESC) y ON x.k >= y.k`, `2|2 3|2 4|2 5|2 3|3 4|3 5|3 4|4 5|4 5|5`},
		{`SELECT x.k, y.k FROM (SELECT a k, a v FROM vt) x JOIN (SELECT a+0 k, a v FROM t WHERE a>1) y ON x.k >= y.k`, `2|2 3|2 4|2 5|2 3|3 4|3 5|3 4|4 5|4 5|5`},
		{`SELECT x.k, y.k FROM (SELECT a k, a v FROM t) x JOIN (SELECT a+0 k, a v FROM t WHERE a>1) y ON x.k >= y.k`, `2|2 3|2 4|2 5|2 3|3 4|3 5|3 4|4 5|4 5|5`},
		{`SELECT x.a, y.a FROM vt x JOIN t y ON x.a >= y.a`, `1|1 2|1 2|2 3|1 3|2 3|3 4|1 4|2 4|3 4|4 5|1 5|2 5|3 5|4 5|5`},
		{`SELECT x.a, y.k FROM vt x JOIN (SELECT a+0 k, a v FROM t WHERE a>1) y ON x.a >= y.k`, `2|2 3|2 4|2 5|2 3|3 4|3 5|3 4|4 5|4 5|5`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT DISTINCT k, coalesce(b,0) v FROM g WHERE k>1), c_y AS (SELECT DISTINCT p k, a v FROM h ORDER BY k DESC) SELECT x.k, y.k, count(*) FROM c_x x JOIN c_y y ON x.k = y.v+0 WHERE y.v IS NOT NULL ORDER BY y.v/2, y.k`, `3||5`},
		{`SELECT quote(coalesce(y.v,0)), quote(x.k) FROM (SELECT a k, p v FROM h ORDER BY k%2, k) x LEFT JOIN (SELECT k, b v FROM g WHERE v IS NOT NULL) y ON x.v = y.k WHERE x.v < 4 OR y.k = 2`, `2.0|5 1.0|4 2.0|3 1.0|2 3.0|1 1.0|NULL`},
		{`SELECT x.k, y.k FROM (SELECT k, a v FROM vh) x JOIN (SELECT k, a v FROM h ORDER BY k%2, k LIMIT 10) y ON 1 ORDER BY y.k DESC`, `7|7 2|7 4|7 6|7 1|7 3|7 5|7 7|6 2|6 4|6 6|6 1|6 3|6 5|6 7|5 2|5 4|5 6|5 1|5 3|5 5|5 7|4 2|4 4|4 6|4 1|4 3|4 5|4 7|3 2|3 4|3 6|3 1|3 3|3 5|3 7|2 2|2 4|2 6|2 1|2 3|2 5|2 7|1 2|1 4|1 6|1 1|1 3|1 5|1`},
		{`SELECT x.k, y.k FROM (SELECT k, y v FROM vg) x LEFT JOIN (SELECT k, v FROM (SELECT DISTINCT k, coalesce(b,0) v FROM g ORDER BY k DESC) LIMIT 5) y ON y.v = x.k LIMIT 3`, `1| 2|2 3|3`},
		{`WITH c_x AS (SELECT DISTINCT k, a v FROM g ORDER BY k DESC LIMIT 10) SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM c_x x LEFT JOIN (SELECT a k, a v FROM t WHERE a>1 ORDER BY v LIMIT 3 OFFSET 1) y ON x.k = y.k+0 WHERE y.v IS NOT NULL ORDER BY y.k DESC`, `5||integer 4|3|null 3|0|null`},
		{`SELECT x.k, y.k FROM (SELECT a k, p v FROM h WHERE k>1 ORDER BY v, k DESC) x LEFT JOIN (SELECT k, p v FROM vh) y ON x.k >= y.k WHERE y.v/2 = 0.5 OR y.k > 1 ORDER BY y.v/2, y.k`, `4|2 3|2 2|2 3|2 4|4 4|3 3|3 3|3`},
		{`SELECT typeof(x.v), typeof(y.v), x.k FROM (SELECT DISTINCT p k, a v FROM h WHERE k>1 ORDER BY v) x LEFT JOIN (SELECT DISTINCT k, p v FROM h NOT INDEXED WHERE v IS NOT NULL ORDER BY k DESC) y ON y.v = x.k`, `integer|integer|1 integer|integer|1 integer|integer|1 integer|integer|2 integer|integer|2 integer|integer|1 integer|integer|1 integer|integer|1 integer|integer|3 null|integer|1 null|integer|1 null|integer|1 integer|null|`},
		{`SELECT x.k, y.k FROM (SELECT k, a v FROM vh) x, (SELECT k, p v FROM h LIMIT 10) y WHERE x.k = y.k AND ( x.v < 4 OR y.k = 2) LIMIT 3`, `7|7 2|2 4|4`},
		{`WITH c_y AS MATERIALIZED (SELECT k, b v FROM g WHERE k>1 ORDER BY v) SELECT typeof(x.v), typeof(y.v), x.k FROM (SELECT k, a v FROM vh) x LEFT JOIN c_y y ON x.v = y.k WHERE x.v < 4 OR y.k = 2`, `integer|real|3 integer|real|4 integer|null|5 integer|real|7`},
		{`SELECT quote(coalesce(y.v,0)), quote(x.k) FROM (SELECT a k, a v FROM t) x LEFT JOIN (SELECT p k, a v FROM h NOT INDEXED WHERE k>1 ORDER BY k DESC) y ON 1 WHERE x.k > 1 ORDER BY x.v LIMIT 4`, `4|2 3|2 2|2 1|2`},
		{`SELECT x.k, quote(x.v), quote(y.v) FROM (SELECT a k, p v FROM h WHERE v IS NOT NULL) x LEFT JOIN (SELECT p k, a v FROM h UNION ALL SELECT a, a FROM t ORDER BY 2) y ON 1 LEFT JOIN t z ON z.a = x.k WHERE x.v < 4 OR y.k = 2 LIMIT 3`, `5|2|5 5|2|4 5|2|3`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT p k, a v FROM h UNION ALL SELECT a, a FROM t ORDER BY 2) SELECT x.k, y.k FROM c_x x LEFT JOIN (SELECT k, p v FROM h UNION ALL SELECT a, a FROM t) y ON x.k = y.k WHERE x.k > 1 LIMIT 3`, `2|2 2|2 2|2`},
		{`WITH c_x AS (SELECT DISTINCT k, p v FROM h ORDER BY k%2, k LIMIT 3 OFFSET 1) SELECT x.k, y.k FROM c_x x LEFT JOIN (SELECT k, p v FROM vh) y ON 1`, `4|7 4|2 4|4 4|6 4|1 4|3 4|5 6|7 6|2 6|4 6|6 6|1 6|3 6|5 1|7 1|2 1|4 1|6 1|1 1|3 1|5`},
		{`SELECT typeof(x.v), typeof(y.v), x.k FROM (SELECT p k, a v FROM h ORDER BY v, k DESC) x LEFT JOIN (SELECT k, a v FROM h WHERE v IS NOT NULL ORDER BY v, k DESC LIMIT 3 OFFSET 1) y ON x.k = y.k LIMIT 3`, `integer|null|2 integer|null|1 integer|null|2`},
		{`SELECT x.k, y.k FROM (SELECT k, b v FROM g ORDER BY v, k DESC) x LEFT JOIN (SELECT a+0 k, a v FROM t WHERE a>1 LIMIT 3 OFFSET 1) y ON x.k = y.k+0 WHERE y.v/2 = 0.5 OR y.k > 1 LIMIT 3`, `3|3 4|4 5|5`},
		{`WITH c_x AS MATERIALIZED (SELECT a k, a v FROM t LIMIT 4) SELECT x.k, y.k FROM c_x x JOIN (SELECT k, p v FROM h ORDER BY v, k DESC) y ON x.k = y.v+0 WHERE x.k > 1 LIMIT 3`, `2|1 2|3 3|5`},
		{`WITH c_x AS MATERIALIZED (SELECT DISTINCT p k, a v FROM h ORDER BY 2 DESC) SELECT x.k, y.k, first_value(y.k) OVER (PARTITION BY x.v%2 ORDER BY y.k>2) FROM c_x x LEFT JOIN (SELECT a k, p v FROM h ORDER BY v, k DESC) y ON x.k >= y.k LIMIT 3`, `1|1|1 1|1|1 1|1|1`},
		{`WITH c_y AS (SELECT p k, a v FROM h ORDER BY v, k DESC LIMIT 3 OFFSET 1) SELECT x.k, y.k, lag(y.k) OVER (PARTITION BY x.k>2) FROM (SELECT a+0 k, a v FROM t WHERE a>1 ORDER BY k DESC) x LEFT JOIN c_y y ON x.k >= y.k`, `2|1| 2|2|1 5|3| 5|1|3 5|2|1 4|3|2 4|1|3 4|2|1 3|3|2 3|1|3 3|2|1`},
		{`WITH c_y AS MATERIALIZED (SELECT k, p v FROM g ORDER BY v, k DESC) SELECT x.k, y.k, lag(y.k) OVER (PARTITION BY x.k>2) FROM (SELECT k, b v FROM g ORDER BY k DESC) x LEFT JOIN c_y y ON y.v = x.k`, `2|3| 2|4|3 2|5|4 1|1|5 1|2|1 6|| 5|| 4|| 3|6|`},
		{`SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM (SELECT DISTINCT a k, a*2 v FROM t WHERE a>1 ORDER BY v LIMIT 3 OFFSET 1) x LEFT JOIN (SELECT a k, p v FROM h WHERE k>1 ORDER BY 2 DESC LIMIT 10) y ON x.k = y.k ORDER BY x.k`, `3|0|null 3|8|null 4|10|null 5|6|null`},
		{`WITH c_y AS MATERIALIZED (SELECT p k, a v FROM h ORDER BY k DESC LIMIT 10) SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM (SELECT a k, p v FROM h WHERE k>1 LIMIT 10) x LEFT JOIN c_y y ON x.k = y.k+0 WHERE y.k > 1 ORDER BY y.v/2, y.k`, `3|0|null 3|2|integer 2||null 2|1|null`},
		{`SELECT x.k, y.k, lag(y.k) OVER () FROM (SELECT k, max(b,0) v FROM g ORDER BY k%2, k LIMIT 4) x JOIN (SELECT DISTINCT k, b v FROM g WHERE k>1 ORDER BY v) y ON 1 LEFT JOIN t z ON z.a = x.k WHERE y.v/2 = 0.5 OR y.k > 1 ORDER BY x.k`, `1|4|6 1|2|4 1|5|2 1|3|5 1|6|3 2|4| 2|2|4 2|5|2 2|3|5 2|6|3 4|4|6 4|2|4 4|5|2 4|3|5 4|6|3 6|4|6 6|2|4 6|5|2 6|3|5 6|6|3`},
		{`WITH c_y AS (SELECT k, max(b,0) v FROM g WHERE v IS NOT NULL ORDER BY v) SELECT x.k, y.k, first_value(y.k) OVER (PARTITION BY x.v%2 ORDER BY y.k>2) FROM (SELECT k, p v FROM h UNION SELECT a, a FROM t) x JOIN c_y y ON x.k = y.k WHERE x.v < 4 OR y.k = 2 LIMIT 3`, `1|1|1 2|2|1 3|3|1`},
		{`WITH c_x AS (SELECT k, max(b,0) v FROM g ORDER BY v, k DESC LIMIT 4) SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM c_x x JOIN (SELECT k, coalesce(b,0) v FROM g WHERE v IS NOT NULL ORDER BY v, k DESC LIMIT 10) y ON y.v = x.k`, `1|0|null 2|1|null 4|2|null`},
		{`SELECT quote(coalesce(y.v,0)), quote(x.k) FROM (SELECT DISTINCT a k, a v FROM t WHERE a>1 ORDER BY v LIMIT 4) x JOIN (SELECT a k, a v FROM vt) y ON x.k = y.v+0`, `2|2 3|3 4|4 5|5`},
		{`SELECT x.k, y.k, count(*) FROM (SELECT k, y v FROM vg) x LEFT JOIN (SELECT a+0 k, a v FROM t UNION ALL SELECT a, a FROM t ORDER BY 1 DESC) y ON x.k >= y.k`, `1|1|40`},
		{`SELECT x.k, y.k FROM (SELECT a k, p v FROM h WHERE k>1 LIMIT 4) x LEFT JOIN (SELECT k, p v FROM g WHERE v IS NOT NULL ORDER BY v, k DESC) y ON x.k = y.v+0 WHERE y.v IS NOT NULL ORDER BY x.v LIMIT 4`, `2|3 2|4 2|5 3|6`},
		{`WITH c_y AS MATERIALIZED (SELECT k, p v FROM h ORDER BY v LIMIT 10) SELECT quote(coalesce(y.v,0)), quote(x.k) FROM (SELECT k, a v FROM vh) x LEFT JOIN c_y y ON x.k = y.k+0 WHERE x.k > 1 LIMIT 3`, `1|2 2|3 1|4`},
		{`SELECT x.k, y.k FROM (SELECT DISTINCT k, a v FROM h NOT INDEXED ORDER BY k DESC) x LEFT JOIN (SELECT p k, a v FROM h WHERE v IS NOT NULL LIMIT 4) y ON x.k >= y.k WHERE x.k > 1 ORDER BY y.k DESC`, `2|2 2|2 3|2 3|2 4|2 4|2 5|2 5|2 6|2 6|2 7|2 7|2 2|1 2|1 3|1 3|1 4|1 4|1 5|1 5|1 6|1 6|1 7|1 7|1`},
		{`WITH c_y AS (SELECT k, a v FROM g WHERE k>1 ORDER BY k DESC) SELECT typeof(x.v), typeof(y.v), x.k FROM (SELECT k, v FROM (SELECT DISTINCT a k, p v FROM h ORDER BY k DESC) LIMIT 5) x JOIN c_y y ON x.k >= y.k LEFT JOIN t z ON z.a = x.k WHERE x.k > 1`, `integer|integer|5 integer|integer|5 integer|null|5 integer|real|5 integer|integer|4 integer|integer|4 integer|null|4 integer|integer|3 integer|integer|3 null|integer|3 null|integer|3 integer|integer|2`},
		{`SELECT x.k, y.k FROM (SELECT k, p v FROM vh) x LEFT JOIN (SELECT a k, a*2 v FROM t WHERE a>1 ORDER BY v) y ON y.v = x.k WHERE y.v/2 = 0.5 OR y.k > 1`, `4|2 6|3`},
		{`WITH c_y AS (SELECT a k, p v FROM h ORDER BY k%2, k LIMIT 4) SELECT quote(coalesce(y.v,0)), quote(x.k) FROM (SELECT k, p v FROM vh) x, c_y y WHERE x.k = y.v+0 AND ( y.v IS NOT NULL) ORDER BY x.k`, `1|1 1|1 1|1 3|3`},
		{`WITH c_y AS (SELECT a k, a*2 v FROM t ORDER BY v LIMIT 4) SELECT x.k, y.k FROM (SELECT a k, a v FROM vt) x LEFT JOIN c_y y ON 1 WHERE x.v < 4 OR y.k = 2`, `1|1 1|2 1|3 1|4 2|1 2|2 2|3 2|4 3|1 3|2 3|3 3|4 4|2 5|2`},
		{`WITH c_x AS (SELECT a+0 k, a v FROM t ORDER BY k DESC) SELECT x.k, quote(x.v), quote(y.v) FROM c_x x LEFT JOIN (SELECT a k, a v FROM t ORDER BY k DESC) y ON 1 WHERE y.v/2 = 0.5 OR y.k > 1 ORDER BY y.k DESC`, `1|1|5 2|2|5 3|3|5 4|4|5 5|5|5 1|1|4 2|2|4 3|3|4 4|4|4 5|5|4 1|1|3 2|2|3 3|3|3 4|4|3 5|5|3 1|1|2 2|2|2 3|3|2 4|4|2 5|5|2`},
		{`SELECT x.k, quote(x.v), quote(y.v) FROM (SELECT a k, p v FROM h ORDER BY v) x LEFT JOIN (SELECT a k, p v FROM h WHERE k>1 ORDER BY v, k DESC LIMIT 10) y ON x.k = y.v+0 WHERE y.k IS NULL`, `5|2|NULL 4|1|NULL 1|3|1 |1|NULL`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT k, p v FROM g ORDER BY v) SELECT x.k, y.k FROM c_x x JOIN (SELECT a k, a v FROM vt) y ON x.k = y.k`, `1|1 2|2 3|3 4|4 5|5`},
		{`SELECT x.k, y.k FROM (SELECT k, a v FROM vh) x JOIN (SELECT k, v FROM (SELECT a+0 k, a v FROM t WHERE a>1) LIMIT 5) y ON y.v = x.k LEFT JOIN t z ON z.a = x.k WHERE y.k > 1 LIMIT 3`, `2|2 3|3 4|4`},
		{`SELECT x.k, y.k FROM (SELECT k, a v FROM g) x LEFT JOIN (SELECT k, b v FROM g ORDER BY k DESC) y ON 1 WHERE y.k > 1`, `1|2 1|3 1|4 1|5 1|6 2|2 2|3 2|4 2|5 2|6 3|2 3|3 3|4 3|5 3|6 4|2 4|3 4|4 4|5 4|6 5|2 5|3 5|4 5|5 5|6 6|2 6|3 6|4 6|5 6|6`},
		{`SELECT x.k, y.k FROM (SELECT k, a v FROM g) x LEFT JOIN (SELECT DISTINCT k, coalesce(b,0) v FROM g ORDER BY k DESC) y ON x.k >= y.k ORDER BY x.k`, `1|1 2|1 2|2 3|1 3|2 3|3 4|1 4|2 4|3 4|4 5|1 5|2 5|3 5|4 5|5 6|1 6|2 6|3 6|4 6|5 6|6`},
		{`WITH c_y AS NOT MATERIALIZED (SELECT k, a v FROM g WHERE v IS NOT NULL ORDER BY k DESC) SELECT typeof(x.v), typeof(y.v), x.k FROM (SELECT a k, p v FROM h ORDER BY 2 DESC LIMIT 3 OFFSET 1) x LEFT JOIN c_y y ON 1 WHERE y.v/2 = 0.5 OR y.k > 1`, `integer|integer|3 integer|integer|3 integer|real|3 integer|integer|3 integer|integer|5 integer|integer|5 integer|real|5 integer|integer|5 integer|integer| integer|integer| integer|real| integer|integer|`},
		{`WITH c_y AS (SELECT a k, p v FROM h WHERE k>1 ORDER BY v, k DESC LIMIT 3 OFFSET 1) SELECT x.k, quote(x.v), quote(y.v) FROM (SELECT p k, a v FROM h ORDER BY k%2, k) x LEFT JOIN c_y y ON x.k = y.k+0 ORDER BY y.v/2, y.k`, `1|4|NULL 1|2|NULL 3|1|NULL 1|NULL|NULL |3|NULL 2|5|1 2|3|1`},
		{`WITH c_y AS MATERIALIZED (SELECT a k, a*2 v FROM t WHERE a>1 ORDER BY v, k DESC LIMIT 10) SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM (SELECT p k, a v FROM h WHERE k>1 LIMIT 10) x LEFT JOIN c_y y ON x.v = y.k WHERE y.v/2 = 0.5 OR y.k > 1`, `1|0|null 2|2|null |3|integer 1|3|null`},
		{`SELECT x.k, y.k, first_value(y.k) OVER (PARTITION BY x.v%2 ORDER BY y.k>2) FROM (SELECT a k, a*2 v FROM t UNION ALL SELECT a, a FROM t) x LEFT JOIN (SELECT k, v FROM (SELECT DISTINCT a k, p v FROM h WHERE k>1 ORDER BY 2 DESC LIMIT 4) ORDER BY v DESC) y ON x.k = y.k WHERE x.k > 1 ORDER BY y.k DESC`, `4|4| 4|4| 3|3| 3|3| 2|2| 2|2| 5|| 5||`},
		{`WITH c_x AS MATERIALIZED (SELECT k, coalesce(b,0) v FROM g WHERE k>1 ORDER BY v) SELECT x.k, y.k, lag(y.k) OVER (PARTITION BY x.k>2) FROM c_x x LEFT JOIN (SELECT k, a v FROM h WHERE k>1 ORDER BY v LIMIT 10) y ON y.v = x.k ORDER BY x.k`, `2|4| 3|3| 3|7|3 4|2| 5||2 6||7`},
		{`SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM (SELECT k, p v FROM h ORDER BY k DESC) x LEFT JOIN (SELECT k, max(b,0) v FROM g WHERE v IS NOT NULL ORDER BY v) y ON x.k = y.k ORDER BY y.v/2, y.k`, `7|0|null 4||null 1|1|null 2|2|integer 3|2|null 5|1|null 6|3|null`},
		{`WITH c_x AS (SELECT k, b v FROM g ORDER BY k DESC), c_y AS (SELECT DISTINCT a k, a v FROM t WHERE a>1 ORDER BY v LIMIT 10) SELECT x.k, y.k, lag(y.k) OVER (PARTITION BY x.k>2) FROM c_x x LEFT JOIN c_y y ON x.k = y.k+0 LEFT JOIN t z ON z.a = x.k`, `2|2| 1||2 6|| 5|5| 4|4|5 3|3|4`},
		{`SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM (SELECT k, p v FROM h ORDER BY k DESC) x LEFT JOIN (SELECT a k, a*2 v FROM t WHERE a>1 ORDER BY k DESC) y ON y.v = x.k`, `7|0|null 5||null 3|3|null 2|2|null 1|1|null 4|2|null 6|1|null`},
		{`WITH c_y AS NOT MATERIALIZED (SELECT DISTINCT k, b v FROM g NOT INDEXED ORDER BY k%2, k LIMIT 10) SELECT x.k, y.k, lag(y.k) OVER () FROM (SELECT k, p v FROM g WHERE k>1 ORDER BY k%2, k LIMIT 3 OFFSET 1) x LEFT JOIN c_y y ON x.k = y.k WHERE y.k > 1 ORDER BY x.k`, `3|3|6 4|4| 6|6|4`},
		{`SELECT x.k, y.k, lag(y.k) OVER (PARTITION BY x.k>2) FROM (SELECT k, p v FROM g ORDER BY 2 DESC LIMIT 4) x LEFT JOIN (SELECT DISTINCT k, p v FROM g WHERE v IS NOT NULL ORDER BY v, k DESC LIMIT 10) y ON x.v = y.k WHERE y.v/2 = 0.5 OR y.k > 1`, `6|3| 3|2|3 4|2|2 5|2|2`},
		{`SELECT x.k, count(y.k), group_concat(y.v) FROM (SELECT k, a v FROM g) x LEFT JOIN (SELECT a k, p v FROM h ORDER BY v, k DESC) y ON x.k >= y.k WHERE y.v/2 = 0.5 OR y.k > 1 GROUP BY x.k LIMIT 3`, `2|1|1 3|3|1,2 4|4|1,1,2`},
		{`SELECT group_concat(x.k), group_concat(y.k) FROM (SELECT k, v FROM (SELECT k, p v FROM g WHERE k>1 ORDER BY k DESC) LIMIT 5) x LEFT JOIN (SELECT k, a v FROM g) y ON 1 WHERE y.v/2 = 0.5 OR y.k > 1 ORDER BY y.v/2, y.k`, `6,6,6,6,6,5,5,5,5,5,4,4,4,4,4,3,3,3,3,3,2,2,2,2,2|2,3,4,5,6,2,3,4,5,6,2,3,4,5,6,2,3,4,5,6,2,3,4,5,6`},
		{`SELECT group_concat(x.k), group_concat(y.k) FROM (SELECT a k, a v FROM t) x LEFT JOIN (SELECT k, a v FROM h ORDER BY v, k DESC) y ON x.v = y.k WHERE y.k > 1 LIMIT 3`, `2,3,4,5|2,3,4,5`},
		{`SELECT group_concat(x.k), group_concat(y.k) FROM (SELECT k, a v FROM h WHERE k>1 ORDER BY k%2, k) x LEFT JOIN (SELECT k, a v FROM h) y ON x.k = y.k WHERE y.v/2 = 0.5 OR y.k > 1`, `2,4,6,3,5,7|2,4,6,3,5,7`},
		{`WITH c_x AS (SELECT DISTINCT k, p v FROM g WHERE v IS NOT NULL ORDER BY k%2, k LIMIT 3 OFFSET 1) SELECT x.k, y.k, count(*) FROM c_x x LEFT JOIN (SELECT DISTINCT k, p v FROM g ORDER BY k%2, k LIMIT 3 OFFSET 1) y ON x.k >= y.k WHERE y.v IS NOT NULL LIMIT 3`, `4|4|6`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT DISTINCT a k, p v FROM h ORDER BY v, k DESC LIMIT 4), c_y AS (SELECT DISTINCT k, p v FROM g ORDER BY k DESC) SELECT group_concat(x.k), group_concat(y.k) FROM c_x x LEFT JOIN c_y y ON x.k = y.k WHERE y.k > 1`, `3,4,2|3,4,2`},
		{`SELECT group_concat(x.k), group_concat(y.k) FROM (SELECT a k, a v FROM t) x LEFT JOIN (SELECT k, a v FROM h) y ON x.k = y.k WHERE y.v IS NOT NULL`, `1,2,3,4,5|1,2,3,4,5`},
		{`SELECT group_concat(x.k), group_concat(y.k) FROM (SELECT k, a v FROM h WHERE k>1) x LEFT JOIN (SELECT a k, a*2 v FROM t ORDER BY v, k DESC) y ON x.k = y.k+0 WHERE y.v/2 = 0.5 OR y.k > 1 LIMIT 3`, `2,3,4,5|2,3,4,5`},
		{`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY g.k%2, -k) c LEFT JOIN t ON t.a=c.k LIMIT 2`, `1|1 2|2`},
		{`SELECT c.v, t.a FROM (SELECT k v FROM g ORDER BY v DESC, 1) c LEFT JOIN t ON t.a=c.v LIMIT 2`, `1|1 2|2`},
		// Reduced LEFT JOINs and window queries whose subqueries C flattens,
		// passes through or keeps, each placed by C's plan.
		{`SELECT x.k, y.k, row_number() OVER () FROM (SELECT DISTINCT a+0 k, a v FROM t ORDER BY k DESC) x LEFT JOIN (SELECT k, a v FROM g) y ON x.k >= y.k WHERE y.k > 1 ORDER BY y.v/2, y.k`, `5|4|3 4|4|7 5|2|1 4|2|5 3|2|8 2|2|10 5|3|2 4|3|6 3|3|9 5|5|4`},
		{`SELECT x.k, y.k, row_number() OVER () FROM (SELECT k, a v FROM g) x LEFT JOIN (SELECT k, v FROM (SELECT DISTINCT k, p v FROM g ORDER BY k%2, k LIMIT 4) LIMIT 5) y ON x.k = y.k+0 WHERE y.v/2 = 0.5 OR y.k > 1 ORDER BY y.k DESC`, `6|6|3 4|4|2 2|2|1`},
		{`WITH c_x AS NOT MATERIALIZED (SELECT k, v FROM (SELECT DISTINCT k, max(b,0) v FROM g ORDER BY k DESC) ORDER BY v DESC) SELECT group_concat(x.k), group_concat(y.k) FROM c_x x LEFT JOIN (SELECT k, p v FROM vh) y ON x.k = y.k WHERE y.v IS NOT NULL`, `6,3,5,2,1,4|6,3,5,2,1,4`},
		{`SELECT typeof(x.v), typeof(y.v), x.k FROM (SELECT k, v FROM (SELECT k, coalesce(b,0) v FROM g ORDER BY v LIMIT 4) ORDER BY v DESC) x LEFT JOIN (SELECT k, a v FROM g NOT INDEXED WHERE v IS NOT NULL ORDER BY 2 DESC LIMIT 3 OFFSET 1) y ON x.k = y.k ORDER BY x.v LIMIT 4`, `integer|null|4 integer|null|1 integer|integer|2 real|real|5`},
		{`SELECT x.k, y.k FROM (SELECT k, v FROM (SELECT a k, a*2 v FROM t WHERE a>1 ORDER BY k DESC LIMIT 3 OFFSET 1) ORDER BY v DESC) x JOIN (SELECT k, max(b,0) v FROM g WHERE v IS NOT NULL ORDER BY v, k DESC) y ON x.k = y.k WHERE y.k IS NULL LIMIT 3`, ``},
		{`SELECT x.k, y.k, lag(y.k) OVER (PARTITION BY x.k>2) FROM (SELECT DISTINCT a k, a v FROM t WHERE a>1 ORDER BY k%2, k LIMIT 3 OFFSET 1) x LEFT JOIN (SELECT k, a v FROM g) y ON 1 WHERE y.v/2 = 0.5 OR y.k > 1 ORDER BY x.k`, `3|2|6 3|3|2 3|4|3 3|5|4 3|6|5 4|2| 4|3|2 4|4|3 4|5|4 4|6|5 5|2|6 5|3|2 5|4|3 5|5|4 5|6|5`},
		{`SELECT count(*), max(y.k), min(x.k) FROM (SELECT k, coalesce(b,0) v FROM g UNION ALL SELECT a, a FROM t ORDER BY 2) x LEFT JOIN (SELECT k, v FROM (SELECT DISTINCT k, a v FROM g) ORDER BY v DESC) y ON x.k = y.k+0 WHERE y.k IS NULL LIMIT 3`, `0||`},
		{`SELECT x.k, count(y.k), group_concat(y.v) FROM (SELECT k, a v FROM h ORDER BY k%2, k LIMIT 10) x LEFT JOIN (SELECT DISTINCT a+0 k, a v FROM t ORDER BY k%2, k LIMIT 10) y ON x.k >= y.k WHERE y.v/2 = 0.5 OR y.k > 1 GROUP BY x.k`, `2|1|2 3|2|2,3 4|3|2,4,3 5|4|2,4,3,5 6|4|2,4,3,5 7|4|2,4,3,5`},
		{`SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM (SELECT k, max(b,0) v FROM g ORDER BY k%2, k) x LEFT JOIN (SELECT k, a v FROM g) y ON x.k >= y.k WHERE y.k > 1`, `4|0|null 6||null 5|4|null 2|2.5|null 4|2|integer 4||integer 6||integer 6|4|integer 3|4|integer 3|3|integer 5|3|integer 5|2.5|integer 6|2.5|null 5|4|real 6|2.5|null`},
		{`WITH c_y AS (SELECT k, a v FROM g WHERE v IS NOT NULL ORDER BY k DESC LIMIT 4) SELECT group_concat(x.k), group_concat(y.k) FROM (SELECT a k, a v FROM vt) x LEFT JOIN c_y y ON y.v = x.k WHERE y.k > 1 LIMIT 3`, `4,3,2|6,3,2`},
		{`WITH c AS (SELECT k, b y, b z, p FROM g) SELECT z, quote(nth_value(z*1,2) OVER ()) FROM (SELECT a FROM t) t LEFT JOIN c ON t.a >= c.k WHERE z IS NOT NULL`, `1.0|1.0 1.0|1.0 2.0|1.0 1.0|1.0 2.0|1.0 3.0|1.0 1.0|1.0 2.0|1.0 3.0|1.0 1.0|1.0 2.0|1.0 3.0|1.0 2.5|1.0`},
		{`SELECT quote(y), quote(lag(y,1,0) OVER ()) FROM (SELECT a FROM t) t LEFT JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY y LIMIT 10) c ON t.a = c.k WHERE y/2 = 0.5 OR c.k > 1`, `2|0 3|2 0|3 2.5|0`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g WHERE k > 1) SELECT lag(y) OVER (), z, quote(lead(y/2.0) OVER (ORDER BY t.a DESC)/2), max(y,z)+0 FROM t LEFT JOIN c ON t.a = c.k+0 WHERE y/2 = 0.5 OR c.k > 1`, `|2.5|0.0|2.5 2.5||0.75| 0|3.0|0.5|3 3|2.0|NULL|2`},
		{`SELECT typeof(max(y,z)), quote(avg(y/2.0) OVER ()/2), quote(lag(z+0) OVER ()) FROM (SELECT a FROM t) t LEFT JOIN (SELECT k, b y, b z, p FROM g) c ON t.a = c.k+0 WHERE y/2 <> 1 ORDER BY c.k`, `real|0.54166666666666663|NULL real|0.54166666666666663|1.0 real|0.54166666666666663|3.0`},
		{`SELECT quote(lag(y+0) OVER (ORDER BY y)), quote(first_value(z) OVER ()/2), typeof(z), typeof(lag(ifnull(y,z)) OVER (ORDER BY t.a, c.k)) FROM t LEFT JOIN (SELECT k, b y, b z, p FROM g) c ON c.k = t.a WHERE y/2 <> 1`, `NULL|0.5|real|null 1.0|0.5|real|integer 2.5|0.5|real|integer`},
		{`SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM (SELECT a k, p v FROM h ORDER BY v) x JOIN (SELECT k, a v FROM h WHERE v IS NOT NULL ORDER BY 2 DESC) y ON x.k = y.k WHERE x.v < 4 OR y.k = 2 ORDER BY y.k DESC`, `5|0|null 4|2|integer 3|2|null 2|3|integer 1|1|null`},
		{`SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM (SELECT a k, p v FROM h ORDER BY v) x JOIN (SELECT k, a v FROM h WHERE a IS NOT NULL ORDER BY 2 DESC) y ON x.k = y.k WHERE x.v < 4 OR y.k = 2 ORDER BY y.k DESC`, `5|0|null 4|2|integer 3|2|null 2|3|integer 1|1|null`},
		{`SELECT x.k, lag(x.v+0,1,0) OVER ()+0, typeof(lag(y.v*1) OVER (PARTITION BY y.v/2)) FROM (SELECT a k, p v FROM h ORDER BY v) x JOIN (SELECT k, a v FROM h ORDER BY 2 DESC) y ON x.k = y.k WHERE x.v < 4 OR y.k = 2 ORDER BY y.k DESC`, `5|0|null 4|2|null 3|1|integer 2|2|null 1|1|integer`},
		// An inequality on a subquery that is scanned takes one off its estimate
		// (whereLoopOutputAdjust).
		{`SELECT group_concat(x.k), group_concat(y.k) FROM (SELECT a k, a*2 v FROM t ORDER BY k DESC LIMIT 3 OFFSET 1) x LEFT JOIN (SELECT k, v FROM (SELECT a k, a v FROM t LIMIT 10) ORDER BY v DESC) y ON y.v = x.k WHERE y.k > 1 LIMIT 3`, `4,3,2|4,3,2`},
		{`SELECT group_concat(x.k), group_concat(y.k) FROM (SELECT k, a v FROM g ORDER BY p DESC, k LIMIT 5) x JOIN (SELECT k, v FROM (SELECT k, p v FROM h LIMIT 6) ORDER BY v DESC) y ON y.v = x.k WHERE y.k >= x.k - 5 AND y.k != 3`, `1,1,1|2,4,6`},
		{`SELECT x.k, y.k, y.v FROM (SELECT k, a v FROM g ORDER BY p DESC, k LIMIT 5) x JOIN (SELECT k, v FROM (SELECT k, p v FROM h LIMIT 6) ORDER BY v DESC) y ON y.v <= x.k WHERE y.k > 2 AND y.v > 1`, `6|3|2 3|3|2 4|3|2 5|3|2`},
		{`SELECT x.k, y.k, y.v, count(*) OVER () FROM (SELECT k, a v FROM g LIMIT 5) x, (SELECT k, v FROM (SELECT k, p v FROM h LIMIT 6)) y WHERE y.k > 2 AND y.v <= x.k`, `1|4|1|14 1|6|1|14 2|4|1|14 2|6|1|14 2|3|2|14 3|4|1|14 3|6|1|14 3|3|2|14 4|4|1|14 4|6|1|14 4|3|2|14 5|4|1|14 5|6|1|14 5|3|2|14`},
		// A DISTINCT whose ORDER BY is its result list is the GROUP BY C rewrites
		// it into (tag-select-0500), and is placed by that estimate.
		{`WITH c_x AS (SELECT a k, a*2 v FROM t ORDER BY v LIMIT 3 OFFSET 1), c_y AS NOT MATERIALIZED (SELECT DISTINCT a k, a v FROM t ORDER BY v, k DESC LIMIT 10) SELECT x.k, y.k, count(*) FROM c_x x LEFT JOIN c_y y ON 1 WHERE y.k > 1 ORDER BY x.k`, `2|2|12`},
		{`WITH c_y AS MATERIALIZED (SELECT DISTINCT a k, a v FROM g ORDER BY 1 DESC, 2 DESC) SELECT x.k, y.k, total(y.v) FROM (SELECT a k, a*2 v FROM t ORDER BY v LIMIT 3 OFFSET 1) x, c_y y WHERE y.k > x.k`, `2|4|13.5`},
		{`SELECT x.k, y.v, row_number() OVER () FROM (SELECT a k, a*2 v FROM t ORDER BY v LIMIT 3 OFFSET 1) x LEFT JOIN (SELECT DISTINCT p k, a v FROM h WHERE a > 1 ORDER BY k, v LIMIT 5 OFFSET 1) y ON x.k = y.v WHERE y.k IS NOT NULL`, `2|2|1 3|3|2 4|4|3`},
		{`SELECT x.k, y.k, y.v FROM (SELECT k, a v FROM g ORDER BY p DESC, k) x LEFT JOIN (SELECT DISTINCT p k, p+0 v FROM h ORDER BY k, v) y ON x.k = y.k`, `1|1|1 2|2|2 3|3|3 4|| 5|| 6||`},
		{`WITH c_y AS MATERIALIZED (SELECT DISTINCT a k, a v FROM t ORDER BY v, k DESC LIMIT 10) SELECT x.k, y.k, total(y.v) FROM (SELECT a k, a*2 v FROM t ORDER BY v LIMIT 3 OFFSET 1) x, c_y y WHERE y.k > x.k`, `2|3|26.0`},
		{`WITH c_y AS NOT MATERIALIZED (SELECT DISTINCT p k, a v FROM h WHERE a > 1 ORDER BY k, v LIMIT 5 OFFSET 1) SELECT x.k, y.k, y.v FROM (SELECT a k FROM t) x LEFT JOIN c_y y ON 1 WHERE y.k > 1 LIMIT 7`, `1|2|3 2|2|3 3|2|3 4|2|3 5|2|3 1|2|5 2|2|5`},
		{`SELECT x.k, y.k, y.v FROM (SELECT k, a v FROM g ORDER BY p DESC, k) x LEFT JOIN (SELECT DISTINCT p k, a v FROM h WHERE a > 1 ORDER BY k, v LIMIT 5 OFFSET 1) y ON x.k = y.k`, `1|1|2 1|1|4 2|2|3 2|2|5 3|| 4|| 5|| 6||`},
		{`WITH c_y AS NOT MATERIALIZED (SELECT DISTINCT a k, p v FROM h ORDER BY v, k) SELECT x.k, y.k, y.v FROM (SELECT a k, a*2 v FROM t ORDER BY v LIMIT 3 OFFSET 1) x LEFT JOIN c_y y ON 1 WHERE y.k > 1 LIMIT 7`, `2|5|2 2|4|1 2|3|2 2|2|1 2|3| 3|5|2 3|4|1`},
		{`WITH c_y AS MATERIALIZED (SELECT DISTINCT p k, a v FROM h ORDER BY 1, 2) SELECT x.k, y.k, total(y.v) FROM (SELECT a k FROM t) x, c_y y WHERE y.k > x.k`, `1|2|10.0`},
		{`WITH c_y AS NOT MATERIALIZED (SELECT DISTINCT p k, a v FROM h ORDER BY 1, 2) SELECT x.k, y.k, y.v FROM (SELECT a k, a*2 v FROM t ORDER BY v LIMIT 3 OFFSET 1) x LEFT JOIN c_y y ON 1 WHERE y.k > 1 LIMIT 7`, `2|2|5 2|2|3 2|3|1 3|2|5 3|2|3 3|3|1 4|2|5`},
		{`SELECT x.k, y.k, count(*) FROM (SELECT a k, a*2 v FROM t ORDER BY v LIMIT 3 OFFSET 1) x LEFT JOIN (SELECT DISTINCT p k, p+0 v FROM h ORDER BY k, v) y ON 1 WHERE y.k > 1 ORDER BY x.k`, `2|2|6`},
		{`SELECT x.k, y.v, row_number() OVER () FROM (SELECT a k, a*2 v FROM t ORDER BY v LIMIT 3 OFFSET 1) x LEFT JOIN (SELECT DISTINCT a k, a v FROM g ORDER BY 1 DESC, 2 DESC) y ON x.k = y.v WHERE y.k IS NOT NULL`, `2|2|1 3|3|2 4|4|3`},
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
	// A deleted ORDER BY is resolved first: its errors are still raised.
	for _, q := range []string{
		`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY nosuch) c LEFT JOIN t ON 1`,
		`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY 5) c LEFT JOIN t ON 1`,
		`WITH c AS (SELECT k FROM g ORDER BY nosuch) SELECT c.k, t.a FROM c LEFT JOIN t ON 1`,
		`SELECT c.k, t.a FROM (SELECT k FROM g UNION SELECT a FROM t ORDER BY 3) c LEFT JOIN t ON 1`,
		`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY nosuch+1) c LEFT JOIN t ON 1`,
		`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY k+nosuch) c LEFT JOIN t ON 1`,
		`SELECT c.k, t.a FROM (SELECT k v FROM g ORDER BY 0) c LEFT JOIN t ON 1`,
		`SELECT c.k, t.a FROM (SELECT k FROM g ORDER BY nosuchfn(k)) c LEFT JOIN t ON 1`,
		`SELECT c.k, t.a FROM (SELECT k, a FROM g ORDER BY x.k) c LEFT JOIN t ON 1`,
	} {
		if _, rows, err := p.Query(q); err == nil {
			t.Errorf("%s: got %v, want an error", q, rows)
		}
	}
	// An ORDER BY C keeps holds its subquery out of an aggregate: C's rows, or
	// a decline.
	for _, tc := range []struct{ q, want string }{
		{`SELECT x.k, group_concat(y.v) FROM (SELECT k, a v FROM (SELECT k, a, p FROM h ORDER BY p, k DESC)) x JOIN (SELECT k, p v FROM h LIMIT 4) y ON x.k = y.k+0 GROUP BY x.k`, `2|1 4|1 6|1 7|`},
		{`SELECT x.k, group_concat(y.v) FROM (SELECT k, a v FROM vh) x LEFT JOIN (SELECT k, p v FROM h LIMIT 4) y ON x.k = y.k+0 WHERE y.k > 0 GROUP BY x.k`, `2|1 4|1 6|1 7|`},
		// A UNION ALL that C flattens into a window's sub-select makes it a
		// compound: a later subquery's ORDER BY sorts each arm, not the join.
		{`SELECT x.k, y.k, lag(y.k) OVER () FROM (SELECT k, a v FROM g UNION ALL SELECT a, a FROM t) x JOIN (SELECT a k, a v FROM vt) y ON x.k = y.v+0 WHERE y.k > 1`, `5|5| 4|4|5 3|3|4 2|2|3 5|5|2 4|4|5 3|3|4 2|2|3`},
		{`SELECT x.k, y.k, lag(y.k) OVER () FROM (SELECT k, a v FROM g UNION ALL SELECT a, a FROM t) x JOIN (SELECT a k, a v FROM t ORDER BY a DESC) y ON x.k = y.v+0 WHERE y.k > 1`, `5|5| 4|4|5 3|3|4 2|2|3 5|5|2 4|4|5 3|3|4 2|2|3`},
		{`SELECT x.k, y.k, lag(y.k) OVER () FROM (SELECT k, a v FROM g UNION ALL SELECT a, a FROM t) x, (SELECT a k, a v FROM vt) y WHERE x.k = y.v`, `5|5| 4|4|5 3|3|4 2|2|3 1|1|2 5|5|1 4|4|5 3|3|4 2|2|3 1|1|2`},
	} {
		_, rows, err := p.Query(tc.q)
		if errors.Is(err, errVDBEUnsupported) {
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		if got := renderShell(rows); got != tc.want {
			t.Errorf("%s:\n got  %s\n want %s", tc.q, got, tc.want)
		}
	}
}
