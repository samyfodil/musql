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
			runLockScript(t, name, mode, setup, steps, read)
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

// runLockScript runs setup, the journal mode, steps and read on C SQLite and
// on musql, and reports each step whose result differs.
func runLockScript(t *testing.T, name, mode string, setup, steps, read []string) {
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

// TestDriverWriteLocksOnlyItsDatabase: a statement locks only the databases
// it writes (sqlite3BeginWriteOperation), so under another connection's
// RESERVED on main a write to TEMP, which is the connection's own, or to an
// attached file goes ahead, and a write to main is busy.
func TestDriverWriteLocksOnlyItsDatabase(t *testing.T) {
	setup := []string{
		"a CREATE TABLE m(x)",
		"a INSERT INTO m VALUES(1)",
		"a CREATE TEMP TABLE tt(y)",
		"a INSERT INTO tt VALUES(1)",
	}
	read := []string{
		"a SELECT group_concat(x) FROM m",
		"a SELECT group_concat(y) FROM tt",
		"b SELECT group_concat(x) FROM m",
	}
	hold := []string{"b BEGIN", "b INSERT INTO m VALUES(2)"}
	held := func(steps ...string) []string {
		return append(append(append([]string{}, hold...), steps...), "b COMMIT")
	}
	cases := map[string][]string{
		"autocommit temp writes": held(
			"a CREATE TEMP TABLE t2(w)",
			"a INSERT INTO tt VALUES(2)",
			"a UPDATE tt SET y=y*10",
			"a DELETE FROM tt WHERE y=10",
			"a DELETE FROM tt WHERE y=99",
			"a UPDATE tt SET y=0 WHERE y=99",
			"a INSERT INTO t2 SELECT y FROM tt",
			"a INSERT INTO tt VALUES(3) RETURNING y",
			"a DROP TABLE t2",
			"a INSERT INTO m VALUES(3)",
			"a DELETE FROM m WHERE x=99",
		),
		"temp writes in a transaction": held(
			"a BEGIN",
			"a CREATE TEMP TABLE t2(w)",
			"a INSERT INTO tt VALUES(2)",
			"a UPDATE tt SET y=y*10",
			"a DELETE FROM tt WHERE y=10",
			"a DELETE FROM tt WHERE y=99",
			"a INSERT INTO t2 SELECT y FROM tt",
			"a COMMIT",
			"a SELECT group_concat(w) FROM t2",
		),
		"temp then main, commit": held(
			"a BEGIN",
			"a INSERT INTO tt VALUES(2)",
			"a INSERT INTO m VALUES(3)",
			"a SELECT group_concat(y) FROM tt",
			"a COMMIT",
		),
		"temp then main, rollback": held(
			"a BEGIN",
			"a INSERT INTO tt VALUES(2)",
			"a INSERT INTO m VALUES(3)",
			"a ROLLBACK",
		),
		"temp trigger writing main": append([]string{
			"a CREATE TEMP TRIGGER tr AFTER INSERT ON tt BEGIN INSERT INTO m VALUES(new.y); END",
		}, held(
			"a INSERT INTO tt VALUES(5)",
			"a UPDATE tt SET y=y+1",
			"a BEGIN",
			"a INSERT INTO tt VALUES(6)",
			"a COMMIT",
		)...),
		"temp trigger not firing": append([]string{
			"a CREATE TEMP TRIGGER tr AFTER INSERT ON tt WHEN new.y > 100 BEGIN INSERT INTO m VALUES(new.y); END",
		}, held(
			"a INSERT INTO tt VALUES(5)",
			"a BEGIN",
			"a INSERT INTO tt VALUES(6)",
			"a COMMIT",
		)...),
		"temp trigger writing temp": append([]string{
			"a CREATE TEMP TABLE lg(v)",
			"a CREATE TEMP TRIGGER tr AFTER INSERT ON tt BEGIN INSERT INTO lg VALUES(new.y); END",
		}, held(
			"a INSERT INTO tt VALUES(5)",
			"a BEGIN",
			"a INSERT INTO tt VALUES(6)",
			"a COMMIT",
			"a SELECT group_concat(v) FROM lg",
		)...),
		"temp under exclusive": {
			"b BEGIN EXCLUSIVE",
			"b INSERT INTO m VALUES(2)",
			"a SELECT count(*) FROM tt",
			"a INSERT INTO tt VALUES(2)",
			"a SELECT count(*) FROM m",
			"b COMMIT",
		},
		"attached write": append([]string{
			"a ATTACH '{d}/aux.db' AS aux",
			"a CREATE TABLE aux.t(z)",
		}, held(
			"a INSERT INTO aux.t VALUES(1)",
			"a UPDATE aux.t SET z=2",
			"a BEGIN",
			"a INSERT INTO aux.t VALUES(3)",
			"a INSERT INTO tt VALUES(3)",
			"a COMMIT",
			"a INSERT INTO m VALUES(4)",
			"a SELECT group_concat(z) FROM aux.t",
		)...),
		"main write under an attachment's reserved": {
			"a ATTACH '{d}/aux.db' AS aux",
			"a CREATE TABLE aux.t(z)",
			"b ATTACH '{d}/aux.db' AS aux",
			"b BEGIN",
			"b INSERT INTO aux.t VALUES(1)",
			"a INSERT INTO m VALUES(2)",
			"a INSERT INTO aux.t VALUES(2)",
			"b COMMIT",
			"a SELECT group_concat(z) FROM aux.t",
		},
	}
	withAndWithoutJIT(t, func(t *testing.T) {
		for name, steps := range cases {
			for _, mode := range []string{"delete", "wal"} {
				runLockScript(t, name, mode, setup, steps, read)
			}
		}
	})
}
