package engine

import (
	"fmt"
	"testing"
)

// TestColumnarGroupRunsMatchesTheLoop groups keys too wide for the dense
// arrays over a table of several segments, so the groups are made from the
// rows in key order (segGroupRuns): from the index on sec, and sorted for w
// and a computed key. Keys repeat across segments, so a group's runs are
// merged and its first and last rows come from different segments.
func TestColumnarGroupRunsMatchesTheLoop(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, sec INTEGER, w INTEGER, v INTEGER)`,
		`CREATE INDEX t_sec ON t(sec)`,
		`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 200000)
		 INSERT INTO t SELECT i, (i * 7919) % 150001, (i * 104729) % 120007 - 60000, (i * 31) % 2001 - 1000 FROM s`)
	cases := []struct {
		sql  string
		runs bool
	}{
		{`SELECT sec, count(*) FROM t GROUP BY sec`, true},
		{`SELECT sec, count(*), sum(v), min(v), max(v) FROM t GROUP BY sec ORDER BY sec DESC`, false},
		{`SELECT sec, id, count(*) FROM t GROUP BY sec`, false},
		{`SELECT sec FROM t GROUP BY sec HAVING count(*) > 1 AND sum(v) < 0`, true},
		{`SELECT w, count(*), sum(v) FROM t GROUP BY w`, true},
		{`SELECT w, v, count(*) FROM t GROUP BY w ORDER BY count(*) DESC, w LIMIT 50`, true},
		{`SELECT sec * 3 - 7, max(v) FROM t GROUP BY sec * 3 - 7`, true},
		{`SELECT w / 2.0, count(*) FROM t GROUP BY w / 2.0`, true},
		{`SELECT sec, max(v), id FROM t GROUP BY sec`, false}, // a census picks the bare row
		{`SELECT sec, count(*) FROM t WHERE v > 0 GROUP BY sec`, false},
	}
	// The segments' keys interleave, so their rows are sorted as one.
	radix := segGroupRadixHits.Load()
	defer func() {
		if JITEnabled() && segGroupRadixHits.Load() == radix {
			t.Errorf("no statement sorted the segments' rows as one")
		}
	}()
	for _, c := range cases {
		want := typedRows(p.mustPlain(c.sql))
		before := segGroupRunsHits.Load()
		got := typedRows(p.mustFast(c.sql))
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: fast and plain differ (%d and %d rows)", c.sql, len(got), len(want))
		}
		if ran := segGroupRunsHits.Load() > before; JITEnabled() && c.runs && !ran {
			t.Errorf("%s: the groups were not made in key order", c.sql)
		}
	}
}

// TestColumnarGroupDirectMatchesTheLoop: a fresh dense aggregate of counts and
// sums gets its groups past the first written straight into its state
// (segGroupDenseForms), over wide keys made in key order and a narrow key
// range alike, with a HAVING decided from the sums, a drain sorted
// descending, and keys that hold NULLs or are not INTEGERs left to the steps.
func TestColumnarGroupDirectMatchesTheLoop(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, sec INTEGER, k INTEGER, v INTEGER, n INTEGER)`,
		`CREATE INDEX t_sec ON t(sec)`,
		`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 150000)
		 INSERT INTO t SELECT i, (i * 7919) % 100003, i % 97, (i * 31) % 2001 - 1000, CASE WHEN i % 5 = 0 THEN NULL ELSE i END FROM s`)
	cases := []struct {
		sql    string
		direct bool
	}{
		{`SELECT sec, count(*) FROM t GROUP BY sec`, true},
		{`SELECT sec, count(v), sum(v), count(*) FROM t GROUP BY sec`, true},
		{`SELECT k, count(*), sum(v) FROM t GROUP BY k`, true},
		{`SELECT sec, sum(v) FROM t GROUP BY sec ORDER BY sec DESC`, true},
		{`SELECT sec, count(*) FROM t GROUP BY sec HAVING sum(v) > 0`, true},
		{`SELECT sec, count(*) FROM t GROUP BY sec ORDER BY count(*) DESC, sec LIMIT 20`, true},
		{`SELECT k, total(v), avg(v) FROM t GROUP BY k`, false},
		{`SELECT k, count(n), sum(n) FROM t GROUP BY k`, false},
		{`SELECT sec, min(v) FROM t GROUP BY sec`, false},
		// No accumulator: the groups are their keys alone (denseAdopt).
		{`SELECT sec FROM t GROUP BY sec`, true},
		{`SELECT sec * 2, sec FROM t GROUP BY sec ORDER BY sec DESC`, true},
		{`SELECT sec FROM t GROUP BY sec LIMIT 7 OFFSET 50000`, true},
		{`SELECT count(*), sum(sec), min(sec), max(sec) FROM (SELECT sec FROM t GROUP BY sec)`, true},
		{`SELECT k FROM t GROUP BY k`, true},
	}
	for _, c := range cases {
		want := typedRows(p.mustPlain(c.sql))
		before := segGroupDirectHits.Load()
		got := typedRows(p.mustFast(c.sql))
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: fast and plain differ (%d and %d rows)", c.sql, len(got), len(want))
		}
		if ran := segGroupDirectHits.Load() > before; JITEnabled() && ran != c.direct {
			t.Errorf("%s: written straight = %v, want %v", c.sql, ran, c.direct)
		}
	}
}
