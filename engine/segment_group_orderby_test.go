package engine

import (
	"fmt"
	"testing"
)

// TestColumnarGroupOrderBy: a GROUP BY whose groups an ORDER BY sorts is
// summed by the bulk walk as one with none is, the drain's sorter left as it
// was, and answers as the loop does.
func TestColumnarGroupOrderBy(t *testing.T) {
	p := newSegPair(t, `CREATE TABLE t(a INTEGER, b INTEGER)`,
		`INSERT INTO t SELECT value % 100, value FROM generate_series(1, 20000)`)
	for _, q := range []string{
		`SELECT a, count(*), sum(b) FROM t GROUP BY a ORDER BY a DESC LIMIT 5`,
		`SELECT a, count(*), sum(b) FROM t GROUP BY a ORDER BY 3 DESC, 1 LIMIT 4 OFFSET 2`,
		`SELECT a % 10 k, max(b), min(b) FROM t GROUP BY k ORDER BY k`,
		`SELECT a, sum(b) s FROM t WHERE b > 300 GROUP BY a ORDER BY s, a`,
		`SELECT round(log10(value)) r, max(value), count(*) FROM generate_series(1, 300000) GROUP BY r ORDER BY r DESC`,
		`SELECT value % 7 k, sum(value) s FROM generate_series(1, 100000) GROUP BY k ORDER BY s LIMIT 3`,
	} {
		want := typedRows(p.mustPlain(q))
		before := segGroupBulkHits.Load()
		got := typedRows(p.mustFast(q))
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s:\n fast  %v\n plain %v", q, got, want)
		}
		if JITEnabled() && segGroupBulkHits.Load() == before {
			t.Errorf("%s: the bulk walk did not answer", q)
		}
	}
}

// TestColumnarGroupOrderByBare: an ORDER BY term naming a bare column, or a
// subquery reading the group's row, sorts by the row C anchors the group to.
// The VACUUM behind the pair renumbers t1's rowids to 1 and 2.
func TestColumnarGroupOrderByBare(t *testing.T) {
	p := newSegPair(t, `CREATE TABLE t(k, v, w)`,
		`INSERT INTO t VALUES(1,50,'z'),(1,10,'a'),(2,1,'m'),(2,20,'b'),(3,30,'k')`,
		`CREATE TABLE t1(a INTEGER)`,
		`INSERT INTO t1(rowid, a) VALUES(5,10),(9,20)`)
	for _, c := range []struct{ q, want string }{
		{`SELECT k FROM t GROUP BY k ORDER BY v, k`, `[[2] [3] [1]]`},
		{`SELECT k FROM t GROUP BY k ORDER BY v, w, k`, `[[2] [3] [1]]`},
		{`SELECT k, min(v) FROM t GROUP BY k ORDER BY w, k`, `[[1 10] [3 30] [2 1]]`},
		{`SELECT k, max(v) FROM t GROUP BY k ORDER BY w DESC`, `[[1 50] [3 30] [2 20]]`},
		{`SELECT k, count(*) FROM t GROUP BY k ORDER BY max(v) DESC, k`, `[[1 2] [3 1] [2 2]]`},
		{`SELECT a, sum(a) FROM t1 GROUP BY a ORDER BY (SELECT -t1.rowid)`, `[[20 20] [10 10]]`},
		{`SELECT a, sum(a) FROM t1 GROUP BY a ORDER BY -rowid`, `[[20 20] [10 10]]`},
		{`SELECT a, (SELECT -t1.rowid) FROM t1 GROUP BY a ORDER BY 2`, `[[20 -2] [10 -1]]`},
		{`SELECT a, (SELECT t1.rowid + sum(a)) FROM t1 GROUP BY a ORDER BY a DESC`, `[[20 22] [10 11]]`},
	} {
		for name, rows := range map[string][][]Value{"fast": p.mustFast(c.q), "plain": p.mustPlain(c.q)} {
			ints := make([][]int64, len(rows))
			for i, r := range rows {
				for _, v := range r {
					ints[i] = append(ints[i], v.I)
				}
			}
			if got := fmt.Sprint(ints); got != c.want {
				t.Errorf("%s (%s):\n got  %s\n want %s", c.q, name, got, c.want)
			}
		}
	}
}
