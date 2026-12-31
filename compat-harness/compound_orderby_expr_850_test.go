package compat

import (
	"strings"
	"testing"
)

// A compound's ORDER BY expression is resolved in each arm from the left and
// matched against that arm's result expressions by resolved column, not by
// spelling (resolveOrderByTermToExprList), so "v+1" matches "u.v+1" (issue
// #850).
func TestCompoundOrderByExpr850(t *testing.T) {
	t.Setenv("COMPAT_ERRTEXT", "1")
	setup := []string{
		"CREATE TABLE u(v, w TEXT)",
		"INSERT INTO u VALUES(3,'b'),(1,'A'),(7,'c')",
		"CREATE TABLE s(v, x)",
		"INSERT INTO s VALUES(2,10),(5,20)",
		"CREATE TABLE p(a INTEGER PRIMARY KEY, b)",
		"INSERT INTO p VALUES(4,'x'),(6,'y')",
	}
	for _, q := range []string{
		// The issue, and each operator.
		"SELECT u.v+1 FROM u UNION SELECT 5 ORDER BY v+1",
		"SELECT u.v+1 FROM u UNION ALL SELECT 5 ORDER BY v+1",
		"SELECT u.v+1 FROM u INTERSECT SELECT 4 ORDER BY v+1",
		"SELECT v*2 FROM u INTERSECT SELECT u.v*2 FROM u ORDER BY u.v*2 DESC",
		"SELECT u.v+1 FROM u EXCEPT SELECT 4 ORDER BY v+1 DESC",
		"SELECT v+1 FROM u UNION SELECT 5 ORDER BY u.v+1",
		// Only the second arm holds the term.
		"SELECT 5 UNION SELECT s.v*10 FROM s ORDER BY v*10",
		"SELECT 0, 5 UNION ALL SELECT x, s.v*10 FROM s ORDER BY v*10 DESC",
		// The leftmost arm decides the position, though a later arm spells it.
		"SELECT u.v+1, 0 FROM u UNION ALL SELECT 0, v+1 FROM u ORDER BY v+1, 2",
		"SELECT CASE WHEN v>2 THEN 1 END, u.v+1 FROM u UNION ALL SELECT 0, 0 ORDER BY v+1",
		// DESC and COLLATE on the term, COLLATE on the result.
		"SELECT u.w||'' FROM u UNION SELECT 'B' ORDER BY w||'' COLLATE nocase",
		"SELECT u.w||'' FROM u UNION ALL SELECT 'B' ORDER BY w||'' COLLATE nocase DESC",
		"SELECT (u.w||'') COLLATE nocase FROM u UNION ALL SELECT 'B' ORDER BY w||''",
		"SELECT u.w COLLATE nocase FROM u UNION ALL SELECT 'B' ORDER BY w",
		// Joins and aliases.
		"SELECT a.v+s.x FROM u AS a JOIN s ON a.v<s.v UNION ALL SELECT 0 ORDER BY a.v+x",
		"SELECT a.v+1 FROM u a UNION SELECT s.v+1 FROM s ORDER BY v+1",
		"SELECT d.v+1 FROM (SELECT v FROM u) d UNION SELECT 0 ORDER BY v+1",
		"SELECT u.v*s.x FROM u, s WHERE u.v=s.v-1 UNION SELECT 1 ORDER BY u.v*x",
		// The INTEGER PRIMARY KEY is the rowid.
		"SELECT p.a*2 FROM p UNION SELECT 1 ORDER BY rowid*2",
		"SELECT p.rowid*2 FROM p UNION SELECT 1 ORDER BY a*2",
		// Functions, aggregates, strings.
		"SELECT abs(u.v-5) FROM u UNION SELECT 9 ORDER BY abs(v-5)",
		"SELECT count(u.v) FROM u UNION SELECT 9 ORDER BY count(v)",
		"SELECT 'k' UNION ALL SELECT 'm' ORDER BY 'k'",
		"SELECT \"zz\"||u.w FROM u UNION SELECT 'q' ORDER BY \"zz\"||w",
		// No arm holds the term.
		"SELECT u.v+1 FROM u UNION SELECT 5 ORDER BY v+2",
		"SELECT u.v+1, u.w FROM u UNION SELECT 5, 'z' ORDER BY 2, v*1",
		"SELECT u.v FROM u UNION SELECT 5 ORDER BY 'x'",
		"SELECT v+1.0 FROM u UNION SELECT 5 ORDER BY v+1.00",
		"SELECT a.v+s.x FROM u AS a JOIN s ON a.v<s.v UNION ALL SELECT 0 ORDER BY v+x",
		"SELECT a.v+s.x FROM u AS a JOIN s ON a.v<s.v UNION ALL SELECT 0 ORDER BY u.v+x",
		"SELECT s.v+1 FROM s UNION SELECT u.v+2 FROM u ORDER BY x+1",
		// A result alias stands for its expression (lookupName, NC_UEList),
		// but only where the arm's FROM has no such name, and each arm takes
		// its own aliases.
		"SELECT v AS z, u.v+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1",
		"SELECT v AS z, v+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC",
		"SELECT v AS z, v+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 COLLATE nocase DESC",
		"SELECT v AS z, v+1 FROM u UNION SELECT 1, 2 ORDER BY \"z\"+1",
		"SELECT v+1 AS z FROM u UNION SELECT 5 ORDER BY z+1",
		"SELECT w AS v, v+1 FROM u UNION ALL SELECT 'q', 0 ORDER BY v+1",
		"SELECT w AS v, u.v+1 FROM u UNION ALL SELECT 'q', 0 ORDER BY v+1 DESC",
		"SELECT 5, 0 UNION SELECT v AS z, v+1 FROM u ORDER BY z+1",
		"SELECT 5 AS z, 0 UNION ALL SELECT v AS z, v+1 FROM u ORDER BY z+1",
		"SELECT 6 AS z, 7 UNION ALL SELECT v, v+1 FROM u ORDER BY z+1",
		"SELECT w AS z, w||'' FROM u UNION ALL SELECT 'B', 'B' ORDER BY z||'' COLLATE nocase",
		"SELECT count(v) AS z, count(v)+1 FROM u UNION SELECT 9, 9 ORDER BY z+1",
		"SELECT CASE WHEN v>1 THEN 1 END AS z, v+1 FROM u UNION SELECT 1, 2 ORDER BY z+1",
		"SELECT u.w AS v, u.w||'' FROM u, s WHERE u.v=s.v-1 UNION ALL SELECT 'q', 'r' ORDER BY v||''",
		// A bare name is an AS name or an expression: an implicit name is not
		// looked up as a name.
		"SELECT u.v FROM u, s WHERE u.v=s.v UNION SELECT 9 ORDER BY v",
		"SELECT v+1 FROM u UNION SELECT 2 ORDER BY \"v+1\"",
		// A FULL JOIN's unqualified USING column is a coalesce() of its
		// copies, a plain RIGHT JOIN's the right-hand table's.
		"SELECT v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY v+1",
		"SELECT v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY u.v+1",
		"SELECT u.v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY v+1",
		"SELECT u.v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY u.v+1",
		"SELECT v*1, w FROM u FULL JOIN s USING(v) UNION ALL SELECT 0, '' ORDER BY v*1 DESC",
		"SELECT v FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY u.v",
		"SELECT u.v FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY v",
		"SELECT v+1 FROM u RIGHT JOIN s USING(v) UNION SELECT 0 ORDER BY s.v+1",
		"SELECT v+1 FROM u RIGHT JOIN s USING(v) UNION SELECT 0 ORDER BY u.v+1",
		"SELECT s.v+1 FROM u RIGHT JOIN s USING(v) UNION SELECT 0 ORDER BY v+1",
		// likely() is not peeled off an unresolved term: it is compared as a
		// function.
		"SELECT likely(u.v+1) FROM u UNION SELECT 5 ORDER BY likely(v+1)",
		"SELECT unlikely(u.v+1) FROM u UNION SELECT 5 ORDER BY unlikely(v+1) DESC",
		"SELECT likelihood(u.v+1, 0.5) FROM u UNION SELECT 5 ORDER BY likelihood(v+1, 0.5)",
		"SELECT likelihood(u.v+1, 0.5) FROM u UNION SELECT 5 ORDER BY likelihood(v+1, 0.25)",
		"SELECT u.v+1 FROM u UNION SELECT 5 ORDER BY likely(v+1)",
		"SELECT likely(u.v+1) FROM u UNION SELECT 5 ORDER BY v+1",
		"SELECT u.v, 0 FROM u UNION SELECT 5, 1 ORDER BY likely(2)",
		"SELECT u.v FROM u UNION SELECT 5 ORDER BY likely(v)",
		"SELECT u.w FROM u UNION SELECT 'B' ORDER BY likely(w) COLLATE nocase",
		// CAST, comparisons, NOT, IS NULL, BETWEEN, IN lists and CASE compare
		// as C's nodes do: a negated BETWEEN or IN is a NOT over it.
		"SELECT CAST(u.v AS TEXT) FROM u UNION SELECT 'x' ORDER BY CAST(v AS TEXT)",
		"SELECT CAST(u.v AS text) FROM u UNION SELECT 'x' ORDER BY CAST(v AS TEXT)",
		"SELECT u.v>2 FROM u UNION SELECT 5 ORDER BY v>2",
		"SELECT u.v==3 FROM u UNION SELECT 5 ORDER BY v=3 DESC",
		"SELECT u.v<>3 FROM u UNION SELECT 5 ORDER BY v!=3",
		"SELECT u.v<3 FROM u UNION SELECT 5 ORDER BY v>3",
		"SELECT NOT u.v>3 FROM u UNION SELECT 5 ORDER BY NOT v>3",
		"SELECT NOT u.v BETWEEN 2 AND 5 FROM u UNION SELECT 5 ORDER BY v NOT BETWEEN 2 AND 5",
		"SELECT u.v BETWEEN 2 AND 5 FROM u UNION SELECT 5 ORDER BY v BETWEEN 2 AND 6",
		"SELECT u.v IN (1,3) FROM u UNION SELECT 5 ORDER BY v IN (1,3)",
		"SELECT u.v NOT IN (1,3) FROM u UNION SELECT 5 ORDER BY NOT v IN (1,3)",
		"SELECT u.v IN (1,3) FROM u UNION SELECT 5 ORDER BY v IN (1,3,4)",
		"SELECT u.v IS NULL, 1 FROM u UNION SELECT 5, 2 ORDER BY v ISNULL",
		"SELECT u.v NOTNULL FROM u UNION SELECT 5 ORDER BY v IS NOT NULL",
		"SELECT u.v NOTNULL FROM u UNION SELECT 5 ORDER BY NOT v ISNULL",
		"SELECT CASE u.v WHEN 1 THEN 'a' ELSE 'b' END FROM u UNION SELECT 'c' ORDER BY CASE v WHEN 1 THEN 'a' ELSE 'b' END",
		"SELECT CASE WHEN u.v>1 THEN 'a' END FROM u UNION SELECT 'c' ORDER BY CASE WHEN v>1 THEN 'a' ELSE NULL END",
		"SELECT CAST(u.v AS INT)+1 FROM u UNION SELECT 5 ORDER BY CAST(v AS INT)+1 DESC",
		"SELECT (u.v>1)+(u.v IN (3,7)) FROM u UNION SELECT 9 ORDER BY (v>1)+(v IN (3,7))",
		// A double-quoted name an arm does not hold is the string it spells.
		"SELECT 'x'||1 FROM p UNION SELECT w||1 FROM u ORDER BY \"w\"||1",
		"SELECT 'w'||1 FROM p UNION SELECT w||2 FROM u ORDER BY \"w\"||1",
		"SELECT \"q\"||1 FROM p UNION SELECT 'z' ORDER BY 'q'||1",
		"SELECT 'q'||1 FROM p UNION SELECT 'z' ORDER BY \"q\"||1 DESC",
		"SELECT \"b\"||1 FROM p UNION SELECT 'z' ORDER BY 'b'||1",
	} {
		differ(t, q, append(append([]string{}, setup...), q))
	}

	// A trigger's NEW and OLD rows resolve in the term (TK_TRIGGER), after
	// the arm's FROM; the INTEGER PRIMARY KEY is the rowid.
	for _, tc := range []struct{ event, body string }{
		{"UPDATE", "SELECT new.b+1, 0 FROM u UNION SELECT 0, 0 ORDER BY new.b+1"},
		{"UPDATE", "SELECT new.b+1, old.b+1 UNION SELECT 0, 9 ORDER BY old.b+1"},
		{"UPDATE", "SELECT new.b+1, old.b+1 UNION SELECT 0, 9 ORDER BY NEW.B+1 DESC"},
		{"UPDATE", "SELECT new.a+1, old.b+1 UNION SELECT 0, 9 ORDER BY new.rowid+1"},
		{"UPDATE", "SELECT new.b, 0 UNION SELECT 0, 1 ORDER BY new.b"},
		{"UPDATE", "SELECT new.b+1, 0 UNION SELECT 0, 1 ORDER BY new.c+1"},
		{"UPDATE", "SELECT old.b+1, 0 UNION SELECT 0, 1 ORDER BY new.b+1"},
		{"UPDATE", "SELECT b+1, 0 FROM t UNION SELECT 0, 1 ORDER BY new.b+1"},
		{"UPDATE", "SELECT new.b+1, 0 FROM t AS new UNION SELECT 0, 1 ORDER BY new.b+1"},
		{"INSERT", "SELECT new.b+1, 0 UNION SELECT 0, 1 ORDER BY new.b+1"},
		{"INSERT", "SELECT new.b+1, 0 UNION SELECT 0, 1 ORDER BY old.b+1"},
	} {
		stmts := append(append([]string{}, setup...),
			"CREATE TABLE t(a INTEGER PRIMARY KEY, b, c)",
			"INSERT INTO t VALUES(1, 2, 3)",
			"CREATE TABLE lg(k, m, n)",
			"CREATE TRIGGER tr AFTER "+tc.event+" ON t BEGIN INSERT INTO lg SELECT 'x', * FROM ("+tc.body+"); END",
			"UPDATE t SET b=b+10",
			"INSERT INTO t VALUES(5, 6, 7)",
			"SELECT * FROM lg")
		differ(t, tc.event+" "+tc.body, stmts)
	}

	// A FULL JOIN's USING column is a coalesce() call to C, which this does
	// not compare with one written out: declined rather than guessed.
	for _, q := range []string{
		"SELECT coalesce(u.v,s.v)+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY v+1",
		"SELECT v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,s.v)+1",
	} {
		res := run(t, "musql", append(append([]string{}, setup...), q))
		last := res[len(res)-1]
		if last["kind"] != "error" || !strings.Contains(last["err"].(string), "unsupported ORDER BY term") {
			t.Errorf("%s: want the compound ORDER BY decline, got %v", q, last)
		}
	}
}
