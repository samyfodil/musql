package compat

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// TestForeignKeyCheckOfEachTypeMatchesOracle checks children of each type
// against a parent of each type. The parent column's affinity and collation
// decide, so the INTEGER 5 finds the TEXT '5' and not the TEXT '05'.
func TestForeignKeyCheckOfEachTypeMatchesOracle(t *testing.T) {
	types := []string{"", "INTEGER", "TEXT", "REAL", "NUMERIC", "BLOB", "TEXT COLLATE NOCASE", "TEXT COLLATE RTRIM"}
	vals := []string{"5", "'5'", "'05'", "5.0", "5.5", "'5.5'", "'abc'", "'ABC'", "'abc '", "x'35'", "x'616263'", "''", "x''", "-1", "0", "-0.0", "9007199254740992.0", "9e999", "'é'", "'É'", "'Ā'", "'｡'", "'😀'", "'😁'", "NULL"}
	for _, enc := range []string{"UTF-8", "UTF-16le"} {
		for _, pt := range append(types, "INTEGER PRIMARY KEY") {
			for _, ct := range types {
				unique := " UNIQUE"
				if pt == "INTEGER PRIMARY KEY" {
					unique = ""
				}
				for half := range 2 {
					stmts := []string{"PRAGMA encoding = '" + enc + "'", "CREATE TABLE p(k " + pt + unique + ")", "CREATE TABLE c(id INTEGER PRIMARY KEY, k " + ct + " REFERENCES p(k))"}
					for i, v := range vals {
						stmts = append(stmts, fmt.Sprintf("INSERT INTO c VALUES(%d, %s)", i, v))
						if i%2 == half {
							stmts = append(stmts, fmt.Sprintf("INSERT OR IGNORE INTO p VALUES(%s)", v))
						}
					}
					cfaDiffer(t, fmt.Sprintf("%s, parent %q, child %q", enc, pt, ct), append(stmts, `SELECT * FROM pragma_foreign_key_check('c')`, `VACUUM`, `SELECT * FROM pragma_foreign_key_check('c')`))
				}
			}
		}
	}
}

// fkcSchema has a foreign key of each shape, two of them on one table.
var fkcSchema = []string{
	`CREATE TABLE p(id INTEGER PRIMARY KEY, s TEXT COLLATE NOCASE UNIQUE, a INT, b TEXT, n INT, UNIQUE(a, b))`,
	`CREATE UNIQUE INDEX p_n ON p(n)`,
	`CREATE TABLE w(a TEXT, b INT, PRIMARY KEY(a, b)) WITHOUT ROWID`,
	`CREATE TABLE g(x INT, k INT AS (x * 2) UNIQUE, st INT AS (x + 1) STORED UNIQUE)`,
	`CREATE TABLE c(id INTEGER PRIMARY KEY, pid INT REFERENCES p, s TEXT REFERENCES p(s), a INT, b TEXT, n INT REFERENCES p(n), FOREIGN KEY(b, a) REFERENCES p(b, a), FOREIGN KEY(b, a) REFERENCES w)`,
	`CREATE TABLE d(b INT, a TEXT, n INT, PRIMARY KEY(n, a), FOREIGN KEY(a, b) REFERENCES w) WITHOUT ROWID`,
	`CREATE TABLE gone(x REFERENCES nowhere, y REFERENCES nowhere(z))`,
	`CREATE TABLE self(id INTEGER PRIMARY KEY, up REFERENCES self)`,
	`CREATE TABLE gen(x INT, k INT AS (x + 1) REFERENCES g(k), st INT AS (x) STORED REFERENCES g(st))`,
	`CREATE VIEW seen AS SELECT * FROM c`,
	`CREATE TABLE none(x)`,
}

var fkcTables = []string{"p", "w", "g", "c", "d", "gone", "self", "gen", "seen", "none", "sqlite_master"}

func fkcRows(n int) []string {
	c := fmt.Sprintf(`WITH RECURSIVE i(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM i WHERE i < %d) `, n)
	return []string{
		c + `INSERT INTO p SELECT i, 'Key' || i, i % 7, 'b' || i, i * 3 FROM i WHERE i % 13`,
		c + `INSERT INTO w SELECT 'b' || i, i % 7 FROM i WHERE i % 5`,
		c + `INSERT INTO g(x) SELECT i FROM i WHERE i % 3`,
		c + `INSERT INTO c SELECT i, i, nullif('kEY' || (i + 5), 'kEY20'), nullif(i % 7, 4), 'b' || i, i FROM i`,
		c + `INSERT INTO d SELECT i % 7, 'b' || i, i % 10 FROM i`,
		c + `INSERT INTO gone SELECT nullif(i % 4, 1), i FROM i WHERE i % 9 = 0`,
		c + `INSERT INTO self SELECT i, nullif(i * 2, 10) FROM i`,
		c + `INSERT INTO gen(x) SELECT i FROM i`,
	}
}

func fkcEach() (out []string) {
	for _, tbl := range fkcTables {
		out = append(out, `SELECT * FROM pragma_foreign_key_check('`+tbl+`')`)
	}
	return out
}

// TestForeignKeyCheckSeekMatchesOracle covers keys of every shape, over rows a
// merge put in the file and rows the same transaction wrote and rolled back.
func TestForeignKeyCheckSeekMatchesOracle(t *testing.T) {
	for _, merged := range []bool{false, true} {
		stmts := append(append([]string{}, fkcSchema...), fkcRows(200)...)
		if merged {
			stmts = append(stmts, `VACUUM`)
		}
		stmts = append(append(stmts, fkcEach()...), `BEGIN`, `DELETE FROM p WHERE id BETWEEN 20 AND 30`, `UPDATE p SET n = -n, a = a + 1 WHERE id % 10 = 0`, `INSERT INTO w VALUES('b5', 5)`, `DELETE FROM g WHERE x = 7`)
		stmts = append(append(stmts, fkcEach()...), `SAVEPOINT s`, `DELETE FROM p`, `UPDATE c SET s = NULL WHERE id > 5`)
		stmts = append(append(stmts, fkcEach()...), `ROLLBACK TO s`)
		stmts = append(append(stmts, fkcEach()...), `COMMIT`)
		stmts = append(append(stmts, fkcEach()...), `CREATE TABLE bad(x REFERENCES p(a))`, `PRAGMA foreign_key_check(bad)`, `PRAGMA foreign_key_check`, `PRAGMA foreign_key_check(nosuch)`, `SELECT * FROM pragma_foreign_key_check('c')`, `DROP TABLE bad`,
			`CREATE TABLE onview(x REFERENCES seen(id))`, `PRAGMA foreign_key_check(onview)`, `DROP TABLE onview`)
		cfaDiffer(t, fmt.Sprintf("each shape, merged=%v", merged), stmts)
	}
}

// TestForeignKeyCheckOfRandomRowsMatchesOracle checks after random writes.
func TestForeignKeyCheckOfRandomRowsMatchesOracle(t *testing.T) {
	for seed := range uint64(8) {
		r := rand.New(rand.NewPCG(seed, 731))
		id := func() int { return 1 + r.IntN(60) }
		stmts := append(append([]string{}, fkcSchema...), fkcRows(40)...)
		if seed%2 == 1 {
			stmts = append(stmts, `VACUUM`)
		}
		tx := false
		for i := range 400 {
			switch r.IntN(9) {
			case 0:
				stmts = append(stmts, fmt.Sprintf(`DELETE FROM p WHERE id = %d`, id()))
			case 1:
				stmts = append(stmts, fmt.Sprintf(`REPLACE INTO p VALUES(%d, 'KEY%d', %d, 'b%d', %d)`, id(), id(), r.IntN(7), id(), id()))
			case 2:
				stmts = append(stmts, fmt.Sprintf(`INSERT OR IGNORE INTO w VALUES('b%d', %d)`, id(), r.IntN(7)), fmt.Sprintf(`DELETE FROM w WHERE a = 'b%d'`, id()))
			case 3:
				stmts = append(stmts, fmt.Sprintf(`REPLACE INTO c VALUES(%d, %d, 'key%d', %d, 'b%d', %d)`, id(), id(), id(), r.IntN(7), id(), id()))
			case 4:
				stmts = append(stmts, fmt.Sprintf(`UPDATE c SET a = %d, n = '%d', s = NULL WHERE id = %d`, r.IntN(7), id(), id()))
			case 5:
				stmts = append(stmts, fmt.Sprintf(`REPLACE INTO d VALUES(%d, 'b%d', %d)`, r.IntN(7), id(), r.IntN(10)), fmt.Sprintf(`DELETE FROM self WHERE id = %d`, id()))
			case 6:
				stmts = append(stmts, fmt.Sprintf(`INSERT OR IGNORE INTO g(x) VALUES(%d)`, id()), fmt.Sprintf(`DELETE FROM g WHERE x = %d`, id()))
			case 7:
				if tx {
					stmts = append(stmts, []string{`COMMIT`, `ROLLBACK`}[r.IntN(2)])
				} else {
					stmts = append(stmts, `BEGIN`)
				}
				tx = !tx
			case 8:
				if tx {
					stmts = append(stmts, []string{`SAVEPOINT a`, `ROLLBACK TO a`}[r.IntN(2)])
				}
			}
			if i%20 == 19 {
				stmts = append(stmts, fkcEach()...)
			}
		}
		cfaDiffer(t, fmt.Sprintf("random rows %d", seed), stmts)
	}
}
