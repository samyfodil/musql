package compat

import "testing"

// coveringScanSetup ends compacted, so the file stores t's rows in the order
// of its INTEGER index tb and its TEXT index tc, and m's in the order of mb,
// whose b holds TEXT and a NULL beside its INTEGERs. coveringScanLogged
// leaves m's last rows in the delta log.
var coveringScanSetup = append(coveringScanLogged[:len(coveringScanLogged):len(coveringScanLogged)], "VACUUM")

var coveringScanLogged = []string{
	"CREATE TABLE t(a INTEGER, b INTEGER, c TEXT)",
	"CREATE INDEX tb ON t(b)",
	"CREATE INDEX tc ON t(c)",
	"CREATE TABLE m(a INTEGER, b INTEGER)",
	"CREATE INDEX mb ON m(b)",
	"WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM r WHERE x<200000) " +
		"INSERT INTO t SELECT x, (x*7919)%5000, 'c'||((x*104729)%1000) FROM r",
	"INSERT INTO m SELECT a, b FROM t WHERE a <= 2000",
	"INSERT INTO m VALUES (100001, 'x1'), (100002, 'x2'), (100003, NULL)",
}

// TestCoveringScanPlansMatchC: a lone DISTINCT aggregate C SQLite answers by
// walking a covering index (WHERE_DISTINCTBY) walks it here too, and EXPLAIN
// QUERY PLAN prints C's "SCAN t USING COVERING INDEX tb", where the file
// stores the index's order -- of INTEGERs, TEXT or a mix of classes -- so the
// walk is read rather than sorted (#610). The shapes that already walked a
// covering index keep matching.
func TestCoveringScanPlansMatchC(t *testing.T) {
	plans := []string{
		"SELECT count(DISTINCT b) FROM t",
		"SELECT count(DISTINCT b) AS n FROM t AS x",
		"SELECT count(DISTINCT b), count(DISTINCT b) FROM t",
		"SELECT count(DISTINCT b) FROM t WHERE b <> 7",
		"SELECT count(DISTINCT b) + 1 FROM t",
		"SELECT group_concat(DISTINCT b) FROM t",
		"SELECT b FROM t",
		"SELECT DISTINCT b FROM t",
		"SELECT sum(b) FROM t",
		"SELECT min(b), max(b) FROM t",
		"SELECT b, count(*) FROM t GROUP BY b",
		"SELECT c FROM t",
		"SELECT b FROM t WHERE b > 4990",
		"SELECT sum(DISTINCT a) FROM t",
		"SELECT sum(DISTINCT b) FROM t",
		"SELECT sum(DISTINCT b) FROM m",
		"SELECT avg(DISTINCT b), total(DISTINCT b) FROM m",
		"SELECT count(DISTINCT a) FROM t",
		"SELECT b FROM m",
		"SELECT count(DISTINCT c) FROM t",
		"SELECT group_concat(DISTINCT c) FROM t",
		"SELECT count(DISTINCT b) FROM m",
		"SELECT group_concat(DISTINCT b) FROM m",
		"SELECT c FROM t ORDER BY c LIMIT 5 OFFSET 777",
		"SELECT rowid, c FROM t ORDER BY c DESC LIMIT 5 OFFSET 777",
		"SELECT b FROM m ORDER BY b DESC LIMIT 5",
	}
	if _, declined, _ := compareWithC(t, "covering-scan", coveringScanSetup, plans); declined != 0 {
		t.Errorf("%d statements declined where C answers", declined)
	}
	plansMatchC(t, coveringScanSetup, plans)
}

// TestCoveringScanOrderFreeMatchesC: where no row order can change the answer
// the table is read as it holds its rows, and EXPLAIN QUERY PLAN still prints
// the covering index C SQLite walks: for count(x), for a count(DISTINCT) whose
// rows are partly in the delta log, and under a COLLATE the index does not
// carry, which walks the BINARY order where the file stores it. A bare
// count(*) prints the index select.c's OP_Count opens: the narrowest, whatever
// INDEXED BY says, none under NOT INDEXED, never a partial or unordered one,
// and the table under its own name, the schema table too (schemaPlans).
func TestCoveringScanOrderFreeMatchesC(t *testing.T) {
	for _, c := range []struct {
		setup []string
		plans []string
	}{
		{coveringScanSetup, []string{
			"SELECT count(b) FROM t",
			"SELECT count(*) FROM t",
			"SELECT count(c) FROM t",
			"SELECT count(*) + 1 FROM t",
			"SELECT count(b), count(*) FROM t",
			"SELECT count(*) FROM t AS x",
			"SELECT count(b) FROM t AS x",
			"SELECT count(*) FROM main.t",
			"SELECT count(*) FROM t NOT INDEXED",
			"SELECT count(*) FROM t INDEXED BY tc",
			"SELECT count(c) FROM t INDEXED BY tc",
			"SELECT (SELECT count(*) FROM m) FROM t LIMIT 1",
			"SELECT count(DISTINCT c COLLATE NOCASE) FROM t",
			"SELECT count(DISTINCT c COLLATE RTRIM) FROM t",
			"SELECT count(DISTINCT t.c COLLATE NOCASE) FROM t",
			"SELECT count(DISTINCT b COLLATE NOCASE) FROM m",
			"SELECT count(DISTINCT c COLLATE NOCASE) + count(DISTINCT c COLLATE NOCASE) FROM t",
		}},
		{coveringScanLogged, []string{
			"SELECT count(DISTINCT b) FROM m",
			"SELECT count(DISTINCT b COLLATE NOCASE) FROM m",
			"SELECT count(*) FROM m",
		}},
		{[]string{
			"CREATE TABLE w(a TEXT PRIMARY KEY, b INTEGER, c TEXT) WITHOUT ROWID",
			"CREATE INDEX wb ON w(b)",
			"CREATE TABLE w2(a INTEGER PRIMARY KEY, b) WITHOUT ROWID",
			"CREATE INDEX w2b ON w2(b)",
			"CREATE TABLE n(a, b)",
			"CREATE TABLE p(a INTEGER, b TEXT, c TEXT)",
			"CREATE INDEX pp ON p(a) WHERE a > 0",
			"CREATE INDEX pe ON p(a+1)",
			"CREATE INDEX pb ON p(b)",
			"CREATE TABLE q(a INTEGER, b INTEGER)",
			"CREATE INDEX q1 ON q(a)",
			"CREATE INDEX q2 ON q(b)",
			"CREATE INDEX q3 ON q(a, b)",
			"CREATE TABLE r(a INTEGER)",
			"CREATE INDEX r1 ON r(a)",
			"CREATE TABLE s(a INTEGER, b TEXT)",
			"CREATE INDEX s1 ON s(a)",
			"ANALYZE",
			"INSERT INTO sqlite_stat1 VALUES('s', 's1', '100 1 unordered')",
			"ANALYZE sqlite_schema",
			"INSERT INTO w VALUES('x', 1, 'y'), ('z', 2, 'y')",
			"INSERT INTO q VALUES(1, 2), (3, 2)",
			"INSERT INTO p VALUES(1, 'a', 'b'), (-1, 'A', 'c')",
		}, []string{
			"SELECT count(*) FROM w",
			"SELECT count(b) FROM w",
			"SELECT count(*) FROM w2",
			"SELECT count(*) FROM n",
			"SELECT count(*) FROM p",
			"SELECT count(a) FROM p",
			"SELECT count(b) FROM p",
			"SELECT count(DISTINCT b COLLATE NOCASE) FROM p",
			"SELECT count(*) FROM q",
			"SELECT count(a) FROM q",
			"SELECT count(b) FROM q",
			"SELECT count(*) FROM q, r",
			"SELECT count(*) FROM (SELECT * FROM q)",
			"SELECT count(*) FROM r",
			"SELECT count(*) FROM s",
			"SELECT count(a) FROM s",
		}},
		{[]string{"CREATE TABLE t(a)", "CREATE INDEX ta ON t(a)", "CREATE TEMP TABLE tt(x)"}, schemaPlans},
		{[]string{"CREATE TABLE t(a)"}, schemaPlans},
	} {
		if _, declined, _ := compareWithC(t, "covering-scan-order-free", c.setup, c.plans); declined != 0 {
			t.Errorf("%d statements declined where C answers", declined)
		}
		plansMatchC(t, c.setup, c.plans)
	}
}

// schemaPlans read the schema table under each of its names: a count(*)
// prints the table's own name, sqlite_master or sqlite_temp_master
// (explainSimpleCount), and any other scan the item as written.
var schemaPlans = []string{
	"SELECT count(*) FROM sqlite_schema",
	"SELECT count(*) FROM sqlite_master",
	"SELECT count(*) FROM main.sqlite_schema",
	"SELECT count(*) FROM sqlite_temp_schema",
	"SELECT count(*) FROM sqlite_temp_master",
	"SELECT count(*) FROM temp.sqlite_schema",
	"SELECT count(*) FROM temp.sqlite_master",
	"SELECT count(*) FROM sqlite_schema AS s",
	"SELECT count(*) FROM SQLITE_MASTER",
	"SELECT count(name) FROM sqlite_schema",
	"SELECT count(*) FROM sqlite_schema WHERE type = 'table'",
	"SELECT name FROM sqlite_schema",
	"SELECT name FROM main.sqlite_master",
	"SELECT name FROM temp.sqlite_master",
	"SELECT name FROM sqlite_temp_schema",
	"SELECT name FROM sqlite_schema AS s",
	"SELECT name FROM SQLITE_MASTER",
}

// TestCoveringScanDistinctAggregatesMatchC: a DISTINCT count, sum, total or
// avg over a stored order steps only on a changed value (segDistinctWalk);
// over TEXT, a column of every class (1 and 1.0 among them), a REAL column
// holding integers and a NOCASE comparison its answers are C SQLite's, with
// the rows compacted and with some still in the delta log. So are a count()
// of a column holding NULLs or several classes, which counts its NULL
// indicator, and a count() over a range of a TEXT column, which compares
// keys.
func TestCoveringScanDistinctAggregatesMatchC(t *testing.T) {
	logged := []string{
		"CREATE TABLE v(a INTEGER, c TEXT, d, e REAL)",
		"WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM r WHERE x<30000) " +
			"INSERT INTO v SELECT x, CASE WHEN x%101=0 THEN NULL WHEN x%7=0 THEN 'K'||(x*7919%409) ELSE 'k'||(x*7919%409) END, " +
			"CASE x%6 WHEN 0 THEN x*31%97 WHEN 1 THEN (x%13)+0.5 WHEN 2 THEN 'x'||(x%7) WHEN 3 THEN CAST('b'||(x%3) AS BLOB) WHEN 4 THEN 1.0 ELSE NULL END, " +
			"x*7%53 FROM r",
		"CREATE INDEX vc ON v(c)",
		"CREATE INDEX vd ON v(d)",
		"CREATE INDEX ve ON v(e)",
	}
	queries := []string{
		"SELECT count(DISTINCT c) FROM v",
		"SELECT sum(DISTINCT c), total(DISTINCT c), avg(DISTINCT c) FROM v",
		"SELECT count(DISTINCT d) FROM v",
		"SELECT sum(DISTINCT d) FROM v",
		"SELECT avg(DISTINCT d) FROM v",
		"SELECT total(DISTINCT d) FROM v",
		"SELECT count(DISTINCT e), sum(DISTINCT e), avg(DISTINCT e) FROM v",
		"SELECT count(DISTINCT c COLLATE NOCASE) FROM v",
		"SELECT count(c), count(d), count(e) FROM v",
		"SELECT count(c), max(c), sum(a) FROM v",
		"SELECT count(c) FROM t",
		"SELECT count(c), count(b), count(*) FROM t",
		"SELECT count(DISTINCT b) FROM t",
		"SELECT count(DISTINCT c) FROM t",
		"SELECT count(DISTINCT b) FROM m",
		"SELECT sum(DISTINCT b), avg(DISTINCT b) FROM m",
		"SELECT count(d) FROM v",
		"SELECT count(d), count(*) FROM v",
		"SELECT count(d), count(e), sum(a) FROM v WHERE a > 100",
		"SELECT count(b) FROM m",
		"SELECT count(c) FROM t WHERE c > 'c5'",
		"SELECT count(c) FROM t WHERE c >= 'c5' AND c < 'c6'",
		"SELECT count(a) FROM t WHERE 'c5' < c",
		"SELECT count(c) FROM t WHERE c <> 'c500'",
		"SELECT count(c) FROM t WHERE c <= 'c'",
		"SELECT count(c) FROM t WHERE c > 'c5000000'",
		"SELECT count(*) FROM v WHERE c > 'k2'",
	}
	for _, setup := range [][]string{
		append(coveringScanSetup[:len(coveringScanSetup):len(coveringScanSetup)], append(logged, "VACUUM")...),
		append(coveringScanSetup[:len(coveringScanSetup):len(coveringScanSetup)], append(logged, "VACUUM", "UPDATE v SET c = 'zz', d = 'zz' WHERE a = 5")...),
	} {
		if _, declined, _ := compareWithC(t, "covering-scan-distinct", setup, queries); declined != 0 {
			t.Errorf("%d statements declined where C answers", declined)
		}
	}
}
