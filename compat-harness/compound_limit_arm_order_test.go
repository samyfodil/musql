package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestCompoundLimitArmOrder holds a compound's arms to the same order proof as
// a SELECT under its own LIMIT: the compound's LIMIT/OFFSET keeps the first
// rows the arms deliver, so an arm C walks through an index must either arrive
// in C's order or decline. Indexes ta, tb and tk make C's arm order differ from
// rowid order (#676).
func TestCompoundLimitArmOrder(t *testing.T) {
	setup := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT, b TEXT COLLATE NOCASE, n INT, k TEXT)`,
		`WITH RECURSIVE r(k) AS (SELECT 1 UNION ALL SELECT k+1 FROM r WHERE k<64)
		 INSERT INTO t SELECT k,
		   CASE k%8 WHEN 0 THEN 'ab' WHEN 1 THEN 'AB' WHEN 2 THEN 'Abc' WHEN 3 THEN 'xab'
		     WHEN 4 THEN 'b' WHEN 5 THEN 'a_c' WHEN 6 THEN '12' ELSE 'ab%' END || (k*7%11),
		   CASE k%5 WHEN 0 THEN 'Ab' WHEN 1 THEN 'aB' WHEN 2 THEN 'ba' WHEN 3 THEN 'ab' ELSE '1' END || (k*5%13),
		   CASE WHEN k%6=0 THEN 'x'||k ELSE k*3%17 END,
		   CASE k%3 WHEN 0 THEN 'AB' ELSE 'ab' END || (k%9)
		 FROM r`,
		`CREATE INDEX ta ON t(a)`, `CREATE INDEX tb ON t(b)`, `CREATE INDEX tk ON t(k)`,
		`CREATE TABLE o(seq INTEGER PRIMARY KEY, id)`,
		`CREATE TABLE m(id INTEGER PRIMARY KEY, f INT)`,
		`INSERT INTO m SELECT id, 0 FROM t`,
	}
	// %s is the LIKE pattern: "?" where the statement binds it, a literal
	// where it cannot (a view).
	arms := map[string]string{
		"like?": `SELECT id FROM t WHERE a LIKE %s`,
		"likeb": `SELECT id FROM t WHERE b LIKE 'a%%'`,
		"range": `SELECT id FROM t WHERE a > 'b'`,
		"in":    `SELECT id FROM t WHERE k IN ('ab3','AB0','ab7')`,
		"eq":    `SELECT id FROM t WHERE k = 'ab4'`,
		"plain": `SELECT id FROM t`,
	}
	pairs := [][2]string{{"like?", "likeb"}, {"likeb", "like?"}, {"range", "plain"}, {"plain", "range"},
		{"in", "like?"}, {"range", "in"}, {"eq", "range"}, {"plain", "eq"}}
	ops := []string{"UNION ALL", "UNION", "INTERSECT", "EXCEPT"}
	tails := []string{"LIMIT 5", "LIMIT 4 OFFSET 3", "LIMIT 40", "ORDER BY 1 LIMIT 5", "ORDER BY 1 DESC LIMIT 4 OFFSET 2", ""}
	type ctx struct {
		name  string
		pre   []string
		stmt  string // %s is the compound
		read  string // read after stmt, for a write
		post  []string
		bound bool // the statement binds the pattern
	}
	ctxs := []ctx{
		{name: "read", stmt: `%s`, bound: true},
		{name: "insert", pre: []string{`DELETE FROM o`}, stmt: `INSERT INTO o(id) %s`, read: `SELECT id FROM o ORDER BY seq`, bound: true},
		{name: "update-in", pre: []string{`UPDATE m SET f=0`}, stmt: `UPDATE m SET f=1 WHERE id IN (%s)`, read: `SELECT id FROM m WHERE f=1 ORDER BY id`, bound: true},
		{name: "in", stmt: `SELECT id FROM t AS x WHERE x.id IN (%s) ORDER BY id`, bound: true},
		{name: "exists", stmt: `SELECT EXISTS (%s)`, bound: true},
		{name: "scalar", stmt: `SELECT (%s)`, bound: true},
		{name: "derived", stmt: `SELECT id FROM (%s)`, bound: true},
		{name: "cte", stmt: `WITH c(id) AS (%s) SELECT id FROM c`, bound: true},
		{name: "view", pre: []string{`DROP VIEW IF EXISTS v`, `CREATE VIEW v AS %s`}, stmt: `SELECT id FROM v`},
		{name: "reverse", pre: []string{`PRAGMA reverse_unordered_selects=1`}, stmt: `%s`, post: []string{`PRAGMA reverse_unordered_selects=0`}, bound: true},
		{name: "insert3", pre: []string{`DELETE FROM o`}, stmt: `INSERT INTO o(id) %s`, read: `SELECT id FROM o ORDER BY seq`, bound: true},
	}

	var dbs [2]*sql.DB
	for e, drv := range []string{"sqlite", "sqlite3"} {
		db, err := sql.Open(drv, filepath.Join(t.TempDir(), "e.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		for _, s := range setup {
			if _, err := db.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
		dbs[e] = db
	}
	query := func(db *sql.DB, q string, args []any) (string, error) {
		rs, err := db.Query(q, args...)
		if err != nil {
			return "", err
		}
		defer rs.Close()
		var b strings.Builder
		for rs.Next() {
			var v any
			if err := rs.Scan(&v); err != nil {
				return "", err
			}
			fmt.Fprintf(&b, " %v", v)
		}
		return b.String(), rs.Err()
	}
	run := func(db *sql.DB, c ctx, compound string, args []any) (string, error) {
		for _, p := range c.pre {
			if strings.Contains(p, "%s") {
				p = fmt.Sprintf(p, compound)
			}
			if _, err := db.Exec(p); err != nil {
				return "", fmt.Errorf("pre: %w", err)
			}
		}
		defer func() {
			for _, p := range c.post {
				if _, err := db.Exec(p); err != nil {
					t.Fatal(err)
				}
			}
		}()
		stmt := c.stmt
		if strings.Contains(stmt, "%s") {
			stmt = fmt.Sprintf(stmt, compound)
		}
		if c.read == "" {
			return query(db, stmt, args)
		}
		if _, err := db.Exec(stmt, args...); err != nil {
			return "", err
		}
		return query(db, c.read, nil)
	}

	var declined, answered, wrong, bothErr int
	for _, c := range ctxs {
		for _, pr := range pairs {
			for _, op := range ops {
				for _, tail := range tails {
					if tail == "" && c.name != "scalar" {
						continue
					}
					pat := `'ab%'`
					var args []any
					if c.bound {
						pat = "?"
					}
					armSQL := func(n string) string {
						if n != "like?" {
							return strings.ReplaceAll(arms[n], "%%", "%")
						}
						if pat == "?" {
							args = append(args, "ab%")
						}
						return fmt.Sprintf(arms[n], pat)
					}
					parts := []string{armSQL(pr[0]), op, armSQL(pr[1])}
					if c.name == "insert3" {
						// A UNION ALL run after another operator: only the run
						// is coded under the LIMIT counter.
						parts = append([]string{armSQL("eq"), "UNION"}, parts...)
						parts[3] = "UNION ALL"
					}
					compound := strings.Join(append(parts, tail), " ")
					if c.name == "insert3" && op != "UNION ALL" {
						continue
					}
					got, gerr := run(dbs[0], c, compound, args)
					want, werr := run(dbs[1], c, compound, args)
					switch {
					case gerr != nil && werr != nil:
						bothErr++
					case gerr != nil && strings.Contains(gerr.Error(), "unsupported: "):
						declined++
					case gerr != nil || werr != nil || got != want:
						wrong++
						t.Errorf("%s: %s\n  musql: %s %v\n  C:     %s %v", c.name, compound, got, gerr, want, werr)
					default:
						answered++
					}
				}
			}
		}
	}
	t.Logf("answered=%d declined=%d wrong=%d both-error=%d", answered, declined, wrong, bothErr)
}
