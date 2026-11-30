package compat

import "testing"

// A GROUP BY C sorts reads a REAL generated column back from its sorter as a
// REAL; one whose loop delivers the groups reads the cursor and keeps the
// integer a record then stores. typeof() and a record round trip show which.
func TestGroupByRealColumnParity(t *testing.T) {
	driverParity(t, "groupby-real", []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`CREATE INDEX hp ON h(p)`,
		`INSERT INTO h SELECT k, a, p FROM g`,
		`CREATE VIEW v AS SELECT k, p, b x, coalesce(b,0) y FROM g`,
		`CREATE TABLE j(id INTEGER PRIMARY KEY, q INT)`,
		`INSERT INTO j VALUES (1,10),(2,20),(3,30)`,
		`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY p ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY k ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY rowid ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(b) m FROM h GROUP BY p ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(b) m FROM g, j WHERE j.id = g.p GROUP BY j.id ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(b) m FROM g, j WHERE j.id = g.p GROUP BY g.p ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(b) m FROM j, g WHERE j.id = g.p GROUP BY j.q ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(y) m FROM v GROUP BY p ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(x) m FROM v GROUP BY p ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT y m FROM v GROUP BY p ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(y) m FROM v ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT b m FROM g GROUP BY p ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT b m FROM h GROUP BY p ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT sum(b) m FROM g GROUP BY p ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT min(b) m FROM g WHERE b IS NOT NULL GROUP BY p HAVING max(b) > 0 ORDER BY 1)`,
		`SELECT typeof(m), typeof(n) FROM (SELECT max(b) m, b n FROM g GROUP BY p, a % 2 ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT DISTINCT b m FROM g ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT count(DISTINCT b), max(b) m FROM g GROUP BY p ORDER BY 2)`,
		`SELECT typeof(m) FROM (SELECT group_concat(b) m FROM g GROUP BY p ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY p LIMIT 2)`,
		`SELECT typeof(m) FROM (SELECT max(b) FILTER (WHERE a > 1) m FROM g GROUP BY p ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY p ORDER BY 1 DESC)`,
		`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY b ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT b m FROM g GROUP BY b ORDER BY 1)`,
		`SELECT typeof(m) FROM (SELECT max(y) m FROM v GROUP BY k ORDER BY 1)`,
		`CREATE TABLE t1(x)`,
		`INSERT INTO t1 SELECT max(b) FROM g GROUP BY p`,
		`SELECT typeof(x), x FROM t1`,
		`CREATE TABLE t2(x)`,
		`INSERT INTO t2 SELECT b FROM g GROUP BY p`,
		`SELECT typeof(x), x FROM t2`,
		`CREATE TABLE t3(x)`,
		`INSERT INTO t3 SELECT max(b) FROM h GROUP BY p`,
		`SELECT typeof(x), x FROM t3`,
		`SELECT quote(m) FROM (SELECT max(b) m FROM g GROUP BY p ORDER BY 1)`,
		`SELECT typeof(m), m FROM (SELECT DISTINCT max(b) m FROM g GROUP BY p)`,
		`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY p UNION SELECT 9)`,
	})
}
