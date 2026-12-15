package driver_test

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func openOne(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("musql", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	return db
}

func execAll(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func concat(t *testing.T, db *sql.DB, q string) string {
	t.Helper()
	var s sql.NullString
	if err := db.QueryRow(q).Scan(&s); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return s.String
}

// One transaction over TEMP, main and an attachment rolls back as a whole: the
// TEMP write is undone with the others.
func TestAttachTempRollbackTogether(t *testing.T) {
	for _, aux := range []string{":memory:", filepath.Join(t.TempDir(), "aux.db")} {
		db := openOne(t, filepath.Join(t.TempDir(), "main.db"))
		execAll(t, db,
			`ATTACH '`+aux+`' AS m2`,
			`CREATE TABLE m2.z(a)`,
			`CREATE TABLE m(a)`,
			`CREATE TEMP TABLE q(x)`,
			`INSERT INTO q VALUES(1)`,
			`BEGIN`,
			`INSERT INTO q VALUES(40)`,
			`INSERT INTO m2.z VALUES(1)`,
			`INSERT INTO m VALUES(1)`,
			`ROLLBACK`,
		)
		for q, want := range map[string]string{
			`SELECT group_concat(x) FROM q`:    "1",
			`SELECT group_concat(a) FROM m2.z`: "",
			`SELECT group_concat(a) FROM m`:    "",
		} {
			if got := concat(t, db, q); got != want {
				t.Errorf("aux=%s: %s = %q, want %q", aux, q, got, want)
			}
		}
	}
}
