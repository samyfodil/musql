package driver_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/samyfodil/musql/driver"
)

// UPDATE OR IGNORE moving several rows onto one UNIQUE key keeps the row C
// visits first, in its one-pass plan's order (index t(d,a) here: a=-1, rowid
// 6), not rowid order (rowid 4). Expected values are C SQLite 3.53.3's.
func TestUpdateOrIgnoreCollisionKeepsCsRow(t *testing.T) {
	db, err := sql.Open("musql", filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, s := range []string{
		`CREATE TABLE t(a INTEGER,b,c TEXT,d TEXT COLLATE NOCASE,e REAL)`,
		`CREATE UNIQUE INDEX i3 ON t(c) WHERE c IS NOT NULL`,
		`CREATE INDEX i2 ON t(d,a)`,
		`INSERT INTO t(rowid,a,b,c,d,e) VALUES(1,1,'p',NULL,'b',1),(2,2,'q',NULL,'c',2),(3,3,'r',NULL,'B',3),(4,2.5,'s',NULL,'',4),(5,5,'u',NULL,'z',5),(6,-1,'v',NULL,'',6),(7,2,'w',NULL,'',7)`,
		`UPDATE OR IGNORE t SET c=d, b='x' WHERE d < 'A'`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	rows, err := db.Query(`SELECT rowid, b, ifnull(c,'NULL') FROM t ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id int
		var b, c string
		if err := rows.Scan(&id, &b, &c); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d:%s:%s", id, b, c))
	}
	want := "1:p:NULL 2:q:NULL 3:r:NULL 4:s:NULL 5:u:NULL 6:x: 7:w:NULL"
	if g := strings.Join(got, " "); g != want {
		t.Fatalf("got  %s\nwant %s", g, want)
	}
}

// The same rule for a column-level "UNIQUE ON CONFLICT IGNORE" with no OR
// clause: C walks index uy (y=10 first), so rowid 2 takes x=9.
func TestUpdateConstraintIgnoreCollisionKeepsCsRow(t *testing.T) {
	db, err := sql.Open("musql", filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, s := range []string{
		`CREATE TABLE u(x UNIQUE ON CONFLICT IGNORE, y INT)`, `CREATE INDEX uy ON u(y)`,
		`INSERT INTO u VALUES(1,30),(2,10),(3,20)`, `UPDATE u SET x=9 WHERE y > 5`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var id int
	if err := db.QueryRow(`SELECT rowid FROM u WHERE x=9`).Scan(&id); err != nil || id != 2 {
		t.Fatalf("row with x=9 = %d, %v; want rowid 2", id, err)
	}
}
