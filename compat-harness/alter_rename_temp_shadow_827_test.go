package compat

import "testing"

// ALTER TABLE RENAME TO re-parses every object of the renamed table's schema and
// of temp (renameTableFunc, renameTableTest). A view is pinned to its own
// database; a trigger whose ON table now resolves to a TEMP object is re-parsed
// as a TEMP trigger on it, unless ON names its database (issue #827).
func TestAlterRenameTempShadow827(t *testing.T) {
	t.Setenv("COMPAT_ERRTEXT", "1")
	schemas := []string{
		"SELECT type, name, tbl_name, sql FROM sqlite_schema ORDER BY name",
		"SELECT type, name, tbl_name, sql FROM temp.sqlite_schema ORDER BY name",
	}
	with := func(stmts ...string) []string { return append(stmts, schemas...) }
	cases := []struct {
		name  string
		stmts []string
	}{
		{"1 qualified ON main", with(
			"CREATE TABLE m(x,y)", "CREATE TABLE n(v)",
			"CREATE TRIGGER tr AFTER INSERT ON main.m BEGIN INSERT INTO n VALUES(new.y); END",
			"CREATE TEMP TABLE x(x)",
			"ALTER TABLE m RENAME TO x",
			"INSERT INTO main.x VALUES(1, 2)", "SELECT * FROM n",
		)},
		{"1 unqualified ON", with(
			"CREATE TABLE m(x,y)", "CREATE TABLE n(v)",
			"CREATE TRIGGER tr AFTER INSERT ON m BEGIN INSERT INTO n VALUES(new.y); END",
			"CREATE TEMP TABLE x(x)",
			"ALTER TABLE m RENAME TO x",
		)},
		{"1 qualified ON main, before", with(
			"CREATE TABLE m(x,y)", "CREATE TABLE n(v)",
			"CREATE TRIGGER tr BEFORE INSERT ON main.m BEGIN INSERT INTO n VALUES(new.y); END",
			"CREATE TEMP VIEW x AS SELECT 1 AS x",
			"ALTER TABLE m RENAME TO x",
			"INSERT INTO main.x VALUES(1, 2)", "SELECT * FROM n",
		)},
		{"2 unrelated trigger, temp table shadow", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TRIGGER tr AFTER INSERT ON o BEGIN SELECT new.k; END",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
		)},
		{"2b unrelated trigger, temp view shadow", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TRIGGER tr AFTER INSERT ON o BEGIN SELECT new.k; END",
			"CREATE TEMP VIEW o AS SELECT 1 AS k",
			"ALTER TABLE m RENAME TO y",
		)},
		{"2 before trigger, temp view shadow", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TRIGGER tr BEFORE DELETE ON o BEGIN SELECT old.k; END",
			"CREATE TEMP VIEW o AS SELECT 1 AS k",
			"ALTER TABLE m RENAME TO y",
		)},
		{"2 shadow that fits", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)", "CREATE TABLE n(v)",
			"CREATE TRIGGER tr AFTER INSERT ON o BEGIN INSERT INTO n VALUES(new.k); END",
			"CREATE TEMP TABLE o(k)",
			"ALTER TABLE m RENAME TO y",
			"INSERT INTO main.o VALUES(1)", "INSERT INTO o VALUES(2)", "SELECT * FROM n",
		)},
		{"2 when clause column missing", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TRIGGER tr AFTER UPDATE ON o WHEN new.k > 0 BEGIN SELECT 1; END",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
		)},
		{"2 body names the shadowed table", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)", "CREATE TABLE p(j)",
			"CREATE TRIGGER tr AFTER INSERT ON p BEGIN INSERT INTO o SELECT k FROM o; END",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
			"INSERT INTO main.o VALUES(1)", "INSERT INTO p VALUES(1)", "SELECT * FROM main.o",
		)},
		{"2 qualified ON main", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TRIGGER tr AFTER INSERT ON main.o BEGIN SELECT new.k; END",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
		)},
		{"2 temp vtab shadow", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TRIGGER tr AFTER INSERT ON o BEGIN SELECT new.k; END",
			"CREATE VIRTUAL TABLE temp.o USING fts4(k)",
			"ALTER TABLE m RENAME TO y",
		)},
		{"2 instead of trigger, temp table shadow", with(
			"CREATE TABLE m(x)", "CREATE VIEW vo AS SELECT 1 AS k",
			"CREATE TRIGGER tr INSTEAD OF INSERT ON vo BEGIN SELECT new.k; END",
			"CREATE TEMP TABLE vo(k)",
			"ALTER TABLE m RENAME TO y",
		)},
		{"2 instead of trigger, temp view shadow", with(
			"CREATE TABLE m(x)", "CREATE VIEW vo AS SELECT 1 AS k",
			"CREATE TRIGGER tr INSTEAD OF INSERT ON vo BEGIN SELECT new.k; END",
			"CREATE TEMP VIEW vo AS SELECT 2 AS z",
			"ALTER TABLE m RENAME TO y",
		)},
		{"2 instead of trigger, temp view that fits", with(
			"CREATE TABLE m(x)", "CREATE VIEW vo AS SELECT 1 AS k",
			"CREATE TRIGGER tr INSTEAD OF INSERT ON vo BEGIN SELECT new.k; END",
			"CREATE TEMP VIEW vo AS SELECT 2 AS k",
			"ALTER TABLE m RENAME TO y",
		)},
		{"2 trigger on the renamed table, shadow elsewhere", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TRIGGER tr AFTER INSERT ON o BEGIN SELECT new.k; END",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE o RENAME TO y",
		)},
		{"2 attached trigger", with(
			"ATTACH '' AS aux",
			"CREATE TABLE m(x)", "CREATE TABLE aux.o(k)", "CREATE TABLE aux.p(k)",
			"CREATE TRIGGER aux.tr AFTER INSERT ON o BEGIN SELECT new.k; END",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
			"ALTER TABLE aux.p RENAME TO q",
			"SELECT type, name, tbl_name, sql FROM aux.sqlite_schema ORDER BY name",
		)},
		{"2 attached trigger on the renamed table", with(
			"ATTACH '' AS aux",
			"CREATE TABLE aux.p(k)", "CREATE TABLE aux.n(v)",
			"CREATE TRIGGER aux.tr AFTER INSERT ON p BEGIN INSERT INTO n VALUES(new.k); END",
			"CREATE TEMP TABLE q(z)",
			"ALTER TABLE aux.p RENAME TO q",
			"SELECT type, name, tbl_name, sql FROM aux.sqlite_schema ORDER BY name",
		)},
		{"2 attached trigger on the renamed table, shadow fits", with(
			"ATTACH '' AS aux",
			"CREATE TABLE aux.p(k)", "CREATE TABLE aux.n(v)",
			"CREATE TRIGGER aux.tr AFTER INSERT ON p BEGIN INSERT INTO n VALUES(new.k); END",
			"CREATE TEMP TABLE q(k)",
			"ALTER TABLE aux.p RENAME TO q",
			"INSERT INTO aux.q VALUES(3)", "SELECT * FROM aux.n",
			"SELECT type, name, tbl_name, sql FROM aux.sqlite_schema ORDER BY name",
		)},
		{"4 attached index on the shadowed table", with(
			"ATTACH '' AS aux",
			"CREATE TABLE aux.o(k)", "CREATE INDEX aux.oi ON o(k)", "CREATE TABLE aux.p(k)",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE aux.p RENAME TO q",
			"SELECT type, name, tbl_name, sql FROM aux.sqlite_schema ORDER BY name",
		)},
		{"3 attached view over the shadowed name", with(
			"ATTACH '' AS aux",
			"CREATE TABLE aux.o(k)", "CREATE VIEW aux.vo AS SELECT k FROM o", "CREATE TABLE aux.p(k)",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE aux.p RENAME TO q",
			"SELECT type, name, tbl_name, sql FROM aux.sqlite_schema ORDER BY name",
		)},
		{"2 temp trigger", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TEMP TRIGGER tr AFTER INSERT ON main.o BEGIN SELECT new.k; END",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
		)},
		{"2 unqualified temp trigger on a main table", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TEMP TRIGGER tr AFTER INSERT ON o BEGIN SELECT new.k; END",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
		)},
		{"2 unqualified temp trigger on a main table, temp view shadow", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TEMP TRIGGER tr BEFORE INSERT ON o BEGIN SELECT new.k; END",
			"CREATE TEMP VIEW o AS SELECT 1 AS k",
			"ALTER TABLE m RENAME TO y",
		)},
		{"3 view over the shadowed name", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)", "INSERT INTO o VALUES(4)",
			"CREATE VIEW vo AS SELECT k FROM o",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
			"SELECT * FROM vo",
		)},
		{"3 view subqueries over the shadowed name", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)", "INSERT INTO o VALUES(4)",
			"CREATE VIEW vo AS SELECT (SELECT k FROM o) AS a, d.k FROM (SELECT k FROM o) AS d WHERE d.k IN (SELECT k FROM o) AND EXISTS (SELECT 1 FROM o WHERE k=4)",
			"CREATE VIEW vw AS WITH c AS (SELECT k FROM o) SELECT k FROM c UNION ALL SELECT k FROM o",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
			"SELECT * FROM vo", "SELECT * FROM vw",
		)},
		{"3 view over a temp view shadow", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)", "INSERT INTO o VALUES(4)",
			"CREATE VIEW vo AS SELECT k FROM o",
			"CREATE TEMP VIEW o AS SELECT 1 AS z",
			"ALTER TABLE m RENAME TO y",
			"SELECT * FROM vo",
		)},
		{"3 temp view over the shadowed name", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TEMP VIEW tv AS SELECT k FROM o",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
		)},
		{"4 index on the shadowed table", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)", "CREATE INDEX oi ON o(k)",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
		)},
		{"4 index on the shadowed table that fits", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)", "CREATE INDEX oi ON o(k)",
			"CREATE TEMP TABLE o(k)",
			"ALTER TABLE m RENAME TO y",
			"PRAGMA integrity_check",
		)},
		{"4 index on the shadowed table, temp view shadow", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)", "CREATE INDEX oi ON o(k)",
			"CREATE TEMP VIEW o AS SELECT 1 AS k",
			"ALTER TABLE m RENAME TO y",
		)},
		{"4 index on the renamed table, temp holds the old name", with(
			"CREATE TABLE m(x)", "CREATE INDEX mi ON m(x)",
			"CREATE TEMP TABLE m(z)",
			"ALTER TABLE main.m RENAME TO y",
		)},
		{"legacy 2b temp view shadow", with(
			"PRAGMA legacy_alter_table=ON",
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TRIGGER tr AFTER INSERT ON o BEGIN SELECT new.k; END",
			"CREATE TEMP VIEW o AS SELECT 1 AS k",
			"ALTER TABLE m RENAME TO y",
		)},
		{"legacy 2 temp table shadow", with(
			"PRAGMA legacy_alter_table=ON",
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TRIGGER tr AFTER INSERT ON o BEGIN SELECT new.k; END",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME TO y",
		)},
		{"rename column, unrelated trigger shadowed", with(
			"CREATE TABLE m(x)", "CREATE TABLE o(k)",
			"CREATE TRIGGER tr AFTER INSERT ON o BEGIN SELECT new.k; END",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m RENAME x TO x2",
		)},
		{"drop column, unrelated view over the shadowed name", with(
			"CREATE TABLE m(x, w)", "CREATE TABLE o(k)",
			"CREATE VIEW vo AS SELECT k FROM o",
			"CREATE TEMP TABLE o(z)",
			"ALTER TABLE m DROP COLUMN w",
			"SELECT * FROM vo",
		)},
	}
	withAndWithoutJIT(t, func(t *testing.T) {
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) { differ(t, c.name, c.stmts) })
		}
	})
}
