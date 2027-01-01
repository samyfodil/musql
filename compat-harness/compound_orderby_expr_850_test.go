package compat

import "testing"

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

	// A FULL JOIN's unqualified USING column is a coalesce() of its copies to
	// C, which never equals one written out: its node keeps the right-hand
	// table's cursor, a written call's is 0. Two of them, or two written
	// calls, compare as any expression does.
	fj := append(append([]string{}, setup...),
		"CREATE TABLE r(x, v)",
		"INSERT INTO r VALUES(30,3),(40,4)",
		"CREATE TABLE q(a, c)",
		"INSERT INTO q VALUES(4,1),(9,2)",
		"CREATE TABLE f(v, y)",
		"INSERT INTO f VALUES(1,0),(8,0)",
	)
	for _, q := range []string{
		"SELECT v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,s.v)+1",
		"SELECT v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY COALESCE(u.v, s.v)+1 DESC",
		"SELECT v, w FROM u FULL JOIN s USING(v) UNION ALL SELECT 0, '' ORDER BY coalesce(u.v,s.v)",
		"SELECT w, v FROM u FULL JOIN s USING(v) UNION ALL SELECT '', 0 ORDER BY coalesce(\"u\".v,S.V) DESC",
		"SELECT v FROM u AS a FULL JOIN s AS b USING(v) UNION SELECT 0 ORDER BY coalesce(a.v,b.v)",
		"SELECT v FROM u NATURAL FULL JOIN f UNION SELECT 0 ORDER BY coalesce(u.v,f.v) DESC",
		"SELECT v FROM u LEFT JOIN f USING(v) FULL JOIN s USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,s.v)",
		"SELECT v FROM u FULL JOIN s USING(v) LEFT JOIN f USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,s.v)",
		"SELECT v FROM u FULL JOIN (SELECT v, x FROM s) AS d USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,d.v)",
		"SELECT v FROM r FULL JOIN s USING(v) UNION SELECT 0 ORDER BY coalesce(r.v,s.v)",
		"SELECT 0, v FROM u FULL JOIN s USING(v) UNION ALL SELECT v+0, 1 FROM s ORDER BY coalesce(u.v,s.v)",
		"SELECT coalesce(v,0)*2 FROM u FULL JOIN s USING(v) UNION SELECT 1 ORDER BY coalesce(v,0)*2",
		"SELECT coalesce(u.v,s.v)+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,s.v)+1",
		"SELECT v FROM u FULL JOIN r USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,r.v)",
		"SELECT a FROM q FULL JOIN p USING(a) UNION SELECT 0 ORDER BY coalesce(q.a,p.a)",
		"SELECT v FROM u FULL JOIN s USING(v) FULL JOIN f USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,s.v,f.v)",
		"SELECT v FROM u FULL JOIN (s JOIN q ON 1) USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,s.v)",
		"SELECT coalesce(u.v,s.v)+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY v+1",
		"SELECT coalesce(u.v,s.v) FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY v",
		"SELECT v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY coalesce(s.v,u.v)+1",
		"SELECT v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY ifnull(u.v,s.v)+1",
		"SELECT v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,s.v,NULL)+1",
		"SELECT v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,s.x)+1",
		"SELECT u.v+1 FROM u FULL JOIN s USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,s.v)+1",
		"SELECT v+1 FROM u RIGHT JOIN s USING(v) UNION SELECT 0 ORDER BY coalesce(u.v,s.v)+1",
	} {
		differ(t, q, append(append([]string{}, fj...), q))
	}

	// A result alias holding a window function or a row value is an error C
	// suppresses, and one holding a subquery never compares equal: the term
	// matches nothing in that arm.
	for _, q := range []string{
		"SELECT row_number() OVER () AS z, 1 FROM u UNION ALL SELECT v AS z, v+1 FROM u ORDER BY z+1",
		"SELECT row_number() OVER (ORDER BY v) AS z, v FROM u UNION ALL SELECT 0, 0 ORDER BY z+1",
		"SELECT sum(v) OVER ()+0 AS z, v+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1",
		"SELECT (v, 1) AS z, 1 FROM u UNION ALL SELECT v AS z, v+1 FROM u ORDER BY z+1",
		"SELECT (SELECT 1) AS z, 2 FROM u UNION ALL SELECT v AS z, v+1 FROM u ORDER BY z+1",
		"SELECT (SELECT max(v) FROM s) AS z, (SELECT max(v) FROM s)+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1",
		"SELECT EXISTS (SELECT 1) AS z, 1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1",
		"SELECT v IN (SELECT v FROM s) AS z, 1 FROM u UNION ALL SELECT v AS z, v+1 FROM u ORDER BY z+1 DESC",
		"SELECT v IN (SELECT v FROM s) AS z, 1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1",
	} {
		differ(t, q, append(append([]string{}, setup...), q))
	}
	// C resolves every arm, then the ORDER BY, before it codes any: an error
	// it raises only in coding (a row value or subquery width where one value
	// belongs) comes after a later arm's resolution error, a column count
	// mismatch, and an ORDER BY term that matches nothing or is out of range.
	// An alias referring to a row value is a resolution error of its own.
	for _, q := range []string{
		"SELECT (v, 1) AS z, v+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1",
		"SELECT (SELECT v, x FROM s) AS z, 1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1",
		"SELECT (v, 1) AS z, v+1 FROM u UNION ALL SELECT 0, 0 ORDER BY 1",
		"SELECT (v, 1) AS z, v+1 FROM u UNION ALL SELECT nosuch, 0 ORDER BY z+1",
		"SELECT (1, 2) UNION ALL SELECT nosuch",
		"SELECT (1, 2), 1 UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT (SELECT v, x FROM s), 1 FROM u UNION ALL SELECT 0, 0 ORDER BY 3",
		"SELECT 1 UNION ALL SELECT (1, 2) ORDER BY nosuch",
		"SELECT 1 UNION ALL SELECT (1, 2) ORDER BY 1, nosuch",
		"SELECT 1 UNION ALL SELECT (1, 2) ORDER BY 2",
		"SELECT (1, 2) UNION ALL SELECT 1 UNION ALL SELECT nosuch ORDER BY 1",
		"SELECT (1, 2) UNION ALL SELECT abs(1, 2) ORDER BY nosuch",
		"SELECT (1, 2) UNION SELECT 1 ORDER BY nosuch",
		"SELECT (1, 2) UNION SELECT 1 ORDER BY 1",
		"SELECT (SELECT 1, 2) UNION SELECT (1, 2) ORDER BY 1",
		"SELECT * FROM (SELECT (1, 2) UNION ALL SELECT 1 ORDER BY nosuch)",
		"SELECT v, (SELECT (1, 2) UNION ALL SELECT 1 ORDER BY nosuch) FROM u",
		"SELECT max((1, 2)) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u WHERE (v, 1) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u WHERE (SELECT v, x FROM s) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u WHERE v IN (SELECT v, x FROM s) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u WHERE (v, 1) IN (SELECT 1) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u WHERE v IN (SELECT (1, 2)) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u WHERE v IN ((1, 2), 3) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u WHERE (v, 1) IS NULL UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u GROUP BY (v, 1) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u JOIN s ON (u.v, 1) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT (SELECT 1, 2) IN (SELECT 1, 2, 3) UNION ALL SELECT 1 ORDER BY nosuch",
		"INSERT INTO p SELECT (1, 2), 1 UNION ALL SELECT 1, 1 ORDER BY nosuch",
		"SELECT 1 FROM u WHERE (v, 1) = 1 UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u WHERE 1 < (v, 1) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u WHERE (v, 1) = (1, 2, 3) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT 1 FROM u WHERE (v, 1) = (SELECT 1, 2, 3) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT (1, 2) BETWEEN 1 AND 2 UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT (1, 2) AS z FROM u WHERE z UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT (1, 2) AS z FROM u WHERE z IN (SELECT 1, 2) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT (1, 2) AS z FROM u WHERE EXISTS (SELECT 1 WHERE z) UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT (SELECT 1, 2) AS z FROM u WHERE z UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT (1, 2) AS z FROM u GROUP BY z UNION ALL SELECT 1 ORDER BY nosuch",
		"SELECT (SELECT 1, 2) AS z FROM u WHERE z",
		// Every ordinal's range is checked before any other term is matched.
		"SELECT 1 UNION SELECT 2 ORDER BY nosuch, 5",
		"SELECT 1 UNION SELECT 2 ORDER BY v+1, 5",
		"WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n<3 ORDER BY nosuch, 4) SELECT * FROM r",
		// A row value equals only a row value; a subquery equals nothing.
		"SELECT 1 UNION ALL SELECT 2 ORDER BY (1, 2)",
		"SELECT 1 UNION ALL SELECT 2 ORDER BY (1, 2) COLLATE nocase",
		"SELECT (1, 2) UNION ALL SELECT 2 ORDER BY (1, 2)",
		"SELECT (1, 2) UNION ALL SELECT 2 ORDER BY (1, 3)",
		"SELECT 1, (1, 2) UNION ALL SELECT 2, 3 ORDER BY (1, 2)",
		"SELECT 1 UNION ALL SELECT 2 ORDER BY 1+(SELECT 1)",
		"SELECT 1 UNION ALL SELECT 2 ORDER BY EXISTS (SELECT 1)",
		"SELECT 1 UNION ALL SELECT 2 ORDER BY (SELECT 1, 2)",
		"SELECT 3 UNION ALL SELECT 2 ORDER BY (SELECT nosuch)",
		"SELECT v FROM u UNION ALL SELECT 2 ORDER BY v IN (SELECT 1)",
		"SELECT (SELECT 1) UNION ALL SELECT 2 ORDER BY (SELECT 1)",
		"SELECT v IN (SELECT v FROM s) FROM u UNION ALL SELECT 2 ORDER BY v IN (SELECT v FROM s)",
		"SELECT EXISTS (SELECT 1) UNION ALL SELECT 2 ORDER BY EXISTS (SELECT 1)",
		"SELECT (SELECT 1) AS q UNION ALL SELECT 2 ORDER BY q",
	} {
		differ(t, q, append(append([]string{}, setup...), q))
	}

	// An alias naming a column only the enclosing compile reaches, behind a
	// register row: an upsert's "excluded" and target row, a RETURNING row,
	// a window query's projection.
	up := append(append([]string{}, setup...),
		"CREATE TABLE t(a PRIMARY KEY, b)",
		"INSERT INTO t VALUES(1, 10)",
	)
	for _, q := range []string{
		"INSERT INTO t VALUES(1, 20) ON CONFLICT(a) DO UPDATE SET b = (excluded.b, excluded.b+1) IN (SELECT excluded.b AS z, excluded.b+1 UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"INSERT INTO t VALUES(1, 20) ON CONFLICT(a) DO UPDATE SET b = (excluded.b, excluded.b+1) IN (SELECT excluded.b AS z, excluded.b+1 UNION ALL SELECT 0, 0 ORDER BY z+1 LIMIT 1)",
		"INSERT INTO t VALUES(1, 20) ON CONFLICT(a) DO UPDATE SET b = EXISTS (SELECT excluded.b AS z, excluded.b+2 UNION SELECT 0, 0 ORDER BY z+1)",
		"INSERT INTO t VALUES(1, 20) ON CONFLICT(a) DO UPDATE SET b = (SELECT group_concat(y) FROM (SELECT excluded.b AS z, excluded.b+1 AS y UNION ALL SELECT 0, 0 ORDER BY z+1 DESC))",
		"INSERT INTO t VALUES(1, 20) ON CONFLICT(a) DO UPDATE SET b = (SELECT excluded.b AS z UNION ALL SELECT 0 ORDER BY z+1)",
		"INSERT INTO t VALUES(1, 20) ON CONFLICT(a) DO UPDATE SET b = (b, b+1) IN (SELECT b AS z, t.b+1 UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"INSERT INTO t VALUES(1, 20) ON CONFLICT(a) DO UPDATE SET b = (b, b+1) IN (SELECT b AS z, excluded.b+1 UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"INSERT INTO t VALUES(1, 20) ON CONFLICT(a) DO UPDATE SET b = (excluded.b, b+1) IN (SELECT excluded.b AS z, b+1 UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"INSERT INTO t VALUES(1, 20) ON CONFLICT(a) DO UPDATE SET b = (SELECT group_concat(y) FROM (SELECT \"excluded\" AS z, 'excluded'||1 AS y UNION ALL SELECT 0, 0 ORDER BY z||1 DESC))",
		"INSERT INTO t VALUES(1, 20) ON CONFLICT(a) DO UPDATE SET b = (SELECT group_concat(y) FROM (SELECT excluded.b AS z, \"b\"+1 AS y UNION ALL SELECT 0, 0 ORDER BY z+1 DESC))",
		"INSERT INTO t VALUES(2, 30) RETURNING (b, b+1) IN (SELECT b AS z, b+1 UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"INSERT INTO t VALUES(2, 30) RETURNING EXISTS (SELECT b AS z, b+2 UNION SELECT 0, 0 ORDER BY z+1)",
		"INSERT INTO t VALUES(2, 30) RETURNING (SELECT group_concat(y) FROM (SELECT b AS z, b+1 AS y UNION ALL SELECT 0, 0 ORDER BY z+1 DESC))",
		"INSERT INTO t VALUES(2, 30) RETURNING (SELECT group_concat(y) FROM (SELECT t.b AS z, b+1 AS y UNION ALL SELECT 0, 0 ORDER BY z+1 DESC))",
		"INSERT INTO t VALUES(2, 30) RETURNING (b, a+1) IN (SELECT b AS z, a+1 UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"INSERT INTO t VALUES(2, 30) RETURNING (SELECT group_concat(y) FROM (SELECT b AS z, v+1 AS y FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC))",
		"INSERT INTO t VALUES(2, 30) RETURNING EXISTS (SELECT 1 UNION SELECT 2 ORDER BY 3)",
		"UPDATE t SET b = (SELECT group_concat(y) FROM (SELECT b AS z, b+1 AS y UNION ALL SELECT 0, 0 ORDER BY z+1 DESC)) RETURNING (SELECT group_concat(y) FROM (SELECT b AS z, b+1 AS y UNION ALL SELECT 0, 0 ORDER BY z+1 DESC))",
		"DELETE FROM t RETURNING (SELECT group_concat(y) FROM (SELECT b AS z, b+1 AS y UNION ALL SELECT 0, 0 ORDER BY z+1 DESC))",
		"SELECT row_number() OVER (), (v, v+1) IN (SELECT v AS z, v+1 UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1) FROM u",
		"SELECT row_number() OVER (), (SELECT group_concat(y) FROM (SELECT v AS z, v+1 AS y UNION ALL SELECT 0, 0 ORDER BY z+1 DESC)) FROM u",
		"SELECT row_number() OVER (), EXISTS (SELECT v AS z, v+2 UNION SELECT 0, 0 ORDER BY z+1) FROM u",
	} {
		differ(t, q, append(append([]string{}, up...), q, "SELECT * FROM t"))
	}

	// A result alias naming an enclosing query's column puts that column in
	// the term, which the term could not name itself.
	co := append(append([]string{}, setup...),
		"CREATE TABLE ot(q, k)",
		"INSERT INTO ot VALUES(5,1),(2,3)",
	)
	for _, q := range []string{
		"SELECT k FROM ot WHERE (q, q+1) IN (SELECT ot.q AS z, ot.q+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"SELECT k FROM ot WHERE (q, q+1) IN (SELECT q AS z, q+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"SELECT k FROM ot WHERE (q, q+1) IN (SELECT q AS z, ot.q+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 LIMIT 1)",
		"SELECT k FROM ot WHERE (q, q+7) IN (SELECT q AS z, q+v FROM u UNION ALL SELECT 0, 0 ORDER BY z+v DESC LIMIT 1)",
		"SELECT k, (SELECT y FROM (SELECT q AS z, q+v AS y FROM u UNION ALL SELECT 0, 0 ORDER BY z+v DESC LIMIT 1)) FROM ot",
		"SELECT k FROM ot WHERE EXISTS (SELECT q AS z, v FROM u UNION SELECT 1, 2 ORDER BY z+1)",
		"SELECT k FROM ot WHERE EXISTS (SELECT q AS z, v+1 FROM u UNION SELECT 1, 2 ORDER BY z+1)",
		"SELECT k FROM ot WHERE EXISTS (SELECT k AS z, q+1 FROM u UNION SELECT 1, 2 ORDER BY z+1)",
		"SELECT k FROM ot WHERE EXISTS (SELECT q AS z, q+1 FROM u UNION SELECT 1, 2 ORDER BY q+1)",
		// An enclosing query's column is not one of the arm's.
		"SELECT k, (SELECT y FROM (SELECT q+1 AS y FROM u UNION ALL SELECT v+1 FROM s ORDER BY v+1 DESC LIMIT 2)) FROM ot",
		"SELECT k, (SELECT group_concat(y) FROM (SELECT q+1 AS y FROM u UNION ALL SELECT v+1 FROM s ORDER BY v+1 DESC)) FROM ot",
	} {
		differ(t, q, append(append([]string{}, co...), q))
	}

	// An enclosing FULL JOIN's USING column is a coalesce() to C, which a
	// second reference to it equals and a written one or either table's own
	// column does not.
	ofj := append(append([]string{}, setup...),
		"CREATE TABLE a(x, k)",
		"INSERT INTO a VALUES(1,'a1'),(2,'a2')",
		"CREATE TABLE b(x, m)",
		"INSERT INTO b VALUES(2,'b2'),(9,'b9')",
		"CREATE TABLE c(x, n)",
		"INSERT INTO c VALUES(9,'c9'),(4,'c4')",
	)
	for _, q := range []string{
		"SELECT k, m FROM a FULL JOIN b USING(x) WHERE (x, x+1) IN (SELECT x AS z, x+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"SELECT k, m FROM a FULL JOIN b USING(x) WHERE (x, x+1) IN (SELECT x AS z, a.x+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"SELECT k, m FROM a FULL JOIN b USING(x) WHERE (x, x+1) IN (SELECT a.x AS z, x+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"SELECT k, m FROM a FULL JOIN b USING(x) WHERE (x, x+1) IN (SELECT x AS z, coalesce(a.x,b.x)+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"SELECT k, m FROM a FULL JOIN b USING(x) WHERE (x, x+1) IN (SELECT coalesce(a.x,b.x) AS z, x+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"SELECT k, m FROM a RIGHT JOIN b USING(x) WHERE (x, x+1) IN (SELECT x AS z, b.x+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"SELECT k, m, n FROM a FULL JOIN b USING(x) FULL JOIN c USING(x) WHERE (x, x+1) IN (SELECT x AS z, x+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"SELECT k, m, n FROM a FULL JOIN b USING(x) LEFT JOIN c USING(x) WHERE (x, x+1) IN (SELECT x AS z, x+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"SELECT k, m FROM a FULL JOIN b USING(x) WHERE EXISTS (SELECT x AS z, v FROM u UNION SELECT 1, 2 ORDER BY z+1)",
		"SELECT k, m FROM a FULL JOIN b USING(x) WHERE EXISTS (SELECT x AS z, x+1 FROM u UNION SELECT 1, 2 ORDER BY z+1)",
		"SELECT k, (SELECT y FROM (SELECT x AS z, x+v AS y FROM u UNION ALL SELECT 0, 0 ORDER BY z+v DESC LIMIT 1)) FROM a FULL JOIN b USING(x)",
	} {
		differ(t, q, append(append([]string{}, ofj...), q))
	}

	// A double-quoted name in an alias that resolves nowhere is the string it
	// spells, in the arm's whole scope chain.
	for _, q := range []string{
		"SELECT \"zz\" AS z, 'zz'||1 FROM u UNION ALL SELECT 'a', 'b' ORDER BY z||1",
		"SELECT \"zz\" AS z, \"zz\"||1 FROM u UNION ALL SELECT 'a', 'b' ORDER BY z||1",
		"SELECT \"zz\"||1 AS z, 'zz'||1||2 FROM u UNION ALL SELECT 'a', 'b' ORDER BY z||2",
		"SELECT \"zz\" AS z, 'zz'||1 FROM u UNION SELECT 'a', 'b' ORDER BY z||1 DESC",
		"SELECT 'a', 'b' UNION SELECT \"zz\" AS z, 'zz'||1 FROM u ORDER BY z||1 DESC",
		"SELECT \"zz\" AS z, \"zz\"||1 AS y FROM u UNION SELECT 'a', 'b' ORDER BY z||1 DESC",
		"SELECT \"zz\" AS z, 'zz' FROM u UNION ALL SELECT 'a', 'b' ORDER BY z||''",
		"SELECT \"true\" AS z, 1 FROM u UNION ALL SELECT 'a', 'b' ORDER BY z+0",
		"SELECT \"w\" AS z, w||1 FROM u UNION ALL SELECT 'a', 'b' ORDER BY z||1",
		"SELECT \"v\" AS z, 'v'||1 FROM s UNION ALL SELECT 'a', 'b' ORDER BY z||1",
		"SELECT k FROM ot WHERE EXISTS (SELECT \"q\" AS z, q||1 FROM u UNION SELECT 1, 2 ORDER BY z||1)",
		"SELECT k FROM ot WHERE EXISTS (SELECT \"qq\" AS z, 'qq'||1 FROM u UNION SELECT 1, 2 ORDER BY z||1)",
		"SELECT k FROM ot WHERE ('qq', 'qq'||1) IN (SELECT \"qq\" AS z, 'qq'||1 FROM u UNION ALL SELECT 'a', 'b' ORDER BY z||1 LIMIT 1)",
	} {
		differ(t, q, append(append([]string{}, co...), q))
	}

	// In a trigger body, the scopes the alias reaches go on past the trigger
	// level: a FROM column of the body's query is that column, and carries its
	// collation into the compound's.
	for _, body := range []string{
		"INSERT INTO lg SELECT k, q, 0 FROM ot WHERE (q, q+1) IN (SELECT q AS z, q+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"INSERT INTO lg SELECT k, q, 0 FROM ot WHERE (q, q+1) IN (SELECT q AS z, ot.q+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 LIMIT 1)",
		"INSERT INTO lg SELECT k, q, 0 FROM ot WHERE EXISTS (SELECT q AS z, v FROM u UNION SELECT 1, 2 ORDER BY z+1)",
		"INSERT INTO lg SELECT k, q, 0 FROM ot WHERE (new.b, new.b+1) IN (SELECT new.b AS z, new.b+1 FROM u UNION ALL SELECT 0, 0 ORDER BY z+1 DESC LIMIT 1)",
		"INSERT INTO lg SELECT 'x', * FROM (SELECT \"b\" AS z, 'b'||1 FROM u UNION ALL SELECT 'a', 'q' ORDER BY z||1)",
		"INSERT INTO lg SELECT a, (SELECT a EXCEPT SELECT 'ABC'), 0 FROM cn",
		"INSERT INTO lg SELECT a, (SELECT a UNION SELECT 'ABC' ORDER BY 1 LIMIT 1 OFFSET 1), 0 FROM cn",
		"INSERT INTO lg SELECT a, (SELECT count(*) FROM (SELECT a UNION SELECT 'ABC')), 0 FROM cn",
	} {
		stmts := append(append([]string{}, co...),
			"CREATE TABLE t(a INTEGER PRIMARY KEY, b, c)",
			"INSERT INTO t VALUES(1, 2, 3)",
			"CREATE TABLE lg(k, m, n)",
			"CREATE TABLE cn(a TEXT COLLATE NOCASE)",
			"INSERT INTO cn VALUES('abc')",
			"CREATE TRIGGER tr AFTER UPDATE ON t BEGIN "+body+"; END",
			"UPDATE t SET b=b+1",
			"SELECT * FROM lg")
		differ(t, body, stmts)
	}

	// A recursive CTE's ORDER BY is a compound's: each arm from the left, its
	// aliases followed, its terms resolved in the arm alone.
	for _, q := range []string{
		"WITH RECURSIVE r(n, y) AS (SELECT 1 AS z, 1+1 UNION ALL SELECT n+1, n+2 FROM r WHERE n<4 ORDER BY z+1 DESC) SELECT * FROM r",
		"WITH RECURSIVE r(n, y) AS (SELECT v AS z, v+1 FROM u UNION ALL SELECT n+1, n+2 FROM r WHERE n<9 ORDER BY z+1 DESC LIMIT 6) SELECT * FROM r",
		"WITH RECURSIVE r(n, y) AS (SELECT v, v+1 FROM u UNION ALL SELECT n+1 AS z, n+2 FROM r WHERE n<9 ORDER BY z+1 DESC LIMIT 6) SELECT * FROM r",
		"WITH RECURSIVE r(n, y) AS (SELECT v, v+1 FROM u UNION ALL SELECT n+1, n+1+1 FROM r WHERE n<9 ORDER BY n+1+1 DESC LIMIT 6) SELECT * FROM r",
		"WITH RECURSIVE r(n, y) AS (SELECT u.v, u.v+1 FROM u UNION ALL SELECT n+1, n+2 FROM r WHERE n<9 ORDER BY v+1 DESC LIMIT 6) SELECT * FROM r",
		"WITH RECURSIVE r(n, y) AS (SELECT u.v, u.v+1 FROM u, s WHERE u.v=s.v-1 UNION ALL SELECT n+1, n+2 FROM r WHERE n<9 ORDER BY v+1 DESC LIMIT 6) SELECT * FROM r",
		"WITH RECURSIVE r(n, y) AS (SELECT u.v, x+1 FROM u, s WHERE u.v=s.v-1 UNION ALL SELECT n+1, n+2 FROM r WHERE n<29 ORDER BY x+1 DESC LIMIT 6) SELECT * FROM r",
		"SELECT k, (WITH RECURSIVE r(n, y) AS (SELECT q AS z, q+1 UNION ALL SELECT n+1, n+2 FROM r WHERE n<7 ORDER BY z+1 DESC) SELECT group_concat(n) FROM r) FROM ot",
		"SELECT k, (WITH RECURSIVE r(n, y) AS (SELECT q, q+1 UNION ALL SELECT n+1, n+2 FROM r WHERE n<7 ORDER BY q+1 DESC) SELECT group_concat(n) FROM r) FROM ot",
		"WITH RECURSIVE r(n, y) AS (SELECT \"zz\" AS z, 'zz'||1 UNION ALL SELECT n||'a', y FROM r WHERE length(n)<4 ORDER BY z||1) SELECT * FROM r",
		"WITH RECURSIVE r(n, y) AS (SELECT 1, 2 UNION ALL SELECT n+1, n+2 FROM r WHERE n<4 ORDER BY 3) SELECT * FROM r",
		"WITH RECURSIVE r(n, y) AS (SELECT 1, 'b' UNION ALL SELECT n+1, upper(char(97+n)) FROM r WHERE n<4 ORDER BY y||'' COLLATE nocase DESC) SELECT * FROM r",
		"WITH RECURSIVE r(n, y) AS (SELECT 1, 'b' UNION ALL SELECT n+1, upper(char(97+n)) FROM r WHERE n<4 ORDER BY y||'' DESC) SELECT * FROM r",
		"WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT * FROM (SELECT n+1 FROM r WHERE n<4) ORDER BY 1 DESC) SELECT * FROM r",
		"WITH RECURSIVE r(n) AS (SELECT 1 AS b UNION ALL SELECT n+1 AS c FROM r WHERE n<5 ORDER BY c) SELECT * FROM r",
		"WITH RECURSIVE r(n) AS (SELECT 1 AS b UNION ALL SELECT n+1 AS c FROM r WHERE n<5 ORDER BY n) SELECT * FROM r",
		"WITH RECURSIVE r(n) AS (SELECT 1 AS b UNION ALL SELECT n+1 AS c FROM r WHERE n<5 ORDER BY r.n) SELECT * FROM r",
	} {
		differ(t, q, append(append([]string{}, co...), q))
	}
}
