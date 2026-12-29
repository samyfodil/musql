package compat

import (
	"fmt"
	"testing"
)

// TestViewSchema815: a view stored in main or an attached database pins every
// table its body names to that database, subqueries included (sqlite3FixSelect
// from sqlite3CreateView), so a TEMP table of the same name is not read. A TEMP
// view still resolves TEMP first. #815.
func TestViewSchema815(t *testing.T) {
	base := []string{
		`CREATE TABLE x(v INTEGER)`, `CREATE TABLE t(a)`, `CREATE TABLE log(n)`,
		`INSERT INTO x VALUES(1),(2)`, `INSERT INTO t VALUES(1),(5)`,
	}
	shadow := []string{`CREATE TEMP TABLE x(v TEXT)`, `INSERT INTO temp.x VALUES(8),(9),(10)`}
	views := []string{
		`SELECT (SELECT count(*) FROM x) AS n`,
		`SELECT 1 AS n WHERE EXISTS(SELECT 1 FROM x WHERE v=8)`,
		`SELECT count(*) AS n FROM t WHERE a IN (SELECT v FROM x)`,
		`SELECT a, (SELECT count(*) FROM x WHERE x.v <= t.a) AS n FROM t`,
		`SELECT a FROM t WHERE NOT EXISTS(SELECT 1 FROM x WHERE x.v = t.a)`,
		`WITH c AS (SELECT v FROM x) SELECT count(*) AS n FROM c`,
		`WITH c AS (SELECT (SELECT count(*) FROM x) AS k) SELECT k FROM c`,
		`WITH x AS (SELECT 100 AS v) SELECT (SELECT v FROM x) AS n`,
		`SELECT count(*) AS n FROM t JOIN x ON x.v IN (SELECT v FROM x)`,
		`SELECT * FROM (SELECT (SELECT max(v) FROM x) AS m)`,
		`SELECT (SELECT count(*) FROM x) AS n UNION ALL SELECT 0`,
		`SELECT a FROM t ORDER BY (SELECT count(*) FROM x WHERE v < a) DESC, a`,
		`SELECT a, (SELECT group_concat(v) FROM x) AS g FROM t GROUP BY a HAVING (SELECT count(*) FROM x) = 2`,
		`SELECT a, sum(a) OVER (ORDER BY a ROWS (SELECT count(*) FROM x) PRECEDING) AS s FROM t`,
		`SELECT a FROM t LIMIT (SELECT count(*) FROM x) - 1`,
		`SELECT count(*) AS n FROM json_each('[1,2,3]')`,
		`SELECT typeof(v) AS ty FROM x`,
	}
	read := []string{`SELECT * FROM v`, `SELECT * FROM main.v`, `PRAGMA table_info(v)`}
	for i, body := range views {
		for _, kind := range []string{"VIEW", "TEMP VIEW"} {
			create := `CREATE ` + kind + ` v AS ` + body
			name := kind + "/" + body
			after := concat(base, []string{create}, shadow, read)
			before := concat(base, shadow, []string{create}, read)
			t.Run(fmt.Sprintf("%s/%d", kind, i), func(t *testing.T) {
				withAndWithoutJIT(t, func(t *testing.T) {
					differ(t, "815/after/"+name, after)
					if kind == "VIEW" {
						differ(t, "815/before/"+name, before)
					}
				})
			})
		}
	}
}

// TestViewSchema815Edges: a nested view, a view in an attached database, names
// only TEMP holds, and a view's INSTEAD OF trigger, whose NEW row takes the
// view's column affinity.
func TestViewSchema815Edges(t *testing.T) {
	base := []string{
		`CREATE TABLE x(v INTEGER)`, `CREATE TABLE t(a)`, `CREATE TABLE log(n)`,
		`INSERT INTO x VALUES(1),(2)`, `INSERT INTO t VALUES(1),(5)`,
	}
	shadow := []string{`CREATE TEMP TABLE x(v TEXT)`, `INSERT INTO temp.x VALUES(8),(9),(10)`}
	cases := map[string][]string{
		"nested": concat(base, []string{
			`CREATE VIEW vb AS SELECT v FROM x`,
			`CREATE VIEW v AS SELECT (SELECT count(*) FROM vb) AS n, (SELECT sum(v) FROM vb) AS s`,
			`CREATE TEMP VIEW vb AS SELECT 99 AS v`,
		}, shadow, []string{`SELECT * FROM v`, `SELECT * FROM vb`, `SELECT * FROM main.vb`}),
		"attached": concat(base, shadow, []string{
			`ATTACH ':memory:' AS aux`,
			`CREATE TABLE aux.x(v)`, `INSERT INTO aux.x VALUES(50),(60)`,
			`CREATE VIEW aux.av AS SELECT (SELECT count(*) FROM x) AS n, (SELECT sum(v) FROM x) AS s, (SELECT 1 WHERE EXISTS(SELECT 1 FROM x WHERE v=8)) AS e`,
			`SELECT * FROM av`, `SELECT * FROM aux.av`,
		}),
		"temp-only-from": concat(base, []string{
			`CREATE TEMP TABLE y(v)`, `INSERT INTO y VALUES(1)`,
			`CREATE VIEW vy AS SELECT * FROM y`, `SELECT * FROM vy`,
		}),
		"temp-only-subquery": concat(base, []string{
			`CREATE TEMP TABLE y(v)`, `INSERT INTO y VALUES(1)`,
			`CREATE VIEW vy AS SELECT (SELECT count(*) FROM y) AS n`, `SELECT * FROM vy`,
		}),
		"temp-only-exists": concat(base, []string{
			`CREATE TEMP TABLE y(v)`, `INSERT INTO y VALUES(1)`,
			`CREATE VIEW vy AS SELECT a FROM t WHERE EXISTS(SELECT 1 FROM y)`, `SELECT * FROM vy`,
		}),
		"temp-qualified": concat(base, shadow, []string{
			`CREATE VIEW vq AS SELECT (SELECT count(*) FROM temp.x) AS n`, `SELECT * FROM vq`,
		}),
		"instead-of": concat(base, []string{
			`CREATE VIEW vi AS SELECT v FROM x`,
			`CREATE TRIGGER ti INSTEAD OF INSERT ON vi BEGIN INSERT INTO log VALUES(typeof(new.v)); END`,
		}, shadow, []string{`INSERT INTO vi VALUES('5')`, `SELECT * FROM log`, `SELECT * FROM vi`}),
		"instead-of-update": concat(base, []string{
			`CREATE VIEW vi AS SELECT a, (SELECT count(*) FROM x) AS n FROM t`,
			`CREATE TRIGGER ti INSTEAD OF UPDATE ON vi BEGIN INSERT INTO log VALUES(old.n || ':' || new.n); END`,
		}, shadow, []string{`UPDATE vi SET a=a+1 WHERE n=2`, `SELECT * FROM log`}),
	}
	for name, stmts := range cases {
		t.Run(name, func(t *testing.T) {
			withAndWithoutJIT(t, func(t *testing.T) {
				differ(t, "815/"+name, stmts)
			})
		})
	}
}
