package engine

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestSortedIntRealRecord holds a sorted query's reads of a REAL VIRTUAL
// generated column's integral values (MEM_IntReal) to C's answers, measured
// against C SQLite 3.53.2. A sorter stores such a value as an integer, so it
// reads back as one; a rowid walked backward delivers ORDER BY k DESC with no
// sorter, and the value stays REAL. A subquery's LIMIT moves onto its parent
// where flattenSubquery allows it, but never onto a scalar subquery's body,
// which C gives a LIMIT of its own. Each query runs on the file and in a
// session over it.
func TestSortedIntRealRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.musq")
	buildDB(t, path,
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL)`,
		`INSERT INTO g(k,a) VALUES (1,1),(2,3),(3,NULL),(4,2.5)`,
		`CREATE TABLE s(k INTEGER PRIMARY KEY, r REAL)`,
		`INSERT INTO s VALUES (1,1),(2,3),(3,NULL),(4,2.5),(5,-7)`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	query := map[string]func(string) ([][]Value, error){
		"file": func(q string) ([][]Value, error) {
			_, rows, err := p.Query(q)
			return rows, err
		},
		"session": func(q string) ([][]Value, error) {
			_, rows, err := n.Query(q, nil)
			return rows, err
		},
	}
	for _, tc := range []struct{ q, want string }{
		{`SELECT coalesce(b, 0) FROM g ORDER BY k DESC`, `2.5 0 3.0 1.0`},
		{`SELECT coalesce(b, 0) FROM g ORDER BY k DESC LIMIT 2`, `2.5 0`},
		{`SELECT coalesce(b, 0) FROM g ORDER BY 1`, `0 1 2.5 3`},
		{`SELECT coalesce(b, 0), a FROM g ORDER BY a DESC LIMIT 3`, `3|3 2.5|2.5 1|1`},
		{`SELECT y FROM (SELECT coalesce(b, 0) y FROM g ORDER BY k DESC)`, `2.5 0 3.0 1.0`},
		{`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY k DESC)`, `1.25 0 1.5 0.5`},
		{`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY k DESC LIMIT 9)`, `1.25 0 1.5 0.5`},
		{`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1)`, `0 0.5 1.25 1.5`},
		{`SELECT b FROM g ORDER BY k DESC`, `2.5  3.0 1.0`},
		{`SELECT b, a FROM g ORDER BY k DESC LIMIT 3`, `2.5|2.5 | 3.0|3`},
		{`SELECT b FROM g ORDER BY a LIMIT 3`, ` 1 2.5`},
		{`SELECT b FROM g ORDER BY -k LIMIT 3`, `2.5  3`},
		{`SELECT b/2 FROM (SELECT b FROM g ORDER BY k DESC LIMIT 3)`, `1.25  1.5`},
		{`SELECT r FROM s ORDER BY k DESC LIMIT 2`, `-7.0 2.5`},
		{`SELECT r FROM s ORDER BY -k`, `-7.0 2.5  3.0 1.0`},
		{`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9)`, `0 0.5 1.25 1.5`},
		{`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 2)`, `0 0.5`},
		{`SELECT y/2 FROM (SELECT coalesce(b, 0) y, k FROM g ORDER BY 1 LIMIT 9) ORDER BY k`, `0 1 0 1.25`},
		{`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g LIMIT 3) ORDER BY 1 DESC`, `1.5 1.25 0.5`},
		{`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9) UNION ALL SELECT 7`, `0 0 1.25 1 7`},
		{`SELECT 7 UNION ALL SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9)`, `7 0 0 1.25 1`},
		{`SELECT (SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 DESC LIMIT 1))`, `1`},
		{`SELECT (SELECT y FROM (SELECT a y FROM g LIMIT 1) ORDER BY 1 DESC)`, `1`},
		{`SELECT (SELECT * FROM (SELECT a FROM g LIMIT 1) ORDER BY 1 DESC)`, `1`},
		{`SELECT k FROM g WHERE a = (SELECT y FROM (SELECT a y FROM g LIMIT 1) ORDER BY 1 DESC)`, `1`},
		{`SELECT * FROM (SELECT a FROM g LIMIT 2) ORDER BY 1 DESC`, `3 2.5`},
		{`SELECT y FROM (SELECT 0 y FROM g WHERE a = 3 ORDER BY y DESC)`, `0`},
		{`SELECT 111 IN (SELECT 222 FROM (SELECT 333 ORDER BY 1) UNION ALL SELECT 444 FROM (SELECT 555 FROM g ORDER BY 1))`, `0`},
	} {
		for _, mode := range []string{"file", "session"} {
			rows, err := query[mode](tc.q)
			if err != nil {
				t.Errorf("%s: %s: %v", mode, tc.q, err)
				continue
			}
			if got := renderShell(rows); got != tc.want {
				t.Errorf("%s: %s:\n got %q\nwant %q", mode, tc.q, got, tc.want)
			}
		}
	}
}

// renderShell is rows as C's shell prints them with "|" between columns, a
// space between rows, and a REAL always showing its decimal point.
func renderShell(rows [][]Value) string {
	var b strings.Builder
	for i, r := range rows {
		if i > 0 {
			b.WriteByte(' ')
		}
		for j, v := range r {
			if j > 0 {
				b.WriteByte('|')
			}
			switch v.Typ {
			case Int:
				b.WriteString(strconv.FormatInt(v.I, 10))
			case Float:
				s := strconv.FormatFloat(v.F, 'g', -1, 64)
				if !strings.ContainsAny(s, ".eIN") {
					s += ".0"
				}
				b.WriteString(s)
			case Text, Blob:
				b.Write(v.S)
			}
		}
	}
	return b.String()
}
