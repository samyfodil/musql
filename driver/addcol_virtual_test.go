package driver

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// ADD COLUMN ... DEFAULT after a VIRTUAL generated column read the default as
// NULL for rows written before it (or the virtual column's value for later
// rows). Expected rows are what C SQLite 3.53.3 answers; the database is closed
// and reopened between every statement so the committed form is what is read.
func TestAddColumnDefaultAfterVirtualColumn(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.musq")
	steps := []string{
		`CREATE TABLE q(id INTEGER PRIMARY KEY, a INT)`,
		`INSERT INTO q(a) VALUES (1),(2)`,
		`ALTER TABLE q ADD COLUMN gv INT AS (a*2)`,
		`ALTER TABLE q ADD COLUMN t TEXT DEFAULT 'x'`,
		`INSERT INTO q(a) VALUES (3)`,
		`ALTER TABLE q ADD COLUMN gw INT AS (a+10)`,
		`ALTER TABLE q ADD COLUMN u INT DEFAULT 7`,
		`INSERT INTO q(a,t) VALUES (4,'y')`,
		`UPDATE q SET a=a+1 WHERE id=1`,
		`UPDATE q SET t='z' WHERE id=2`,
		`DELETE FROM q WHERE id=3`,
	}
	for _, reopen := range []bool{false, true} {
		path := p + fmt.Sprint(reopen)
		var db *sql.DB
		open := func() {
			var err error
			if db, err = sql.Open("sqlite", path); err != nil {
				t.Fatal(err)
			}
			db.SetMaxOpenConns(1)
		}
		open()
		for _, s := range steps {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			if reopen {
				db.Close()
				open()
			}
		}
		rows, err := db.Query(`SELECT id,a,gv,t,gw,u FROM q ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var id, a, gv, gw, u int
			var tt string
			if err := rows.Scan(&id, &a, &gv, &tt, &gw, &u); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("%d %d %d %s %d %d", id, a, gv, tt, gw, u))
		}
		rows.Close()
		want := []string{"1 2 4 x 12 7", "2 2 4 z 12 7", "4 4 8 y 14 7"}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("reopen=%v: got %v want %v", reopen, got, want)
		}
		db.Close()
	}
}
