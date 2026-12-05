package driver

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// pragma_collation_list and pragma_data_version, as C SQLite 3.53.3 answers
// them (no hidden columns: an argument is "too many arguments").
func TestPragmaCollationListAndDataVersionTVF(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "p.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.Query(`SELECT seq, name FROM pragma_collation_list ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var seq int
		var n string
		rows.Scan(&seq, &n)
		got = append(got, fmt.Sprint(n, ":", seq))
	}
	rows.Close()
	if want := "[BINARY:2 NOCASE:1 RTRIM:0]"; fmt.Sprint(got) != want {
		t.Errorf("collation_list: got %v want %v", got, want)
	}
	var dv int
	if err := db.QueryRow(`SELECT data_version FROM pragma_data_version`).Scan(&dv); err != nil || dv != 1 {
		t.Errorf("data_version: %d %v", dv, err)
	}
	if _, err := db.Query(`SELECT * FROM pragma_collation_list('x')`); err == nil {
		t.Error("an argument to pragma_collation_list should fail")
	}
}
