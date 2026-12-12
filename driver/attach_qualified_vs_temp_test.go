package driver_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/samyfodil/musql/driver"
)

// A schema qualifier names one database: once a TEMP table q holds rows,
// m2.q must still resolve to the attached table for reads and writes.
func TestAttachedQualifierNotShadowedByTemp(t *testing.T) {
	db, err := sql.Open("musql", filepath.Join(t.TempDir(), "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(s string) {
		t.Helper()
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	count := func(q string, want int) {
		t.Helper()
		var n int
		if err := db.QueryRow(q).Scan(&n); err != nil || n != want {
			t.Fatalf("%s = %d, %v; want %d", q, n, err, want)
		}
	}
	exec(`ATTACH ':memory:' AS m2`)
	exec(`CREATE TABLE m2.q(x,y)`)
	exec(`INSERT INTO m2.q VALUES(1,'a'),(2,'b'),(3,'c')`)
	exec(`CREATE TEMP TABLE q(x)`)
	exec(`INSERT INTO temp.q VALUES(1)`)
	count(`SELECT count(*) FROM temp.q`, 1)
	count(`SELECT count(*) FROM m2.q`, 3)
	exec(`INSERT INTO m2.q VALUES(100,'t')`)
	count(`SELECT count(*) FROM m2.q`, 4)
	count(`SELECT count(*) FROM m2.q a JOIN temp.q b ON a.x=b.x`, 1)
	exec(`BEGIN`)
	exec(`INSERT INTO m2.q VALUES(101,'u')`)
	count(`SELECT count(*) FROM m2.q`, 5)
	exec(`ROLLBACK`)
	count(`SELECT count(*) FROM m2.q`, 4)
	exec(`UPDATE m2.q SET y='z' WHERE x=100`)
	exec(`DELETE FROM m2.q WHERE x=1`)
	count(`SELECT count(*) FROM m2.q`, 3)
	count(`SELECT count(*) FROM temp.q`, 1)
}

// An UNQUALIFIED write goes to the TEMP table (it shadows the attached table
// of the same name), and after it every m2.-qualified statement still reaches
// the attached table, inside and outside a transaction.
func TestAttachedQualifierAfterUnqualifiedTempWrite(t *testing.T) {
	db, err := sql.Open("musql", filepath.Join(t.TempDir(), "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(s string) {
		t.Helper()
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	count := func(q string, want int) {
		t.Helper()
		var n int
		if err := db.QueryRow(q).Scan(&n); err != nil || n != want {
			t.Fatalf("%s = %d, %v; want %d", q, n, err, want)
		}
	}
	exec(`CREATE TABLE p(id INTEGER PRIMARY KEY, sku TEXT)`)
	exec(`INSERT INTO p(sku) VALUES('a'),('b'),('c'),('d'),('e'),('f')`)
	exec(`ATTACH ':memory:' AS m2`)
	exec(`CREATE TABLE m2.q(x,y)`)
	exec(`INSERT INTO m2.q SELECT id,sku FROM p`)
	exec(`CREATE TEMP TABLE q(x)`)
	exec(`INSERT INTO q VALUES(1)`)
	count(`SELECT count(*) FROM q`, 1)
	count(`SELECT count(*) FROM temp.q`, 1)
	count(`SELECT count(*) FROM m2.q`, 6)
	exec(`BEGIN`)
	exec(`INSERT INTO m2.q VALUES(100,'t')`)
	count(`SELECT count(*) FROM m2.q`, 7)
	exec(`INSERT INTO p(sku) VALUES('t')`)
	exec(`ROLLBACK`)
	count(`SELECT count(*) FROM m2.q`, 6)
	count(`SELECT count(*) FROM p`, 6)
	count(`SELECT count(*) FROM q`, 1)
}
