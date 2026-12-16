package engine

import "testing"

// TestWindowSubSelectPlan holds a window over a subquery of an indexed table
// to C's answers where the plan of the sub-select C builds is followed
// (windowSubSelectPlanProved): C flattens the subquery into that sub-select
// and reads the table by rowid, as this engine reads the subquery. Measured
// against C SQLite 3.53.2, with each index.
//
// Where C walks an index instead, a subquery with no ORDER BY is taken into
// the statement (windowFlattenScan) and scanned through that index
// (windowFollowScanPlan): gp for the windows partitioned by p, tb for the one
// column of t the statement reads, under an outer WHERE too. One with an
// ORDER BY stays a subquery, whose own plan walks the index C's does: gp
// backwards for "ORDER BY p DESC", ga for "ORDER BY a". So does one C leaves
// unflattened, with an ORDER BY under a window with keys (flattenSubquery's
// restriction (11), the sub-select being SF_OrderByReqd). Two bodies with
// an ORDER BY each decline.
func TestWindowSubSelectPlan(t *testing.T) {
	base := []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`CREATE VIEW v2 AS SELECT k, p, b FROM g`,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`CREATE INDEX tb ON t(b)`,
		`INSERT INTO t VALUES (1,3,9,'x'),(2,1,8,'y'),(3,3,1,'x'),(4,2,7,'z'),(5,1,2,'y'),(6,2,3,'x')`,
	}
	const (
		byPDesc  = `SELECT quote(lag(z) OVER ()), quote(row_number() OVER ()) FROM (SELECT k, p, b z FROM g ORDER BY p DESC)`
		byA      = `SELECT quote(lag(z) OVER ()) FROM (SELECT a, b z FROM g ORDER BY a)`
		partP    = `SELECT quote(lag(k) OVER (PARTITION BY p)), quote(first_value(z) OVER (PARTITION BY p)) FROM (SELECT k, p, b z FROM g)`
		orderP   = `SELECT quote(lag(z) OVER (ORDER BY p DESC)), k FROM (SELECT * FROM (SELECT k, p, b z FROM v2))`
		wantByA  = `NULL NULL 1 2 2.5 3`
		wantDesc = `NULL|1 4|2 3|3 NULL|4 2.5|5 1|6`
		wantGpD  = `NULL|1 4|2 2.5|3 NULL|4 3|5 2|6`
		wantPart = `NULL|1 1|1 NULL|3 3|3 4|3 NULL|4`
		wantOrdP = `NULL|6 4|3 3|4 NULL|5 2.5|1 1|2`
		// C walks gp backwards for the view under two pass-throughs, each
		// flattened in turn into the sub-select.
		wantGpOrd = `NULL|6 4|5 2.5|4 NULL|3 3|2 2|1`
	)
	always := []intRealCase{
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, y, x z FROM v ORDER BY k+10)`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10))`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g) ORDER BY k+10)`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(z) OVER (ORDER BY c)) FROM (SELECT b z, c FROM t)`, `NULL 9 1 3 8 2`},
		{`SELECT quote(lag(z) OVER (ORDER BY c)), c FROM (SELECT b z, c FROM t)`, `NULL|x 9|x 1|x 3|y 8|y 2|z`},
		{`SELECT quote(lag(z) OVER (PARTITION BY c)) FROM (SELECT b z, c FROM t)`, `NULL 9 1 NULL 8 NULL`},
		{`SELECT quote(lag(a) OVER ()) FROM (SELECT a, c FROM t ORDER BY c DESC)`, `NULL 2 1 1 3 3`},
		{`SELECT quote(lag(z) OVER ()) FROM (SELECT b z FROM t ORDER BY c)`, `NULL 9 1 3 8 2`},
		{`SELECT quote(lag(z) OVER (ORDER BY b)) FROM (SELECT a z, b FROM t)`, `NULL 3 1 2 2 1`},
		{`SELECT quote(lag(z) OVER ()) FROM (SELECT b z, c FROM t)`, `NULL 1 2 3 7 8`},
		{`SELECT quote(lag(z) OVER (ORDER BY c)) FROM (SELECT b z, c FROM t) WHERE z > 1`, `NULL 3 9 2 8`},
		{`SELECT quote(lag(z) OVER (ORDER BY c)) FROM (SELECT b z, c FROM t ORDER BY a)`, `NULL 3 9 1 8 2`},
		{byA, wantByA},
		{partP, wantPart},
	}
	never := []string{
		`SELECT quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT a z, b, c FROM t ORDER BY z) ORDER BY c DESC)`,
	}
	for _, tc := range []struct {
		name, index string
		answers     []intRealCase
		declines    []string
	}{
		{"gp", `CREATE INDEX gp ON g(p)`, []intRealCase{{byPDesc, wantGpD}, {orderP, wantGpOrd}}, nil},
		{"ga", `CREATE INDEX ga ON g(a)`, []intRealCase{{byPDesc, wantDesc}, {orderP, wantOrdP}}, nil},
		{"gka", `CREATE INDEX gka ON g(k,a)`, []intRealCase{{byPDesc, wantDesc}, {orderP, wantOrdP}}, nil},
		{"gb", `CREATE INDEX gb ON g(b)`, []intRealCase{{byPDesc, wantDesc}, {orderP, wantOrdP}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := append(append([]string{}, base...), tc.index)
			intRealAnswers(t, setup, append(append([]intRealCase{}, always...), tc.answers...), append(append([]string{}, never...), tc.declines...))
		})
	}
}
