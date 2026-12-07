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

// TestOrUnionCountAnswersAsTheScan: count(*) over a MULTI-INDEX OR whose WHERE
// is that OR alone, each disjunct its sub-scan's seek, counts the union from
// the compared columns (OpSegUnionCount) and answers as the same SQL with no
// seek -- duplicates across disjuncts, NULLs, mixed classes, a collation, a
// range -- over segments, the log and a transaction's own rows. Any other
// WHERE is left to the loop.
func TestOrUnionCountAnswersAsTheScan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orcount.musq")
	buildDB(t, path,
		`CREATE TABLE t(a INTEGER, b INTEGER, c TEXT, d REAL, e, f TEXT COLLATE NOCASE)`,
		`CREATE INDEX tb ON t(b)`,
		`CREATE INDEX tc ON t(c)`,
		`CREATE INDEX td ON t(d)`,
		`CREATE INDEX te ON t(e)`,
		`CREATE INDEX tf ON t(f)`,
		`WITH RECURSIVE s(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM s WHERE i < 19999)
		 INSERT INTO t SELECT i, i % 1000, 'c' || (i % 2000), (i % 1500) + 0.5,
		   CASE i % 2 WHEN 0 THEN i % 700 ELSE (i % 700) + 0.5 END,
		   CASE i % 2 WHEN 0 THEN 'F' || (i % 900) ELSE 'f' || (i % 900) END FROM s`,
		`INSERT INTO t VALUES(-1, NULL, NULL, 3.5, 7, NULL)`,
		`INSERT INTO t VALUES(-2, 2, NULL, 1.5, 2.5, 'F7 ')`,
		`INSERT INTO t VALUES(-3, NULL, 'c3', 1499.5, 5, NULL)`)
	execDB(t, path, `VACUUM`)

	cases := []struct {
		sql    string
		args   []Value
		served bool // OpSegUnionCount answers, with the JIT on
	}{
		{`SELECT count(*) FROM t WHERE b = 2 OR c = 'c3'`, nil, true},
		{`SELECT count(*) FROM t WHERE c = 'c3' OR b = 2`, nil, true},
		{`SELECT count(*) FROM t WHERE b = 2 OR c = 'c2'`, nil, true},
		{`SELECT count(*) FROM t WHERE b = 2 OR c = 'c3' OR d = 1.5`, nil, true},
		{`SELECT count(*) FROM t WHERE b = 7 OR c = 'c1007' OR c = 'c7'`, nil, true},
		{`SELECT count(*) FROM t WHERE d > 1498 OR c = 'c3'`, nil, true},
		{`SELECT count(*) FROM t WHERE d < 1.0 OR b = 5`, nil, true},
		{`SELECT count(*) FROM t WHERE d >= 1499.5 OR d <= 1.5`, nil, true},
		{`SELECT count(*) FROM t WHERE e = 5 OR b = 2`, nil, true},
		{`SELECT count(*) FROM t WHERE e = '5' OR b = 2`, nil, true},
		{`SELECT count(*) FROM t WHERE e = 5.5 OR b = 2`, nil, true},
		{`SELECT count(*) FROM t WHERE e = 5.0 OR c = 'c9'`, nil, true},
		{`SELECT count(*) FROM t WHERE f = 'f7' OR b = 2`, nil, true},
		{`SELECT count(*) FROM t WHERE b = '2' OR c = 'c3'`, nil, true},
		{`SELECT count(*) FROM t WHERE 2 = b OR 'c3' = c`, nil, true},
		{`SELECT count(*) FROM t WHERE b = 999 OR c = 'nope'`, nil, true},
		{`SELECT count(*) + 1 FROM t WHERE b = 2 OR c = 'c3'`, nil, true},
		{`SELECT count(*) FROM t WHERE b = ?1 OR c = ?2`, []Value{{Typ: Int, I: 4}, {Typ: Text, S: []byte("c4")}}, true},
		{`SELECT count(*) FROM t WHERE b = ?1 OR c = ?2`, []Value{{Typ: Null}, {Typ: Text, S: []byte("c4")}}, false},
		{`SELECT count(*) FROM t WHERE (b = 2 AND a > 100) OR c = 'c3'`, nil, false},
		{`SELECT count(*) FROM t WHERE a > 5 AND (b = 2 OR c = 'c3')`, nil, false},
		{`SELECT count(*) FROM t WHERE b IN (1, 2) OR c = 'c3'`, nil, true},
		{`SELECT count(*) FROM t WHERE b IN (1, 2, NULL) OR c = 'c3'`, nil, true},
		{`SELECT count(*) FROM t WHERE c IN ('c3', 'c1003', 'c5') OR b = 2`, nil, true},
		{`SELECT count(*) FROM t WHERE f IN ('F7', 'x') OR b = 2`, nil, true},
		{`SELECT count(*) FROM t WHERE b IN ('2', 3.0) OR c = 'c9'`, nil, true},
		{`SELECT count(*) FROM t WHERE b NOT IN (1, 2) OR c = 'c3'`, nil, false},
		{`SELECT count(*) FROM t WHERE rowid = 3 OR b = 2`, nil, false},
		{`SELECT count(c) FROM t WHERE b = 2 OR c = 'c3'`, nil, true},
		{`SELECT count(b) FROM t WHERE b = 2 OR c = 'c3'`, nil, true},
		{`SELECT count(f) FROM t WHERE b = 2 OR d > 1498`, nil, true},
		{`SELECT count(a) + count(a) FROM t WHERE b = 2 OR c = 'c3'`, nil, false},
		{`SELECT count(DISTINCT b) FROM t WHERE b = 2 OR c = 'c3'`, nil, false},
		{`SELECT count(b + 1) FROM t WHERE b = 2 OR c = 'c3'`, nil, false},
		{`SELECT count(*) FILTER (WHERE a > 3) FROM t WHERE b = 2 OR c = 'c3'`, nil, false},
		{`SELECT count(*), sum(a) FROM t WHERE b = 2 OR c = 'c3'`, nil, false},
	}
	check := func(stage string, query func(string, []Value) ([]string, [][]Value, error)) {
		t.Helper()
		for _, tc := range cases {
			before := segUnionCountsServed.Load()
			_, got, err := query(tc.sql, tc.args)
			if err != nil {
				t.Fatalf("%s %s: %v", stage, tc.sql, err)
			}
			if served := segUnionCountsServed.Load() != before; served != (tc.served && jitEnabled) {
				t.Errorf("%s %s %v: union count served = %v", stage, tc.sql, tc.args, served)
			}
			indexSeeksOffForTest = true
			_, want, err := query(tc.sql+" /* no seek */", tc.args)
			indexSeeksOffForTest = false
			if err != nil {
				t.Fatalf("%s %s with no seek: %v", stage, tc.sql, err)
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s %s %v:\n seek %v\n scan %v", stage, tc.sql, tc.args, got, want)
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
		`INSERT INTO t VALUES(50000, 2, 'c3', 0.5, 5, 'f7')`,
		`UPDATE t SET b = 3 WHERE a = 2`,
		`UPDATE t SET c = 'x' WHERE a = 3`,
		`UPDATE t SET d = 1499.25, e = 5 WHERE a = 1499`,
		`DELETE FROM t WHERE a IN (1002, 2003)`)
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
		`INSERT INTO t VALUES(50001, 2, 'c9', 7.5, 5, NULL)`,
		`UPDATE t SET c = 'c3' WHERE a = 7`,
		`UPDATE t SET b = NULL WHERE a = 4002`,
		`DELETE FROM t WHERE a = 6002`,
	} {
		if err := n.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	check("transaction", n.Query)

	// A TEXT the range seek keeps for the loop to test is no value its numeric
	// bounds settle: the loop counts it, as TEXT sorts above every number.
	if err := n.Exec(`UPDATE t SET d = 'abc' WHERE a = 1497`); err != nil {
		t.Fatal(err)
	}
	cases = cases[:0]
	cases = append(cases, struct {
		sql    string
		args   []Value
		served bool
	}{`SELECT count(*) FROM t WHERE d > 1497 OR c = 'c3'`, nil, false})
	check("text in a range", n.Query)
}
