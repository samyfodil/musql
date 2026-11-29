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

// TestSeriesOrderNoSorter: a generate_series ordered by its value, either way,
// walks the series in that order and runs no sorter, as in C; an IN the module
// loops over leaves the sorter, whose order the loops do not give.
func TestSeriesOrderNoSorter(t *testing.T) {
	p := newSegPair(t, `CREATE TABLE z(a)`)
	seq := func(lo, hi, step int, desc bool, keep func(int) bool) []string {
		var out []string
		for v := lo; v <= hi; v += step {
			if keep == nil || keep(v) {
				out = append(out, fmt.Sprint(v))
			}
		}
		if desc {
			slices.Reverse(out)
		}
		return out
	}
	join := func(vs []string, sep string) string { return strings.Join(vs, sep) }
	all := func(int) bool { return true }
	cases := []struct {
		q, want string
		sorts   bool
	}{
		{`SELECT value FROM generate_series(1, 3000) ORDER BY value`, join(seq(1, 3000, 1, false, nil), "|"), false},
		{`SELECT value FROM generate_series(1, 3000) ORDER BY value DESC`, join(seq(1, 3000, 1, true, nil), "|"), false},
		{`SELECT value FROM generate_series(1, 3000, 7) ORDER BY value DESC LIMIT 3 OFFSET 5`, join(seq(1, 3000, 7, true, nil)[5:8], "|"), false},
		{`SELECT value FROM generate_series(1, 90) WHERE value % 3 = 0 ORDER BY value DESC`, join(seq(1, 90, 1, true, func(v int) bool { return v%3 == 0 }), "|"), false},
		{`SELECT group_concat(value) FROM (SELECT value FROM generate_series(1, 40) ORDER BY value DESC)`, join(seq(1, 40, 1, true, all), ","), false},
		{`SELECT value FROM generate_series(1, 10) WHERE step IN (2, 3) ORDER BY value DESC`, "10|9|7|7|5|4|3|1|1", true},
	}
	for _, jitOn := range []bool{true, false} {
		old := vmJITEnabled
		vmJITEnabled = jitOn
		for _, c := range cases {
			if got := renderPlain(p.mustFast(c.q)); got != c.want {
				t.Errorf("jit=%v %s:\n%.300s\nwant %.300s", jitOn, c.q, got, c.want)
			}
			sorts := false
			for _, op := range p.mustFast("EXPLAIN " + c.q) {
				sorts = sorts || op[1].Typ == Text && string(op[1].S) == "SorterOpen"
			}
			if sorts != c.sorts {
				t.Errorf("%s: sorts=%v, want %v", c.q, sorts, c.sorts)
			}
		}
		vmJITEnabled = old
	}
}

// TestOrderSatisfiedBigNull: an ORDER BY placing NULLs against its direction,
// over an index that walks them the other way, keeps its sorter: C walks such
// a loop in two passes (WHERE_BIGNULL_SORT).
func TestOrderSatisfiedBigNull(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE f(a INTEGER PRIMARY KEY, o TEXT NOT NULL, c INT)`,
		`INSERT INTO f VALUES(10,'r0',2),(20,'r1',NULL),(30,'r2',2),(40,'r3',3),(50,'r4',1),(60,'r5',2)`,
		`CREATE INDEX fc ON f(c, a DESC)`)
	for _, c := range []struct{ q, want string }{
		{`SELECT o FROM f ORDER BY c ASC NULLS LAST`, "r4|r5|r2|r0|r3|r1"},
		{`SELECT o FROM f ORDER BY c DESC NULLS FIRST`, "r1|r3|r0|r2|r5|r4"},
		{`SELECT o FROM f ORDER BY c`, "r1|r4|r5|r2|r0|r3"},
	} {
		if got := renderPlain(p.mustFast(c.q)); got != c.want {
			t.Errorf("%s: %s, want %s", c.q, got, c.want)
		}
	}
}

// TestOrderSatisfiedCollate: an ORDER BY term with its own COLLATE, naming a
// result column by name or ordinal, sorts by that collation; an equality on
// the column under its declared one, or an index in it, does not order it.
func TestOrderSatisfiedCollate(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE t4(b COLLATE nocase)`,
		`INSERT INTO t4 VALUES('abc'), ('ABC'), ('aBC')`,
		`CREATE TABLE t5(a INTEGER PRIMARY KEY, b COLLATE nocase)`,
		`INSERT INTO t5 VALUES(1, 'abc'), (2, 'ABC'), (3, 'aBC'), (4, 'b'), (5, 'A')`,
		`CREATE INDEX t5b ON t5(b)`)
	for _, c := range []struct{ q, want string }{
		{`SELECT * FROM t4 WHERE b='abc' ORDER BY b COLLATE binary`, "ABC|aBC|abc"},
		{`SELECT b FROM t4 WHERE b='abc' ORDER BY 1 COLLATE binary DESC`, "abc|aBC|ABC"},
		{`SELECT * FROM t5 WHERE b='abc' ORDER BY b COLLATE binary`, "2 ABC|3 aBC|1 abc"},
		{`SELECT b FROM t5 ORDER BY b COLLATE binary`, "A|ABC|aBC|abc|b"},
		{`SELECT b FROM t5 ORDER BY b`, "A|abc|ABC|aBC|b"},
	} {
		if got := renderPlain(p.mustFast(c.q)); got != c.want {
			t.Errorf("%s: %s, want %s", c.q, got, c.want)
		}
	}
}
