package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestVacuumAttached(t *testing.T) {
	dir := t.TempDir()
	aux := filepath.Join(dir, "aux.musq")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", filepath.Join(dir, "main.musq"))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		if _, err := db.Exec("ATTACH '" + aux + "' AS aux"); err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	for _, q := range []string{
		"CREATE TABLE aux.t(a)",
		"INSERT INTO aux.t VALUES(1),(2),(3)",
		"DELETE FROM aux.t WHERE a=2",
		"VACUUM aux",
		`VACUUM "aux"`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	check := func() {
		t.Helper()
		var got string
		if err := db.QueryRow("SELECT group_concat(rowid||':'||a) FROM aux.t").Scan(&got); err != nil || got != "1:1,2:3" {
			t.Fatalf("aux.t = %q, %v", got, err)
		}
	}
	check()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	check()
}
