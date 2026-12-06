package engine

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestDistinctFirstMatch pins a DISTINCT that reads no column of its innermost
// loops and leaves them at their first row (issue #562): the rows are C SQLite
// 3.53.3's, and the loops are left only where no unread row could change them.
func TestDistinctFirstMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path,
		`CREATE TABLE sm(k INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, g INT)`,
		`CREATE TABLE ti(id INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, v INT)`,
		`CREATE TABLE th(id INTEGER PRIMARY KEY, g INT, w)`,
		`INSERT INTO sm VALUES (1,'b',1),(2,'A',2),(3,'a',1),(4,'B',2),(5,'c',3),(6,'C',1),(7,'d',2)`,
		`INSERT INTO ti VALUES (1,'A',10),(2,'a',20),(3,'B',30),(4,'b',-9223372036854775808),(5,'c',5),(6,'e',6),(7,'a',7)`,
		`INSERT INTO th VALUES (1,1,'x'),(2,1,'y'),(3,2,'z'),(4,4,'q')`,
		`CREATE INDEX ti_n ON ti(n)`,
		`CREATE INDEX th_g ON th(g)`,
	)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, tc := range []struct {
		q, want string
		leaves  bool
	}{
		{`SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n ORDER BY sm.n DESC`, `c b A`, true},
		{`SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n`, `b A c`, true},
		{`SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n LIMIT 2 OFFSET 1`, `A c`, true},
		{`SELECT DISTINCT sm.n, sm.g FROM sm JOIN ti ON ti.n=sm.n ORDER BY sm.g, sm.n`, `a|1 b|1 C|1 A|2 B|2 c|3`, true},
		{`SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n JOIN th ON th.g=sm.g ORDER BY sm.n`, `A b C`, true},
		{`SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n WHERE ti.v>6`, `b A`, true},
		{`SELECT DISTINCT lower(sm.n) FROM sm JOIN ti ON ti.n=sm.n ORDER BY 1`, `a b c`, true},
		{`SELECT DISTINCT th.w FROM th LEFT JOIN sm ON sm.g=th.g JOIN ti ON ti.n=sm.n`, `x y z`, true},
		{`SELECT DISTINCT sm.k FROM sm JOIN ti ON ti.n=sm.n ORDER BY ti.v, sm.k`, `5 6 2 3 1 4`, false},
		{`SELECT DISTINCT sm.n FROM sm LEFT JOIN ti ON ti.n=sm.n`, `b A c d`, false},
		{`SELECT DISTINCT sm.n, random()*0 FROM sm JOIN ti ON ti.n=sm.n`, `b|0 A|0 c|0`, false},
	} {
		_, rows, err := p.Query(tc.q)
		if err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		if got := renderShell(rows); got != tc.want {
			t.Errorf("%s:\n got  %s\n want %s", tc.q, got, tc.want)
		}
		_, ops, err := p.Query("EXPLAIN " + tc.q)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(renderShell(ops), "|Goto|"); got != tc.leaves {
			t.Errorf("%s: leaves its inner loops: %v, want %v", tc.q, got, tc.leaves)
		}
	}
	// C reads the row whose abs() overflows, which the first match comes before.
	if _, rows, err := p.Query(`SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n AND abs(ti.v)>6`); err == nil {
		t.Errorf("got %v, want integer overflow", rows)
	}
}
