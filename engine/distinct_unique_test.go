package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestDistinctUniqueMatchesSet: a SELECT DISTINCT whose result set holds the
// rowid, or every column of a UNIQUE index that is NOT NULL or pinned by an
// equality, cannot repeat a row (isDistinctRedundant, where.c), so it runs with
// no DISTINCT test, as C SQLite runs it, and its LIMIT stops the walk. It
// answers as the DISTINCT set does, rows and order; one that can repeat (a
// nullable or differently collated UNIQUE column) keeps its set.
func TestDistinctUniqueMatchesSet(t *testing.T) {
	queries := []struct {
		q      string
		unique bool
	}{
		{`SELECT DISTINCT k, b FROM r ORDER BY k DESC LIMIT 2`, true},
		{`SELECT DISTINCT k, b FROM r ORDER BY k LIMIT 3 OFFSET 4`, true},
		{`SELECT DISTINCT k, b FROM r ORDER BY b, k`, true},
		{`SELECT DISTINCT b, k FROM r ORDER BY b DESC LIMIT 9`, true},
		{`SELECT DISTINCT k, a FROM r WHERE a > 90 ORDER BY a, k`, true},
		{`SELECT DISTINCT rowid, a FROM r WHERE a < 3 ORDER BY k DESC LIMIT 5 OFFSET 2`, true},
		{`SELECT DISTINCT k, b FROM r WHERE k BETWEEN 10 AND 20`, true},
		{`SELECT DISTINCT p, z FROM un ORDER BY z, p`, true},
		{`SELECT DISTINCT p, z FROM un ORDER BY p DESC LIMIT 4`, true},
		{`SELECT DISTINCT c, z FROM un WHERE p2 = 3 ORDER BY c`, true},
		{`SELECT DISTINCT q, z FROM un ORDER BY z`, false},
		{`SELECT DISTINCT q COLLATE NOCASE FROM un ORDER BY 1`, false},
		{`SELECT DISTINCT z FROM un ORDER BY z DESC LIMIT 3`, false},
		{`SELECT DISTINCT a, b FROM r ORDER BY a LIMIT 7`, false},
	}
	path := filepath.Join(t.TempDir(), "u.musq")
	db, err := Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Discard() })
	defer func() { db.Close() }()
	for _, q := range []string{
		`CREATE TABLE r (k INTEGER PRIMARY KEY, a INT, b REAL)`,
		`INSERT INTO r SELECT value, value % 101, (value % 50) * 0.5 FROM generate_series(1, 3000)`,
		`CREATE TABLE un (p INTEGER NOT NULL, q TEXT UNIQUE, z REAL, p2 INT, c INT NOT NULL)`,
		`CREATE UNIQUE INDEX un_p ON un(p)`,
		`CREATE UNIQUE INDEX un_pc ON un(p2, c)`,
		`INSERT INTO un SELECT value, CASE WHEN value % 7 = 0 THEN NULL WHEN value % 2 = 0 THEN 'a' || value ELSE 'A' || (value - 1) END,
			(value % 9) * 1.5, value % 5, value / 5 FROM generate_series(1, 500)`,
	} {
		if err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = OpenWrite(path); err != nil {
		t.Fatal(err)
	}
	run := func(off bool) []string {
		saved := distinctUniqueOffForTest
		distinctUniqueOffForTest = off
		defer func() { distinctUniqueOffForTest = saved }()
		var out []string
		for _, c := range queries {
			q := fmt.Sprintf("%s -- %v", c.q, off)
			_, rows, err := db.Query(q, nil)
			out = append(out, fmt.Sprint(rows, err))
			if off {
				continue
			}
			_, prog, err := db.Query("EXPLAIN "+q, nil)
			if err != nil {
				t.Fatal(c.q, err)
			}
			set := false
			for _, row := range prog {
				for _, v := range row {
					set = set || strings.Contains(valueText(v), "DistinctOpen")
				}
			}
			if set == c.unique {
				t.Errorf("%s: DISTINCT set coded %v, want %v", c.q, set, !c.unique)
			}
		}
		return out
	}
	want := run(true)
	got := run(false)
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s:\n without the set %.300s\n with it         %.300s", queries[i].q, got[i], want[i])
		}
	}
}
