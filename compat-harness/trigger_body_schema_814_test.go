package compat

import (
	"fmt"
	"testing"
)

// TestTriggerBodySchema814: a trigger stored in main pins every table its body
// names to main (sqlite3FixTriggerStep at CREATE and at every schema load), so
// a TEMP table of the same name is neither written nor read. A TEMP trigger's
// body still resolves TEMP first. #814.
func TestTriggerBodySchema814(t *testing.T) {
	base := []string{
		`CREATE TABLE t(a)`, `CREATE TABLE x(v)`, `CREATE TABLE log(n)`,
		`CREATE TABLE u(k PRIMARY KEY, c)`,
		`INSERT INTO x VALUES(1),(2)`, `INSERT INTO log VALUES(0)`, `INSERT INTO u VALUES(7,0)`,
	}
	shadow := []string{
		`CREATE TEMP TABLE x(v)`, `INSERT INTO temp.x VALUES(8),(9),(10)`,
		`CREATE TEMP TABLE u(k PRIMARY KEY, c)`, `INSERT INTO temp.u VALUES(7,50)`,
	}
	read := []string{
		`SELECT * FROM main.x`, `SELECT * FROM temp.x`, `SELECT * FROM log`,
		`SELECT * FROM main.u`, `SELECT * FROM temp.u`,
	}
	bodies := []string{
		`INSERT INTO x VALUES(new.a)`,
		`UPDATE x SET v=v+100`,
		`DELETE FROM x`,
		`DELETE FROM x WHERE v=1`,
		`INSERT INTO log SELECT count(*) FROM x`,
		`INSERT INTO log SELECT sum(v) FROM x`,
		`INSERT INTO log VALUES((SELECT count(*) FROM x))`,
		`INSERT INTO log SELECT new.a WHERE EXISTS(SELECT 1 FROM x WHERE v=8)`,
		`INSERT INTO log SELECT new.a WHERE 1 IN (SELECT v FROM x)`,
		`INSERT INTO log SELECT count(*) FROM t JOIN x ON x.v<=t.a`,
		`INSERT INTO log SELECT count(*) FROM t LEFT JOIN x ON x.v IN (SELECT v FROM x)`,
		`INSERT INTO log SELECT count(*) FROM (SELECT v FROM x)`,
		`INSERT INTO log WITH c AS (SELECT v FROM x) SELECT count(*) FROM c`,
		`INSERT INTO log WITH x AS (SELECT 100 AS v) SELECT v FROM x`,
		`INSERT INTO log WITH c AS (SELECT v FROM x) SELECT (SELECT count(*) FROM c) + (SELECT count(*) FROM x)`,
		`INSERT INTO log SELECT v FROM x UNION ALL SELECT -v FROM x`,
		`INSERT INTO log SELECT count(*) FROM x AS x1, x AS x2`,
		`INSERT INTO log SELECT (SELECT count(*) FROM x WHERE x.v > l.n) FROM log AS l`,
		`INSERT INTO log SELECT count(*) FROM main.x`,
		`INSERT INTO log SELECT value FROM json_each('[5,6]')`,
		`INSERT INTO log SELECT 1 LIMIT (SELECT count(*) FROM x)`,
		`UPDATE log SET n=(SELECT count(*) FROM x)`,
		`UPDATE log SET n=n+1 WHERE EXISTS(SELECT 1 FROM x WHERE v=9)`,
		`DELETE FROM log WHERE (SELECT count(*) FROM x)=2`,
		`UPDATE log SET n=x.v FROM x WHERE x.v=(SELECT max(v) FROM x)`,
		`UPDATE x SET v=v+100 WHERE v IN (SELECT v FROM x WHERE v>1)`,
		`SELECT RAISE(ABORT,'temp read') WHERE (SELECT count(*) FROM x)=3`,
		`SELECT RAISE(ABORT,'temp read') FROM x WHERE v=8`,
		`INSERT INTO u VALUES(new.a, 1) ON CONFLICT(k) DO UPDATE SET c=c+(SELECT count(*) FROM x)`,
		`INSERT INTO u VALUES(new.a, 1) ON CONFLICT(k) DO UPDATE SET c=c+1 WHERE EXISTS(SELECT 1 FROM x WHERE v=1)`,
		`INSERT INTO u SELECT v, 3 FROM x WHERE 1 ON CONFLICT(k) DO NOTHING`,
		`INSERT INTO x SELECT v+20 FROM x`,
	}
	triggers := map[string]string{
		"main":   `CREATE TRIGGER tr AFTER INSERT ON t BEGIN %s; END`,
		"before": `CREATE TRIGGER tr BEFORE INSERT ON t BEGIN %s; END`,
		"temp":   `CREATE TEMP TRIGGER tr AFTER INSERT ON t BEGIN %s; END`,
	}
	fire := append([]string{`INSERT INTO t VALUES(7)`}, read...)
	for _, kind := range []string{"main", "before", "temp"} {
		for i, body := range bodies {
			trig := fmt.Sprintf(triggers[kind], body)
			// The TEMP table created after the trigger and, for a main one,
			// before it.
			after := concat(base, []string{trig}, shadow, fire, fire)
			before := concat(base, shadow, []string{trig}, fire)
			t.Run(fmt.Sprintf("%s/%d", kind, i), func(t *testing.T) {
				withAndWithoutJIT(t, func(t *testing.T) {
					differ(t, "814/"+kind+"/after/"+body, after)
					if kind == "main" {
						differ(t, "814/"+kind+"/before/"+body, before)
					}
				})
			})
		}
	}
}

// TestTriggerBodySchema814Edges: the WHEN clause, names only TEMP holds, an
// explicit temp qualifier, an attached database's trigger, views named in a
// body and a view's INSTEAD OF trigger.
func TestTriggerBodySchema814Edges(t *testing.T) {
	base := []string{
		`CREATE TABLE t(a)`, `CREATE TABLE x(v)`, `CREATE TABLE log(n)`,
		`INSERT INTO x VALUES(1),(2)`,
	}
	shadow := []string{`CREATE TEMP TABLE x(v)`, `INSERT INTO temp.x VALUES(8),(9),(10)`}
	read := []string{`SELECT * FROM main.x`, `SELECT * FROM temp.x`, `SELECT * FROM log`}
	cases := map[string][]string{
		"when": concat(base, []string{
			`CREATE TRIGGER tr AFTER INSERT ON t WHEN (SELECT count(*) FROM x)=2 BEGIN INSERT INTO log VALUES(new.a); END`,
		}, shadow, []string{`INSERT INTO t VALUES(7)`}, read),
		"when-temp": concat(base, []string{
			`CREATE TEMP TRIGGER tr AFTER INSERT ON t WHEN (SELECT count(*) FROM x)=2 BEGIN INSERT INTO log VALUES(new.a); END`,
		}, shadow, []string{`INSERT INTO t VALUES(7)`}, read),
		"temp-only-target": concat(base, []string{
			`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO y VALUES(new.a); END`,
			`CREATE TEMP TABLE y(v)`, `INSERT INTO t VALUES(7)`, `SELECT * FROM t`, `SELECT * FROM y`,
		}),
		"temp-only-from": concat(base, []string{
			`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT count(*) FROM y; END`,
			`CREATE TEMP TABLE y(v)`, `INSERT INTO t VALUES(7)`, `SELECT * FROM t`, `SELECT * FROM log`,
		}),
		"temp-only-subquery": concat(base, []string{
			`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log VALUES((SELECT count(*) FROM y)); END`,
			`CREATE TEMP TABLE y(v)`, `INSERT INTO t VALUES(7)`, `SELECT * FROM t`, `SELECT * FROM log`,
		}),
		"temp-only-exists": concat(base, []string{
			`CREATE TRIGGER tr AFTER INSERT ON t BEGIN UPDATE log SET n=1 WHERE EXISTS(SELECT 1 FROM y); END`,
			`CREATE TEMP TABLE y(v)`, `INSERT INTO t VALUES(7)`, `SELECT * FROM t`, `SELECT * FROM log`,
		}),
		"temp-only-when": concat(base, []string{
			`CREATE TRIGGER tr AFTER INSERT ON t WHEN (SELECT count(*) FROM y)=0 BEGIN INSERT INTO log VALUES(1); END`,
			`CREATE TEMP TABLE y(v)`, `INSERT INTO t VALUES(7)`, `SELECT * FROM t`, `SELECT * FROM log`,
		}),
		"temp-catalog": concat(base, shadow, []string{
			`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT count(*) FROM sqlite_temp_master; END`,
			`INSERT INTO t VALUES(7)`,
		}, read),
		"temp-qualified": concat(base, shadow, []string{
			`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT count(*) FROM temp.x; END`,
			`CREATE TRIGGER tr2 AFTER INSERT ON t BEGIN INSERT INTO log VALUES((SELECT count(*) FROM temp.x)); END`,
			`CREATE TRIGGER tr3 AFTER INSERT ON t BEGIN INSERT INTO temp.x VALUES(1); END`,
			`INSERT INTO t VALUES(7)`,
		}, read),
		"attached": concat(base, shadow, []string{
			`ATTACH ':memory:' AS aux`,
			`CREATE TABLE aux.t(a)`, `CREATE TABLE aux.x(v)`, `CREATE TABLE aux.log(n)`,
			`INSERT INTO aux.x VALUES(50)`,
			`CREATE TRIGGER aux.tr AFTER INSERT ON aux.t BEGIN INSERT INTO x VALUES(new.a); INSERT INTO log SELECT count(*) FROM x; UPDATE log SET n=n+(SELECT sum(v) FROM x); END`,
			`INSERT INTO aux.t VALUES(7)`,
			`SELECT * FROM aux.x`, `SELECT * FROM aux.log`,
		}, read),
		"attached-main-only": concat(base, []string{
			`ATTACH ':memory:' AS aux`,
			`CREATE TABLE aux.t(a)`, `CREATE TABLE aux.x(v)`,
			`CREATE TRIGGER aux.tr AFTER INSERT ON aux.t BEGIN INSERT INTO log VALUES(new.a); END`,
			`INSERT INTO aux.t VALUES(7)`, `SELECT * FROM aux.t`,
		}, read),
		"view-in-body": concat(base, []string{
			`CREATE VIEW vx AS SELECT v FROM x`,
			`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT count(*) FROM vx; END`,
			`CREATE TEMP VIEW vx AS SELECT 99 AS v`,
		}, shadow, []string{`INSERT INTO t VALUES(7)`}, read),
		"view-target": concat(base, []string{
			`CREATE VIEW w AS SELECT 1 AS a`,
			`CREATE TRIGGER wtr INSTEAD OF INSERT ON w BEGIN INSERT INTO log VALUES(new.a); END`,
			`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO w VALUES(new.a); END`,
			`CREATE TEMP TABLE w(a)`, `INSERT INTO t VALUES(7)`, `SELECT * FROM temp.w`,
		}, read),
		"instead-of": concat(base, []string{
			`CREATE VIEW vv AS SELECT a FROM t`,
			`CREATE TRIGGER tv INSTEAD OF INSERT ON vv BEGIN INSERT INTO x VALUES(new.a); INSERT INTO log SELECT count(*) FROM x; DELETE FROM x WHERE v=1; END`,
		}, shadow, []string{`INSERT INTO vv VALUES(5)`}, read),
		"instead-of-update": concat(base, []string{
			`INSERT INTO t VALUES(3)`,
			`CREATE VIEW vv AS SELECT a FROM t`,
			`CREATE TRIGGER tv INSTEAD OF UPDATE ON vv BEGIN UPDATE x SET v=v+new.a; INSERT INTO log SELECT sum(v) FROM x; END`,
		}, shadow, []string{`UPDATE vv SET a=4`}, read),
		"delete-trigger": concat(base, []string{
			`INSERT INTO t VALUES(1),(9)`,
			`CREATE TRIGGER tr AFTER DELETE ON t BEGIN DELETE FROM x WHERE v=old.a; INSERT INTO log SELECT count(*) FROM x; END`,
		}, shadow, []string{`DELETE FROM t`}, read),
		"update-trigger": concat(base, []string{
			`INSERT INTO t VALUES(1)`,
			`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN UPDATE x SET v=new.a WHERE v=old.a; INSERT INTO log SELECT max(v) FROM x; END`,
		}, shadow, []string{`UPDATE t SET a=40`}, read),
		"nested": concat(base, []string{
			`CREATE TABLE y(v)`,
			`CREATE TRIGGER tx AFTER INSERT ON x BEGIN INSERT INTO y VALUES(new.v); END`,
			`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO x VALUES(new.a); END`,
			`CREATE TEMP TABLE y(v)`,
		}, shadow, []string{`INSERT INTO t VALUES(7)`, `SELECT * FROM main.y`, `SELECT * FROM temp.y`}, read),
	}
	for name, stmts := range cases {
		t.Run(name, func(t *testing.T) {
			withAndWithoutJIT(t, func(t *testing.T) {
				differ(t, "814/"+name, stmts)
			})
		})
	}
}
