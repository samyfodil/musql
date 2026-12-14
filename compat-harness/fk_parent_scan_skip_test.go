package compat

// The parent side of a foreign key scans the child table only when C does: an
// UPDATE that assigns no parent-key column skips it (fkParentIsModified), and
// an inserted parent row counts the orphans it adopts only while a violation is
// outstanding (OP_FkIfZero). Each case is checked against the oracle.

import "testing"

func TestFKParentScanSkipMatchesOracle(t *testing.T) {
	parent := []string{
		`PRAGMA foreign_keys=ON`,
		`CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT UNIQUE, a, b, v, UNIQUE(a,b))`,
		`INSERT INTO p VALUES(1,'one',1,1,'x'),(2,'two',2,2,'y'),(3,'three',3,3,'z')`,
	}
	with := func(tail ...string) []string { return append(append([]string(nil), parent...), tail...) }
	cases := []struct {
		name  string
		stmts []string
	}{
		{"nonkey-update-each-action", with(
			`CREATE TABLE c1(x REFERENCES p(id))`,
			`CREATE TABLE c2(x REFERENCES p(id) ON UPDATE CASCADE ON DELETE CASCADE)`,
			`CREATE TABLE c3(x REFERENCES p(id) ON UPDATE SET NULL)`,
			`CREATE TABLE c4(x DEFAULT 3 REFERENCES p(id) ON UPDATE SET DEFAULT)`,
			`CREATE TABLE c5(x REFERENCES p(id) ON UPDATE RESTRICT)`,
			`INSERT INTO c1 VALUES(1),(1),(2)`, `INSERT INTO c2 VALUES(1),(2)`, `INSERT INTO c3 VALUES(1)`,
			`INSERT INTO c4 VALUES(1)`, `INSERT INTO c5 VALUES(2)`,
			`UPDATE p SET v=v||'!'`,
			`UPDATE p SET v='q', a=a WHERE id=1`,
			`UPDATE p SET id=id WHERE id=2`,
			`UPDATE p SET id=10 WHERE id=1`,
			`UPDATE p SET id=11 WHERE id=3`,
			`UPDATE p SET rowid=12 WHERE id=3`,
			`UPDATE p SET id=13 WHERE id=2`,
			`SELECT * FROM p ORDER BY id`,
			`SELECT 'c1',x FROM c1 UNION ALL SELECT 'c2',x FROM c2 UNION ALL SELECT 'c3',x FROM c3 UNION ALL SELECT 'c4',x FROM c4 UNION ALL SELECT 'c5',x FROM c5`,
		)},
		{"nonkey-update-text-and-composite-keys", with(
			`CREATE TABLE ck(x REFERENCES p(k) ON UPDATE CASCADE)`,
			`CREATE TABLE cc(x, y, FOREIGN KEY(x,y) REFERENCES p(a,b) ON UPDATE CASCADE)`,
			`CREATE TABLE cr(x, y, FOREIGN KEY(x,y) REFERENCES p(a,b))`,
			`INSERT INTO ck VALUES('one'),('two')`, `INSERT INTO cc VALUES(1,1),(2,2)`, `INSERT INTO cr VALUES(3,3)`,
			`UPDATE p SET v=1, id=id+100`,
			`UPDATE p SET k=upper(k) WHERE a=1`,
			`UPDATE p SET b=b+10 WHERE a<3`,
			`UPDATE p SET a=9 WHERE a=3`,
			`UPDATE p SET v=2 WHERE a=3`,
			`SELECT * FROM p ORDER BY id`,
			`SELECT * FROM ck`, `SELECT * FROM cc`, `SELECT * FROM cr`,
		)},
		{"nonkey-update-keeps-deferred-violation", with(
			`CREATE TABLE cd(x REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED)`,
			`BEGIN`,
			`INSERT INTO cd VALUES(7)`,
			`UPDATE p SET v='u'`,
			`UPDATE p SET v='w' WHERE id=1`,
			`COMMIT`,
			`UPDATE p SET id=7 WHERE id=1`,
			`COMMIT`,
			`SELECT * FROM cd`, `SELECT id FROM p ORDER BY id`,
		)},
		{"key-update-adopts-deferred-orphan", with(
			`CREATE TABLE cd(x REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED)`,
			`INSERT INTO cd VALUES(1)`,
			`BEGIN`,
			`INSERT INTO cd VALUES(8)`,
			`UPDATE p SET id=8 WHERE id=2`,
			`COMMIT`,
			`BEGIN`,
			`UPDATE p SET id=9 WHERE id=1`,
			`UPDATE p SET v='n' WHERE id=3`,
			`COMMIT`,
			`ROLLBACK`,
			`SELECT * FROM cd ORDER BY x`, `SELECT id FROM p ORDER BY id`,
		)},
		{"defer-foreign-keys-pragma", with(
			`CREATE TABLE c1(x REFERENCES p(id))`,
			`INSERT INTO c1 VALUES(1)`,
			`PRAGMA defer_foreign_keys=ON`,
			`BEGIN`,
			`UPDATE p SET id=5 WHERE id=1`,
			`UPDATE p SET v='m'`,
			`INSERT INTO p(id) VALUES(1)`,
			`COMMIT`,
			`SELECT * FROM c1`, `SELECT id FROM p ORDER BY id`,
		)},
		{"update-or-replace-parent", with(
			`CREATE TABLE c1(x REFERENCES p(id) ON DELETE CASCADE)`,
			`CREATE TABLE c2(x REFERENCES p(id))`,
			`INSERT INTO c1 VALUES(1),(2)`, `INSERT INTO c2 VALUES(3)`,
			`UPDATE OR REPLACE p SET k='two' WHERE id=1`,
			`UPDATE OR REPLACE p SET k='one' WHERE id=3`,
			`UPDATE OR REPLACE p SET v='same' WHERE id=2`,
			`SELECT * FROM p ORDER BY id`, `SELECT * FROM c1`, `SELECT * FROM c2`,
		)},
		{"self-referencing", []string{
			`PRAGMA foreign_keys=ON`,
			`CREATE TABLE t(id INTEGER PRIMARY KEY, up REFERENCES t(id) ON UPDATE CASCADE, v)`,
			`INSERT INTO t VALUES(1,NULL,'a'),(2,1,'b'),(3,2,'c')`,
			`UPDATE t SET v=v||v`,
			`UPDATE t SET up=up WHERE id=3`,
			`UPDATE t SET id=id+10 WHERE id=2`,
			`INSERT INTO t VALUES(4,5,'d'),(5,4,'e')`,
			`INSERT INTO t VALUES(6,7,'f')`,
			`INSERT INTO t SELECT id+20, id+21, v FROM t WHERE id<4`,
			`INSERT INTO t SELECT 30, 30, 'self'`,
			`SELECT * FROM t ORDER BY id`,
		}},
		{"rowid-parent-without-ipk", []string{
			`PRAGMA foreign_keys=ON`,
			`CREATE TABLE p(a, v)`,
			`CREATE TABLE c(x REFERENCES p)`,
			`INSERT INTO p VALUES(1,'x')`,
			`UPDATE p SET v='y'`,
			`INSERT INTO c VALUES(1)`,
			`SELECT * FROM p`,
		}},
		{"insert-parent-adopts-deferred-orphans", with(
			`CREATE TABLE cd(x REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED)`,
			`CREATE TABLE ck(x, y, FOREIGN KEY(x,y) REFERENCES p(a,b) DEFERRABLE INITIALLY DEFERRED)`,
			`BEGIN`,
			`INSERT INTO cd VALUES(7),(7),(8)`,
			`INSERT INTO ck VALUES(9,9)`,
			`INSERT INTO p(id) VALUES(7)`,
			`COMMIT`,
			`INSERT INTO p(id,a,b) VALUES(8,9,9)`,
			`COMMIT`,
			`SELECT * FROM cd ORDER BY x`, `SELECT id,a,b FROM p ORDER BY id`,
		)},
		{"insert-parent-other-counter", with(
			`CREATE TABLE cd(x REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED)`,
			`CREATE TABLE ci(x REFERENCES p(id))`,
			`INSERT INTO ci VALUES(1)`,
			`BEGIN`,
			`INSERT INTO cd VALUES(40)`,
			`INSERT INTO p(id) VALUES(41)`,
			`INSERT INTO ci VALUES(42)`,
			`INSERT INTO p(id) VALUES(40),(42)`,
			`COMMIT`,
			`SELECT id FROM p ORDER BY id`,
		)},
		{"insert-or-replace-and-upsert-parent", with(
			`CREATE TABLE c1(x REFERENCES p(id) ON DELETE CASCADE)`,
			`CREATE TABLE c2(x REFERENCES p(id))`,
			`CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`,
			`INSERT INTO c1 VALUES(1),(2)`, `INSERT INTO c2 VALUES(3)`, `INSERT INTO ck VALUES('two')`,
			`INSERT OR REPLACE INTO p(id,k) VALUES(4,'one'),(5,'two')`,
			`INSERT OR REPLACE INTO p(id,k) VALUES(6,'three')`,
			`INSERT INTO p(id,k) VALUES(4,'four') ON CONFLICT(id) DO UPDATE SET id=44`,
			`INSERT INTO p(id,k) VALUES(3,'z') ON CONFLICT(id) DO UPDATE SET v='up'`,
			`SELECT * FROM p ORDER BY id`, `SELECT * FROM c1`, `SELECT * FROM c2`, `SELECT * FROM ck`,
		)},
		{"insert-parent-with-trigger", with(
			`CREATE TABLE c1(x REFERENCES p(id))`,
			`CREATE TRIGGER tp AFTER INSERT ON p BEGIN INSERT INTO c1 VALUES(new.id); END`,
			`CREATE TRIGGER tb BEFORE INSERT ON p WHEN new.id=60 BEGIN INSERT INTO c1 VALUES(61); END`,
			`INSERT INTO p(id) VALUES(50),(51)`,
			`INSERT INTO p(id) VALUES(60)`,
			`INSERT INTO p(id) SELECT 61`,
			`SELECT * FROM c1 ORDER BY x`, `SELECT id FROM p ORDER BY id`,
		)},
		{"insert-parent-immediate-orphans-in-one-statement", []string{
			`PRAGMA foreign_keys=ON`,
			`CREATE TABLE p(id INTEGER PRIMARY KEY)`,
			`CREATE TABLE c(x REFERENCES p(id))`,
			`CREATE TRIGGER t AFTER INSERT ON c BEGIN INSERT INTO p VALUES(new.x); END`,
			`INSERT INTO c VALUES(1),(2)`,
			`INSERT INTO c VALUES(1)`,
			`SELECT * FROM c`, `SELECT * FROM p`,
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			differ(t, "fkscan/"+c.name, c.stmts)
		})
	}
}
