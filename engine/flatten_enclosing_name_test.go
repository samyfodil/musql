package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestFlattenKeepsEnclosingNames: a view of a join read by a correlated
// subquery is flattened whatever the enclosing table is called. Under an alias
// of the view's own the view's table once took the reference to it, so the
// subquery compared a row with itself: it was planned as one that reads
// nothing outside itself, and answered 0.
func TestFlattenKeepsEnclosingNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.musq")
	buildDB(t, path,
		"CREATE TABLE doc(id INTEGER PRIMARY KEY, kind INT NOT NULL)",
		"CREATE INDEX doc_kind ON doc(kind)",
		"INSERT INTO doc VALUES(1, 7), (2, 7), (3, 8), (4, 9)",
		"CREATE TABLE kind(code INTEGER PRIMARY KEY, side TEXT NOT NULL)",
		"INSERT INTO kind VALUES(7, 'C'), (8, 'S')",
		"CREATE VIEW v AS SELECT d.id, d.kind, k.side FROM doc d JOIN kind k ON k.code = d.kind",
	)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	query := func(q string) [][]Value {
		_, rows, err := p.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return rows
	}
	plan := func(q string) string {
		var lines []string
		for _, r := range query("EXPLAIN QUERY PLAN " + q) {
			lines = append(lines, string(r[3].S))
		}
		return strings.Join(lines, "\n")
	}
	for _, c := range []struct{ q, want string }{
		{"SELECT count(*) FROM doc %[1]s WHERE EXISTS (SELECT 1 FROM v t WHERE t.id <> %[1]s.id AND t.kind = %[1]s.kind)", "2"},
		{"SELECT group_concat(%[1]s.id) FROM doc %[1]s WHERE %[1]s.kind IN (SELECT t.kind FROM v t WHERE t.id = %[1]s.id AND t.side = 'S')", "3"},
		{"SELECT group_concat((SELECT count(*) FROM v t WHERE t.id < %[1]s.id)) FROM doc %[1]s", "0,1,2,3"},
	} {
		// No table of the view is called o.
		apart := plan(fmt.Sprintf(c.q, "o"))
		if !strings.Contains(apart, "CORRELATED") || strings.Contains(apart, "MATERIALIZE") {
			t.Fatalf("%s: not flattened in a correlated subquery\n%s", c.q, apart)
		}
		for _, alias := range []string{"o", "d", "D", `"k"`} {
			q := fmt.Sprintf(c.q, alias)
			if got := renderShell(query(q)); got != c.want {
				t.Errorf("%s: got %s, want %s", q, got, c.want)
			}
			if got := plan(q); got != apart {
				t.Errorf("%s: planned\n%s\nwant\n%s", q, got, apart)
			}
		}
	}
	// The name the flattener gives a subquery that has none is not printed.
	if got, want := plan("SELECT i FROM (SELECT id AS i, kind FROM doc) WHERE kind = 7 ORDER BY i"), "SEARCH doc USING COVERING INDEX doc_kind (kind=?)"; got != want {
		t.Errorf("planned %q, want %q", got, want)
	}
}

// TestFlattenReadsPastInnerItemWithoutColumn: "t.n" in a subquery whose own t
// has no column n is the enclosing t's (lookupName, resolve.c). That t is a
// table once flattened, one with an n that is not the subquery's, so a name
// left alone for being the inner t's read the wrong column.
func TestFlattenReadsPastInnerItemWithoutColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.musq")
	buildDB(t, path,
		"CREATE TABLE doc(id INTEGER PRIMARY KEY, n INT)",
		"INSERT INTO doc VALUES(1, 2), (2, 2), (3, 1), (4, 9)",
		"CREATE TABLE line(id INTEGER PRIMARY KEY, qty INT)",
		"INSERT INTO line VALUES(1, 5), (2, 7), (4, 1)",
	)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	_, rows, err := p.Query("SELECT group_concat(t.id) FROM (SELECT d.id, d.id AS n FROM doc d) t WHERE EXISTS (SELECT 1 FROM line t WHERE t.id = t.n)")
	if err != nil {
		t.Fatal(err)
	}
	if got := renderShell(rows); got != "1,2,4" {
		t.Errorf("got %s, want 1,2,4", got)
	}
	_, _, err = p.Query("SELECT count(*) FROM (SELECT d.id FROM doc d) t WHERE EXISTS (SELECT 1 FROM line t WHERE t.id = t.n)")
	if err == nil || !strings.Contains(err.Error(), "no such column: t.n") {
		t.Errorf("t.n, which no t has: %v", err)
	}
}
