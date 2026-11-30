package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestTextMinMaxAgainstC: min() and max() of TEXT columns that hold no NULL,
// over multi-byte, malformed and NUL-holding text, prefixes and the empty
// string, under filters and collations, against C SQLite -- on a table large
// enough to be read from several segments.
func TestTextMinMaxAgainstC(t *testing.T) {
	setup := []string{
		`CREATE TABLE t(k INTEGER PRIMARY KEY, s TEXT, n TEXT COLLATE NOCASE, v INTEGER)`,
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 140000)
		 INSERT INTO t SELECT i,
			CASE i % 9 WHEN 0 THEN 'x' || i WHEN 1 THEN char(256 + i % 50) || i WHEN 2 THEN 'ab' || char(0) || i
				WHEN 3 THEN '' WHEN 4 THEN CAST(x'c3' || CAST(i % 7 AS BLOB) AS TEXT) WHEN 5 THEN 'Zz' || (i % 100)
				WHEN 6 THEN printf('%08d', i) WHEN 7 THEN 'abcdefgh' || i ELSE 'abcdefg ' END
				|| CASE WHEN i = 70001 THEN char(1114111) ELSE '' END,
			CASE i % 4 WHEN 0 THEN 'Abc' || i WHEN 1 THEN 'abd' || (i % 10) WHEN 2 THEN 'ABZ' ELSE 'aaa' END,
			i % 1000
		 FROM c`,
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
	answer := func(db *sql.DB, q string) (string, error) {
		var sb strings.Builder
		rows, err := db.Query(q)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return "", err
			}
			for _, v := range vals {
				fmt.Fprintf(&sb, "%T:%x ", v, v)
			}
			sb.WriteString(";")
		}
		return sb.String(), rows.Err()
	}
	for _, q := range []string{
		`SELECT max(s), min(s) FROM t`,
		`SELECT max(s), count(*), min(s) FROM t`,
		`SELECT max(s) FROM t WHERE v > 990`,
		`SELECT min(s) FROM t WHERE v < 0`,
		`SELECT max(s), min(s) FROM t WHERE v % 3 = 1`,
		`SELECT max(s) FROM t WHERE s LIKE 'ab%'`,
		`SELECT min(s) FROM t WHERE length(s) > 8`,
		`SELECT max(+s), max(DISTINCT s), max(s COLLATE BINARY) FROM t`,
		`SELECT max(s COLLATE NOCASE), min(s COLLATE NOCASE), min(s COLLATE RTRIM), max(s COLLATE RTRIM) FROM t`,
		`SELECT min(n), max(n), min(n COLLATE BINARY), max(n COLLATE BINARY) FROM t`,
		`SELECT max(n) FROM t WHERE v > 500`,
	} {
		want, werr := answer(cdb, q)
		got, gerr := answer(mdb, q)
		switch {
		case werr != nil && (gerr == nil || gerr.Error() != werr.Error()):
			t.Errorf("%s:\n  cgo: %v\n  mus: %v", q, werr, gerr)
		case werr == nil && (gerr != nil || got != want):
			t.Errorf("%s:\n  cgo: %.400s\n  mus: %.400s %v", q, want, got, gerr)
		}
	}
}
