package compat

import "testing"

// trigger818Served is #818: RENAME COLUMN leaves every result-column and
// FROM-item alias alone, written with AS or without, as renameColumnFunc
// (alter.c) edits only column references. "SELECT v+0 v FROM u" renaming u.v
// becomes "SELECT w+0 v FROM u", and an ORDER BY term naming the alias keeps
// it (resolveAsName), while WHERE, GROUP BY and HAVING bind the name to the
// table column first and so are renamed.
var trigger818Served = []rename798Case{
	// INSERT ... SELECT.
	{"select", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v+0 v FROM u;`)}, ""},
	{"select-as", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v+0 AS v FROM u;`)}, ""},
	{"column", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v v FROM u;`)}, ""},
	{"qualified", []string{trig798("INSERT", "t", `INSERT INTO log SELECT u.v v FROM u;`)}, ""},
	{"quoted", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v+0 "v" FROM u;`)}, ""},
	{"quoted-as", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v+0 AS "v" FROM u;`)}, ""},
	{"order-by", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 10-v v FROM u ORDER BY v;`)}, ""},
	{"order-by-as", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 10-v AS v FROM u ORDER BY v;`)}, ""},
	{"order-by-string-alias", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 10-v 'v' FROM u ORDER BY v;`)}, ""},
	{"order-by-collate", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 10-v v FROM u ORDER BY v COLLATE nocase DESC;`)}, ""},
	{"order-by-collate-as", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 10-v AS v FROM u ORDER BY v COLLATE nocase DESC;`)}, ""},
	{"order-by-likely", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 10-v v FROM u ORDER BY likely(v);`)}, ""},
	{"order-by-expr", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 10-v v FROM u ORDER BY v+0;`)}, ""},
	{"where", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v+10 v FROM u WHERE v > 1;`)}, ""},
	{"group-by", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v%2 v FROM u GROUP BY v;`)}, ""},
	{"having", []string{trig798("INSERT", "t", `INSERT INTO log SELECT count(*) v FROM u HAVING v > 0;`)}, ""},
	{"window", []string{trig798("INSERT", "t", `INSERT INTO log SELECT sum(v) OVER (ORDER BY v) v FROM u ORDER BY v;`)}, ""},
	// A compound's ORDER BY, matched arm by arm from the leftmost.
	{"compound", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v+0 v FROM u UNION ALL SELECT v v FROM u;`)}, ""},
	{"compound-order-by-first", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 10-v v FROM u UNION ALL SELECT 7 FROM u ORDER BY v;`)}, ""},
	{"compound-order-by-first-as", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 10-v AS v FROM u UNION ALL SELECT 7 FROM u ORDER BY v;`)}, ""},
	{"compound-order-by-later", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 7 FROM u UNION ALL SELECT 10-v v FROM u ORDER BY v;`)}, ""},
	{"compound-order-by-later-as", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 7 FROM u UNION ALL SELECT 10-v AS v FROM u ORDER BY v;`)}, ""},
	{"compound-order-by-column", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v FROM u UNION ALL SELECT 10-v v FROM u ORDER BY v;`)}, ""},
	{"compound-order-by-values", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(5) UNION ALL SELECT 10-v v FROM u ORDER BY v;`)}, ""},
	{"compound-order-by-three", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 7 FROM u UNION ALL SELECT 10-v v FROM u UNION ALL SELECT v FROM u ORDER BY v;`)}, ""},
	// An alias spelling the NEW name.
	{"new-name", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v w FROM u;`)}, ""},
	{"new-name-as", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v+1 AS w FROM u ORDER BY w;`)}, ""},
	{"new-name-order-by", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 10-v w FROM u ORDER BY w;`)}, ""},
	// In a CTE.
	{"cte", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v+0 v FROM u) SELECT v FROM c;`)}, ""},
	{"cte-star", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v+0 v FROM u) SELECT * FROM c;`)}, ""},
	{"cte-column", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v v FROM u) SELECT v FROM c;`)}, ""},
	{"cte-new-name", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v w FROM u) SELECT w FROM c;`)}, ""},
	// In a subquery.
	{"scalar-subquery", []string{trig798("INSERT", "t", `INSERT INTO log SELECT (SELECT max(v) v FROM u);`)}, ""},
	{"from-subquery", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v FROM (SELECT v+0 v FROM u);`)}, ""},
	{"in-subquery", []string{trig798("INSERT", "t", `INSERT INTO log SELECT a FROM t WHERE a IN (SELECT v+4 v FROM u);`)}, ""},
	{"exists-subquery", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 1 WHERE EXISTS (SELECT v v FROM u WHERE v > 1);`)}, ""},
	{"when-subquery", []string{`CREATE TRIGGER tr AFTER INSERT ON t WHEN (SELECT max(v) v FROM u) > 0 BEGIN INSERT INTO log VALUES(new.a); END`}, ""},
	// In UPDATE and DELETE steps' subqueries.
	{"delete-subquery", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(1),(2); DELETE FROM log WHERE x IN (SELECT v+0 v FROM u WHERE v = 1);`)}, ""},
	{"delete-subquery-as", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(1),(2); DELETE FROM log WHERE x IN (SELECT v+0 AS v FROM u WHERE v = 1);`)}, ""},
	{"update-set-subquery", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(0); UPDATE log SET x = (SELECT max(v) v FROM u);`)}, ""},
	{"update-where-subquery", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(1),(2); UPDATE log SET x = x + 10 WHERE x IN (SELECT v v FROM u WHERE v > 1);`)}, ""},
	// FROM-item aliases.
	{"from-alias", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v.v FROM u v;`)}, ""},
	{"from-alias-as", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v.v FROM u AS v;`)}, ""},
	{"join-alias", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v.v + t.a FROM t JOIN u v ON v.v < t.a;`)}, ""},
	{"derived-alias", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v.v FROM (SELECT v FROM u) v;`)}, ""},
	// The trigger's own table, and a step writing the renamed table.
	{"own-new", []string{trig798("INSERT", "u", `INSERT INTO log SELECT new.v v;`)}, ""},
	{"own-new-expr", []string{trig798("INSERT", "u", `INSERT INTO log SELECT new.v+0 v;`)}, ""},
	{"own-order-by", []string{trig798("INSERT", "u", `INSERT INTO log SELECT 10-v v FROM u ORDER BY v;`)}, ""},
	{"target", []string{trig798("INSERT", "t", `INSERT INTO u SELECT a+100 v FROM t WHERE a < 0;`)}, ""},
	// Views, which kept a bare alias already.
	{"view", []string{`CREATE VIEW vw AS SELECT v+0 v FROM u`}, ""},
	{"view-as", []string{`CREATE VIEW vw AS SELECT v+0 AS v FROM u`}, ""},
	{"view-column", []string{`CREATE VIEW vw AS SELECT v v FROM u`}, ""},
	{"view-quoted", []string{`CREATE VIEW vw AS SELECT v+0 "v" FROM u`}, ""},
	{"view-order-by", []string{`CREATE VIEW vw AS SELECT 10-v v FROM u ORDER BY v`}, ""},
	{"view-order-by-collate", []string{`CREATE VIEW vw AS SELECT 10-v v FROM u ORDER BY v COLLATE nocase DESC`}, ""},
	{"view-compound-order-by", []string{`CREATE VIEW vw AS SELECT 10-v v FROM u UNION ALL SELECT 7 FROM u ORDER BY v`}, ""},
	{"view-subquery", []string{`CREATE VIEW vw AS SELECT (SELECT max(v) v FROM u) AS m`}, ""},
	{"view-from-alias", []string{`CREATE VIEW vw AS SELECT v.v FROM u v`}, ""},
	{"view-quoted-from-alias", []string{`CREATE VIEW vw AS SELECT "v".v FROM u "v"`}, ""},
	{"view-new-name", []string{`CREATE VIEW vw AS SELECT v w FROM u`}, ""},
	{"view-cte", []string{`CREATE VIEW vw AS WITH c AS (SELECT v+0 v FROM u) SELECT v FROM c`}, ""},
	{"view-derived", []string{`CREATE VIEW vw AS SELECT v FROM (SELECT v+0 v FROM u)`}, ""},
	{"view-derived-alias", []string{`CREATE VIEW vw AS SELECT v.v FROM (SELECT v+0 v FROM u) v`}, ""},
}

// trigger818Declined are compound ORDER BY terms this engine cannot match to an
// arm: one whose earlier arm mentions the name in an expression, which C
// compares with the term before reaching a later arm's alias, and one in a
// derived table.
var trigger818Declined = []rename798Case{
	{"compound-order-by-expr", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v+0 FROM u UNION ALL SELECT 10-v v FROM u ORDER BY v;`)}, ""},
	{"cte-compound-order-by", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT 10-v v FROM u UNION ALL SELECT 7 ORDER BY v) SELECT v FROM c;`)}, ""},
}

func TestTriggerAliasRename818(t *testing.T) {
	runRename798(t, "alias818-", trigger818Served)
}

func TestTriggerAliasRename818Declined(t *testing.T) {
	runRename798Declined(t, trigger818Declined)
}
