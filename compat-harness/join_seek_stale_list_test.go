package compat

import "testing"

// TestJoinSeekForgetsTheLastKey: a DISTINCT join leaves its inner loop at the
// first match, in the middle of the rows its key named. The next key's rows are
// its own all the same, where the first key's were merged and the next key's
// are still in the log.
func TestJoinSeekForgetsTheLastKey(t *testing.T) {
	c, m := boundPair(t, []string{
		`CREATE TABLE o(id INTEGER PRIMARY KEY, k INT)`,
		`INSERT INTO o VALUES(1, 1), (2, 2), (3, 3), (4, 4), (5, 9), (6, 5), (7, NULL), (8, 1), (9, 2)`,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, k INT, v INT)`,
		`CREATE INDEX tk ON t(k)`,
		`CREATE TABLE u(k INT UNIQUE, v INT)`,
		`INSERT INTO t(id, k, v) VALUES(1, 1, 10), (11, 1, 11), (12, 1, 12), (3, 3, 30), (13, 3, 31), (5, 5, 50)`,
		`INSERT INTO u SELECT id, v FROM t`,
		`VACUUM`,
		`INSERT INTO t(id, k, v) VALUES(2, 2, 20), (4, 4, 40), (14, 2, 21), (15, 1, 13)`,
		`INSERT INTO u SELECT id, v FROM t WHERE id IN (2, 4, 14)`,
		`DELETE FROM t WHERE id = 5`,
	})
	for _, q := range []string{
		`SELECT DISTINCT o.id FROM o JOIN t ON t.k = o.k`,
		`SELECT DISTINCT o.id FROM o CROSS JOIN t ON t.k = o.k`,
		`SELECT DISTINCT o.id FROM o CROSS JOIN t ON t.id = o.k`,
		`SELECT DISTINCT o.id FROM o CROSS JOIN u ON u.k = o.k`,
		`SELECT DISTINCT o.id FROM o CROSS JOIN t ON t.k = o.k AND t.v > 10`,
		`SELECT DISTINCT o.id FROM o CROSS JOIN t ON t.k = o.k CROSS JOIN u ON u.k = t.id`,
		`SELECT DISTINCT o.id FROM o LEFT JOIN t ON t.k = o.k WHERE t.v IS NULL`,
		`SELECT count(*) FROM (SELECT DISTINCT o.id FROM o CROSS JOIN t ON t.k = o.k)`,
		`SELECT o.id FROM o WHERE EXISTS (SELECT 1 FROM t WHERE t.k = o.k)`,
	} {
		want, got := r39aQueryString(t, c, q), r39aQueryString(t, m, q)
		if want != got {
			t.Errorf("%s\n  C:     %s\n  musql: %s", q, want, got)
		}
	}
}
