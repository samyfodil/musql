package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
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
	// musql prints no USE TEMP B-TREE line, here as for any GROUP BY.
	queries = append(queries, "SELECT b, count(*) FROM t WHERE b = 2 OR c = 'c3' GROUP BY b")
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

	explain := func(drv string) []string {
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
	want, got := explain("sqlite3"), explain("sqlite")
	for i, q := range plans {
		if got[i] != want[i] {
			t.Errorf("EXPLAIN QUERY PLAN %s:\n  cgo:   %s\n  musql: %s", q, want[i], got[i])
		}
	}
}
