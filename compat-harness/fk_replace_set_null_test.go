package compat

// A REPLACE that deletes a parent row fires the child's ON DELETE action before
// the replacement row is checked and stored (insert.c's sqlite3GenerateRowDelete
// runs sqlite3FkActions), so a SET NULL child is already NULL when the new row
// with the same key goes in.

import "testing"

func TestFKReplaceParentActionMatchesOracle(t *testing.T) {
	dump := []string{`SELECT * FROM p ORDER BY 1`, `SELECT rowid, quote(x) FROM ck ORDER BY rowid`, `SELECT * FROM pragma_foreign_key_check`}
	script := func(parent, child string, seed []string, stmt string) []string {
		out := []string{`PRAGMA foreign_keys=ON`, parent, child}
		out = append(out, seed...)
		out = append(out, stmt)
		return append(out, dump...)
	}
	textP := `CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT UNIQUE)`
	seedText := []string{`INSERT INTO p VALUES(2,'two'),(3,'three')`, `INSERT INTO ck VALUES('two'),('three'),('two')`}
	cases := []struct {
		name  string
		stmts []string
	}{
		{"issue", []string{
			`PRAGMA foreign_keys=ON`,
			`CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT UNIQUE)`,
			`INSERT INTO p VALUES(2,'two')`,
			`CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`,
			`INSERT INTO ck VALUES('two')`,
			`INSERT OR REPLACE INTO p VALUES(5,'two')`,
			dump[0], dump[1], dump[2],
		}},
		{"multirow-with-cascade-sibling", []string{
			`PRAGMA foreign_keys=ON`,
			`CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT UNIQUE, a, b, v, UNIQUE(a,b))`,
			`INSERT INTO p VALUES(1,'one',1,1,'x'),(2,'two',2,2,'y'),(3,'three',3,3,'z')`,
			`CREATE TABLE c1(x REFERENCES p(id) ON DELETE CASCADE)`,
			`CREATE TABLE c2(x REFERENCES p(id))`,
			`CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`,
			`INSERT INTO c1 VALUES(1),(2)`, `INSERT INTO c2 VALUES(3)`, `INSERT INTO ck VALUES('two')`,
			`INSERT OR REPLACE INTO p(id,k) VALUES(4,'one'),(5,'two')`,
			`INSERT OR REPLACE INTO p(id,k) VALUES(6,'three')`,
			`INSERT INTO p(id,k) VALUES(4,'four') ON CONFLICT(id) DO UPDATE SET id=44`,
			`INSERT INTO p(id,k) VALUES(3,'z') ON CONFLICT(id) DO UPDATE SET v='up'`,
			`SELECT * FROM p ORDER BY id`, `SELECT * FROM c1`, `SELECT * FROM c2`, `SELECT * FROM ck`,
		}},
		{"update-or-replace-with-cascade-sibling", []string{
			`PRAGMA foreign_keys=ON`,
			`CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT UNIQUE)`,
			`INSERT INTO p VALUES(1,'one'),(2,'two'),(3,'three')`,
			`CREATE TABLE c1(x REFERENCES p(id) ON DELETE CASCADE)`,
			`CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`,
			`INSERT INTO c1 VALUES(1),(2),(3)`, `INSERT INTO ck VALUES('two'),('three')`,
			`UPDATE OR REPLACE p SET k='two' WHERE id=3`,
			`SELECT * FROM p ORDER BY id`, `SELECT * FROM c1`, `SELECT quote(x) FROM ck`,
		}},
		{"update-or-replace-child-of-both", []string{
			`PRAGMA foreign_keys=ON`,
			`CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT UNIQUE)`,
			`INSERT INTO p VALUES(1,'one'),(2,'two'),(3,'three')`,
			`CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL, y REFERENCES p(id))`,
			`INSERT INTO ck VALUES('two',3),('one',1)`,
			`UPDATE OR REPLACE p SET k='two' WHERE id=3`,
			`INSERT OR REPLACE INTO p VALUES(4,'one')`,
			`SELECT * FROM p ORDER BY id`, `SELECT quote(x), y FROM ck`,
		}},
		{"replace-victim-triggers", []string{
			`PRAGMA foreign_keys=ON`, `PRAGMA recursive_triggers=ON`,
			`CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT UNIQUE)`,
			`INSERT INTO p VALUES(1,'one'),(2,'two'),(3,'three')`,
			`CREATE TABLE c1(x REFERENCES p(id) ON DELETE CASCADE)`,
			`CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`,
			`CREATE TABLE lg(a, b)`,
			`CREATE TRIGGER pd AFTER DELETE ON p BEGIN INSERT INTO lg SELECT old.id, count(*) FROM ck WHERE x IS NULL; END`,
			`INSERT INTO c1 VALUES(1),(2),(3)`, `INSERT INTO ck VALUES('two'),('one')`,
			`INSERT OR REPLACE INTO p VALUES(4,'one'),(5,'two')`,
			`UPDATE OR REPLACE p SET k='three' WHERE id=4`,
			`SELECT * FROM p ORDER BY id`, `SELECT * FROM c1`, `SELECT quote(x) FROM ck`, `SELECT * FROM lg`,
		}},
		{"self-referencing-cascade", []string{
			`PRAGMA foreign_keys=ON`,
			`CREATE TABLE t11(x INTEGER PRIMARY KEY, parent REFERENCES t11 ON DELETE CASCADE)`,
			`INSERT INTO t11 VALUES(1,NULL),(2,1),(3,2)`,
			`INSERT OR REPLACE INTO t11 VALUES(2,3)`,
			`SELECT * FROM t11`,
			`INSERT OR REPLACE INTO t11 VALUES(2,1)`,
			`SELECT * FROM t11`,
		}},
		{"cascade-removes-later-victim", []string{
			`PRAGMA foreign_keys=ON`,
			`CREATE TABLE s(id INTEGER PRIMARY KEY, k UNIQUE, up REFERENCES s(id) ON DELETE CASCADE)`,
			`INSERT INTO s VALUES(1,'a',NULL),(2,'b',1),(3,'c',NULL)`,
			`INSERT OR REPLACE INTO s VALUES(1,'b',3)`,
			`SELECT * FROM s ORDER BY id`,
		}},
		{"text-set-null", script(textP, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`, seedText, `INSERT OR REPLACE INTO p VALUES(5,'two')`)},
		{"text-set-null-replace-into", script(textP, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`, seedText, `REPLACE INTO p VALUES(5,'two')`)},
		{"text-set-null-new-key", script(textP, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`, seedText, `INSERT OR REPLACE INTO p VALUES(2,'deux')`)},
		{"text-set-null-two-victims", script(textP, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`, seedText, `INSERT OR REPLACE INTO p VALUES(3,'two')`)},
		{"text-set-null-multirow", script(textP, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`, seedText, `INSERT OR REPLACE INTO p VALUES(5,'two'),(6,'three')`)},
		{"text-set-default", script(textP, `CREATE TABLE ck(x DEFAULT 'three' REFERENCES p(k) ON DELETE SET DEFAULT)`, seedText, `INSERT OR REPLACE INTO p VALUES(5,'two')`)},
		{"text-set-default-missing", script(textP, `CREATE TABLE ck(x DEFAULT 'nine' REFERENCES p(k) ON DELETE SET DEFAULT)`, seedText, `INSERT OR REPLACE INTO p VALUES(5,'two')`)},
		{"text-cascade", script(textP, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE CASCADE)`, seedText, `INSERT OR REPLACE INTO p VALUES(5,'two')`)},
		{"text-no-action", script(textP, `CREATE TABLE ck(x REFERENCES p(k))`, seedText, `INSERT OR REPLACE INTO p VALUES(5,'two')`)},
		{"text-restrict", script(textP, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE RESTRICT)`, seedText, `INSERT OR REPLACE INTO p VALUES(5,'two')`)},
		{"text-nocase-key", script(`CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT COLLATE NOCASE UNIQUE)`, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`,
			seedText, `INSERT OR REPLACE INTO p VALUES(5,'TWO')`)},
		{"int-unique-set-null", script(`CREATE TABLE p(id INTEGER PRIMARY KEY, k INT UNIQUE)`, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`,
			[]string{`INSERT INTO p VALUES(2,20),(3,30)`, `INSERT INTO ck VALUES(20),(30)`}, `INSERT OR REPLACE INTO p VALUES(5,20)`)},
		{"rowid-key-set-null", script(`CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT)`, `CREATE TABLE ck(x REFERENCES p(id) ON DELETE SET NULL)`,
			[]string{`INSERT INTO p VALUES(2,'two'),(3,'three')`, `INSERT INTO ck VALUES(2),(3)`}, `INSERT OR REPLACE INTO p VALUES(2,'deux')`)},
		{"without-rowid-parent", script(`CREATE TABLE p(k TEXT PRIMARY KEY, v) WITHOUT ROWID`, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`,
			[]string{`INSERT INTO p VALUES('two',2),('three',3)`, `INSERT INTO ck VALUES('two'),('three')`}, `INSERT OR REPLACE INTO p VALUES('two',5)`)},
		{"update-or-replace", script(textP, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`, seedText, `UPDATE OR REPLACE p SET k='two' WHERE id=3`)},
		{"constraint-replace", script(`CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT UNIQUE ON CONFLICT REPLACE)`, `CREATE TABLE ck(x REFERENCES p(k) ON DELETE SET NULL)`,
			seedText, `INSERT INTO p VALUES(5,'two')`)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfaDiffer(t, "fkreplace/"+c.name, c.stmts)
		})
	}
}
