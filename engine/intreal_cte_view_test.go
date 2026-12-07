package engine

import (
	"path/filepath"
	"testing"
)

// TestIntRealCTEViewCompound holds a CTE over a view of a REAL VIRTUAL
// generated column's integral value (MEM_IntReal), read in two compound
// arms, to C's answers (#601), measured against C SQLite 3.53.3:
//
//   - a subquery that only reads the CTE is flattened first, leaving the
//     reference in the arm, whose complex result list keeps the ordered body
//     out: named twice, the CTE fills one table both arms read the integer
//     from;
//   - a compound under "SELECT * FROM (...)" is flattened into it, each arm
//     under the parent's result list, which is not complex: the CTE is then
//     flattened into each arm, which keeps the REAL;
//   - each arm of a join over a materialized CTE is planned on its own, the
//     second reusing the table the first filled: the CTE outside, the table
//     sought by rowid.
//
// Each query runs on the file and in a session over it, with the JIT and
// without.
func TestIntRealCTEViewCompound(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.musq")
	buildDB(t, path,
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`)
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
	const c = `WITH c AS (SELECT * FROM v ORDER BY k DESC) `
	answers := []struct{ q, want string }{
		{c + `SELECT quote(y) FROM (SELECT * FROM c) UNION ALL SELECT quote(y) FROM c`, `4 2.5 0 3 2 1 4 2.5 0 3 2 1`},
		{`SELECT * FROM (` + c + `SELECT quote(y) FROM c UNION ALL SELECT quote(y) FROM c)`, `4.0 2.5 0 3.0 2.0 1.0 4.0 2.5 0 3.0 2.0 1.0`},
		{`WITH c AS MATERIALIZED (SELECT * FROM v ORDER BY k DESC) SELECT quote(c.y), g.k FROM c, g WHERE g.k=c.k UNION ALL SELECT quote(c.y), g.k FROM g, c WHERE g.k=c.k`,
			`4|6 2.5|5 0|4 3|3 2|2 1|1 4|6 2.5|5 0|4 3|3 2|2 1|1`},
		{c + `SELECT quote(y) FROM (SELECT * FROM c)`, `4.0 2.5 0 3.0 2.0 1.0`},
		{c + `SELECT * FROM (SELECT quote(y) FROM c UNION ALL SELECT quote(y) FROM c)`, `4.0 2.5 0 3.0 2.0 1.0 4.0 2.5 0 3.0 2.0 1.0`},
		{`WITH c AS MATERIALIZED (SELECT * FROM v ORDER BY k DESC) SELECT quote(c.y), g.k FROM g, c WHERE g.k=c.k`, `4|6 2.5|5 0|4 3|3 2|2 1|1`},
	}
	saved := vmJITEnabled
	defer func() { vmJITEnabled = saved }()
	for _, jit := range []bool{true, false} {
		vmJITEnabled = jit
		for how, run := range query {
			for _, tc := range answers {
				rows, err := run(tc.q)
				if err != nil {
					t.Errorf("jit=%v %s %s: %v", jit, how, tc.q, err)
					continue
				}
				if got := renderShell(rows); got != tc.want {
					t.Errorf("jit=%v %s %s:\n got  %s\n want %s", jit, how, tc.q, got, tc.want)
				}
			}
		}
	}
}
