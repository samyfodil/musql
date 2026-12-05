package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestExprIndexSeekOrderNotGuessed: a WHERE term on an expression index's key
// lets C SQLite seek that index (exprMightBeIndexed, whereScanInitIndexExpr),
// visiting rows in key order. The plan port builds no such seek, so an
// order-sensitive result must either be C's (3.53.3, below) or a clean decline
// -- never the rowid order it used to answer.
func TestExprIndexSeekOrderNotGuessed(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{
		`CREATE TABLE t(a INTEGER, b, d TEXT, e REAL)`,
		`CREATE INDEX i1 ON t(a+1)`,
		`INSERT INTO t VALUES(1,1,'x',1),(2,1,'y',1),(0,5,'z',2)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(s, err)
		}
	}
	for q, want := range map[string]string{
		`SELECT d FROM t WHERE a+1>0 LIMIT 1`:                 "z",
		`SELECT (SELECT d FROM t WHERE a+1>0)`:                "z",
		`SELECT group_concat(d) FROM t WHERE a+1=1 OR a+1=3`:  "z,y",
		`SELECT group_concat(d) FROM t WHERE a+1 IN (1,2,3)`:  "z,x,y",
		`SELECT group_concat(d) FROM t WHERE 0 < a+1 AND e>0`: "z,x,y",
	} {
		var got string
		if err := db.QueryRow(q).Scan(&got); err == nil && got != want {
			t.Errorf("%s = %q, want %q or a decline", q, got, want)
		}
	}
	// No term on the key expression: still answered, in rowid order. A bare
	// scalar subquery term mentioning it is no seek term either.
	for _, q := range []string{
		`SELECT group_concat(d) FROM t WHERE a>-1`,
		`SELECT group_concat(d) FROM t WHERE (SELECT t.a+1 > 0)`,
	} {
		var got string
		if err := db.QueryRow(q).Scan(&got); err != nil || got != "x,y,z" {
			t.Errorf("%s = %q, %v; want x,y,z", q, got, err)
		}
	}
}
