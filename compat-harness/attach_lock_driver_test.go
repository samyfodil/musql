// Tests that a write to an attached database locks out another connection's
// write, through database/sql, against C SQLite.
package compat

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestDriverAttachWriteLock(t *testing.T) {
	setup := []string{
		"a CREATE TABLE m(x)",
		"a ATTACH '{d}/aux.db' AS aux",
		"a ATTACH '{d}/aux2.db' AS aux2",
		"a CREATE TABLE aux.t(x)",
		"a CREATE TABLE aux2.u(x)",
		"b ATTACH '{d}/aux.db' AS aux",
		"b ATTACH '{d}/aux2.db' AS aux2",
	}
	read := []string{
		"a SELECT group_concat(x) FROM m",
		"a SELECT group_concat(x) FROM aux.t",
		"a SELECT group_concat(x) FROM aux2.u",
		"b SELECT group_concat(x) FROM aux.t",
	}
	for name, steps := range map[string][]string{
		"insert": {
			"a INSERT INTO aux.t VALUES(0)",
			"b BEGIN",
			"b INSERT INTO aux.t VALUES(1)",
			"a INSERT INTO aux.t VALUES(2)",
			"a UPDATE aux.t SET x=x+1",
			"a CREATE TABLE aux.n(x)",
			"b COMMIT",
			"a INSERT INTO aux.t VALUES(3)",
		},
		"autocommit holder": {
			"a INSERT INTO aux.t VALUES(0)",
			"b BEGIN",
			"b INSERT INTO aux.t VALUES(1)",
			"b INSERT INTO aux.t VALUES(2)",
			"a DELETE FROM aux.t",
			"b COMMIT",
		},
		"vacuum": {
			"b BEGIN",
			"b INSERT INTO aux.t VALUES(1)",
			"a VACUUM aux",
			"b COMMIT",
			"a VACUUM aux",
		},
		"reads": {
			"a INSERT INTO aux.t VALUES(1)",
			"b BEGIN",
			"b INSERT INTO aux.t VALUES(2)",
			"a SELECT group_concat(x) FROM aux.t",
			"a SELECT count(*) FROM aux.t JOIN m",
			"b SELECT group_concat(x) FROM aux.t",
			"b COMMIT",
			"a SELECT group_concat(x) FROM aux.t",
		},
		"two attachments": {
			"b BEGIN",
			"b INSERT INTO aux.t VALUES(1)",
			"b INSERT INTO aux2.u VALUES(1)",
			"a INSERT INTO aux.t VALUES(2)",
			"a INSERT INTO aux2.u VALUES(2)",
			"a INSERT INTO m VALUES(2)",
			"b COMMIT",
			"a INSERT INTO aux2.u VALUES(3)",
		},
		"main while aux held": {
			"b BEGIN",
			"b INSERT INTO aux.t VALUES(1)",
			"a INSERT INTO m VALUES(1)",
			"a BEGIN",
			"a INSERT INTO m VALUES(2)",
			"a INSERT INTO aux.t VALUES(2)",
			"a COMMIT",
			"b COMMIT",
			"a COMMIT",
		},
		"main with attachments": {
			"b BEGIN",
			"b INSERT INTO m VALUES(1)",
			"a INSERT INTO m VALUES(2)",
			"a INSERT INTO aux.t VALUES(2)",
			"b COMMIT",
		},
		"main then aux": {
			"b BEGIN",
			"b INSERT INTO m VALUES(1)",
			"b INSERT INTO aux.t VALUES(1)",
			"a INSERT INTO aux.t VALUES(2)",
			"a INSERT INTO aux2.u VALUES(2)",
			"b COMMIT",
		},
		"rollback": {
			"b BEGIN",
			"b INSERT INTO aux.t VALUES(1)",
			"a INSERT INTO aux.t VALUES(2)",
			"b ROLLBACK",
			"a INSERT INTO aux.t VALUES(3)",
		},
		"savepoint": {
			"b SAVEPOINT s",
			"b INSERT INTO aux.t VALUES(1)",
			"a INSERT INTO aux.t VALUES(2)",
			"b RELEASE s",
			"a INSERT INTO aux.t VALUES(3)",
		},
		"rollback to": {
			"b BEGIN",
			"b SAVEPOINT s",
			"b INSERT INTO aux.t VALUES(1)",
			"b ROLLBACK TO s",
			"a INSERT INTO aux.t VALUES(2)",
			"b RELEASE s",
			"a INSERT INTO aux.t VALUES(3)",
			"b COMMIT",
			"a INSERT INTO aux.t VALUES(4)",
		},
		"savepoint rolled back": {
			"b SAVEPOINT s",
			"b INSERT INTO aux.t VALUES(1)",
			"b ROLLBACK TO s",
			"a INSERT INTO aux.t VALUES(2)",
			"b ROLLBACK",
			"a INSERT INTO aux.t VALUES(3)",
		},
		"busy statement keeps the transaction": {
			"a BEGIN",
			"a INSERT INTO aux.t VALUES(1)",
			"b BEGIN",
			"b INSERT INTO m VALUES(1)",
			"b INSERT INTO aux.t VALUES(2)",
			"a COMMIT",
			"b INSERT INTO aux.t VALUES(3)",
			"b COMMIT",
		},
		"wal": {
			"a PRAGMA aux.journal_mode=wal",
			"b BEGIN",
			"b INSERT INTO aux.t VALUES(1)",
			"a INSERT INTO aux.t VALUES(2)",
			"a SELECT count(*) FROM aux.t",
			"b COMMIT",
			"a INSERT INTO aux.t VALUES(3)",
		},
		"immediate refused": {
			"b BEGIN",
			"b INSERT INTO aux2.u VALUES(1)",
			"a BEGIN IMMEDIATE",
			"a INSERT INTO m VALUES(1)",
			"a COMMIT",
			"b COMMIT",
			"a BEGIN IMMEDIATE",
			"a INSERT INTO aux2.u VALUES(2)",
			"a COMMIT",
		},
		"exclusive": {
			"b BEGIN EXCLUSIVE",
			"a INSERT INTO aux.t VALUES(1)",
			"b INSERT INTO aux.t VALUES(2)",
			"b SELECT count(*) FROM aux.t",
			"b COMMIT",
			"a SELECT count(*) FROM aux.t",
		},
		"exclusive wal": {
			"a PRAGMA aux.journal_mode=wal",
			"a INSERT INTO aux.t VALUES(1)",
			"b BEGIN EXCLUSIVE",
			"a SELECT count(*) FROM aux.t",
			"a INSERT INTO aux.t VALUES(2)",
			"b INSERT INTO aux.t VALUES(3)",
			"b COMMIT",
		},
		"immediate": {
			"b BEGIN IMMEDIATE",
			"a INSERT INTO aux.t VALUES(1)",
			"a INSERT INTO m VALUES(1)",
			"b COMMIT",
			"a INSERT INTO aux.t VALUES(2)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var all []string
			all = append(all, setup...)
			all = append(all, steps...)
			all = append(all, read...)
			want := vacuumScript(t, "sqlite3", all)
			got := vacuumScript(t, "sqlite", all)
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("step %d\n  C:     %s\n  musql: %s", i, want[i], got[i])
				}
			}
		})
	}
}

// A write that finds an attachment locked waits for busy_timeout, and goes
// through when the holder commits in time.
func TestDriverAttachWriteLockWaits(t *testing.T) {
	for _, drv := range []string{"sqlite3", "sqlite"} {
		t.Run(drv, func(t *testing.T) {
			dir := t.TempDir()
			open := func() *sql.Conn {
				db, err := sql.Open(drv, filepath.Join(dir, "main.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
				c, err := db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				return c
			}
			ctx := context.Background()
			a, b := open(), open()
			for _, q := range []string{
				"PRAGMA busy_timeout=5000",
				"ATTACH '" + filepath.Join(dir, "aux.db") + "' AS aux",
			} {
				for _, c := range []*sql.Conn{a, b} {
					if _, err := c.ExecContext(ctx, q); err != nil {
						t.Fatal(q, err)
					}
				}
			}
			for _, q := range []string{"CREATE TABLE aux.t(x)", "BEGIN", "INSERT INTO aux.t VALUES(1)"} {
				c := b
				if q[0] == 'C' {
					c = a
				}
				if _, err := c.ExecContext(ctx, q); err != nil {
					t.Fatal(q, err)
				}
			}
			var wg sync.WaitGroup
			var aerr error
			var waited time.Duration
			wg.Add(1)
			go func() {
				defer wg.Done()
				start := time.Now()
				_, aerr = a.ExecContext(ctx, "INSERT INTO aux.t VALUES(2)")
				waited = time.Since(start)
			}()
			time.Sleep(300 * time.Millisecond)
			if _, err := b.ExecContext(ctx, "COMMIT"); err != nil {
				t.Fatal("COMMIT:", err)
			}
			wg.Wait()
			if aerr != nil {
				t.Fatal("waiting INSERT:", aerr)
			}
			if waited < 200*time.Millisecond {
				t.Errorf("the INSERT did not wait for the lock: %v", waited)
			}
			var got string
			if err := a.QueryRowContext(ctx, "SELECT group_concat(x) FROM aux.t").Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != "1,2" {
				t.Errorf("aux.t = %q, want 1,2", got)
			}
		})
	}
}
