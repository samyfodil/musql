package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestOrSeeksAnswerAsTheScan: an OR the planner serves through an index --
// the comparison whereCombineDisjuncts makes of "b=2 OR b>2", the IN of
// "b=2 OR b=3", and a MULTI-INDEX OR union of one seek per disjunct -- seeks
// rather than scans (#610), prints C SQLite's plan, and answers as the same
// SQL with no seek, over segments, the log and a transaction's own rows.
func TestOrSeeksAnswerAsTheScan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "or.musq")
	stmts := []string{
		`CREATE TABLE t(a INTEGER, b INTEGER, c TEXT, d REAL, e)`,
		`CREATE INDEX tb ON t(b)`,
		`CREATE INDEX tc ON t(c)`,
		`CREATE INDEX td ON t(d)`,
	}
	for i := 0; i < 2000; i++ {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO t VALUES(%d, %d, 'c%d', %d.5, %d)`, i, i%50, i%40, i%30, i%7))
	}
	stmts = append(stmts, `INSERT INTO t VALUES(-1, NULL, NULL, 7.5, NULL)`, `INSERT INTO t VALUES(-2, 2.5, 'x', 2, '2')`,
		`CREATE TABLE u(a INTEGER, b INTEGER, c TEXT)`,
		`CREATE INDEX uba ON u(b, a DESC)`,
		`CREATE INDEX ucb ON u(c, b)`,
		`INSERT INTO u SELECT a, b, c FROM t`,
		`CREATE TABLE v(a INTEGER, b INTEGER, c TEXT)`,
		`CREATE INDEX vb ON v(b)`,
		`CREATE INDEX vc ON v(c)`,
		`INSERT INTO v SELECT a, b, c FROM t WHERE a >= 0`)
	buildDB(t, path, stmts...)
	execDB(t, path, `VACUUM`)

	seek := func(plan ...string) []string { return plan }
	multi := func(subs ...string) []string {
		out := []string{"0:MULTI-INDEX OR"}
		for i, s := range subs {
			out = append(out, fmt.Sprintf("1:INDEX %d", i+1), fmt.Sprintf("%d:%s", 2*i+2, s))
		}
		return out
	}
	cases := []struct {
		sql    string
		plan   []string
		served bool // a MULTI-INDEX OR union the segments answer
	}{
		{`SELECT a FROM t WHERE b = 2 OR b > 2`, seek("0:SEARCH t USING INDEX tb (b>?)"), false},
		{`SELECT a FROM t WHERE b = 2.5 OR b > 2.5`, seek("0:SEARCH t USING INDEX tb (b>?)"), false},
		{`SELECT a FROM t WHERE b < 7 OR b = 7`, seek("0:SEARCH t USING INDEX tb (b<?)"), false},
		{`SELECT a FROM t WHERE b <= 3 OR b < 3`, seek("0:SEARCH t USING INDEX tb (b<?)"), false},
		{`SELECT a FROM t WHERE b >= 48 OR b = 48`, seek("0:SEARCH t USING INDEX tb (b>?)"), false},
		{`SELECT a FROM t WHERE (b = 2 AND a > 100) OR (a < 50 AND b > 2)`, seek("0:SEARCH t USING INDEX tb (b>?)"), false},
		{`SELECT a FROM t WHERE b = 2 OR b = 3`, seek("0:SEARCH t USING INDEX tb (b=?)"), false},
		{`SELECT a FROM t WHERE rowid = 1 OR rowid = 3`, seek("0:SEARCH t USING INTEGER PRIMARY KEY (rowid=?)"), false},
		{`SELECT a FROM t WHERE b = 2 OR c = 'c3'`, multi("SEARCH t USING INDEX tb (b=?)", "SEARCH t USING INDEX tc (c=?)"), true},
		{`SELECT a FROM t WHERE c = 'c3' OR b = 2`, multi("SEARCH t USING INDEX tc (c=?)", "SEARCH t USING INDEX tb (b=?)"), true},
		{`SELECT a FROM t WHERE b = 2 OR c = 'x' OR d = 1.5`, multi("SEARCH t USING INDEX tb (b=?)", "SEARCH t USING INDEX tc (c=?)", "SEARCH t USING INDEX td (d=?)"), true},
		{`SELECT a FROM t WHERE b IN (1, 2) OR c = 'c3'`, multi("SEARCH t USING INDEX tb (b=?)", "SEARCH t USING INDEX tc (c=?)"), true},
		{`SELECT a FROM t WHERE d > 28 OR c = 'c3'`, multi("SEARCH t USING INDEX td (d>?)", "SEARCH t USING INDEX tc (c=?)"), true},
		{`SELECT a FROM t WHERE rowid = 3 OR b = 2`, multi("SEARCH t USING INTEGER PRIMARY KEY (rowid=?)", "SEARCH t USING INDEX tb (b=?)"), true},
		{`SELECT a FROM t WHERE e = 3 AND (b = 2 OR c = 'c3')`, multi("SEARCH t USING INDEX tb (b=?)", "SEARCH t USING INDEX tc (c=?)"), true},
		{`SELECT a, c FROM t WHERE b = 2 OR c = 'c3' ORDER BY a DESC`, nil, true},
		{`SELECT a FROM t WHERE (b = 2 AND a > 100) OR c = 'c3'`, nil, true},
		{`SELECT a FROM t WHERE (b = 2 AND a > 100) OR d = 2.5`, nil, true},
		{`SELECT a FROM t WHERE d > 28 OR b = 2 OR c = 'c3'`, nil, true},
		{`SELECT a FROM t WHERE b = 2 OR c = 'c3' OR b = 3`, nil, true},
		{`SELECT a FROM t WHERE b = '2' OR c = 'c3'`, nil, true},
		{`SELECT a FROM t WHERE d >= 28.5 OR 2 = b`, nil, true},
		{`SELECT a FROM t WHERE 28 < d OR c = 'x'`, nil, true},
		{`SELECT a FROM v WHERE c = 'c3' OR b > 46`, nil, true},
		{`SELECT a FROM u WHERE b = 2 OR c = 'c3'`, multi("SEARCH u USING INDEX uba (b=?)", "SEARCH u USING INDEX ucb (c=?)"), true},
		{`SELECT a FROM u WHERE c = 'c3' OR b > 47`, nil, false},
		// A count reads the union only where it is narrow, as it would one seek.
		{`SELECT count(*) FROM t WHERE b = 2 OR c = 'c3'`, multi("SEARCH t USING INDEX tb (b=?)", "SEARCH t USING INDEX tc (c=?)"), false},
		{`SELECT count(*), sum(a) FROM t WHERE c = 'x' OR b = 2.5`, multi("SEARCH t USING INDEX tc (c=?)", "SEARCH t USING INDEX tb (b=?)"), true},
		{`SELECT group_concat(a) FROM t WHERE c = 'c3' OR d > 28 OR b = 2`, nil, true},
		{`SELECT group_concat(a) FROM u WHERE b = 2 OR c = 'c3'`, nil, true},
		{`SELECT b, count(*), group_concat(a) FROM t WHERE b = 2 OR c = 'c3' GROUP BY b`, nil, true},
	}
	check := func(stage string, query func(string, []Value) ([]string, [][]Value, error)) {
		t.Helper()
		for _, tc := range cases {
			if tc.plan != nil {
				_, rows, err := query("EXPLAIN QUERY PLAN "+tc.sql, nil)
				if err != nil {
					t.Fatalf("%s %s: %v", stage, tc.sql, err)
				}
				pos := map[int64]int{}
				var got []string
				for _, r := range rows {
					pos[r[0].I] = len(got) + 1
					got = append(got, fmt.Sprintf("%d:%s", pos[r[1].I], r[3].S))
				}
				if strings.Join(got, " | ") != strings.Join(tc.plan, " | ") {
					t.Errorf("%s %s:\n plan %q\n want %q", stage, tc.sql, got, tc.plan)
				}
			}
			before := multiOrSeeksServed.Load()
			_, got, err := query(tc.sql, nil)
			if err != nil {
				t.Fatalf("%s %s: %v", stage, tc.sql, err)
			}
			if served := multiOrSeeksServed.Load() != before; served != tc.served {
				t.Errorf("%s %s: union of seeks served = %v", stage, tc.sql, served)
			}
			indexSeeksOffForTest = true
			_, want, err := query(tc.sql+" /* no seek */", nil)
			indexSeeksOffForTest = false
			if err != nil {
				t.Fatalf("%s %s with no seek: %v", stage, tc.sql, err)
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s %s:\n seek %.300v\n scan %.300v", stage, tc.sql, got, want)
			}
		}
	}

	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	check("segments", n.Query)
	n.Discard()

	execDB(t, path,
		`INSERT INTO t VALUES(5000, 2, 'c3', 0.5, 3)`,
		`UPDATE t SET b = 3 WHERE a = 2`,
		`UPDATE t SET c = 'x' WHERE a = 41`,
		`DELETE FROM t WHERE a = 43`,
		`UPDATE t SET d = 0.25 WHERE a = 10`)
	n, err = OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	check("log", n.Query)
	n.Discard()

	n, err = OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	for _, s := range []string{
		`BEGIN`,
		`INSERT INTO t VALUES(5001, 2, 'c9', 7.5, 3)`,
		`UPDATE t SET c = 'c3' WHERE a = 7`,
		`DELETE FROM t WHERE a = 52`,
	} {
		if err := n.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	check("transaction", n.Query)
}
