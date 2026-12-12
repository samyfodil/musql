package engine

import (
	"fmt"
	"slices"
	"testing"
)

// TestIndexRangeMatchesPlain: a count or sum under bounds on one indexed
// column is answered from the segments' indexes, and a range seek's rows come
// in the index's order without a sort, across several segments, over a column
// holding NULLs, REALs, TEXT and BLOBs among its INTEGERs and over a clean
// one, with and without rows in the log. Every aggregate is the plain loop's,
// and every row list is the one ORDER BY b, rowid gives.
func TestIndexRangeMatchesPlain(t *testing.T) {
	stmts := []string{
		`CREATE TABLE t(a INTEGER, b INTEGER, k INTEGER)`,
		`CREATE INDEX tb ON t(b)`,
		`CREATE TABLE u(a INTEGER, b INTEGER)`,
		`CREATE INDEX ub ON u(b)`,
		`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 140000)
		 INSERT INTO t SELECT i, CASE WHEN i % 97 = 0 THEN NULL ELSE (i * 7919) % 5000 - 2500 END, i % 7 FROM s`,
		`INSERT INTO t VALUES(200001, 'x1', 1), (200002, '5abc', 2), (200003, x'3132', 3), (200004, 2.5, 4),
		 (200005, -2499.5, 5), (200006, '', 6), (200007, 'zz', 0), (200008, 'x1', 1)`,
		`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 140000)
		 INSERT INTO u SELECT i, (i * 7919) % 5000 - 2500 FROM s`,
	}
	wheres := []string{
		`b > 2490`,
		`b >= 2490`,
		`b < -2495`,
		`b <= -2495`,
		`b = 7`,
		`b BETWEEN 10 AND 20`,
		`b > 2 AND b < 3`,
		`b > 2490.5`,
		`b <= -2499.5`,
		`b >= 2.5 AND b < 5`,
		`b > 100000`,
		`b > -2000`,
		`b < -100000`,
		`b > 'a'`,
		`b IS NOT NULL AND b > 2495`,
		`b > 2490 AND k = 3`,
	}
	rowsOf := func(t *testing.T, p *segPair, q string) []string {
		t.Helper()
		_, rows, err := p.fast(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return typedRows(rows)
	}
	check := func(label string, p *segPair) {
		t.Helper()
		before := segIndexAggsServed.Load()
		for _, tbl := range []string{"t", "u"} {
			for _, w := range wheres {
				if tbl == "u" && w == `b > 2490 AND k = 3` {
					continue
				}
				for _, agg := range []string{`count(*)`, `sum(b)`, `sum(a)`, `count(*), sum(b)`} {
					p.same(t, label, fmt.Sprintf(`SELECT %s FROM %s WHERE %s`, agg, tbl, w))
				}
				got := rowsOf(t, p, fmt.Sprintf(`SELECT a, b FROM %s WHERE %s`, tbl, w))
				want := rowsOf(t, p, fmt.Sprintf(`SELECT a, b FROM %s NOT INDEXED WHERE %s ORDER BY b, rowid`, tbl, w))
				if !slices.Equal(got, want) {
					t.Errorf("%s: %s WHERE %s: %d rows %.200v, want %d %.200v", label, tbl, w, len(got), got, len(want), want)
				}
			}
		}
		if JITEnabled() && segIndexAggsServed.Load() == before {
			t.Errorf("%s: no aggregate was answered from an index", label)
		}
	}
	p := newSegPair(t, stmts...)
	check("segments", p)
	p.delta(`INSERT INTO t VALUES(300001, 2495, 1), (300002, 'x2', 2), (300003, -2497, 3)`,
		`UPDATE t SET b = 2499 WHERE a IN (5, 6)`, `DELETE FROM t WHERE b = 2491`,
		`INSERT INTO u VALUES(300001, 2495), (300002, -2497)`, `DELETE FROM u WHERE b = 2492`)
	check("delta", p)
	// An absolute sum past int64 declines to the loop, which raises C's error.
	p.delta(`INSERT INTO u VALUES(400001, 9223372036854775000), (400002, 9223372036854775000)`)
	p.same(t, "overflow", `SELECT sum(b) FROM u WHERE b > 2490`)
	p.same(t, "overflow", `SELECT count(*) FROM u WHERE b > 2490`)
}
