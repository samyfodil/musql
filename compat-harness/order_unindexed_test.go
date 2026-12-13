package compat

import (
	"slices"
	"testing"
)

// TestOrderUnindexedMatchesC holds ORDER BY over an unindexed table, long
// enough for the sorter's radix path, to C SQLite's answers: INTEGER, TEXT and
// mixed keys, several of them, DESC, expressions, LIMIT and OFFSET, and a
// sorter under DISTINCT, GROUP BY and a correlated subquery. Every order is
// total, or tied rows print the same.
func TestOrderUnindexedMatchesC(t *testing.T) {
	setup := []string{
		"CREATE TABLE u (id INTEGER PRIMARY KEY, k INTEGER, b INTEGER, s TEXT, m)",
		"WITH RECURSIVE g(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM g WHERE i<3000) " +
			"INSERT INTO u SELECT i, i%100, (i*7919)%500 - 250, 'v' || ((i*31)%90), " +
			"CASE i%5 WHEN 0 THEN NULL WHEN 1 THEN (i%40)-20.5 WHEN 2 THEN 's' || (i%30) WHEN 3 THEN x'00' || char(i%20) ELSE i%40 END FROM g",
	}
	queries := []string{
		"SELECT b FROM u ORDER BY b",
		"SELECT k, b FROM u ORDER BY b, id",
		"SELECT b, k FROM u ORDER BY b DESC, k, id",
		"SELECT k, b, id FROM u ORDER BY k DESC, b DESC, id DESC",
		"SELECT s FROM u ORDER BY s DESC",
		"SELECT k, s FROM u ORDER BY s, id",
		"SELECT id, m FROM u ORDER BY m, id",
		"SELECT m, id FROM u ORDER BY m DESC, id",
		"SELECT id, m FROM u WHERE id%5 <> 1 ORDER BY m, id",
		"SELECT m, id FROM u WHERE id%5 <> 1 ORDER BY m DESC, k, id DESC",
		"SELECT id FROM u ORDER BY CASE WHEN k%3=0 THEN NULL WHEN k%3=1 THEN k ELSE s END, id",
		"SELECT s, b FROM u ORDER BY s DESC, b, id",
		"SELECT k*2, b FROM u ORDER BY k*2 DESC, b, id",
		"SELECT id, b FROM u ORDER BY b, id LIMIT 20 OFFSET 7",
		"SELECT id, s FROM u ORDER BY s DESC, id LIMIT 15",
		"SELECT DISTINCT b FROM u ORDER BY b DESC",
		"SELECT b, count(*) FROM u GROUP BY b ORDER BY count(*) DESC, b",
		"SELECT sum(b), count(*) FROM (SELECT b FROM u ORDER BY s)",
		"SELECT id, (SELECT group_concat(b) FROM (SELECT b FROM u AS v WHERE v.k = u.k ORDER BY b DESC, id LIMIT 3)) FROM u WHERE id <= 8 ORDER BY id",
		"SELECT json_array(x) FROM (SELECT json('[' || k || ']') AS x FROM u ORDER BY b, id LIMIT 3)",
	}
	for _, s := range [][]string{setup, append(slices.Clone(setup), "VACUUM")} {
		if _, declined, _ := compareWithC(t, "order-unindexed", s, queries); declined != 0 {
			t.Errorf("%d statements declined where C answers", declined)
		}
	}
}
