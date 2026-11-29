package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestCoalesceInline: coalesce() and ifnull() stop at their first argument
// that is not NULL, as C SQLite's inline coding does, so an error a later
// argument would raise is never raised; and every other answer is C's, in a
// select list, WHERE, ORDER BY, GROUP BY, aggregates, CHECK, generated
// columns, index expressions and triggers.
func TestCoalesceInline(t *testing.T) {
	setup := []string{
		`CREATE TABLE t(a, b, c TEXT, d REAL)`,
		`INSERT INTO t VALUES (1, NULL, 'x', 1.5), (NULL, 2, NULL, NULL), (NULL, NULL, 'z', 2.5), (4, 5, NULL, 0.0), (NULL, NULL, NULL, NULL)`,
		`CREATE TABLE g(a, b, s AS (coalesce(a, b, 'none')), CHECK (coalesce(a, b, 0) >= 0))`,
		`INSERT INTO g(a, b) VALUES (1, NULL), (NULL, 2), (NULL, NULL)`,
		`CREATE TABLE ix(a, b)`,
		`CREATE INDEX ix_c ON ix(coalesce(a, b))`,
		`INSERT INTO ix VALUES (3, 1), (NULL, 7), (NULL, NULL), (9, NULL)`,
		`CREATE TABLE log(v)`,
		`CREATE TRIGGER tr AFTER INSERT ON ix BEGIN INSERT INTO log VALUES (ifnull(new.a, -new.b)); END`,
		`INSERT INTO ix VALUES (NULL, 11), (12, NULL)`,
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
			fmt.Fprint(&sb, vals, ";")
		}
		return sb.String(), rows.Err()
	}
	for _, q := range []string{
		`SELECT coalesce(1, abs(-9223372036854775808))`,
		`SELECT ifnull(1, abs(-9223372036854775808))`,
		`SELECT coalesce(NULL, 2, abs(-9223372036854775808))`,
		`SELECT coalesce(NULL, NULL, abs(-9223372036854775808))`,
		`SELECT coalesce(1, json('x'))`,
		`SELECT coalesce(a, json('x')) FROM t`,
		`SELECT coalesce(a, b, c, d, 'all null') FROM t`,
		`SELECT ifnull(c, d), typeof(ifnull(c, d)), ifnull(b, a) FROM t`,
		`SELECT coalesce(NULL, NULL), ifnull(NULL, NULL), coalesce(NULL, 0.5, 1)`,
		`SELECT coalesce(json_object('k', a), '{}') -> '$.k', json_type(coalesce(json_array(a), '[]')) FROM t`,
		`SELECT count(*) FROM t WHERE coalesce(a, b) > 1`,
		`SELECT a, b FROM t ORDER BY coalesce(a, b, 99), rowid`,
		`SELECT coalesce(a, b, 0) k, count(*) FROM t GROUP BY k ORDER BY k`,
		`SELECT sum(coalesce(a, 0) + ifnull(d, 1)), coalesce(max(a), -1), ifnull(min(c), 'none') FROM t`,
		`SELECT coalesce(sum(a), 0) FROM t WHERE a > 100`,
		`SELECT coalesce((SELECT max(a) FROM t WHERE a > 100), (SELECT min(a) FROM t), 0)`,
		`SELECT coalesce(c, 'x') = 'X', coalesce(c, 'x') COLLATE NOCASE = 'X' FROM t`,
		`SELECT s FROM g ORDER BY rowid`,
		`SELECT a, b FROM ix WHERE coalesce(a, b) = 7`,
		`SELECT a, b FROM ix WHERE coalesce(a, b) IS NULL`,
		`SELECT v FROM log ORDER BY rowid`,
		`SELECT coalesce(a, b) FROM t WHERE coalesce(a, 1/0, b) IS NOT NULL`,
		`SELECT coalesce(1)`,
		`SELECT ifnull(1, 2, 3)`,
		`SELECT coalesce()`,
		`SELECT coalesce(a, b) OVER () FROM t`,
		`SELECT coalesce(DISTINCT a, b) FROM t`,
		`SELECT coalesce(a, b) FILTER (WHERE a) FROM t`,
		`SELECT length(coalesce(randomblob(-1), 1))`,
	} {
		want, werr := answer(cdb, q)
		got, gerr := answer(mdb, q)
		switch {
		case werr != nil && (gerr == nil || !strings.Contains(gerr.Error(), strings.TrimPrefix(werr.Error(), "SQL logic error: "))):
			t.Errorf("%s:\n  cgo: %v\n  mus: %s %v", q, werr, got, gerr)
		case werr == nil && (gerr != nil || got != want):
			t.Errorf("%s:\n  cgo: %s\n  mus: %s %v", q, want, got, gerr)
		}
	}
	if _, err := mdb.Exec(`INSERT INTO g(a, b) VALUES (NULL, -1)`); err == nil {
		t.Errorf("CHECK (coalesce(a, b, 0) >= 0) let -1 in")
	}
}
