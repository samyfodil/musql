package compat

// Subquery read order: the order a subquery's table is read in follows the
// columns C SQLite counts as used. A result column the enclosing query never
// names is computed as NULL (disableUnusedSubqueryResultColumns), but the
// columns it read still keep the table off a covering index; a flattened
// subquery probed through an automatic index hands each probe's rows in the
// order of the other columns the statement reads (constructAutomaticIndex).

import "testing"

func subqueryReadOrderDDL(indexed bool) []string {
	ddl := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		`CREATE VIEW vq AS SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1`,
		`CREATE VIEW vx AS SELECT b v, c s, a FROM t`,
		`CREATE VIEW vk AS SELECT coalesce(d,'z') k, a FROM u`,
		`CREATE VIEW vko AS SELECT coalesce(d,'z') k, a FROM u ORDER BY d`,
		`CREATE VIEW vkn AS SELECT k, a FROM (SELECT coalesce(d,'z') k, a FROM u)`,
	}
	if indexed {
		ddl = append(ddl, `CREATE INDEX ta ON t(a)`, `CREATE INDEX tcb ON t(c,b)`, `CREATE INDEX ub ON u(a)`)
	}
	return ddl
}

// subqueryReadOrderShapes are the shapes run with and without the indexes.
var subqueryReadOrderShapes = []string{
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t LIMIT 5)`,
	`SELECT x, b FROM (SELECT a y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x FROM (SELECT a+0 y, c x, b+0 z FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x FROM (SELECT b+0 y, c x FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x FROM (SELECT abs(b) y, c x FROM t LIMIT 6)`,
	`SELECT x FROM (SELECT id+0 y, c x FROM t LIMIT 6)`,
	`SELECT y FROM (SELECT a+0 y, c||b x FROM t LIMIT 5 OFFSET 2)`,
	`SELECT y FROM (SELECT a y, c||b x FROM t LIMIT 5 OFFSET 2)`,
	`SELECT y FROM (SELECT a y, id+b x FROM t LIMIT 5 OFFSET 2)`,
	`SELECT b FROM (SELECT c||'' y, b FROM t LIMIT 5 OFFSET 2)`,
	`SELECT 1 FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT count(*) FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t) LIMIT 5 OFFSET 1`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t ORDER BY c LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t ORDER BY 1 LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t ORDER BY y LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t ORDER BY b LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t ORDER BY 2 LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t WHERE c>'W' LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t WHERE a=1 LIMIT 5 OFFSET 1)`,
	`SELECT x FROM (SELECT b+0 y, c x FROM t WHERE a=1 LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t WHERE b>2 LIMIT 5)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t UNION ALL SELECT a+1, c, b FROM t LIMIT 8 OFFSET 3)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) ORDER BY b`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) WHERE b>2`,
	`SELECT x, b FROM (SELECT DISTINCT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT (SELECT a) y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x, s.b, u.id FROM u, (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) s`,
	`SELECT x, s.b, u.id FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) s, u`,
	`SELECT x, s.b, u.id FROM u LEFT JOIN (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) s ON s.b=u.a`,
	`SELECT x, s.b, u.id FROM u JOIN (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) s ON s.b=u.a`,
	`SELECT x, s.b, u.id FROM u JOIN (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) s ON s.y=u.a`,
	`SELECT x, b, lag(b) OVER () FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x, b, lag(b) OVER () FROM (SELECT a+0 y, c x, b FROM t)`,
	`SELECT x, b, lag(b) OVER () FROM (SELECT a y, c x, b FROM t)`,
	`SELECT x, lag(b) OVER (ORDER BY x) FROM (SELECT a+0 y, c x, b FROM t LIMIT 7 OFFSET 1)`,
	`SELECT x, b, row_number() OVER () FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x, b, lag(x) OVER (PARTITION BY b) FROM (SELECT a+0 y, c x, b FROM t LIMIT 9)`,
	`SELECT group_concat(x) FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT group_concat(x), b FROM (SELECT a+0 y, c x, b FROM t LIMIT 9 OFFSET 1) GROUP BY b`,
	`SELECT x, b FROM (SELECT x, b, y FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1))`,
	`SELECT x, b FROM (SELECT x, b, y+1 z FROM (SELECT a+0 y, c x, b FROM t) LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT x, b, z FROM (SELECT a+0 z, c x, b FROM t LIMIT 6) LIMIT 5 OFFSET 1)`,
	`WITH s AS (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) SELECT x, b FROM s`,
	`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) SELECT x, b FROM s`,
	`SELECT (SELECT group_concat(x) FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)) FROM u`,
	`SELECT u.id, (SELECT group_concat(x) FROM (SELECT a+u.a y, c x, b FROM t LIMIT 5 OFFSET 1)) FROM u`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t INDEXED BY ta LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t INDEXED BY tcb LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT t.a+u.a y, t.c x, t.b FROM t, u LIMIT 9 OFFSET 1)`,
	`SELECT x, b FROM (SELECT u.d||'' y, t.c x, t.b FROM t JOIN u ON u.a=t.a LIMIT 9 OFFSET 1)`,
	`SELECT x FROM (SELECT u.d||'' y, t.c x FROM t JOIN u ON u.a=t.b LIMIT 9 OFFSET 1)`,
	`SELECT d FROM (SELECT t.b+0 y, u.d FROM u JOIN t ON u.a=t.a LIMIT 9 OFFSET 1)`,
	`SELECT d FROM (SELECT t.b+0 y, u.d FROM u LEFT JOIN t ON u.a=t.a LIMIT 9 OFFSET 1)`,
	`SELECT d FROM (SELECT t.c||'' y, u.d FROM u LEFT JOIN t ON u.a=t.a LIMIT 9 OFFSET 1)`,
	`SELECT EXISTS (SELECT x FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) WHERE x='w')`,
	`SELECT x FROM (SELECT a+0 y, c x FROM t LIMIT 5 OFFSET 1) UNION ALL SELECT x FROM (SELECT b+0 y, c x FROM t LIMIT 3)`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, x.v, x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, x.v, x.s FROM u JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u, (SELECT b v, c s, a FROM t) x WHERE x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM (SELECT b v, c s, a FROM t) x LEFT JOIN u ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM (SELECT b v, c s, a FROM t) x JOIN u ON x.a=u.a`,
	`SELECT u.id, lag(t.b) OVER (), t.c FROM u LEFT JOIN t ON t.a=u.a`,
	`SELECT u.id, t.b, t.c FROM u LEFT JOIN t ON t.a=u.a`,
	`SELECT u.id, lag(x.v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.s) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT c s, b v, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a, id FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.id) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a, id FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b+0 v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a+0 a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t WHERE b>2) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t ORDER BY c) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t LIMIT 9) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t LIMIT 9 OFFSET 2) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t ORDER BY b DESC LIMIT 9) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT DISTINCT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a AND x.v>2`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a WHERE u.d='p'`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a WHERE x.v IS NOT NULL`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.v=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a AND x.v=u.id`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.id`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x USING (a)`,
	`SELECT u.id, lag(x.v) OVER (ORDER BY u.id), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (PARTITION BY u.d), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (ORDER BY x.s), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, row_number() OVER (), x.v, x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, first_value(x.s) OVER (PARTITION BY u.id), x.v FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, group_concat(x.s) FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a GROUP BY u.id`,
	`SELECT u.id, group_concat(x.v), min(x.s) FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a GROUP BY u.id`,
	`SELECT u.id, x.v, x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a LIMIT 7 OFFSET 2`,
	`SELECT u.id, x.v, x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a ORDER BY u.id DESC`,
	`SELECT u.id, x.v, x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a ORDER BY x.v`,
	`SELECT * FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.* FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(v) OVER (), s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a ka FROM t) x ON x.ka=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s, w.d FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a LEFT JOIN u w ON w.id=x.v`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT t.b v, t.c s, t.a FROM t JOIN u w ON w.id=t.a) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM (SELECT * FROM t)) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t UNION ALL SELECT b, c, a FROM t) x ON x.a=u.a`,
	`SELECT (SELECT group_concat(x.s) FROM (SELECT b v, c s, a FROM t) x WHERE x.a=u.a) FROM u`,
	`SELECT u.id, (SELECT lag(x.v) OVER () FROM (SELECT b v, c s, a FROM t) x WHERE x.a=u.a LIMIT 1 OFFSET 2) FROM u`,
	`WITH x AS (SELECT b v, c s, a FROM t) SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a LEFT JOIN (SELECT b v, a FROM t) z ON z.a=u.id AND z.v=x.v`,
	`SELECT u.id, lag(x.d) OVER (), x.d FROM t u LEFT JOIN (SELECT d, a FROM u) x ON x.a=u.a`,
	`SELECT u.id, lag(x.d) OVER (), x.d FROM t u LEFT JOIN (SELECT d, a, id FROM u) x ON x.a=u.b`,
	`SELECT x, b FROM vq`,
	`SELECT x, b, lag(b) OVER () FROM vq`,
	`SELECT u.id, lag(vx.v) OVER (), vx.s FROM u LEFT JOIN vx ON vx.a=u.a`,
	`SELECT * FROM u LEFT JOIN vx ON vx.a=u.a`,
	`SELECT * FROM u LEFT JOIN (SELECT b+0 v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT x.*, u.id FROM u LEFT JOIN (SELECT b v, a FROM t WHERE c>'a') x ON x.a=u.a`,
	`SELECT * FROM u JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT * FROM u, (SELECT b+0 v, c s, a FROM t) x WHERE x.a=u.a`,
	`SELECT u.*, x.* FROM u LEFT JOIN (SELECT * FROM t) x ON x.a=u.a`,
	`SELECT * FROM u LEFT JOIN (SELECT c s, b v, a FROM t) x ON x.a=u.a`,
	`SELECT * FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a AND x.v>2`,
	`SELECT * FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a ORDER BY u.id`,
	`SELECT * FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a ORDER BY u.d`,
	`SELECT count(*), group_concat(x.s) FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT * FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a LIMIT 5 OFFSET 3`,
	`SELECT * FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a LEFT JOIN (SELECT d, id FROM u) w ON w.id=x.v`,
	`SELECT * FROM (SELECT d, a FROM u) w LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=w.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT coalesce(b,0) v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT 7 v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.k) OVER (), x.k FROM t u LEFT JOIN (SELECT 1 k, a, d FROM u) x ON x.a=u.a`,
	`SELECT u.id, lag(x.k) OVER (), x.k FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=u.b`,
	`SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=u.b`,
	`SELECT u.id, sum(x.v) OVER (ORDER BY u.id ROWS 1 PRECEDING), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a AND x.v>5`,
	`SELECT DISTINCT u.id, lag(x.v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), y.d FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a LEFT JOIN (SELECT d, id FROM u) y ON y.id=x.v`,
	`SELECT u.id, lag(x.v) OVER (), count(*) OVER (PARTITION BY x.s) FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a WHERE x.s IS NULL`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a ORDER BY 2, 1`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a LIMIT 6 OFFSET 2`,
	`SELECT u.id, lag(x.v) OVER w, lead(x.s) OVER w FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a WINDOW w AS (PARTITION BY u.a)`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT t.b v, t.c s, t.a FROM t) x ON x.a=u.a LEFT JOIN t z ON z.id=u.id`,
	`SELECT x FROM (SELECT a+0 y, c x FROM t WHERE b IN (2,9) LIMIT 4)`,
	`SELECT b FROM (SELECT c||a y, b FROM t ORDER BY b LIMIT 6)`,
	`SELECT x, b, q FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) JOIN (SELECT b+0 q, a FROM t LIMIT 3) ON 1`,
	`SELECT max(x) FROM (SELECT a+0 y, c x FROM t LIMIT 5)`,
	`SELECT x FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) GROUP BY x`,
	`SELECT DISTINCT x FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x FROM t t2 JOIN (SELECT a+0 y, c x, id FROM t LIMIT 6) s ON s.id=t2.id`,
	`SELECT x FROM (SELECT a+0 y, c x FROM t LIMIT 5 OFFSET 1) WHERE x IN (SELECT c FROM t WHERE b=2)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t NOT INDEXED LIMIT 5 OFFSET 1)`,
	`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) UNION SELECT x, b FROM (SELECT c x, b FROM t LIMIT 2)`,
	`INSERT INTO u(a, d) SELECT b, x FROM (SELECT a+0 y, c x, b FROM t LIMIT 3 OFFSET 1) RETURNING id, a, d`,
	`SELECT u.id, lag(v) OVER (), s FROM u JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT u.id, lag(v) OVER (), s, a FROM u LEFT JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT *, lag(v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT u.id, row_number() OVER (ORDER BY s), v FROM u LEFT JOIN (SELECT b v, c s, a FROM t WHERE b>2) USING (a)`,
	`SELECT u.id, lag(v) OVER (), s FROM u NATURAL LEFT JOIN (SELECT b v, c s, a FROM t)`,
	`SELECT u.id, lag(v) OVER (), d FROM (SELECT b v, a FROM t) LEFT JOIN u USING (a)`,
	`SELECT u.id, lag(v) OVER (), s, w.d FROM u LEFT JOIN (SELECT b v, c s, a FROM t) USING (a) LEFT JOIN u w ON w.id=v`,
	`SELECT u.id, lag(v) OVER (), s FROM u LEFT JOIN (SELECT b v, c s, a, id FROM t) USING (a, id)`,
	`SELECT u.id, lag(v) OVER (), (SELECT count(*) FROM t WHERE t.b=v) FROM u LEFT JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT t.id, lag(v) OVER (), s FROM t JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT t.id, lag(v) OVER (), s FROM t LEFT JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT t.id, lag(v) OVER (), s, a FROM t JOIN (SELECT b v, c s, a FROM t WHERE b>2) USING (a)`,
	`SELECT t.id, row_number() OVER (ORDER BY s), v FROM t JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT u.id, lag(v) OVER (), (SELECT count(*) FROM t WHERE t.b=v), s FROM u JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT u.id, lag(x.b) OVER (), (SELECT count(*) FROM t WHERE t.b=x.b) FROM u LEFT JOIN t x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), (SELECT max(c) FROM t WHERE t.b=x.v AND t.a=u.a) FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (ORDER BY x.s), EXISTS (SELECT 1 FROM t WHERE t.b=x.v+1) FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, row_number() OVER (PARTITION BY u.d), (SELECT count(*) FROM t WHERE t.c=x.s) FROM u JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), (SELECT count(*) FROM u w WHERE w.a=x.a) FROM u JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), (SELECT count(*) FROM t WHERE t.b=x.v) FROM u LEFT JOIN (SELECT b v, c s, a FROM t ORDER BY c) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t ORDER BY c DESC) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t ORDER BY b) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u JOIN (SELECT b v, c s, a FROM t ORDER BY c) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u JOIN (SELECT b v, c s, a FROM t ORDER BY c, b) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t ORDER BY c, b) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM (SELECT b v, c s, a FROM t ORDER BY c) x LEFT JOIN u ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM (SELECT b v, c s, a FROM t ORDER BY c) x JOIN u ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM (SELECT b v, c s, a FROM t ORDER BY c, b) x JOIN u ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM (SELECT b v, c s, a FROM t ORDER BY c DESC) x LEFT JOIN u ON x.a=u.a`,
	`SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=u.b`,
	`SELECT u.id, x.k, row_number() OVER (ORDER BY x.k COLLATE NOCASE, u.b) FROM t u JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=u.b`,
	`SELECT u.id, x.k, lag(u.id) OVER () FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u ORDER BY d) x ON x.a=u.b`,
	`SELECT u.id, x.k, lag(u.id) OVER () FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u ORDER BY d DESC, id) x ON x.a=u.b`,
	`SELECT u.id, x.k, lag(u.id) OVER () FROM t u JOIN (SELECT upper(d) k, a FROM u ORDER BY d COLLATE NOCASE) x ON x.a=u.a`,
	`SELECT x.id, w.d, lag(x.id) OVER () FROM u w JOIN (SELECT id, a, b FROM t ORDER BY b) x ON x.a=w.a`,
	`SELECT DISTINCT u.id, lag(v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT DISTINCT x.s, lag(x.v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT DISTINCT u.id, row_number() OVER (ORDER BY x.s) FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT DISTINCT u.d, lag(x.v) OVER (PARTITION BY u.d) FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT DISTINCT u.id, x.s, lag(x.v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t WHERE c<>'w') x ON x.a=u.a`,
	`SELECT DISTINCT u.id, lag(x.v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a ORDER BY 1`,
	`SELECT DISTINCT u.id, lag(x.v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a LIMIT 4`,
	`SELECT DISTINCT u.id, lag(x.v) OVER () FROM u LEFT JOIN (SELECT b+1 v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN vk x ON x.a=u.b`,
	`WITH x AS (SELECT coalesce(d,'z') k, a FROM u) SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN x ON x.a=u.b`,
	`WITH x AS NOT MATERIALIZED (SELECT coalesce(d,'z') k, a FROM u) SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u JOIN x ON x.a=u.b`,
	`SELECT u.id, x.k, lag(u.id) OVER () FROM t u LEFT JOIN vko x ON x.a=u.b`,
	`SELECT u.id, x.k, row_number() OVER () FROM vko x JOIN t u ON u.b=x.a`,
	`WITH x AS (SELECT coalesce(d,'z') k, a FROM u ORDER BY d) SELECT u.id, x.k, lag(u.id) OVER () FROM t u LEFT JOIN x ON x.a=u.b`,
	`SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN (SELECT k, a FROM (SELECT coalesce(d,'z') k, a FROM u)) x ON x.a=u.b`,
	`SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN vkn x ON x.a=u.b`,
	`SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN (SELECT k, a FROM vk) x ON x.a=u.b`,
	`WITH y AS (SELECT coalesce(d,'z') k, a FROM u) SELECT u.id, x.k, lag(u.id) OVER () FROM t u LEFT JOIN (SELECT k, a FROM y) x ON x.a=u.b`,
	`WITH y AS (SELECT coalesce(d,'z') k, a FROM u) SELECT u.id, x.k, count(*) OVER (PARTITION BY u.b) FROM t u JOIN (SELECT k, a FROM y) x ON x.a=u.b`,
	`WITH x AS (SELECT k, a FROM (SELECT coalesce(d,'z') k, a FROM u)) SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN x ON x.a=u.b`,
	`SELECT u.id, x.k, row_number() OVER () FROM (SELECT k, a FROM (SELECT coalesce(d,'z') k, a FROM u) ORDER BY 1) x JOIN t u ON u.b=x.a`,
	`SELECT x.k, x.a, row_number() OVER () FROM vkn x`,
	`WITH x AS (SELECT k, a FROM (SELECT coalesce(d,'z') k, a FROM u)) SELECT x.k, x.a, row_number() OVER () FROM x x`,
	`SELECT o.id, x.k, row_number() OVER () FROM t o LEFT JOIN (SELECT k, a FROM (SELECT coalesce(d,'z') k, a FROM u) ORDER BY k) x ON x.a=o.b`,
	`SELECT x.k, x.a, row_number() OVER () FROM (SELECT coalesce(d,'z') k, a FROM u WHERE EXISTS (SELECT 1 FROM t WHERE t.b=u.a)) x`,
	`SELECT o.id, x.k, lag(o.id) OVER () FROM t o JOIN (SELECT coalesce(d,'z') k, a FROM u WHERE EXISTS (SELECT 1 FROM t WHERE t.b=u.a)) x ON x.a=o.b`,
	`SELECT o.id, x.k, lag(o.id) OVER () FROM t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u WHERE EXISTS (SELECT 1 FROM t WHERE t.b=u.a)) x ON x.a=o.b`,
	`SELECT o.id, x.k, lag(o.id) OVER () FROM t o JOIN (SELECT (SELECT max(c) FROM t WHERE t.a=u.a) k, a FROM u) x ON x.a=o.b`,
}

// subqueryReadOrderReverseShapes are run under reverse_unordered_selects too,
// with and without the indexes.
var subqueryReadOrderReverseShapes = []string{
	`SELECT x, b, lag(b) OVER () FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x, lag(b) OVER (ORDER BY x) FROM (SELECT a+0 y, c x, b FROM t LIMIT 7 OFFSET 1)`,
	`SELECT x, b, row_number() OVER () FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`,
	`SELECT x, b, lag(b) OVER () FROM vq`,
	`SELECT u.id, lag(v) OVER (), s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT u.id, lag(v) OVER (), s FROM u JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT DISTINCT u.id, lag(x.v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT DISTINCT u.id, lag(v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT DISTINCT x.s, lag(x.v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT DISTINCT u.d, lag(x.v) OVER (PARTITION BY u.d) FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT DISTINCT u.id, lag(x.v) OVER () FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a LIMIT 4`,
	`SELECT u.id, lag(x.v) OVER w, lead(x.s) OVER w FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a WINDOW w AS (PARTITION BY u.a)`,
	`SELECT u.id, lag(v) OVER (), (SELECT count(*) FROM t WHERE t.b=v) FROM u LEFT JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT u.id, lag(x.b) OVER (), (SELECT count(*) FROM t WHERE t.b=x.b) FROM u LEFT JOIN t x ON x.a=u.a`,
	`SELECT u.id, row_number() OVER (PARTITION BY u.d), (SELECT count(*) FROM t WHERE t.c=x.s) FROM u JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`,
	`SELECT t.id, lag(v) OVER (), s FROM t JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT t.id, lag(v) OVER (), s FROM t LEFT JOIN (SELECT b v, c s, a FROM t) USING (a)`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t ORDER BY c) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM u JOIN (SELECT b v, c s, a FROM t ORDER BY c, b) x ON x.a=u.a`,
	`SELECT u.id, lag(x.v) OVER (), x.s FROM (SELECT b v, c s, a FROM t ORDER BY c) x LEFT JOIN u ON x.a=u.a`,
	`SELECT u.id, x.k, lag(u.id) OVER () FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u ORDER BY d) x ON x.a=u.b`,
	`SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=u.b`,
	`SELECT u.id, x.k, lag(u.id) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=u.b`,
	`SELECT u.id, x.d, row_number() OVER (PARTITION BY x.a) FROM t u JOIN (SELECT id, a, d FROM u) x ON x.a=u.a`,
	`SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN vk x ON x.a=u.b`,
	`WITH x AS (SELECT coalesce(d,'z') k, a FROM u) SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN x ON x.a=u.b`,
	`SELECT u.id, x.k, lag(u.id) OVER () FROM t u LEFT JOIN vko x ON x.a=u.b`,
	`WITH x AS (SELECT coalesce(d,'z') k, a FROM u ORDER BY d) SELECT u.id, x.k, lag(u.id) OVER () FROM t u LEFT JOIN x ON x.a=u.b`,
	`SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN vkn x ON x.a=u.b`,
	`WITH y AS (SELECT coalesce(d,'z') k, a FROM u) SELECT u.id, x.k, lag(u.id) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN (SELECT k, a FROM y) x ON x.a=u.b`,
	`SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u WHERE a IN (SELECT b FROM t)) x ON x.a=u.b`,
	`SELECT u.id, x.k, row_number() OVER () FROM (SELECT k, a FROM (SELECT coalesce(d,'z') k, a FROM u) ORDER BY 1) x JOIN t u ON u.b=x.a`,
	`SELECT x.k, x.a, row_number() OVER () FROM (SELECT (SELECT max(c) FROM t WHERE t.a=u.a) k, a FROM u) x`,
	`SELECT o.id, x.k, x.id, row_number() OVER () FROM t o JOIN (SELECT (SELECT max(c) FROM t WHERE t.a=u.a) k, a, id FROM u) x ON x.a=o.b`,
	`SELECT o.id, x.k, lag(o.id) OVER () FROM t o JOIN (SELECT coalesce(d,'z') k, a FROM u WHERE EXISTS (SELECT 1 FROM t WHERE t.b=u.a)) x ON x.a=o.b`,
	`SELECT x.k, x.a, row_number() OVER () FROM (SELECT coalesce(d,'z') k, a FROM u WHERE EXISTS (SELECT 1 FROM t WHERE t.b=u.a)) x`,
}

// subqueryReadOrderDeclinedPlain are the shapes still declined without the indexes; C SQLite
// answers each.
var subqueryReadOrderDeclinedPlain = map[string]bool{}

// subqueryReadOrderOpenPlain are shapes left out without the indexes: a window's tied rows
// come out in another order than C SQLite's.
var subqueryReadOrderOpenPlain = map[string]bool{}

// subqueryReadOrderDeclinedIndexed are the shapes still declined with the indexes; C SQLite
// answers each.
var subqueryReadOrderDeclinedIndexed = map[string]bool{}

// subqueryReadOrderOpenIndexed are shapes left out with the indexes: a window's tied rows
// come out in another order than C SQLite's.
var subqueryReadOrderOpenIndexed = map[string]bool{}

// TestSubqueryReadOrderParity runs every shape that answers on both engines.
func TestSubqueryReadOrderParity(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		declined, open, name := subqueryReadOrderDeclinedPlain, subqueryReadOrderOpenPlain, "plain"
		if indexed {
			declined, open, name = subqueryReadOrderDeclinedIndexed, subqueryReadOrderOpenIndexed, "indexed"
		}
		ddl := subqueryReadOrderDDL(indexed)
		for _, q := range subqueryReadOrderShapes {
			if declined[q] || open[q] {
				continue
			}
			differ(t, name+": "+q, append(append([]string(nil), ddl...), q))
		}
	}
}

// TestSubqueryReadOrderStaysDeclined pins the shapes that decline where C
// SQLite answers.
func TestSubqueryReadOrderStaysDeclined(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		declined := subqueryReadOrderDeclinedPlain
		if indexed {
			declined = subqueryReadOrderDeclinedIndexed
		}
		ddl := subqueryReadOrderDDL(indexed)
		for _, q := range subqueryReadOrderShapes {
			if declined[q] {
				assertStaysDeclined(t, ddl, q)
			}
		}
	}
}

// TestSubqueryReadOrderReverseParity runs subqueryReadOrderReverseShapes
// under reverse_unordered_selects, which walks every loop of a statement that
// asks for no order backwards (whereReverseScanOrder).
func TestSubqueryReadOrderReverseParity(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		name := "plain"
		if indexed {
			name = "indexed"
		}
		ddl := append(subqueryReadOrderDDL(indexed), `PRAGMA reverse_unordered_selects=1`)
		for _, q := range subqueryReadOrderReverseShapes {
			differ(t, name+" reverse: "+q, append(append([]string(nil), ddl...), q))
		}
	}
}
