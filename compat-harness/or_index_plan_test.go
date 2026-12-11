package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// orIndexWheres are one-table ORs C SQLite answers through an index (#610):
// two comparisons whereCombineDisjuncts folds into one range, equalities on
// one column it turns into an IN, and disjuncts on different columns it runs
// as a MULTI-INDEX OR of one sub-scan each. plan says EXPLAIN QUERY PLAN
// matches C's too: musql declines the plan of a sub-scan it cannot seek the
// same way (an IS NULL, a rowid range), as it scans there.
var orIndexWheres = []struct {
	where string
	plan  bool
}{
	{"b = 2 OR b > 2", true},
	{"b = 2.5 OR b > 2.5", true},
	{"b < 2 OR b = 2", true},
	{"b <= 2 OR b < 2", true},
	{"b >= 12 OR b = 12", true},
	{"b = 2 OR b <= 2", true},
	{"b < 5 OR b < 5", true},
	{"2 = b OR b > 2", true},
	{"2 > b OR b = 2", true},
	{"b = '2' OR b > '2'", true},
	{"d = 1.5 OR d > 1.5", true},
	{"c = 'c3' OR c > 'c3'", true},
	{"e = 3 OR e < 3", true},
	{"b = 2 OR b = 3", true},
	{"b = 2 OR b = 3 OR b = 11", true},
	{"c = 'c3' OR c = 'x'", true},
	{"rowid = 1 OR rowid = 3", true},
	{"b = 2 OR c = 'c3'", true},
	{"c = 'x' OR b = 2", true},
	{"b = 2 OR c = 'x' OR d = 1.5", true},
	{"b < 2 OR b > 11", true},
	{"b = 2 OR c > 'c8'", true},
	{"d > 5 OR c = 'c3'", true},
	{"b IN (1, 2) OR c = 'x'", true},
	{"rowid = 3 OR b = 2", true},
	{"rowid IN (3, 4) OR c = 'x'", true},
	{"(b = 2 AND a > 100) OR c = 'x'", true},
	{"a > 50 AND (b = 2 OR c = 'c3')", true},
	{"b = 2 OR e = 3", true},
	{"b BETWEEN 1 AND 3 OR c = 'x'", true},
	{"b = 2 OR c = 'x' AND d = 1.5", true},
	{"b = 2 OR c = 'x' OR b > 11", true},
	{"b = 2 OR a = 1", true},
	{"b = '2' OR c = 'c3'", true},
	{"d = 2 OR c = 'x'", true},
	{"b = NULL OR c = 'x'", true},
	{"b = 2.5 OR b > 2.50", true},
	{"d = 1.50 OR d > 1.5", true},
	{"b = 2 OR b = 2", true},
	{"(b = 2 AND a > 100) OR b > 2", true},
	{"(a > 100 AND b = 2) OR (b > 2 AND a < 50)", true},
	{"(b = 2 AND c = 'x') OR (c = 'x' AND b > 2)", true},
	{"b IS NULL OR c = 'x'", false},
	{"rowid = 3 OR rowid > 290", false},
}

// TestOrIndexPlansMatchC: an OR C SQLite seeks an index for -- through a
// combined range, an IN, or a MULTI-INDEX OR -- returns C's rows in C's order
// and, for a plain SELECT, prints C's EXPLAIN QUERY PLAN, over INTEGER, REAL,
// TEXT and typeless columns, the rowid, NULLs and keys of another class.
func TestOrIndexPlansMatchC(t *testing.T) {
	setup := []string{
		"CREATE TABLE t(a INTEGER, b INTEGER, c TEXT, d REAL, e)",
		"CREATE INDEX tb ON t(b)",
		"CREATE INDEX tc ON t(c)",
		"CREATE INDEX td ON t(d)",
		"CREATE INDEX teb ON t(e, b)",
		"WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM r WHERE x<300) " +
			"INSERT INTO t SELECT x, x%13, 'c'||(x%11), (x%7)+0.5, x%5 FROM r",
		"INSERT INTO t VALUES(1000, NULL, NULL, NULL, NULL), (1001, 2.5, 'x', 2, '3'), (1002, '2', 'X', 1.5, 3.0), " +
			"(1003, 2, 'x', 1, x'33'), (1004, 3, 'c3', 2.5, 'x')",
	}
	var queries, plans []string
	for _, w := range orIndexWheres {
		for _, q := range []string{
			"SELECT a FROM t WHERE " + w.where,
			"SELECT * FROM t WHERE " + w.where,
		} {
			queries = append(queries, q)
			if w.plan {
				plans = append(plans, q)
			}
		}
		queries = append(queries,
			"SELECT a, b FROM t WHERE "+w.where+" ORDER BY a DESC",
			"SELECT count(*), sum(a) FROM t WHERE "+w.where)
	}
	// An aggregate over a MULTI-INDEX OR seeks it too, group_concat seeing
	// the sub-scans' order.
	for _, q := range []string{
		"SELECT count(*) FROM t WHERE b = 2 OR c = 'c3'",
		"SELECT count(*), sum(a) FROM t WHERE b = 2 OR c = 'x' OR d = 1.5",
		"SELECT count(*) FROM t WHERE d > 5 OR c = 'c3'",
		"SELECT group_concat(a) FROM t WHERE b = 2 OR c = 'c3'",
		"SELECT group_concat(a) FROM t WHERE c = 'c3' OR b > 11",
	} {
		queries = append(queries, q)
		plans = append(plans, q)
	}
	q := "SELECT b, count(*) FROM t WHERE b = 2 OR c = 'c3' GROUP BY b"
	queries = append(queries, q)
	plans = append(plans, q)
	if _, declined, _ := compareWithC(t, "or-index", setup, queries); declined != 0 {
		t.Errorf("%d statements declined where C answers", declined)
	}
	descSetup := []string{
		"CREATE TABLE u(a INTEGER, b INTEGER, c TEXT)",
		"CREATE INDEX ub ON u(b DESC)",
		"CREATE INDEX uc ON u(c DESC, b)",
		"WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM r WHERE x<200) " +
			"INSERT INTO u SELECT x, x%9, 'c'||(x%7) FROM r",
	}
	descQueries := []string{
		"SELECT a FROM u WHERE b = 2 OR c = 'c3'",
		"SELECT a FROM u WHERE b > 6 OR c = 'c3'",
		"SELECT a FROM u WHERE b = 2 OR b > 6",
		"SELECT a FROM u WHERE c > 'c4' OR b = 1",
	}
	if _, declined, _ := compareWithC(t, "or-index-desc", descSetup, descQueries); declined != 0 {
		t.Errorf("%d statements declined where C answers", declined)
	}

	plansMatchC(t, setup, plans)
}

// TestOrIndexCountsMatchC: count(*) and other aggregates over a MULTI-INDEX
// OR, which musql answers from the compared columns where the WHERE is the OR
// and comparisons beside it, answer as C SQLite and print its plan: two and
// three disjuncts, ranges, IN lists, duplicates across disjuncts, NULLs, keys
// of another class, columns mixing classes, empty results, and the WHERE and
// aggregate shapes left to the loop.
func TestOrIndexCountsMatchC(t *testing.T) {
	setup := []string{
		"CREATE TABLE t(a INTEGER, b INTEGER, c TEXT, d REAL, e, f TEXT COLLATE NOCASE, g)",
		"CREATE INDEX tb ON t(b)",
		"CREATE INDEX tc ON t(c)",
		"CREATE INDEX td ON t(d)",
		"CREATE INDEX te ON t(e)",
		"CREATE INDEX tf ON t(f)",
		"CREATE INDEX tg ON t(g)",
		"WITH RECURSIVE r(x) AS (SELECT 0 UNION ALL SELECT x+1 FROM r WHERE x<19999) " +
			"INSERT INTO t SELECT x, CASE WHEN x%10=3 THEN NULL ELSE x%1000 END, 'c'||(x%2000), (x%1500)+0.5, " +
			"CASE x%2 WHEN 0 THEN x%700 ELSE (x%700)+0.5 END, CASE x%2 WHEN 0 THEN 'F'||(x%900) ELSE 'f'||(x%900) END, " +
			"CASE x%3 WHEN 0 THEN x%300 WHEN 1 THEN (x%300)+0.5 ELSE 'g'||(x%300) END FROM r",
		"INSERT INTO t VALUES(-1, NULL, NULL, 3.5, 7, NULL, NULL), (-2, 2, NULL, 1.5, 2.5, 'F7 ', 9007199254740993), " +
			"(-3, NULL, 'c3', 1499.5, 5, NULL, 9007199254740992), (-4, '2', 'C3', 2, 5, 'f7', x'01'), (-5, 'x', 'c3 ', 1.5, 6, 'F7', '5')",
	}
	var queries []string
	for _, w := range []string{
		"b = 2 OR c = 'c3'",
		"c = 'c3' OR b = 2",
		"b = 2 OR c = 'c2'",
		"b = 2 OR c = 'c3' OR d = 1.5",
		"b = 7 OR c = 'c1007' OR c = 'c7'",
		"d > 1498 OR c = 'c3'",
		"d < 1.0 OR b = 5",
		"d >= 1499.5 OR d <= 1.5",
		"c = 'c3' OR b > 995",
		"e = 5 OR b = 2",
		"e = '5' OR b = 2",
		"e = 5.5 OR c = 'c9'",
		"f = 'f7' OR b = 2",
		"b = '2' OR c = 'c3'",
		"2 = b OR 'c3' = c",
		"b = 999 OR c = 'nope'",
		"b IN (1, 2) OR c = 'c3'",
		"b IN (1, 2, NULL) OR c = 'c3'",
		"c IN ('c3', 'c1003', 'c5') OR b = 2",
		"f IN ('F7', 'x') OR b = 2",
		"b IN ('2', 3.0) OR c = 'c9'",
		"b NOT IN (1, 2) OR c = 'c3'",
		"(b = 2 AND a > 100) OR c = 'c3'",
		"a > 5 AND (b = 2 OR c = 'c3')",
		"rowid = 3 OR b = 2",
		"b = NULL OR c = 'c3'",
		"(b = 2 OR c = 'c3') AND a < 10000",
		"a IN (7, 1007, 2, NULL) AND (b = 7 OR c = 'c7' OR c = 'c2')",
		"a = '7' AND (b = 7 OR c = 'c7')",
		"a > 1000000 AND (b = 2 OR c = 'c3')",
		"d >= 7.5 AND a < 1000 AND (b = 7 OR c = 'c7')",
		"b > 997 OR c = 'c3'",
		"b < 1 OR c = 'c3'",
		"e > 699 OR c = 'c3'",
		"g = 5 OR c = 'c3'",
		"g = 5.5 OR b = 2",
		"g > 299 OR c = 'c3'",
		"g < 1 OR b = 2",
		"g = 'g5' OR b = 999",
		"g = '5' OR b = 999",
		"g = 9007199254740993 OR c = 'c4'",
		"g >= 9007199254740993 OR c = 'c4'",
	} {
		queries = append(queries, "SELECT count(*) FROM t WHERE "+w)
	}
	// Other aggregates over the OR, which musql steps from the union's rows.
	queries = append(queries,
		"SELECT sum(a) FROM t WHERE b = 2 OR c = 'c3'",
		"SELECT sum(a), min(c), max(d), avg(e), total(a) FROM t WHERE b = 7 OR c = 'c7' OR d > 1498",
		"SELECT min(f), max(f), count(f) FROM t WHERE f = 'f7' OR b = 2",
		"SELECT sum(g), min(g), max(g) FROM t WHERE g = 5 OR b = 2",
		"SELECT sum(e), min(e), max(e) FROM t WHERE e = 5 OR b = 2",
		"SELECT sum(a), count(*), max(c) FROM t WHERE b = 999 OR c = 'nope'",
		"SELECT max(b), min(b), sum(b) FROM t WHERE b > 997 OR c = 'c3'",
		"SELECT sum(a), max(a) FROM t WHERE a > 5 AND (b = 2 OR c = 'c3')",
		"SELECT sum(d), min(d) FROM t WHERE d < 2.0 OR b = 2",
		// DISTINCT aggregates, which C plans with WHERE_WANT_DISTINCT.
		"SELECT count(DISTINCT b) FROM t WHERE b = 2 OR c = 'c3'",
		"SELECT count(DISTINCT c), sum(DISTINCT b) FROM t WHERE b = 2 OR c = 'c3'",
		"SELECT sum(DISTINCT e), count(DISTINCT g) FROM t WHERE e = 5 OR g > 299",
		"SELECT count(DISTINCT b), count(*) FROM t WHERE b > 997 OR c = 'c3'",
		"SELECT total(DISTINCT d), avg(DISTINCT d) FROM t WHERE d < 2.0 OR b = 2",
		"SELECT group_concat(DISTINCT c) FROM t WHERE b = 7 OR c = 'c7'")
	plans := slices.Clone(queries)
	queries = append(queries,
		"SELECT count(*) + 1 FROM t WHERE b = 2 OR c = 'c3'",
		"SELECT count(c) FROM t WHERE b = 2 OR c = 'c3'",
		"SELECT count(b) FROM t WHERE b = 2 OR c = 'c3'",
		"SELECT count(f) FROM t WHERE b IN (2, 7) OR d > 1498",
		"SELECT count(*), sum(a) FROM t WHERE b = 2 OR c = 'c3'",
		"SELECT sum(a + 1), group_concat(a) FROM t WHERE b = 2 OR c = 'c3'",
		"SELECT sum(a) FILTER (WHERE a > 3) FROM t WHERE b = 2 OR c = 'c3'")
	if _, declined, _ := compareWithC(t, "or-index-count", setup, queries); declined != 0 {
		t.Errorf("%d statements declined where C answers", declined)
	}
	plansMatchC(t, setup, plans)
}

// plansMatchC checks each of plans prints C SQLite's EXPLAIN QUERY PLAN over
// setup.
func plansMatchC(t *testing.T, setup, plans []string) {
	t.Helper()
	want, got := explainPlans(t, "sqlite3", setup, plans), explainPlans(t, "sqlite", setup, plans)
	for i, q := range plans {
		if got[i] != want[i] {
			t.Errorf("EXPLAIN QUERY PLAN %s:\n  cgo:   %s\n  musql: %s", q, want[i], got[i])
		}
	}
}

func explainPlans(t *testing.T, drv string, setup, plans []string) []string {
	db, err := sql.Open(drv, filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, s := range setup {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s %s: %v", drv, s, err)
		}
	}
	var out []string
	for _, q := range plans {
		rows, err := db.Query("EXPLAIN QUERY PLAN " + q)
		if err != nil {
			out = append(out, "error: "+err.Error())
			continue
		}
		// ids differ (C's are addresses), so a line names its parent by position.
		pos := map[int]int{}
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			pos[id] = len(lines) + 1
			lines = append(lines, fmt.Sprintf("%d:%s", pos[parent], detail))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		out = append(out, strings.Join(lines, " | "))
	}
	return out
}
