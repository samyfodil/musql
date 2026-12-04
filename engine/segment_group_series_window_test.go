package engine

import (
	"fmt"
	"testing"
)

// TestColumnarGroupSeriesWindows: a series longer than one window is walked a
// window at a time and answers as the loop does, a group's sums, extremes and
// last row carried from one window to the next. A sum that overflows only once
// windows are added still raises the loop's error.
func TestColumnarGroupSeriesWindows(t *testing.T) {
	p := newSegPair(t, `CREATE TABLE t(a)`)
	n := segGroupSeriesWindow + 5
	for _, q := range []string{
		`SELECT sum(value) FROM generate_series(1, %d) GROUP BY round(log10(value))`,
		`SELECT value %% 3, count(*), count(value), min(value), max(value), sum(value) FROM generate_series(1, %d) GROUP BY 1`,
		`SELECT value / 1000000 k, count(*) FROM generate_series(-7, %d, 2) GROUP BY k HAVING sum(value) > 5`,
	} {
		q = fmt.Sprintf(q, n)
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
	// One window's sum fits in an int64; with the next window's five rows it does not.
	q := fmt.Sprintf(`SELECT sum(value * 1048575) FROM generate_series(1, %d) GROUP BY value %% 1`, n)
	_, _, perr := p.plain(q)
	_, _, ferr := p.fast(q)
	if perr == nil || ferr == nil || perr.Error() != ferr.Error() {
		t.Errorf("%s: fast %v, plain %v", q, ferr, perr)
	}
}
