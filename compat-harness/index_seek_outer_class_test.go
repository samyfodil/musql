package compat

import "testing"

// TestIndexSeekOuterKeyClass: a correlated equality seeks on an expression of
// the outer row, and on a probe of a class the index does not hold, answering
// what C does (#425). The NUMERIC comparison makes '7' equal 7.
func TestIndexSeekOuterKeyClass(t *testing.T) {
	setup := []string{
		"CREATE TABLE t(id INTEGER PRIMARY KEY, k INT, s TEXT)",
		"CREATE INDEX ts ON t(s)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 2000) INSERT INTO t SELECT i, i % 50, 's' || (i % 50) FROM n",
		"INSERT INTO t VALUES(30000, 1, '7')",
		"CREATE TABLE u(id INTEGER PRIMARY KEY, w)",
		"INSERT INTO u VALUES(3, 7), (4, 8), (5, '7'), (6, 7.0), (7, x'37'), (8, NULL)",
		"CREATE TABLE v(id INTEGER PRIMARY KEY, n INT, r REAL, x TEXT)",
		"INSERT INTO v VALUES(3, 7, 7.0, '7'), (4, 8, 8.5, 's8')",
		"CREATE TABLE t2(id INTEGER PRIMARY KEY, z)",
		"CREATE INDEX t2z ON t2(z)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 2000) INSERT INTO t2 SELECT i, i % 50 FROM n",
		"INSERT INTO t2 VALUES(30000, '7'), (30001, 7.0), (30002, x'37'), (30003, 7.5)",
		"VACUUM",
	}
	queries := []string{
		"SELECT (SELECT max(t.id) FROM t WHERE t.s = u.w) FROM u",
		"SELECT (SELECT max(t.id) FROM t WHERE u.w = t.s) FROM u",
		"SELECT (SELECT count(*) FROM t WHERE t.s IS u.w) FROM u",
		"SELECT (SELECT max(t.id) FROM t WHERE t.s = CAST(u.w AS TEXT)) FROM u",
		"SELECT (SELECT max(t.id) FROM t WHERE t.s = 's' || u.w) FROM u",
		"SELECT (SELECT count(*) FROM t WHERE t.s = 's' || (u.w * 2 - u.id)) FROM u",
		"SELECT (SELECT max(t.id) FROM t WHERE t.s = v.n) FROM v",
		"SELECT (SELECT max(t.id) FROM t WHERE t.s = v.r) FROM v",
		"SELECT (SELECT max(t.id) FROM t WHERE t.s = v.x) FROM v",
		"SELECT (SELECT max(t2.id) FROM t2 WHERE t2.z = u.w) FROM u",
		"SELECT (SELECT count(*) FROM t2 WHERE u.w = t2.z) FROM u",
		"SELECT (SELECT count(*) FROM t2 WHERE t2.z = v.n) FROM v",
		"SELECT (SELECT count(*) FROM t2 WHERE t2.z = v.r) FROM v",
		"SELECT (SELECT count(*) FROM t2 WHERE t2.z = v.x) FROM v",
		"SELECT (SELECT group_concat(t2.id) FROM t2 WHERE t2.z = u.w + 0.5) FROM u",
	}
	differ(t, "outer key class", append(setup, queries...))
}
