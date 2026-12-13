package engine

import (
	"cmp"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type coverRow struct{ rowid, a, b int64 }

func coverRows(n int) (asc, desc []coverRow) {
	asc = make([]coverRow, n)
	for i := range asc {
		v := int64(i + 1)
		asc[i] = coverRow{v, v * 7919 % 1009, v * 31 % 7}
	}
	slices.SortFunc(asc, func(x, y coverRow) int { return cmp.Or(cmp.Compare(x.a, y.a), cmp.Compare(x.rowid, y.rowid)) })
	desc = slices.Clone(asc)
	slices.Reverse(desc)
	return asc, desc
}

func coverRender(rs []coverRow, f func(coverRow) string) string {
	var sb strings.Builder
	for i, r := range rs {
		if i > 0 {
			sb.WriteByte('|')
		}
		sb.WriteString(f(r))
	}
	return sb.String()
}

func coverSession(t *testing.T, path string) (*Session, func(q string) string) {
	t.Helper()
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Discard() })
	return n, func(q string) string {
		t.Helper()
		_, rows, err := n.Query(q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return renderPlain(rows)
	}
}

// TestKeyCoverWalk: a walk in an index's order that reads the index's columns
// alone scans the rows the file holds in that order, from the first walk on,
// with no merge and no list, descending from the last row back. A
// walk that reads another column merges the table's segments.
func TestKeyCoverWalk(t *testing.T) {
	const n = 150000
	asc, desc := coverRows(n)
	ra := func(r coverRow) string { return fmt.Sprintf("%d %d", r.rowid, r.a) }
	a := func(r coverRow) string { return fmt.Sprint(r.a) }
	b := func(r coverRow) string { return fmt.Sprint(r.b) }
	var sum int64
	for _, r := range asc {
		sum += r.a
	}
	for _, mem := range []int64{segWriterMemBytes, 1 << 16} {
		old := segWriterMemBytes
		segWriterMemBytes = mem
		p := newSegPair(t,
			`CREATE TABLE u(a, b)`,
			fmt.Sprintf(`INSERT INTO u SELECT (value * 7919) %% 1009, (value * 31) %% 7 FROM generate_series(1, %d)`, n),
			`CREATE INDEX ua ON u(a)`)
		segWriterMemBytes = old
		for _, jitOn := range []bool{true, false} {
			old := vmJITEnabled
			vmJITEnabled = jitOn
			_, ask := coverSession(t, p.path)
			for round := range 2 {
				for _, q := range []struct {
					q, want       string
					cover, listed bool
				}{
					{`SELECT a FROM u ORDER BY a LIMIT -1 OFFSET 149000`, coverRender(asc[149000:], a), true, false},
					{`SELECT a FROM u ORDER BY a DESC LIMIT -1 OFFSET 149990`, coverRender(desc[149990:], a), true, false},
					{`SELECT rowid, a FROM u ORDER BY a DESC`, coverRender(desc, ra), true, false},
					{`SELECT rowid, a FROM u ORDER BY a`, coverRender(asc, ra), true, false},
					{`SELECT a FROM u ORDER BY a`, coverRender(asc, a), true, false},
					{`SELECT rowid, a FROM u ORDER BY a LIMIT 3 OFFSET 70000`, coverRender(asc[70000:70003], ra), true, false},
					{`SELECT rowid, a FROM u ORDER BY a DESC LIMIT 3 OFFSET 70000`, coverRender(desc[70000:70003], ra), true, false},
					{`SELECT count(*), min(a), max(a), sum(a) FROM (SELECT a FROM u ORDER BY a)`, fmt.Sprintf("%d %d %d %d", n, asc[0].a, desc[0].a, sum), true, false},
					{`SELECT count(*) FROM (SELECT a FROM u ORDER BY a DESC)`, fmt.Sprint(n), true, false},
					{`SELECT b FROM u ORDER BY a`, coverRender(asc, b), false, true},
					{`SELECT b FROM u ORDER BY a DESC LIMIT 40`, coverRender(desc[:40], b), false, true},
				} {
					covers, listed := segKeyCovers.Load(), segKeyRowsListed.Load()
					var before, after runtime.MemStats
					runtime.ReadMemStats(&before)
					got := ask(q.q)
					runtime.ReadMemStats(&after)
					if got != q.want {
						t.Errorf("mem=%d jit=%v round %d %s:\n%.300s\nwant %.300s", mem, jitOn, round, q.q, got, q.want)
					}
					if got := segKeyCovers.Load() != covers; got != q.cover {
						t.Errorf("mem=%d jit=%v round %d %s: read the file's order: %v, want %v", mem, jitOn, round, q.q, got, q.cover)
					}
					if got := segKeyRowsListed.Load() != listed; got != q.listed {
						t.Errorf("mem=%d jit=%v round %d %s: listed rows: %v, want %v", mem, jitOn, round, q.q, got, q.listed)
					}
					// Scanned where the file holds them, not built.
					if got := after.TotalAlloc - before.TotalAlloc; strings.HasPrefix(q.q, `SELECT count(*), min(a)`) && got > 8*n {
						t.Errorf("mem=%d jit=%v round %d %s: allocated %d bytes", mem, jitOn, round, q.q, got)
					}
				}
			}
			vmJITEnabled = old
		}
	}
}

// TestKeyCoverRange: a range on the index's column, walked in the index's
// order, scans only the rows the file holds between the bounds, ascending or
// from the last back, over one segment or many.
func TestKeyCoverRange(t *testing.T) {
	const n = 150000
	asc, desc := coverRows(n)
	ra := func(r coverRow) string { return fmt.Sprintf("%d %d", r.rowid, r.a) }
	a := func(r coverRow) string { return fmt.Sprint(r.a) }
	in := func(rs []coverRow, ok func(int64) bool) []coverRow {
		var out []coverRow
		for _, r := range rs {
			if ok(r.a) {
				out = append(out, r)
			}
		}
		return out
	}
	var distinct []coverRow
	for i, r := range asc {
		if r.a > 1000 && (i == 0 || asc[i-1].a != r.a) {
			distinct = append(distinct, r)
		}
	}
	queries := []struct{ q, want string }{
		{`SELECT rowid, a FROM u WHERE a > 500 ORDER BY a`, coverRender(in(asc, func(v int64) bool { return v > 500 }), ra)},
		{`SELECT rowid, a FROM u WHERE a >= 500 AND a < 700 ORDER BY a DESC`, coverRender(in(desc, func(v int64) bool { return v >= 500 && v < 700 }), ra)},
		{`SELECT rowid, a FROM u WHERE a BETWEEN 3.5 AND 9 ORDER BY a`, coverRender(in(asc, func(v int64) bool { return v >= 4 && v <= 9 }), ra)},
		{`SELECT a FROM u WHERE a <= 2 ORDER BY a DESC LIMIT 5 OFFSET 100`, coverRender(in(desc, func(v int64) bool { return v <= 2 })[100:105], a)},
		{`SELECT a FROM u WHERE a < 0 ORDER BY a`, ``},
		{`SELECT a FROM u WHERE a > 5000 ORDER BY a DESC`, ``},
		{`SELECT DISTINCT a FROM u WHERE a > 1000 ORDER BY a`, coverRender(distinct, a)},
	}
	for _, mem := range []int64{segWriterMemBytes, 1 << 16} {
		old := segWriterMemBytes
		segWriterMemBytes = mem
		p := newSegPair(t,
			`CREATE TABLE u(a, b)`,
			fmt.Sprintf(`INSERT INTO u SELECT (value * 7919) %% 1009, (value * 31) %% 7 FROM generate_series(1, %d)`, n),
			`CREATE INDEX ua ON u(a)`)
		segWriterMemBytes = old
		for _, jitOn := range []bool{true, false} {
			old := vmJITEnabled
			vmJITEnabled = jitOn
			_, ask := coverSession(t, p.path)
			for round := range 2 {
				for _, q := range queries {
					covers := segKeyCovers.Load()
					if got := ask(q.q); got != q.want {
						t.Errorf("mem=%d jit=%v round %d %s:\n%.300s\nwant %.300s", mem, jitOn, round, q.q, got, q.want)
					}
					if segKeyCovers.Load() == covers {
						t.Errorf("mem=%d jit=%v round %d %s: did not read the file's order", mem, jitOn, round, q.q)
					}
				}
			}
			vmJITEnabled = old
		}
	}
}

// TestKeyCoverTwoColumns: the rows the file holds in a two-column index's
// order hold both columns and the rowid, an INTEGER PRIMARY KEY's too.
func TestKeyCoverTwoColumns(t *testing.T) {
	const n = 150000
	p := newSegPair(t,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, b, a)`,
		fmt.Sprintf(`INSERT INTO u SELECT value * 2, (value * 7919) %% 211, value %% 3 FROM generate_series(1, %d)`, n),
		`CREATE INDEX uab ON u(a, b)`)
	type row struct{ id, a, b int64 }
	asc := make([]row, n)
	for i := range asc {
		v := int64(i + 1)
		asc[i] = row{2 * v, v % 3, v * 7919 % 211}
	}
	slices.SortFunc(asc, func(x, y row) int {
		return cmp.Or(cmp.Compare(x.a, y.a), cmp.Compare(x.b, y.b), cmp.Compare(x.id, y.id))
	})
	desc := slices.Clone(asc)
	slices.Reverse(desc)
	render := func(rs []row) string {
		var sb strings.Builder
		for i, r := range rs {
			if i > 0 {
				sb.WriteByte('|')
			}
			fmt.Fprintf(&sb, "%d %d %d %d", r.id, r.id, r.a, r.b)
		}
		return sb.String()
	}
	for _, jitOn := range []bool{true, false} {
		old := vmJITEnabled
		vmJITEnabled = jitOn
		_, ask := coverSession(t, p.path)
		for round := range 2 {
			served := segKeyCovers.Load()
			for _, q := range []struct{ q, want string }{
				{`SELECT rowid, id, a, b FROM u ORDER BY a, b`, render(asc)},
				{`SELECT rowid, id, a, b FROM u ORDER BY a DESC, b DESC`, render(desc)},
				{`SELECT rowid, id, a, b FROM u ORDER BY a, b LIMIT 3 OFFSET 70000`, render(asc[70000:70003])},
			} {
				if got := ask(q.q); got != q.want {
					t.Errorf("jit=%v round %d %s:\n%.300s\nwant %.300s", jitOn, round, q.q, got, q.want)
				}
			}
			if got := segKeyCovers.Load() - served; got != 3 {
				t.Errorf("jit=%v round %d: %d walks read the file's order", jitOn, round, got)
			}
		}
		vmJITEnabled = old
	}
}

// TestKeyCoverRows: a row written after the file is in the next walk's
// answer, whether it is the session's own, in the log, or in a segment of
// the next file, whose order holds it. A key that is no INTEGER in some row
// is in no order, nor is a table past the most rows one is kept for, and
// the walk merges.
func TestKeyCoverRows(t *testing.T) {
	const n = 70000
	for _, c := range []struct {
		name, first string
		held, cover bool
		maxRows     int
		stmts       []string
	}{
		{"the session's", "-5", true, false, 0, []string{`INSERT INTO u VALUES (-5, 0)`}},
		{"in the log", "-5", false, false, 0, []string{`INSERT INTO u VALUES (-5, 0)`}},
		{"in a segment", "-5", false, true, 0, []string{`INSERT INTO u VALUES (-5, 0)`, `VACUUM`}},
		{"a long table", "-5", false, false, n, []string{`INSERT INTO u VALUES (-5, 0)`, `VACUUM`}},
		{"a NULL", "NULL", false, true, 0, []string{`INSERT INTO u VALUES (NULL, 0)`, `VACUUM`}},
		{"a REAL", "-0.5", false, true, 0, []string{`INSERT INTO u VALUES (-0.5, 0)`, `VACUUM`}},
		{"a TEXT", "-5", false, true, 0, []string{`INSERT INTO u VALUES (-5, 0)`, `UPDATE u SET a = 'x' WHERE rowid = 7`, `VACUUM`}},
		{"a TEXT in the log", "-5", false, false, 0, []string{`INSERT INTO u VALUES (-5, 0)`, `UPDATE u SET a = 'x' WHERE rowid = 7`, `UPDATE u SET a = 'w' WHERE rowid = 9`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newSegPair(t,
				`CREATE TABLE u(a, b)`,
				fmt.Sprintf(`INSERT INTO u SELECT (value * 7919) %% 1009, value FROM generate_series(1, %d)`, n),
				`CREATE INDEX ua ON u(a)`)
			s, ask := coverSession(t, p.path)
			const q = `SELECT count(*), max(a) FROM (SELECT a FROM u ORDER BY a)`
			served := segKeyCovers.Load()
			if got, want := ask(q), fmt.Sprintf("%d 1008", n); got != want {
				t.Fatalf("%s: %s, want %s", q, got, want)
			}
			if segKeyCovers.Load() == served {
				t.Fatal("the walk did not read the file's order")
			}
			max := "1008"
			if strings.HasPrefix(c.name, "a TEXT") {
				max = "x"
			}
			if c.maxRows > 0 {
				old := segOrderMaxRows
				segOrderMaxRows = c.maxRows
				defer func() { segOrderMaxRows = old }()
			}
			if c.held {
				for _, st := range c.stmts {
					if err := s.Exec(st); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				p.delta(c.stmts...)
				_, ask = coverSession(t, p.path)
			}
			served = segKeyCovers.Load()
			for range 2 {
				if got, want := ask(q), fmt.Sprintf("%d %s", n+1, max); got != want {
					t.Errorf("%s: %s, want %s", q, got, want)
				}
				if got := ask(`SELECT a FROM u ORDER BY a LIMIT 1`); got != c.first {
					t.Errorf("first a: %s, want %s", got, c.first)
				}
			}
			if got := segKeyCovers.Load() != served; got != c.cover {
				t.Errorf("read the file's order: %v, want %v", got, c.cover)
			}
		})
	}
}

// TestKeyCoverSegments: an order's segments hold the table's rows in the
// index's order, answer a column they do not hold from the table's own, give
// native code no such column to read, and are the order of one list of
// segments only. A file with none of them is larger by nothing, and one
// whose order does not open or is short of rows walks by the merge.
func TestKeyCoverSegments(t *testing.T) {
	const n = 150000
	p := newSegPair(t,
		`CREATE TABLE u(a, b)`,
		fmt.Sprintf(`INSERT INTO u SELECT (value * 7919) %% 1009, value * 3 FROM generate_series(1, %d)`, n),
		`CREATE INDEX ua ON u(a)`)
	s, _ := coverSession(t, p.path)
	tbl := s.findTableMetaIn(scopeMain, "u")
	src := s.segments.segs.byRoot[tbl.rootPage]
	cover := src[0].keyCover([]int{0}, src)
	if cover == nil {
		t.Fatal("the file holds no order")
	}
	if src[0].keyCover([]int{0}, src[:len(src)-1]) != nil || src[0].keyCover([]int{1}, src) != nil {
		t.Error("the order of one list of segments and one key serves another")
	}
	asc, _ := coverRows(n)
	k := 0
	for _, cs := range cover.segs {
		if v := cs.buildVMSeg(segColPlansFor(&resolvedTable{cols: make([]columnInfo, 2), ipkIndex: -1})); v.mask != 1 {
			t.Fatalf("native code reads columns %b", v.mask)
		}
		for i := range cs.nRows {
			r := asc[k]
			k++
			if a, b := cs.Value(0, i), cs.Value(1, i); int64(cs.Rowid(i)) != r.rowid || a.Typ != Int || a.I != r.a || b.Typ != Int || b.I != 3*r.rowid {
				t.Fatalf("row %d: rowid %d a %v b %v, want %d %d %d", k-1, cs.Rowid(i), a, b, r.rowid, r.a, 3*r.rowid)
			}
		}
	}
	if k != n {
		t.Errorf("%d rows in order, want %d", k, n)
	}

	f, err := OpenSegmentFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var ft *SegmentFileTable
	for i := range f.tables {
		if f.tables[i].Name == "u" {
			ft = &f.tables[i]
		}
	}
	if len(ft.orders) != 1 || !slices.Equal(ft.orders[0].cols, []int{0}) {
		t.Fatalf("orders %v", ft.orders)
	}
	whole := ft.orders[0].segs
	for name, segs := range map[string][][]byte{
		"short of rows":  whole[:len(whole)-1],
		"not a segment":  append(slices.Clone(whole[:len(whole)-1]), []byte("MQS1")),
		"another column": append(slices.Clone(whole[:len(whole)-1]), ft.segs[0]),
	} {
		ft.orders[0].segs = segs
		got, err := ft.openSegments()
		if err != nil {
			t.Fatal(err)
		}
		if got[0].keyCover([]int{0}, got) != nil {
			t.Errorf("an order %s is read", name)
		}
	}
	ft.orders[0].segs = whole
	ft.orders[0].cols = []int{1}
	if got, err := ft.openSegments(); err != nil || got[0].keyCover([]int{1}, got) != nil {
		t.Errorf("an order by a column its segments do not hold is read (%v)", err)
	}
	ft.orders[0].cols = []int{0}

	// With no index the file holds no order, and is smaller by the order's
	// rowids and keys.
	st, err := os.Stat(p.path)
	if err != nil {
		t.Fatal(err)
	}
	p.delta(`DROP INDEX ua`, `VACUUM`)
	bare, err := os.Stat(p.path)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Size() - bare.Size(); got < 16*n || got > 17*n {
		t.Errorf("the order takes %d bytes of the file, want about %d", got, 16*n)
	}
}
