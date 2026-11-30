package engine

import (
	"fmt"
	"strings"
	"testing"
)

// TestBigNullOrderWalksTheIndex: an ORDER BY term placing its NULLs against
// its direction, on an index's first unconstrained column, is walked in the
// index's order as C's two passes walk it, the non-NULL keys and then the
// NULLs, with no sorter: over a column holding NULLs, and over one holding
// none, which a LIMIT then reads only the first rows of.
func TestBigNullOrderWalksTheIndex(t *testing.T) {
	// The same rows sorted, ties in the order the index walk meets them.
	plainOf := strings.NewReplacer(
		"ORDER BY a NULLS LAST)", "ORDER BY +a NULLS LAST)",
		"ORDER BY a NULLS LAST, b DESC", "ORDER BY +a NULLS LAST, b DESC",
		"ORDER BY a NULLS LAST", "ORDER BY +a NULLS LAST, rowid",
		"ORDER BY a DESC NULLS FIRST", "ORDER BY +a DESC NULLS FIRST, rowid DESC").Replace
	sorts := func(p *segPair, q string) bool {
		t.Helper()
		pg, err := Open(p.path)
		if err != nil {
			t.Fatal(err)
		}
		defer pg.Close()
		stmt, err := ParseSelect(q)
		if err != nil {
			t.Fatal(err)
		}
		prog, err := compileSelectScan(pg, stmt, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for _, in := range prog.Insns {
			if in.Op == OpSorterOpen {
				return true
			}
		}
		return false
	}

	t.Run("nulls", func(t *testing.T) {
		p := newSegPair(t,
			`CREATE TABLE v(e, a, b)`,
			`INSERT INTO v SELECT value % 3, CASE WHEN value % 4 = 0 THEN NULL ELSE (value * 7919) % 101 END, value FROM generate_series(1, 3000)`,
			`CREATE INDEX va ON v(a)`,
			`CREATE INDEX vea ON v(e, a)`)
		p.delta(`INSERT INTO v VALUES (1, NULL, -1), (1, 5, -2), (2, NULL, -3)`)
		for _, jitOn := range []bool{true, false} {
			old := vmJITEnabled
			vmJITEnabled = jitOn
			for _, c := range []struct {
				q       string
				indexed bool
			}{
				{`SELECT rowid, a FROM v ORDER BY a NULLS LAST`, true},
				{`SELECT rowid, a FROM v ORDER BY a DESC NULLS FIRST`, true},
				{`SELECT rowid, a FROM v ORDER BY a NULLS LAST LIMIT 5 OFFSET 2240`, true},
				{`SELECT rowid, a FROM v ORDER BY a DESC NULLS FIRST LIMIT 5 OFFSET 748`, true},
				{`SELECT rowid, a FROM v WHERE e = 1 ORDER BY a NULLS LAST`, true},
				{`SELECT rowid, a FROM v WHERE e = 2 ORDER BY a DESC NULLS FIRST LIMIT 4`, true},
				{`SELECT rowid, a, b FROM v ORDER BY a NULLS LAST, b DESC`, false},
			} {
				plain := plainOf(c.q)
				if got, want := renderPlain(p.mustFast(c.q)), renderPlain(p.mustFast(plain)); got != want {
					t.Errorf("jit=%v %s:\n%.300s\nwant %.300s", jitOn, c.q, got, want)
				}
				if s := sorts(p, c.q); s == c.indexed {
					t.Errorf("%s: sorter coded %v", c.q, s)
				}
			}
			for _, q := range []string{
				`SELECT min(a) FROM (SELECT a FROM v ORDER BY a NULLS LAST)`,
				`SELECT min(a), count(*) FROM (SELECT a FROM v WHERE e = 1 ORDER BY a NULLS LAST)`,
			} {
				plain := plainOf(q)
				if got, want := renderPlain(p.mustFast(q)), renderPlain(p.mustFast(plain)); got != want {
					t.Errorf("jit=%v %s: %s, want %s", jitOn, q, got, want)
				}
			}
			vmJITEnabled = old
		}
	})

	t.Run("no nulls", func(t *testing.T) {
		const n = 150000
		p := newSegPair(t,
			`CREATE TABLE u(a, b)`,
			fmt.Sprintf(`INSERT INTO u SELECT (value * 7919) %% 1009, value FROM generate_series(1, %d)`, n),
			`CREATE INDEX ua ON u(a)`)
		for _, jitOn := range []bool{true, false} {
			old := vmJITEnabled
			vmJITEnabled = jitOn
			for _, q := range []string{
				`SELECT rowid, a FROM u ORDER BY a NULLS LAST LIMIT 3`,
				`SELECT rowid, a FROM u ORDER BY a DESC NULLS FIRST LIMIT 3`,
				`SELECT min(a) FROM (SELECT a FROM u ORDER BY a NULLS LAST)`,
			} {
				plain := plainOf(q)
				before := segKeyRowsListed.Load()
				got := renderPlain(p.mustFast(q))
				listed := segKeyRowsListed.Load() - before
				if want := renderPlain(p.mustFast(plain)); got != want {
					t.Errorf("jit=%v %s: %s, want %s", jitOn, q, got, want)
				}
				if listed == 0 || listed > 1000 {
					t.Errorf("jit=%v %s: listed %d rows", jitOn, q, listed)
				}
			}
			vmJITEnabled = old
		}
	})
}
