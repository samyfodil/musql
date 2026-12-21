package engine

import (
	"fmt"
	"strings"
	"testing"
)

// TestColumnarGroupSeriesWindows: a series longer than one window is walked a
// window at a time and answers as the loop does, a group's sums, extremes and
// last row carried from one window to the next. A sum that overflows only once
// windows are added still raises the loop's error.
func TestColumnarGroupSeriesWindows(t *testing.T) {
	p := newSegPair(t, `CREATE TABLE t(a)`)
	n := int(segGroupSeriesWindow) + 5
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

// TestColumnarGroupSeriesManyGroupsWindows: groups too many for the dense
// arrays, carried across many windows (#688), answer as the loop does --
// windows whose keys follow each other's, precede them, or share them, keys of
// both signs, a HAVING, a census, and a sum that overflows only once two
// windows' parts are merged.
func TestColumnarGroupSeriesManyGroupsWindows(t *testing.T) {
	saved := segGroupSeriesWindow
	segGroupSeriesWindow = 100_000
	defer func() { segGroupSeriesWindow = saved }()
	p := newSegPair(t, `CREATE TABLE t(a)`)
	const n = 650_000
	for _, q := range []string{
		`SELECT count(value) FROM (SELECT value FROM generate_series(1, %d) GROUP BY value)`,
		`SELECT value, count(*) FROM generate_series(1, %d) GROUP BY value`,
		`SELECT value, count(*), sum(value) FROM generate_series(%d, 1, -1) GROUP BY value`,
		`SELECT value %% 150001 k, count(*), count(value), min(value), max(value), sum(value) FROM generate_series(1, %d) GROUP BY k`,
		`SELECT (value * 7919) %% 200003 - 100000 k, count(*), sum(value), min(value) FROM generate_series(1, %d) GROUP BY k`,
		`SELECT value / 3 k, sum(value) FROM generate_series(1, %d) GROUP BY k HAVING count(*) > 2`,
		`SELECT value %% 150001 k, max(value), value FROM generate_series(1, %d) GROUP BY k`,
		`SELECT sum(c), count(*) FROM (SELECT value %% 325000 k, count(*) c FROM generate_series(1, %d) GROUP BY k)`,
	} {
		q = fmt.Sprintf(q, n)
		want := typedRows(p.mustPlain(q))
		before := segGroupBulkHits.Load() + segSeriesKeysHits.Load()
		got := typedRows(p.mustFast(q))
		if len(got) != len(want) {
			t.Errorf("%s: fast %d rows, plain %d", q, len(got), len(want))
		} else {
			for i := range got {
				if got[i] != want[i] {
					t.Errorf("%s: row %d: fast %s, plain %s", q, i, got[i], want[i])
					break
				}
			}
		}
		if JITEnabled() && segGroupBulkHits.Load()+segSeriesKeysHits.Load() == before && !strings.Contains(q, "max(value), value") {
			t.Errorf("%s: the bulk walk did not answer", q)
		}
	}
	// Each window holds a key once, so only the merged parts overflow.
	q := fmt.Sprintf(`SELECT value %% 150001, sum(value * 10000000000000) FROM generate_series(1, %d) GROUP BY 1`, n)
	_, _, perr := p.plain(q)
	_, _, ferr := p.fast(q)
	if perr == nil || ferr == nil || perr.Error() != ferr.Error() {
		t.Errorf("%s: fast %v, plain %v", q, ferr, perr)
	}
}
