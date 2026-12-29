package driver_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// Two connections on one rollback-journal file lock each other out as C's do
// (issue #752): a write takes RESERVED whether or not it changes a row, a
// transaction's read holds SHARED until it ends, BEGIN EXCLUSIVE keeps
// readers out, and a transaction opened by SAVEPOINT or holding TEMP objects
// locks main at its first write.
func TestRollbackLocks(t *testing.T) {
	dir := t.TempDir()
	open := func() *sql.DB {
		db := openOne(t, filepath.Join(dir, "main.db"))
		execAll(t, db, `PRAGMA busy_timeout = 50`)
		return db
	}
	a, b := open(), open()
	execAll(t, a, `CREATE TABLE m(x)`, `INSERT INTO m VALUES(1)`)
	busy := func(db *sql.DB, q string) {
		t.Helper()
		if err := db.QueryRow(q).Scan(new(any)); err == nil || !strings.Contains(err.Error(), "database is locked") {
			t.Fatalf("%s: got %v, want database is locked", q, err)
		}
	}
	want := func(db *sql.DB, w string) {
		t.Helper()
		if got := concat(t, db, `SELECT group_concat(x) FROM m`); got != w {
			t.Fatalf("m = %q, want %q", got, w)
		}
	}

	execAll(t, b, `BEGIN`, `INSERT INTO m VALUES(2)`)
	busy(a, `DELETE FROM m WHERE x=99`)
	busy(a, `UPDATE m SET x=x WHERE x=99`)
	execAll(t, b, `ROLLBACK`)

	execAll(t, b, `BEGIN EXCLUSIVE`, `INSERT INTO m VALUES(2)`)
	busy(a, `SELECT count(*) FROM m`)
	concat(t, a, `SELECT 1`)
	execAll(t, b, `ROLLBACK`)

	execAll(t, a, `BEGIN`)
	concat(t, a, `SELECT count(*) FROM m`)
	busy(b, `INSERT INTO m VALUES(2)`)
	execAll(t, a, `INSERT INTO m VALUES(3)`, `COMMIT`)
	want(a, "1,3")

	execAll(t, b, `SAVEPOINT s`, `INSERT INTO m VALUES(4)`)
	busy(a, `INSERT INTO m VALUES(5)`)
	execAll(t, b, `RELEASE s`)
	want(a, "1,3,4")

	execAll(t, b, `CREATE TEMP TABLE tt(y)`, `BEGIN`, `INSERT INTO m VALUES(6)`)
	busy(a, `INSERT INTO m VALUES(7)`)
	execAll(t, b, `COMMIT`)
	want(a, "1,3,4,6")

	// C re-reads main at its first access after the TEMP write and answers
	// 1,3,4,6,8; re-reading here would undo the TEMP write, so it is refused
	// rather than answered from before a's commit.
	execAll(t, b, `BEGIN`, `INSERT INTO tt VALUES(1)`)
	execAll(t, a, `INSERT INTO m VALUES(8)`)
	busy(b, `SELECT count(*) FROM m`)
	execAll(t, b, `ROLLBACK`)
	want(b, "1,3,4,6,8")

	// A write to TEMP alone locks nothing of main: only a write to main, or
	// one a TEMP trigger makes, waits for another connection's RESERVED.
	execAll(t, a, `CREATE TEMP TABLE at(y)`, `CREATE TEMP TABLE ag(y)`,
		`CREATE TEMP TRIGGER agt AFTER INSERT ON ag WHEN new.y > 100 BEGIN INSERT INTO m VALUES(new.y); END`)
	execAll(t, b, `BEGIN`, `INSERT INTO m VALUES(9)`)
	execAll(t, a, `INSERT INTO at VALUES(1)`, `UPDATE at SET y=2`, `CREATE TEMP TABLE at2(z)`,
		`BEGIN`, `INSERT INTO at VALUES(3)`, `COMMIT`)
	busy(a, `INSERT INTO m VALUES(10)`)
	busy(a, `INSERT INTO ag VALUES(11)`)
	execAll(t, b, `COMMIT`)
	want(a, "1,3,4,6,8,9")
	if got := concat(t, a, `SELECT group_concat(y) FROM at`) + "|" + concat(t, a, `SELECT count(*) FROM ag`); got != "2,3|0" {
		t.Fatalf("TEMP = %q, want 2,3|0", got)
	}
}
