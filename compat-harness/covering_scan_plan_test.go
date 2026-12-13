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

// TestCoveringScanOpenGaps pins the plans that still differ from C SQLite's
// "SCAN t USING COVERING INDEX ...": where nothing reads the rows in order
// the table's own scan is faster, so the table is scanned and the plan says
// so; and where rows are still in the delta log no stored order holds them,
// so the walk would sort the table. The answers match.
func TestCoveringScanOpenGaps(t *testing.T) {
	for _, c := range []struct {
		setup []string
		gaps  map[string]string
	}{
		{coveringScanSetup, map[string]string{
			"SELECT count(b) FROM t":                         "0:SCAN t",
			"SELECT count(*) FROM t":                         "0:SCAN t",
			"SELECT count(DISTINCT c COLLATE NOCASE) FROM t": "0:USE TEMP B-TREE FOR count(DISTINCT) | 0:SCAN t",
		}},
		{coveringScanLogged, map[string]string{
			"SELECT count(DISTINCT b) FROM m": "0:SCAN m",
		}},
	} {
		var plans []string
		for q := range c.gaps {
			plans = append(plans, q)
		}
		if _, declined, _ := compareWithC(t, "covering-scan-gaps", c.setup, plans); declined != 0 {
			t.Errorf("%d statements declined where C answers", declined)
		}
		got := explainPlans(t, "sqlite", c.setup, plans)
		for i, q := range plans {
			if got[i] != c.gaps[q] {
				t.Errorf("EXPLAIN QUERY PLAN %s: %s, want %s", q, got[i], c.gaps[q])
			}
		}
	}
}

// TestCoveringScanDistinctAggregatesMatchC: a DISTINCT count, sum, total or
// avg over a stored order steps only on a changed value (segDistinctWalk);
// over TEXT, a column of every class (1 and 1.0 among them), a REAL column
// holding integers and a NOCASE comparison its answers are C SQLite's, with
// the rows compacted and with some still in the delta log.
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
		"SELECT count(DISTINCT b) FROM t",
		"SELECT count(DISTINCT c) FROM t",
		"SELECT count(DISTINCT b) FROM m",
		"SELECT sum(DISTINCT b), avg(DISTINCT b) FROM m",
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
