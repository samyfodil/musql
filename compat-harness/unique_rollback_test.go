package compat

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// TestUniqueAfterRollbackMatchesOracle: after transactions and savepoints are
// kept and rolled back, writes against UNIQUE keys are refused, replace and
// upsert as C SQLite's do, over the keys the rollback gave back and took away,
// in a UNIQUE index it made or dropped, over columns a DROP COLUMN moved, and in
// a TEMP or an attached table.
func TestUniqueAfterRollbackMatchesOracle(t *testing.T) {
	base := []string{
		`CREATE TABLE a(o, id INTEGER PRIMARY KEY, x INT UNIQUE, y TEXT COLLATE NOCASE UNIQUE, z, n INT, UNIQUE(z, n))`,
		`CREATE TABLE w(p INT, q TEXT, r INT, PRIMARY KEY(p DESC, q)) WITHOUT ROWID`,
		`INSERT INTO a WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 40) SELECT 0, i, i, 'Key' || i, i % 9, i FROM c`,
		`INSERT INTO w SELECT n % 20, y, n FROM a`,
	}
	for seed := range uint64(6) {
		r := rand.New(rand.NewPCG(seed, 17))
		or := func() string { return []string{"", " OR IGNORE", " OR REPLACE", " OR ROLLBACK"}[r.IntN(4)] }
		stmts, b := append([]string(nil), base...), "temp.b"
		if seed%2 == 1 {
			stmts, b = append(stmts, `ATTACH ':memory:' AS m`), "m.b"
		}
		stmts = append(stmts, `CREATE TABLE `+b+`(x INT UNIQUE, y)`)
		for range 700 {
			i := r.IntN(60)
			stmts = append(stmts, []string{
				fmt.Sprintf(`INSERT%s INTO a(x, y, z, n) VALUES(%d, 'kEY%d', %d, %d)`, or(), r.IntN(60), i, r.IntN(9), r.IntN(60)),
				fmt.Sprintf(`INSERT INTO a(x, y, z, n) VALUES(%d, 'n%d', 1.0, %d) ON CONFLICT(x) DO UPDATE SET n = n + 60 RETURNING id, n`, i, i, r.IntN(60)),
				fmt.Sprintf(`UPDATE%s a SET x = x + 1, y = 'KEY%d' WHERE id = %d`, or(), r.IntN(60), i),
				fmt.Sprintf(`DELETE FROM a WHERE x = %d`, i),
				fmt.Sprintf(`INSERT%s INTO w VALUES(%d, 'Key%d', -1)`, or(), i%20, i),
				fmt.Sprintf(`UPDATE%s w SET p = p + 1 WHERE q = 'Key%d'`, or(), i),
				`BEGIN`, `BEGIN`, `COMMIT`, `ROLLBACK`, `ROLLBACK`, `SAVEPOINT s`, `ROLLBACK TO s`, `ROLLBACK TO s`, `RELEASE s`,
				`DELETE FROM w WHERE p < 10`,
				fmt.Sprintf(`INSERT%s INTO %s VALUES(%d, %d)`, or(), b, r.IntN(60), i),
				fmt.Sprintf(`UPDATE%s %s SET x = x + 1 WHERE y = %d`, or(), b, i),
				// Over a's own UNIQUE y, under another collation.
				`CREATE UNIQUE INDEX u ON a(y COLLATE BINARY)`, `CREATE UNIQUE INDEX u ON a(n, x)`, `DROP INDEX u`,
				`ALTER TABLE a DROP COLUMN o`,
			}[r.IntN(22)])
		}
		cfaDiffer(t, fmt.Sprintf("uniqueafterrollback/%d", seed), append(stmts, `SELECT * FROM a ORDER BY id`, `SELECT * FROM w ORDER BY p, q`, `SELECT * FROM `+b+` ORDER BY rowid`))
	}
}
