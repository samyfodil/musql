package compat

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// TestGroupByWithLogRowsMatchesC: a GROUP BY read from the columnar segments
// with rows in the log beside them, over keys that compare equal and are not
// identical (5 and 5.0, 'a' and 'A' under NOCASE), as rows are put, replaced and
// removed. The file is laid out by VACUUM, and every later write stays in the log.
func TestGroupByWithLogRowsMatchesC(t *testing.T) {
	pureDB, mattnDB, _, _ := openPair(t, "grouplog")
	pureDB.SetMaxOpenConns(1)
	mattnDB.SetMaxOpenConns(1)
	for _, q := range []string{
		`PRAGMA synchronous=OFF`,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, p INT, a TEXT, n TEXT COLLATE NOCASE, r, q INT)`,
		`CREATE INDEX tp ON t(p)`, `CREATE INDEX ta ON t(a)`, `CREATE INDEX tn ON t(n)`, `CREATE INDEX tr ON t(r)`,
		`CREATE TABLE w(p, k INT, q INT, PRIMARY KEY(p, k)) WITHOUT ROWID`,
		`WITH RECURSIVE i(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM i WHERE i < 3000)
			INSERT INTO t SELECT i, (i*37)%200, 'k'||(i%11), CASE i%3 WHEN 0 THEN 'Ab' WHEN 1 THEN 'aB' ELSE 'c' END||(i%4), (i%7)*1.0, i%50 FROM i`,
		`INSERT INTO w SELECT p, id, q FROM t WHERE id < 1500`,
		`VACUUM`,
	} {
		execBoth(t, pureDB, mattnDB, "setup", q)
	}
	rng := rand.New(rand.NewPCG(5, 6))
	for i := range 80 {
		k, p := 1+rng.IntN(3100), rng.IntN(220)
		q := []string{
			fmt.Sprintf(`UPDATE t SET n = 'AB1', r = 3, a = 'k5' WHERE id = %d`, 1+i/9),
			fmt.Sprintf(`UPDATE t SET n = 'aB2', r = 4.0, q = q + 1 WHERE id = %d`, k),
			fmt.Sprintf(`INSERT INTO t VALUES(NULL, %d, 'k%d', 'AB%d', %d, 7)`, p, k%13, k%5, k%7),
			fmt.Sprintf(`INSERT OR REPLACE INTO t VALUES(%d, %d, 'k1', 'ab%d', %d.0, 7)`, k, p, k%5, k%7),
			fmt.Sprintf(`DELETE FROM t WHERE id = %d`, k),
			fmt.Sprintf(`INSERT OR REPLACE INTO w VALUES(%d.0, %d, %d)`, p, k, i),
			fmt.Sprintf(`DELETE FROM w WHERE k = %d`, k),
			fmt.Sprintf(`UPDATE t SET p = NULL, q = NULL WHERE id = %d`, k),
		}[rng.IntN(8)]
		execBoth(t, pureDB, mattnDB, fmt.Sprint("write ", i), q)
		if i%4 != 0 {
			continue
		}
		for _, q := range []string{
			`SELECT p, sum(q), count(*) FROM t GROUP BY p`,
			`SELECT a, sum(q), avg(id) FROM t GROUP BY a`,
			`SELECT n, sum(q) FROM t GROUP BY n`,
			`SELECT n, count(*), max(id) FROM t GROUP BY n`,
			`SELECT r, typeof(r), total(q) FROM t GROUP BY r`,
			`SELECT typeof(r), count(*) FROM t GROUP BY r`,
			`SELECT p, typeof(p), sum(q) FROM w GROUP BY p`,
			`SELECT p, sum(q) FROM t WHERE id > 100 GROUP BY p HAVING sum(q) > 90 ORDER BY 2 DESC, 1 LIMIT 9`,
		} {
			queryBoth(t, pureDB, mattnDB, fmt.Sprint("after write ", i), q)
		}
	}
}
