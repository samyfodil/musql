package engine

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

// TestKeyOrderListLazy: an outermost scan walked in an index's order over
// several segments lists the rows as it reaches them, so a LIMIT merges only
// the first few; a walk to the end answers every row in the index's order
// either way, whether the segments' keys interleave or each follows the one
// before.
func TestKeyOrderListLazy(t *testing.T) {
	const n = 150000
	for _, c := range []struct {
		name string
		key  func(v int64) int64
		expr string
	}{
		{"interleaved", func(v int64) int64 { return v * 7919 % 1009 }, `(value * 7919) % 1009`},
		{"one after another", func(v int64) int64 { return (v-1)/segmentRows*1000000 + v*7919%segmentRows },
			fmt.Sprintf(`((value - 1) / %d) * 1000000 + (value * 7919) %% %d`, segmentRows, segmentRows)},
		{"int64's ends", func(v int64) int64 {
			switch v % 3 {
			case 0:
				return math.MaxInt64
			case 1:
				return math.MinInt64
			}
			return v*7919%1009 - 500
		}, `CASE value % 3 WHEN 0 THEN 9223372036854775807 WHEN 1 THEN -9223372036854775808 ELSE (value * 7919) % 1009 - 500 END`},
	} {
		t.Run(c.name, func(t *testing.T) {
			defer withoutKeyOrders()()
			p := newSegPair(t,
				`CREATE TABLE u(a, b)`,
				fmt.Sprintf(`INSERT INTO u SELECT %s, value * 3 FROM generate_series(1, %d)`, c.expr, n),
				`CREATE INDEX ua ON u(a)`)
			type row struct{ rowid, a int64 }
			asc := make([]row, n)
			for i := range asc {
				v := int64(i + 1)
				asc[i] = row{v, c.key(v)}
			}
			slices.SortFunc(asc, func(x, y row) int { return cmp.Or(cmp.Compare(x.a, y.a), cmp.Compare(x.rowid, y.rowid)) })
			desc := slices.Clone(asc)
			slices.Reverse(desc)
			render := func(rs []row) string {
				var sb strings.Builder
				for i, r := range rs {
					if i > 0 {
						sb.WriteByte('|')
					}
					fmt.Fprintf(&sb, "%d %d", r.rowid, r.a)
				}
				return sb.String()
			}
			for _, jitOn := range []bool{true, false} {
				old := vmJITEnabled
				vmJITEnabled = jitOn
				for _, q := range []struct {
					q, want string
					few     bool
				}{
					{`SELECT rowid, a FROM u ORDER BY a LIMIT 3`, render(asc[:3]), true},
					{`SELECT rowid, a FROM u ORDER BY a DESC LIMIT 3`, render(desc[:3]), true},
					{`SELECT rowid, a FROM u ORDER BY a LIMIT 2 OFFSET 100000`, render(asc[100000:100002]), false},
					{`SELECT rowid, a FROM u ORDER BY a DESC LIMIT 2 OFFSET 149990`, render(desc[149990:149992]), false},
					{`SELECT rowid, a FROM u ORDER BY a`, render(asc), false},
					{`SELECT rowid, a FROM u ORDER BY a DESC`, render(desc), false},
				} {
					before := segKeyRowsListed.Load()
					if got := renderPlain(p.mustFast(q.q)); got != q.want {
						t.Errorf("jit=%v %s:\n%.300s\nwant %.300s", jitOn, q.q, got, q.want)
					}
					listed := segKeyRowsListed.Load() - before
					if q.few && (listed == 0 || listed > 1000) {
						t.Errorf("jit=%v %s: listed %d rows", jitOn, q.q, listed)
					}
				}
				vmJITEnabled = old
			}
		})
	}
}

// TestKeyOrderListTwoColumns: runs whose first key column ties nearly
// everywhere merge on the second, then on rowid, ascending and descending.
func TestKeyOrderListTwoColumns(t *testing.T) {
	const n = 150000
	defer withoutKeyOrders()()
	p := newSegPair(t,
		`CREATE TABLE u(a, b)`,
		fmt.Sprintf(`INSERT INTO u SELECT value %% 3, (value * 7919) %% 211 FROM generate_series(1, %d)`, n),
		`CREATE INDEX uab ON u(a, b)`)
	type row struct{ rowid, a, b int64 }
	asc := make([]row, n)
	for i := range asc {
		v := int64(i + 1)
		asc[i] = row{v, v % 3, v * 7919 % 211}
	}
	slices.SortFunc(asc, func(x, y row) int {
		return cmp.Or(cmp.Compare(x.a, y.a), cmp.Compare(x.b, y.b), cmp.Compare(x.rowid, y.rowid))
	})
	desc := slices.Clone(asc)
	slices.Reverse(desc)
	render := func(rs []row) string {
		var sb strings.Builder
		for i, r := range rs {
			if i > 0 {
				sb.WriteByte('|')
			}
			fmt.Fprintf(&sb, "%d %d %d", r.rowid, r.a, r.b)
		}
		return sb.String()
	}
	for _, jitOn := range []bool{true, false} {
		old := vmJITEnabled
		vmJITEnabled = jitOn
		for _, q := range []struct{ q, want string }{
			{`SELECT rowid, a, b FROM u ORDER BY a, b LIMIT 4`, render(asc[:4])},
			{`SELECT rowid, a, b FROM u ORDER BY a DESC, b DESC LIMIT 4`, render(desc[:4])},
			{`SELECT rowid, a, b FROM u ORDER BY a, b LIMIT 3 OFFSET 70000`, render(asc[70000:70003])},
			{`SELECT rowid, a, b FROM u ORDER BY a, b`, render(asc)},
			{`SELECT rowid, a, b FROM u ORDER BY a DESC, b DESC`, render(desc)},
		} {
			before := segKeyRowsListed.Load()
			if got := renderPlain(p.mustFast(q.q)); got != q.want {
				t.Errorf("jit=%v %s:\n%.300s\nwant %.300s", jitOn, q.q, got, q.want)
			}
			if segKeyRowsListed.Load() == before {
				t.Errorf("jit=%v %s: not walked in the index's order", jitOn, q.q)
			}
		}
		vmJITEnabled = old
	}
}

// withoutKeyOrders has the files written until the returned func is called
// hold no order, so a walk in an index's order merges the segments' runs.
func withoutKeyOrders() func() {
	old := segOrderMaxRows
	segOrderMaxRows = 0
	return func() { segOrderMaxRows = old }
}
