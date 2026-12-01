package engine

import (
	"fmt"
	"testing"
)

// TestSegAvgOverflowGoesOnInFloat checks that an avg() or total() whose
// integer sum leaves int64 goes on in floating point from that row, as C's
// sumStep does, in the compiled run rather than the loop: over a series and a
// table, past values of 2^52 and more (added in two steps), with a filter,
// with delta rows after the segments, and declining where the argument
// itself overflows.
func TestSegAvgOverflowGoesOnInFloat(t *testing.T) {
	const crossing = `CASE value WHEN 1 THEN 9223372036854775800 WHEN 65537 THEN 10 WHEN 65538 THEN -10 ELSE value END`
	p := newSegPair(t,
		`CREATE TABLE t(v INT, w INT)`,
		`INSERT INTO t SELECT `+crossing+`, value FROM generate_series(1, 200000)`,
		`CREATE TABLE b(v INT)`,
		`INSERT INTO b SELECT CASE WHEN value % 3 = 0 THEN 4611686018427387904 + value * 16383 ELSE -(value * 99991) END FROM generate_series(1, 100000)`,
	)
	queries := []string{
		`SELECT avg(value) FROM generate_series(30744573000000, 30744573000000 + 300000)`,
		`SELECT total(value) FROM generate_series(30744573000000, 30744573000000 + 300000)`,
		`SELECT avg(value + 1) FROM generate_series(30744573000000, 30744573000000 + 300000)`,
		`SELECT avg(-value) FROM generate_series(30744573000000, 30744573000000 + 300000)`,
		`SELECT avg(value) FROM generate_series(30744000000000, 30744000000000 + 300000)`,
		`SELECT avg(value * 4) FROM generate_series(2305843009213693000, 2305843009213693000 + 2000)`,
		`SELECT avg(v), total(v) FROM t`,
		`SELECT avg(v) FROM t`,
		`SELECT total(v) FROM t WHERE w % 5 <> 1`,
		`SELECT avg(v) FROM b`,
		`SELECT total(v) FROM b WHERE v > 0`,
		`SELECT avg(v * 2) FROM b`,
	}
	check := func() {
		for _, q := range queries {
			_, prow, perr := p.plain(q)
			_, frow, ferr := p.fast(q)
			want, got := fmt.Sprint(typedRows(prow), perr), fmt.Sprint(typedRows(frow), ferr)
			if got != want {
				t.Errorf("%s:\n fast  %s\n plain %s", q, got, want)
			}
		}
	}
	check()
	for _, q := range []string{
		`SELECT avg(value) FROM generate_series(30744573000000, 30744573000000 + 300000)`,
		`SELECT avg(v) FROM t`,
		`SELECT avg(v) FROM b`,
	} {
		before, declined := segSumApprox.Load(), segFilterDeclined.Load()
		if _, _, err := p.fast(q); err != nil {
			t.Fatal(err)
		}
		if JITEnabled() && (segFilterDeclined.Load() != declined || segSumApprox.Load() == before) {
			t.Errorf("%s: not carried into floating point by the compiled run", q)
		}
	}
	p.delta(`INSERT INTO t VALUES(9223372036854775000, 1), (7, 2), (-3, 3)`, `INSERT INTO b VALUES(9223372036854775000)`)
	check()
}
