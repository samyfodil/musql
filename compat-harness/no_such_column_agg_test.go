package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoSuchColumnInAggregateAndWindow: a name no scope holds, in an
// aggregate's or a window function's operand, in HAVING, GROUP BY or a window
// specification, is C's "no such column" (#443), not a decline. The names
// beside them that do bind somewhere, or fall back to a literal, still answer
// as C answers.
func TestNoSuchColumnInAggregateAndWindow(t *testing.T) {
	setup := []string{`CREATE TABLE t(i)`, `INSERT INTO t VALUES (1), (2), (3), (4), (5), (6), (7), (8), (9), (10)`}
	open := func(drv string) *sql.DB {
		db, err := sql.Open(drv, filepath.Join(t.TempDir(), "x.db"))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		for _, s := range setup {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s %s: %v", drv, s, err)
			}
		}
		return db
	}
	cdb, mdb := open("sqlite3"), open("sqlite")
	defer cdb.Close()
	defer mdb.Close()
	answer := func(db *sql.DB, q string) (string, error) {
		rows, err := db.Query(q)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		var sb strings.Builder
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return "", err
			}
			fmt.Fprint(&sb, vals, ";")
		}
		return sb.String(), rows.Err()
	}
	for _, c := range []struct {
		q      string
		errors bool
	}{
		{`SELECT sum(a.b) FROM t a`, true},
		{`SELECT sum(b) FROM t`, true},
		{`SELECT sum(b)`, true},
		{`SELECT sum(b) FROM t GROUP BY i`, true},
		{`SELECT count(*) FROM t GROUP BY i HAVING sum(b)`, true},
		{`SELECT sum(i) FROM t HAVING b`, true},
		{`SELECT sum(a.b) OVER () i FROM t a`, true},
		{`SELECT sum(b) OVER () FROM t`, true},
		{`SELECT max(b) OVER () FROM t a`, true},
		{`SELECT sum(i) OVER (PARTITION BY b) FROM t`, true},
		{`SELECT sum(i) OVER (ORDER BY b) FROM t`, true},
		{`SELECT sum(i) FILTER (WHERE b) OVER () FROM t`, true},
		{`SELECT (SELECT sum(z.q) OVER ()) FROM t`, true},
		{`SELECT (SELECT sum(b) FROM t)`, true},
		{`SELECT (SELECT sum(t.b)) FROM t`, true},
		{`SELECT sum(true) FROM t`, false},
		{`SELECT sum("i") FROM t`, false},
		{`SELECT sum("zz") FROM t`, false},
		{`SELECT (SELECT sum(y.i)) FROM t y`, false},
		{`SELECT (SELECT sum(x.i) FROM t x WHERE x.i = y.i) FROM t y ORDER BY 1`, false},
		{`SELECT sum(i) OVER (ORDER BY i) FROM t`, false},
	} {
		want, werr := answer(cdb, c.q)
		got, gerr := answer(mdb, c.q)
		if (werr != nil) != c.errors {
			t.Fatalf("%s: the oracle answered %q, %v -- the case no longer tests what it says", c.q, want, werr)
		}
		switch {
		case werr != nil && (gerr == nil || gerr.Error() != werr.Error()):
			t.Errorf("%s:\n  cgo: %v\n  mus: %v", c.q, werr, gerr)
		case werr == nil && (gerr != nil || got != want):
			t.Errorf("%s:\n  cgo: %s\n  mus: %s %v", c.q, want, got, gerr)
		}
	}
}
