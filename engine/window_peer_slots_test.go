package engine

import (
	"errors"
	"fmt"
	"testing"
)

// TestWindowPeerSlotsAnswersWhatNoSwapShows: a window over a join whose loop
// order is not proven answers when its output reads nothing that differs
// between peers (#416), and declines when it does.
func TestWindowPeerSlotsAnswersWhatNoSwapShows(t *testing.T) {
	p := newSegPair(t, `CREATE TABLE t(x)`)
	const from = ` FROM generate_series(1,3) a, generate_series(1,3) b`
	const ctes = `WITH a(x) AS (VALUES(1),(2),(3)), b(y) AS (VALUES(1),(2),(3)) `
	for _, c := range []struct{ q, want string }{
		{`SELECT max(i), min(i), count(*) FROM (SELECT row_number() OVER () i FROM generate_series(1,30) a, generate_series(1,30) b)`, `[[900 1 900]]`},
		{`SELECT row_number() OVER ()` + from, `[[1] [2] [3] [4] [5] [6] [7] [8] [9]]`},
		{`SELECT ntile(2) OVER (), count(*) OVER (), row_number() OVER ()` + from, `[[1 9 1] [1 9 2] [1 9 3] [1 9 4] [1 9 5] [2 9 6] [2 9 7] [2 9 8] [2 9 9]]`},
		{`SELECT row_number() OVER () * 2 + 1` + from + ` WHERE a.value < 3`, `[[3] [5] [7] [9] [11] [13]]`},
		{ctes + `SELECT row_number() OVER () FROM a, b WHERE x + y > 4`, `[[1] [2] [3]]`},
		{ctes + `SELECT count(*) OVER (), row_number() OVER () FROM a, b`, `[[9 1] [9 2] [9 3] [9 4] [9 5] [9 6] [9 7] [9 8] [9 9]]`},
	} {
		_, got, err := p.fast(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if g := fmt.Sprint(intRows(got)); g != c.want {
			t.Errorf("%s:\n got  %s\n want %s", c.q, g, c.want)
		}
	}
	for _, q := range []string{
		`SELECT a.value, row_number() OVER ()` + from,
		`SELECT row_number() OVER (), a.value + b.value` + from,
		`SELECT row_number() OVER (), lead(a.value) OVER ()` + from,
		`SELECT row_number() OVER (), row_number() OVER (ORDER BY 1 + 0)` + from,
		ctes + `SELECT x, row_number() OVER () FROM a, b`,
	} {
		if _, _, err := p.fast(q); !errors.Is(err, errVDBEUnsupported) {
			t.Errorf("%s: %v, want a decline: a swap of two peers shows", q, err)
		}
	}
}

func intRows(rows [][]Value) [][]int64 {
	out := make([][]int64, len(rows))
	for i, r := range rows {
		for _, v := range r {
			out[i] = append(out[i], v.I)
		}
	}
	return out
}
