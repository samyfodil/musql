package compat

import (
	"slices"
	"testing"
)

// TestIndexRangeMatchesC holds to C SQLite's answers, row order and plans for
// counts, sums and rows under a range on an indexed INTEGER column, over a
// table of several segments, with the column holding NULLs, REALs, TEXT and
// BLOBs among its INTEGERs and with none, and with rows written after the
// rest.
func TestIndexRangeMatchesC(t *testing.T) {
	setup := []string{
		"CREATE TABLE t (a INTEGER, b INTEGER, k INTEGER)",
		"CREATE INDEX tb ON t(b)",
		"CREATE TABLE u (a INTEGER, b INTEGER)",
		"CREATE INDEX ub ON u(b)",
		"WITH RECURSIVE g(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM g WHERE i<140000) " +
			"INSERT INTO t SELECT i, CASE WHEN i%97=0 THEN NULL ELSE (i*7919)%5000-2500 END, i%7 FROM g",
		"INSERT INTO t VALUES (200001,'x1',1), (200002,'5abc',2), (200003,x'3132',3), (200004,2.5,4)," +
			" (200005,-2499.5,5), (200006,'',6), (200007,'zz',0), (200008,'x1',1)",
		"WITH RECURSIVE g(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM g WHERE i<140000) " +
			"INSERT INTO u SELECT i, (i*7919)%5000-2500 FROM g",
	}
	var queries []string
	for _, tbl := range []string{"t", "u"} {
		for _, w := range []string{"b > 2490", "b >= 2490 AND b < 2495", "b < -2495", "b = 7", "b BETWEEN 10 AND 12",
			"b > 2490.5", "b <= -2499.5", "b > 100000", "b IS NOT NULL AND b > 2495"} {
			queries = append(queries,
				"SELECT count(*) FROM "+tbl+" WHERE "+w,
				"SELECT sum(b) FROM "+tbl+" WHERE "+w,
				"SELECT sum(a), count(*) FROM "+tbl+" WHERE "+w,
				"SELECT a FROM "+tbl+" WHERE "+w,
				"SELECT a, b FROM "+tbl+" WHERE "+w,
				"SELECT a, b FROM "+tbl+" WHERE "+w+" ORDER BY b",
				"SELECT a, b FROM "+tbl+" WHERE "+w+" ORDER BY b DESC",
			)
		}
	}
	for _, tbl := range []string{"t", "u"} {
		queries = append(queries,
			"SELECT count(*), sum(b), sum(a) FROM "+tbl+" WHERE b > -2000",
			"SELECT sum(a) FROM "+tbl+" WHERE b >= -2400 AND b < 2400",
		)
	}
	later := []string{
		"INSERT INTO t VALUES (300001,2495,1), (300002,'x2',2), (300003,-2497,3)",
		"UPDATE t SET b = 2499 WHERE a IN (5, 6)",
		"DELETE FROM t WHERE b = 2491",
		"INSERT INTO u VALUES (300001,2495), (300002,-2497)",
	}
	for _, s := range [][]string{setup, append(slices.Clone(setup), "VACUUM"), slices.Concat(setup, later)} {
		if _, declined, _ := compareWithC(t, "index-range", s, queries); declined != 0 {
			t.Errorf("%d statements declined where C answers", declined)
		}
		plansMatchC(t, s, queries)
	}
}
