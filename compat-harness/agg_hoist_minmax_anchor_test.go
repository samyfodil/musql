package compat

import "testing"

// TestAggHoistMinMaxMovesAnchor: a min() or max() inside a subquery whose
// argument reads only the enclosing query's columns is the enclosing query's
// aggregate (#432), so the row it lands on is the anchor every bare column and
// correlated subquery of that query reads.
func TestAggHoistMinMaxMovesAnchor(t *testing.T) {
	setup := []string{
		`CREATE TABLE b(g INTEGER, w REAL)`,
		`INSERT INTO b VALUES (1, 2.0), (2, 3.0)`,
		`CREATE TABLE t(k INTEGER, s TEXT)`,
		`INSERT INTO t VALUES (1, 'x'), (2, 'y'), (3, 'z'), (4, 'a')`,
	}
	for _, q := range []string{
		`SELECT (SELECT max(t.s) FROM b WHERE b.g = t.k) FROM t`,
		`SELECT (SELECT max(+t.s) FROM b WHERE b.g = t.k) FROM t`,
		`SELECT (SELECT min(t.s COLLATE BINARY) FROM b WHERE b.g = t.k) FROM t`,
		`SELECT (SELECT min(t.k) FROM b WHERE b.g = t.k + 1), t.s FROM t`,
		`SELECT t.k, (SELECT sum(t.k) FROM b WHERE b.g = t.k) FROM t`,
		`SELECT t.k, (SELECT max(t.s) FROM b) FROM t`,
		`SELECT t.s, (SELECT min(t.k) FROM b) FROM t`,
		`SELECT max(t.s), t.k, (SELECT max(t.s) FROM b WHERE b.g = t.k - 2) FROM t`,
		`SELECT count(*), t.k FROM t HAVING (SELECT max(t.s) FROM b WHERE b.g = t.k) IS NULL`,
		`SELECT t.k % 2, t.s, (SELECT max(t.k) FROM b) FROM t GROUP BY t.k % 2`,
		`SELECT t.k % 2, (SELECT min(t.s) FROM b WHERE b.g = t.k) FROM t GROUP BY t.k % 2`,
		`SELECT t.k % 2, t.k FROM t GROUP BY t.k % 2 HAVING (SELECT max(t.s) FROM b) > 'b'`,
		`SELECT t.k % 2 AS p, t.s FROM t GROUP BY p ORDER BY (SELECT max(t.k) FROM b), p`,
		`SELECT t.k % 2, (SELECT (max(t.s) = 'z') || count(*) OVER () FROM b LIMIT 1) FROM t GROUP BY t.k % 2 ORDER BY 1`,
		`SELECT t.k, (SELECT max(t.s) FROM b WHERE b.g = t.k) FROM t GROUP BY t.k`,
	} {
		differ(t, q, append(append([]string{}, setup...), q))
	}
}
