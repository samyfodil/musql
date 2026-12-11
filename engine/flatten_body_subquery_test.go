package engine

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestFlattenBodyWhereSubquery: a FROM subquery whose WHERE holds a subquery
// flattens, as C's does, unless a name inside it reads past the body (#422).
func TestFlattenBodyWhereSubquery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.musq")
	buildDB(t, path, "CREATE TABLE t(a, b)", "CREATE TABLE u(x, a)", "CREATE TABLE o(k)")
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, c := range []struct {
		q    string
		flat bool
	}{
		{"SELECT sum(i) FROM (SELECT value i FROM generate_series(1, 9) a WHERE EXISTS (SELECT 1 FROM generate_series(1, 20, 2) b WHERE b.value = a.value))", true},
		{"SELECT * FROM (SELECT a FROM t AS q WHERE EXISTS (SELECT 1 FROM u WHERE u.x = q.a)) s", true},
		{"SELECT * FROM (SELECT a FROM t WHERE a IN (SELECT x FROM u WHERE x > b))", true},
		{"SELECT * FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE a = 3))", true},
		// rowid is not a column the flattened base is known to expose.
		{"SELECT * FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.rowid))", false},
		// o.k reads past the body: in the parent the parent's FROM comes first.
		{"SELECT (SELECT count(*) FROM (SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = o.k))) FROM o", false},
	} {
		_, rows, err := p.Query("EXPLAIN QUERY PLAN " + c.q)
		if err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		var plan []string
		for _, r := range rows {
			plan = append(plan, string(r[3].S))
		}
		got := !strings.Contains(strings.Join(plan, "\n"), "subquery-")
		if got != c.flat {
			t.Errorf("%s: flattened %v, want %v\n%s", c.q, got, c.flat, strings.Join(plan, "\n"))
		}
	}
}

// TestNaturalJoinOverShadowedCTE: naming a NATURAL join's columns walks the
// "SELECT *" bodies of CTEs, and an inner CTE that shadows the outer one's
// name found the outer one again without end (with1.test 21.2).
func TestNaturalJoinOverShadowedCTE(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.musq")
	buildDB(t, path, "CREATE TABLE t(a)")
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	q := `SELECT printf('', EXISTS (WITH RECURSIVE Table0 AS (WITH Table0 AS (SELECT DISTINCT 1) SELECT *, * FROM Table0 ORDER BY 1 DESC) SELECT * FROM Table0 NATURAL JOIN Table0))`
	_, rows, err := p.Query(q)
	if err != nil {
		t.Fatal(err)
	}
	if got := renderShell(rows); got != "" {
		t.Fatalf("got %q, want an empty string", got)
	}
}
