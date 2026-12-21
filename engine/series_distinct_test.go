package engine

import (
	"fmt"
	"strings"
	"testing"
)

// TestSeriesDistinctOrdered: a DISTINCT over generate_series led by its VALUE
// is ordered as C orders it, the module walking the series ascending, and
// tests each row against the one before (WHERE_DISTINCT_ORDERED); any other
// result set keeps its DISTINCT set.
func TestSeriesDistinctOrdered(t *testing.T) {
	p := newSegPair(t, `CREATE TABLE t(a)`)
	for _, tc := range []struct{ q, want string }{
		{`SELECT DISTINCT value FROM generate_series(10, 1, -1)`, "1 2 3 4 5 6 7 8 9 10"},
		{`SELECT DISTINCT value, step FROM generate_series(10, 1, -2) LIMIT 3`, "2 -2 4 -2 6 -2"},
		{`SELECT DISTINCT step, value FROM generate_series(10, 1, -2)`, "-2 10 -2 8 -2 6 -2 4 -2 2"},
		{`SELECT DISTINCT value FROM generate_series(1, 20) WHERE value % 3 = 0`, "3 6 9 12 15 18"},
		{`SELECT DISTINCT value % 3 FROM generate_series(1, 20)`, "1 2 0"},
		{`SELECT DISTINCT value FROM generate_series(1, 5) ORDER BY value DESC`, "5 4 3 2 1"},
		{`SELECT count(value), sum(value) FROM (SELECT DISTINCT value FROM generate_series(1, 100000))`, "100000 5000050000"},
		{`SELECT count(*) FROM (SELECT DISTINCT value, start FROM generate_series(-50, 50, 7))`, "15"},
	} {
		var got []string
		for _, r := range p.mustFast(tc.q) {
			for _, v := range r {
				if v.Typ != Int {
					t.Fatalf("%s: %v is not an INTEGER", tc.q, v)
				}
				got = append(got, fmt.Sprint(v.I))
			}
		}
		if g := strings.Join(got, " "); g != tc.want {
			t.Errorf("%s: %s, want %s", tc.q, g, tc.want)
		}
	}
}
