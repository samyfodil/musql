package engine

import (
	"fmt"
	"strings"
	"testing"
)

// TestHashAggDrainKeyOnly: a GROUP BY that keeps nothing but its keys drains
// its groups as the loop does, a series' straight from its values and a
// table's from the dense tail of its walk, read through an outer query a batch
// at a time or gathered whole, beside results it cannot read off the key (#688).
func TestHashAggDrainKeyOnly(t *testing.T) {
	saved := segGroupSeriesWindow
	segGroupSeriesWindow = 100_000
	defer func() { segGroupSeriesWindow = saved }()
	p := newSegPair(t, `CREATE TABLE t(a INTEGER PRIMARY KEY, x INTEGER, y INTEGER)`,
		`INSERT INTO t SELECT value, (value * 7919) % 120007, value % 7 FROM generate_series(1, 150000)`)
	const n = 250_000
	series := []string{
		`SELECT count(value) FROM (SELECT value FROM generate_series(1, %d) GROUP BY value)`,
		`SELECT count(*), sum(v), min(v), max(v) FROM (SELECT value v FROM generate_series(-7, %d, 3) GROUP BY value)`,
		`SELECT value FROM generate_series(%d, 1, -1) GROUP BY value`,
		`SELECT value, value FROM generate_series(1, %d, 2) GROUP BY value`,
		`SELECT value FROM generate_series(1, %d) GROUP BY value ORDER BY value DESC`,
		`SELECT count(*) FROM (SELECT value FROM generate_series(1, %d) GROUP BY value LIMIT 1000 OFFSET 5)`,
		`SELECT value, count(*) FROM generate_series(1, %d) GROUP BY value`,
		`SELECT sum(value) FROM (SELECT value FROM generate_series(1, %d) GROUP BY value HAVING value %% 2 = 0)`,
	}
	var qs []string
	for _, q := range series {
		qs = append(qs, fmt.Sprintf(q, n), fmt.Sprintf(q, 1), fmt.Sprintf(q, 2))
	}
	qs = append(qs,
		`SELECT x FROM t GROUP BY x`,
		`SELECT count(x), sum(x) FROM (SELECT x FROM t GROUP BY x)`,
		`SELECT x, x FROM t GROUP BY x`,
		`SELECT y FROM t GROUP BY y`,
		`SELECT count(*) FROM (SELECT a FROM t GROUP BY a)`,
	)
	drains, keys := hashAggDrainHits.Load(), segSeriesKeysHits.Load()
	for _, q := range qs {
		want := typedRows(p.mustPlain(q))
		got := typedRows(p.mustFast(q))
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s:\n fast  %d rows %.200v\n plain %d rows %.200v", q, len(got), got, len(want), want)
		}
	}
	if JITEnabled() {
		if hashAggDrainHits.Load() == drains {
			t.Error("no drain read its groups off their keys")
		}
		if segSeriesKeysHits.Load() == keys {
			t.Error("no series GROUP BY took its values as its groups")
		}
	}
}
