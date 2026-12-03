package compat

import "testing"

// TestWindowPeerOrderIndexFreeParity holds a window whose rows tie to C's
// answers when its subquery reaches no table that carries an index
// (engine.TestWindowPeerOrderIndexFree).
func TestWindowPeerOrderIndexFreeParity(t *testing.T) {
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
	driverParity(t, "window-peer-index-free", append(setup,
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 5) ORDER BY k DESC))`,
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 5) ORDER BY k+10 LIMIT 4))`,
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, y, x z FROM v ORDER BY k+10)`,
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10))`,
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g) ORDER BY k+10)`,
		`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c`,
		`SELECT quote(lag(z) OVER ()) FROM (SELECT k, b z FROM g UNION ALL SELECT k, a FROM g)`,
		`SELECT quote(lag(z) OVER ()) FROM (SELECT p, max(b) z FROM g GROUP BY p)`,
		`SELECT quote(lag(z) OVER ()) FROM (SELECT DISTINCT p, b z FROM g)`,
		`SELECT quote(lag(z) OVER ()) FROM (SELECT k, (SELECT max(b) FROM g g2 WHERE g2.k <= g.k) z FROM g ORDER BY p DESC)`,
		`SELECT quote(lag(z) OVER (ORDER BY p)) FROM (SELECT p, b z FROM g ORDER BY k DESC LIMIT 5)`,
		`SELECT group_concat(z) FROM (SELECT b z FROM g ORDER BY p DESC LIMIT 5)`,
		`SELECT lag(z) OVER (), c FROM (SELECT b z, c FROM t)`,
		`SELECT lag(z) OVER (), * FROM (SELECT b z, c FROM t)`,
		`SELECT lag(z+length(c)) OVER () FROM (SELECT b z, c FROM t)`,
	))
}
