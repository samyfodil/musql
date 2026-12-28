package compat

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// TestPartialUniqueSeekMatchesOracle: writes against partial and expression
// UNIQUE indexes of tables with thousands of committed rows, a few to a
// transaction or savepoint that is kept or rolled back, conflict as C SQLite's
// do: by an INSERT, an UPDATE of the key, of the WHERE's columns and of others,
// an upsert that names the index, a trigger, and a foreign key's cascade.
func TestPartialUniqueSeekMatchesOracle(t *testing.T) {
	const rows = 2000
	fill := func(cols string) string {
		return fmt.Sprintf(` WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d) SELECT %s FROM c`, rows, cols)
	}
	for seed := range uint64(10) {
		r := rand.New(rand.NewPCG(seed, 15))
		m := "m" // a table beside the main file's: attached, or TEMP
		stmts := []string{`ATTACH ':memory:' AS m`}
		if seed%2 == 1 {
			m, stmts = "temp", nil
		}
		if seed%3 == 0 { // a REPLACE fires the DELETE triggers
			stmts = append(stmts, `PRAGMA recursive_triggers = ON`)
		}
		stmts = append(stmts, `PRAGMA foreign_keys = ON`,
			`CREATE TABLE a(id INTEGER PRIMARY KEY, k INT, b TEXT COLLATE NOCASE, c TEXT, n INT, z REAL, free)`,
			`CREATE TABLE w(p INT, q TEXT, r INT, free, PRIMARY KEY(p, q)) WITHOUT ROWID`,
			`CREATE TABLE p(k INT UNIQUE)`, `CREATE TABLE f(i INTEGER PRIMARY KEY, x INT REFERENCES p(k) ON UPDATE CASCADE ON DELETE SET NULL, v)`,
			`CREATE TABLE g(k INT, half INT AS (k / 2), kept INT AS (k * 2) STORED, v)`, `CREATE TABLE `+m+`.b(x INT, y)`, `CREATE TABLE log(what, id)`,
			`INSERT INTO a`+fill(`i, iif(i % 5, i * 3, NULL), 'Key' || (i / 2), iif(i % 2, 'x', 'y'), i % 40 - 9, i % 700, 0`), `INSERT INTO w`+fill(`i % 60, 'q' || i, i, 0`),
			`INSERT INTO p`+fill(`i`), `INSERT INTO f`+fill(`i, i, iif(i % 3, 'one', 'many')`), `INSERT INTO g(k, v)`+fill(`i * 2, i`), `INSERT INTO `+m+`.b`+fill(`i, i % 4`),
			`CREATE UNIQUE INDEX ak ON a(k) WHERE k IS NOT NULL`, `CREATE UNIQUE INDEX ab ON a(b, n) WHERE c = 'x' AND n > 0`,
			`CREATE UNIQUE INDEX ae ON a(abs(k), lower(c) DESC)`, `CREATE UNIQUE INDEX ai ON a(id + n) WHERE n = 7`, `CREATE UNIQUE INDEX az ON a(z, id / 700)`,
			`CREATE UNIQUE INDEX wr ON w(r) WHERE r > 5`, `CREATE UNIQUE INDEX wq ON w(q || r, p) WHERE p < 50`,
			`CREATE UNIQUE INDEX fx ON f(x) WHERE v = 'one'`, `CREATE UNIQUE INDEX gh ON g(half) WHERE k > 100`, `CREATE UNIQUE INDEX gk ON g(kept + 1)`,
			`CREATE UNIQUE INDEX `+m+`.bx ON b(x) WHERE y > 0`,
			`CREATE TRIGGER ta AFTER INSERT ON a WHEN new.free = 't' BEGIN UPDATE w SET r = r + 1 WHERE p = new.n AND q = 'q' || new.n; INSERT OR IGNORE INTO f(x, v) VALUES(new.n, 'one'); END`,
			`CREATE TRIGGER td AFTER DELETE ON a BEGIN INSERT INTO log VALUES('deleted', old.id); END`,
			`CREATE TRIGGER tu BEFORE UPDATE OF k ON a WHEN new.free = 't' BEGIN UPDATE a SET n = n + 1 WHERE id = new.id + 1; END`,
			`VACUUM`, `ALTER TABLE a ADD COLUMN more INT DEFAULT 3`, `CREATE UNIQUE INDEX am ON a(more, k) WHERE more = 3`)
		or := func() string {
			return []string{"", " OR IGNORE", " OR REPLACE", " OR FAIL", " OR ROLLBACK"}[r.IntN(5)]
		}
		orID := func() string {
			if o := or(); o != " OR REPLACE" || seed%3 != 0 {
				return o
			}
			return "" // C's check again after a DELETE trigger takes the row's own old entry for another's
		}
		one := func() string {
			i, j := r.IntN(rows*4/3), r.IntN(rows)
			free := []string{"0", "0", "'t'"}[r.IntN(3)]
			return []string{
				fmt.Sprintf(`INSERT%s INTO a(k, b, c, n, z, free) VALUES(%d, 'kEY%d', '%s', %d, %d, %s)`, or(), i*3, j/2, []string{"x", "X", "y"}[r.IntN(3)], r.IntN(50)-9, 700+i, free),
				fmt.Sprintf(`INSERT%s INTO a(k, b, c, n, z) VALUES(%s, 'key%d', 'x', %d, %d.0), (-%d, 'new', 'y', 7, 5.5)`, or(), []string{"NULL", fmt.Sprintf("%d.0", i*3), fmt.Sprintf("'%d'", i*3)}[r.IntN(3)], j/2, r.IntN(40)-9, r.IntN(1400), i*3),
				fmt.Sprintf(`INSERT INTO a(k, b, c, n, z) VALUES(%d, 'u%d', 'y', -1, %d) ON CONFLICT(k) WHERE k IS NOT NULL DO UPDATE SET k = k + %d, b = b || '+' RETURNING id, k, b`, i*3, i, 700+i, r.IntN(4)),
				fmt.Sprintf(`INSERT INTO a(b, c, n, z) VALUES('KEY%d', 'x', %d, %d) ON CONFLICT(b, n) WHERE c = 'x' AND n > 0 DO UPDATE SET free = 'hit', n = n + %d WHERE id > 9`, j/2, 1+r.IntN(30), 900+i, r.IntN(3)),
				fmt.Sprintf(`INSERT INTO a(k, c, z) VALUES(-%d, 'Y', %d) ON CONFLICT DO UPDATE SET free = excluded.z`, i*3, 700+i),
				fmt.Sprintf(`UPDATE%s a SET k = k + %d, free = %s WHERE id = %d`, or(), r.IntN(7), free, 1+j),
				fmt.Sprintf(`UPDATE%s a SET free = free || 1 WHERE id BETWEEN %d AND %d`, or(), j, j+r.IntN(30)),
				fmt.Sprintf(`UPDATE%s a SET c = '%s', n = n + %d WHERE id IN (%d, %d)`, or(), []string{"x", "y"}[r.IntN(2)], r.IntN(3), j, j+1),
				fmt.Sprintf(`UPDATE%s a SET id = %d, n = 7 WHERE id = %d`, orID(), r.IntN(rows*2), 1+j),
				fmt.Sprintf(`UPDATE a SET k = -k WHERE id %% 200 = %d`, r.IntN(200)),
				fmt.Sprintf(`INSERT%s INTO w VALUES(%d, 'q%d', %d, 1)`, or(), i%60, i, r.IntN(rows*2)),
				fmt.Sprintf(`UPDATE%s w SET r = r + %d WHERE p = %d AND q = 'q%d'`, or(), r.IntN(3), j%60, j),
				fmt.Sprintf(`UPDATE w SET free = 2, p = p + %d WHERE p = %d AND q = 'q%d'`, r.IntN(2), j%60, j),
				fmt.Sprintf(`INSERT INTO w VALUES(%d, 'n%d', %d, 1) ON CONFLICT(r) WHERE r > 5 DO UPDATE SET r = r - 5000, q = q || 'u'`, i%60, i, j),
				fmt.Sprintf(`INSERT%s INTO f(x, v) VALUES(%d, '%s')`, or(), 1+j, []string{"one", "many"}[r.IntN(2)]),
				fmt.Sprintf(`UPDATE%s f SET v = 'one', x = %d WHERE i = %d`, or(), 1+r.IntN(rows), 1+j),
				fmt.Sprintf(`UPDATE p SET k = %d WHERE k = %d`, r.IntN(rows*2), 1+j),
				fmt.Sprintf(`DELETE FROM p WHERE k = %d`, 1+j),
				fmt.Sprintf(`INSERT%s INTO g(k, v) VALUES(%d, 'n')`, or(), r.IntN(rows*5)),
				fmt.Sprintf(`UPDATE%s g SET k = k + %d WHERE v = %d`, or(), r.IntN(4), 1+j),
				fmt.Sprintf(`INSERT%s INTO %s.b VALUES(%d, %d)`, or(), m, i, r.IntN(3)),
				fmt.Sprintf(`UPDATE%s %s.b SET y = %d WHERE x = %d`, or(), m, r.IntN(3), i),
				fmt.Sprintf(`DELETE FROM a WHERE k = %d`, j*3),
				[]string{`DROP INDEX ak`, `CREATE UNIQUE INDEX ak ON a(k) WHERE k IS NOT NULL`, `DROP INDEX wr`, `CREATE UNIQUE INDEX wr ON w(r) WHERE r > 5`,
					`DROP INDEX gk`, `CREATE UNIQUE INDEX gk ON g(kept + 1, half) WHERE v > 0`, `ALTER TABLE g RENAME v TO u`, `ALTER TABLE g RENAME u TO v`, `VACUUM`, `REINDEX`}[r.IntN(10)],
			}[r.IntN(24)]
		}
		for range 70 {
			switch r.IntN(4) {
			case 0, 1:
				stmts = append(stmts, one())
			case 2:
				stmts = append(stmts, `BEGIN`, one(), one(), one(), []string{`COMMIT`, `COMMIT`, `ROLLBACK`}[r.IntN(3)])
			case 3:
				stmts = append(stmts, `BEGIN`, one(), `SAVEPOINT s`, one(), one(), `ROLLBACK TO s`, one(), []string{`COMMIT`, `ROLLBACK`}[r.IntN(2)])
			}
		}
		cfaDiffer(t, fmt.Sprintf("partialuniqueseek/%d", seed), append(stmts, `SELECT * FROM a ORDER BY id`, `SELECT * FROM w ORDER BY p, q`, `SELECT * FROM p ORDER BY rowid`,
			`SELECT * FROM f ORDER BY i`, `SELECT * FROM g ORDER BY rowid`, `SELECT * FROM `+m+`.b ORDER BY rowid`, `SELECT * FROM log`))
	}
}
