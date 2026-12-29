package driver_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// A COMMIT that main refuses -- another connection's read transaction holds
// SHARED -- commits none of the databases. A COMMIT statement leaves the
// transaction open, as C's does, for a ROLLBACK to undo; Tx.Commit ends it,
// as database/sql requires (go-sqlite3 rolls back there too). Either way the
// TEMP rows it wrote do not come back. An attachment cannot refuse: the
// transaction holds its lock from its first write (TestAttachWriteLock).
func TestAttachTempCommitRefused(t *testing.T) {
	for _, name := range []string{"single", "main", "single-sql", "main-sql"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			paths := map[string]string{"main": filepath.Join(dir, "main.db"), "aux": filepath.Join(dir, "aux.db")}
			single := strings.HasPrefix(name, "single")
			a := openOne(t, paths["main"])
			execAll(t, a, `PRAGMA busy_timeout = 50`, `CREATE TABLE t(x)`, `CREATE TEMP TABLE q(x)`)
			if !single {
				execAll(t, a, `ATTACH '`+paths["aux"]+`' AS m2`, `CREATE TABLE m2.z(a)`)
			}
			b := openOne(t, paths["main"])
			execAll(t, b, `PRAGMA busy_timeout = 50`, `BEGIN`)
			concat(t, b, `SELECT count(*) FROM t`)
			stmts := []string{`INSERT INTO q VALUES(1)`, `INSERT INTO t VALUES(1)`}
			if !single {
				stmts = append(stmts, `INSERT INTO m2.z VALUES(1)`)
			}
			if strings.HasSuffix(name, "sql") {
				execAll(t, a, `BEGIN`)
				execAll(t, a, stmts...)
				if _, err := a.Exec(`COMMIT`); err == nil || !strings.Contains(err.Error(), "database is locked") {
					t.Fatalf("COMMIT: %v, want database is locked", err)
				}
				execAll(t, a, `ROLLBACK`)
			} else {
				tx, err := a.Begin()
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range stmts {
					if _, err := tx.Exec(s); err != nil {
						t.Fatalf("%s: %v", s, err)
					}
				}
				if err := tx.Commit(); err == nil {
					t.Fatal("COMMIT succeeded")
				}
			}
			execAll(t, b, `COMMIT`)
			execAll(t, a, `INSERT INTO t VALUES(7)`)
			want := map[string]string{`SELECT group_concat(x) FROM q`: "", `SELECT group_concat(x) FROM t`: "7"}
			if !single {
				want[`SELECT group_concat(a) FROM m2.z`] = ""
			}
			for q, w := range want {
				if got := concat(t, a, q); got != w {
					t.Errorf("%s = %q, want %q", q, got, w)
				}
			}
		})
	}
}
