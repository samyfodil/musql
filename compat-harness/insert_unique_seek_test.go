package compat

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// TestInsertUniqueSeekMatchesOracle: single-row writes against UNIQUE keys of
// tables with thousands of committed rows, a few to a transaction or savepoint
// that is kept or rolled back, conflict as C SQLite's do: which are refused,
// which rows a REPLACE removes, what an upsert changes, and which foreign keys
// find a parent.
func TestInsertUniqueSeekMatchesOracle(t *testing.T) {
	const rows = 3000
	fill := func(cols string) string {
		return fmt.Sprintf(` WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d) SELECT %s FROM c`, rows, cols)
	}
	for seed := range uint64(8) {
		r := rand.New(rand.NewPCG(seed, 9))
		m := "m" // a table beside the main file's: attached, or TEMP
		stmts := []string{`ATTACH ':memory:' AS m`}
		if seed%2 == 1 {
			m, stmts = "temp", nil
		}
		stmts = append(stmts, `PRAGMA foreign_keys = ON`,
			`CREATE TABLE a(o, id INTEGER PRIMARY KEY, x INT UNIQUE, y TEXT COLLATE NOCASE UNIQUE, z, n INT, UNIQUE(z, n), UNIQUE(n, id))`,
			`CREATE TABLE w(p INT, q TEXT, r INT, PRIMARY KEY(p DESC, q)) WITHOUT ROWID`,
			`CREATE TABLE g(k INT, half INT AS (k / 2) UNIQUE, kept INT AS (k * 2) STORED UNIQUE, v)`,
			`CREATE TABLE f(i INTEGER PRIMARY KEY, x INT REFERENCES a(x) ON DELETE CASCADE, y TEXT REFERENCES a(y))`,
			`CREATE TABLE s(t TEXT COLLATE RTRIM UNIQUE, b UNIQUE)`, `CREATE TABLE `+m+`.b(x INT UNIQUE, y)`,
			`INSERT INTO a`+fill(`0, i, i * 3, 'Key' || i, i % 50 + 10, i`), `INSERT INTO w`+fill(`i % 60, 'q' || i, i`), `INSERT INTO g(k, v)`+fill(`i * 2, i`),
			`INSERT INTO f`+fill(`i, i * 3, NULL`), `INSERT INTO s`+fill(`'t' || i || iif(i % 3, '', '  '), iif(i % 4, 'b' || i, iif(i % 8, NULL, i))`), `INSERT INTO `+m+`.b`+fill(`i, i`),
			`CREATE UNIQUE INDEX gp ON g(k) WHERE v = 'n'`, `CREATE UNIQUE INDEX ge ON g(k + 1, v)`,
			`VACUUM`, `ALTER TABLE s ADD COLUMN c INT DEFAULT 3`)
		or := func() string {
			return []string{"", " OR IGNORE", " OR REPLACE", " OR FAIL", " OR ROLLBACK"}[r.IntN(5)]
		}
		one := func() string {
			i := r.IntN(rows * 4 / 3)
			return []string{
				fmt.Sprintf(`INSERT%s INTO a(x, y, z, n) VALUES(%d, 'kEY%d', %d, %d)`, or(), r.IntN(rows*4), i, 7+r.IntN(60), r.IntN(rows*2)),
				fmt.Sprintf(`INSERT INTO a(x, y, z, n) VALUES(%d, 'new%d', 7.0, %d) ON CONFLICT(x) DO UPDATE SET y = y || '+', z = excluded.z RETURNING id, y`, i*3, i, r.IntN(rows)),
				fmt.Sprintf(`INSERT%s INTO w VALUES(%d, 'q%d', -1)`, or(), i%60, i),
				fmt.Sprintf(`INSERT INTO w VALUES('%d', 'q%d', -2) ON CONFLICT DO UPDATE SET r = r + 1, q = q || 'u'`, i%60, i),
				fmt.Sprintf(`INSERT%s INTO g(k, v) VALUES(%d, 'n')`, or(), i*2+1),
				fmt.Sprintf(`INSERT INTO f(x, y) VALUES(%d, 'KEY%d')`, i, i),
				fmt.Sprintf(`UPDATE%s a SET x = x + %d, y = 'key%d' WHERE id = %d`, or(), r.IntN(4), i, 1+r.IntN(rows)),
				fmt.Sprintf(`UPDATE%s w SET p = p + 1 WHERE p = %d AND q = 'q%d'`, or(), i%60, i),
				fmt.Sprintf(`DELETE FROM a WHERE x = %d`, i*3),
				fmt.Sprintf(`INSERT%s INTO s(t, b) VALUES('t%d ', %s)`, or(), i, []string{fmt.Sprintf(`'b%d'`, i), fmt.Sprint(i), fmt.Sprintf(`%d.0`, i), fmt.Sprintf(`'%d'`, i), `NULL`, fmt.Sprintf(`CAST('b%d' AS BLOB)`, i)}[r.IntN(6)]),
				fmt.Sprintf(`INSERT%s INTO %s.b VALUES(%d, -1)`, or(), m, i),
				[]string{`CREATE UNIQUE INDEX sc ON s(c, t)`, `DROP INDEX sc`, `ALTER TABLE a DROP COLUMN o`, `VACUUM`}[r.IntN(4)],
			}[r.IntN(12)]
		}
		for range 60 {
			switch r.IntN(4) {
			case 0, 1:
				stmts = append(stmts, one())
			case 2:
				stmts = append(stmts, `BEGIN`, one(), one(), one(), []string{`COMMIT`, `COMMIT`, `ROLLBACK`}[r.IntN(3)])
			case 3:
				stmts = append(stmts, `BEGIN`, one(), `SAVEPOINT s`, one(), one(), `ROLLBACK TO s`, one(), []string{`COMMIT`, `ROLLBACK`}[r.IntN(2)])
			}
		}
		cfaDiffer(t, fmt.Sprintf("insertuniqueseek/%d", seed), append(stmts, `SELECT * FROM a ORDER BY id`, `SELECT * FROM w ORDER BY p, q`,
			`SELECT * FROM g ORDER BY rowid`, `SELECT * FROM f ORDER BY i`, `SELECT * FROM s ORDER BY rowid`, `SELECT * FROM `+m+`.b ORDER BY rowid`))
	}
}
