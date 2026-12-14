package engine

import (
	"fmt"
	"testing"
)

// TestSegDistinctWalk: a DISTINCT count, sum, total or avg of an indexed
// column whose order the file stores walks that order and steps only on a
// changed value, answering as the loop does over TEXT with NULLs and case
// variants, a column of every storage class (1 and 1.0 among them), a REAL
// column holding integers, an INTEGER one holding TEXT and NULLs (whose sum
// walks only where the order is stored), a NOCASE comparison over the BINARY
// order, and an order walked backwards. Rows in the delta log go back to the
// loop.
func TestSegDistinctWalk(t *testing.T) {
	const n = 20000
	setup := []string{
		`CREATE TABLE t(a INTEGER, c TEXT, d, e REAL, f INTEGER)`,
		fmt.Sprintf(`INSERT INTO t SELECT value,
			CASE WHEN value %% 101 = 0 THEN NULL WHEN value %% 7 = 0 THEN 'K' || (value * 7919 %% 409) ELSE 'k' || (value * 7919 %% 409) END,
			CASE value %% 6 WHEN 0 THEN value * 31 %% 97 WHEN 1 THEN (value %% 13) + 0.5 WHEN 2 THEN 'x' || (value %% 7)
				WHEN 3 THEN CAST('b' || (value %% 3) AS BLOB) WHEN 4 THEN 1.0 ELSE NULL END,
			value * 7 %% 53, CASE WHEN value %% 89 = 0 THEN 'f' WHEN value %% 83 = 0 THEN NULL ELSE value * 13 %% 211 END
			FROM generate_series(1, %d)`, n),
		`CREATE INDEX tc ON t(c)`,
		`CREATE INDEX td ON t(d)`,
		`CREATE INDEX te ON t(e)`,
		`CREATE INDEX tf ON t(f)`,
		`CREATE TABLE w(c TEXT COLLATE NOCASE)`,
		`INSERT INTO w SELECT c FROM t`,
		`CREATE INDEX wc ON w(c COLLATE BINARY)`,
	}
	queries := []struct {
		q    string
		walk bool
	}{
		{`SELECT count(DISTINCT c) FROM t`, true},
		{`SELECT sum(DISTINCT c), total(DISTINCT c), avg(DISTINCT c) FROM t`, true},
		{`SELECT count(DISTINCT d) FROM t`, true},
		{`SELECT sum(DISTINCT d) FROM t`, true},
		{`SELECT avg(DISTINCT d) FROM t`, true},
		{`SELECT total(DISTINCT d) FROM t`, true},
		{`SELECT count(DISTINCT e), sum(DISTINCT e) FROM t`, true},
		{`SELECT sum(DISTINCT f), avg(DISTINCT f), total(DISTINCT f) FROM t`, true},
		{`SELECT count(DISTINCT c COLLATE NOCASE) FROM t`, true},
		{`SELECT count(DISTINCT c) FROM w`, false},
		{`SELECT count(DISTINCT c), count(c) FROM t`, false},
		{`SELECT count(DISTINCT c) FROM (SELECT c FROM t ORDER BY c DESC)`, false},
	}
	p := newSegPair(t, setup...)
	check := func(stage string, logged bool) {
		for _, q := range queries {
			segDistinctWalkOff = true
			_, ask := coverSession(t, p.path)
			want := ask(q.q)
			segDistinctWalkOff = false
			_, ask = coverSession(t, p.path)
			walks := segDistinctWalks.Load()
			if got := ask(q.q); got != want {
				t.Errorf("%s %s: %s, the loop %s", stage, q.q, got, want)
			}
			if got := segDistinctWalks.Load() != walks; got != (q.walk && !logged && jitEnabled) {
				t.Errorf("%s %s: walked the order: %v", stage, q.q, got)
			}
		}
	}
	check("compacted", false)
	p.delta(`UPDATE t SET c = 'zz', d = 'zz' WHERE rowid = 5`)
	check("in the log", true)
	p.delta(`VACUUM`)
	check("compacted again", false)
	_, ask := coverSession(t, p.path)
	if got := ask(`SELECT count(DISTINCT c) FROM t`); got != "819" {
		t.Errorf("count(DISTINCT c) = %s, want 819", got)
	}
}
