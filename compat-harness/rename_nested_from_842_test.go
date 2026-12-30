package compat

import (
	"strings"
	"testing"
)

// nested842Setup: t's columns are read through a parenthesized join with u,
// x is a table beside it, t2 joins t by USING, ev fires the triggers.
var nested842Setup = []string{
	`CREATE TABLE t(v,w)`, `CREATE TABLE u(a)`, `CREATE TABLE x(b,c)`, `CREATE TABLE log(z)`,
	`CREATE TABLE t2(v,q)`, `CREATE TABLE y(e)`, `CREATE TABLE ev(k)`,
	`INSERT INTO t VALUES(1,2)`, `INSERT INTO u VALUES(1)`, `INSERT INTO x VALUES(1,3)`,
	`INSERT INTO t2 VALUES(1,4)`, `INSERT INTO y VALUES(5)`,
}

var nested842Alters = []string{
	`ALTER TABLE u RENAME COLUMN a TO a2`,
	`ALTER TABLE x RENAME COLUMN b TO b2`,
	`ALTER TABLE x RENAME TO x2`,
	`ALTER TABLE t RENAME COLUMN w TO w2`,
	`ALTER TABLE x DROP COLUMN c`,
}

// nested842Case is a SELECT a trigger and a view read (a DML body, when dml, a
// trigger alone), and whether its TEMP twins run too.
type nested842Case struct {
	name string
	body string
	dml  bool
	temp bool
}

// nested842Served: C re-parses every stored trigger and view in rename mode
// before (and after) ALTER TABLE RENAME and DROP COLUMN, and there a
// parenthesized join it nests (aliased, or not leading the FROM) exposes its
// members' columns only through its alias or as USING columns.
var nested842Served = []nested842Case{
	// Nested: nothing reaches a member by a bare name or its table's name.
	{"bare", `SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)`, false, true},
	{"member-qualified", `SELECT t.w FROM x JOIN (u JOIN t ON u.a=t.v)`, false, true},
	{"comma", `SELECT w FROM x, (u JOIN t ON u.a=t.v)`, false, false},
	{"where", `SELECT b FROM x JOIN (u JOIN t ON u.a=t.v) WHERE w>0`, false, false},
	{"group-by", `SELECT w FROM x JOIN (u JOIN t ON u.a=t.v) GROUP BY w`, false, false},
	{"twice-nested", `SELECT w FROM x JOIN (y JOIN (u JOIN t ON u.a=t.v))`, false, false},
	{"outward-on-member", `SELECT b FROM x JOIN (u JOIN t) ON x.b=t.v`, false, false},
	{"scalar-subquery", `SELECT (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v))`, false, false},
	{"insert-select", `INSERT INTO log SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)`, true, true},
	{"member-star", `SELECT t.* FROM x JOIN (u JOIN t ON u.a=t.v)`, false, false},
	{"where-in-subquery", `SELECT b FROM x WHERE b IN (SELECT w FROM y JOIN (u JOIN t ON u.a=t.v))`, false, true},
	{"correlated-exists", `SELECT b FROM x WHERE EXISTS (SELECT 1 FROM y JOIN (u JOIN t ON u.a=t.v) WHERE w=x.b)`, false, false},
	{"using-other", `SELECT q FROM x JOIN (t JOIN t2 USING(v))`, false, false},
	// The group's alias reaches its columns, by bare name.
	{"group-alias", `SELECT j.w FROM x JOIN (u JOIN t ON u.a=t.v) AS j`, false, true},
	{"group-alias-join-column", `SELECT j.v FROM x JOIN (u JOIN t ON u.a=t.v) AS j`, false, false},
	{"group-alias-twice-nested", `SELECT j.w FROM x JOIN (y JOIN (u JOIN t ON t.v>0)) AS j`, false, false},
	{"group-alias-insert", `INSERT INTO log SELECT j.w FROM x JOIN (u JOIN t ON u.a=t.v) AS j`, true, false},
	{"group-alias-outward-on", `SELECT b FROM x JOIN (u JOIN t) AS j ON x.b=j.v`, false, false},
	// A trigger only: as a view, the SELECT after the ALTER reports "no such
	// table: main.j" where C reports "no such table: j", outside renaming.
	{"group-alias-star", `SELECT j.* FROM x JOIN (u JOIN t ON u.a=t.v) AS j`, true, false},
	{"group-alias-rowid", `SELECT j.rowid FROM x JOIN (u JOIN t ON u.a=t.v) AS j`, false, false},
	{"group-alias-correlated", `SELECT b FROM x WHERE EXISTS (SELECT 1 FROM y JOIN (u JOIN t ON u.a=t.v) AS j WHERE j.w=x.b)`, false, true},
	// A member's own ON is the nested subquery's: its members are seen there.
	{"inner-on-bare", `SELECT b FROM x JOIN (u JOIN t ON a=v)`, false, false},
	{"inner-on-three", `SELECT j.q FROM x JOIN (u JOIN t ON u.a=t.v JOIN t2 ON t2.v=t.v) AS j`, false, false},
	// A USING column is exposed bare.
	{"using", `SELECT v FROM x JOIN (t JOIN t2 USING(v))`, false, false},
	// Only the table beside the group, or every column through "*".
	{"beside", `SELECT b FROM x JOIN (u JOIN t ON u.a=t.v)`, false, true},
	{"star", `SELECT * FROM x JOIN (u JOIN t ON u.a=t.v)`, false, false},
	{"rowid", `SELECT rowid FROM x JOIN (u JOIN t ON u.a=t.v)`, false, false},
	// A leading, unaliased group is spliced flat: its members are ordinary.
	{"leading", `SELECT w FROM (u JOIN t ON u.a=t.v) JOIN x`, false, true},
	{"leading-qualified", `SELECT t.w FROM (u JOIN t ON u.a=t.v) JOIN x`, false, false},
	{"leading-insert", `INSERT INTO log SELECT t.w FROM (u JOIN t ON u.a=t.v) JOIN x`, true, false},
	{"leading-inner", `SELECT w FROM x JOIN ((u JOIN t ON u.a=t.v) JOIN y)`, false, false},
	{"one-table", `SELECT w FROM x JOIN (t)`, false, false},
	// A leading group with an alias is nested.
	{"leading-aliased", `SELECT w FROM (u JOIN t ON u.a=t.v) AS j JOIN x`, false, true},
	{"leading-aliased-group", `SELECT j.v FROM (u JOIN t ON u.a=t.v) AS j JOIN x`, false, false},
	// NEW is still the trigger's.
	{"new", `SELECT new.k FROM x JOIN (u JOIN t ON u.a=t.v)`, true, false},
}

// nested842Declined are shapes this engine still declines under some ALTER:
// a subquery whose enclosing names the nested-FROM port does not know reads a
// name a group hides (C errors), and a RENAME COLUMN of a column named in the
// ON of a group nested in another (C renames it).
var nested842Declined = []struct {
	tc     nested842Case
	alters []string
}{
	{nested842Case{"update-where-subquery", `UPDATE log SET z=1 WHERE z IN (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v))`, true, false}, nested842Alters},
	{nested842Case{"cte-body", `INSERT INTO log WITH c AS (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)) SELECT * FROM c`, true, false}, nested842Alters},
	{nested842Case{"inner-on-twice-nested", `SELECT j.w FROM x JOIN (y JOIN (u JOIN t ON u.a=t.v)) AS j`, false, false}, nested842Alters[:1]},
}

func nested842DDL(kind string, tc nested842Case) string {
	switch kind {
	case "trigger":
		return `CREATE TRIGGER tr AFTER INSERT ON ev BEGIN ` + tc.body + `; END`
	case "temp-trigger":
		return `CREATE TEMP TRIGGER tr AFTER INSERT ON ev BEGIN ` + tc.body + `; END`
	case "view":
		return `CREATE VIEW vw AS ` + tc.body
	}
	return `CREATE TEMP VIEW vw AS ` + tc.body
}

func nested842Kinds(tc nested842Case) []string {
	kinds := []string{"trigger"}
	if !tc.dml {
		kinds = append(kinds, "view")
	}
	if tc.temp {
		kinds = append(kinds, "temp-trigger")
		if !tc.dml {
			kinds = append(kinds, "temp-view")
		}
	}
	return kinds
}

// nested842Stmts is the setup, the object, the ALTER, both schemas, and the
// object run afterwards.
func nested842Stmts(ddl []string, alter string) []string {
	stmts := append(append(append([]string{}, nested842Setup...), ddl...), alter,
		`SELECT name, sql FROM sqlite_schema ORDER BY name`,
		`SELECT name, sql FROM sqlite_temp_schema ORDER BY name`,
		`INSERT INTO ev VALUES(1)`,
		`SELECT z FROM log ORDER BY rowid`)
	for _, s := range ddl {
		for _, v := range []string{"vw", "vw1", "vw2"} {
			if strings.Contains(s, " VIEW "+v+" ") {
				stmts = append(stmts, `SELECT * FROM `+v)
			}
		}
	}
	return stmts
}

func runNested842(t *testing.T, name string, ddl []string, alter string) {
	t.Run(name, func(t *testing.T) {
		stmts := nested842Stmts(ddl, alter)
		differ(t, "nested842-"+name, stmts)
		withAndWithoutJIT(t, func(t *testing.T) {
			c, m := rename798Pair(t)
			want, got := rename798Run(c, stmts), rename798Run(m, stmts)
			for i := range stmts {
				if want[i] != got[i] {
					t.Errorf("%s\n  cgo:   %s\n  musql: %s", stmts[i], want[i], got[i])
				}
			}
		})
	})
}

// TestRenameThroughNestedFrom842 is #842: a stored trigger or view reading a
// column through a parenthesized join C nests fails every ALTER TABLE RENAME
// and DROP COLUMN, with C's error, where it used to commit; one C resolves
// still goes through.
func TestRenameThroughNestedFrom842(t *testing.T) {
	for _, tc := range nested842Served {
		for _, kind := range nested842Kinds(tc) {
			for ai, alter := range nested842Alters {
				runNested842(t, tc.name+"/"+kind+"/"+strings.Fields(alter)[2]+string(rune('0'+ai)), []string{nested842DDL(kind, tc)}, alter)
			}
		}
	}
}

// TestRenameThroughNestedFrom842Order: the first object C's re-parse rejects,
// main before temp, is the one reported, whatever the others hold.
func TestRenameThroughNestedFrom842Order(t *testing.T) {
	bad := `SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)`
	good := `SELECT j.w FROM x JOIN (u JOIN t ON u.a=t.v) AS j`
	for name, ddl := range map[string][]string{
		"good-then-bad":   {`CREATE VIEW vw1 AS ` + good, `CREATE VIEW vw2 AS ` + bad},
		"bad-then-bad":    {`CREATE VIEW vw1 AS SELECT t.w FROM x JOIN (u JOIN t ON u.a=t.v)`, `CREATE VIEW vw2 AS ` + bad},
		"temp-then-main":  {`CREATE TEMP VIEW vw1 AS ` + bad, `CREATE VIEW vw2 AS ` + bad},
		"trigger-view":    {`CREATE TRIGGER tr AFTER INSERT ON ev BEGIN ` + bad + `; END`, `CREATE VIEW vw2 AS SELECT t.w FROM x JOIN (u JOIN t ON u.a=t.v)`},
		"view-trigger":    {`CREATE VIEW vw2 AS SELECT t.w FROM x JOIN (u JOIN t ON u.a=t.v)`, `CREATE TRIGGER tr AFTER INSERT ON ev BEGIN ` + bad + `; END`},
		"unrelated-table": {`CREATE TABLE z9(k)`, `CREATE VIEW vw2 AS ` + bad},
		// A view another object reads is expanded as it always is.
		"view-of-view": {`CREATE VIEW vw1 AS SELECT 1 AS w`, `CREATE VIEW vw2 AS SELECT * FROM vw1`, `DROP VIEW vw1`, `CREATE VIEW vw1 AS ` + bad},
	} {
		for ai, alter := range nested842Alters {
			runNested842(t, name+"/"+string(rune('0'+ai)), ddl, alter)
		}
	}
}

// TestRenameThroughNestedFrom842Declined: what is still declined changes
// nothing.
func TestRenameThroughNestedFrom842Declined(t *testing.T) {
	for _, d := range nested842Declined {
		tc := d.tc
		for _, alter := range d.alters {
			t.Run(tc.name+"/"+alter, func(t *testing.T) {
				withAndWithoutJIT(t, func(t *testing.T) {
					_, m := rename798Pair(t)
					before := append(append([]string{}, nested842Setup...), nested842DDL("trigger", tc))
					rename798Run(m, before)
					schema := `SELECT name, sql FROM sqlite_schema ORDER BY name`
					want := boundRows(m, schema)
					got := rename798Run(m, []string{alter, schema})
					if !strings.Contains(got[0], "unsupported") {
						t.Fatalf("%s: want a decline, got %q", alter, got[0])
					}
					if got[1] != want {
						t.Errorf("schema changed by a declined ALTER\n  before: %s\n  after:  %s", want, got[1])
					}
				})
			})
		}
	}
}
