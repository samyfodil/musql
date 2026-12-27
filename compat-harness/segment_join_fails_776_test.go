package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samyfodil/musql/engine"
)

// TestSegJoinFailingRowsMatchC holds the join kernel to C SQLite where an
// aggregate's argument or a GROUP BY key raises an error on some row of its
// table (#776): abs() of the smallest integer, json_extract() of malformed
// JSON. C computes it only on the joined rows, so a row no joined row reaches
// changes nothing, and one that is reached raises the error. Unary minus and
// arithmetic that overflow turn REAL and a zero divisor gives NULL, on any
// row. The kernel must serve the queries that raise nothing; the JIT is set
// for the process (jit_env_test.go), so MUSQL_JIT=0 runs these without it.
func TestSegJoinFailingRowsMatchC(t *testing.T) {
	setup := []string{
		`CREATE TABLE a(id INTEGER PRIMARY KEY, x, n TEXT COLLATE NOCASE, v INT)`,
		`CREATE TABLE b(k INTEGER PRIMARY KEY, aid INT, w INT)`,
		`INSERT INTO a(x, n, v) VALUES (1,'p',5),(1.0,'P',6),(2,'q',-9223372036854775808),(3,'r',7),(3,'R',8)`,
		`INSERT INTO b(aid, w) VALUES (1,10),(2,20),(4,40),(5,50)`,
		// c reaches a's smallest integer, twice, and a row a does not hold.
		`CREATE TABLE c(k INTEGER PRIMARY KEY, aid INT, w INT)`,
		`INSERT INTO c(aid, w) VALUES (1,10),(3,30),(9,90),(3,31)`,
		`CREATE TABLE d(id INTEGER PRIMARY KEY, j TEXT)`,
		`INSERT INTO d VALUES (1,'{"x":4}'),(2,'not json'),(3,'{"x":6}'),(5,'{"x":1}')`,
	}
	queries := []struct {
		q     string
		serve bool
	}{
		{`SELECT sum(abs(a.v)) FROM b JOIN a ON a.id = b.aid WHERE b.aid % 2 = 1`, true},
		{`SELECT b.aid, sum(abs(a.v)) FROM b JOIN a ON a.id = b.aid WHERE b.aid % 2 = 1 GROUP BY b.aid`, true},
		{`SELECT b.aid, total(abs(a.v)) FROM b JOIN a ON a.id = b.aid WHERE b.aid % 2 = 1 GROUP BY b.aid`, true},
		{`SELECT b.aid, max(abs(a.v)) FROM b JOIN a ON a.id = b.aid WHERE b.aid % 2 = 1 GROUP BY b.aid`, true},
		{`SELECT b.aid, sum(abs(a.v)) FROM b JOIN a ON a.id = b.aid WHERE b.aid <> 2 GROUP BY b.aid`, true},
		{`SELECT b.aid, sum(abs(a.v)) FROM b JOIN a ON a.id = b.aid GROUP BY b.aid HAVING b.aid % 2 = 1`, true},
		{`SELECT sum(abs(a.v)), count(abs(a.v)), min(abs(a.v)), avg(abs(a.v)) FROM b JOIN a ON a.id = b.aid`, true},
		{`SELECT abs(a.v), count(*), sum(b.w) FROM b JOIN a ON a.id = b.aid GROUP BY abs(a.v)`, true},
		{`SELECT b.aid, sum(abs(a.v)) FROM b LEFT JOIN a ON a.id = b.aid AND a.v > 5 GROUP BY b.aid`, true},
		{`SELECT sum(abs(a.v)), count(*) FROM c LEFT JOIN a ON a.id = c.aid AND a.v > 0`, true},
		{`SELECT sum(-a.v), sum(a.v * 2), sum(a.v + a.v), sum(a.v / 0), sum(a.v % 0) FROM b JOIN a ON a.id = b.aid`, true},
		{`SELECT sum(json_extract(d.j, '$.x')) FROM b JOIN d ON d.id = b.aid WHERE b.aid <> 2`, true},
		{`SELECT b.aid, sum(abs(a.v)), count(random()) FROM b JOIN a ON a.id = b.aid GROUP BY b.aid`, true},
		{`SELECT sum(abs(a.v + b.w - b.w)) FROM b JOIN a ON a.id = b.aid`, true},
		{`SELECT sum(-a.v), sum(a.v * 2), sum(a.v + a.v), sum(a.v / 0), sum(a.v % 0), total(a.v) FROM c JOIN a ON a.id = c.aid`, true},
		{`SELECT c.aid, sum(-a.v), sum(a.v - 1), max(a.v * 2) FROM c LEFT JOIN a ON a.id = c.aid GROUP BY c.aid`, true},
		// abs() not called on the joined row that holds the value.
		{`SELECT sum(abs(a.v)) FILTER (WHERE a.v > 0) FROM c JOIN a ON a.id = c.aid`, true},
		{`SELECT c.aid, sum(abs(a.v)) FILTER (WHERE a.v > 0) FROM c JOIN a ON a.id = c.aid GROUP BY c.aid`, true},
		{`SELECT sum(CASE WHEN a.v > 0 THEN abs(a.v) END) FROM c JOIN a ON a.id = c.aid`, true},
		{`SELECT sum(abs(-9223372036854775807 - 1)) FROM b JOIN a ON a.id = b.aid WHERE b.aid > 100`, true},
		// A joined row holds the value: both raise.
		{`SELECT sum(abs(a.v)) FROM c JOIN a ON a.id = c.aid`, false},
		{`SELECT c.aid, max(abs(a.v)) FROM c JOIN a ON a.id = c.aid GROUP BY c.aid`, false},
		{`SELECT abs(a.v), count(*) FROM c JOIN a ON a.id = c.aid GROUP BY abs(a.v)`, false},
		{`SELECT c.aid, total(abs(a.v)) FROM c LEFT JOIN a ON a.id = c.aid GROUP BY c.aid`, false},
		{`SELECT sum(abs(a.v)) FROM c LEFT JOIN a ON a.id = c.aid`, false},
		{`SELECT c.aid, sum(abs(a.v)), count(random()) FROM c JOIN a ON a.id = c.aid GROUP BY c.aid`, false},
		{`SELECT sum(abs(a.v + c.w - c.w)) FROM c JOIN a ON a.id = c.aid`, false},
		{`SELECT sum(a.v) FROM c JOIN a ON a.id = c.aid`, false},
		{`SELECT sum(json_extract(d.j, '$.x')) FROM b JOIN d ON d.id = b.aid`, false},
		{`SELECT sum(abs(-9223372036854775807 - 1)) FROM b JOIN a ON a.id = b.aid`, false},
	}

	dir := t.TempDir()
	open := func(driver, name string) *sql.DB {
		db, err := sql.Open(driver, filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		for _, s := range setup {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s %s: %v", driver, s, err)
			}
		}
		return db
	}
	c, m := open("sqlite3", "c.db"), open("sqlite", "m.musq")
	if _, err := m.Exec("VACUUM"); err != nil {
		t.Fatal(err)
	}
	read := func(db *sql.DB, q string) (string, error) {
		rows, err := db.Query(q)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		var out []any
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return "", err
			}
			out = append(out, vals)
		}
		return fmt.Sprint(out), rows.Err()
	}
	for _, tc := range queries {
		want, werr := read(c, tc.q)
		engine.SegJoinHitsForTest()
		got, gerr := read(m, tc.q)
		hits := engine.SegJoinHitsForTest()
		switch {
		case (werr == nil) != (gerr == nil), werr == nil && want != got:
			t.Errorf("%s:\n  C     %s %v\n  musql %s %v", tc.q, want, werr, got, gerr)
		case werr != nil && !strings.Contains(gerr.Error(), werr.Error()):
			t.Errorf("%s: error %q, C's %q", tc.q, gerr, werr)
		}
		if engine.JITEnabled() && tc.serve && hits == 0 {
			t.Errorf("%s: not served by the join kernel", tc.q)
		}
	}
}
