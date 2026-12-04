// This file tests that min()/max() in a window's frame clause becomes the anchor row
// for bare columns in aggregate queries.
package compat

import "testing"

func TestWindowR24SpecMinMaxAnchorsTheBareColumn(t *testing.T) {
	setup := []string{
		`CREATE TABLE t(g,a,c)`,
		`INSERT INTO t VALUES(1,50,'z'),(1,10,'a'),(2,1,'m'),(2,20,'b'),(3,30,'k')`,
	}
	q := func(sql ...string) []string { return append(append([]string{}, setup...), sql...) }

	differ(t, "spec min/max is the anchor", q(
		`SELECT g, c, count(*) OVER () FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, count(*) OVER (ORDER BY max(a)) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, count(*) OVER (ORDER BY min(a)) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, count(*) OVER (PARTITION BY max(a)) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, count(*) OVER (PARTITION BY min(a)) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, row_number() OVER (ORDER BY max(a)) FROM t GROUP BY g ORDER BY g`,
		`SELECT c, count(*) OVER (ORDER BY max(a)) FROM t`,
		`SELECT c, count(*) OVER (ORDER BY min(a)) FROM t`,
		`SELECT g, c, max(a), count(*) OVER (ORDER BY min(a)) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, min(a), count(*) OVER (ORDER BY max(a)) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, max(a), count(*) OVER (ORDER BY max(a)) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, max(a) OVER () FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, max(a) OVER (ORDER BY min(a)) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, count(*) OVER w FROM t GROUP BY g WINDOW w AS (ORDER BY max(a)) ORDER BY g`,
	))

	differ(t, "window4.test 0 #72", []string{
		`CREATE TABLE ttt(b,c)`,
		`INSERT INTO ttt VALUES(1,9),(1,3),(2,7),(2,1)`,
		`SELECT max(b) OVER (ORDER BY max(c)) FROM ttt GROUP BY b`,
		`SELECT b, max(b) OVER (ORDER BY max(c)) FROM ttt GROUP BY b`,
	})

	differ(t, "HAVING/ORDER BY split", q(
		`SELECT g, c, count(*) OVER () FROM t GROUP BY g HAVING max(a)>0 ORDER BY min(a)`,
	))
	differ(t, "a spec's site follows the select list's, HAVING's follows both", q(
		`SELECT g, c, count(*) OVER (ORDER BY min(a)), max(a) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, count(*) OVER (ORDER BY min(a)) FROM t GROUP BY g HAVING max(a)>0`,
		`SELECT g, c, count(max(a)) OVER (ORDER BY min(a)) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, count(max(a)) OVER (), count(min(a)) OVER () FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, count(min(a)) OVER (ORDER BY 1), count(max(a)) OVER (PARTITION BY 1) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, c, count(max(a)) FILTER (WHERE min(a)>0) OVER () FROM t GROUP BY g ORDER BY g`,
	))
}
