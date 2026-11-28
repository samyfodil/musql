package driver

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// TestConcurrentTxCommitHonoursBusyTimeout: writers on a pool, each running
// BEGIN; INSERT; COMMIT, all commit when busy_timeout is set -- C SQLite
// waits for the write lock rather than failing the commit.
func TestConcurrentTxCommitHonoursBusyTimeout(t *testing.T) {
	for _, txlock := range []string{"", "&_txlock=immediate", "&_txlock=exclusive"} {
		t.Run("txlock"+txlock, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.musq")
			db, err := sql.Open(DriverName, "file:"+path+"?_pragma=busy_timeout(10000)"+txlock)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(8)
			if _, err := db.Exec(`CREATE TABLE t(id INTEGER PRIMARY KEY, w INTEGER, v INTEGER)`); err != nil {
				t.Fatal(err)
			}
			const workers, txs = 8, 25
			errs := make(chan error, workers*txs)
			var wg sync.WaitGroup
			for w := range workers {
				wg.Go(func() {
					for i := range txs {
						tx, err := db.Begin()
						if err == nil {
							_, err = tx.Exec(`INSERT INTO t(w, v) VALUES(?, ?)`, w, i)
						}
						if err == nil {
							err = tx.Commit()
						} else if tx != nil {
							tx.Rollback()
						}
						if err != nil {
							errs <- err
						}
					}
				})
			}
			wg.Wait()
			close(errs)
			n := 0
			for err := range errs {
				if n++; n <= 3 {
					t.Error(err)
				}
			}
			var got int
			if err := db.QueryRow(`SELECT count(*) FROM t`).Scan(&got); err != nil || got != workers*txs-n {
				t.Fatalf("count = %d, %v; want %d (%d failed)", got, err, workers*txs-n, n)
			}
			if n > 0 {
				t.Fatalf("%d of %d transactions failed", n, workers*txs)
			}
		})
	}
}

// TestTxLockImmediateTakesLockAtBegin: with _txlock=immediate a second
// connection's BEGIN IMMEDIATE is refused while the first transaction is open.
func TestTxLockImmediateTakesLockAtBegin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "i.musq")
	open := func(q string) *sql.DB {
		db, err := sql.Open(DriverName, "file:"+path+"?"+q)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		db.SetMaxOpenConns(1)
		return db
	}
	a := open("_txlock=immediate&_pragma=busy_timeout(0)")
	b := open("_pragma=busy_timeout(0)")
	if _, err := a.Exec(`CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	tx, err := a.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := b.Exec(`BEGIN IMMEDIATE`); err == nil {
		t.Fatal(fmt.Sprint("BEGIN IMMEDIATE succeeded while an _txlock=immediate transaction was open"))
	}
}
