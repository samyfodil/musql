package compat

import (
	"reflect"
	"testing"
)

// ALTER TABLE RENAME TO searches only the renamed table's own database for
// the new name (issue #803).
func TestAlterRenameTempName803(t *testing.T) {
	schemas := []string{
		"SELECT type, name, tbl_name, sql FROM sqlite_schema ORDER BY name",
		"SELECT type, name, tbl_name, sql FROM temp.sqlite_schema ORDER BY name",
	}
	with := func(stmts ...string) []string { return append(stmts, schemas...) }
	cases := []struct {
		name  string
		stmts []string
	}{
		{"main to temp name", with(
			"CREATE TABLE m(x)", "INSERT INTO m VALUES(1)",
			"CREATE TEMP TABLE x(a)", "INSERT INTO x VALUES(2)",
			"ALTER TABLE m RENAME TO x",
			"SELECT * FROM x", "SELECT * FROM main.x", "SELECT * FROM temp.x",
		)},
		{"main to temp index and view names", with(
			"CREATE TABLE m(x)", "CREATE TABLE n(x)",
			"CREATE TEMP TABLE t(a)", "CREATE INDEX temp.i ON t(a)",
			"CREATE TEMP VIEW v AS SELECT 1",
			"ALTER TABLE m RENAME TO i",
			"ALTER TABLE n RENAME TO v",
			"SELECT * FROM v",
		)},
		{"temp to main name", with(
			"CREATE TABLE m(x)", "INSERT INTO m VALUES(1)",
			"CREATE TABLE n(x)", "CREATE INDEX i ON n(x)", "CREATE VIEW v AS SELECT x FROM m",
			"CREATE TEMP TABLE t(a)", "INSERT INTO t VALUES(2)",
			"CREATE TEMP TABLE u(a)", "CREATE TEMP TABLE w(a)",
			"ALTER TABLE t RENAME TO m",
			"ALTER TABLE u RENAME TO i",
			"ALTER TABLE w RENAME TO v",
			"SELECT * FROM m", "SELECT * FROM main.m", "SELECT * FROM v",
		)},
		{"attached to main and temp name", []string{
			"ATTACH '' AS aux",
			"CREATE TABLE m(x)", "CREATE TEMP TABLE y(x)",
			"CREATE TABLE aux.t(a)", "CREATE TABLE aux.u(a)", "INSERT INTO aux.t VALUES(3)",
			"ALTER TABLE aux.t RENAME TO m",
			"ALTER TABLE aux.u RENAME TO y",
			"SELECT * FROM m", "SELECT * FROM aux.m",
			"SELECT type, name FROM aux.sqlite_schema ORDER BY name",
		}},
		{"main to attached name", with(
			"ATTACH '' AS aux",
			"CREATE TABLE aux.t(a)", "CREATE TABLE m(x)",
			"ALTER TABLE m RENAME TO t",
			"SELECT * FROM aux.t",
		)},
		{"same database clash", with(
			"ATTACH '' AS aux",
			"CREATE TABLE m(x)", "CREATE TABLE n(x)", "CREATE INDEX i ON n(x)", "CREATE VIEW v AS SELECT 1",
			"ALTER TABLE m RENAME TO n",
			"ALTER TABLE m RENAME TO i",
			"ALTER TABLE m RENAME TO v",
			"CREATE TEMP TABLE t(x)", "CREATE TEMP TABLE u(x)", "CREATE INDEX temp.j ON u(x)",
			"ALTER TABLE t RENAME TO u",
			"ALTER TABLE t RENAME TO j",
			"CREATE TABLE aux.a(x)", "CREATE TABLE aux.b(x)", "CREATE INDEX aux.k ON b(x)",
			"ALTER TABLE aux.a RENAME TO b",
			"ALTER TABLE aux.a RENAME TO k",
		)},
		{"virtual table name", with(
			"CREATE TABLE m(x)", "CREATE VIRTUAL TABLE f USING fts4(a)",
			"ALTER TABLE m RENAME TO f",
			"CREATE TEMP TABLE t(x)",
			"ALTER TABLE t RENAME TO f",
		)},
		{"temp view on renamed table", with(
			"CREATE TABLE m(x)", "INSERT INTO m VALUES(1)",
			"CREATE TEMP VIEW tv AS SELECT x FROM m",
			"CREATE TEMP TABLE x(x)", "INSERT INTO x VALUES(2)",
			"ALTER TABLE m RENAME TO x",
			"SELECT * FROM tv",
		)},
		{"main view beside a temp view of the new name", with(
			"CREATE TABLE m(x)", "INSERT INTO m VALUES(1)",
			"CREATE TEMP VIEW x AS SELECT 2 AS x",
			"CREATE VIEW v AS SELECT x FROM m",
			"ALTER TABLE m RENAME TO x",
			"SELECT * FROM v", "SELECT * FROM x",
		)},
		{"index and trigger fit the shadow", with(
			"CREATE TABLE m(x)", "CREATE TABLE log(v)",
			"CREATE INDEX mi ON m(x+1) WHERE x>0",
			"CREATE TRIGGER tr AFTER INSERT ON m BEGIN INSERT INTO log VALUES(new.x); END",
			"CREATE TEMP TABLE x(x)",
			"ALTER TABLE m RENAME TO x",
			"INSERT INTO main.x VALUES(5)", "INSERT INTO x VALUES(6)",
			"SELECT * FROM log", "SELECT * FROM main.x", "SELECT * FROM x",
		)},
		{"index column missing in the shadow", with(
			"CREATE TABLE m(x, y)", "CREATE INDEX mi ON m(x) WHERE y>0",
			"CREATE TEMP TABLE x(x)",
			"ALTER TABLE m RENAME TO x",
		)},
		{"index on a temp view name", with(
			"CREATE TABLE m(x)", "CREATE INDEX mi ON m(x)",
			"CREATE TEMP VIEW x AS SELECT 1 AS x",
			"ALTER TABLE m RENAME TO x",
		)},
		{"trigger on a temp view name", with(
			"CREATE TABLE m(x)", "CREATE TRIGGER tr BEFORE INSERT ON m BEGIN SELECT 1; END",
			"CREATE TEMP VIEW x AS SELECT 1 AS x",
			"ALTER TABLE m RENAME TO x",
		)},
		{"legacy index still checked", with(
			"PRAGMA legacy_alter_table=ON",
			"CREATE TABLE m(x)", "CREATE INDEX mi ON m(x)",
			"CREATE TEMP TABLE x(a)",
			"ALTER TABLE m RENAME TO x",
		)},
		{"legacy trigger body unchecked", with(
			"PRAGMA legacy_alter_table=ON",
			"CREATE TABLE m(x)", "CREATE TABLE log(v)",
			"CREATE TEMP TRIGGER tr AFTER INSERT ON m BEGIN INSERT INTO log VALUES(new.x); END",
			"CREATE TEMP TABLE x(a)",
			"ALTER TABLE m RENAME TO x",
			"INSERT INTO main.x VALUES(5)", "SELECT * FROM log",
		)},
		{"temp view broken by the shadow", with(
			"CREATE TABLE m(x)",
			"CREATE TEMP VIEW tv AS SELECT x FROM m",
			"CREATE TEMP TABLE x(a)",
			"ALTER TABLE m RENAME TO x",
			"SELECT * FROM tv",
		)},
		{"temp trigger on renamed table", with(
			"CREATE TABLE m(x)", "CREATE TABLE log(v)",
			"CREATE TEMP TRIGGER tr AFTER INSERT ON m BEGIN INSERT INTO log VALUES(new.x); END",
			"CREATE TEMP TABLE x(a)",
			"ALTER TABLE m RENAME TO x",
			"INSERT INTO main.x VALUES(5)", "INSERT INTO x VALUES(6)",
			"SELECT * FROM log",
		)},
		{"references, indexes and sequence", with(
			"PRAGMA foreign_keys=ON",
			"CREATE TABLE m(id INTEGER PRIMARY KEY AUTOINCREMENT, u UNIQUE)",
			"CREATE INDEX mi ON m(u)",
			"CREATE TABLE c(r REFERENCES m)",
			"CREATE TEMP TABLE x(id INTEGER PRIMARY KEY AUTOINCREMENT, u)",
			"INSERT INTO m(u) VALUES(1)", "INSERT INTO x(id) VALUES(9)",
			"ALTER TABLE m RENAME TO x",
			"INSERT INTO main.x(u) VALUES(2)", "INSERT INTO c VALUES(2)", "INSERT INTO c VALUES(9)",
			"SELECT * FROM main.sqlite_sequence", "SELECT * FROM temp.sqlite_sequence",
			"PRAGMA integrity_check",
		)},
	}
	// The same for a main virtual table.
	vtab := func(stmts ...string) []string {
		return with(append([]string{
			"CREATE VIRTUAL TABLE f USING fts4(a)", "INSERT INTO f VALUES(1)",
		}, stmts...)...)
	}
	cases = append(cases, []struct {
		name  string
		stmts []string
	}{
		{"vtab: temp view column missing on a temp table", vtab(
			"CREATE TEMP VIEW tv AS SELECT a FROM f", "CREATE TEMP TABLE x(b)",
			"ALTER TABLE f RENAME TO x",
			"SELECT * FROM tv", "SELECT * FROM f",
		)},
		{"vtab: temp view hidden column missing", vtab(
			"CREATE TEMP VIEW tv AS SELECT docid FROM f", "CREATE TEMP TABLE x(a)",
			"ALTER TABLE f RENAME TO x",
		)},
		{"vtab: temp view column missing on a temp view", vtab(
			"CREATE TEMP VIEW tv AS SELECT a FROM f", "CREATE TEMP VIEW x AS SELECT 3 AS b",
			"ALTER TABLE f RENAME TO x",
		)},
		{"vtab: temp trigger body column missing", vtab(
			"CREATE TABLE n(y)",
			"CREATE TEMP TRIGGER tr AFTER INSERT ON n BEGIN SELECT a FROM f; END",
			"CREATE TEMP TABLE x(b)",
			"ALTER TABLE f RENAME TO x",
		)},
		{"vtab: temp view fits a temp table", vtab(
			"CREATE TEMP VIEW tv AS SELECT a FROM f", "CREATE TEMP TABLE x(a)", "INSERT INTO x VALUES(2)",
			"ALTER TABLE f RENAME TO x",
			"SELECT * FROM tv", "SELECT * FROM main.x",
		)},
		{"vtab: temp view fits a temp view", vtab(
			"CREATE TEMP VIEW tv AS SELECT a FROM f", "CREATE TEMP VIEW x AS SELECT 3 AS a",
			"ALTER TABLE f RENAME TO x",
			"SELECT * FROM tv", "SELECT * FROM main.x",
		)},
		{"vtab: legacy rename unchecked", vtab(
			"PRAGMA legacy_alter_table=ON",
			"CREATE TEMP VIEW tv AS SELECT a FROM f", "CREATE TEMP TABLE x(b)",
			"ALTER TABLE f RENAME TO x",
			"SELECT * FROM main.x",
		)},
	}...)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { differ(t, c.name, c.stmts) })
	}
}

// C binds a main trigger's body to main. This engine resolves it TEMP-first, so
// it declines a rename that would leave such a body naming a TEMP object, and
// changes nothing. The fix for the trigger-body resolution removes the decline:
// these cases then belong in TestAlterRenameTempName803.
func TestAlterRenameTempName803TriggerBodyDecline(t *testing.T) {
	cases := []struct {
		name  string
		setup []string
	}{
		{"insert from a trigger elsewhere", []string{
			"CREATE TABLE m(x)", "CREATE TEMP TABLE x(x)",
			"CREATE TRIGGER tr AFTER INSERT ON n BEGIN INSERT INTO m VALUES(new.y); END",
		}},
		{"read from a trigger on the table", []string{
			"CREATE TABLE m(x)", "CREATE TEMP TABLE x(x)",
			"CREATE TRIGGER tr AFTER INSERT ON m BEGIN INSERT INTO n SELECT count(*) FROM m WHERE new.x=1; END",
		}},
		{"subquery in an UPDATE", []string{
			"CREATE TABLE m(x)", "CREATE TEMP TABLE x(x)",
			"CREATE TRIGGER tr AFTER INSERT ON n BEGIN UPDATE n SET y=y+(SELECT count(*) FROM m); END",
		}},
		{"subquery in WHEN", []string{
			"CREATE TABLE m(x)", "CREATE TEMP TABLE x(x)",
			"CREATE TRIGGER tr AFTER INSERT ON n WHEN EXISTS(SELECT 1 FROM m) BEGIN SELECT 1; END",
		}},
		{"virtual table", []string{
			"CREATE VIRTUAL TABLE m USING fts4(a)", "CREATE TEMP TABLE x(a)",
			"CREATE TRIGGER tr AFTER INSERT ON n BEGIN INSERT INTO m(a) VALUES(new.y); END",
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stmts := append([]string{"CREATE TABLE n(y)"}, c.setup...)
			alter := len(stmts)
			stmts = append(stmts,
				"ALTER TABLE m RENAME TO x",
				"SELECT name, sql FROM sqlite_schema ORDER BY name",
				"INSERT INTO n VALUES(1)", "INSERT INTO main.m(x) VALUES(1)",
				"SELECT * FROM main.m", "SELECT * FROM n",
			)
			before := run(t, "musql", append(stmts[:alter:alter], stmts[alter+1]))
			want := run(t, "cgo", stmts)
			got := run(t, "musql", stmts)
			if want[alter]["kind"] != "rows" || got[alter]["kind"] != "error" {
				t.Fatalf("ALTER: cgo %v, musql %v; want C to rename and musql to decline", want[alter], got[alter])
			}
			if !reflect.DeepEqual(got[alter+1], before[alter]) {
				t.Errorf("declined ALTER changed the schema:\n  before: %v\n  after:  %v", before[alter], got[alter+1])
			}
		})
	}
}
