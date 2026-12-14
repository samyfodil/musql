package engine

import (
	"slices"
	"testing"
)

// TestSegTextKeyCompare: a comparison of a clean TEXT column with a bound TEXT
// of at most 7 bytes runs in the segment program as a comparison of keys,
// with NULs, the empty string and values longer than a key among the
// values, the bound on either side. Each answers as the loop does. A longer
// bound, a bound of another class, a NOCASE comparison, a column holding a
// NULL and rows in the delta log go to the loop.
func TestSegTextKeyCompare(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE k(s TEXT, n TEXT COLLATE NOCASE)`,
		`INSERT INTO k SELECT
			CASE value % 12 WHEN 0 THEN '' WHEN 1 THEN 'a' WHEN 2 THEN 'ab' WHEN 3 THEN 'abcdefg' WHEN 4 THEN 'abcdefgh'
				WHEN 5 THEN 'abcdefgz' WHEN 6 THEN 'a' || char(0) WHEN 7 THEN 'a' || char(0) || 'b' WHEN 8 THEN 'B'
				WHEN 9 THEN 'b' WHEN 10 THEN 'abcdefg' || char(0) ELSE 'é' END,
			CASE value % 3 WHEN 0 THEN 'x' WHEN 1 THEN 'X' ELSE 'y' END
			FROM generate_series(1, 4000)`,
		`CREATE TABLE u(a INTEGER, c TEXT)`,
		`INSERT INTO u SELECT value, CASE WHEN value % 9 = 0 THEN NULL ELSE 'c' || value END FROM generate_series(1, 3000)`)
	var served, eq []string
	for _, op := range []string{">", ">=", "<", "<=", "=", "<>"} {
		for _, b := range []string{"''", "'a'", "'ab'", "'abcdefg'", "'b'", "'B'", "'é'"} {
			qs := []string{`SELECT count(n) FROM k WHERE s ` + op + ` ` + b, `SELECT count(s) FROM k WHERE ` + b + ` ` + op + ` s`}
			if op == "=" {
				// The column's equality index answers instead.
				eq = append(eq, qs...)
			} else {
				served = append(served, qs...)
			}
		}
	}
	loop := []string{
		`SELECT count(n) FROM k WHERE s > 'abcdefgh'`,
		`SELECT count(n) FROM k WHERE s >= 'abcdefg' || char(0)`,
		`SELECT count(n) FROM k WHERE s > 5`,
		`SELECT count(s) FROM k WHERE n > 'X'`,
		`SELECT count(s) FROM k WHERE s > 'a' COLLATE NOCASE`,
		`SELECT count(a) FROM u WHERE c > 'c5'`,
	}
	check := func(logged bool) {
		for _, q := range slices.Concat(served, eq, loop) {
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
	p.delta(`INSERT INTO k VALUES('ab', 'x'), (NULL, 'y')`, `UPDATE k SET s = 'b' WHERE rowid = 5`)
	check(true)
}
