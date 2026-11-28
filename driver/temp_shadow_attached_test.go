package driver_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/samyfodil/musql/driver"
)

// An unqualified name resolves TEMP first, so a temp table must shadow a
// same-named table in an ATTACHed database (and main) for writes too.
func TestTempTableShadowsAttachedTable(t *testing.T) {
	db, err := sql.Open("musql", filepath.Join(t.TempDir(), "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, s := range []string{
		`ATTACH ':memory:' AS m2`,
		`CREATE TABLE m2.q(x,y)`,
		`CREATE TEMP TABLE q(x)`,
		`INSERT INTO q VALUES(1)`,
		`UPDATE q SET x=x+1`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var temp, att int
	if err := db.QueryRow(`SELECT x FROM temp.q`).Scan(&temp); err != nil || temp != 2 {
		t.Fatalf("temp.q x = %d, %v; want 2", temp, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM m2.q`).Scan(&att); err != nil || att != 0 {
		t.Fatalf("m2.q count = %d, %v; want 0", att, err)
	}
}
