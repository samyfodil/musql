package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestExplainExistsJoin: EXPLAIN QUERY PLAN prints an EXISTS that C's
// existsToJoin turns into a join as one more loop of the statement, "SEARCH b
// EXISTS ...", where it sits in the join (#435), and every EXISTS it leaves
// alone as the subquery it is.
func TestExplainExistsJoin(t *testing.T) {
	setup := []string{
		`CREATE TABLE b(id INTEGER PRIMARY KEY, label TEXT, w REAL, g INTEGER)`,
		`CREATE INDEX b_g ON b(g)`,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, k INTEGER)`,
	}
	plan := func(drv, q string) string {
		db, err := sql.Open(drv, filepath.Join(t.TempDir(), "x.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		for _, s := range setup {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s %s: %v", drv, s, err)
			}
		}
		rows, err := db.Query("EXPLAIN QUERY PLAN " + q)
		if err != nil {
			t.Fatalf("%s %s: %v", drv, q, err)
		}
		defer rows.Close()
		// ids differ (C's are addresses), so a line names its parent by position.
		pos := map[int]int{}
		var out []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			pos[id] = len(out) + 1
			out = append(out, fmt.Sprintf("%d:%s", pos[parent], detail))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(out, " | ")
	}
	for _, q := range []string{
		`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.g = t.k AND b.w > 3)`,
		`SELECT t.id FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.g = t.k)`,
		`SELECT t.id FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.k)`,
		`SELECT t.id FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.label = 'x' AND b.id = t.id)`,
		`SELECT t.id FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.g = t.k) AND EXISTS (SELECT 1 FROM b AS b2 WHERE b2.id = t.k)`,
		`SELECT t.id FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.w > 3)`,
		`SELECT t.id FROM t WHERE EXISTS (SELECT DISTINCT label FROM b WHERE b.g = t.k ORDER BY w)`,
		`SELECT t.id FROM t WHERE NOT EXISTS (SELECT 1 FROM b WHERE b.g = t.k)`,
		`SELECT t.id FROM t WHERE t.k = 1 OR EXISTS (SELECT 1 FROM b WHERE b.g = t.k)`,
		`SELECT t.id FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.g = t.k) LIMIT 1 OFFSET 2`,
		`SELECT t.id FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.g = t.k LIMIT 1)`,
		`SELECT t.id FROM t WHERE EXISTS (SELECT max(w) FROM b WHERE b.g = t.k)`,
		`UPDATE t SET k = 1 WHERE EXISTS (SELECT 1 FROM b WHERE b.g = t.k)`,
		`DELETE FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.g = t.k)`,
	} {
		if want, got := plan("sqlite3", q), plan("sqlite", q); got != want {
			t.Errorf("%s:\n  cgo: %s\n  mus: %s", q, want, got)
		}
	}
}
