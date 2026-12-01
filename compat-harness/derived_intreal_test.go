package compat

import "testing"

// TestDerivedIntRealRecordParity holds a subquery's, view's or CTE's reads of
// a REAL VIRTUAL generated column's integral values to C's answers: a body C
// fills a table of its own with stores such a value as an integer, so a
// column without REAL affinity reads it back as one
// (engine.TestDerivedIntRealRecord).
func TestDerivedIntRealRecordParity(t *testing.T) {
	driverParity(t, "derived-intreal", []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL)`,
		`INSERT INTO g(k,a) VALUES (1,1),(2,3),(3,NULL),(4,2.5)`,
		`CREATE VIEW v AS SELECT k, coalesce(b, 0) y FROM g`,
		`WITH c AS MATERIALIZED (SELECT k, coalesce(b, 0) y FROM g) SELECT quote(y), quote(y/2) FROM c ORDER BY k`,
		`WITH c AS MATERIALIZED (SELECT k, +b y, b z, b + 0 w FROM g) SELECT quote(y), quote(z), quote(w) FROM c ORDER BY k`,
		`WITH c AS MATERIALIZED (SELECT k, ifnull(b, 0) y, CASE WHEN a > 0 THEN b END z, max(b, 0) w FROM g) SELECT quote(y), quote(z), quote(w) FROM c ORDER BY k`,
		`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT quote(sum(y/2)), quote(total(y)) FROM c`,
		`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT quote(y/2), count(*) FROM c GROUP BY y ORDER BY y`,
		`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT DISTINCT quote(y/2) FROM c ORDER BY 1`,
		`WITH c AS MATERIALIZED (SELECT k, coalesce(b, 0) y FROM g) SELECT quote(c.y/2) FROM g JOIN c USING (k) ORDER BY k`,
		`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT g.k, quote(c.y) FROM g LEFT JOIN c ON g.a = c.y ORDER BY g.k`,
		`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT quote((SELECT y/2 FROM c WHERE y = 3))`,
		`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT k FROM g WHERE a/2 IN (SELECT y/2 FROM c) ORDER BY k`,
		`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT quote(y/2) FROM c UNION ALL SELECT 9`,
		`SELECT g.k, quote(t.y) FROM g LEFT JOIN (SELECT coalesce(b, 0) y FROM g ORDER BY k LIMIT 9) t ON 1 WHERE g.k = 1`,
		`SELECT quote(y/2) FROM (SELECT k, coalesce(b, 0) y FROM g) ORDER BY k`,
		`SELECT quote(y/2) FROM (SELECT k, coalesce(b, 0) y FROM g ORDER BY k LIMIT 9)`,
		`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY k LIMIT 9)`,
		`SELECT quote(t.y/2) FROM g, (SELECT DISTINCT k, coalesce(b, 0) y FROM g) t WHERE g.k = t.k ORDER BY t.k`,
		`SELECT quote(y/2) FROM (SELECT coalesce(b, 0) y FROM g UNION SELECT 7) ORDER BY 1`,
		`WITH c AS (SELECT k, coalesce(b, 0) y FROM g) SELECT quote(x.y/2) FROM c x, c z WHERE x.k = z.k ORDER BY x.k`,
		`SELECT quote(v.y/2) FROM v ORDER BY k`,
		`SELECT quote(v.y/2) FROM v, v AS w WHERE v.k = w.k ORDER BY v.k`,
	})
}
