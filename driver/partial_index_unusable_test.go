package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestPartialExprIndexNeverUsable: a partial expression index whose condition
// no WHERE term can imply is skipped by C SQLite's whereLoopAddBtree, so the
// plan is the rowid scan and order-sensitive results are answered instead of
// declined ("ARRIVAL ORDER is not provably C SQLite's"). Answers are C SQLite
// 3.53.3's. The usable case (WHERE b<2) must stay declined, not guessed.
func TestPartialExprIndexNeverUsable(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{
		`CREATE TABLE t(a INTEGER, b, d TEXT, e REAL)`,
		`CREATE INDEX i1 ON t(a+1) WHERE b<2`,
		`INSERT INTO t VALUES(1,1,'x',1),(2,1,'y',1),(0,5,'z',2)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(s, err)
		}
	}
	for q, want := range map[string]string{
		`SELECT group_concat(d) FROM t WHERE e = 1`:              "x,y",
		`SELECT d FROM t WHERE e = 1 LIMIT 1`:                    "x",
		`SELECT (SELECT d FROM t WHERE e = 1)`:                   "x",
		`SELECT group_concat(d) FROM t WHERE e = 1 OR a > 1`:     "x,y",
		`SELECT group_concat(d) FROM t WHERE a > 0 AND e < 9`:    "x,y",
		`SELECT group_concat(d) FROM t GROUP BY e HAVING e >= 1`: "x,y",
	} {
		var got string
		if err := db.QueryRow(q).Scan(&got); err != nil {
			t.Errorf("%s: %v", q, err)
		} else if got != want {
			t.Errorf("%s = %q, want %q", q, got, want)
		}
	}
	// b is in WHERE: the index may be usable, which is not modelled.
	var got string
	if err := db.QueryRow(`SELECT group_concat(d) FROM t WHERE b < 2`).Scan(&got); err == nil && got != "x,y" {
		t.Errorf("WHERE b<2 = %q, want x,y or a decline", got)
	}
}
