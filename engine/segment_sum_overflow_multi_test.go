package engine

import (
	"fmt"
	"testing"
)

// TestSegSumOverflowBesideOthers checks that a sum() computed in one pass
// with counts, min()s and max()s raises C's "integer overflow" as the loop
// does, from the compiled run: where the running sum leaves int64, even when
// a later row brings it back, and not when a later step of another
// aggregate's argument leaves int64 itself or the sum is an avg().
func TestSegSumOverflowBesideOthers(t *testing.T) {
	const crossing = `CASE value WHEN 1 THEN 9223372036854775800 WHEN 65537 THEN 10 WHEN 65538 THEN -10 ELSE 0 END`
	p := newSegPair(t,
		`CREATE TABLE t(v INT, w INT)`,
		`INSERT INTO t SELECT `+crossing+`, CASE value WHEN 150000 THEN 4611686018427387904 ELSE value END FROM generate_series(1, 200000)`,
		`CREATE TABLE s(v INT)`,
		`INSERT INTO s SELECT value % 1000 - 500 FROM generate_series(1, 200000)`,
	)
	queries := []string{
		`SELECT sum(value), count(*) FROM generate_series(30744573000000, 30744573000000 + 300000)`,
		`SELECT sum(value), count(*) FROM generate_series(30744000000000, 30744000000000 + 300000)`,
		`SELECT sum(value) + count(*) FROM generate_series(9223372036854000000, 9223372036854000000 + 300000)`,
		`SELECT sum(` + crossing + `), min(value), max(value), count(value) FROM generate_series(1, 200000)`,
		`SELECT count(*), sum(` + crossing + `) FROM generate_series(1, 70000)`,
		`SELECT sum(value + 1), count(*) FROM generate_series(30744573000000, 30744573000000 + 300000)`,
		`SELECT sum(value), max(value * 4) FROM generate_series(2305843009213693000, 2305843009213693000 + 2000)`,
		`SELECT avg(value), count(*) FROM generate_series(30744573000000, 30744573000000 + 300000)`,
		`SELECT sum(v), count(*), max(v) FROM t`,
		`SELECT count(*), sum(v), min(v) FROM t WHERE v >= -100`,
		`SELECT sum(v), max(w * 2) FROM t`,
		`SELECT sum(v), avg(v) FROM t`,
		`SELECT sum(v), count(*), min(v), max(v) FROM s`,
	}
	for _, q := range queries {
		_, prow, perr := p.plain(q)
		_, frow, ferr := p.fast(q)
		want, got := fmt.Sprint(typedRows(prow), perr), fmt.Sprint(typedRows(frow), ferr)
		if got != want {
			t.Errorf("%s:\n fast  %s\n plain %s", q, got, want)
		}
	}
	// The error is the one compiled pass's, not the loop's or a pass per
	// aggregate's.
	for _, q := range []string{
		`SELECT sum(v), count(*), max(v) FROM t WHERE w > 0 AND w < 100000`,
		`SELECT sum(value), count(*) FROM generate_series(30744573000000, 30744573000000 + 300000)`,
	} {
		latched, declined := segOnePassLatched.Load(), segFilterDeclined.Load()
		if _, _, err := p.fast(q); err == nil {
			t.Fatalf("%s: no error", q)
		}
		if JITEnabled() && (segFilterDeclined.Load() != declined || segOnePassLatched.Load() != latched+1) {
			t.Errorf("%s: not raised by its one pass", q)
		}
	}
}
