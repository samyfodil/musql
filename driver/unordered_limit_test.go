package driver_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/samyfodil/musql/driver"
)

// LIMIT with no ORDER BY over a join whose row order musql cannot prove is C's
// (a catalog search shape): declined by default, answered in musql's
// own scan order with "?_unordered_limit=1". The rows must satisfy the WHERE.
func TestUnorderedLimitDSN(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	open := func(dsn string) *sql.DB {
		db, err := sql.Open("musql", dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		return db
	}
	db := open(path)
	for _, s := range []string{
		`CREATE TABLE i(id INTEGER PRIMARY KEY, vis INT, sk TEXT, c INT)`, `CREATE INDEX ic ON i(c)`, `CREATE INDEX iv ON i(vis)`,
		`CREATE TABLE v(id INTEGER PRIMARY KEY, item INT, name TEXT)`, `CREATE INDEX vi ON v(item)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(s, err)
		}
	}
	for k := 1; k <= 50; k++ {
		if _, err := db.Exec(`INSERT INTO i VALUES(?,?,?,?)`, k, k%2, fmt.Sprintf("x%d", k), 50-k); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO v VALUES(?,?,?)`, k, k, fmt.Sprintf("n%d", k)); err != nil {
			t.Fatal(err)
		}
	}
	const q = `SELECT i.id FROM i JOIN v ON v.item=i.id WHERE i.vis=1 AND (i.sk LIKE ? OR v.name LIKE ?) LIMIT 3`
	if _, err := db.Query(q, "%1%", "%1%"); err == nil || !strings.Contains(err.Error(), "not provably") {
		t.Fatalf("default: want the arrival-order decline, got %v", err)
	}
	db.Close()

	db = open(path + "?_unordered_limit=1")
	rows, err := db.Query(q, "%1%", "%1%")
	if err != nil {
		t.Fatalf("_unordered_limit=1: %v", err)
	}
	var got []int
	for rows.Next() {
		var a int
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		got = append(got, a)
	}
	rows.Close()
	if len(got) != 3 {
		t.Fatalf("got %v, want 3 rows", got)
	}
	for _, a := range got {
		if a%2 != 1 || !strings.Contains(fmt.Sprint(a), "1") {
			t.Fatalf("row id=%d does not satisfy the WHERE (got %v)", a, got)
		}
	}
	// With ORDER BY the answer is exact, knob or not.
	var first int
	if err := db.QueryRow(q[:len(q)-len(" LIMIT 3")]+` ORDER BY i.id LIMIT 1`, "%1%", "%1%").Scan(&first); err != nil || first != 1 {
		t.Fatalf("ORDER BY i.id LIMIT 1 = %d, %v; want 1", first, err)
	}
	db.Close()

	// A plan the opted-in connection cached must not answer for one that did not
	// opt in: the plan cache outlives a connection on the same file.
	db = open(path)
	defer db.Close()
	if _, err := db.Query(q, "%1%", "%1%"); err == nil || !strings.Contains(err.Error(), "not provably") {
		t.Fatalf("default after _unordered_limit=1: want the arrival-order decline, got %v", err)
	}
}
