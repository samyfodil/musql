package compat

import (
	"fmt"
	"testing"
)

// TestTriggerSchemaTable816: a trigger body reads the schema tables as C does.
// A main trigger's sqlite_master and sqlite_schema are main's catalog and its
// sqlite_temp_master is "no such table: main.sqlite_temp_master" (the body is
// pinned to main); a TEMP trigger reads TEMP's catalog through either temp
// spelling. Each firing sees the schema as it stands then. #816.
func TestTriggerSchemaTable816(t *testing.T) {
	base := []string{
		`CREATE TABLE t(a)`, `CREATE TABLE log(n)`, `CREATE TABLE x(v)`, `CREATE INDEX xi ON x(v)`,
		`CREATE TEMP TABLE tt(q)`, `CREATE TEMP VIEW tv AS SELECT 1`,
	}
	bodies := []string{
		`INSERT INTO log SELECT count(*) FROM sqlite_master`,
		`INSERT INTO log SELECT count(*) FROM sqlite_schema`,
		`INSERT INTO log SELECT count(*) FROM sqlite_temp_master`,
		`INSERT INTO log SELECT count(*) FROM sqlite_temp_schema`,
		`INSERT INTO log SELECT count(*) FROM main.sqlite_master`,
		`INSERT INTO log SELECT count(*) FROM temp.sqlite_master`,
		`INSERT INTO log SELECT count(*) FROM temp.sqlite_schema`,
		`INSERT INTO log SELECT name FROM sqlite_master WHERE type='index'`,
		`INSERT INTO log SELECT name FROM sqlite_temp_master ORDER BY name`,
		`INSERT INTO log VALUES((SELECT count(*) FROM sqlite_master))`,
		`INSERT INTO log VALUES((SELECT count(*) FROM sqlite_temp_master))`,
		`INSERT INTO log SELECT 1 WHERE EXISTS(SELECT 1 FROM sqlite_schema WHERE name='x')`,
		`INSERT INTO log SELECT count(*) FROM sqlite_master m JOIN sqlite_master m2 ON m.tbl_name = m2.name`,
		`INSERT INTO log SELECT count(*) FROM x WHERE v IN (SELECT name FROM sqlite_master)`,
		`UPDATE log SET n=(SELECT count(*) FROM sqlite_schema)`,
		`DELETE FROM log WHERE n < (SELECT count(*) FROM sqlite_master)`,
		`SELECT RAISE(ABORT,'has xi') FROM sqlite_master WHERE name='xi'`,
	}
	triggers := map[string]string{
		"main": `CREATE TRIGGER tr AFTER INSERT ON t BEGIN %s; END`,
		"temp": `CREATE TEMP TRIGGER tr AFTER INSERT ON t BEGIN %s; END`,
	}
	fire := []string{`INSERT INTO t VALUES(1)`, `SELECT * FROM log`}
	for _, kind := range []string{"main", "temp"} {
		for i, body := range bodies {
			stmts := concat(base, []string{`INSERT INTO log VALUES(-1)`, fmt.Sprintf(triggers[kind], body)}, fire,
				[]string{`CREATE TABLE z(q)`, `CREATE TEMP TABLE tz(q)`}, fire)
			t.Run(fmt.Sprintf("%s/%d", kind, i), func(t *testing.T) {
				withAndWithoutJIT(t, func(t *testing.T) {
					differ(t, "816/"+kind+"/"+body, stmts)
				})
			})
		}
	}
}

// TestTriggerSchemaTable816Edges: a WHEN clause over the catalog, and a trigger
// in an attached database, which reads that database's own catalog.
func TestTriggerSchemaTable816Edges(t *testing.T) {
	base := []string{
		`CREATE TABLE t(a)`, `CREATE TABLE log(n)`, `CREATE TABLE x(v)`,
		`CREATE TEMP TABLE tt(q)`,
	}
	cases := map[string][]string{
		"when": concat(base, []string{
			`CREATE TRIGGER tr AFTER INSERT ON t WHEN (SELECT count(*) FROM sqlite_master) > 3 BEGIN INSERT INTO log VALUES(new.a); END`,
			`INSERT INTO t VALUES(1)`, `CREATE TABLE z(q)`, `INSERT INTO t VALUES(2)`, `SELECT * FROM log`,
		}),
		"when-temp": concat(base, []string{
			`CREATE TEMP TRIGGER tr AFTER INSERT ON t WHEN (SELECT count(*) FROM sqlite_temp_master) > 2 BEGIN INSERT INTO log VALUES(new.a); END`,
			`INSERT INTO t VALUES(1)`, `CREATE TEMP TABLE tz(q)`, `INSERT INTO t VALUES(2)`, `SELECT * FROM log`,
		}),
		"attached": concat(base, []string{
			`ATTACH ':memory:' AS aux`,
			`CREATE TABLE aux.t(a)`, `CREATE TABLE aux.log(n)`, `CREATE TABLE aux.y(q)`, `CREATE INDEX aux.yi ON y(q)`,
			`CREATE TRIGGER aux.tr AFTER INSERT ON aux.t BEGIN INSERT INTO log SELECT count(*) FROM sqlite_master; INSERT INTO log SELECT count(*) FROM sqlite_schema; INSERT INTO log SELECT name FROM sqlite_master WHERE type='index'; END`,
			`INSERT INTO aux.t VALUES(1)`, `SELECT * FROM aux.log`, `SELECT * FROM main.log`,
		}),
		"attached-temp-catalog": concat(base, []string{
			`ATTACH ':memory:' AS aux`,
			`CREATE TABLE aux.t(a)`, `CREATE TABLE aux.log(n)`,
			`CREATE TRIGGER aux.tr AFTER INSERT ON aux.t BEGIN INSERT INTO log SELECT count(*) FROM sqlite_temp_master; END`,
			`INSERT INTO aux.t VALUES(1)`, `SELECT * FROM aux.log`,
		}),
	}
	for name, stmts := range cases {
		t.Run(name, func(t *testing.T) {
			withAndWithoutJIT(t, func(t *testing.T) {
				differ(t, "816/"+name, stmts)
			})
		})
	}
}
