package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestDistinctOrderByRepresentative: "SELECT DISTINCT ... ORDER BY" keeps the
// FIRST-scanned duplicate, so over a NOCASE column 'a' and 'A' are one row
// whose spelling is the arrival order's. With an index C SQLite seeks (here
// c <= 'x' on u(c,d)) the planner does not decide that order, and the answer
// must be C's (3.53.3, below) or a clean decline -- never the rowid-order
// survivor it used to give. Without a risky duplicate it is still answered.
func TestDistinctOrderByRepresentative(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{
		`CREATE TABLE u(a INTEGER, c TEXT, d TEXT COLLATE NOCASE)`,
		`CREATE INDEX j2 ON u(c,d)`,
		`INSERT INTO u VALUES(0,'x','a'),(0,'X','A'),(1,'X','b')`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(s, err)
		}
	}
	all := func(q string) (string, error) {
		rows, err := db.Query(q)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		out := ""
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				return "", err
			}
			out += d + ";"
		}
		return out, rows.Err()
	}
	for q, want := range map[string]string{
		`SELECT DISTINCT d FROM u WHERE c <= 'x' ORDER BY 1`:                     "A;b;",
		`SELECT d FROM (SELECT DISTINCT a,d FROM u WHERE c <= 'x' ORDER BY 2,1)`: "A;b;",
	} {
		if got, err := all(q); err == nil && got != want {
			t.Errorf("%s = %q, want %q or a decline", q, got, want)
		}
	}
	// select.c tag-select-0500: ORDER BY == select list runs as GROUP BY, so
	// these are answered, with C's survivor.
	for q, want := range map[string]string{
		`SELECT DISTINCT d FROM u WHERE c <= 'x' ORDER BY 1`:                       "A;b;",
		`SELECT DISTINCT d FROM u WHERE c <= 'x' ORDER BY d DESC`:                  "b;A;",
		`SELECT d FROM (SELECT DISTINCT d, a FROM u WHERE c <= 'x' ORDER BY 1, 2)`: "A;b;",
	} {
		if got, err := all(q); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", q, got, err, want)
		}
	}
	// Only byte-identical duplicates: nothing depends on the order.
	if got, err := all(`SELECT DISTINCT c FROM u WHERE c <= 'x' ORDER BY 1`); err != nil || got != "X;x;" {
		t.Errorf("DISTINCT c = %q, %v; want X;x;", got, err)
	}
	// The GROUP BY form sorts by the select item's explicit COLLATE, and a
	// key outside the select list sorts the lowest rowid of each group when
	// every index's keys are select-list columns: any b-tree C walks then
	// visits equal keys in rowid order.
	for _, s := range []string{
		`CREATE TABLE r(c0 COLLATE RTRIM)`,
		`INSERT INTO r VALUES('b'),('B '),(NULL),('A')`,
		`CREATE TABLE g(id INTEGER PRIMARY KEY, k INTEGER, h)`,
		`CREATE INDEX gk ON g(k)`,
		`INSERT INTO g VALUES(1,1,9),(3,2,0),(5,1,0),(7,2,5)`,
		`CREATE TABLE t181(a)`,
		`CREATE TABLE t182(b,c)`,
		`INSERT INTO t181 VALUES(1),(1),(1),(1),(1)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(s, err)
		}
	}
	for q, want := range map[string]string{
		`SELECT DISTINCT c0 COLLATE NOCASE FROM r WHERE c0 NOT NULL ORDER BY 1`: "A;b;B ;",
		`SELECT DISTINCT k FROM g ORDER BY -id`:                                 "2;1;",
		// where.test where-18.4: dropped twins byte-identical in their ORDER BY key too.
		`SELECT DISTINCT a FROM t181 LEFT JOIN t182 ON a=b ORDER BY +c`: "1;",
	} {
		if got, err := all(q); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", q, got, err, want)
		}
	}
}
