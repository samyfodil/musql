package compat

import (
	"strings"
	"testing"
)

// cte868Setup: x's columns are renamed; t, u and t2 hold a parenthesized
// join; ev fires the triggers.
var cte868Setup = []string{
	`CREATE TABLE x(a,b)`, `CREATE TABLE t(v,w)`, `CREATE TABLE u(a)`, `CREATE TABLE t2(v,q)`,
	`CREATE TABLE ev(k)`, `CREATE TABLE log(z)`,
	`INSERT INTO x VALUES(1,2)`, `INSERT INTO t VALUES(1,2)`, `INSERT INTO u VALUES(1)`, `INSERT INTO t2 VALUES(1,4)`,
}

var cte868Alters = []string{
	`ALTER TABLE x RENAME COLUMN b TO b2`,
	`ALTER TABLE x RENAME COLUMN a TO a2`,
	`ALTER TABLE x RENAME TO x2`,
}

// cte868Case is a SELECT a view and a trigger's INSERT read, the ALTERs it is
// run under (cte868Alters when nil), and whether its TEMP twins and
// legacy_alter_table run too.
type cte868Case struct {
	name   string
	body   string
	alters []string
	more   bool
	noTrig bool
}

// cte868Served: C's rename walk resolves each CTE body on its own, in order,
// and once a reference fails to resolve renames nothing it would have resolved
// after it, in that body or a later one.
var cte868Served = []cte868Case{
	{"first-fails", `WITH cc AS (SELECT nosuch, x.b FROM x) SELECT 1`, nil, true, false},
	{"fails-after", `WITH cc AS (SELECT x.b, nosuch FROM x) SELECT 1`, nil, false, false},
	{"bare-after-fail", `WITH cc AS (SELECT nosuch, b FROM x) SELECT 1`, nil, false, false},
	{"where-after-result", `WITH cc AS (SELECT x.b FROM x WHERE nosuch) SELECT 1`, nil, false, false},
	{"later-sibling", `WITH cc AS (SELECT nosuch, x.b FROM x), dd AS (SELECT b FROM x) SELECT 1`, nil, false, false},
	{"earlier-sibling", `WITH dd AS (SELECT b FROM x), cc AS (SELECT nosuch, x.b FROM x) SELECT 1`, nil, false, false},
	{"used-after-fail", `WITH cc AS (SELECT nosuch FROM x), dd AS (SELECT b FROM x) SELECT * FROM dd`, nil, false, false},
	{"fails-unrelated", `WITH cc AS (SELECT a FROM x WHERE nosuch), dd AS (SELECT x.b FROM x) SELECT 1`, nil, false, false},
	{"scalar-subquery", `SELECT (WITH cc AS (SELECT nosuch, x.b FROM x) SELECT 1)`, nil, false, false},
	{"group", `WITH cc AS (SELECT w, t2.q FROM t2, x JOIN (u JOIN t ON u.a=t.v)) SELECT 1`, []string{`ALTER TABLE t2 RENAME COLUMN q TO q2`}, true, false},
	// resolveSelectStep's order: LIMIT first, an IN's subquery before its
	// left operand, LIKE's pattern first, "x IS name" the name first, a
	// compound's arms from the right, ORDER BY before GROUP BY.
	{"limit", `WITH cc AS (SELECT x.b FROM x LIMIT nosuch) SELECT 1`, nil, false, false},
	{"in-subquery", `WITH cc AS (SELECT x.b FROM x WHERE x.b IN (SELECT nosuch)) SELECT 1`, nil, false, false},
	{"is-name", `WITH cc AS (SELECT x.b FROM x WHERE x.b IS nosuch) SELECT 1`, nil, false, false},
	{"like", `WITH cc AS (SELECT x.b FROM x WHERE nosuch LIKE x.b) SELECT 1`, nil, false, false},
	{"union", `WITH cc AS (SELECT b FROM x UNION SELECT nosuch FROM x) SELECT 1`, nil, false, false},
	{"order-before-group", `WITH cc AS (SELECT x.b FROM x GROUP BY nosuch ORDER BY x.b) SELECT 1`, nil, false, false},
	{"order-by-fails", `WITH cc AS (SELECT x.b FROM x ORDER BY nosuch), dd AS (SELECT b FROM x) SELECT 1`, nil, false, false},
	{"result-subquery", `WITH cc AS (SELECT x.b, (SELECT nosuch) FROM x), dd AS (SELECT b FROM x) SELECT 1`, nil, false, false},
	// The new name does not exist yet; a double-quoted one is a string.
	{"new-name", `WITH cc AS (SELECT b2, x.b FROM x) SELECT 1`, nil, false, false},
	{"quoted-string", `WITH cc AS (SELECT "nosuch", x.b FROM x), dd AS (SELECT nosuch2, b FROM x) SELECT 1`, nil, false, false},
	// A CTE a body reads is resolved there as a copy.
	{"reads-failing-cte", `WITH dd AS (SELECT x.b FROM x, cc), cc AS (SELECT nosuch) SELECT 1`, nil, false, false},
	{"reads-cte", `WITH cc AS (SELECT a FROM x), dd AS (SELECT x.b FROM x, cc) SELECT 1`, nil, false, false},
	// An unused body naming a missing table fails no ALTER, and a trigger
	// holding one still fires.
	{"missing-table", `WITH cc AS (SELECT 1 FROM nosuchtab) SELECT 1`, nil, true, false},
	// RENAME TO renames the qualifier of a column the walk resolved, and
	// every FROM item: the expansion binds them all first.
	{"qualifier-after-fail", `WITH cc AS (SELECT nosuch, x.b FROM x), dd AS (SELECT x.a FROM x) SELECT 1`, nil, true, false},
	{"qualifier-where", `WITH cc AS (SELECT x.b FROM x WHERE x.nosuch) SELECT 1`, nil, false, false},
	{"qualifier-subquery", `WITH cc AS (SELECT nosuch, x.b, (SELECT x.a FROM x) FROM x) SELECT 1`, nil, false, false},
	{"star-after-fail", `WITH cc AS (SELECT nosuch, x.* FROM x) SELECT 1`, nil, false, false},
	{"star-before-fail", `WITH cc AS (SELECT x.* FROM x WHERE nosuch) SELECT 1`, nil, false, false},
	{"star-later-sibling", `WITH cc AS (SELECT nosuch FROM x), dd AS (SELECT x.* FROM x) SELECT 1`, nil, false, false},
}

// cte868Declined: where the walk stops is not modelled, and the ALTER is
// declined: a table this walk cannot tell is missing, a failure in another
// WITH clause, a USING join, a rowid; for RENAME TO, an expansion that may
// fail before it binds the table.
var cte868Declined = []cte868Case{
	{body: `WITH cc AS (SELECT 1 FROM nosuchtab), dd AS (SELECT b FROM x) SELECT 1`},
	{body: `SELECT (WITH cc AS (SELECT nosuch) SELECT 1), (WITH dd AS (SELECT x.b FROM x) SELECT 1)`},
	{body: `WITH cc AS (SELECT x.b FROM x JOIN x AS y USING(a) WHERE nosuch) SELECT 1`},
	{body: `WITH cc AS (SELECT x.rowid, x.b FROM x) SELECT 1`},
	{body: `WITH cc AS (SELECT 1 FROM nosuchtab, x) SELECT 1`, alters: []string{`ALTER TABLE x RENAME TO x2`}},
	{body: `WITH cc AS (SELECT nosuch FROM x) SELECT (WITH dd AS (SELECT x.b FROM x) SELECT 1)`, alters: []string{`ALTER TABLE x RENAME TO x2`}},
}

func cte868DDL(kind, body string) string {
	switch kind {
	case "trigger":
		return `CREATE TRIGGER tr AFTER INSERT ON ev BEGIN INSERT INTO log ` + body + `; END`
	case "temp-trigger":
		return `CREATE TEMP TRIGGER tr AFTER INSERT ON ev BEGIN INSERT INTO log ` + body + `; END`
	case "view":
		return `CREATE VIEW vw AS ` + body
	}
	return `CREATE TEMP VIEW vw AS ` + body
}

func cte868Kinds(tc cte868Case) []string {
	kinds := []string{"view"}
	if tc.more {
		kinds = append(kinds, "temp-view")
	}
	if tc.noTrig {
		return kinds
	}
	if tc.more {
		kinds = append(kinds, "temp-trigger")
	}
	return append(kinds, "trigger")
}

// cte868Stmts is the setup, the object, the ALTER, both schemas, and the
// object run afterwards.
func cte868Stmts(pre []string, kind, body, alter string) []string {
	stmts := append(append(append([]string{}, pre...), cte868Setup...), cte868DDL(kind, body), alter,
		`SELECT name, sql FROM sqlite_schema ORDER BY name`,
		`SELECT name, sql FROM sqlite_temp_schema ORDER BY name`,
		`INSERT INTO ev VALUES(1)`,
		`SELECT z FROM log ORDER BY rowid`)
	if strings.Contains(kind, "view") {
		stmts = append(stmts, `SELECT * FROM vw`)
	}
	return stmts
}

// TestRenameUnusedCTE868 is #868: RENAME COLUMN leaves a reference in a CTE
// body as it is when C's rename walk stopped before resolving it, where it
// used to rename it, and commits as C does; every other one is renamed.
func TestRenameUnusedCTE868(t *testing.T) {
	for _, tc := range cte868Served {
		alters := tc.alters
		if alters == nil {
			alters = cte868Alters
		}
		pres := [][]string{nil}
		if tc.more {
			pres = append(pres, []string{`PRAGMA legacy_alter_table=1`})
		}
		for _, kind := range cte868Kinds(tc) {
			for ai, alter := range alters {
				for pi, pre := range pres {
					stmts := cte868Stmts(pre, kind, tc.body, alter)
					t.Run(tc.name+"/"+kind+"/"+string(rune('0'+ai))+string(rune('0'+pi)), func(t *testing.T) {
						differ(t, "cte868-"+tc.name, stmts)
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
			}
		}
	}
}

// TestRenameUnusedCTE868Declined: what is still declined changes nothing.
func TestRenameUnusedCTE868Declined(t *testing.T) {
	for i, d := range cte868Declined {
		for _, kind := range cte868Kinds(d) {
			t.Run(string(rune('0'+i))+"/"+kind, func(t *testing.T) {
				withAndWithoutJIT(t, func(t *testing.T) {
					_, m := rename798Pair(t)
					rename798Run(m, append(append([]string{}, cte868Setup...), cte868DDL(kind, d.body)))
					schema := `SELECT name, sql FROM sqlite_schema ORDER BY name`
					want := boundRows(m, schema)
					alter := cte868Alters[0]
					if d.alters != nil {
						alter = d.alters[0]
					}
					got := rename798Run(m, []string{alter, schema})
					if !strings.Contains(got[0], "unsupported") {
						t.Fatalf("want a decline, got %q", got[0])
					}
					if got[1] != want {
						t.Errorf("schema changed by a declined ALTER\n  before: %s\n  after:  %s", want, got[1])
					}
				})
			})
		}
	}
}

// cte868Legacy: under legacy_alter_table, RENAME COLUMN and DROP COLUMN still
// resolve every view and trigger (renameFixQuotes) and fail on one that does
// not resolve with a bare "SQL logic error"; RENAME TO resolves none. An
// unused CTE body is resolved by neither.
var cte868Legacy = []cte868Case{
	{name: "used-cte", body: `WITH cc AS (SELECT y.b FROM x AS y WHERE y.nosuch) SELECT * FROM cc`, more: true},
	{name: "no-column", body: `SELECT * FROM x WHERE nosuch`, more: true},
	{name: "no-table", body: `SELECT * FROM nosuchtab`, more: true},
	{name: "unused-cte", body: `WITH cc AS (SELECT nosuch FROM x) SELECT 1`, more: true},
	{name: "unused-cte-table", body: `WITH cc AS (SELECT 1 FROM nosuchtab) SELECT 1`, more: true},
}

var cte868LegacyAlters = []string{
	`ALTER TABLE x RENAME COLUMN b TO b2`,
	`ALTER TABLE x DROP COLUMN a`,
	`ALTER TABLE t RENAME COLUMN w TO w2`,
	`ALTER TABLE x RENAME COLUMN zz TO b2`,
	`ALTER TABLE x RENAME TO x2`,
}

// TestRenameLegacyUnresolved868 is #868: under legacy_alter_table an ALTER
// that resolves the schema fails, or commits, as C does. A TEMP view reading
// a missing table is not queried: C's error names no schema, musql's does.
func TestRenameLegacyUnresolved868(t *testing.T) {
	for _, tc := range cte868Legacy {
		for _, kind := range cte868Kinds(tc) {
			for ai, alter := range cte868LegacyAlters {
				if kind == "temp-view" && (strings.Contains(alter, "RENAME TO") || tc.name == "no-table") {
					continue
				}
				for _, leg := range []string{"0", "1"} {
					stmts := cte868Stmts([]string{`PRAGMA legacy_alter_table=` + leg}, kind, tc.body, alter)
					t.Run(tc.name+"/"+kind+"/"+string(rune('0'+ai))+leg, func(t *testing.T) {
						c, m := rename798Pair(t)
						want, got := rename798Run(c, stmts), rename798Run(m, stmts)
						for i := range stmts {
							if want[i] != got[i] {
								t.Errorf("%s\n  cgo:   %s\n  musql: %s", stmts[i], want[i], got[i])
							}
						}
					})
				}
			}
		}
	}
	// DROP COLUMN leaves a trigger that no longer resolves in place.
	for _, kind := range []string{"trigger", "temp-trigger"} {
		stmts := cte868Stmts([]string{`PRAGMA legacy_alter_table=1`}, kind, `SELECT a FROM x`, `ALTER TABLE x DROP COLUMN a`)
		t.Run("drop-leaves-trigger/"+kind, func(t *testing.T) {
			c, m := rename798Pair(t)
			want, got := rename798Run(c, stmts), rename798Run(m, stmts)
			for i := range stmts {
				if want[i] != got[i] {
					t.Errorf("%s\n  cgo:   %s\n  musql: %s", stmts[i], want[i], got[i])
				}
			}
		})
	}
}
