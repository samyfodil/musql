package engine

import "testing"

// TestWindowPeerOrderIndexFree holds a window whose rows tie to C's answers
// when its subquery reaches no table that carries an index, whatever other
// tables of the database do: where.c builds a table's loops from that table's
// indexes alone, so C reads such a subquery as it would with no index
// anywhere. Measured against C SQLite 3.53.2.
//
// A subquery that reaches an indexed table answers where the plan of the
// sub-select C builds is followed (TestWindowSubSelectPlan): C flattens it
// and plans what is left, which an index can cover where it could not cover
// the subquery (t's index on b gives C "1 2 3 7 8" for "lag(z) OVER ()" over
// "SELECT b z, c FROM t", the scan "9 8 1 7 2"), and so is one whose result
// list holds a scalar subquery over an indexed table, which C copies into the
// sub-select as it flattens.
func TestWindowPeerOrderIndexFree(t *testing.T) {
	setup := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`CREATE INDEX hp ON h(p)`,
		`INSERT INTO h(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`CREATE VIEW vh AS SELECT k, b x, coalesce(b,0) y, p FROM h`,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`CREATE INDEX tb ON t(b)`,
		`INSERT INTO t VALUES (1,3,9,'x'),(2,1,8,'y'),(3,3,1,'x'),(4,2,7,'z'),(5,1,2,'y'),(6,2,3,'x')`,
	}
	intRealAnswers(t, setup, []intRealCase{
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`, `NULL|NULL 1.25|2.5 0|NULL 1.5|3.0 1.0|2.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 5) ORDER BY k+10 LIMIT 4))`, `NULL|NULL 0.5|1.0 1.0|2.0 1.5|3.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, y, x z FROM v ORDER BY k+10)`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10))`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g) ORDER BY k+10)`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(z) OVER ()) FROM (SELECT k, b z FROM g UNION ALL SELECT k, a FROM g)`, `NULL 1.0 2.0 3.0 NULL 2.5 4.0 1.0 2.0 3.0 NULL 2.5`},
		{`SELECT quote(lag(z) OVER ()) FROM (SELECT p, max(b) z FROM g GROUP BY p)`, `NULL 2.0 3.0`},
		{`SELECT quote(lag(z) OVER ()) FROM (SELECT DISTINCT p, b z FROM g)`, `NULL 1.0 2.0 3.0 NULL 2.5`},
		{`SELECT quote(lag(z) OVER ()) FROM (SELECT k, (SELECT max(b) FROM g g2 WHERE g2.k <= g.k) z FROM g ORDER BY p DESC)`, `NULL 4 3 3 3 1`},
		{`SELECT quote(lag(z) OVER (ORDER BY p)) FROM (SELECT p, b z FROM g ORDER BY k DESC LIMIT 5)`, `NULL 2.0 2.5 NULL 3.0`},
		{`SELECT group_concat(z) FROM (SELECT b z FROM g ORDER BY p DESC LIMIT 5)`, `4.0,3.0,2.5,1.0`},
		{`SELECT lag(z) OVER (), c FROM (SELECT b z, c FROM t)`, `|x 9|y 8|x 1|z 7|y 2|x`},
		{`SELECT lag(z) OVER (), * FROM (SELECT b z, c FROM t)`, `|9|x 9|8|y 8|1|x 1|7|z 7|2|y 2|3|x`},
		{`SELECT lag(z+length(c)) OVER () FROM (SELECT b z, c FROM t)`, ` 10 9 2 8 3`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM h ORDER BY k+10))`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()) FROM (SELECT k, y, x z FROM vh ORDER BY k+10)`, `NULL 0.5 1.0 1.5 0 1.25`},
		{`SELECT lag(z) OVER (ORDER BY c), c FROM (SELECT b z, c FROM t)`, `|x 9|x 1|x 3|y 8|y 2|z`},
		{`SELECT lag(z) OVER (PARTITION BY c) FROM (SELECT b z, c FROM t)`, ` 9 1  8 `},
		{`SELECT lag(z) OVER () FROM (SELECT b z, c FROM t)`, ` 1 2 3 7 8`},
		{`SELECT quote(lag(z) OVER ()) FROM (SELECT k, (SELECT max(b) FROM h WHERE h.k <= g.k) z FROM g ORDER BY p DESC)`, `NULL 4 3 3 3 1`},
	}, []string{
		`SELECT quote(lag(z) OVER ()) FROM (SELECT k, b z FROM g UNION ALL SELECT k, a FROM h)`,
	})
}
