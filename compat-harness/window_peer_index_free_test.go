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
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM h ORDER BY k+10))`,
		`SELECT quote(lag(y/2) OVER ()) FROM (SELECT k, y, x z FROM vh ORDER BY k+10)`,
		`SELECT lag(z) OVER (ORDER BY c), c FROM (SELECT b z, c FROM t)`,
		`SELECT lag(z) OVER (PARTITION BY c) FROM (SELECT b z, c FROM t)`,
	))
}

// TestWindowSubSelectPlanParity holds a window over a subquery of an indexed
// table to C's answers where the plan of the sub-select C builds is followed
// (engine.TestWindowSubSelectPlan).
func TestWindowSubSelectPlanParity(t *testing.T) {
	base := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`CREATE VIEW v2 AS SELECT k, p, b FROM g`,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`CREATE INDEX tb ON t(b)`,
		`INSERT INTO t VALUES (1,3,9,'x'),(2,1,8,'y'),(3,3,1,'x'),(4,2,7,'z'),(5,1,2,'y'),(6,2,3,'x')`,
	}
	// Under "gp" and "ga": what answers beside that index; beside the other
	// two indexes both sets do.
	queries := map[string][]string{
		"": {
			`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, y, x z FROM v ORDER BY k+10)`,
			`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10))`,
			`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g) ORDER BY k+10)`,
			`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c`,
			`SELECT quote(lag(z) OVER (ORDER BY c)) FROM (SELECT b z, c FROM t)`,
			`SELECT quote(lag(z) OVER (PARTITION BY c)) FROM (SELECT b z, c FROM t)`,
			`SELECT quote(lag(a) OVER ()) FROM (SELECT a, c FROM t ORDER BY c DESC)`,
			`SELECT quote(lag(z) OVER ()) FROM (SELECT b z FROM t ORDER BY c)`,
			`SELECT quote(lag(z) OVER (ORDER BY b)) FROM (SELECT a z, b FROM t)`,
		},
		"gp": {
			`SELECT quote(lag(z) OVER ()) FROM (SELECT a, b z FROM g ORDER BY a)`,
		},
		"ga": {
			`SELECT quote(lag(z) OVER ()), quote(row_number() OVER ()) FROM (SELECT k, p, b z FROM g ORDER BY p DESC)`,
			`SELECT quote(lag(k) OVER (PARTITION BY p)), quote(first_value(z) OVER (PARTITION BY p)) FROM (SELECT k, p, b z FROM g)`,
			`SELECT quote(lag(z) OVER (ORDER BY p DESC)), k FROM (SELECT * FROM (SELECT k, p, b z FROM v2))`,
		},
	}
	for _, idx := range []struct{ name, sql string }{
		{"gp", `CREATE INDEX gp ON g(p)`},
		{"ga", `CREATE INDEX ga ON g(a)`},
		{"gka", `CREATE INDEX gka ON g(k,a)`},
		{"gb", `CREATE INDEX gb ON g(b)`},
	} {
		stmts := append(append([]string{}, base...), idx.sql)
		stmts = append(stmts, queries[""]...)
		for _, set := range []string{"gp", "ga"} {
			if idx.name != "gp" && idx.name != "ga" || idx.name == set {
				stmts = append(stmts, queries[set]...)
			}
		}
		driverParity(t, "window-sub-select-plan-"+idx.name, stmts)
	}
}

// TestWindowSubSelectLimitParity holds a window over a subquery with a LIMIT
// to C's answers: the LIMIT counts the rows as the innermost window sorted
// them wherever C flattens the subquery (engine.TestWindowSubSelectLimit).
func TestWindowSubSelectLimitParity(t *testing.T) {
	driverParity(t, "window-sub-select-limit", []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t VALUES (1,3,9,'x'),(2,1,8,'y'),(3,3,1,'x'),(4,2,7,'z'),(5,1,2,'y'),(6,2,3,'x'),(7,5,4,'w'),(8,4,6,'v'),(9,6,5,'u')`,
		`CREATE TABLE h(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`CREATE INDEX hcb ON h(c, b)`,
		`INSERT INTO h SELECT * FROM t`,
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, r REAL GENERATED ALWAYS AS (a) VIRTUAL)`,
		`INSERT INTO g(k, a) VALUES (1,3),(2,1),(3,3),(4,2),(5,1),(6,2)`,
		`CREATE VIEW vl AS SELECT id k, a w FROM t LIMIT 5`,
		`CREATE VIEW vw AS SELECT k, w, sum(k) OVER (PARTITION BY w ORDER BY k DESC) r FROM (SELECT id k, a w FROM t LIMIT 4)`,
		`SELECT quote(lag(y) OVER (ORDER BY z DESC)), z FROM (SELECT id k, c y, c||'!' z, a w FROM t LIMIT 3)`,
		`SELECT sum(w) OVER (ORDER BY z), z FROM (SELECT id k, c y, c||'!' z, a w FROM t LIMIT 4)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5)`,
		`SELECT k, row_number() OVER (PARTITION BY w) FROM (SELECT id k, a w FROM t LIMIT 5)`,
		`SELECT DISTINCT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5) ORDER BY k`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5) ORDER BY k DESC LIMIT 2`,
		`SELECT k, row_number() OVER (ORDER BY w), sum(k) OVER (ORDER BY k DESC) FROM (SELECT id k, a w FROM t LIMIT 5)`,
		`SELECT k, sum(k) OVER (ORDER BY k DESC), row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5)`,
		`SELECT k, row_number() OVER (ORDER BY w), count(*) OVER () FROM (SELECT id k, a w FROM t LIMIT 5)`,
		`SELECT k, row_number() OVER win FROM (SELECT id k, a w FROM t LIMIT 5) WINDOW win AS (ORDER BY w DESC)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT * FROM (SELECT id k, a w FROM t LIMIT 5))`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT k, w FROM (SELECT id k, a w FROM t) LIMIT 5)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT * FROM (SELECT id k, a w FROM t ORDER BY b) LIMIT 5)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM vl`,
		`SELECT x.k, row_number() OVER (ORDER BY x.w) FROM vl x`,
		`WITH x AS (SELECT id k, a w FROM t LIMIT 5) SELECT k, row_number() OVER (ORDER BY w) FROM x`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t UNION ALL SELECT id, a FROM t LIMIT 5)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5) UNION ALL SELECT 1, 2`,
		`SELECT (SELECT group_concat(k||':'||r) FROM (SELECT k, row_number() OVER (ORDER BY w) r FROM (SELECT id k, a w FROM t LIMIT 5)))`,
		`SELECT k, rank() OVER (ORDER BY r) FROM (SELECT k, r FROM g LIMIT 3)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 0)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT -1)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5 OFFSET 1)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t LIMIT 5) WHERE k>0`,
		`SELECT k, row_number() OVER (ORDER BY w), u.id FROM (SELECT id k, a w FROM t LIMIT 5), t u WHERE u.id=1`,
		`SELECT count(*), row_number() OVER (ORDER BY max(w)) FROM (SELECT id k, a w FROM t LIMIT 5)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM t ORDER BY b LIMIT 5)`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT DISTINCT id k, a w FROM t LIMIT 5)`,
		`WITH x AS MATERIALIZED (SELECT id k, a w FROM t LIMIT 5) SELECT k, row_number() OVER (ORDER BY w) FROM x`,
		`SELECT k, row_number() OVER (), count(*) OVER () FROM (SELECT id k, a w FROM t LIMIT 5)`,
		`SELECT group_concat(k) FROM vw`,
		`SELECT group_concat(k) FROM vw WHERE w=1`,
		`SELECT group_concat(k) FROM vw WHERE k>0`,
		`SELECT group_concat(k) FROM vw WHERE r>0`,
		`SELECT group_concat(k) FROM vw WHERE 1`,
		`SELECT group_concat(k) FROM (SELECT k, w, sum(k) OVER (PARTITION BY w ORDER BY k DESC) r FROM (SELECT id k, a w FROM t LIMIT 4)) x JOIN t u ON x.w=1 AND u.id=1`,
		`SELECT group_concat(k) FROM (SELECT k, w, sum(k) OVER (ORDER BY w, k DESC) r FROM (SELECT id k, a w FROM t LIMIT 4)) WHERE w=1`,
		`SELECT group_concat(k) FROM (SELECT k, w, sum(k) OVER (PARTITION BY w ORDER BY k DESC) r, count(*) OVER (PARTITION BY k) FROM (SELECT id k, a w FROM t LIMIT 4)) WHERE w=1`,
		`SELECT k, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w FROM h LIMIT 5)`,
		`WITH x(q, w) AS (SELECT id, a FROM t LIMIT 5) SELECT q, row_number() OVER (ORDER BY w) FROM x`,
	})
}

// TestWindowTiedRowsParity holds window queries whose rows tie to C's
// answers: several windows nested as C nests them, a join or a UNION ALL
// subquery flattened into the window's sub-select, and scans in the order of
// C's plan of it (engine.TestWindowTiedRows).
func TestWindowTiedRowsParity(t *testing.T) {
	driverParity(t, "window-tied-rows-a", []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		`SELECT k, z, q, row_number() OVER (ORDER BY q DESC) AS c2 FROM (SELECT t.id k, t.a w, u.a v, t.c s, t.b z, u.id q FROM t JOIN u ON u.a=t.a)`,
		`SELECT t.id, t.b, u.id, row_number() OVER (ORDER BY u.id DESC) AS c2 FROM t JOIN u ON u.a=t.a`,
		`SELECT k, z, q, row_number() OVER () AS c2 FROM (SELECT t.id k, t.a w, u.a v, t.c s, t.b z, u.id q FROM t JOIN u ON u.a=t.a)`,
		`SELECT k, s, q, row_number() OVER (ORDER BY q DESC) AS c2 FROM (SELECT t.id k, t.a w, u.a v, t.c s, t.b z, u.id q FROM t JOIN u ON u.a=t.a)`,
		`SELECT k, q, lead(k) OVER (), row_number() OVER (ORDER BY q) FROM (SELECT t.id k, t.b z, u.id q FROM u JOIN t ON u.a=t.a) ORDER BY k`,
		`SELECT k, q, row_number() OVER (ORDER BY q DESC) FROM (SELECT t.id k, u.id q FROM t JOIN u ON u.a=t.a LIMIT 9)`,
		`SELECT a AS c0, group_concat(id) OVER (ORDER BY a ROWS 2 PRECEDING) AS c1, b AS c2, last_value(a) OVER (ORDER BY b DESC ROWS 1 PRECEDING) AS c3 FROM t ORDER BY c1 DESC`,
		`SELECT a, group_concat(id) OVER (ORDER BY a ROWS 2 PRECEDING) AS c1, last_value(a) OVER (ORDER BY b DESC ROWS 1 PRECEDING) FROM t`,
		`SELECT id, sum(id) OVER (ORDER BY a ROWS 1 PRECEDING), sum(id) OVER (ORDER BY b), sum(id) OVER (ORDER BY a ROWS 2 PRECEDING) FROM t WHERE id<8`,
		`SELECT k, row_number() OVER (), count(*) OVER () FROM (SELECT t.id k, u.id q FROM t JOIN u ON u.a=t.a LIMIT 5)`,
	})
	driverParity(t, "window-tied-rows-b", []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		`CREATE INDEX ta ON t(a)`,
		`CREATE INDEX tcb ON t(c,b)`,
		`CREATE INDEX ub ON u(a)`,
		`SELECT b AS c1, c AS c2, row_number() OVER () AS c3 FROM t`,
		`SELECT a, id, row_number() OVER () FROM t`,
		`SELECT a, row_number() OVER (ORDER BY a) FROM t`,
		`SELECT w, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w, b v, c s, b*2 z, a q FROM t LIMIT 2)`,
		`SELECT k, z, q, row_number() OVER (ORDER BY q DESC) AS c2 FROM (SELECT t.id k, t.a w, u.a v, t.c s, t.b z, u.id q FROM t JOIN u ON u.a=t.a)`,
		`SELECT u.id, t.a, row_number() OVER (ORDER BY t.c DESC), first_value(u.id) OVER () FROM u JOIN t ON u.a=t.a`,
		`SELECT c, b, count(*) OVER (PARTITION BY c ROWS 1 PRECEDING), sum(b) OVER () FROM t`,
	})
	driverParity(t, "window-tied-rows-c", []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT, r REAL GENERATED ALWAYS AS (a) VIRTUAL)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,2,'x'),(2,3,7,'w'),(3,NULL,6,'y'),(4,2,5,'w'),(5,1,4,'X'),(6,5,1,'x'),(7,1,8,'w'),(8,1,9,NULL),(9,4,6,'x'),(10,2,1,'X'),(11,3,3,'X'),(12,2,6,'X'),(13,3,5,NULL),(14,3,2,'w')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		`CREATE INDEX ta ON t(a)`,
		`CREATE INDEX tcb ON t(c,b)`,
		`CREATE INDEX ub ON u(a)`,
		`CREATE INDEX tr ON t(r)`,
		`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`,
		`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t)`,
		`SELECT k, q, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`,
		`SELECT k, q, max(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`,
		`SELECT k, q, max(q) OVER (ORDER BY q) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`,
		`SELECT k, q, max(q) OVER (PARTITION BY q) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`,
		`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, a q FROM t) WHERE k<3`,
		`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION SELECT id k, r q FROM t) WHERE k<3`,
		`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t WHERE id<3)`,
		`SELECT k, lag(q) OVER (ORDER BY k), max(q) OVER () FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`,
		`SELECT k, lag(q) OVER (ORDER BY k+1) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`,
		`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t LIMIT 5)`,
		`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) ORDER BY k`,
		`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) ORDER BY 2`,
	})
	driverParity(t, "window-tied-rows-n", []string{
		`CREATE TABLE n(id INTEGER PRIMARY KEY, a INT, b INT)`,
		`INSERT INTO n VALUES (1,3,9),(2,1,8),(3,3,1),(4,2,7),(5,1,2),(6,2,3),(7,5,4)`,
		`SELECT id, sum(id) OVER (ORDER BY a ROWS 1 PRECEDING), sum(id) OVER (ORDER BY b), sum(id) OVER (ORDER BY a ROWS 2 PRECEDING) FROM n WHERE id<5`,
		`SELECT id, sum(id) OVER (ORDER BY a ROWS 1 PRECEDING), sum(id) OVER (ORDER BY b), sum(id) OVER (ORDER BY a ROWS 2 PRECEDING) FROM n`,
		`SELECT id, sum(id) OVER (ORDER BY a ROWS 2 PRECEDING), sum(id) OVER (ORDER BY b), sum(id) OVER (ORDER BY a ROWS 1 PRECEDING) FROM n`,
		`SELECT id, sum(id) OVER (ORDER BY a ROWS 1 PRECEDING), sum(id) OVER (ORDER BY a ROWS 2 PRECEDING) FROM n`,
		`SELECT id, group_concat(id) OVER (ORDER BY a ROWS 1+1 PRECEDING), count(*) OVER (ORDER BY b), group_concat(id) OVER (ORDER BY a ROWS 2 PRECEDING) FROM n`,
	})
}
