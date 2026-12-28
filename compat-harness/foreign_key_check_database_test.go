package compat

import "testing"

// TestForeignKeyCheckInOtherDatabasesMatchesOracle: a TEMP or attached child
// finds its parent, and the parent its unique key, in its own database, also
// when main has a table of that name.
func TestForeignKeyCheckInOtherDatabasesMatchesOracle(t *testing.T) {
	for _, in := range []string{"temp", "aux"} {
		check := []string{`SELECT * FROM pragma_foreign_key_check('c', '` + in + `')`, `SELECT * FROM pragma_foreign_key_check(NULL, '` + in + `')`, `SELECT * FROM pragma_foreign_key_check(NULL, 'main')`, `SELECT * FROM pragma_foreign_key_check('m', 'main')`, `SELECT * FROM pragma_foreign_key_check('c')`, `SELECT * FROM pragma_foreign_key_check`}
		stmts := []string{`ATTACH ':memory:' AS aux`, `CREATE TABLE p(k TEXT PRIMARY KEY)`, `INSERT INTO p VALUES('main'), ('both')`, `CREATE TABLE m(k REFERENCES p)`, `INSERT INTO m VALUES('main'), ('both'), ('other'), (NULL)`,
			`CREATE TABLE ` + in + `.p(k TEXT PRIMARY KEY)`, `INSERT INTO ` + in + `.p VALUES('other'), ('both')`, `CREATE TABLE ` + in + `.c(k REFERENCES p)`, `INSERT INTO c VALUES('main'), ('both'), ('other'), (NULL)`}
		stmts = append(append(stmts, check...), `BEGIN`, `DELETE FROM `+in+`.p WHERE k = 'both'`)
		stmts = append(append(stmts, check...), `ROLLBACK`)
		stmts = append(append(stmts, check...), `CREATE TABLE q(k)`, `CREATE UNIQUE INDEX q_k ON q(k)`, `CREATE TABLE `+in+`.q(k)`, `CREATE TABLE `+in+`.d(k REFERENCES q(k))`,
			`PRAGMA `+in+`.foreign_key_check(d)`, `PRAGMA `+in+`.foreign_key_check`, `PRAGMA main.foreign_key_check`, `CREATE UNIQUE INDEX `+in+`.q_u ON q(k)`, `DROP INDEX main.q_k`, `PRAGMA `+in+`.foreign_key_check(d)`)
		cfaDiffer(t, in, stmts)
	}
}
