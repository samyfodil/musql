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
// a USING inside a group in an UPDATE step's FROM; an unused CTE whose body
// fails to resolve beside another body renaming the column (where C's walk
// stops is not modelled); and with full_column_names on and
// short_column_names off, a "*" over an unaliased group, or a quoted name a
// "*" gave a group's column ("j.t.w").
var nested842Declined = []struct {
	name   string
	pre    []string
	ddl    string
	alters []string
}{
	{"update-from-using", nil, nested842Trig(`UPDATE log SET z=1 FROM y JOIN (t JOIN t2 USING(v))`), nested842UsingAlters[:2]},
	{"cte-unused-beside", nil, nested842Trig(`INSERT INTO log WITH cc AS (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)), dd AS (SELECT w FROM t) SELECT 1`), nested842Alters[3:4]},
	{"long-names-star-unaliased", nested842ShortOff, nested842View(`SELECT * FROM x JOIN (u JOIN t ON u.a=t.v)`), nested842Alters},
	{"long-names-star-quoted", nested842ShortOff, nested842View(`SELECT * FROM x JOIN (u JOIN t ON u.a=t.v) AS j WHERE "j.t.w">0`), nested842Alters[:1]},
}

var nested842ShortOff = []string{`PRAGMA full_column_names=1`, `PRAGMA short_column_names=0`}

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
	runNested842Stmts(t, name, nested842Stmts(ddl, alter))
}

func runNested842Stmts(t *testing.T, name string, stmts []string) {
	t.Run(name, func(t *testing.T) {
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
		for _, alter := range d.alters {
			t.Run(d.name+"/"+alter, func(t *testing.T) {
				withAndWithoutJIT(t, func(t *testing.T) {
					_, m := rename798Pair(t)
					before := append(append(append([]string{}, nested842Setup...), d.pre...), d.ddl)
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

// nested842Shape is a trigger or view body and the ALTERs it is run under.
type nested842Shape struct {
	name   string
	ddl    []string
	alters []string
}

func nested842Trig(body string) string {
	return `CREATE TRIGGER tr AFTER INSERT ON ev BEGIN ` + body + `; END`
}

func nested842View(body string) string { return `CREATE VIEW vw AS ` + body }

// nested842Steps: C resolves an UPDATE or DELETE step's subqueries inside the
// step's target and FROM items and the trigger's NEW and OLD, a CTE body
// where a FROM item copies it in, and an unused one not at all; a USING
// column of the name inside a group, which C never renames, and an ON two or
// more groups deep, which it does; full_column_names, which renames nothing
// with short_column_names on.
var nested842Steps = []nested842Shape{
	{"update-where-in", []string{nested842Trig(`UPDATE log SET z=1 WHERE z IN (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v))`)}, nil},
	{"update-set-subquery", []string{nested842Trig(`UPDATE log SET z=(SELECT w FROM x JOIN (u JOIN t ON u.a=t.v))`)}, nil},
	{"update-from-where", []string{nested842Trig(`UPDATE log SET z=1 FROM y WHERE z IN (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v))`)}, nil},
	{"update-from-column", []string{nested842Trig(`UPDATE log SET z=1 FROM y WHERE z IN (SELECT e FROM x JOIN (u JOIN t ON u.a=t.v))`)}, nil},
	{"update-new", []string{nested842Trig(`UPDATE log SET z=1 WHERE z IN (SELECT new.k FROM x JOIN (u JOIN t ON u.a=t.v))`)}, nil},
	{"update-new-missing", []string{nested842Trig(`UPDATE log SET z=1 WHERE z IN (SELECT new.w FROM x JOIN (u JOIN t ON u.a=t.v))`)}, nil},
	{"update-group-alias", []string{nested842Trig(`UPDATE log SET z=1 WHERE z IN (SELECT j.w FROM x JOIN (u JOIN t ON u.a=t.v) AS j)`)}, nil},
	{"delete-exists", []string{nested842Trig(`DELETE FROM log WHERE EXISTS (SELECT 1 FROM y JOIN (u JOIN t ON u.a=t.v) WHERE w=y.e)`)}, nil},
	{"delete-exists-target", []string{nested842Trig(`DELETE FROM log WHERE EXISTS (SELECT 1 FROM y JOIN (u JOIN t ON u.a=t.v) WHERE z=y.e)`)}, nil},
	{"temp-update-where-in", []string{`CREATE TEMP TRIGGER tr AFTER INSERT ON ev BEGIN UPDATE log SET z=1 WHERE z IN (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)); END`}, nil},
	{"cte-body", []string{nested842Trig(`INSERT INTO log WITH cc AS (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)) SELECT * FROM cc`)}, nil},
	{"cte-body-alias", []string{nested842Trig(`INSERT INTO log WITH cc AS (SELECT j.w FROM x JOIN (u JOIN t ON u.a=t.v) AS j) SELECT * FROM cc`)}, nil},
	{"cte-select-step", []string{nested842Trig(`WITH cc AS (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)) SELECT * FROM cc`)}, nil},
	{"cte-in-where", []string{nested842Trig(`UPDATE log SET z=1 WHERE z IN (WITH cc AS (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)) SELECT * FROM cc)`)}, nil},
	{"cte-unused", []string{nested842Trig(`INSERT INTO log WITH cc AS (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)) SELECT 1`)}, nil},
	{"cte-view", []string{nested842View(`WITH cc AS (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)) SELECT * FROM cc`)}, nil},
	{"cte-view-alias", []string{nested842View(`WITH cc AS (SELECT j.w FROM x JOIN (u JOIN t ON u.a=t.v) AS j) SELECT * FROM cc`)}, nil},
	{"cte-view-twice", []string{nested842View(`WITH cc AS (SELECT j.w FROM x JOIN (u JOIN t ON u.a=t.v) AS j) SELECT * FROM cc, cc AS d`)}, nil},
	{"cte-view-unused", []string{nested842View(`WITH cc AS (SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)) SELECT 1`)}, nil},
	{"cte-view-correlated", []string{nested842View(`WITH cc AS (SELECT j.w FROM x JOIN (u JOIN t ON u.a=t.v) AS j) SELECT b FROM x WHERE EXISTS (SELECT 1 FROM cc WHERE cc.w=x.b)`)}, nil},
	{"using-bare", []string{nested842View(`SELECT v FROM x JOIN (t JOIN t2 USING(v))`)}, nested842UsingAlters},
	{"using-alias", []string{nested842View(`SELECT j.q FROM x JOIN (t JOIN t2 USING(v)) AS j`)}, nested842UsingAlters},
	{"using-trigger", []string{nested842Trig(`INSERT INTO log SELECT j.q FROM x JOIN (t JOIN t2 USING(v)) AS j`)}, nested842UsingAlters},
	{"using-three", []string{nested842View(`SELECT j.w FROM x JOIN (u JOIN t ON u.a=t.v JOIN t2 USING(v)) AS j`)}, nested842UsingAlters},
	{"using-twice-nested", []string{nested842View(`SELECT j.e FROM x JOIN (y JOIN (t JOIN t2 USING(v))) AS j`)}, nested842UsingAlters},
	{"on-twice", []string{nested842View(`SELECT j.w FROM x JOIN (y JOIN (u JOIN t ON u.a=t.v)) AS j`)}, nested842OnAlters},
	{"on-twice-trigger", []string{nested842Trig(`INSERT INTO log SELECT j.w FROM x JOIN (y JOIN (u JOIN t ON u.a=t.v)) AS j`)}, nested842OnAlters},
	{"on-twice-bare", []string{nested842View(`SELECT j.w FROM x JOIN (y JOIN (u JOIN t ON a=v)) AS j`)}, nested842OnAlters},
	{"on-twice-outer", []string{nested842View(`SELECT j.w FROM x JOIN (y JOIN (u JOIN t ON u.a=t.v) ON y.e=u.a) AS j`)}, nested842OnAlters},
	{"on-thrice", []string{nested842View(`SELECT j.w FROM x JOIN (y JOIN (t2 JOIN (u JOIN t ON u.a=t.v))) AS j`)}, nested842OnAlters},
	// A name a group hides that the step's target or FROM has binds there.
	{"outer-has-update", []string{nested842Trig(`UPDATE t2 SET q=1 WHERE q IN (SELECT v FROM x JOIN (u JOIN t ON u.a=t.v))`)}, nested842OuterAlters},
	{"outer-has-delete", []string{nested842Trig(`DELETE FROM t2 WHERE EXISTS (SELECT 1 FROM y JOIN (u JOIN t ON u.a=t.v) WHERE v=y.e)`)}, nested842OuterAlters},
	{"outer-has-twice", []string{nested842Trig(`UPDATE t2 SET q=1 WHERE q IN (SELECT v FROM x JOIN (u JOIN t ON u.a=t.v JOIN t2 ON t2.v=t.v))`)}, nested842OuterAlters},
	{"outer-has-set", []string{nested842Trig(`UPDATE t2 SET q=(SELECT v FROM x JOIN (u JOIN t ON u.a=t.v))`)}, nested842OuterAlters},
	{"outer-has-qualified", []string{nested842Trig(`UPDATE t2 SET q=1 WHERE q IN (SELECT t2.v FROM x JOIN (u JOIN t2 ON u.a=t2.v))`)}, nested842OuterAlters},
	{"outer-has-deeper", []string{nested842Trig(`UPDATE t2 SET q=1 WHERE q IN (SELECT v FROM y WHERE e IN (SELECT 1 FROM x JOIN (u JOIN t ON u.a=t.v) WHERE v>0))`)}, nested842OuterAlters},
	{"outer-has-rowid", []string{nested842Trig(`UPDATE t2 SET q=1 WHERE q IN (SELECT v+rowid FROM x JOIN (u JOIN t ON u.a=t.v))`)}, nested842OuterAlters},
	{"outer-has-from-ambiguous", []string{nested842Trig(`UPDATE log SET z=1 FROM t2, t AS tt WHERE z IN (SELECT v FROM x JOIN (u JOIN t ON u.a=t.v))`)}, nested842OuterAlters},
	// A group in an UPDATE step's FROM: its own ONs are renamed, the ONs of
	// the step's FROM never are.
	{"update-from-group", []string{nested842Trig(`UPDATE log SET z=1 FROM y JOIN (u JOIN t ON u.a=t.v) WHERE z IN (SELECT 1)`)}, nested842FromAlters},
	{"update-from-group-bare", []string{nested842Trig(`UPDATE log SET z=1 FROM y JOIN (u JOIN t ON a=v)`)}, nested842FromAlters},
	{"update-from-group-on", []string{nested842Trig(`UPDATE log SET z=1 FROM y JOIN (u JOIN t ON u.a=t.v) ON y.e=1`)}, nested842FromAlters},
	{"update-from-on", []string{nested842Trig(`UPDATE log SET z=1 FROM y JOIN t ON y.e=t.v`)}, nested842FromAlters},
	// An aliased group inside a group.
	{"aliased-inner-joined", []string{nested842View(`SELECT j.w FROM x JOIN (y JOIN (u JOIN t ON u.a=t.v) AS k ON y.e=k.a) AS j`)}, nested842FromAlters},
	{"aliased-inner", []string{nested842View(`SELECT j.w FROM x JOIN (y JOIN (u JOIN t ON u.a=t.v) AS k) AS j`)}, nested842FromAlters},
	{"aliased-inner-leading", []string{nested842View(`SELECT j.w FROM x JOIN ((u JOIN t ON u.a=t.v) AS k JOIN y ON y.e=k.a) AS j`)}, nested842FromAlters},
	{"aliased-inner-bare", []string{nested842View(`SELECT j.w FROM x JOIN (y JOIN (u JOIN t ON a=v) AS k ON e=k.a) AS j`)}, nested842FromAlters},
	{"aliased-inner-using", []string{nested842View(`SELECT j.v FROM x JOIN (y JOIN (t JOIN t2 USING(v)) AS k ON y.e=k.v) AS j`)}, nested842UsingAlters},
	{"aliased-inner-twice", []string{nested842View(`SELECT j.w FROM x JOIN (y JOIN (u JOIN (t JOIN t2 ON t.v=t2.v) AS m ON u.a=m.v) AS k ON y.e=k.a) AS j`)}, nested842FromAlters},
	// An unused CTE's body stops at the first name it fails to resolve.
	{"cte-unused-fails", []string{nested842Trig(`INSERT INTO log WITH cc AS (SELECT w, t.w FROM x JOIN (u JOIN t ON u.a=t.v)) SELECT 1`)}, nil},
	{"cte-unused-alias", []string{nested842Trig(`INSERT INTO log WITH cc AS (SELECT j.w, w FROM x JOIN (u JOIN t ON u.a=t.v) AS j) SELECT 1`)}, nil},
}

// nested842OuterAlters adds the renames of the name a group hides, in the
// group and in the statement around it.
var nested842OuterAlters = append(append([]string{}, nested842Alters...),
	`ALTER TABLE t RENAME COLUMN v TO v9`, `ALTER TABLE t2 RENAME COLUMN v TO v9`)

var nested842FromAlters = append(append([]string{}, nested842OuterAlters...), `ALTER TABLE y RENAME COLUMN e TO e2`)

var nested842UsingAlters = []string{
	`ALTER TABLE t RENAME COLUMN v TO v9`,
	`ALTER TABLE t2 RENAME COLUMN v TO v9`,
	`ALTER TABLE t2 RENAME COLUMN q TO q9`,
	`ALTER TABLE t RENAME TO t9`,
}

var nested842OnAlters = []string{
	`ALTER TABLE u RENAME COLUMN a TO a2`,
	`ALTER TABLE t RENAME COLUMN v TO v2`,
	`ALTER TABLE y RENAME COLUMN e TO e2`,
	`ALTER TABLE u RENAME TO u9`,
}

// nested842FullNames: the served shapes under full_column_names.
var nested842FullNames = []string{
	`SELECT w FROM x JOIN (u JOIN t ON u.a=t.v)`,
	`SELECT j.w FROM x JOIN (u JOIN t ON u.a=t.v) AS j`,
	`SELECT v FROM x JOIN (t JOIN t2 USING(v))`,
	`SELECT * FROM x JOIN (u JOIN t ON u.a=t.v) AS j`,
	`SELECT j.* FROM x JOIN (u JOIN t ON u.a=t.v) AS j`,
	`SELECT w FROM (u JOIN t ON u.a=t.v) JOIN x`,
	`SELECT j.v FROM x JOIN (t JOIN t2 USING(v)) AS j`,
	`SELECT j."t.w" FROM x JOIN (u JOIN t ON u.a=t.v) AS j`,
	`SELECT j.w FROM x JOIN (y JOIN (u JOIN t ON u.a=t.v) AS k) AS j`,
	`SELECT j."k.t.w" FROM x JOIN (y JOIN (u JOIN t ON u.a=t.v) AS k) AS j`,
}

// nested842LongNames: with short_column_names off too, a "*" names its
// columns "tab.col", which no unquoted name reaches, in its own SELECT or
// through a derived table.
var nested842LongNames = []string{
	`SELECT * FROM x JOIN (u JOIN t ON u.a=t.v) AS j WHERE w>0`,
	`SELECT * FROM x JOIN (u JOIN t ON u.a=t.v) AS j WHERE b>0`,
	`SELECT * FROM x JOIN (u JOIN t ON u.a=t.v) AS j ORDER BY w`,
	`SELECT w FROM (SELECT * FROM x JOIN (u JOIN t ON u.a=t.v) AS j)`,
	`SELECT * FROM (SELECT * FROM x JOIN (u JOIN t ON u.a=t.v) AS j)`,
}

func TestRenameThroughNestedFrom842Steps(t *testing.T) {
	// pragmas are in force for the ALTER alone.
	type shape struct {
		nested842Shape
		pragmas []string
	}
	var shapes []shape
	for _, sh := range nested842Steps {
		shapes = append(shapes, shape{sh, nil})
	}
	// short_column_names off too: selectExpander names a group's columns
	// "tab.col" while renaming, so only its alias's USING columns keep a name
	// a reference can spell.
	for mi, mode := range [][]string{
		{`PRAGMA full_column_names=1`},
		{`PRAGMA full_column_names=1`, `PRAGMA short_column_names=0`},
	} {
		bodies := nested842FullNames
		if mi == 1 {
			bodies = append(append([]string{}, bodies...), nested842LongNames...)
		}
		for i, body := range bodies {
			n := string(rune('0'+mi)) + string(rune('a'+i))
			alters := nested842Alters
			// A view reading "j.*" fails its own SELECT with a different
			// error text in each engine ("no such table: j" in C), whatever
			// the ALTER did.
			if !strings.HasPrefix(body, "SELECT j.* ") {
				shapes = append(shapes, shape{nested842Shape{"full-names-view" + n, []string{nested842View(body)}, alters}, mode})
			}
			shapes = append(shapes, shape{nested842Shape{"full-names-trigger" + n, []string{nested842Trig(body)}, alters}, mode})
		}
	}
	for _, sh := range shapes {
		alters := sh.alters
		if alters == nil {
			alters = nested842Alters
		}
		for ai, alter := range alters {
			stmts := nested842Stmts(sh.ddl, alter)
			if len(sh.pragmas) > 0 {
				// The schema's own column names differ under full_column_names
				// (sqlite_master), so they are read with it off.
				at := len(nested842Setup) + len(sh.ddl)
				stmts = append(append(append(append([]string{}, stmts[:at]...), sh.pragmas...), alter,
					`PRAGMA full_column_names=0`, `PRAGMA short_column_names=1`), stmts[at+1:]...)
			}
			runNested842Stmts(t, sh.name+"/"+strings.Fields(alter)[2]+string(rune('0'+ai)), stmts)
		}
	}
}
