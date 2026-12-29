package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestTempCacheSizeAfterSchemaReset(t *testing.T) {
	const (
		size = "PRAGMA temp.cache_size"
		main = "CREATE TABLE m(a); "
		temp = main + "CREATE TEMP TABLE x(a); " + size + "; "
	)
	var cases []string
	for _, reset := range []string{
		"VACUUM",
		"ALTER TABLE m RENAME TO m2",
		"ALTER TABLE x RENAME TO x2",
		"BEGIN; CREATE TABLE q(a); ROLLBACK",
		"BEGIN; CREATE TEMP TABLE y(a); ROLLBACK",
		"SAVEPOINT s; CREATE TABLE q(a); ROLLBACK TO s; RELEASE s",
		"PRAGMA writable_schema=RESET",

		"VACUUM main",
		"VACUUM INTO 'DIR/copy.db'",
		"ATTACH 'DIR/aux.db' AS aux; VACUUM aux",
		"ALTER TABLE m ADD COLUMN b",
		"ALTER TABLE m RENAME a TO b",
		"ALTER TABLE m ADD COLUMN b; ALTER TABLE m DROP COLUMN b",
		"ATTACH 'DIR/aux.db' AS aux; CREATE TABLE aux.n(a); ALTER TABLE aux.n RENAME TO n2",
		"BEGIN; DROP TABLE m; ROLLBACK",
		"BEGIN; CREATE INDEX i ON m(a); ROLLBACK",
		"BEGIN; CREATE VIEW v AS SELECT 1; ROLLBACK",
		"BEGIN; CREATE TRIGGER r AFTER INSERT ON m BEGIN SELECT 1; END; ROLLBACK",
		"BEGIN; CREATE VIRTUAL TABLE f USING fts4(b); ROLLBACK",
		"BEGIN; ANALYZE; ROLLBACK",
		"BEGIN; ALTER TABLE m ADD COLUMN b; " + size + "=0; ROLLBACK",
		"ATTACH 'DIR/aux.db' AS aux; BEGIN; CREATE TABLE aux.n(a); ROLLBACK",
		"BEGIN; CREATE TABLE q(a); SAVEPOINT s; ROLLBACK TO s; COMMIT",
		"BEGIN; SAVEPOINT s; CREATE TABLE q(a); RELEASE s; ROLLBACK",
		"SAVEPOINT s; CREATE TABLE q(a); ROLLBACK",
		"CREATE UNIQUE INDEX i ON m(a); INSERT INTO m VALUES(1); BEGIN; CREATE TABLE q(a); INSERT OR ROLLBACK INTO m VALUES(1)",
		"ATTACH 'DIR/no/such.db' AS z",
		"BEGIN; CREATE TABLE q(a); CREATE TRIGGER r AFTER INSERT ON q BEGIN SELECT RAISE(ROLLBACK, 'x'); END; INSERT INTO q VALUES(1)",
		"BEGIN; PRAGMA schema_version=99; ROLLBACK",
		"BEGIN; CREATE VIEW v AS SELECT 1; COMMIT; BEGIN; DROP VIEW v; ROLLBACK",

		// No reset.
		"VACUUM temp",
		"BEGIN; VACUUM; COMMIT",
		"CREATE TABLE q(a)",
		"BEGIN; CREATE TABLE q(a); COMMIT",
		"BEGIN; INSERT INTO m VALUES(1); ROLLBACK",
		"BEGIN; CREATE TABLE IF NOT EXISTS m(a); ROLLBACK",
		"SAVEPOINT s; CREATE TABLE q(a); RELEASE s",
		"SAVEPOINT s; INSERT INTO m VALUES(1); ROLLBACK TO s; RELEASE s",
		"PRAGMA writable_schema=ON; PRAGMA writable_schema=OFF",
		"ALTER TABLE m RENAME TO m",
		"ALTER TABLE m DROP COLUMN zz",
		"ATTACH 'DIR/aux.db' AS main",
	} {
		cases = append(cases,
			temp+reset+"; "+size+"; SELECT * FROM pragma_cache_size('temp')",
			main+size+"; "+reset+"; "+size,
			// temp is not open at the reset.
			main+reset+"; "+size,
			main+reset+"; CREATE TEMP TABLE y(a); "+size,
			temp+size+"=55; "+reset+"; "+size,
			temp+size+"=0; "+reset+"; "+size,
		)
	}
	for _, alter := range []string{
		"ALTER TABLE m RENAME TO m2",
		"ALTER TABLE m RENAME a TO b",
		"ALTER TABLE m ADD COLUMN b",
	} {
		cases = append(cases, main+alter+"; PRAGMA database_list")
	}
	diffStatements(t, cases)
}

func TestTempCacheSizeAfterTxRollback(t *testing.T) {
	for _, ddl := range []string{"CREATE TABLE q(a)", "CREATE TEMP TABLE q(a)", "SELECT 1"} {
		var got [2]string
		for i, drv := range []string{"sqlite3", "sqlite"} {
			db, err := sql.Open(drv, filepath.Join(t.TempDir(), "t.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			size := func() {
				_, rows, err := queryAll(db, "PRAGMA temp.cache_size")
				got[i] += fmt.Sprint(rows, err != nil)
			}
			size()
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ddl); err != nil {
				t.Fatal(err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			size()
		}
		if got[0] != got[1] {
			t.Errorf("%s: C %s, musql %s", ddl, got[0], got[1])
		}
	}
}
