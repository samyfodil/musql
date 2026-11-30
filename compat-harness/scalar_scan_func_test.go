package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestScalarFuncsOverAScanAgainstC: typeof(), upper(), lower() and instr() over
// every storage class, with ASCII, multi-byte and malformed UTF-8 before a
// match, and min()/max() with and without a bare column reading the row they
// pick, against C SQLite -- on a table read in place from its segments.
func TestScalarFuncsOverAScanAgainstC(t *testing.T) {
	setup := []string{
		`CREATE TABLE t(k INTEGER PRIMARY KEY, x, s TEXT, g INTEGER)`,
		`WITH RECURSIVE n(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM n WHERE value < 4000) INSERT INTO t(x, s, g) SELECT CASE value % 6 WHEN 0 THEN value WHEN 1 THEN value * 0.25 WHEN 2 THEN 'aB' || value
			WHEN 3 THEN x'61e282ac37' WHEN 4 THEN NULL ELSE 'é7x' || value END,
			CASE value % 5 WHEN 0 THEN 'x7' || value WHEN 1 THEN 'ä€y7' WHEN 2 THEN NULL WHEN 3 THEN 'Zz' || (value % 97) ELSE cast(x'e28241' AS TEXT) || '7' END,
			value % 7 FROM n`,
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
			for _, v := range vals {
				fmt.Fprintf(&sb, "%T:%v ", v, v)
			}
			sb.WriteString(";")
		}
		return sb.String(), rows.Err()
	}
	for _, q := range []string{
		`SELECT typeof(x), count(*) FROM t GROUP BY 1 ORDER BY 1`,
		`SELECT count(*) FROM t WHERE typeof(x) = 'integer'`,
		`SELECT count(*), sum(x) FROM t WHERE typeof(x) <> 'text' AND typeof(x) <> 'blob'`,
		`SELECT typeof(typeof(x)) || typeof(x) FROM t WHERE k < 8 ORDER BY k`,
		`SELECT hex(upper(x)), hex(lower(x)), typeof(upper(x)) FROM t WHERE k < 13 ORDER BY k`,
		`SELECT upper(s), lower(s), length(upper(s)) FROM t WHERE k < 11 ORDER BY k`,
		`SELECT count(*) FROM t WHERE lower(s) = 'zz5'`,
		`SELECT sum(instr(s, '7')), sum(instr(x, '7')), sum(instr(s, 'y')), sum(instr(x, x'e282')) FROM t`,
		`SELECT k, instr(s, '7'), instr(x, '7'), instr(s, ''), instr(x, x'82'), instr(s, 'A') FROM t WHERE k < 13 ORDER BY k`,
		`SELECT instr(x'61e282ac37', x'37'), instr(x'61e282ac37', '7'), instr('ä€y7', '7'), instr('xä€y', x'a4'), instr(cast(x'e28241' as text), 'A')`,
		`SELECT instr(12345, 34), instr(1.5, '.'), instr(NULL, 'a'), instr('a', NULL), instr('', ''), instr('abc', 'abcd')`,
		`SELECT max(upper(s)), min(upper(s)) FROM t`,
		`SELECT max(s), min(s), max(x), min(x) FROM t`,
		`SELECT max(upper(s)), k FROM t`,
		`SELECT min(x), k, s FROM t`,
		`SELECT max(x) FILTER (WHERE g > 2), min(s) FILTER (WHERE g < 3) FROM t`,
		`SELECT max(x) FILTER (WHERE g > 2), k FROM t`,
		`SELECT max(DISTINCT g), count(DISTINCT g) FROM t`,
		`SELECT g, max(upper(s)), min(lower(s)) FROM t GROUP BY g ORDER BY g`,
		`SELECT g, max(s), k FROM t GROUP BY g ORDER BY g`,
		`SELECT g, max(s) FROM t GROUP BY g HAVING max(k) > 3990 ORDER BY g`,
		`SELECT g FROM t GROUP BY g ORDER BY max(s), g`,
		`SELECT max(a.s), min(b.x) FROM t a JOIN t b ON a.k = b.k + 1 WHERE a.g = 3`,
		`SELECT (SELECT max(upper(s)) FROM t WHERE g = o.g) FROM t o WHERE o.k < 5 ORDER BY o.k`,
		`SELECT max(upper(s)) FROM t WHERE k > 5000`,
		`SELECT max(upper(s)), k FROM t WHERE k > 5000`,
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
