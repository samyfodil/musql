package compat

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// TestKeyConstraintExpressions is issue #771: a PRIMARY KEY or UNIQUE term that
// is not a column is refused, with C's error, and every accepted spelling
// builds C's index.
func TestKeyConstraintExpressions(t *testing.T) {
	lists := []string{
		`a+1`, `lower(a)`, `+a`, `a||b`, `1`, `null`, `true`, `current_time`, `CAST(a AS text)`, `a IS NULL`,
		`(a,b)`, `a IN (1,2)`, `CASE a WHEN 1 THEN 2 END`, `b, a+1`, `a+1, zz`, `zz, a+1`,
		`a+1 COLLATE nocase`, `(a+1) COLLATE nocase`, `(a COLLATE nocase)+1`, `a+1 DESC`,
		`a+?`, `?`, `a, ?`, `zz+?`, `?+zz`, `zz+a+?`, `a+?+random()`, `random()+?`,
		`random()+zz`, `abs(a,?)`, `nofunc(?)`, `random(zz)`, `nofunc(a)+1`, `random()+a+?`, `k.a+?`, `(SELECT zz)`, `?+(SELECT 1)`,
		`likelihood(a,2)`, `likelihood(a,0.5)`, `unlikely(a)`, `count(a) OVER ()`, `row_number() OVER ()`, `last_insert_rowid()`,
		`(SELECT 1)`, `a+(SELECT 1)`, `EXISTS(SELECT 1)`, `a IN (SELECT 1)`,
		`random()`, `a+random()`, `sqlite_version()`, `count(a)`, `max(a)`, `max(a,b)`, `nofunc(a)`, `abs(a,b)`, `abs()`,
		`other.x`, `k.a`, `k.zz`, `main.k.a`, `other.x+1`, `zz`, `zz+1`, `'zz'`, `"zz"`, `'a'+1`, `+'a'`, `"zz"+1`,
		`rowid`, `_rowid_`, `rowid+1`,
		`a, b COLLATE nocase`, `(a)`, `((a))`, `(a), b`, `b, (a)`, `((a) COLLATE nocase), b`, `a COLLATE nocase, b`,
		`'a'`, `"a"`, `('a')`, `'a' COLLATE nocase`, `'a' COLLATE nocase COLLATE rtrim`, `a COLLATE zz COLLATE nocase`,
		`a COLLATE 'nocase'`, `a COLLATE "nocase"`, "`a`, [b]", `a DESC, b`, `a ASC, b DESC`, `a, a`,
		`a COLLATE zz`, `a COLLATE zz, b+1`, `b+1, a COLLATE zz`, `a NULLS FIRST`, `a DESC NULLS LAST`, `a+1 NULLS FIRST`,
		`a b`, ``, `a,`,
	}
	var stmts []string
	for _, l := range lists {
		for _, key := range []string{"UNIQUE", "PRIMARY KEY"} {
			for _, typ := range []string{"", " INTEGER"} {
				stmts = append(stmts, fmt.Sprintf(`CREATE TABLE k(a%s, b, %s(%s))`, typ, key, l))
			}
			stmts = append(stmts, fmt.Sprintf(`CREATE TABLE k(a, b, PRIMARY KEY(b), %s(%s))`, key, l))
			stmts = append(stmts, fmt.Sprintf(`CREATE TABLE k(a, b, %s%s(%s)) WITHOUT ROWID`,
				map[bool]string{true: "PRIMARY KEY(b), ", false: ""}[key == "UNIQUE"], key, l))
		}
	}
	stmts = append(stmts,
		`CREATE TABLE k(a INTEGER, b, PRIMARY KEY(a+1 AUTOINCREMENT))`,
		`CREATE TABLE k(a, b, PRIMARY KEY(a AUTOINCREMENT)) WITHOUT ROWID`,
		`CREATE TABLE k(a, b, PRIMARY KEY(a+1 AUTOINCREMENT)) WITHOUT ROWID`,
		`CREATE TABLE k(a INTEGER, b, PRIMARY KEY(a AUTOINCREMENT)) WITHOUT ROWID`,
		`CREATE TABLE k(a INTEGER, b, PRIMARY KEY('a'))`,
		`CREATE TABLE k(a, b, CONSTRAINT c UNIQUE(a+1) ON CONFLICT IGNORE)`,
		`CREATE TABLE k(a, b, UNIQUE(a+1), CHECK(zz))`,
		`CREATE TABLE k(a, b, CHECK(zz), UNIQUE(a+1))`,
		`CREATE TABLE k(x INTEGER, PRIMARY KEY(x, "autoincrement"))`,
		`CREATE TEMP TABLE k(a, UNIQUE(a+1))`,
		`CREATE TABLE temp.k(a, PRIMARY KEY(lower(a)))`,
		`CREATE TABLE x.k(a, UNIQUE(a+1))`,
		`CREATE TABLE x.k(a, b, UNIQUE((a), b))`,
	)

	bad := 0
	for _, s := range stmts {
		c, m := boundPair(t, []string{`CREATE TABLE other(x)`, `ATTACH ':memory:' AS x`})
		var args []any
		for range strings.Count(s, "?") {
			args = append(args, 1)
		}
		_, cerr := c.Exec(s, args...)
		_, merr := m.Exec(s, args...)
		var want, got string
		if cerr != nil {
			want = cerr.Error()
		}
		if merr != nil {
			got = strings.TrimPrefix(merr.Error(), "engine: ")
		}
		if cerr == nil && merr == nil {
			q := `SELECT m.name, x.* FROM %[1]s.sqlite_schema m LEFT JOIN pragma_index_xinfo(m.name, '%[1]s') x ORDER BY m.name, x.seqno`
			schema := "main"
			switch {
			case strings.Contains(s, "x.k("):
				schema = "x"
			case strings.Contains(s, "TEMP") || strings.Contains(s, "temp."):
				schema = "temp"
			}
			want = queryText(c, []string{fmt.Sprintf(q, schema)})
			got = queryText(m, []string{fmt.Sprintf(q, schema)})
		}
		if got != want {
			bad++
			t.Errorf("%s\n  c:     %s\n  musql: %s", s, want, got)
			if bad > 80 {
				t.FailNow()
			}
		}
		c.Close()
		m.Close()
	}
}

// A file from a musql that accepted such a term still opens, and keeps the
// constraint it has been enforcing.
func TestKeyConstraintStoredExpression(t *testing.T) {
	path := t.TempDir() + "/old.musq"
	run := func(stmts ...string) string {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		return queryText(db, stmts)
	}
	run(`CREATE TABLE k(a, b, UNIQUE(a))`, `INSERT INTO k VALUES(1,2)`, `PRAGMA writable_schema=ON`,
		`UPDATE sqlite_schema SET sql='CREATE TABLE k(a, b, UNIQUE(a+1))' WHERE name='k'`)
	got := run(
		`SELECT sql FROM sqlite_schema WHERE name='k'`,
		`SELECT name FROM pragma_index_info('sqlite_autoindex_k_1')`,
		`SELECT name FROM pragma_index_list('k')`,
		`INSERT INTO k VALUES(1,3)`,
		`ALTER TABLE k ADD COLUMN c`,
		`ALTER TABLE k RENAME COLUMN b TO d`,
		`VACUUM`,
		`SELECT a||','||d FROM k`,
	)
	for _, want := range []string{
		"[CREATE TABLE k(a, b, UNIQUE(a+1))]",
		"pragma_index_info('sqlite_autoindex_k_1') => [a]ok",
		"UNIQUE constraint failed: k.a",
		"SELECT a||','||d FROM k => [1,2]ok",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
