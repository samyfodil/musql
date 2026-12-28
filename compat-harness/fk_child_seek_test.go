package compat

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// TestFKChildSeekOfEachTypeMatchesOracle deletes, and moves the key of, a parent
// of each type pointed to by a child of each type its values compare to as they
// are stored: numbers to numbers, text to text, untyped to untyped.
func TestFKChildSeekOfEachTypeMatchesOracle(t *testing.T) {
	vals := []string{"5", "'5'", "'05'", "5.0", "5.5", "'5.5'", "'abc'", "'ABC'", "'abc '", "x'35'", "9007199254740993", "9007199254740992.0"}
	for _, types := range [][]string{{"INTEGER", "REAL", "NUMERIC"}, {"TEXT", "TEXT COLLATE NOCASE", "TEXT COLLATE RTRIM"}, {"", "BLOB"}} {
		for _, pt := range types {
			for _, ct := range types {
				for _, setup := range [][]string{
					{fmt.Sprintf("CREATE TABLE c(id INTEGER PRIMARY KEY, k %s REFERENCES p(k))", ct)},
					{"PRAGMA encoding = 'UTF-16le'", fmt.Sprintf("CREATE TABLE c(id INTEGER PRIMARY KEY, k %s REFERENCES p(k) ON DELETE SET NULL)", ct)},
					{fmt.Sprintf("CREATE TABLE c(id INTEGER PRIMARY KEY, k %s REFERENCES p(k) ON DELETE CASCADE ON UPDATE SET NULL)", ct), "CREATE INDEX ck ON c(k)"},
				} {
					stmts := append(setup, fmt.Sprintf("CREATE TABLE p(id INTEGER PRIMARY KEY, k %s UNIQUE)", pt))
					for i, v := range vals {
						stmts = append(stmts, fmt.Sprintf("INSERT OR IGNORE INTO p VALUES(%d, %s)", i, v), fmt.Sprintf("INSERT INTO c VALUES(%d, %s)", i, v))
					}
					stmts = append(stmts, "PRAGMA foreign_keys=ON")
					for i := range vals {
						for _, s := range []string{"DELETE FROM p WHERE id = %d", "UPDATE p SET k = 'moved' WHERE id = %d"} {
							stmts = append(stmts, "SAVEPOINT s", fmt.Sprintf(s, i), "SELECT id, typeof(k), k FROM c ORDER BY id", "ROLLBACK TO s", "RELEASE s")
						}
					}
					cfaDiffer(t, fmt.Sprintf("parent %q child %q, %s", pt, ct, setup), stmts)
				}
			}
		}
	}
}

// fkChildSeekSchema is a parent with a key of each kind and a child for each
// place a child key can live and each action, one pointing to itself, and one
// whose rows other tables point to in turn. Triggers write down each row an
// action touches, read back in the order it does within one table.
var fkChildSeekSchema = []string{
	`CREATE TABLE p(id INTEGER PRIMARY KEY, s TEXT COLLATE NOCASE UNIQUE, a INT, b TEXT, r REAL UNIQUE, UNIQUE(a, b))`,
	`CREATE TABLE seen(at TEXT, x, y)`,
	`CREATE TABLE plain(id INTEGER PRIMARY KEY, pid INT REFERENCES p(id))`,
	`CREATE TABLE casc(id INTEGER PRIMARY KEY, pid INT REFERENCES p(id) ON DELETE CASCADE ON UPDATE CASCADE, n INT)`,
	`CREATE INDEX casc_pid ON casc(pid, n DESC)`,
	`CREATE TABLE grand(id INTEGER PRIMARY KEY, cid REFERENCES casc(id) ON DELETE CASCADE ON UPDATE SET NULL)`,
	`CREATE INDEX grand_part ON grand(cid) WHERE id > 50`,
	`CREATE TABLE nulls(id INTEGER PRIMARY KEY, s TEXT REFERENCES p(s) ON DELETE SET NULL ON UPDATE CASCADE)`,
	`CREATE INDEX nulls_low ON nulls(lower(s))`,
	`CREATE TABLE dflt(id INTEGER PRIMARY KEY, pid INT DEFAULT 1 REFERENCES p(id) ON DELETE SET DEFAULT ON UPDATE SET DEFAULT)`,
	`CREATE TABLE two(b TEXT, a INT, n INT, PRIMARY KEY(a, b, n), FOREIGN KEY(a, b) REFERENCES p(a, b) ON DELETE CASCADE ON UPDATE CASCADE) WITHOUT ROWID`,
	`CREATE TABLE same(id INTEGER PRIMARY KEY REFERENCES p(id) ON DELETE CASCADE ON UPDATE CASCADE, x)`,
	`CREATE TABLE tree(id INTEGER PRIMARY KEY, up INT REFERENCES tree(id) ON DELETE CASCADE)`,
	`CREATE TABLE later(id INTEGER PRIMARY KEY, r REAL REFERENCES p(r) DEFERRABLE INITIALLY DEFERRED)`,
	`CREATE TABLE strict(id INTEGER PRIMARY KEY, pid INT REFERENCES p(id) ON DELETE RESTRICT ON UPDATE RESTRICT)`,
	`CREATE TRIGGER casc_gone AFTER DELETE ON casc BEGIN INSERT INTO seen VALUES('casc', OLD.id, (SELECT count(*) FROM casc WHERE pid = OLD.pid)); END`,
	`CREATE TRIGGER grand_gone BEFORE DELETE ON grand BEGIN INSERT INTO seen VALUES('grand', OLD.id, OLD.cid); END`,
	`CREATE TRIGGER two_gone AFTER DELETE ON two BEGIN INSERT INTO seen VALUES('two', OLD.a || OLD.b, OLD.n); END`,
	`CREATE TRIGGER nulls_moved AFTER UPDATE ON nulls BEGIN INSERT INTO seen VALUES('nulls', OLD.id, OLD.s || '>' || ifnull(NEW.s, 'null')); END`,
	`CREATE TRIGGER tree_gone AFTER DELETE ON tree BEGIN INSERT INTO seen VALUES('tree', OLD.id, OLD.up); END`,
}

func fkChildSeekRows(n int) []string {
	c := fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d) `, n)
	return []string{
		c + `INSERT INTO p SELECT i, 'Key' || i, i % 7, 'b' || i, i + 0.5 FROM c`,
		c + `INSERT INTO plain SELECT i, nullif(i % 9, 0) FROM c WHERE i % 3 = 0`,
		c + `INSERT INTO casc SELECT i, 10 + i % (SELECT count(*) FROM c) / 3, i % 5 FROM c`,
		c + `INSERT INTO grand SELECT i, i FROM c WHERE i % 2 = 0`,
		c + `INSERT INTO nulls SELECT i, 'kEY' || (5 + i / 2) FROM c`,
		c + `INSERT INTO dflt SELECT i, 20 + i % 40 FROM c WHERE i % 4 = 0`,
		c + `INSERT INTO two SELECT 'b' || i, i % 7, j.column1 FROM c, (VALUES(2),(1)) j`,
		c + `INSERT INTO same SELECT i, 0 FROM c WHERE i % 5 = 0`,
		c + `INSERT INTO tree SELECT i, nullif(i / 2, 0) FROM c`,
		c + `INSERT INTO later SELECT i, i + 0.5 FROM c WHERE i % 6 = 0`,
		c + `INSERT INTO strict SELECT i, i FROM c WHERE i % 11 = 0`,
	}
}

var fkChildSeekDump = []string{
	`SELECT * FROM seen WHERE at IN ('casc', 'grand') ORDER BY rowid`, `SELECT * FROM seen WHERE at = 'nulls' ORDER BY rowid`, `SELECT * FROM seen WHERE at = 'tree' ORDER BY rowid`,
	`SELECT * FROM seen WHERE at = 'two' ORDER BY x, y`, `SELECT count(*), sum(id), group_concat(s), sum(a), sum(r) FROM p`, `SELECT * FROM plain ORDER BY id`, `SELECT * FROM casc ORDER BY id`,
	`SELECT * FROM grand ORDER BY id`, `SELECT * FROM nulls ORDER BY id`, `SELECT * FROM dflt ORDER BY id`, `SELECT * FROM two ORDER BY a, b, n`,
	`SELECT * FROM same ORDER BY id`, `SELECT * FROM tree ORDER BY id`, `SELECT * FROM later ORDER BY id`, `SELECT * FROM strict ORDER BY id`,
}

// TestFKChildSeekMatchesOracle: the children a seek names are the ones C finds,
// over rows a merge put in the file and rows the same transaction wrote, moved,
// deleted and rolled back.
func TestFKChildSeekMatchesOracle(t *testing.T) {
	for _, merged := range []bool{false, true} {
		for _, n := range []int{60, 900} {
			stmts := append(append([]string{}, fkChildSeekSchema...), fkChildSeekRows(n)...)
			if merged {
				stmts = append(stmts, `VACUUM`)
			}
			stmts = append(stmts, `PRAGMA foreign_keys=ON`,
				`DELETE FROM p WHERE id = 12`, `DELETE FROM p WHERE id = 3`, `DELETE FROM p WHERE id = 33`,
				`UPDATE p SET id = 1012 WHERE id = 14`, `UPDATE p SET s = 'moved' WHERE id = 16`, `UPDATE p SET s = 'KEY17' WHERE id = 17`, `UPDATE p SET a = 100, b = 'new' WHERE id = 19`,
				`INSERT OR REPLACE INTO p VALUES(20, 'again', 1, 'b20', 20.5)`, `REPLACE INTO p VALUES(2000, 'key21', 3, 'x', 1)`,
				`BEGIN`,
				`INSERT INTO p VALUES(3000, 'fresh', 1, 'fresh', 0.25)`, `INSERT INTO casc VALUES(3001, 3000, 1), (3002, 3000, 9), (3003, 3000, 4)`, `INSERT INTO grand VALUES(3001, 3002), (3002, 3001)`,
				`UPDATE casc SET pid = 3000 WHERE id IN (40, 41)`, `UPDATE casc SET pid = 25 WHERE id = 3003`, `DELETE FROM casc WHERE id = 3001`,
				`SAVEPOINT a`, `DELETE FROM p WHERE id = 3000`, `SELECT * FROM seen WHERE at IN ('casc', 'grand') ORDER BY rowid`, `ROLLBACK TO a`, `SELECT count(*) FROM casc WHERE pid = 3000`,
				`UPDATE casc SET pid = 26 WHERE id = 3002`, `DELETE FROM p WHERE id = 3000`, `RELEASE a`,
				`DELETE FROM p WHERE id = 6`, `COMMIT`, // 6 leaves a deferred child behind
				`INSERT INTO p VALUES(6, 'back', 6, 'back', 6.5)`, `COMMIT`,
				`BEGIN`, `DELETE FROM p WHERE id = 24`, `DELETE FROM later WHERE r = 24.5`, `COMMIT`,
				`BEGIN`, `PRAGMA defer_foreign_keys=ON`, `DELETE FROM p WHERE id = 44`, `UPDATE strict SET pid = 45 WHERE pid = 44`, `COMMIT`,
				`DELETE FROM tree WHERE id = 5`, `DELETE FROM p WHERE id BETWEEN 25 AND 32`, `UPDATE p SET id = id + 5000 WHERE id BETWEEN 46 AND 54`,
				`ALTER TABLE plain ADD COLUMN late INT DEFAULT NULL REFERENCES p(id)`, `UPDATE plain SET late = 58 WHERE id = 57`, `DELETE FROM p WHERE id = 58`,
				`PRAGMA foreign_key_check`, `DELETE FROM strict`, `DELETE FROM plain`, `DELETE FROM later`, `DROP TABLE p`)
			cfaDiffer(t, fmt.Sprintf("children by seek, merged=%v, %d rows", merged, n), append(stmts, fkChildSeekDump...))
		}
	}
}

// TestFKChildSeekOfOddKeysMatchesOracle: a VIRTUAL child key, one that
// raises, text whose bytes are not its letters, and a child in the TEMP database
// and in an attached one.
func TestFKChildSeekOfOddKeysMatchesOracle(t *testing.T) {
	for _, merge := range []string{`SELECT 1`, `VACUUM`} {
		cfaDiffer(t, "virtual key, "+merge, []string{
			`CREATE TABLE p(id INTEGER PRIMARY KEY, a INT, UNIQUE(id, a))`, `INSERT INTO p VALUES(1, 1), (2, 1), (3, 1), (4, 1), (5, 1), (6, 1)`,
			`CREATE TABLE v(id INTEGER PRIMARY KEY, k INT AS (x + 1) REFERENCES p(id), x INT)`, `CREATE INDEX vk ON v(k)`, `INSERT INTO v VALUES(1, 1), (2, NULL)`,
			`CREATE TABLE st(id INTEGER PRIMARY KEY, k INT AS (x + 1) STORED REFERENCES p(id) ON DELETE CASCADE, x INT)`, `INSERT INTO st VALUES(1, 2), (2, 9)`,
			`CREATE TABLE w(k INTEGER PRIMARY KEY REFERENCES p(id) ON DELETE CASCADE) WITHOUT ROWID`, `INSERT INTO w VALUES(3), (4)`,
			`CREATE TABLE two(k INT, one INT AS (json_extract(x, '$')), x TEXT, FOREIGN KEY(k, one) REFERENCES p(id, a))`, `INSERT INTO two VALUES(4, '1'), (7, '9')`,
			`CREATE TABLE back(one INT AS (json_extract(x, '$')), k INT, x TEXT, FOREIGN KEY(one, k) REFERENCES p(a, id))`, `INSERT INTO back VALUES(6, '1')`, merge,
			`PRAGMA foreign_keys=ON`, `DELETE FROM p WHERE id = 1`, `DELETE FROM p WHERE id = 2`, `DELETE FROM p WHERE id = 3`, `DELETE FROM p WHERE id = 4`, `DELETE FROM p WHERE id = 5`, `DELETE FROM p WHERE id = 6`,
			`SELECT id FROM p`, `SELECT * FROM st`, `SELECT * FROM w`,
		})
		cfaDiffer(t, "virtual key that raises, "+merge, []string{
			`CREATE TABLE p(id INTEGER PRIMARY KEY)`, `INSERT INTO p VALUES(1), (2), (3)`,
			`CREATE TABLE c(k INT, x TEXT)`, `INSERT INTO c VALUES(1, '1'), (7, 'raises'), (2, '2')`, `ALTER TABLE c ADD COLUMN one INT AS (json_extract(x, '$')) REFERENCES p(id)`, merge,
			`PRAGMA foreign_keys=ON`, `DELETE FROM p WHERE id = 1`, `DELETE FROM p WHERE id = 3`, `DELETE FROM c WHERE k = 7`, `UPDATE c SET x = '3' WHERE k = 7`, `SELECT * FROM p`,
		})
		cfaDiffer(t, "malformed text, "+merge, []string{
			`PRAGMA encoding = 'UTF-16le'`, `CREATE TABLE p(k TEXT UNIQUE)`, `CREATE TABLE c(k TEXT REFERENCES p(k))`,
			"INSERT INTO p VALUES('\xc3'), ('a')", "INSERT INTO c VALUES('\xe2')", merge, `PRAGMA foreign_keys=ON`, "DELETE FROM p WHERE k = 'a'", `DELETE FROM p`, `SELECT count(*) FROM p`,
		})
	}
	for _, in := range []string{"temp", "aux"} {
		cfaDiffer(t, in, []string{
			`ATTACH ':memory:' AS aux`, `CREATE TABLE p(id INTEGER PRIMARY KEY)`, `INSERT INTO p VALUES(1), (2), (3)`,
			`CREATE TABLE ` + in + `.q(id INTEGER PRIMARY KEY)`, `INSERT INTO q VALUES(1), (2), (3)`,
			`CREATE TABLE ` + in + `.c(id INTEGER PRIMARY KEY, k INT REFERENCES q(id) ON UPDATE CASCADE)`, `CREATE INDEX ` + in + `.ck ON c(k)`, `INSERT INTO c VALUES(1, 1), (2, 1), (3, 3)`,
			`PRAGMA foreign_keys=ON`, `DELETE FROM q WHERE id = 1`, `DELETE FROM q WHERE id = 2`, `UPDATE q SET id = 9 WHERE id = 3`, `DELETE FROM p WHERE id = 1`,
			`BEGIN`, `UPDATE c SET k = 9 WHERE id = 1`, `DELETE FROM q WHERE id = 1`, `ROLLBACK`, `SELECT * FROM q`, `SELECT * FROM c`, `SELECT * FROM p`,
		})
	}
}

// TestFKChildSeekOfRandomWritesMatchesOracle runs random writes of the parent
// and its children, transactions and savepoints among them.
func TestFKChildSeekOfRandomWritesMatchesOracle(t *testing.T) {
	for seed := range uint64(8) {
		r := rand.New(rand.NewPCG(seed, 730))
		id := func() int { return 1 + r.IntN(80) }
		stmts := append(append([]string{}, fkChildSeekSchema...), fkChildSeekRows(60)...)
		if seed%2 == 1 {
			stmts = append(stmts, `VACUUM`)
		}
		stmts = append(stmts, `PRAGMA foreign_keys=ON`)
		tx := false
		for i := range 500 {
			switch r.IntN(18) {
			case 0, 1, 2:
				stmts = append(stmts, fmt.Sprintf(`DELETE FROM p WHERE id = %d`, id()))
			case 3, 4:
				stmts = append(stmts, fmt.Sprintf(`%s INTO p VALUES(%d, 'KEY%d', %d, 'b%d', %d.5)`, []string{"INSERT", "INSERT OR IGNORE", "REPLACE"}[r.IntN(3)], id(), id(), r.IntN(7), id(), id()))
			case 5:
				stmts = append(stmts, fmt.Sprintf(`UPDATE p SET id = %d WHERE id = %d`, id(), id()))
			case 6:
				stmts = append(stmts, fmt.Sprintf(`UPDATE p SET s = 'kEy%d', r = %d.5 WHERE id = %d`, id(), id(), id()))
			case 7:
				stmts = append(stmts, fmt.Sprintf(`UPDATE p SET a = %d, b = 'b%d' WHERE id = %d`, r.IntN(7), id(), id()))
			case 8, 9:
				stmts = append(stmts, fmt.Sprintf(`INSERT OR IGNORE INTO casc VALUES(%d, %d, %d)`, id(), id(), r.IntN(5)), fmt.Sprintf(`INSERT OR IGNORE INTO grand VALUES(%d, %d)`, id(), id()))
			case 10:
				stmts = append(stmts, fmt.Sprintf(`UPDATE casc SET pid = %d WHERE id %% 9 = %d`, id(), r.IntN(9)))
			case 11:
				stmts = append(stmts, fmt.Sprintf(`INSERT OR IGNORE INTO two SELECT b, a, %d FROM p WHERE id = %d`, r.IntN(4), id()), fmt.Sprintf(`UPDATE nulls SET s = 'Key%d' WHERE id = %d`, id(), id()))
			case 12:
				stmts = append(stmts, fmt.Sprintf(`INSERT OR IGNORE INTO tree VALUES(%d, %d)`, id(), id()), fmt.Sprintf(`DELETE FROM tree WHERE id = %d`, id()))
			case 13:
				stmts = append(stmts, fmt.Sprintf(`UPDATE plain SET pid = %d WHERE id = %d`, id(), id()), fmt.Sprintf(`DELETE FROM strict WHERE id = %d`, id()))
			case 14:
				stmts = append(stmts, fmt.Sprintf(`INSERT OR IGNORE INTO later VALUES(%d, %d.5)`, id(), id()), fmt.Sprintf(`DELETE FROM later WHERE id = %d`, id()))
			case 15:
				stmts = append(stmts, fmt.Sprintf(`DELETE FROM p WHERE id BETWEEN %d AND %d`, i%80, i%80+3))
			case 16:
				if tx {
					stmts = append(stmts, []string{`COMMIT`, `ROLLBACK`}[r.IntN(2)])
				} else {
					stmts = append(stmts, `BEGIN`)
				}
				tx = !tx
			case 17:
				if tx {
					stmts = append(stmts, []string{`SAVEPOINT a`, `ROLLBACK TO a`, `PRAGMA defer_foreign_keys=ON`}[r.IntN(3)])
				}
			}
			if i%50 == 49 {
				stmts = append(stmts, fkChildSeekDump...)
			}
		}
		cfaDiffer(t, fmt.Sprintf("random writes %d", seed), stmts)
	}
}
