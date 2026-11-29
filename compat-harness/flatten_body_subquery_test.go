package compat

import "testing"

// TestFlattenBodyWhereSubquery: a FROM subquery whose WHERE holds a subquery
// flattens as C's flattenSubquery does, every reference inside it to the
// body's table renamed onto the name that table takes in the parent (#422).
func TestFlattenBodyWhereSubquery(t *testing.T) {
	setup := []string{
		"CREATE TABLE t(a, b)",
		"INSERT INTO t VALUES(1, 'x'), (2, 'y'), (3, 'z'), (4, NULL), (5, 'x')",
		"CREATE TABLE u(x, a)",
		"INSERT INTO u VALUES(1, 9), (3, 3), (5, 5), (7, 7)",
		"CREATE TABLE v(k, x)",
		"INSERT INTO v VALUES(1, 100), (3, 300), (4, 400), (8, 800)",
		"CREATE TABLE o(k)",
		"INSERT INTO o VALUES(1), (3), (6)",
	}
	queries := []string{
		"SELECT * FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.a)) ORDER BY 1",
		"SELECT * FROM (SELECT a, b FROM t AS q WHERE EXISTS (SELECT 1 FROM u WHERE u.x = q.a)) s ORDER BY 1",
		"SELECT * FROM (SELECT b FROM t WHERE EXISTS (SELECT 1 FROM v WHERE k = a)) ORDER BY 1",
		"SELECT * FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE a = 3)) ORDER BY 1",
		"SELECT * FROM (SELECT a FROM t WHERE NOT EXISTS (SELECT 1 FROM u WHERE u.a = t.a)) ORDER BY 1",
		"SELECT * FROM (SELECT a FROM t WHERE a IN (SELECT x FROM u)) ORDER BY 1",
		"SELECT * FROM (SELECT a FROM t WHERE a NOT IN (SELECT x FROM u WHERE x > t.a - 2)) ORDER BY 1",
		"SELECT * FROM (SELECT a FROM t WHERE a > (SELECT avg(x) FROM u)) ORDER BY 1",
		"SELECT * FROM (SELECT a FROM t WHERE (SELECT count(*) FROM u WHERE u.x < t.a) = 2) ORDER BY 1",
		"SELECT v.k, v.x, s.a FROM v, (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.a)) s WHERE v.k = s.a ORDER BY 1",
		"SELECT * FROM u, (SELECT a AS y FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.a)) s WHERE u.x = s.y ORDER BY 1, 2",
		"SELECT * FROM t, (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.a)) s WHERE t.a = s.a + 1 ORDER BY 1",
		"SELECT * FROM v, (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE x = a)) s ORDER BY 1, 2, 3",
		"SELECT * FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.a AND EXISTS (SELECT 1 FROM v WHERE v.k = t.a))) ORDER BY 1",
		"SELECT * FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM (SELECT x FROM u) w WHERE w.x = t.a)) ORDER BY 1",
		"SELECT * FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u t WHERE t.x = 3)) ORDER BY 1",
		"SELECT * FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.rowid)) ORDER BY 1",
		"SELECT o.k, (SELECT count(*) FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.a AND u.x = o.k))) FROM o ORDER BY 1",
		"SELECT o.k, (SELECT sum(a) FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.a)) WHERE a <> o.k) FROM o ORDER BY 1",
		"SELECT v.k, s.a FROM v LEFT JOIN (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.a)) s ON v.k = s.a ORDER BY 1",
		"SELECT count(*), sum(i) FROM (SELECT a i FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.a))",
		"SELECT * FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.a) ORDER BY a DESC) LIMIT 2",
		"SELECT * FROM (SELECT * FROM t WHERE b IN (SELECT b FROM t WHERE a > 2)) ORDER BY 1",
		"SELECT * FROM (SELECT a FROM t WHERE EXISTS (SELECT t.* FROM u WHERE u.x = t.a)) ORDER BY 1",
		"SELECT * FROM (SELECT a FROM t WHERE EXISTS (SELECT value FROM json_each('[1,3]') j WHERE j.value = t.a)) ORDER BY 1",
	}
	differ(t, "flatten body where subquery", append(setup, queries...))
}
