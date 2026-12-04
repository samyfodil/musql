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
