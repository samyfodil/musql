package engine

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestOrderSatisfiedNoSorter: an ORDER BY the planned scan already walks --
// the rowid, either way, or an index -- runs no sorter, as in C, and answers
// in C's order: rows tied on an index column in rowid order, reversed when the
// index is walked backwards. The table spans several segments whose key ranges
// interleave; after writes the segments no longer answer alone.
func TestOrderSatisfiedNoSorter(t *testing.T) {
	const n = 90000
	p := newSegPair(t,
		`CREATE TABLE u(a, b)`,
		fmt.Sprintf(`INSERT INTO u SELECT (value * 7919) %% 1009, value * 3 FROM generate_series(1, %d)`, n),
		`CREATE INDEX ua ON u(a)`)
	type row struct{ rowid, a, b int64 }
	rows := make([]row, n)
	for i := range rows {
		v := int64(i + 1)
		rows[i] = row{v, v * 7919 % 1009, v * 3}
	}
	render := func(rs []row, f func(row) string, off, lim int) string {
		rs = rs[min(off, len(rs)):]
		if lim >= 0 {
			rs = rs[:min(lim, len(rs))]
		}
		var sb strings.Builder
		for i, r := range rs {
			if i > 0 {
				sb.WriteByte('|')
			}
			sb.WriteString(f(r))
		}
		return sb.String()
	}
	byKey := func(desc bool) []row {
		rs := slices.Clone(rows)
		slices.SortFunc(rs, func(x, y row) int {
			c := cmp.Or(cmp.Compare(x.a, y.a), cmp.Compare(x.rowid, y.rowid))
			if desc {
				return -c
			}
			return c
		})
		return rs
	}
	asc, desc := byKey(false), byKey(true)
	ridDesc := slices.Clone(rows)
	slices.Reverse(ridDesc)
	ra := func(r row) string { return fmt.Sprintf("%d %d", r.rowid, r.a) }
	b := func(r row) string { return fmt.Sprint(r.b) }
	cases := []struct {
		q, want string
	}{
		{`SELECT rowid, a FROM u ORDER BY a`, render(asc, ra, 0, -1)},
		{`SELECT rowid, a FROM u ORDER BY a DESC`, render(desc, ra, 0, -1)},
		{`SELECT rowid, a FROM u ORDER BY a LIMIT 5 OFFSET 40000`, render(asc, ra, 40000, 5)},
		{`SELECT rowid, a FROM u ORDER BY a DESC LIMIT 5 OFFSET 40000`, render(desc, ra, 40000, 5)},
		{`SELECT b FROM u ORDER BY rowid`, render(rows, b, 0, -1)},
		{`SELECT b FROM u ORDER BY rowid DESC`, render(ridDesc, b, 0, -1)},
		{`SELECT b FROM u ORDER BY rowid LIMIT 3 OFFSET 89990`, render(rows, b, 89990, 3)},
	}
	run := func(label string) {
		t.Helper()
		for _, jitOn := range []bool{true, false} {
			old := vmJITEnabled
			vmJITEnabled = jitOn
			for _, c := range cases {
				if got := renderPlain(p.mustFast(c.q)); got != c.want {
					t.Errorf("%s jit=%v %s:\n%.300s\nwant %.300s", label, jitOn, c.q, got, c.want)
				}
				for _, op := range p.mustFast("EXPLAIN " + c.q) {
					if op[1].Typ == Text && string(op[1].S) == "SorterOpen" {
						t.Errorf("%s %s: sorts", label, c.q)
					}
				}
			}
			vmJITEnabled = old
		}
	}
	run("segments")
	p.delta(`UPDATE u SET b = b WHERE rowid = 7`)
	run("delta")
}
