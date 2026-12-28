package compat

import (
	"database/sql"
	"strings"
	"testing"
)

// TestValuesCompound is #725: which compounds with a VALUES arm take ORDER BY
// and LIMIT, and which ORDER BY names they match.
func TestValuesCompound(t *testing.T) {
	c, m := boundPair(t, []string{
		`CREATE TABLE t(a)`,
		`CREATE TABLE s(column1)`,
		`INSERT INTO s VALUES(5),(4)`,
	})
	exec := func(db *sql.DB, q string) string {
		if _, err := db.Exec(q); err != nil {
			return "ERR:" + boundErrShort(err)
		}
		return "ok"
	}
	bad := 0
	diff := func(q, cv, mv string) {
		if cv != mv {
			if bad++; bad <= 60 {
				t.Errorf("%s\n  cgo:   %s\n  musql: %s", q, cv, mv)
			}
		}
	}
	query := func(q string, args ...any) {
		diff(q, boundRows(c, q, args...), boundRows(m, q, args...))
	}
	// run takes q as a statement, a derived table, a CTE body, a view and an
	// INSERT's source.
	run := func(q string) {
		query(q)
		query(`SELECT * FROM (` + q + `)`)
		query(`WITH c AS (` + q + `) SELECT * FROM c`)
		query(`SELECT 7 WHERE 1 IN (` + q + `)`)
		view := `CREATE VIEW v AS ` + q
		cv, mv := exec(c, view), exec(m, view)
		diff(view, cv, mv)
		if cv == "ok" && mv == "ok" {
			diff("view of "+q, boundRows(c, `SELECT * FROM v`), boundRows(m, `SELECT * FROM v`))
		}
		exec(c, `DROP VIEW IF EXISTS v`)
		exec(m, `DROP VIEW IF EXISTS v`)
		ins := `INSERT INTO t ` + q
		diff(ins, exec(c, ins), exec(m, ins))
		diff("rows of "+ins, boundRows(c, `SELECT a FROM t`), boundRows(m, `SELECT a FROM t`))
		exec(c, `DELETE FROM t`)
		exec(m, `DELETE FROM t`)
	}

	arms := []string{
		`SELECT 1`, `SELECT 1 AS column1`, `SELECT column1 FROM s`,
		`VALUES(9)`, `VALUES(9),(8)`, `VALUES(9),(8),(1)`,
	}
	tails := []string{
		``, ` ORDER BY 1`, ` ORDER BY column1`, ` ORDER BY Column1 COLLATE nocase DESC`,
		` LIMIT 1`, ` LIMIT 1 OFFSET 1`, ` ORDER BY 1 LIMIT 1`,
	}
	for _, with := range []string{``, `WITH x(a) AS (SELECT 1) `} {
		for _, l := range arms {
			for _, tail := range tails {
				// "SELECT 1 ORDER BY column1" alone is not about VALUES.
				if l != `SELECT 1` || !strings.Contains(tail, "olumn1") {
					run(with + l + tail)
				}
				for _, op := range []string{`UNION`, `UNION ALL`, `INTERSECT`, `EXCEPT`} {
					for _, r := range arms {
						run(with + l + " " + op + " " + r + tail)
					}
				}
			}
		}
	}

	for _, l := range []string{
		// Rows that keep a multi-row VALUES out of the co-routine, or put it
		// back into one part way.
		`VALUES(abs(9)),(8)`, `VALUES(9),(abs(8))`, `VALUES(CAST(9 AS INT)),(8)`,
		`VALUES(9),(CAST(8 AS INT))`, `VALUES(9),(8),(abs(1))`, `VALUES(abs(9)),(8),(1)`,
		`VALUES(9),(abs(8)),(1)`, `VALUES(9 COLLATE nocase),(8)`, `VALUES(1+8),(-8)`,
		`VALUES(9),((SELECT 8))`, `VALUES(9),(8),((SELECT 1))`, `VALUES(9),(current_date)`,
		`VALUES(random()*0),(8)`,
	} {
		for _, with := range []string{``, `WITH x(a) AS (SELECT 1) `} {
			run(with + l + ` UNION SELECT 1 ORDER BY column1`)
			run(with + `SELECT 1 UNION ` + l + ` UNION SELECT 2 ORDER BY column1`)
		}
	}

	for _, q := range []string{
		`VALUES(9) UNION VALUES(8) UNION SELECT 1 ORDER BY column1`,
		`VALUES(9) UNION VALUES(8),(7) UNION SELECT 1 ORDER BY column1`,
		`SELECT 1 UNION VALUES(8) UNION SELECT 2 ORDER BY column1`,
		`SELECT 1 UNION VALUES(8),(7) UNION SELECT 2 ORDER BY column1`,
		`VALUES(1+1) UNION SELECT 3 ORDER BY 1+1`,
		`VALUES('column1') UNION SELECT 'a' ORDER BY "column1"`,
		`VALUES(9) UNION SELECT 1 ORDER BY "column1"`,
		`VALUES(9),(8) UNION SELECT 1 ORDER BY "column1"`,
		`VALUES(9,2) UNION SELECT 1,3 ORDER BY 2, column1`,
		`VALUES(9,2),(8,1) UNION SELECT 1,3 ORDER BY column2, column1`,
		`VALUES(9) UNION SELECT column1 FROM s ORDER BY s.column1`,
		`SELECT * FROM (VALUES(9)) UNION SELECT 1 ORDER BY column1`,
		`SELECT * FROM (VALUES(9),(8)) UNION SELECT 1 ORDER BY column1`,
		`VALUES(9) UNION SELECT 1 AS z ORDER BY z`,
		`VALUES(9) ORDER BY 1 UNION SELECT 1`,
		`VALUES(9) LIMIT 1 UNION SELECT 1`,
		`SELECT 1 ORDER BY 1 UNION VALUES(9)`,
		`SELECT 1 LIMIT 1 UNION ALL VALUES(9)`,
		`WITH RECURSIVE r(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM r WHERE n<3 ORDER BY 1) SELECT * FROM r`,
		`WITH RECURSIVE r(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM r WHERE n<3 ORDER BY column1) SELECT * FROM r`,
		`WITH RECURSIVE r(n) AS (VALUES(1),(2) UNION ALL SELECT n+1 FROM r WHERE n<3 ORDER BY column1) SELECT * FROM r`,
		`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n<3 LIMIT 2) SELECT * FROM r`,
		`WITH RECURSIVE r(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM r LIMIT 2) SELECT * FROM r`,
		`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL VALUES(2) LIMIT 2) SELECT * FROM r`,
		`SELECT (VALUES(1) UNION SELECT 2 ORDER BY column1)`,
		`SELECT EXISTS(SELECT 1 UNION VALUES(2) ORDER BY 1)`,
		`SELECT (SELECT 1 FROM (SELECT 1) WHERE 0), (WITH x AS (SELECT 1) SELECT 2) UNION ALL VALUES(1,2)`,
		`SELECT (WITH x AS (SELECT 1) SELECT 2) UNION ALL VALUES(1) UNION SELECT 3 ORDER BY column1`,
		`VALUES(9),(8) UNION SELECT (WITH x AS (SELECT 1) SELECT 2) ORDER BY column1`,
		`SELECT 1 WHERE (1,2) IN (VALUES(1,2) ORDER BY 1)`,
		`INSERT INTO t VALUES(1) ORDER BY 1`,
		`INSERT INTO t VALUES(1),(2) ORDER BY 1`,
		`INSERT INTO t VALUES(1) LIMIT 1`,
		`INSERT INTO t VALUES(1),(2) LIMIT 1`,
		`CREATE TRIGGER g AFTER INSERT ON s BEGIN VALUES(1) ORDER BY 1; END`,
		`CREATE TRIGGER g AFTER INSERT ON s BEGIN SELECT 1 UNION VALUES(2) ORDER BY 1; END`,
	} {
		query(q)
		exec(c, `DROP TRIGGER IF EXISTS g`)
		exec(m, `DROP TRIGGER IF EXISTS g`)
	}
	query(`VALUES(?),(?) EXCEPT SELECT 1 ORDER BY column1`, 1, 2)
	query(`VALUES(?) UNION SELECT ? ORDER BY column1`, 1, 2)
	if bad > 0 {
		t.Errorf("%d differences", bad)
	}
}
