package compat

import (
	"database/sql"
	"strings"
	"testing"
)

// rename798Case is a schema object reading u.v, renamed to w unless alter
// says otherwise.
type rename798Case struct {
	name  string
	ddl   []string
	alter string
}

func trig798(event, on, body string) string {
	return `CREATE TRIGGER tr AFTER ` + event + ` ON ` + on + ` BEGIN ` + body + ` END`
}

// rename798Served are #798's shapes and their neighbours: a reference that
// binds to a derived table's column of the renamed column's name. C renames
// only the references that resolve to u.v, so a derived table naming its
// column after a bare "v" loses it and the ALTER fails its re-resolution
// ("error in trigger tr after rename: no such column: v"), while one naming
// it by an alias or a column list keeps it and the rename goes through.
var rename798Served = []rename798Case{
	// The issue's shape, in each kind of trigger: C errors.
	{"insert", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c;`)}, ""},
	{"update", []string{trig798("UPDATE", "t", `INSERT INTO log WITH c AS (SELECT v FROM u WHERE v<new.a) SELECT v FROM c;`)}, ""},
	{"delete", []string{trig798("DELETE", "t", `INSERT INTO log WITH c AS (SELECT v FROM u WHERE v<old.a) SELECT v FROM c;`)}, ""},
	{"qualified", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT c.v FROM c;`)}, ""},
	{"star-inner", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT * FROM u) SELECT v FROM c;`)}, ""},
	{"first-failure", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v, v+1 AS k FROM u) SELECT k + c.v FROM c WHERE v > 0;`)}, ""},
	// The CTE keeps the name: C renames only inside it.
	{"star-outside", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT * FROM c;`)}, ""},
	{"alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c;`)}, ""},
	{"bare-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v+0 v FROM u) SELECT v FROM c;`)}, ""},
	{"alias-quoted-new", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c;`)}, `ALTER TABLE u RENAME COLUMN v TO "w w"`},
	{"qualified-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT u.v AS v FROM u) SELECT c.v FROM c;`)}, ""},
	{"column-list", []string{trig798("INSERT", "t", `INSERT INTO log WITH c(v) AS (SELECT v FROM u) SELECT v FROM c;`)}, ""},
	{"order-by-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c ORDER BY v;`)}, ""},
	{"where-group-by", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT count(*) FROM c WHERE v > 0 GROUP BY v;`)}, ""},
	{"group-by-bare", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT count(*) FROM c GROUP BY v;`)}, ""},
	{"window", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT sum(v) OVER (ORDER BY v) FROM c;`)}, ""},
	{"correlated", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT (SELECT count(*) FROM u WHERE u.v <= c.v) FROM c;`)}, ""},
	{"correlated-bare", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT (SELECT count(*) FROM log WHERE x <= v) FROM c;`)}, ""},
	{"cte-body-subquery", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u WHERE v IN (SELECT v FROM u)) SELECT v FROM c;`)}, ""},
	{"recursive", []string{trig798("INSERT", "t", `INSERT INTO log WITH RECURSIVE c AS (SELECT max(v) AS v FROM u UNION ALL SELECT v-1 FROM c WHERE v>0) SELECT v FROM c;`)}, ""},
	{"unreferenced-cte", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM u;`)}, ""},
	{"cte-without-name", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS z FROM u) SELECT z + v FROM c, u;`)}, ""},
	// The CTE used twice.
	{"twice", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c UNION ALL SELECT v FROM c;`)}, ""},
	{"twice-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT x.v FROM c x JOIN c y ON x.v=y.v;`)}, ""},
	// A nested CTE.
	{"nested", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (WITH d AS (SELECT v FROM u) SELECT v FROM d) SELECT v FROM c;`)}, ""},
	{"nested-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (WITH d AS (SELECT v AS v FROM u) SELECT v FROM d) SELECT v FROM c;`)}, ""},
	{"nested-outer-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (WITH d AS (SELECT v FROM u) SELECT v AS v FROM d) SELECT v FROM c;`)}, ""},
	// A CTE in a subquery of the body, in each place one can sit.
	{"subquery-select", []string{trig798("INSERT", "t", `INSERT INTO log SELECT (WITH c AS (SELECT v FROM u) SELECT max(v) FROM c);`)}, ""},
	{"subquery-select-alias", []string{trig798("INSERT", "t", `INSERT INTO log SELECT (WITH c AS (SELECT v AS v FROM u) SELECT max(v) FROM c);`)}, ""},
	{"subquery-values", []string{trig798("INSERT", "t", `INSERT INTO log VALUES((WITH c AS (SELECT v FROM u) SELECT max(v) FROM c));`)}, ""},
	{"subquery-delete", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(1); DELETE FROM log WHERE x IN (WITH c AS (SELECT v FROM u) SELECT v FROM c);`)}, ""},
	{"subquery-delete-alias", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(1); DELETE FROM log WHERE x IN (WITH c AS (SELECT v AS v FROM u) SELECT v FROM c);`)}, ""},
	{"subquery-update", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(1); UPDATE log SET x = (WITH c AS (SELECT v FROM u) SELECT max(v) FROM c);`)}, ""},
	{"subquery-when", []string{`CREATE TRIGGER tr AFTER INSERT ON t WHEN (WITH c AS (SELECT v FROM u) SELECT max(v) FROM c) > 0 BEGIN INSERT INTO log VALUES(new.a); END`}, ""},
	{"subquery-when-alias", []string{`CREATE TRIGGER tr AFTER INSERT ON t WHEN (WITH c AS (SELECT v AS v FROM u) SELECT max(v) FROM c) > 0 BEGIN INSERT INTO log VALUES(new.a); END`}, ""},
	// A FROM subquery is a derived table too, in a SELECT or an UPDATE ... FROM.
	{"derived", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v FROM (SELECT v FROM u);`)}, ""},
	{"derived-alias", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v FROM (SELECT v AS v FROM u);`)}, ""},
	{"derived-bare-select", []string{trig798("INSERT", "t", `SELECT v FROM (SELECT v FROM u);`)}, ""},
	{"update-from", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(0); UPDATE log SET x = v FROM (SELECT v FROM u WHERE v = 2);`)}, ""},
	{"update-from-alias", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(0); UPDATE log SET x = v FROM (SELECT v AS v FROM u WHERE v = 2);`)}, ""},
	// A view's body of the same shapes.
	{"view", []string{`CREATE VIEW vw AS WITH c AS (SELECT v FROM u) SELECT v FROM c`}, ""},
	{"view-alias", []string{`CREATE VIEW vw AS WITH c AS (SELECT v AS v FROM u) SELECT v FROM c`}, ""},
	{"view-column-list", []string{`CREATE VIEW vw AS WITH c(v) AS (SELECT v FROM u) SELECT v FROM c`}, ""},
	{"view-star", []string{`CREATE VIEW vw AS WITH c AS (SELECT v FROM u) SELECT * FROM c`}, ""},
	{"view-derived", []string{`CREATE VIEW vw AS SELECT v FROM (SELECT v FROM u)`}, ""},
	{"view-derived-alias", []string{`CREATE VIEW vw AS SELECT v FROM (SELECT v AS v FROM u)`}, ""},
	{"view-subquery", []string{`CREATE VIEW vw AS SELECT (WITH c AS (SELECT v AS v FROM u) SELECT max(v) FROM c) AS m, v FROM u`}, ""},
	{"view-two", []string{`CREATE VIEW vw AS WITH c AS (SELECT v AS v FROM u) SELECT v FROM c`, `CREATE VIEW vw2 AS SELECT v FROM (SELECT v FROM u)`}, ""},
	// The trigger's own table read through a CTE, by name and as new./old.
	{"own", []string{trig798("INSERT", "u", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c;`)}, ""},
	{"own-alias", []string{trig798("INSERT", "u", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c;`)}, ""},
	{"own-new", []string{trig798("INSERT", "u", `INSERT INTO log WITH c AS (SELECT new.v) SELECT v FROM c;`)}, ""},
	{"own-new-alias", []string{trig798("INSERT", "u", `INSERT INTO log WITH c AS (SELECT new.v AS v) SELECT v FROM c;`)}, ""},
	{"own-old", []string{trig798("DELETE", "u", `INSERT INTO log WITH c AS (SELECT old.v) SELECT v FROM c;`)}, ""},
	{"own-old-alias", []string{trig798("DELETE", "u", `INSERT INTO log WITH c AS (SELECT old.v AS v) SELECT v FROM c;`)}, ""},
	{"own-new-old-column-list", []string{trig798("UPDATE", "u", `INSERT INTO log WITH c(v) AS (SELECT new.v + old.v) SELECT v FROM c;`)}, ""},
	{"own-where-new", []string{trig798("UPDATE", "u", `INSERT INTO log WITH c AS (SELECT v AS v FROM u WHERE v <= new.v) SELECT v FROM c;`)}, ""},
	{"instead-of-alias", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log WITH c AS (SELECT v AS v FROM u WHERE v > new.a) SELECT v FROM c; END`}, ""},
	// A CTE column list naming the renamed column, beside the INSERT's own
	// column list, which C renames (TestR34VAlterTriggerCascade's
	// cte-collist).
	{"insert-column-list", []string{`CREATE TABLE t1(a UNIQUE, b)`, `CREATE TABLE t2(p)`, `CREATE TRIGGER tr AFTER INSERT ON t2 BEGIN INSERT INTO t1(a,b) WITH a(a) AS (SELECT new.p) SELECT a, a FROM a; END`}, `ALTER TABLE t1 RENAME COLUMN a TO aaa`},
}

// rename798Declined are shapes C answers that this engine still declines: a
// USING list naming the column, which the text rewrite would rename; a view
// beside the derived table, whose columns are not resolved here; and an
// INSTEAD OF trigger the rename breaks, whose re-resolution this engine does
// not run. Declining must leave the schema as it was.
var rename798Declined = []rename798Case{
	{"using", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u), d AS (SELECT v AS v FROM u) SELECT v FROM c JOIN d USING(v);`)}, ""},
	{"view-in-scope", []string{`CREATE VIEW vv AS SELECT v AS q FROM u`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c, vv;`)}, ""},
	{"instead-of", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c; END`}, ""},
}

var rename798Setup = []string{
	`CREATE TABLE t(a)`, `CREATE TABLE u(v)`, `CREATE TABLE log(x)`,
	`INSERT INTO u VALUES(1),(2)`, `INSERT INTO t VALUES(5)`,
}

// rename798Stmts is the case's DDL, the ALTER, the schema text it leaves, and
// every trigger and view fired or read afterwards.
func rename798Stmts(tc rename798Case) []string {
	alter := tc.alter
	if alter == "" {
		alter = `ALTER TABLE u RENAME COLUMN v TO w`
	}
	stmts := append(append([]string{}, rename798Setup...), tc.ddl...)
	stmts = append(stmts, alter, `SELECT name, sql FROM sqlite_schema ORDER BY name`,
		`INSERT INTO t VALUES(3)`,
		`UPDATE t SET a = a + 1`,
		`INSERT INTO u VALUES(4)`,
		`UPDATE u SET rowid = rowid + 10 WHERE rowid = 1`,
		`DELETE FROM u WHERE rowid = 2`,
		`DELETE FROM t WHERE a = 4`,
		`SELECT x FROM log ORDER BY rowid`,
	)
	for _, s := range tc.ddl {
		switch {
		case strings.HasPrefix(s, "CREATE VIEW vw2 "):
			stmts = append(stmts, `SELECT * FROM vw2`)
		case strings.HasPrefix(s, "CREATE VIEW vw "):
			stmts = append(stmts, `SELECT * FROM vw`)
		case strings.HasPrefix(s, "CREATE VIEW vv "):
			stmts = append(stmts, `INSERT INTO vv VALUES(3)`, `SELECT x FROM log ORDER BY rowid`)
		case strings.HasPrefix(s, "CREATE TABLE t2"):
			stmts = append(stmts, `INSERT INTO t2 VALUES(7)`, `SELECT * FROM t1`)
		}
	}
	return stmts
}

// rename798Run runs stmts on db, one result per statement with the error's
// text, which differ does not compare.
func rename798Run(db *sql.DB, stmts []string) []string {
	out := make([]string, len(stmts))
	for i, s := range stmts {
		if strings.HasPrefix(s, "SELECT") {
			out[i] = boundRows(db, s)
			continue
		}
		if _, err := db.Exec(s); err != nil {
			out[i] = "ERR:" + boundErrShort(err)
		}
	}
	return out
}

func rename798Pair(t *testing.T) (*sql.DB, *sql.DB) {
	t.Helper()
	c, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	m, err := sql.Open("sqlite", t.TempDir()+"/r.db")
	if err != nil {
		t.Fatal(err)
	}
	c.SetMaxOpenConns(1)
	m.SetMaxOpenConns(1)
	t.Cleanup(func() { c.Close(); m.Close() })
	return c, m
}

// TestRenameColumnThroughCTE798 is #798: RENAME COLUMN of a column a trigger
// or view reads through a derived table that outputs a column of the same
// name gives C's result -- its error, or its rewritten text and what the
// object then does -- where it used to be declined.
func TestRenameColumnThroughCTE798(t *testing.T) {
	runRename798(t, "rename798-", rename798Served)
}

// runRename798 compares each case with C: differ's result kinds, then every
// statement's result and error text, JIT on and off.
func runRename798(t *testing.T, prefix string, cases []rename798Case) {
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmts := rename798Stmts(tc)
			differ(t, prefix+tc.name, stmts)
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

// TestRenameColumnThroughCTE798Declined pins the shapes still declined: the
// ALTER is refused as unsupported and changes nothing, so the schema is the
// one C had before its own ALTER, and never a different rewrite.
func TestRenameColumnThroughCTE798Declined(t *testing.T) {
	runRename798Declined(t, rename798Declined)
}

func runRename798Declined(t *testing.T, cases []rename798Case) {
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withAndWithoutJIT(t, func(t *testing.T) {
				_, m := rename798Pair(t)
				before := append(append([]string{}, rename798Setup...), tc.ddl...)
				schema := `SELECT name, sql FROM sqlite_schema ORDER BY name`
				rename798Run(m, before)
				want := boundRows(m, schema)
				stmts := rename798Stmts(tc)[len(before):]
				got := rename798Run(m, stmts[:2])
				if !strings.Contains(got[0], "unsupported") {
					t.Fatalf("%s: want a decline, got %q", stmts[0], got[0])
				}
				if got[1] != want {
					t.Errorf("schema changed by a declined ALTER\n  before: %s\n  after:  %s", want, got[1])
				}
			})
		})
	}
}
