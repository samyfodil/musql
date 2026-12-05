package engine

import (
	"errors"
	"path/filepath"
	"testing"
)

var wrWindowSetup = append(append([]string(nil), wrIndexWalkSetup...),
	`CREATE VIEW wzv AS SELECT a, c, d FROM wz WHERE d > 5`)

// TestWithoutRowidWindow: #542. A window over a WITHOUT ROWID table takes its
// rows in the order of the loop C plans under the window's keys, so the rows
// those keys leave tied are numbered, lagged and framed as C's are: read from
// the table, from a subquery, view or CTE C flattens into it, and in a join.
func TestWithoutRowidWindow(t *testing.T) {
	wrCheckShapes(t, wrWindowSetup, wrIndexWalkWrites, wrWindowShapes, func(*testing.T, bool) {})
}

// TestWithoutRowidWindowDeclines: where the loop C plans is not followed, a
// window whose rows tie is declined, never answered in another order.
func TestWithoutRowidWindowDeclines(t *testing.T) {
	for _, written := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "w.musq")
		buildDB(t, path, wrWindowSetup...)
		if written {
			execDB(t, path, wrIndexWalkWrites...)
		}
		p, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, sh := range wrWindowDeclines {
			want := sh.clean
			if written {
				want = sh.written
			}
			_, rows, err := p.Query(sh.q)
			if errors.Is(err, errVDBEUnsupported) {
				continue
			}
			if err != nil {
				t.Errorf("%s: %v", sh.q, err)
			} else if got := wrRender(rows); got != want {
				t.Errorf("%s\n got: %q\nwant: %q", sh.q, got, want)
			}
		}
		p.Close()
	}
}

// TestWithoutRowidWindowIntReal: a body handing out an expression over a
// generated column is not taken into the window query, where the copy would
// read a MEM_IntReal as a REAL: such a window answers as C SQLite does or
// declines.
func TestWithoutRowidWindowIntReal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.musq")
	buildDB(t, path,
		`CREATE TABLE g(k INT, n TEXT, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, PRIMARY KEY(n DESC, k)) WITHOUT ROWID`,
		`INSERT INTO g(k,n,a) VALUES (1,'x',1),(2,'x',2),(3,'y',3),(4,'y',NULL),(5,'y',2.5),(6,'z',4)`,
		`CREATE TABLE o(k INTEGER PRIMARY KEY, a INT)`,
		`INSERT INTO o VALUES (1,7),(2,NULL),(3,8),(4,1),(5,2),(6,3)`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, sh := range []struct{ q, want string }{
		{`SELECT quote(x), quote(lag(x) OVER (PARTITION BY n)), k FROM (SELECT k, n, coalesce(b,0) x FROM g)`,
			"2|NULL|2\n1|2|1\n2.5|NULL|5\n0|2.5|4\n3|0|3\n4|NULL|6"},
		{`SELECT quote(x), quote(lag(x) OVER (PARTITION BY n)), quote(max(x) OVER ()), k FROM (SELECT k, n, coalesce(b,0) x FROM g)`,
			"1|NULL|4|1\n2|1|4|2\n3|NULL|4|3\n0|3|4|4\n2.5|0|4|5\n4|NULL|4|6"},
		{`SELECT quote(x), quote(lag(x) OVER (PARTITION BY n)), s.k, o.a FROM (SELECT k, n, coalesce(b,0) x FROM g) s, o WHERE o.k=s.k`,
			"2|NULL|2|NULL\n1|2|1|7\n2.5|NULL|5|2\n0|2.5|4|1\n3|0|3|8\n4|NULL|6|3"},
		{`SELECT quote(x), quote(lag(x) OVER (PARTITION BY n)), quote(max(x) OVER ()), s.k, o.a FROM (SELECT k, n, coalesce(b,0) x FROM g) s JOIN o ON o.k=s.k`,
			"1|NULL|4|1|7\n2|1|4|2|NULL\n3|NULL|4|3|8\n0|3|4|4|1\n2.5|0|4|5|2\n4|NULL|4|6|3"},
		{`SELECT quote(x), quote(lag(x) OVER (PARTITION BY s.n)), quote(max(y) OVER ()), s.k FROM (SELECT k, n, coalesce(b,0) x FROM g) s JOIN (SELECT k, a+1 y FROM o) q ON q.k=s.k`,
			"1|NULL|9|1\n2|1|9|2\n3|NULL|9|3\n0|3|9|4\n2.5|0|9|5\n4|NULL|9|6"},
	} {
		_, rows, err := p.Query(sh.q)
		if errors.Is(err, errVDBEUnsupported) {
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", sh.q, err)
		} else if got := wrRender(rows); got != sh.want {
			t.Errorf("%s\n got: %q\nwant: %q", sh.q, got, sh.want)
		}
	}
}
