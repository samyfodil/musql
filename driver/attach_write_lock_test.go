package driver_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A transaction's first write to an attachment takes that file's write lock
// and holds it until the transaction ends, as C's RESERVED lock: another
// connection's write waits busy_timeout and is refused, or goes through once
// the holder commits.
func TestAttachWriteLock(t *testing.T) {
	dir := t.TempDir()
	open := func() *sql.DB {
		db := openOne(t, filepath.Join(dir, "main.db"))
		execAll(t, db, `PRAGMA busy_timeout = 100`, `ATTACH '`+filepath.Join(dir, "aux.db")+`' AS aux`)
		return db
	}
	a, b := open(), open()
	execAll(t, a, `CREATE TABLE aux.t(x)`, `CREATE TABLE m(x)`)
	busy := func(db *sql.DB, q string) {
		t.Helper()
		if _, err := db.Exec(q); err == nil || !strings.Contains(err.Error(), "database is locked") {
			t.Fatalf("%s: got %v, want database is locked", q, err)
		}
	}

	execAll(t, b, `BEGIN`, `INSERT INTO aux.t VALUES(1)`)
	busy(a, `INSERT INTO aux.t VALUES(2)`)
	busy(a, `VACUUM aux`)
	busy(a, `BEGIN IMMEDIATE`)
	execAll(t, a, `INSERT INTO m VALUES(1)`, `BEGIN`, `INSERT INTO m VALUES(2)`, `COMMIT`)
	if got := concat(t, a, `SELECT count(*) FROM aux.t`); got != "0" {
		t.Errorf("a reads %s rows of aux.t, want 0", got)
	}
	execAll(t, b, `COMMIT`)

	execAll(t, b, `BEGIN`, `INSERT INTO aux.t VALUES(3)`)
	execAll(t, a, `PRAGMA busy_timeout = 5000`)
	done := make(chan error)
	go func() {
		_, err := a.Exec(`INSERT INTO aux.t VALUES(4)`)
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	execAll(t, b, `COMMIT`)
	if err := <-done; err != nil {
		t.Fatal("waiting INSERT:", err)
	}
	execAll(t, a, `PRAGMA busy_timeout = 100`)

	execAll(t, b, `SAVEPOINT s`, `INSERT INTO aux.t VALUES(5)`, `ROLLBACK TO s`)
	busy(a, `INSERT INTO aux.t VALUES(6)`)
	execAll(t, b, `RELEASE s`, `BEGIN`, `INSERT INTO aux.t VALUES(7)`, `ROLLBACK`)
	execAll(t, a, `INSERT INTO aux.t VALUES(8)`)

	if got := concat(t, b, `SELECT group_concat(x) FROM aux.t`); got != "1,3,4,8" {
		t.Errorf("aux.t = %q, want 1,3,4,8", got)
	}
	if got := concat(t, b, `SELECT group_concat(x) FROM m`); got != "1,2" {
		t.Errorf("m = %q, want 1,2", got)
	}
}
