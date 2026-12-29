package driver

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/samyfodil/musql/engine"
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

// TestDeferredTxWriteLockRetry: with busy_timeout 0 a deferred transaction's
// first INSERT fails busy at once while another transaction holds the write
// lock, and the same transaction's retry, once the lock is free, takes it and
// commits -- the failed attempt started nothing, as in C SQLite.
func TestDeferredTxWriteLockRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.musq")
	open := func() *sql.DB {
		db, err := sql.Open(DriverName, "file:"+path+"?_pragma=busy_timeout(0)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		db.SetMaxOpenConns(1)
		return db
	}
	a, b := open(), open()
	if _, err := a.Exec(`CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	holder, err := b.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(`INSERT INTO t VALUES(1)`); err != nil {
		t.Fatal(err)
	}
	tx, err := a.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	t0 := time.Now()
	if _, err := tx.Exec(`INSERT INTO t VALUES(2)`); !errors.Is(err, engine.ErrBusy) {
		t.Fatalf("INSERT while another transaction writes: %v, want busy", err)
	}
	if el := time.Since(t0); el > time.Second {
		t.Errorf("busy_timeout 0 waited %v", el)
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO t VALUES(2)`); err != nil {
		t.Fatalf("retried INSERT: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("COMMIT after the retry: %v", err)
	}
	var n int
	if err := a.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("count = %d, %v; want 2", n, err)
	}
}

// TestDeferredTxReadThenWriteNoDeadlock: a deferred transaction that read
// before it wrote holds SHARED, and its write asks for RESERVED without
// waiting, as C's busy handler runs only for a connection with no
// transaction: against one holding the write lock it fails busy at once, and
// the holder commits once the reader has ended.
func TestDeferredTxReadThenWriteNoDeadlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.musq")
	open := func() *sql.DB {
		db, err := sql.Open(DriverName, "file:"+path+"?_pragma=busy_timeout(2000)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		db.SetMaxOpenConns(1)
		return db
	}
	a, b := open(), open()
	if _, err := a.Exec(`CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Exec(`INSERT INTO t VALUES(1)`); err != nil {
		t.Fatal(err)
	}
	ta, err := a.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer ta.Rollback()
	var sum int
	if err := ta.QueryRow(`SELECT sum(x) FROM t`).Scan(&sum); err != nil {
		t.Fatal(err)
	}
	tb, err := b.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tb.Exec(`INSERT INTO t VALUES(10)`); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if _, err := ta.Exec(`INSERT INTO t VALUES(?)`, sum); !errors.Is(err, engine.ErrBusy) {
		t.Fatalf("INSERT against a held write lock: %v, want busy", err)
	}
	if el := time.Since(t0); el > time.Second {
		t.Errorf("INSERT waited %v after its transaction read", el)
	}
	if err := ta.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := tb.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := a.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("count = %d, %v; want 2", n, err)
	}
}
