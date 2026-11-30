package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestMinMaxOverOrderedSubquery: min() or max() over a FROM subquery ordered
// on that column, in C's direction for it, answers from the subquery's first
// row as C's co-routine early exit does -- the value, NULL when every row is
// NULL, and the other columns from that row -- and every shape C does not
// stop early for answers from all of them.
func TestMinMaxOverOrderedSubquery(t *testing.T) {
	setup := []string{
		`CREATE TABLE u(a, b, c TEXT)`,
		`INSERT INTO u VALUES (3, 'x', 'B'), (NULL, 'n', NULL), (7, 'y', 'a'), (7, 'z', 'A'), (-1, 'w', 'b'), ('7', 's', 'C'), (x'07', 'blob', 'c'), (2.5, 'r', NULL)`,
		`CREATE INDEX ua ON u(a)`,
		`CREATE TABLE n(a, b)`,
		`INSERT INTO n VALUES (NULL, 1), (NULL, 2)`,
		`CREATE TABLE e(a, b)`,
	}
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
	answer := func(db *sql.DB, q string) string {
		rows, err := db.Query(q)
		if err != nil {
			return "error: " + err.Error()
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
				return "error: " + err.Error()
			}
			for _, v := range vals {
				fmt.Fprintf(&sb, "%T:%v|", v, v)
			}
			sb.WriteByte(';')
		}
		if err := rows.Err(); err != nil {
			return "error: " + err.Error()
		}
		return sb.String()
	}
	// Shapes C reads every row for, with a column read from the anchor row,
	// still decline here; they are listed to show the rewrite leaves them so.
	declines := map[string]bool{
		`SELECT min(a), b FROM (SELECT a, b FROM u ORDER BY a)`:                     true,
		`SELECT max(c), b FROM (SELECT c, b FROM u ORDER BY c COLLATE nocase DESC)`: true,
		`SELECT max(a), b FROM (SELECT a, b FROM u ORDER BY a DESC) WHERE b < 'y'`:  true,
	}
	for _, q := range []string{
		`SELECT max(a) FROM (SELECT a FROM u ORDER BY a DESC)`,
		`SELECT max(a), b FROM (SELECT a, b FROM u ORDER BY a DESC)`,
		`SELECT max(a), b FROM (SELECT a, b FROM u ORDER BY a DESC, b)`,
		`SELECT max(a), b FROM (SELECT a, b FROM u ORDER BY a DESC, b DESC)`,
		`SELECT max(x), y FROM (SELECT a AS x, b AS y FROM u ORDER BY x DESC)`,
		`SELECT max(x), y FROM (SELECT a AS x, b AS y FROM u ORDER BY 1 DESC)`,
		`SELECT max(b) FROM (SELECT a AS b, b AS a FROM u ORDER BY b DESC)`,
		`SELECT max(a) FROM (SELECT a FROM u ORDER BY a DESC NULLS FIRST)`,
		`SELECT max(a) FROM (SELECT a FROM u ORDER BY a)`,
		`SELECT min(a), b FROM (SELECT a, b FROM u ORDER BY a)`,
		`SELECT min(a), b FROM (SELECT a, b FROM u ORDER BY a NULLS LAST)`,
		`SELECT min(a), b FROM (SELECT a, b FROM u ORDER BY a ASC NULLS LAST, b DESC)`,
		`SELECT max(a), b FROM (SELECT a, b FROM n ORDER BY a DESC)`,
		`SELECT min(a), b FROM (SELECT a, b FROM n ORDER BY a NULLS LAST)`,
		`SELECT max(a), b FROM (SELECT a, b FROM e ORDER BY a DESC)`,
		`SELECT max(c), b FROM (SELECT c, b FROM u ORDER BY c DESC)`,
		`SELECT max(c), b FROM (SELECT c COLLATE nocase AS c, b FROM u ORDER BY c DESC)`,
		`SELECT max(c), b FROM (SELECT c, b FROM u ORDER BY c COLLATE nocase DESC)`,
		`SELECT max(a) + 1, typeof(max(a)) FROM (SELECT a FROM u ORDER BY a DESC)`,
		`SELECT max(a), b FROM (SELECT a, b FROM u ORDER BY a DESC) WHERE b < 'y'`,
		`SELECT max(a), count(*) FROM (SELECT a FROM u ORDER BY a DESC)`,
		`SELECT max(a) FROM (SELECT a FROM u ORDER BY a DESC LIMIT 3 OFFSET 2)`,
		`SELECT max(a), b FROM (SELECT DISTINCT a, b FROM u ORDER BY a DESC)`,
		`SELECT max(m), k FROM (SELECT max(a) AS m, b AS k FROM u GROUP BY b ORDER BY m DESC)`,
		`SELECT max(s.a), s.b FROM (SELECT a, b FROM u ORDER BY a DESC) s`,
		`SELECT max(a) FROM (SELECT a FROM u ORDER BY a DESC) GROUP BY 1 = 1`,
		`SELECT max(a), b FROM (SELECT a, b FROM u WHERE a > 0 ORDER BY a DESC)`,
		`SELECT max(a), b FROM (SELECT a, b FROM u ORDER BY u.a DESC)`,
		`SELECT max(a), b FROM (SELECT u.a, b FROM u ORDER BY a DESC)`,
	} {
		want, got := answer(cdb, q), answer(mdb, q)
		if declines[q] && strings.HasPrefix(got, "error: unsupported:") {
			continue
		}
		if got != want {
			t.Errorf("%s:\n  cgo: %s\n  mus: %s", q, want, got)
		}
	}
}
