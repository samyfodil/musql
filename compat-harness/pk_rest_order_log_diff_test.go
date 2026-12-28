package compat

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// TestRestOfKeyWithLogRowsMatchesC: "WHERE <a prefix of the PRIMARY KEY> ORDER BY
// <the rest>" and seeks by a value over tables whose latest rows are in the
// log, with a commit between any two reads, as rows are put, replaced, moved
// and removed, some of them inside a transaction still open.
func TestRestOfKeyWithLogRowsMatchesC(t *testing.T) {
	pureDB, mattnDB, _, _ := openPair(t, "restofkey")
	pureDB.SetMaxOpenConns(1)
	mattnDB.SetMaxOpenConns(1)
	for _, q := range []string{
		`PRAGMA synchronous=OFF`,
		`CREATE TABLE w(p, k, h TEXT, PRIMARY KEY(p, k)) WITHOUT ROWID`,
		`CREATE TABLE d(p TEXT COLLATE NOCASE, k REAL, l TEXT COLLATE RTRIM, h TEXT, PRIMARY KEY(p DESC, k, l DESC)) WITHOUT ROWID`,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, c, h TEXT COLLATE NOCASE)`,
		`CREATE INDEX tc ON t(c)`, `CREATE INDEX th ON t(h, id)`,
		`WITH RECURSIVE i(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM i WHERE i < 2000)
			INSERT INTO w SELECT i%5, CASE i%7 WHEN 0 THEN 'k'||i WHEN 1 THEN i+0.5 WHEN 2 THEN CAST(i AS BLOB) ELSE i END, 'h'||i FROM i`,
		`INSERT INTO d SELECT 'P'||p, length(h), h, h FROM w`,
		`INSERT INTO t(c, h) SELECT k, 'H'||(p*3) FROM w`,
		`VACUUM`,
	} {
		execBoth(t, pureDB, mattnDB, "setup", q)
	}
	rng := rand.New(rand.NewPCG(7, 8))
	key := func() string {
		return []string{fmt.Sprint(rng.IntN(2100)), fmt.Sprintf("%d.5", rng.IntN(1000)), fmt.Sprintf("%d.0", rng.IntN(2100)),
			fmt.Sprintf("'k%d'", 7*rng.IntN(300)), fmt.Sprintf("CAST(%d AS BLOB)", rng.IntN(2100))}[rng.IntN(5)]
	}
	open := false
	for i := range 700 {
		p, n := rng.IntN(6), rng.IntN(2100)
		q := []string{
			fmt.Sprintf(`INSERT OR REPLACE INTO w VALUES(%d, %s, 'new%d')`, p, key(), i),
			fmt.Sprintf(`INSERT OR REPLACE INTO w VALUES(%d.0, %s, 'real%d')`, p, key(), i),
			fmt.Sprintf(`DELETE FROM w WHERE p = %d AND k = %s`, p, key()),
			fmt.Sprintf(`DELETE FROM w WHERE p = %d AND k = (SELECT max(k) FROM w WHERE p = %d)`, p, p),
			fmt.Sprintf(`UPDATE OR REPLACE w SET p = %d WHERE k = %s`, p, key()),
			fmt.Sprintf(`UPDATE w SET h = 'u%d' WHERE p = %d AND k < %d`, i, p, n/40),
			fmt.Sprintf(`INSERT OR REPLACE INTO d VALUES('p%d', %d, 'h%d ', 'new%d')`, p, 2+n%4, n, i),
			fmt.Sprintf(`DELETE FROM d WHERE p = 'P%d' AND k = %d AND l > 'h%d'`, p, 2+n%4, 1000+n),
			fmt.Sprintf(`UPDATE t SET c = %s WHERE id = %d`, key(), n),
			fmt.Sprintf(`INSERT INTO t(c, h) VALUES(%s, 'h%d')`, key(), p),
			fmt.Sprintf(`DELETE FROM t WHERE c = %s`, key()),
		}[rng.IntN(11)]
		execBoth(t, pureDB, mattnDB, fmt.Sprint("write ", i), q)
		if i%30 == 20 || i%30 == 25 {
			q = map[bool]string{false: "BEGIN", true: "COMMIT"}[open]
			execBoth(t, pureDB, mattnDB, fmt.Sprint("write ", i), q)
			open = !open
		}
		dir := []string{"", " DESC"}[rng.IntN(2)]
		back := map[string]string{"": " DESC", " DESC": ""}[dir]
		lim := []string{"LIMIT 1", "LIMIT 1", fmt.Sprintf("LIMIT %d OFFSET %d", 1+rng.IntN(20), rng.IntN(300)), ""}[rng.IntN(4)]
		for _, q := range []string{
			fmt.Sprintf(`SELECT p, k, h FROM w WHERE p = %d ORDER BY k%s %s`, p, dir, lim),
			fmt.Sprintf(`SELECT max(k), min(k) FROM w WHERE p = %d`, p),
			fmt.Sprintf(`SELECT k, h FROM w WHERE p = %d AND h LIKE '%%%d%%' ORDER BY k%s %s`, p, i%10, dir, lim),
			fmt.Sprintf(`SELECT p, k, l, h FROM d WHERE p = 'P%d' ORDER BY k%s, l%s %s`, p, dir, back, lim),
			fmt.Sprintf(`SELECT k, l FROM d WHERE p = 'p%d' AND k = %d ORDER BY l%s %s`, p, 2+n%4, dir, lim),
			fmt.Sprintf(`SELECT id, c FROM t WHERE c = %s ORDER BY id`, key()),
			fmt.Sprintf(`SELECT id, h FROM t WHERE h = 'h%d' ORDER BY id DESC LIMIT 5`, p*3),
		} {
			queryBoth(t, pureDB, mattnDB, fmt.Sprint("after write ", i), q)
		}
	}
}
