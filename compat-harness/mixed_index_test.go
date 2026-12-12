package compat

import (
	"slices"
	"testing"
)

// TestMixedIndexColumnMatchesC holds to C SQLite's answers and plans the
// reads of an indexed INTEGER column holding NULLs, TEXT and BLOBs among its
// INTEGERs: a whole-table aggregate over a range of it seeks the index as C
// does, its sum is C's REAL, and walks of its index come in C's order, with
// the odd values written after the rest and with everything compacted.
func TestMixedIndexColumnMatchesC(t *testing.T) {
	setup := []string{
		"CREATE TABLE t (a INTEGER, b INTEGER, k INTEGER, c)",
		"CREATE INDEX tb ON t(b)",
		"CREATE INDEX tc ON t(c)",
		"WITH RECURSIVE g(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM g WHERE i<5000) " +
			"INSERT INTO t SELECT i, CASE WHEN i%97=0 THEN NULL ELSE (i*7919)%500 END, i%7, CASE WHEN i%10<>0 THEN i%50 END FROM g",
		"INSERT INTO t VALUES (10001,'x1',1,'x1'), (10002,'5abc',2,'5abc'), (10003,'12',3,'12'), (10004,x'3132',4,x'3132')," +
			" (10005,'zz',5,'zz'), (10006,'',6,''), (10007,'-3',0,'-3'), (10008,'2.0',1,'2.0'), (10009,'x1',2,NULL)",
	}
	queries := []string{
		"SELECT sum(b) FROM t WHERE b > 490",
		"SELECT sum(b) FROM t WHERE b >= 'a'",
		"SELECT count(*) FROM t WHERE b > 490",
		"SELECT count(*), sum(b) FROM t WHERE b BETWEEN 10 AND 20",
		"SELECT sum(b) FROM t",
		"SELECT total(b), avg(b) FROM t",
		"SELECT sum(c) FROM t",
		"SELECT count(*) FROM t WHERE c IS NOT NULL",
		"SELECT sum(a) FROM t WHERE c IS NOT NULL",
		"SELECT group_concat(b) FROM t",
		"SELECT group_concat(b) FROM t WHERE b > 490",
		"SELECT b, a FROM t ORDER BY b LIMIT 40",
		"SELECT b, a FROM t ORDER BY b DESC LIMIT 40",
		"SELECT DISTINCT k, b FROM t ORDER BY b",
		"SELECT DISTINCT k, b FROM t ORDER BY b DESC",
		"SELECT DISTINCT b FROM t",
	}
	fraction := []string{
		"INSERT INTO t VALUES (20000,'1.5x',1,2.5), (20001,9007199254740993,2,1e300), (20002,-9007199254740993,3,-1e300)",
	}
	for _, s := range [][]string{setup, append(slices.Clone(setup), "VACUUM"), slices.Concat(setup, fraction)} {
		if _, declined, _ := compareWithC(t, "mixed-index", s, queries); declined != 0 {
			t.Errorf("%d statements declined where C answers", declined)
		}
		plansMatchC(t, s, queries)
	}
}
