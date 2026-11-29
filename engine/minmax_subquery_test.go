package engine

import (
	"fmt"
	"testing"
)

// TestMinMaxSubqueryLimit: min() or max() over a FROM subquery ordered on its
// column in C's direction for it reads the subquery's first row only -- the
// value, and the other columns from that row, ties in the order the subquery
// gives them -- and every other shape is left to read every row.
func TestMinMaxSubqueryLimit(t *testing.T) {
	const n = 300000
	a := func(v int64) (int64, bool) { return v * 7919 % 100003, v%97 != 0 }
	var maxA, maxB, minA, minB int64 = -1, 0, 1 << 62, 0
	for v := int64(1); v <= n; v++ {
		x, ok := a(v)
		if !ok {
			continue
		}
		if x > maxA || x == maxA && v > maxB {
			maxA, maxB = x, v
		}
		if x < minA || x == minA && v < minB {
			minA, minB = x, v
		}
	}
	p := newSegPair(t,
		`CREATE TABLE u(a, b)`,
		fmt.Sprintf(`INSERT INTO u SELECT CASE WHEN value %% 97 = 0 THEN NULL ELSE value * 7919 %% 100003 END, value FROM generate_series(1, %d)`, n),
		`CREATE INDEX ua ON u(a)`)
	for _, c := range []struct {
		q, want string
	}{
		{`SELECT max(a) FROM (SELECT a FROM u ORDER BY a DESC)`, fmt.Sprint(maxA)},
		{`SELECT max(x), y FROM (SELECT a AS x, b AS y FROM u ORDER BY 1 DESC)`, fmt.Sprint(maxA, " ", maxB)},
		{`SELECT min(a), b FROM (SELECT a, b FROM u ORDER BY u.a NULLS LAST, b)`, fmt.Sprint(minA, " ", minB)},
		{`SELECT max(value) FROM (SELECT value FROM generate_series(1, 300000) ORDER BY value DESC)`, "300000"},
		{`SELECT max(a) FROM (SELECT a FROM u ORDER BY a)`, ""},
		{`SELECT min(a) FROM (SELECT a FROM u ORDER BY a)`, ""},
		{`SELECT max(a) FROM (SELECT a FROM u ORDER BY a DESC NULLS FIRST)`, ""},
		{`SELECT max(a) FROM (SELECT a FROM u ORDER BY a DESC) WHERE a < 5`, ""},
		{`SELECT max(a) FROM (SELECT a FROM u ORDER BY a DESC LIMIT 5)`, ""},
		{`SELECT max(a), count(*) FROM (SELECT a FROM u ORDER BY a DESC)`, ""},
		{`SELECT max(b) FROM (SELECT a, b FROM u ORDER BY a DESC)`, ""},
	} {
		stmt, err := ParseSelect(c.q)
		if err != nil {
			t.Fatal(err)
		}
		lim := stmt.From[0].Subquery.Limit
		if limited := minMaxSubqueryLimit(stmt) != stmt; limited != (c.want != "") {
			t.Errorf("%s: limited=%v", c.q, limited)
		}
		if stmt.From[0].Subquery.Limit != lim {
			t.Errorf("%s: the statement was mutated", c.q)
		}
		if c.want == "" {
			continue
		}
		if got := renderPlain(p.mustFast(c.q)); got != c.want {
			t.Errorf("%s: %s, want %s", c.q, got, c.want)
		}
	}
}
