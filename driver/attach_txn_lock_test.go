package driver_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// Each attached file has its own locks, as in C (issue #805): a transaction's
// read of an attachment holds SHARED there until it ends, locking_mode=
// exclusive locks an attachment, and an autocommit SELECT holds SHARED while
// its rows are open.
func TestAttachTxnLocks(t *testing.T) {
	for _, mode := range []string{"delete", "wal"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			aux := filepath.Join(dir, "aux.db")
			open := func() *sql.DB {
				db := openOne(t, filepath.Join(dir, "main.db"))
				execAll(t, db, `PRAGMA busy_timeout = 50`, `ATTACH '`+aux+`' AS aux`)
				return db
			}
			a, b := open(), open()
			execAll(t, a, `CREATE TABLE m(x)`, `INSERT INTO m VALUES(1)`, `CREATE TABLE aux.t(x)`,
				`INSERT INTO aux.t VALUES(1)`, `PRAGMA aux.journal_mode=`+mode)
			busy := func(db *sql.DB, q string) {
				t.Helper()
				if _, err := db.Exec(q); err == nil || !strings.Contains(err.Error(), "database is locked") {
					t.Fatalf("%s: got %v, want database is locked", q, err)
				}
			}
			want := func(db *sql.DB, q, w string) {
				t.Helper()
				if got := concat(t, db, q); got != w {
					t.Fatalf("%s = %q, want %q", q, got, w)
				}
			}

			// A transaction reads one state of the attachment. In rollback
			// mode its SHARED refuses the other writer; in WAL mode the writer
			// commits and the reader's own write is refused.
			execAll(t, a, `BEGIN`)
			want(a, `SELECT count(*) FROM aux.t`, "1")
			execAll(t, b, `INSERT INTO m VALUES(2)`)
			if mode == "delete" {
				busy(b, `INSERT INTO aux.t VALUES(2)`)
				want(a, `SELECT count(*) FROM aux.t`, "1")
				execAll(t, a, `INSERT INTO aux.t VALUES(3)`, `COMMIT`)
				want(b, `SELECT group_concat(x) FROM aux.t`, "1,3")
			} else {
				execAll(t, b, `INSERT INTO aux.t VALUES(2)`)
				want(a, `SELECT count(*) FROM aux.t`, "1")
				busy(a, `INSERT INTO aux.t VALUES(3)`)
				execAll(t, a, `COMMIT`)
				want(b, `SELECT group_concat(x) FROM aux.t`, "1,2")
			}

			// Open rows of an autocommit SELECT hold SHARED on a rollback-
			// journal file; a WAL file's readers lock nothing.
			rows, err := a.Query(`SELECT x FROM aux.t`)
			if err != nil {
				t.Fatal(err)
			}
			if !rows.Next() {
				t.Fatal("no row")
			}
			if mode == "delete" {
				busy(b, `INSERT INTO aux.t VALUES(4)`)
			} else {
				execAll(t, b, `INSERT INTO aux.t VALUES(4)`)
			}
			execAll(t, b, `INSERT INTO m VALUES(3)`)
			rows.Close()
			execAll(t, b, `INSERT INTO aux.t VALUES(5)`)
			if mode != "delete" {
				return
			}

			// locking_mode=exclusive on the attachment: SHARED from its first
			// access, EXCLUSIVE from its first write, until normal and the next
			// access.
			execAll(t, a, `PRAGMA aux.locking_mode=exclusive`)
			want(a, `SELECT count(*) FROM aux.t`, "3")
			busy(b, `INSERT INTO aux.t VALUES(6)`)
			want(b, `SELECT count(*) FROM aux.t`, "3")
			execAll(t, a, `INSERT INTO aux.t VALUES(7)`)
			busy(b, `SELECT count(*) FROM aux.t`)
			execAll(t, b, `INSERT INTO m VALUES(4)`)
			execAll(t, a, `PRAGMA aux.locking_mode=normal`)
			want(a, `SELECT count(*) FROM aux.t`, "4")
			want(b, `SELECT group_concat(x) FROM aux.t`, "1,3,5,7")

			// An attachment takes the connection's default, and ATTACH reads
			// the file: another connection's EXCLUSIVE refuses it.
			c := openOne(t, filepath.Join(dir, "main.db"))
			execAll(t, c, `PRAGMA busy_timeout = 50`, `PRAGMA locking_mode=exclusive`, `ATTACH '`+aux+`' AS aux`,
				`INSERT INTO aux.t VALUES(8)`)
			d := openOne(t, filepath.Join(dir, "main.db"))
			execAll(t, d, `PRAGMA busy_timeout = 50`)
			busy(d, `ATTACH '`+aux+`' AS aux`)
			execAll(t, c, `DETACH aux`)
			execAll(t, d, `ATTACH '`+aux+`' AS aux`)
			want(d, `SELECT group_concat(x) FROM aux.t`, "1,3,5,7,8")
		})
	}
}
