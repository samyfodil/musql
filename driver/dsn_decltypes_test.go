package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// "_decltypes=1" in the DSN is Conn.ReportDeclTypes: ColumnTypes answers each
// column's declared type, which mattn/go-sqlite3 always does (it answers
// "INTEGER", "TEXT", "DATETIME" for the columns below; "" for an expression).
func TestDSNDeclTypes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.musq")
	for _, tc := range []struct {
		dsn  string
		want []string
	}{
		{path, []string{"", "", "", ""}},
		{path + "?_decltypes=1", []string{"INTEGER", "TEXT", "DATETIME", ""}},
	} {
		db, err := sql.Open("sqlite", tc.dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS t(id INTEGER PRIMARY KEY, n TEXT, ts DATETIME)`); err != nil {
			t.Fatal(err)
		}
		rows, err := db.Query(`SELECT id, n, ts, 1+1 FROM t`)
		if err != nil {
			t.Fatal(err)
		}
		cts, err := rows.ColumnTypes()
		if err != nil {
			t.Fatal(err)
		}
		for i, c := range cts {
			if got := c.DatabaseTypeName(); got != tc.want[i] {
				t.Errorf("%s: column %d: got %q want %q", tc.dsn, i, got, tc.want[i])
			}
		}
		rows.Close()
		db.Close()
	}
}
