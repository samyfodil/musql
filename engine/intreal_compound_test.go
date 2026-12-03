package engine

import "testing"

// TestIntRealCompoundSubquery holds a REAL VIRTUAL generated column's
// integral value (MEM_IntReal) to C's answers out of a UNION ALL subquery,
// measured against C SQLite 3.53.2:
//
//   - C flattens one whose arms agree on every column's affinity into a
//     compound of its parent, one copy per arm (select.c:4470-4538), beside
//     other FROM items too. Each copy then reads its arm as it would that
//     subquery alone: a result expression in place, a scalar subquery's
//     value as a nested window lifts it;
//   - one it does not flatten under a window (the arms differ, or the
//     window has keys) it runs as a co-routine, and by its plan of the
//     window's sub-select either reads that co-routine's registers or fills
//     an automatic index from them, whose record stores the value as an
//     integer.
//
// Each query runs on the file and in a session over it, with the JIT and
// without.
func TestIntRealCompoundSubquery(t *testing.T) {
	setup := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`CREATE INDEX hp ON h(p)`,
		`INSERT INTO h(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
	}
	intRealAnswers(t, setup, []intRealCase{
		{`SELECT g.k, s.y, typeof(s.y), s.b FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p`, `1|1.0|real|1.0 2|1.0|real|1.0 3|2.0|real|2.0 4|2.0|real|2.0 5|2.0|real|2.0 6|3.0|real|3.0 1|1.0|real|1.0 2|1.0|real|1.0 3|2.0|real|2.0 4|2.0|real|2.0 5|2.0|real|2.0 6|3.0|real|3.0`},
		{`SELECT g.k, s.y, typeof(s.y), s.b FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,1), b FROM h) s ON s.a = g.p`, `1|1.0|real|1.0 2|1.0|real|1.0 3|2.0|real|2.0 4|2.0|real|2.0 5|2.0|real|2.0 6|3.0|real|3.0 1|1.0|real|1.0 2|1.0|real|1.0 3|2.0|real|2.0 4|2.0|real|2.0 5|2.0|real|2.0 6|3.0|real|3.0`},
		{`SELECT g.k, s.y, s.y/2, s.b/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, b+0, b FROM h) s ON s.a = g.p`, `1|1.0|0.5|0.5 2|1.0|0.5|0.5 3|2.0|1.0|1.0 4|2.0|1.0|1.0 5|2.0|1.0|1.0 6|3.0|1.5|1.5 1|1.0|0.5|0.5 2|1.0|0.5|0.5 3|2.0|1.0|1.0 4|2.0|1.0|1.0 5|2.0|1.0|1.0 6|3.0|1.5|1.5`},
		{`SELECT g.k, s.y, s.y/2, s.b/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, a, b FROM h) s ON s.a = g.p`, `1|1|0|0.5 1|1|0|0.5 2|1|0|0.5 2|1|0|0.5 3|2|1|1.0 3|2|1|1.0 4|2|1|1.0 4|2|1|1.0 5|2|1|1.0 5|2|1|1.0 6|3|1|1.5 6|3|1|1.5`},
		{`SELECT g.k, s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT k, coalesce(b,0) y, b FROM h WHERE k > 2) s ON s.a = g.p WHERE s.y > 1`, `3|2.0|1.0 4|2.0|1.0 5|2.0|1.0 6|3.0|1.5 6|3.0|1.5`},
		{`SELECT g.k, s.y, s.y/2 FROM g LEFT JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p`, `1|1|0 1|1|0 2|1|0 2|1|0 3|2|1 3|2|1 4|2|1 4|2|1 5|2|1 5|2|1 6|3|1 6|3|1`},
		{`SELECT g.k, s.y, s.y/2 FROM (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s JOIN g ON s.a = g.p`, `1|1.0|0.5 2|1.0|0.5 3|2.0|1.0 4|2.0|1.0 5|2.0|1.0 6|3.0|1.5 1|1.0|0.5 2|1.0|0.5 3|2.0|1.0 4|2.0|1.0 5|2.0|1.0 6|3.0|1.5`},
		{`SELECT g.k, s.y, s.y/2 FROM (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s, g WHERE s.a = g.k`, `1|1.0|0.5 2|2.0|1.0 3|3.0|1.5 4|4.0|2.0 1|1.0|0.5 2|2.0|1.0 3|3.0|1.5 4|4.0|2.0`},
		{`SELECT s.y, s.y/2, count(*) FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p GROUP BY s.y`, `1|0|4 2|1|6 3|1|2`},
		{`SELECT DISTINCT s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p`, `1|0 2|1 3|1`},
		{`SELECT s.y, s.y/2 FROM (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s`, `1.0|0.5 2.0|1.0 3.0|1.5 0|0 2.5|1.25 4.0|2.0 1.0|0.5 2.0|1.0 3.0|1.5 0|0 2.5|1.25 4.0|2.0`},
		{`SELECT s.y, s.y/2 FROM (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ORDER BY 1`, `0|0 0|0 1|0.5 1|0.5 2|1.0 2|1.0 2.5|1.25 2.5|1.25 3|1.5 3|1.5 4|2.0 4|2.0`},
		{`SELECT s.y, s.y/2 FROM (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s WHERE s.a > 1 LIMIT 5`, `2.0|1.0 3.0|1.5 2.5|1.25 4.0|2.0 2.0|1.0`},
		{`SELECT g.k, s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h UNION ALL SELECT a, max(b,0), b FROM g) s ON s.a = g.p`, `1|1.0|0.5 2|1.0|0.5 3|2.0|1.0 4|2.0|1.0 5|2.0|1.0 6|3.0|1.5 1|1.0|0.5 2|1.0|0.5 3|2.0|1.0 4|2.0|1.0 5|2.0|1.0 6|3.0|1.5 1|1.0|0.5 2|1.0|0.5 3|2.0|1.0 4|2.0|1.0 5|2.0|1.0 6|3.0|1.5`},
		{`SELECT g.k, s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p`, `1|1|0 2|1|0 3|2|1 4|2|1 5|2|1 6|3|1`},
		{`SELECT g.k, s.y, s.y/2, h.k FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p JOIN h ON h.k = s.a`, `1|1.0|0.5|1 2|1.0|0.5|1 3|2.0|1.0|2 4|2.0|1.0|2 5|2.0|1.0|2 6|3.0|1.5|3 1|1.0|0.5|1 2|1.0|0.5|1 3|2.0|1.0|2 4|2.0|1.0|2 5|2.0|1.0|2 6|3.0|1.5|3`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w`, `1.0/1 2.0/2 3.0/3 NULL/NULL 2.5/2.5 4.0/4 1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g) w`, `1.0/1 2.0/2 3.0/3 NULL/NULL 2.5/2.5 4.0/4`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g UNION ALL SELECT k, b FROM g) w`, `1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4 1.0/1 2.0/2 3.0/3 NULL/NULL 2.5/2.5 4.0/4`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g UNION ALL SELECT k, b FROM g WHERE k < 3) w WHERE w.k > 1`, `2.0/2 3.0/3 NULL/NULL 2.5/2.5 4.0/4 2/2 3/3 NULL/NULL 2.5/2.5 4/4 2.0/2`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, coalesce(b,0) FROM g) w`, `1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4 1/1 2/2 3/3 0/0 2.5/2.5 4/4`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, a FROM g) w`, `1.0/1.0 2.0/2.0 3.0/3.0 NULL/NULL 2.5/2.5 4.0/4.0 1.0/1.0 2.0/2.0 3.0/3.0 NULL/NULL 2.5/2.5 4.0/4.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w LIMIT 8`, `1.0/1 2.0/2 3.0/3 NULL/NULL 2.5/2.5 4.0/4 1/1 2/2`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1), count(*) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w`, `1.0/1.0|12`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w`, `1.0/1.0 2.0/2.0 3.0/3.0 NULL/NULL 2.5/2.5 4.0/4.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1), h.k FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w JOIN h ON h.k = w.k WHERE h.k < 3`, `1.0/1|1 2.0/2|2 1/1|1 2/2|2`},
		{`SELECT quote(w.s), quote(w.s/2), typeof(w.s) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w`, `1.0|0.5|real 2.0|1.0|real 3.0|1.5|real NULL|NULL|null 2.5|1.25|real 4.0|2.0|real 1.0|0.5|real 2.0|1.0|real 3.0|1.5|real NULL|NULL|null 2.5|1.25|real 4.0|2.0|real`},
		{`SELECT quote(w.s), quote(w.s/2) FROM (SELECT k, coalesce(b,0) s FROM g UNION ALL SELECT k, (SELECT a FROM g g2 WHERE g2.k=g.k) FROM g) w`, `1.0|0.5 2.0|1.0 3.0|1.5 0|0 2.5|1.25 4.0|2.0 1|0 2|1 3|1 NULL|NULL 2.5|1.25 4|2`},
		{`SELECT quote(w.s), quote(w.s/2) FROM (SELECT k, a s FROM g UNION ALL SELECT k, (SELECT a FROM g g2 WHERE g2.k=g.k) FROM g) w`, `1|0 2|1 3|1 NULL|NULL 2.5|1.25 4|2 1|0 2|1 3|1 NULL|NULL 2.5|1.25 4|2`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k)) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c USING (k)`, `NULL 0.5 1.0 1.5 0 1.25`},
		{`SELECT quote(lag(y/2) OVER ()), quote(y) FROM (SELECT k, y FROM v UNION ALL SELECT k+10, y FROM v), g g2 WHERE g2.k = 1`, `NULL|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4 2.0|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k)), quote(y) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c ON c.y = g.p`, `NULL|1 0.5|1 0.5|2 1.0|2 1.0|2 1.0|3 1.5|1 0.5|1 0.5|2 1.0|2 1.0|2 1.0|3`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k)), quote(y) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c ON c.k = g.a`, `NULL|1 0|2 1|3 1|0`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k, g.k)), quote(y) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c JOIN g ON c.k = g.a`, `NULL|1 0|2 1|3 1|0`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k, g.k)), quote(y) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c, g WHERE c.k = g.k`, `NULL|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k, g.k)), quote(y) FROM g CROSS JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c WHERE c.k = g.k`, `NULL|1 0|2 1|3 1|0 0|2.5 1.25|4`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k, g.k)), quote(y) FROM g LEFT JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c ON c.k = g.k`, `NULL|1 0|2 1|3 1|0 0|2.5 1.25|4`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k, h.k)), quote(y) FROM h JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c ON c.k = h.p`, `NULL|1 0|1 0|2 1|2 1|2 1|3`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k, h.k)), quote(y) FROM h JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c ON c.y = h.p`, `NULL|1 0.5|1 0.5|2 1.0|2 1.0|2 1.0|3 1.5|1 0.5|1 0.5|2 1.0|2 1.0|2 1.0|3`},
		{`SELECT quote(lag(y/2) OVER (PARTITION BY g.p ORDER BY c.k)), quote(sum(y) OVER (ORDER BY c.k)) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION SELECT k+10, coalesce(b,0) FROM g) c USING (k)`, `NULL|1 0|3 NULL|6 1|6 0|8.5 NULL|12.5`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k)) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g LIMIT 5) c USING (k)`, `NULL 0.5 1.0 1.5 0`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k)), quote(y) FROM g JOIN (SELECT DISTINCT k, coalesce(b,0) y FROM g) c ON c.y = g.p`, `NULL|1 0.5|1 0.5|2 1.0|2 1.0|2 1.0|3`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k)), quote(y) FROM g, (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c, h WHERE c.k = g.k AND h.k = g.k`, `NULL|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY k)), quote(y) FROM (SELECT k, y FROM v UNION ALL SELECT k+10, y FROM v), (SELECT 1 one) o`, `NULL|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4 2.0|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4`},
	}, []string{
		// A parent ORDER BY over a flattened compound is C's merge of the
		// arms, sorted one by one.
		`SELECT g.k, s.y, s.y/2 FROM g JOIN (SELECT a, coalesce(b,0) y, b FROM g UNION ALL SELECT a, coalesce(b,0) y, b FROM h) s ON s.a = g.p ORDER BY s.y, g.k`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w ORDER BY 1`,
	})
}

// TestIntRealCompoundCollation holds the comparisons of such a flattened
// compound's columns to the collating sequence C gives each arm's copy: the
// leftmost arm's, explicit on a copy that is not a column (substExpr).
func TestIntRealCompoundCollation(t *testing.T) {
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
	intRealAnswers(t, setup, []intRealCase{
		{`SELECT s.y, tn.x FROM (SELECT t||'' y FROM tt) s, tn WHERE s.y = tn.x`, `A|A`},
		{`SELECT s.y, tn.x FROM (SELECT t y FROM tt) s, tn WHERE s.y = tn.x`, `A|A`},
		{`SELECT s.y, tn.x FROM (SELECT t y FROM tt UNION ALL SELECT u||'' FROM tt) s, tn WHERE s.y = tn.x`, `A|A`},
		{`SELECT s.y, tn.x FROM (SELECT t||'' y FROM tt UNION ALL SELECT u FROM tt) s, tn WHERE s.y = tn.x`, `A|A`},
		{`SELECT s.y, tn.x FROM (SELECT t||'' y FROM tt UNION ALL SELECT u||'' FROM tt) s, tn WHERE s.y = tn.x`, `A|A`},
		{`SELECT s.y, tn.x FROM (SELECT t||'' y FROM tt UNION ALL SELECT x FROM tn) s, tn WHERE s.y = tn.x`, `A|A A|A`},
		{`SELECT s.y, tn.x FROM (SELECT x y FROM tn UNION ALL SELECT t||'' FROM tt) s, tn WHERE s.y = tn.x`, `A|A a|A A|A`},
	}, nil)
}
