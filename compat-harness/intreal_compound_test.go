package compat

import "testing"

// TestIntRealCompoundSubqueryParity holds a REAL VIRTUAL generated column's
// integral value to C's answers out of a UNION ALL subquery C flattens, or
// runs as a co-routine under a window (engine.TestIntRealCompoundSubquery).
func TestIntRealCompoundSubqueryParity(t *testing.T) {
	setup := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`CREATE INDEX hp ON h(p)`,
		`INSERT INTO h(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
	}
	driverParity(t, "intreal-compound", append(setup,
		`SELECT g.k, s.y, typeof(s.y), s.b FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p`,
		`SELECT g.k, s.y, typeof(s.y), s.b FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,1), b FROM h) s ON s.a = g.p`,
		`SELECT g.k, s.y, s.y/2, s.b/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, b+0, b FROM h) s ON s.a = g.p`,
		`SELECT g.k, s.y, s.y/2, s.b/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, a, b FROM h) s ON s.a = g.p`,
		`SELECT g.k, s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT k, coalesce(b,0) y, b FROM h WHERE k > 2) s ON s.a = g.p WHERE s.y > 1`,
		`SELECT g.k, s.y, s.y/2 FROM g LEFT JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p`,
		`SELECT g.k, s.y, s.y/2 FROM (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s JOIN g ON s.a = g.p`,
		`SELECT g.k, s.y, s.y/2 FROM (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s, g WHERE s.a = g.k`,
		`SELECT s.y, s.y/2, count(*) FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p GROUP BY s.y`,
		`SELECT DISTINCT s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p`,
		`SELECT s.y, s.y/2 FROM (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s`,
		`SELECT s.y, s.y/2 FROM (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ORDER BY 1`,
		`SELECT s.y, s.y/2 FROM (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s WHERE s.a > 1 LIMIT 5`,
		`SELECT g.k, s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h UNION ALL SELECT a, max(b,0), b FROM g) s ON s.a = g.p`,
		`SELECT g.k, s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p`,
		`SELECT g.k, s.y, s.y/2, h.k FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p JOIN h ON h.k = s.a`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g) w`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g UNION ALL SELECT k, b FROM g) w`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g UNION ALL SELECT k, b FROM g WHERE k < 3) w WHERE w.k > 1`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, coalesce(b,0) FROM g) w`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, a FROM g) w`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w LIMIT 8`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1), count(*) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1), h.k FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w JOIN h ON h.k = w.k WHERE h.k < 3`,
		`SELECT quote(w.s), quote(w.s/2), typeof(w.s) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w`,
		`SELECT quote(w.s), quote(w.s/2) FROM (SELECT k, coalesce(b,0) s FROM g UNION ALL SELECT k, (SELECT a FROM g g2 WHERE g2.k=g.k) FROM g) w`,
		`SELECT quote(w.s), quote(w.s/2) FROM (SELECT k, a s FROM g UNION ALL SELECT k, (SELECT a FROM g g2 WHERE g2.k=g.k) FROM g) w`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k)) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c USING (k)`,
		`SELECT quote(lag(y/2) OVER ()), quote(y) FROM (SELECT k, y FROM v UNION ALL SELECT k+10, y FROM v), g g2 WHERE g2.k = 1`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k)), quote(y) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c ON c.y = g.p`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k)), quote(y) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c ON c.k = g.a`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k, g.k)), quote(y) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c JOIN g ON c.k = g.a`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k, g.k)), quote(y) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c, g WHERE c.k = g.k`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k, g.k)), quote(y) FROM g CROSS JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c WHERE c.k = g.k`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k, g.k)), quote(y) FROM g LEFT JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c ON c.k = g.k`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k, h.k)), quote(y) FROM h JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c ON c.k = h.p`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k, h.k)), quote(y) FROM h JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c ON c.y = h.p`,
		`SELECT quote(lag(y/2) OVER (PARTITION BY g.p ORDER BY c.k)), quote(sum(y) OVER (ORDER BY c.k)) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION SELECT k+10, coalesce(b,0) FROM g) c USING (k)`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k)) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c USING (k)`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k)), quote(y) FROM g JOIN (SELECT DISTINCT k, coalesce(b,0) y FROM g) c ON c.y = g.p`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k)), quote(y) FROM g, (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c, h WHERE c.k = g.k AND h.k = g.k`,
		`SELECT quote(lag(y/2) OVER (ORDER BY k)), quote(y) FROM (SELECT k, y FROM v UNION ALL SELECT k+10, y FROM v), (SELECT 1 one) o`,
		`SELECT g.k, s.y, typeof(s.y), s.b FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p`,
	))
}

// TestIntRealCompoundCollationParity is the same for the collating sequence
// of a flattened arm's copy (engine.TestIntRealCompoundCollation).
func TestIntRealCompoundCollationParity(t *testing.T) {
	setup := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`CREATE INDEX hp ON h(p)`,
		`INSERT INTO h(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`CREATE TABLE tt(t TEXT, u TEXT)`,
		`INSERT INTO tt VALUES ('a','b'),('A','B')`,
		`CREATE TABLE tn(x TEXT COLLATE NOCASE)`,
		`INSERT INTO tn VALUES ('A')`,
	}
	driverParity(t, "intreal-compound-collation", append(setup,
		`SELECT s.y, tn.x FROM (SELECT t||'' y FROM tt) s, tn WHERE s.y = tn.x`,
		`SELECT s.y, tn.x FROM (SELECT t y FROM tt) s, tn WHERE s.y = tn.x`,
		`SELECT s.y, tn.x FROM (SELECT t y FROM tt UNION ALL SELECT u||'' FROM tt) s, tn WHERE s.y = tn.x`,
		`SELECT s.y, tn.x FROM (SELECT t||'' y FROM tt UNION ALL SELECT u FROM tt) s, tn WHERE s.y = tn.x`,
		`SELECT s.y, tn.x FROM (SELECT t||'' y FROM tt UNION ALL SELECT u||'' FROM tt) s, tn WHERE s.y = tn.x`,
		`SELECT s.y, tn.x FROM (SELECT t||'' y FROM tt UNION ALL SELECT x FROM tn) s, tn WHERE s.y = tn.x`,
		`SELECT s.y, tn.x FROM (SELECT x y FROM tn UNION ALL SELECT t||'' FROM tt) s, tn WHERE s.y = tn.x`,
	))
}
