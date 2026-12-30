// Tests that each database a connection opens, attachments and TEMP
// included, has its own locks as in C SQLite (issue #805): a transaction's
// read of an attachment holds SHARED on that file, locking_mode=exclusive
// locks an attachment, and an autocommit SELECT holds SHARED while its rows
// are open.
package compat

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestDriverAttachLocks(t *testing.T) {
	setup := []string{
		"a CREATE TABLE m(x)",
		"a INSERT INTO m VALUES(1)",
		"a ATTACH '{d}/aux.db' AS aux",
		"a CREATE TABLE aux.t(x)",
		"a INSERT INTO aux.t VALUES(1)",
		"b ATTACH '{d}/aux.db' AS aux",
	}
	read := []string{
		"a SELECT group_concat(x) FROM m",
		"a SELECT group_concat(x) FROM aux.t",
		"b SELECT group_concat(x) FROM aux.t",
	}
	cases := map[string][]string{
		"attachment read holds shared": {
			"a BEGIN",
			"a SELECT count(*) FROM aux.t",
			"b INSERT INTO aux.t VALUES(2)",
			"a SELECT count(*) FROM aux.t",
			"a COMMIT",
			"b INSERT INTO aux.t VALUES(3)",
		},
		"attachment read then write": {
			"a BEGIN",
			"a SELECT count(*) FROM aux.t",
			"b INSERT INTO aux.t VALUES(2)",
			"a INSERT INTO aux.t VALUES(3)",
			"a COMMIT",
		},
		"attachment read then other writes it": {
			"a BEGIN",
			"a SELECT count(*) FROM aux.t",
			"b BEGIN",
			"b INSERT INTO aux.t VALUES(2)",
			"a INSERT INTO aux.t VALUES(3)",
			"a SELECT count(*) FROM aux.t",
			"a COMMIT",
			"b COMMIT",
		},
		"attachment read rolled back": {
			"a BEGIN",
			"a SELECT count(*) FROM aux.t",
			"a ROLLBACK",
			"b INSERT INTO aux.t VALUES(2)",
		},
		"main read leaves attachment free": {
			"a BEGIN",
			"a SELECT count(*) FROM m",
			"b INSERT INTO aux.t VALUES(2)",
			"a SELECT count(*) FROM aux.t",
			"a COMMIT",
		},
		"attachment read leaves main free": {
			"a BEGIN",
			"a SELECT count(*) FROM aux.t",
			"b INSERT INTO m VALUES(2)",
			"a SELECT count(*) FROM m",
			"a COMMIT",
		},
		"attachment read then main": {
			"a BEGIN",
			"a SELECT count(*) FROM aux.t",
			"b INSERT INTO m VALUES(2)",
			"a INSERT INTO m VALUES(3)",
			"a COMMIT",
		},
		"write to an attachment reading main": {
			"a BEGIN",
			"a INSERT INTO aux.t SELECT x FROM m",
			"b INSERT INTO m VALUES(2)",
			"b INSERT INTO aux.t VALUES(2)",
			"a COMMIT",
		},
		"begin exclusive locks attachment readers": {
			"b BEGIN EXCLUSIVE",
			"a SELECT count(*) FROM aux.t",
			"a SELECT count(*) FROM m",
			"b COMMIT",
			"a SELECT count(*) FROM aux.t",
		},
		"begin immediate locks attachments": {
			"a BEGIN IMMEDIATE",
			"b INSERT INTO aux.t VALUES(2)",
			"b SELECT count(*) FROM aux.t",
			"a COMMIT",
		},
		"savepoint then attachment read": {
			"a SAVEPOINT s",
			"a SELECT count(*) FROM aux.t",
			"b INSERT INTO aux.t VALUES(2)",
			"a ROLLBACK TO s",
			"a SELECT count(*) FROM aux.t",
			"a RELEASE s",
			"b INSERT INTO aux.t VALUES(3)",
		},
		"cross-database read": {
			"a BEGIN",
			"a SELECT count(*) FROM m, aux.t",
			"b INSERT INTO aux.t VALUES(2)",
			"b INSERT INTO m VALUES(2)",
			"a COMMIT",
		},
		"attachment read under exclusive": {
			"b BEGIN EXCLUSIVE",
			"b INSERT INTO aux.t VALUES(2)",
			"a SELECT count(*) FROM aux.t",
			"a SELECT count(*) FROM m",
			"b COMMIT",
		},
		"temp transaction reaches an attachment": {
			"a CREATE TEMP TABLE tt(x)",
			"a BEGIN",
			"a INSERT INTO tt VALUES(1)",
			"b INSERT INTO aux.t VALUES(2)",
			"a SELECT count(*) FROM aux.t",
			"a INSERT INTO aux.t VALUES(3)",
			"a COMMIT",
			"a SELECT count(*) FROM tt",
		},
	}
	withAndWithoutJIT(t, func(t *testing.T) {
		for name, steps := range cases {
			for _, mode := range []string{"delete", "wal"} {
				s := setup
				if mode == "wal" {
					s = append(append([]string{}, setup...), "a PRAGMA aux.journal_mode=wal")
				}
				runLockScript(t, name, mode, s, steps, read)
			}
		}
	})
}

// TestDriverAttachLockingModeExclusive: locking_mode=exclusive is per
// database, and an attachment takes the connection's default (attach.c), so
// the attached file is locked as main is.
func TestDriverAttachLockingModeExclusive(t *testing.T) {
	cases := map[string][]string{
		"attach after the pragma": {
			"a CREATE TABLE m(x)",
			"a PRAGMA locking_mode=exclusive",
			"a ATTACH '{d}/aux.db' AS aux",
			"a CREATE TABLE aux.t(x)",
			"a INSERT INTO aux.t VALUES(1)",
			"a PRAGMA aux.locking_mode",
			"b ATTACH '{d}/aux.db' AS aux",
			"b SELECT count(*) FROM aux.t",
			"a SELECT count(*) FROM aux.t",
			"a PRAGMA locking_mode=normal",
			"a SELECT count(*) FROM aux.t",
			"b ATTACH '{d}/aux.db' AS aux",
			"b SELECT count(*) FROM aux.t",
		},
		"pragma on the attachment": {
			"a CREATE TABLE m(x)",
			"a ATTACH '{d}/aux.db' AS aux",
			"a CREATE TABLE aux.t(x)",
			"b ATTACH '{d}/aux.db' AS aux",
			"a PRAGMA aux.locking_mode=exclusive",
			"b SELECT count(*) FROM aux.t",
			"a SELECT count(*) FROM aux.t",
			"b SELECT count(*) FROM aux.t",
			"b INSERT INTO m VALUES(1)",
			"a INSERT INTO aux.t VALUES(1)",
			"b SELECT count(*) FROM aux.t",
			"a PRAGMA aux.locking_mode=normal",
			"a SELECT count(*) FROM aux.t",
			"b SELECT count(*) FROM aux.t",
		},
		"attached before the pragma": {
			"a CREATE TABLE m(x)",
			"a ATTACH '{d}/aux.db' AS aux",
			"a CREATE TABLE aux.t(x)",
			"b ATTACH '{d}/aux.db' AS aux",
			"a PRAGMA locking_mode=exclusive",
			"a PRAGMA aux.locking_mode",
			"a INSERT INTO aux.t VALUES(1)",
			"b SELECT count(*) FROM aux.t",
			"b SELECT count(*) FROM m",
		},
		"detach gives it back": {
			"a CREATE TABLE m(x)",
			"a PRAGMA locking_mode=exclusive",
			"a ATTACH '{d}/aux.db' AS aux",
			"a CREATE TABLE aux.t(x)",
			"a DETACH aux",
			"b ATTACH '{d}/aux.db' AS aux",
			"b SELECT count(*) FROM aux.t",
		},
	}
	withAndWithoutJIT(t, func(t *testing.T) {
		for name, steps := range cases {
			runLockScript(t, name, "delete", nil, steps, nil)
		}
	})
}

// TestDriverOpenRowsHoldShared: an autocommit SELECT holds SHARED until its
// statement resets, so a writer is refused while its rows are open.
func TestDriverOpenRowsHoldShared(t *testing.T) {
	steps := []string{
		"a CREATE TABLE m(x)",
		"a INSERT INTO m VALUES(1),(2),(3)",
		"a ATTACH '{d}/aux.db' AS aux",
		"a CREATE TABLE aux.t(x)",
		"a INSERT INTO aux.t VALUES(1),(2),(3)",
		"b ATTACH '{d}/aux.db' AS aux",
		"a open SELECT x FROM m",
		"b INSERT INTO m VALUES(4)",
		"b SELECT count(*) FROM m",
		"a next",
		"a next",
		"a next",
		"a closerows",
		"b INSERT INTO m VALUES(5)",
		"a open SELECT x FROM aux.t",
		"b INSERT INTO aux.t VALUES(4)",
		"b INSERT INTO m VALUES(6)",
		"a closerows",
		"b INSERT INTO aux.t VALUES(5)",
		"a open SELECT x FROM m",
		"a next",
		"a next",
		"a next",
		"a next",
		"b INSERT INTO m VALUES(7)",
		"a closerows",
		"b BEGIN",
		"b SELECT count(*) FROM m",
		"a open SELECT x FROM m",
		"b INSERT INTO m VALUES(8)",
		"a closerows",
		"b COMMIT",
		"a open SELECT x FROM m",
		"a SELECT count(*) FROM aux.t",
		"b INSERT INTO m VALUES(9)",
		"a INSERT INTO aux.t VALUES(6)",
		"a closerows",
		"a SELECT group_concat(x) FROM m",
		"a SELECT group_concat(x) FROM aux.t",
	}
	withAndWithoutJIT(t, func(t *testing.T) {
		for _, mode := range []string{"delete", "wal"} {
			t.Run(mode, func(t *testing.T) {
				all := steps
				if mode == "wal" {
					all = append([]string{"a PRAGMA journal_mode=wal"}, steps...)
				}
				want := openRowsScript(t, "sqlite3", all)
				got := openRowsScript(t, "sqlite", all)
				for i := range want {
					if got[i] != want[i] {
						t.Errorf("step %d\n  C:     %s\n  musql: %s", i, want[i], got[i])
					}
				}
			})
		}
	})
}

// openRowsScript is vacuumScript with a statement whose rows stay open:
// "a open Q" starts Q and reads its first row, "a next" reads one more, and
// "a closerows" closes it.
func openRowsScript(t *testing.T, driverName string, steps []string) []string {
	t.Helper()
	dir := t.TempDir()
	ctx := context.Background()
	conns := map[string]*sql.Conn{}
	open := func(name string) *sql.Conn {
		if c := conns[name]; c != nil {
			return c
		}
		db, err := sql.Open(driverName, filepath.Join(dir, "main.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if _, err := c.ExecContext(ctx, "PRAGMA busy_timeout=50"); err != nil {
			t.Fatal(err)
		}
		conns[name] = c
		return c
	}
	errText := func(err error) string {
		msg := err.Error()
		for _, prefix := range []string{"engine: ", "sqlite: ", "driver: "} {
			msg = strings.TrimPrefix(msg, prefix)
		}
		if strings.Contains(msg, "database is locked") {
			msg = "database is locked"
		}
		return "error: " + strings.ReplaceAll(msg, dir, "{d}")
	}
	held := map[string]*sql.Rows{}
	next := func(name string) string {
		r := held[name]
		if r == nil {
			return "no rows open"
		}
		if !r.Next() {
			if err := r.Err(); err != nil {
				return errText(err)
			}
			return "done"
		}
		var v any
		if err := r.Scan(&v); err != nil {
			return errText(err)
		}
		return fmt.Sprint(v)
	}
	var out []string
	for _, step := range steps {
		name, q, _ := strings.Cut(step, " ")
		q = strings.ReplaceAll(q, "{d}", dir)
		var got string
		switch {
		case strings.HasPrefix(q, "open "):
			r, err := open(name).QueryContext(ctx, strings.TrimPrefix(q, "open "))
			if err != nil {
				got = errText(err)
				break
			}
			held[name] = r
			got = next(name)
		case q == "next":
			got = next(name)
		case q == "closerows":
			if r := held[name]; r != nil {
				r.Close()
			}
			delete(held, name)
		default:
			rows, err := open(name).QueryContext(ctx, q)
			var vals []string
			if err == nil {
				for rows.Next() {
					var v any
					if err = rows.Scan(&v); err != nil {
						break
					}
					vals = append(vals, fmt.Sprint(v))
				}
				if err == nil {
					err = rows.Err()
				}
				rows.Close()
			}
			if err != nil {
				vals = append(vals, errText(err))
			}
			got = strings.Join(vals, "; ")
		}
		out = append(out, step+" => "+got)
	}
	for _, r := range held {
		r.Close()
	}
	return out
}
