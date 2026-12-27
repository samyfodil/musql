package engine

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestJoinConstantReachesTheOuterTable: "a.x = b.y AND a.x = 5" with b read
// first takes the rows of b that y = 5 names, by the rowid or by an index, and
// not the whole table. Two columns compared as numbers, one of them a TEXT, or
// a constant compared under NOCASE, carry nothing.
func TestJoinConstantReachesTheOuterTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.musq")
	buildDB(t, path,
		`CREATE TABLE a(id INTEGER PRIMARY KEY, x INT, s TEXT, n TEXT COLLATE NOCASE)`, `CREATE INDEX ax ON a(x)`, `CREATE INDEX "as" ON a(s)`, `CREATE INDEX an ON a(n)`,
		`WITH RECURSIVE i(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM i WHERE i < 20000) INSERT INTO a SELECT i, i, i, i FROM i`,
		`CREATE TABLE b(id INTEGER PRIMARY KEY, x INT, s TEXT, n TEXT COLLATE NOCASE)`, `CREATE INDEX bx ON b(x)`, `CREATE INDEX bs ON b(s)`, `CREATE INDEX bn ON b(n)`,
		`INSERT INTO b SELECT * FROM a`)
	execDB(t, path, `VACUUM`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, tc := range []struct {
		on    string
		seeks bool
		args  []Value
	}{
		{`a.x = b.id WHERE a.x = 7`, true, nil},
		{`a.x = b.x WHERE a.x = 7`, true, nil},
		{`b.x = a.x WHERE '7' = a.x`, true, nil},
		{`b.x = a.x WHERE a.x = ?`, true, []Value{{Typ: Int, I: 7}}},
		{`b.x = a.x AND a.x = 7`, true, nil},
		{`a.s = b.s WHERE a.s = '7'`, true, nil},
		{`a.s = b.n WHERE a.s = '7'`, true, nil},
		{`b.n = a.s WHERE a.s = '7'`, true, nil}, // compared under NOCASE, as b's own index is
		{`a.x = b.s WHERE a.x = 7`, false, nil},
		{`a.s = b.x WHERE a.s = '7'`, false, nil},
		{`b.s = a.n WHERE a.n = '7'`, false, nil}, // under NOCASE a.n can be another text than '7'
		{`b.s = a.s COLLATE NOCASE WHERE a.s = '7'`, false, nil},
	} {
		for _, form := range []string{`SELECT b.id, a.id FROM b CROSS JOIN a ON %s`, `SELECT count(*), sum(b.id) FROM b CROSS JOIN a ON %s`, `SELECT b.id FROM b CROSS JOIN a ON %s ORDER BY a.x + b.x`} {
			q := fmt.Sprintf(form, tc.on)
			before := segRowsServed.Load()
			_, rows, err := p.QueryArgs(q, tc.args)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			if got := wrRender(rows); got != "7|7" && got != "1|7" && got != "7" {
				t.Errorf("%s: got %q", q, got)
			}
			if read := segRowsServed.Load() - before; (read < 100) != tc.seeks {
				t.Errorf("%s: read %d rows, want a seek: %v", q, read, tc.seeks)
			}
		}
	}
}
