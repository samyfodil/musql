package engine

import (
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"
)

// TestColumnarGroupBulkMatchesTheLoop checks the block-at-a-time GROUP BY
// against the plain VDBE answer, and that it ran (or declined) as expected.
func TestColumnarGroupBulkMatchesTheLoop(t *testing.T) {
	stmts := []string{`CREATE TABLE t(id INTEGER PRIMARY KEY, k INTEGER, wide INTEGER, v INTEGER, big INTEGER, n INTEGER)`}
	rng := rand.New(rand.NewSource(7))
	for i := 1; i <= 3000; i++ {
		n := fmt.Sprint(rng.Intn(9))
		if i%97 == 0 {
			n = "NULL"
		}
		big := int64(math.MaxInt64 / 4)
		if rng.Intn(2) == 0 {
			big = -big
		}
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO t VALUES(%d,%d,%d,%d,%d,%s)`,
			i, rng.Intn(13)-6, rng.Int63n(1<<40)-(1<<39), rng.Intn(2_000_001)-1_000_000, big, n))
	}
	p := newSegPair(t, stmts...)

	cases := []struct {
		sql  string
		bulk bool
	}{
		{`SELECT k, count(*) FROM t GROUP BY k ORDER BY k`, true},
		{`SELECT k, count(*), sum(v), count(v) FROM t GROUP BY k ORDER BY k`, true},
		{`SELECT k, sum(v), sum(v), count(*) FROM t GROUP BY k`, true},
		{`SELECT sum(v), k FROM t GROUP BY k ORDER BY k`, true},
		{`SELECT wide, count(*) FROM t GROUP BY wide ORDER BY wide`, true}, // sparse keys
		{`SELECT k, sum(wide) FROM t GROUP BY k ORDER BY k`, true},
		{`SELECT k, count(n) FROM t GROUP BY k ORDER BY k`, false}, // NULLs
		{`SELECT k, avg(v) FROM t GROUP BY k ORDER BY k`, false},
		{`SELECT k, min(v) FROM t GROUP BY k ORDER BY k`, true},
		{`SELECT k, min(v), max(v) FROM t GROUP BY k ORDER BY k`, true},
		{`SELECT k, max(wide), count(*), min(v), sum(v) FROM t GROUP BY k ORDER BY k`, true},
		{`SELECT wide, max(v) FROM t GROUP BY wide ORDER BY wide`, true},
		{`SELECT k, min(n) FROM t GROUP BY k ORDER BY k`, false}, // NULLs
		{`SELECT k, count(DISTINCT v) FROM t GROUP BY k ORDER BY k`, false},
		{`SELECT id, count(*) FROM t GROUP BY id ORDER BY id LIMIT 20`, false}, // rowid key
		// A HAVING over aggregates and keys drops its groups before they are
		// made; one reading anything else is the drain's.
		{`SELECT k FROM t GROUP BY k HAVING sum(v) > 0`, true},
		{`SELECT wide FROM t GROUP BY wide HAVING count(*) >= 2 AND max(v) > 990000`, true},
		{`SELECT k, count(*) FROM t GROUP BY k HAVING min(v) < -999000 OR k = 3 ORDER BY k`, false},
		{`SELECT k FROM t GROUP BY k HAVING NOT (sum(v) BETWEEN -5000000 AND 5000000)`, true},
		{`SELECT k FROM t GROUP BY k HAVING CASE WHEN k > 0 THEN sum(v) END IS NULL ORDER BY k`, false},
	}
	// A computed key or a bare column is read from the segments alone, so
	// rows in the delta leave these to the loop.
	segOnly := []struct {
		sql  string
		bulk bool
	}{
		{`SELECT k+1, count(*), sum(v) FROM t GROUP BY k+1`, true},
		{`SELECT k, sum(v) FROM t GROUP BY k+1`, true},
		{`SELECT k*2-1 AS g, min(v), max(wide) FROM t GROUP BY k*2-1`, true},
		{`SELECT k % 3, sum(v), count(*) FROM t GROUP BY k % 3`, true},
		{`SELECT k + wide, count(*) FROM t GROUP BY k + wide`, true},
		{`SELECT v, count(*) FROM t GROUP BY k ORDER BY k`, true},
		{`SELECT k, id, wide, count(*), sum(v) FROM t GROUP BY k ORDER BY k`, true},
		// A bare column beside the one min() or max() reads the first row
		// holding that extreme; beside two, the loop's census decides.
		{`SELECT k, max(v), v FROM t GROUP BY k ORDER BY k`, true},
		{`SELECT k, min(v), id, wide, count(*) FROM t GROUP BY k ORDER BY k`, true},
		{`SELECT k, min(v), max(v), id FROM t GROUP BY k ORDER BY k`, false},
		{`SELECT n + 1, count(*) FROM t GROUP BY n + 1`, false},       // NULLs
		{`SELECT k / 2.0, count(*) FROM t GROUP BY k / 2.0`, true},    // a REAL key
		{`SELECT k+1, count(*) FROM t GROUP BY k+1 ORDER BY 1`, true}, // a sorter drains it, after the walk
		{`SELECT big * 5, count(*) FROM t GROUP BY big * 5`, false},   // overflow
	}
	check := func(label string, delta bool) {
		for i := range len(cases) + len(segOnly) {
			c := cases[min(i, len(cases)-1)]
			if i >= len(cases) {
				c = segOnly[i-len(cases)]
				c.bulk = c.bulk && !delta
			}
			want := typedRows(p.mustPlain(c.sql))
			before := segGroupBulkHits.Load()
			got := typedRows(p.mustFast(c.sql))
			ran := segGroupBulkHits.Load() > before
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s %s:\n fast  %v\n plain %v", label, c.sql, got, want)
			}
			if JITEnabled() && ran != c.bulk {
				t.Errorf("%s %s: bulk ran=%v", label, c.sql, ran)
			}
		}
	}
	check("segments", false)
	// Rows pending in the delta -- added, replaced and removed: the bulk path
	// merges them (the replaced and removed positions skipped, the log's rows
	// folded in after every segment's), and must agree with the loop.
	p.delta(`INSERT INTO t VALUES(5001, 3, 1, 42, 1, 1)`, `UPDATE t SET v = v + 1 WHERE id % 10 = 0`,
		`DELETE FROM t WHERE id % 7 = 0`, `UPDATE t SET k = -6 WHERE id = 5`)
	check("delta", true)
}

// TestColumnarGroupBulkSegmentKeyRanges groups a table of several segments
// whose keys mostly climb, so each later segment spans keys of its own, while
// a few of its rows reach back into the first segment's.
func TestColumnarGroupBulkSegmentKeyRanges(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, k INTEGER, v INTEGER)`,
		`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 200000)
		 INSERT INTO t SELECT i, CASE WHEN i % 1000 = 0 THEN i % 37 ELSE i / 4 END, (i * 7919) % 1000 - 500 FROM s`)
	for _, q := range []string{
		`SELECT k, count(*), sum(v) FROM t GROUP BY k`,
		`SELECT k, min(v), max(v) FROM t GROUP BY k ORDER BY k`,
		`SELECT k, id, count(*) FROM t GROUP BY k`,
		`SELECT k FROM t GROUP BY k HAVING sum(v) > 1000`,
	} {
		want := typedRows(p.mustPlain(q))
		before := segGroupBulkHits.Load()
		got := typedRows(p.mustFast(q))
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: fast and plain differ (%d and %d rows)", q, len(got), len(want))
		}
		if JITEnabled() && segGroupBulkHits.Load() == before {
			t.Errorf("%s: bulk did not run", q)
		}
	}
}

// TestColumnarGroupBulkFlatAcrossSegments groups a table of four segments on a
// dense key every segment spans, as an index's key does in #634's table, some
// keys first met past the first segment, and checks the segments summed
// together agree with the loop: aggregates, a bare column's first row, a
// HAVING, rows added in the log, and a sum whose zone maps cannot rule out an
// overflow, which the per-segment walk takes instead.
func TestColumnarGroupBulkFlatAcrossSegments(t *testing.T) {
	n := 3*segmentRows + 500
	p := newSegPair(t,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, k INTEGER, v INTEGER, big INTEGER)`,
		fmt.Sprintf(`INSERT INTO t SELECT value, (value*7919)%%60000 + 5000*(value > %d), value%%50 - 20, CASE WHEN value %% 2 = 0 THEN 1152921504606846976 ELSE -1152921504606846976 END FROM generate_series(1, %d)`, segmentRows, n))
	check := func(label string, q string, flat bool) {
		t.Helper()
		want := typedRows(p.mustPlain(q))
		before := segGroupFlatHits.Load()
		got := typedRows(p.mustFast(q))
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s %s: fast and plain differ (%d and %d rows)", label, q, len(got), len(want))
		}
		if JITEnabled() && (segGroupFlatHits.Load() > before) != flat {
			t.Errorf("%s %s: flat ran=%v", label, q, !flat)
		}
	}
	queries := []string{
		`SELECT k, count(*) FROM t GROUP BY k`,
		`SELECT k, count(*), sum(v), min(v), max(v) FROM t GROUP BY k ORDER BY k DESC`,
		`SELECT k, id, count(*) FROM t GROUP BY k`,
		`SELECT k FROM t GROUP BY k HAVING sum(v) > 30`,
		`SELECT k, max(big), count(v) FROM t GROUP BY k`,
	}
	for _, q := range queries {
		check("segments", q, true)
	}
	check("segments", `SELECT k, sum(big) FROM t GROUP BY k`, false)
	p.delta(fmt.Sprintf(`INSERT INTO t VALUES(%d, 7, 99, 1), (%d, 62999, -99, 2)`, n+1, n+2))
	for _, q := range queries {
		check("delta", q, !strings.Contains(q, " id,"))
	}
}
