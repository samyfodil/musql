package compat

import "testing"

// TestAlterRenameToNameInOtherSchema pins sqlite3AlterRenameTable's collision
// check, which looks for the new name only in the renamed table's own database
// (#803): main and temp may each hold it.
func TestAlterRenameToNameInOtherSchema(t *testing.T) {
	const schemas = `SELECT 'main', type, name, tbl_name, sql FROM main.sqlite_schema UNION ALL SELECT 'temp', type, name, tbl_name, sql FROM temp.sqlite_schema ORDER BY 1, 2, 3`
	for _, c := range []struct {
		name  string
		stmts []string
	}{
		{"main-to-temp-table", []string{
			`CREATE TABLE m(x UNIQUE)`,
			`INSERT INTO m VALUES(1)`,
			`CREATE TEMP TABLE x(a UNIQUE)`,
			`CREATE INDEX temp.xi ON x(a)`,
			`INSERT INTO x VALUES(2)`,
			`ALTER TABLE m RENAME TO x`,
			schemas,
			`SELECT * FROM x`,
			`SELECT * FROM main.x`,
			`INSERT INTO main.x VALUES(3)`,
			`INSERT INTO x VALUES(4)`,
			`SELECT * FROM main.x ORDER BY 1`,
			`SELECT * FROM temp.x ORDER BY 1`,
			`DROP TABLE x`,
			`SELECT * FROM x ORDER BY 1`,
		}},
		{"temp-to-main-table", []string{
			`CREATE TABLE m(x)`,
			`INSERT INTO m VALUES(1)`,
			`CREATE TEMP TABLE x(a)`,
			`INSERT INTO x VALUES(2)`,
			`ALTER TABLE x RENAME TO m`,
			schemas,
			`SELECT * FROM m`,
			`SELECT * FROM main.m`,
		}},
		{"main-to-temp-view", []string{
			`CREATE TABLE m(x)`,
			`CREATE TEMP VIEW x AS SELECT 5 AS a`,
			`ALTER TABLE m RENAME TO x`,
			schemas,
			`SELECT * FROM x`,
			`SELECT * FROM main.x`,
		}},
		{"main-to-temp-index", []string{
			`CREATE TABLE m(x)`,
			`CREATE TEMP TABLE y(a)`,
			`CREATE INDEX temp.x ON y(a)`,
			`ALTER TABLE m RENAME TO x`,
			schemas,
		}},
		{"main-view", []string{
			`CREATE TABLE m(x)`,
			`INSERT INTO m VALUES(1)`,
			`CREATE VIEW v AS SELECT x FROM m`,
			`CREATE TEMP TABLE x(a)`,
			`ALTER TABLE m RENAME TO x`,
			schemas,
			`SELECT * FROM v`,
		}},
		{"main-index-same-columns", []string{
			`CREATE TABLE m(x)`,
			`CREATE INDEX mi ON m(x) WHERE m.x > 0`,
			`INSERT INTO m VALUES(1)`,
			`CREATE TEMP TABLE x(a, x)`,
			`ALTER TABLE m RENAME TO x`,
			schemas,
			`SELECT * FROM main.x WHERE x > 0`,
		}},
		{"temp-view-reading-main-same-columns", []string{
			`CREATE TABLE m(x)`,
			`INSERT INTO m VALUES(1)`,
			`CREATE TEMP VIEW v AS SELECT x FROM m`,
			`CREATE TEMP TABLE x(x)`,
			`INSERT INTO x VALUES(2)`,
			`ALTER TABLE m RENAME TO x`,
			schemas,
			`SELECT * FROM v`,
		}},
		{"foreign-keys", []string{
			`CREATE TABLE m(x INTEGER PRIMARY KEY)`,
			`CREATE TABLE child(p REFERENCES m(x))`,
			`CREATE TEMP TABLE x(x INTEGER PRIMARY KEY)`,
			`CREATE TEMP TABLE tchild(p REFERENCES x(x))`,
			`ALTER TABLE m RENAME TO x`,
			schemas,
		}},
		{"autoincrement", []string{
			`CREATE TABLE m(x INTEGER PRIMARY KEY AUTOINCREMENT)`,
			`INSERT INTO m VALUES(9)`,
			`CREATE TEMP TABLE x(x INTEGER PRIMARY KEY AUTOINCREMENT)`,
			`INSERT INTO x VALUES(4)`,
			`ALTER TABLE m RENAME TO x`,
			`SELECT * FROM main.sqlite_sequence`,
			`SELECT * FROM temp.sqlite_sequence`,
		}},
		// The same name in the same database still collides.
		{"same-database", []string{
			`CREATE TABLE m(x)`,
			`CREATE TABLE n(x)`,
			`CREATE INDEX ni ON n(x)`,
			`CREATE VIEW nv AS SELECT 1`,
			`ALTER TABLE m RENAME TO n`,
			`ALTER TABLE m RENAME TO ni`,
			`ALTER TABLE m RENAME TO nv`,
			`CREATE TEMP TABLE a(x)`,
			`CREATE TEMP TABLE b(x)`,
			`ALTER TABLE a RENAME TO b`,
			schemas,
		}},
	} {
		differ(t, "alter-rename-scope-"+c.name, c.stmts)
	}
}

// TestAlterRenameUnderTempNameKeepsSchema: C fails these renames ("error in index
// mi after rename: no such column: x"), because the rewritten object finds the
// temp table under the new name. musql declines them, and both change nothing.
func TestAlterRenameUnderTempNameKeepsSchema(t *testing.T) {
	for name, object := range map[string]string{
		"index":     `CREATE INDEX o ON m(x)`,
		"trigger":   `CREATE TRIGGER o AFTER INSERT ON m BEGIN INSERT INTO log VALUES(new.x); END`,
		"temp-view": `CREATE TEMP VIEW o AS SELECT x FROM m`,
	} {
		differ(t, "alter-rename-under-temp-name-"+name, []string{
			`CREATE TABLE m(x)`,
			`CREATE TABLE log(v)`,
			object,
			`CREATE TEMP TABLE x(a)`,
			`ALTER TABLE m RENAME TO x`,
			`SELECT type, name, sql FROM main.sqlite_schema`,
			`SELECT type, name, sql FROM temp.sqlite_schema`,
			`SELECT x FROM m`,
		})
	}
}
