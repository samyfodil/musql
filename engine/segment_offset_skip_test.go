package engine

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestOffsetSkipsRows: an OFFSET over a walk nothing filters passes over the
// rows it steps past without listing them (OpSegSkip), in an index's order
// over interleaving segments, with keys tied across them, either direction,
// and in rowid order; the rows kept, and the rows counted as read, are the
// ones a walk onto each row would give.
func TestOffsetSkipsRows(t *testing.T) {
	const n = 150000
	for _, c := range []struct {
		name string
		key  func(v int64) int64
		expr string
	}{
		{"interleaved", func(v int64) int64 { return v * 7919 % 1009 }, `(value * 7919) % 1009`},
		{"few keys", func(v int64) int64 { return v % 3 }, `value % 3`},
		{"one after another", func(v int64) int64 { return (v-1)/segmentRows*1000000 + v*7919%segmentRows },
			fmt.Sprintf(`((value - 1) / %d) * 1000000 + (value * 7919) %% %d`, segmentRows, segmentRows)},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newSegPair(t,
				`CREATE TABLE u(a, b)`,
				fmt.Sprintf(`INSERT INTO u SELECT %s, value * 3 FROM generate_series(1, %d)`, c.expr, n),
				`CREATE INDEX ua ON u(a)`)
			type row struct{ rowid, a int64 }
			byRowid := make([]row, n)
			for i := range byRowid {
				v := int64(i + 1)
				byRowid[i] = row{v, c.key(v)}
			}
			asc := slices.Clone(byRowid)
			slices.SortFunc(asc, func(x, y row) int { return cmp.Or(cmp.Compare(x.a, y.a), cmp.Compare(x.rowid, y.rowid)) })
			desc := slices.Clone(asc)
			slices.Reverse(desc)
			render := func(rs []row, k int) string {
				var sb strings.Builder
				for i := k; i < min(k+3, len(rs)); i++ {
					if i > k {
						sb.WriteByte('|')
					}
					fmt.Fprintf(&sb, "%d %d", rs[i].rowid, rs[i].a)
				}
				return sb.String()
			}
			offsets := []int{1, 2, 3, segmentRows - 1, segmentRows, segmentRows + 1, n / 2, n - 4, n - 3, n - 1, n, n + 7}
			for _, jitOn := range []bool{true, false} {
				old := vmJITEnabled
				vmJITEnabled = jitOn
				for _, k := range offsets {
					for _, q := range []struct {
						order string
						rows  []row
						key   bool
					}{
						{"ORDER BY a", asc, true},
						{"ORDER BY a DESC", desc, true},
						{"NOT INDEXED", byRowid, false},
					} {
						sql := fmt.Sprintf(`SELECT rowid, a FROM u %s LIMIT 3 OFFSET %d`, q.order, k)
						before := segKeyRowsListed.Load()
						got, read := offsetSkipAsk(t, p.path, sql)
						if want := render(q.rows, k); got != want {
							t.Errorf("jit=%v %s:\n%s\nwant %s", jitOn, sql, got, want)
						}
						if want := int64(min(k+3, n)); read != want {
							t.Errorf("jit=%v %s: %d rows read, want %d", jitOn, sql, read, want)
						}
						if listed := segKeyRowsListed.Load() - before; q.key && listed > 1000 {
							t.Errorf("jit=%v %s: listed %d rows", jitOn, sql, listed)
						}
					}
				}
				vmJITEnabled = old
			}
		})
	}
}

func offsetSkipAsk(t *testing.T, path, sql string) (string, int64) {
	t.Helper()
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var rc RowCounter
	p.SetRowCounter(&rc)
	_, rows, err := p.Query(sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return renderPlain(rows), rc.Read
}
