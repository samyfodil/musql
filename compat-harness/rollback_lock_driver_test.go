// Tests that two connections on one file lock each other out as C SQLite's
// do, through database/sql: SHARED for a transaction's reads, RESERVED for a
// write whether or not it changes a row, and EXCLUSIVE keeping readers out.
package compat

import "testing"

func TestDriverRollbackLocks(t *testing.T) {
	setup := []string{
		"a CREATE TABLE m(x)",
		"a INSERT INTO m VALUES(1)",
	}
	read := []string{
		"a SELECT group_concat(x) FROM m",
		"b SELECT group_concat(x) FROM m",
	}
	cases := map[string][]string{
		"write matching no row": {
			"b BEGIN",
			"b INSERT INTO m VALUES(2)",
			"a DELETE FROM m WHERE x=99",
			"a UPDATE m SET x=x WHERE x=99",
			"a INSERT INTO m SELECT x FROM m WHERE x=99",
			"a DELETE FROM m WHERE x=99 RETURNING x",
			"b COMMIT",
			"a DELETE FROM m WHERE x=99",
		},
		"exclusive keeps readers out": {
			"b BEGIN EXCLUSIVE",
			"b INSERT INTO m VALUES(2)",
			"a SELECT count(*) FROM m",
			"a BEGIN",
			"a SELECT count(*) FROM m",
			"a COMMIT",
			"b SELECT count(*) FROM m",
			"b COMMIT",
			"a SELECT count(*) FROM m",
		},
		"exclusive with nothing written": {
			"a SELECT count(*) FROM m",
			"b BEGIN EXCLUSIVE",
			"a SELECT count(*) FROM m",
			"b ROLLBACK",
			"a SELECT count(*) FROM m",
		},
		"exclusive waits for a reader": {
			"a BEGIN",
			"a SELECT count(*) FROM m",
			"b BEGIN EXCLUSIVE",
			"a COMMIT",
			"b BEGIN EXCLUSIVE",
			"b INSERT INTO m VALUES(2)",
			"b COMMIT",
		},
		"read transaction holds shared": {
			"a BEGIN",
			"a SELECT count(*) FROM m",
			"b INSERT INTO m VALUES(2)",
			"a INSERT INTO m VALUES(3)",
			"a COMMIT",
		},
		"read transaction rolled back": {
			"a BEGIN",
			"a SELECT count(*) FROM m",
			"b INSERT INTO m VALUES(2)",
			"a ROLLBACK",
			"b INSERT INTO m VALUES(3)",
		},
		"write after read fails at once": {
			"a BEGIN",
			"a SELECT count(*) FROM m",
			"b BEGIN IMMEDIATE",
			"a INSERT INTO m VALUES(2)",
			"a SELECT count(*) FROM m",
			"a COMMIT",
			"b INSERT INTO m VALUES(3)",
			"b COMMIT",
		},
		"deferred snapshot starts at the first read": {
			"a BEGIN",
			"b INSERT INTO m VALUES(2)",
			"a SELECT group_concat(x) FROM m",
			"a INSERT INTO m VALUES(3)",
			"a COMMIT",
		},
		"busy commit keeps the transaction": {
			"a BEGIN",
			"a INSERT INTO m VALUES(2)",
			"b BEGIN",
			"b SELECT count(*) FROM m",
			"a COMMIT",
			"b COMMIT",
			"a COMMIT",
		},
		"savepoint transaction": {
			"b SAVEPOINT s",
			"b INSERT INTO m VALUES(2)",
			"a INSERT INTO m VALUES(3)",
			"b RELEASE s",
		},
		"savepoint after begin": {
			"b BEGIN",
			"b SAVEPOINT s",
			"a INSERT INTO m VALUES(2)",
			"b INSERT INTO m VALUES(3)",
			"a INSERT INTO m VALUES(4)",
			"b ROLLBACK TO s",
			"b INSERT INTO m VALUES(5)",
			"b COMMIT",
		},
		"temp table in use": {
			"b CREATE TEMP TABLE tt(y)",
			"b BEGIN",
			"b INSERT INTO m VALUES(2)",
			"a INSERT INTO m VALUES(3)",
			"b COMMIT",
		},
		"temp write locks nothing": {
			"b CREATE TEMP TABLE tt(y)",
			"b BEGIN",
			"b INSERT INTO tt VALUES(1)",
			"b INSERT INTO tt SELECT y FROM tt",
			"a INSERT INTO m VALUES(2)",
			"b COMMIT",
			"b SELECT count(*) FROM tt",
		},
		"off main under exclusive": {
			"a CREATE TEMP TABLE tt(y)",
			"a INSERT INTO tt VALUES(1)",
			"b BEGIN EXCLUSIVE",
			"a SELECT 1",
			"a SELECT count(*) FROM tt",
			"a SELECT count(*) FROM m",
			"b COMMIT",
		},
	}
	run := func(name string, steps []string, modes ...string) {
		for _, mode := range modes {
			t.Run(name+"/"+mode, func(t *testing.T) {
				var all []string
				all = append(all, setup...)
				if mode == "wal" {
					all = append(all, "a PRAGMA journal_mode=wal")
				}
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
	for name, steps := range cases {
		run(name, steps, "delete", "wal")
	}
	// In WAL mode every connection holds SHARED on the file, so C refuses the
	// exclusive locking mode's first write there.
	run("locking mode exclusive after a write", []string{
		"b SELECT count(*) FROM m",
		"a PRAGMA locking_mode=exclusive",
		"a INSERT INTO m VALUES(2)",
		"b SELECT count(*) FROM m",
		"b INSERT INTO m VALUES(3)",
	}, "delete")
}
