package engine

import (
	"slices"
	"testing"
)

// TestSegCountByNull: a count() of a column holding NULLs or values
// of several classes counts its NULL indicator in the segment program, and
// answers as the loop does, with rows in the delta log too.
func TestSegCountByNull(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE u(a INTEGER, d, b INTEGER, c TEXT, e REAL)`,
		`INSERT INTO u SELECT value,
			CASE value % 5 WHEN 0 THEN NULL WHEN 1 THEN 'd' || value WHEN 2 THEN value + 0.5 WHEN 3 THEN x'00ff' ELSE value END,
			CASE WHEN value % 7 = 0 THEN NULL ELSE value END,
			CASE WHEN value % 9 = 0 THEN NULL ELSE 'c' || value END,
			CASE WHEN value % 4 = 0 THEN NULL ELSE value * 0.5 END
			FROM generate_series(1, 5000)`)
	served := []string{
		`SELECT count(d) FROM u`,
		`SELECT count(b) FROM u`,
		`SELECT count(c) FROM u`,
		`SELECT count(e) FROM u`,
		`SELECT count(d), count(b), count(*) FROM u`,
		`SELECT count(d) FROM u WHERE a > 100`,
		`SELECT count(d), sum(a) FROM u`,
	}
	loop := []string{
		`SELECT count(d), max(d) FROM u`,
	}
	check := func(logged bool) {
		for _, q := range slices.Concat(served, loop) {
			before := segProgAnswers.Load()
			got := typedRows(p.mustFast(q))
			answered := segProgAnswers.Load() > before
			if want := typedRows(p.mustPlain(q)); !slices.Equal(got, want) {
				t.Errorf("%s (logged %v): %v, the loop answers %v", q, logged, got, want)
			}
			if columnarOn() && !logged && slices.Contains(served, q) && !answered {
				t.Errorf("%s: the segment program did not answer", q)
			}
		}
	}
	check(false)
	p.delta(`UPDATE u SET d = NULL, e = 1.5 WHERE a % 13 = 0`, `INSERT INTO u(a, d) VALUES(9001, 'z')`)
	check(true)
}
