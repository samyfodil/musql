package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestSortedIntRealRecordParity holds a sorted query's reads of a REAL VIRTUAL
// generated column's integral values to C's, with each value's type: a sorter
// stores such a value as an integer, while a rowid walked backward delivers
// ORDER BY k DESC with no sorter and the value stays REAL
// (engine.TestSortedIntRealRecord).
func TestSortedIntRealRecordParity(t *testing.T) {
	steps := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL)`,
		`INSERT INTO g(k,a) VALUES (1,1),(2,3),(3,NULL),(4,2.5)`,
		`CREATE TABLE s(k INTEGER PRIMARY KEY, r REAL)`,
		`INSERT INTO s VALUES (1,1),(2,3),(3,NULL),(4,2.5),(5,-7)`,
		`SELECT coalesce(b, 0) FROM g ORDER BY k DESC`,
		`SELECT coalesce(b, 0) FROM g ORDER BY k DESC LIMIT 2`,
		`SELECT coalesce(b, 0) FROM g ORDER BY k DESC LIMIT 2 OFFSET 1`,
		`SELECT coalesce(b, 0) FROM g WHERE k > 1 ORDER BY k DESC`,
		`SELECT coalesce(b, 0) FROM g ORDER BY rowid DESC`,
		`SELECT coalesce(b, 0) FROM g ORDER BY k`,
		`SELECT coalesce(b, 0) FROM g ORDER BY 1`,
		`SELECT coalesce(b, 0) FROM g ORDER BY -k`,
		`SELECT coalesce(b, 0), a FROM g ORDER BY a DESC LIMIT 3`,
		`SELECT y FROM (SELECT coalesce(b, 0) y FROM g ORDER BY k DESC)`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY k DESC)`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY k DESC LIMIT 9)`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1)`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY a), g AS h WHERE h.k = 1`,
		`SELECT b FROM g ORDER BY k DESC`,
		`SELECT b, a FROM g ORDER BY k DESC LIMIT 3`,
		`SELECT b FROM g ORDER BY a LIMIT 3`,
		`SELECT b FROM g ORDER BY a DESC LIMIT 3`,
		`SELECT b FROM g ORDER BY -k LIMIT 3`,
		`SELECT b/2 FROM (SELECT b FROM g ORDER BY k DESC LIMIT 3)`,
		`SELECT r FROM s ORDER BY k DESC`,
		`SELECT r FROM s ORDER BY k DESC LIMIT 2`,
		`SELECT r FROM s ORDER BY -k`,
		`SELECT DISTINCT r FROM s ORDER BY k DESC`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9)`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 2)`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY a DESC LIMIT 3)`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9 OFFSET 1)`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9) WHERE y > 0`,
		`SELECT DISTINCT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9)`,
		`SELECT sum(y/2) FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9)`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9) LIMIT 2`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g LIMIT 3) ORDER BY 1 DESC`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9) UNION ALL SELECT 7`,
		`SELECT 7 UNION ALL SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9)`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 9) UNION SELECT 7`,
		`SELECT y/2, h.k FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 LIMIT 2), g AS h WHERE h.k < 3`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y, k FROM g ORDER BY 1 LIMIT 9) ORDER BY k`,
		`SELECT (SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY 1 DESC LIMIT 1))`,
		`SELECT (SELECT y FROM (SELECT a y FROM g LIMIT 1) ORDER BY 1 DESC)`,
		`SELECT EXISTS (SELECT y FROM (SELECT a y FROM g LIMIT 1) ORDER BY 1 DESC)`,
		`SELECT k FROM g WHERE a = (SELECT y FROM (SELECT a y FROM g LIMIT 1) ORDER BY 1 DESC)`,
		`SELECT k, (SELECT y FROM (SELECT a y FROM g WHERE a < h.k LIMIT 1) ORDER BY 1 DESC) FROM g h`,
		`SELECT * FROM (SELECT a FROM g LIMIT 2) ORDER BY 1 DESC`,
		`SELECT y FROM (SELECT 0 y FROM g WHERE a = 3 ORDER BY y DESC)`,
		`SELECT 111 IN (SELECT 222 FROM (SELECT 333 ORDER BY 1) UNION ALL SELECT 444 FROM (SELECT 555 FROM g ORDER BY 1))`,
	}
	got := make([]string, len(steps))
	for _, drv := range []string{"sqlite", "sqlite3"} {
		dsn := ":memory:"
		if drv == "sqlite" {
			dsn = filepath.Join(t.TempDir(), "e.musq")
		}
		db, err := sql.Open(drv, dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		for i, q := range steps {
			out := typedRows(db, q)
			if drv == "sqlite" {
				got[i] = out
				continue
			}
			if got[i] != out {
				t.Errorf("#%d %s\n  engine: %s\n  cgo:    %s", i, q, got[i], out)
			}
		}
		db.Close()
	}
}

// typedRows renders each value with its Go type, so an INTEGER 3 and a REAL
// 3.0 differ.
func typedRows(db *sql.DB, q string) string {
	rows, err := db.Query(q)
	if err != nil {
		return "ERR:" + err.Error()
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
			return "SCANERR:" + err.Error()
		}
		for _, v := range vals {
			fmt.Fprintf(&sb, "%T:%v,", v, v)
		}
		sb.WriteByte(';')
	}
	if err := rows.Err(); err != nil {
		return "ERR:" + err.Error()
	}
	return sb.String()
}
