package compat

import (
	"database/sql"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestExplainSubqueryNumbers: EXPLAIN QUERY PLAN numbers a subquery as C does,
// in the order the parser finished it (#435), so one nested in another, or
// written in the select list before one in WHERE, takes the lower number.
func TestExplainSubqueryNumbers(t *testing.T) {
	setup := []string{
		`CREATE TABLE b(id INTEGER PRIMARY KEY, label TEXT, w REAL, g INTEGER)`,
		`CREATE INDEX b_g ON b(g)`,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, k INTEGER)`,
	}
	subLine := regexp.MustCompile(`(SCALAR|LIST) SUBQUERY \d+$`)
	lines := func(drv, q string) string {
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
		var out []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			if subLine.MatchString(detail) {
				out = append(out, detail)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(out, " | ")
	}
	for _, q := range []string{
		`SELECT t.id, (SELECT label FROM b WHERE b.g = t.k), (SELECT max(b.w) FROM b WHERE b.g = t.k AND b.w > (SELECT count(*) FROM b AS b2 WHERE b2.g = t.k)) FROM t`,
		`SELECT (SELECT label FROM b WHERE b.g = t.k) FROM t WHERE t.id IN (SELECT g FROM b WHERE w > 1)`,
		`SELECT (SELECT label FROM b WHERE b.g = t.k) FROM t WHERE t.id > (SELECT max(g) FROM b) ORDER BY (SELECT min(w) FROM b WHERE b.g = t.id)`,
		`SELECT (SELECT 1 FROM b WHERE g = t.k) FROM t UNION ALL SELECT (SELECT 2 FROM b WHERE g = t.id) FROM t`,
		`SELECT (SELECT label FROM b WHERE b.g = t.k ORDER BY (SELECT count(*) FROM b b3 WHERE b3.w = b.w)) FROM t`,
		`SELECT t.id FROM t WHERE t.k IN (SELECT g FROM b WHERE b.w > (SELECT avg(w) FROM b b4 WHERE b4.g = t.id))`,
	} {
		want, got := lines("sqlite3", q), lines("sqlite", q)
		if want == "" {
			t.Fatalf("%s: C SQLite printed no subquery line -- the case no longer tests what it says", q)
		}
		if got != want {
			t.Errorf("%s:\n  cgo: %s\n  mus: %s", q, want, got)
		}
	}
}
