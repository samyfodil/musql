package compat

import "testing"

// coveringScanSetup holds enough rows that the file is compacted, so it
// stores t's rows in the order of its INTEGER index tb and its TEXT index
// tc, and m's in the order of mb, whose b holds TEXT and a NULL beside its
// INTEGERs.
var coveringScanSetup = []string{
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
		"SELECT count(DISTINCT a) FROM t",
		"SELECT b FROM m",
		"SELECT count(DISTINCT c) FROM t",
		"SELECT group_concat(DISTINCT c) FROM t",
		"SELECT count(DISTINCT b) FROM m",
		"SELECT group_concat(DISTINCT b) FROM m",
		"SELECT c FROM t ORDER BY c LIMIT 5 OFFSET 777",
		"SELECT rowid, c FROM t ORDER BY c DESC LIMIT 5 OFFSET 777",
		"SELECT b FROM m ORDER BY b DESC LIMIT 5",
		"SELECT count(DISTINCT c COLLATE NOCASE) FROM t",
	}
	if _, declined, _ := compareWithC(t, "covering-scan", coveringScanSetup, plans); declined != 0 {
		t.Errorf("%d statements declined where C answers", declined)
	}
	plansMatchC(t, coveringScanSetup, plans)
}

// TestCoveringScanOpenGaps pins the plans that still differ from C SQLite's
// "SCAN t USING COVERING INDEX ...": where nothing reads the rows in order
// the table's own scan is faster, so the table is scanned and the plan says
// so. The answers match.
func TestCoveringScanOpenGaps(t *testing.T) {
	gaps := map[string]string{
		"SELECT count(b) FROM t":        "0:SCAN t",
		"SELECT count(*) FROM t":        "0:SCAN t",
		"SELECT sum(DISTINCT b) FROM t": "0:USE TEMP B-TREE FOR sum(DISTINCT) | 0:SCAN t",
	}
	var plans []string
	for q := range gaps {
		plans = append(plans, q)
	}
	if _, declined, _ := compareWithC(t, "covering-scan-gaps", coveringScanSetup, plans); declined != 0 {
		t.Errorf("%d statements declined where C answers", declined)
	}
	got := explainPlans(t, "sqlite", coveringScanSetup, plans)
	for i, q := range plans {
		if got[i] != gaps[q] {
			t.Errorf("EXPLAIN QUERY PLAN %s: %s, want %s", q, got[i], gaps[q])
		}
	}
}
