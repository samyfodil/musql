package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// TestSemiJoinColumnKeyAgainstC: count(*) and sum() under a correlated EXISTS,
// NOT EXISTS, IN and NOT IN whose inner key is an INTEGER column rather than a
// rowid -- repeated values, NULLs, a TEXT value, no INTEGER PRIMARY KEY --
// answer as C SQLite answers, whichever path serves them.
func TestSemiJoinColumnKeyAgainstC(t *testing.T) {
	setup := []string{
		`CREATE TABLE t (id INTEGER PRIMARY KEY, bid INTEGER, k INTEGER)`,
		`CREATE TABLE bc (id INTEGER PRIMARY KEY, v INTEGER, nv INTEGER, w REAL, mv)`,
		`CREATE INDEX bc_v ON bc(v)`,
		`CREATE INDEX bc_nv ON bc(nv)`,
		`CREATE INDEX bc_mv ON bc(mv)`,
		`CREATE TABLE nk (v INTEGER, w REAL)`,
		`CREATE INDEX nk_v ON nk(v)`,
		`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i < 5000) INSERT INTO t SELECT i, (i*37)%7000-600, i%5 FROM s`,
		`WITH RECURSIVE s(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM s WHERE i < 2999) INSERT INTO bc SELECT i+1, (i%1500)*4-500, CASE WHEN i%13 = 0 THEN NULL ELSE (i%1700)*3-500 END, i%9 + 0.5, CASE WHEN i%101 = 0 THEN CAST(i*2-500 AS TEXT) ELSE i*2-500 END FROM s`,
		`WITH RECURSIVE s(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM s WHERE i < 2999) INSERT INTO nk SELECT (i%2100)*3-400, i%9 + 0.5 FROM s`,
	}
	open := func(drv string) *sql.DB {
		db, err := sql.Open(drv, filepath.Join(t.TempDir(), "x.db"))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		for _, s := range setup {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s %s: %v", drv, s, err)
			}
		}
		return db
	}
	cdb, mdb := open("sqlite3"), open("sqlite")
	defer cdb.Close()
	defer mdb.Close()
	answer := func(db *sql.DB, q string) string {
		var v any
		err := db.QueryRow(q).Scan(&v)
		return fmt.Sprint(v, err)
	}
	for _, q := range []string{
		`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM bc WHERE bc.v = t.bid)`,
		`SELECT sum(k) FROM t WHERE EXISTS (SELECT 1 FROM bc WHERE bc.v = t.bid AND bc.w > 4.5)`,
		`SELECT sum(bid) FROM t WHERE NOT EXISTS (SELECT 1 FROM bc WHERE t.bid = bc.v)`,
		`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM bc WHERE bc.nv = t.bid)`,
		`SELECT sum(bid) FROM t WHERE NOT EXISTS (SELECT 1 FROM bc WHERE bc.nv = t.bid)`,
		`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM bc WHERE bc.mv = t.bid)`,
		`SELECT sum(k) FROM t WHERE bid IN (SELECT v FROM bc)`,
		`SELECT sum(k) FROM t WHERE bid NOT IN (SELECT v FROM bc WHERE w < 3)`,
		`SELECT count(*) FROM t WHERE bid IN (SELECT nv FROM bc)`,
		`SELECT count(*) FROM t WHERE bid NOT IN (SELECT nv FROM bc)`,
		`SELECT count(*) FROM t WHERE bid NOT IN (SELECT nv FROM bc WHERE id % 13 <> 1)`,
		`SELECT sum(k) FROM t WHERE bid NOT IN (SELECT nv FROM bc WHERE w > 100)`,
		`SELECT count(*) FROM t WHERE bid IN (SELECT mv FROM bc)`,
		`SELECT sum(k) FROM t WHERE EXISTS (SELECT 1 FROM nk WHERE nk.v = t.bid AND nk.w < 5)`,
		`SELECT count(*) FROM t WHERE NOT EXISTS (SELECT 1 FROM nk WHERE nk.v = t.bid)`,
		`SELECT sum(bid) FROM t WHERE bid IN (SELECT v FROM nk WHERE w > 2)`,
		`SELECT count(*) FROM t WHERE id IN (SELECT rowid FROM nk WHERE w > 2)`,
		`SELECT sum(id) FROM t WHERE bid NOT IN (SELECT rowid FROM nk)`,
		`SELECT sum(k) FROM t WHERE k <> 2 AND EXISTS (SELECT 1 FROM bc WHERE bc.v = t.bid) AND bid > 100`,
		`SELECT sum(k) FROM t WHERE bid IN (SELECT v FROM bc WHERE v > 100000)`,
	} {
		if want, got := answer(cdb, q), answer(mdb, q); want != got {
			t.Errorf("%s:\n  cgo: %s\n  mus: %s", q, want, got)
		}
	}
}
