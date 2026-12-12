package engine

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestMixedIndexColumnMatchesPlain: an indexed INTEGER column holding NULLs,
// TEXT and BLOBs among its INTEGERs, in the segments or in the delta log. Its
// sum is served by the segment kernel where no order of the rows can change
// it, its range by the index seek, and its walk in the index's order, and every
// answer is the plain loop's; the walk's order is the one sorting the rows by
// value and rowid gives.
func TestMixedIndexColumnMatchesPlain(t *testing.T) {
	stmts := []string{
		`CREATE TABLE t(a INTEGER, b INTEGER, k INTEGER, c)`,
		`CREATE INDEX tb ON t(b)`,
		`CREATE INDEX tc ON t(c)`,
		`CREATE TABLE r(a INTEGER, c)`,
		`CREATE INDEX rc ON r(c)`,
	}
	for i := 1; i <= 3000; i++ {
		b := fmt.Sprint((i * 7919) % 500)
		if i%97 == 0 {
			b = "NULL"
		}
		c := fmt.Sprint(i % 50)
		if i%10 == 0 {
			c = "NULL"
		}
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO t VALUES(%d,%s,%d,%s)`, i, b, i%7, c))
	}
	odd := []string{`'x1'`, `'5abc'`, `'12'`, `'-3'`, `x'3132'`, `'zz'`, `'x1'`, `''`, `'2.0'`}
	extra := func(base int) []string {
		var out []string
		for j, v := range odd {
			out = append(out, fmt.Sprintf(`INSERT INTO t VALUES(%d,%s,%d,%s)`, base+j, v, j%7, v))
		}
		return out
	}
	queries := []string{
		`SELECT sum(b) FROM t`,
		`SELECT sum(b) FROM t WHERE k < 3`,
		`SELECT sum(b) FROM t WHERE b > 490`,
		`SELECT sum(b) FROM t WHERE b >= 'a'`,
		`SELECT count(*) FROM t WHERE b > 490`,
		`SELECT sum(c) FROM t`,
		`SELECT count(*) FROM t WHERE c IS NOT NULL`,
		`SELECT sum(a) FROM t WHERE c IS NOT NULL`,
		`SELECT group_concat(b) FROM t`,
		`SELECT group_concat(b) FROM t WHERE b > 490`,
		`SELECT b, a FROM t ORDER BY b LIMIT 40`,
		`SELECT DISTINCT k, b FROM t ORDER BY b`,
		`SELECT DISTINCT k, b FROM t ORDER BY b DESC`,
		`SELECT sum(c), group_concat(c) FROM r`,
	}
	walk := func(t *testing.T, label string, p *segPair, where string) {
		t.Helper()
		_, rows, err := p.fast(`SELECT group_concat(b) FROM t` + where)
		if err != nil {
			t.Fatal(err)
		}
		_, all, err := p.fast(`SELECT b, rowid, CAST(b AS TEXT) FROM t NOT INDEXED` + where)
		if err != nil {
			t.Fatal(err)
		}
		slices.SortStableFunc(all, func(x, y []Value) int {
			if c := compareValues(x[0], y[0]); c != 0 {
				return c
			}
			return cmp.Compare(x[1].I, y[1].I)
		})
		var want []string
		for _, r := range all {
			if r[0].Typ != Null {
				want = append(want, valueText(r[2]))
			}
		}
		if got := strings.Split(valueText(rows[0][0]), ","); !slices.Equal(got, want) {
			i := 0
			for i < min(len(got), len(want)) && got[i] == want[i] {
				i++
			}
			t.Errorf("%s: group_concat(b)%s walked %d values, the index %d, apart from the %d-th: %q, want %q",
				label, where, len(got), len(want), i, got[i:min(i+5, len(got))], want[i:min(i+5, len(want))])
		}
	}
	check := func(label string, p *segPair, served int64) {
		t.Helper()
		ResetSegFilterCountersForTest()
		p.same(t, label, `SELECT sum(b) FROM t`)
		if s, _ := SegFilterCountersForTest(); JITEnabled() && s < served {
			t.Errorf("%s: sum(b) served by the kernel %d times, want %d", label, s, served)
		}
		for _, q := range queries {
			p.same(t, label, q)
		}
		walk(t, label, p, "")
		walk(t, label, p, " WHERE b > 490")
	}

	// The odd values in the segments.
	p := newSegPair(t, append(slices.Clone(stmts), extra(10000)...)...)
	check("segments", p, 1)
	// And in the delta log beside them.
	p = newSegPair(t, stmts...)
	p.delta(extra(10000)...)
	check("delta", p, 1)
	// A value no order may add the same declines to the loop, in the
	// index's order.
	p.delta(`INSERT INTO t VALUES(20000,'1.5x',1,2.5)`, `INSERT INTO r VALUES(1,'1.5x'),(2,1e300),(3,-1e300),(4,1)`)
	check("fraction", p, 0)
}
