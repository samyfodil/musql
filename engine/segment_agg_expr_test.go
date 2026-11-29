package engine

import (
	"fmt"
	"testing"
)

// TestSegmentAggregateInAnExpression verifies aggregates in expressions.
func TestSegmentAggregateInAnExpression(t *testing.T) {
	stmts := []string{`CREATE TABLE nums(x INTEGER)`}
	for i := 1; i <= 5; i++ {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO nums VALUES(%d)`, i))
	}
	p := newSegPair(t, stmts...)

	for _, q := range []string{
		`SELECT count(*) FROM nums`,
		`SELECT sum(x) FROM nums`,
		`SELECT min(x), max(x) FROM nums`,
		`SELECT count(*) FROM nums WHERE x > 2`,
		`SELECT count(*) + 1 FROM nums`,
		`SELECT 1 + count(*) FROM nums`,
		`SELECT count(*) * 2 FROM nums`,
		`SELECT -count(*) FROM nums`,
		`SELECT -count(*) * -31 FROM nums`,
		`SELECT sum(x) + 1 FROM nums`,
		`SELECT max(x) + 1 FROM nums`,
		`SELECT count(*) - count(*) FROM nums`,
		`SELECT abs(-count(*)) FROM nums`,
		`SELECT count(*) + 1 FROM nums WHERE x > 2`,
		`SELECT min(x) + max(x) FROM nums`,
	} {
		want := p.mustPlain(q)
		got := p.mustFast(q)
		render := func(rows [][]Value) string {
			out := ""
			for _, r := range rows {
				for _, c := range r {
					out += fmt.Sprintf("%d:%d|", c.Typ, c.I)
				}
				out += ";"
			}
			return out
		}
		if render(got) != render(want) {
			t.Errorf("%s\n fast:  %s\n plain: %s", q, render(got), render(want))
		}
	}
}

// TestSegmentAggregateExpressionServed: an output that is an expression around
// its one aggregate is answered by the columnar guard, evaluating the
// expression over the guard's value as the loop's result step would: the same
// value, NULL, overflow to REAL, or the aggregate's own "integer overflow".
func TestSegmentAggregateExpressionServed(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE t(x INTEGER)`,
		`INSERT INTO t SELECT value FROM generate_series(1, 100000)`,
		`CREATE TABLE big(v INTEGER)`,
		`INSERT INTO big SELECT CASE value WHEN 1 THEN 9223372036854775800 ELSE 0 END FROM generate_series(1, 1000)`)
	for _, q := range []string{
		`SELECT count(*) + 1 FROM t`,
		`SELECT count(*) * 2 FROM t WHERE x > 70000`,
		`SELECT sum(x) - 7 FROM t`,
		`SELECT sum(x) / 3 FROM t WHERE x < 1000`,
		`SELECT sum(x) + 1 FROM t WHERE x > 200000`,
		`SELECT typeof(sum(x) + 9223372036854775000), sum(x) + 9223372036854775000 FROM t`,
		`SELECT sum(v) + 100 FROM big`,
		`SELECT sum(v) * 2, typeof(sum(v) * 2) FROM big`,
		`SELECT sum(value) + 1 FROM generate_series(1, 1000000)`,
		`SELECT count(*) * 2, sum(value) - 7, -max(value) FROM generate_series(1, 300000)`,
		`SELECT coalesce(sum(value), -1) FROM generate_series(5, 1)`,
		`SELECT sum(value) + 9223372036854775000 FROM generate_series(1, 100000)`,
		`SELECT sum(value) + 1 FROM generate_series(4611686018427387904, 4611686018427387904 + 1000)`,
		`SELECT min(value) || 'x', abs(-sum(value)) FROM generate_series(1, 70000)`,
		`SELECT count(*) + 1 FROM generate_series(1, 300) a, generate_series(1, 300) b WHERE a.value < b.value`,
	} {
		_, prow, perr := p.plain(q)
		served := segFilterServed.Load()
		_, frow, ferr := p.fast(q)
		want, got := fmt.Sprint(typedRows(prow), perr), fmt.Sprint(typedRows(frow), ferr)
		if got != want {
			t.Errorf("%s:\n fast  %s\n plain %s", q, got, want)
		}
		if JITEnabled() && ferr == nil && segFilterServed.Load() == served { // a raised overflow returns before counting
			t.Errorf("%s: not served by the columnar guard", q)
		}
	}
}
