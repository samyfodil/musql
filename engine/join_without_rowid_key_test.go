package engine

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestJoinSeeksThePrimaryKeyOrder: a join that names the PRIMARY KEY of a
// WITHOUT ROWID table, or a prefix of it, reads the rows it names. The table
// is not read whole and sorted for it, as for a join on other columns.
func TestJoinSeeksThePrimaryKeyOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.musq")
	buildDB(t, path,
		`CREATE TABLE w(p INT, q TEXT, v INT, u INT, PRIMARY KEY(p, q)) WITHOUT ROWID`,
		`WITH RECURSIVE i(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM i WHERE i < 20000) INSERT INTO w SELECT i / 4, i, i, i FROM i`,
		`CREATE TABLE o(id INTEGER PRIMARY KEY, p INT, q TEXT)`, `INSERT INTO o VALUES(1, 5, '21'), (2, 9, '37'), (3, NULL, '1'), (4, 6000, '1')`)
	execDB(t, path, `VACUUM`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, tc := range []struct {
		q, want string
		seeks   bool
	}{
		{`SELECT o.id, sum(w.v) FROM o CROSS JOIN w ON w.p = o.p GROUP BY o.id`, "1|86;2|150", true},
		{`SELECT o.id, w.v FROM o CROSS JOIN w ON w.p = o.p AND w.q = o.q`, "1|21;2|37", true},
		{`SELECT o.id, w.v FROM o LEFT JOIN w ON o.q = w.q AND o.p = w.p`, "1|21;2|37;3|NULL;4|NULL", true},
		{`SELECT o.id, w.v FROM o LEFT JOIN w ON w.p = o.p AND w.q = o.q AND w.v = o.q`, "1|21;2|37;3|NULL;4|NULL", true},
		{`SELECT o.id, w.v FROM o CROSS JOIN w ON w.q = o.q`, "1|21;2|37;3|1;4|1", false},
		{`SELECT o.id, w.v FROM o CROSS JOIN w ON w.p = o.p AND w.v = o.q`, "1|21;2|37", false},
		{`SELECT o.id, w.v FROM o CROSS JOIN w ON w.u = o.q`, "1|21;2|37;3|1;4|1", false},
	} {
		sorts := segSortedBuilds.Load()
		_, rows, err := p.Query(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if got := strings.ReplaceAll(wrRender(rows), "\n", ";"); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.q, got, tc.want)
		}
		if got := segSortedBuilds.Load() == sorts; got != tc.seeks {
			t.Errorf("%s: sought %v, want %v", tc.q, got, tc.seeks)
		}
	}
}
