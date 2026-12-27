package driver

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/samyfodil/musql/engine"
)

// TestCTASSeriesParams: the column-at-a-time CREATE TABLE AS over
// generate_series binds its parameters afresh each run.
func TestCTASSeriesParams(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for i, a := range [][3]int{{1000, 7, 3}, {20, 500, 0}} {
		if _, err := db.Exec(`CREATE TABLE t AS SELECT value + ? AS v FROM generate_series(1, ?) WHERE value > ?`, a[1], a[0], a[2]); err != nil {
			t.Fatal(err)
		}
		t.Logf("run %d: built by column: %d", i, engine.CTASSeriesHitsForTest())
		n := a[0] - a[2]
		if got, want := count(t, db, `SELECT count(*) FROM t`), n; got != want {
			t.Fatalf("run %d: %d rows, want %d", i, got, want)
		}
		if got, want := count(t, db, `SELECT sum(v) FROM t`), n*(a[2]+1+a[0])/2+n*a[1]; got != want {
			t.Fatalf("run %d: sum %d, want %d", i, got, want)
		}
		if _, err := db.Exec(`DROP TABLE t`); err != nil {
			t.Fatal(err)
		}
	}
}
