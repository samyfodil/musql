package compat

import (
	"database/sql"
	"strings"
	"testing"
)

// rename798Case is a schema object reading u.v, renamed to w unless alter
// says otherwise.
type rename798Case struct {
	name  string
	ddl   []string
	alter string
}

func trig798(event, on, body string) string {
	return `CREATE TRIGGER tr AFTER ` + event + ` ON ` + on + ` BEGIN ` + body + ` END`
}

// rename798Served are #798's shapes and their neighbours: a reference that
// binds to a derived table's column of the renamed column's name. C renames
// only the references that resolve to u.v, so a derived table naming its
// column after a bare "v" loses it and the ALTER fails its re-resolution
// ("error in trigger tr after rename: no such column: v"), while one naming
// it by an alias or a column list keeps it and the rename goes through.
var rename798Served = []rename798Case{
	// The issue's shape, in each kind of trigger: C errors.
	{"insert", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c;`)}, ""},
	{"update", []string{trig798("UPDATE", "t", `INSERT INTO log WITH c AS (SELECT v FROM u WHERE v<new.a) SELECT v FROM c;`)}, ""},
	{"delete", []string{trig798("DELETE", "t", `INSERT INTO log WITH c AS (SELECT v FROM u WHERE v<old.a) SELECT v FROM c;`)}, ""},
	{"qualified", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT c.v FROM c;`)}, ""},
	{"star-inner", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT * FROM u) SELECT v FROM c;`)}, ""},
	{"first-failure", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v, v+1 AS k FROM u) SELECT k + c.v FROM c WHERE v > 0;`)}, ""},
	// The CTE keeps the name: C renames only inside it.
	{"star-outside", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT * FROM c;`)}, ""},
	{"alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c;`)}, ""},
	{"bare-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v+0 v FROM u) SELECT v FROM c;`)}, ""},
	{"alias-quoted-new", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c;`)}, `ALTER TABLE u RENAME COLUMN v TO "w w"`},
	{"qualified-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT u.v AS v FROM u) SELECT c.v FROM c;`)}, ""},
	{"column-list", []string{trig798("INSERT", "t", `INSERT INTO log WITH c(v) AS (SELECT v FROM u) SELECT v FROM c;`)}, ""},
	{"order-by-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c ORDER BY v;`)}, ""},
	{"where-group-by", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT count(*) FROM c WHERE v > 0 GROUP BY v;`)}, ""},
	{"group-by-bare", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT count(*) FROM c GROUP BY v;`)}, ""},
	{"window", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT sum(v) OVER (ORDER BY v) FROM c;`)}, ""},
	{"correlated", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT (SELECT count(*) FROM u WHERE u.v <= c.v) FROM c;`)}, ""},
	{"correlated-bare", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT (SELECT count(*) FROM log WHERE x <= v) FROM c;`)}, ""},
	{"cte-body-subquery", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u WHERE v IN (SELECT v FROM u)) SELECT v FROM c;`)}, ""},
	{"recursive", []string{trig798("INSERT", "t", `INSERT INTO log WITH RECURSIVE c AS (SELECT max(v) AS v FROM u UNION ALL SELECT v-1 FROM c WHERE v>0) SELECT v FROM c;`)}, ""},
	{"unreferenced-cte", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM u;`)}, ""},
	{"cte-without-name", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS z FROM u) SELECT z + v FROM c, u;`)}, ""},
	// The CTE used twice.
	{"twice", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c UNION ALL SELECT v FROM c;`)}, ""},
	{"twice-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT x.v FROM c x JOIN c y ON x.v=y.v;`)}, ""},
	// A nested CTE.
	{"nested", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (WITH d AS (SELECT v FROM u) SELECT v FROM d) SELECT v FROM c;`)}, ""},
	{"nested-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (WITH d AS (SELECT v AS v FROM u) SELECT v FROM d) SELECT v FROM c;`)}, ""},
	{"nested-outer-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (WITH d AS (SELECT v FROM u) SELECT v AS v FROM d) SELECT v FROM c;`)}, ""},
	// A CTE in a subquery of the body, in each place one can sit.
	{"subquery-select", []string{trig798("INSERT", "t", `INSERT INTO log SELECT (WITH c AS (SELECT v FROM u) SELECT max(v) FROM c);`)}, ""},
	{"subquery-select-alias", []string{trig798("INSERT", "t", `INSERT INTO log SELECT (WITH c AS (SELECT v AS v FROM u) SELECT max(v) FROM c);`)}, ""},
	{"subquery-values", []string{trig798("INSERT", "t", `INSERT INTO log VALUES((WITH c AS (SELECT v FROM u) SELECT max(v) FROM c));`)}, ""},
	{"subquery-delete", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(1); DELETE FROM log WHERE x IN (WITH c AS (SELECT v FROM u) SELECT v FROM c);`)}, ""},
	{"subquery-delete-alias", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(1); DELETE FROM log WHERE x IN (WITH c AS (SELECT v AS v FROM u) SELECT v FROM c);`)}, ""},
	{"subquery-update", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(1); UPDATE log SET x = (WITH c AS (SELECT v FROM u) SELECT max(v) FROM c);`)}, ""},
	{"subquery-when", []string{`CREATE TRIGGER tr AFTER INSERT ON t WHEN (WITH c AS (SELECT v FROM u) SELECT max(v) FROM c) > 0 BEGIN INSERT INTO log VALUES(new.a); END`}, ""},
	{"subquery-when-alias", []string{`CREATE TRIGGER tr AFTER INSERT ON t WHEN (WITH c AS (SELECT v AS v FROM u) SELECT max(v) FROM c) > 0 BEGIN INSERT INTO log VALUES(new.a); END`}, ""},
	// A FROM subquery is a derived table too, in a SELECT or an UPDATE ... FROM.
	{"derived", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v FROM (SELECT v FROM u);`)}, ""},
	{"derived-alias", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v FROM (SELECT v AS v FROM u);`)}, ""},
	{"derived-bare-select", []string{trig798("INSERT", "t", `SELECT v FROM (SELECT v FROM u);`)}, ""},
	{"update-from", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(0); UPDATE log SET x = v FROM (SELECT v FROM u WHERE v = 2);`)}, ""},
	{"update-from-alias", []string{trig798("INSERT", "t", `INSERT INTO log VALUES(0); UPDATE log SET x = v FROM (SELECT v AS v FROM u WHERE v = 2);`)}, ""},
	// A view's body of the same shapes.
	{"view", []string{`CREATE VIEW vw AS WITH c AS (SELECT v FROM u) SELECT v FROM c`}, ""},
	{"view-alias", []string{`CREATE VIEW vw AS WITH c AS (SELECT v AS v FROM u) SELECT v FROM c`}, ""},
	{"view-column-list", []string{`CREATE VIEW vw AS WITH c(v) AS (SELECT v FROM u) SELECT v FROM c`}, ""},
	{"view-star", []string{`CREATE VIEW vw AS WITH c AS (SELECT v FROM u) SELECT * FROM c`}, ""},
	{"view-derived", []string{`CREATE VIEW vw AS SELECT v FROM (SELECT v FROM u)`}, ""},
	{"view-derived-alias", []string{`CREATE VIEW vw AS SELECT v FROM (SELECT v AS v FROM u)`}, ""},
	{"view-subquery", []string{`CREATE VIEW vw AS SELECT (WITH c AS (SELECT v AS v FROM u) SELECT max(v) FROM c) AS m, v FROM u`}, ""},
	{"view-two", []string{`CREATE VIEW vw AS WITH c AS (SELECT v AS v FROM u) SELECT v FROM c`, `CREATE VIEW vw2 AS SELECT v FROM (SELECT v FROM u)`}, ""},
	// The trigger's own table read through a CTE, by name and as new./old.
	{"own", []string{trig798("INSERT", "u", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c;`)}, ""},
	{"own-alias", []string{trig798("INSERT", "u", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c;`)}, ""},
	{"own-new", []string{trig798("INSERT", "u", `INSERT INTO log WITH c AS (SELECT new.v) SELECT v FROM c;`)}, ""},
	{"own-new-alias", []string{trig798("INSERT", "u", `INSERT INTO log WITH c AS (SELECT new.v AS v) SELECT v FROM c;`)}, ""},
	{"own-old", []string{trig798("DELETE", "u", `INSERT INTO log WITH c AS (SELECT old.v) SELECT v FROM c;`)}, ""},
	{"own-old-alias", []string{trig798("DELETE", "u", `INSERT INTO log WITH c AS (SELECT old.v AS v) SELECT v FROM c;`)}, ""},
	{"own-new-old-column-list", []string{trig798("UPDATE", "u", `INSERT INTO log WITH c(v) AS (SELECT new.v + old.v) SELECT v FROM c;`)}, ""},
	{"own-where-new", []string{trig798("UPDATE", "u", `INSERT INTO log WITH c AS (SELECT v AS v FROM u WHERE v <= new.v) SELECT v FROM c;`)}, ""},
	{"instead-of-alias", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log WITH c AS (SELECT v AS v FROM u WHERE v > new.a) SELECT v FROM c; END`}, ""},
	// A CTE column list naming the renamed column, beside the INSERT's own
	// column list, which C renames (TestR34VAlterTriggerCascade's
	// cte-collist).
	{"insert-column-list", []string{`CREATE TABLE t1(a UNIQUE, b)`, `CREATE TABLE t2(p)`, `CREATE TRIGGER tr AFTER INSERT ON t2 BEGIN INSERT INTO t1(a,b) WITH a(a) AS (SELECT new.p) SELECT a, a FROM a; END`}, `ALTER TABLE t1 RENAME COLUMN a TO aaa`},
}

// rename798Declined are shapes C answers that this engine still declines.
// Declining must leave the schema as it was.
var rename798Declined = []rename798Case{
	// A compound's ORDER BY expression naming a result alias of an arm that
	// resolves it: lookupName puts the alias's expression in its place, which
	// is not followed here.
	// A double-quoted name that is a string in the arm the term matches: C
	// rewrites it in single quotes (renameFixQuotes), which the quotefix pass
	// here, resolving a compound's ORDER BY against every arm at once, does not.
	{"order-by-expr-dq-string", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 'v'||a FROM t UNION SELECT v||1 FROM u ORDER BY "v"||a;`)}, ""},
	{"order-by-dq-string", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 'v' FROM t UNION SELECT v FROM u ORDER BY "v";`)}, ""},
	{"order-by-dq-view", []string{`CREATE VIEW vw AS SELECT 'v' FROM t UNION SELECT v FROM u ORDER BY "v"`}, ""},
	{"order-by-expr-other-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v+1 AS a FROM u UNION SELECT v FROM c ORDER BY v+a;`)}, ""},
	// A derived table over a parenthesized join: its columns are not modelled.
	{"nested-from-star", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM (SELECT * FROM t JOIN (c JOIN log));`)}, ""},
}

// rename798Refused are shapes where C fails the ALTER with an error this
// engine does not produce, so it declines: a reference into a parenthesized
// join inside a CTE body, whose enclosing names the nested-FROM port does not
// know.
var rename798Refused = []rename798Case{
	{"nested-in-cte", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT u.v AS v FROM t JOIN (u JOIN log)) SELECT v FROM c;`)}, ""},
}

// rename819Served are #819's shapes, which C answers by its error or its
// rewrite: a USING list (never renamed), a view beside the derived table, an
// INSTEAD OF trigger the rename breaks, a compound's ORDER BY and a
// parenthesized join.
var rename819Served = []rename798Case{
	{"using", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u), d AS (SELECT v AS v FROM u) SELECT v FROM c JOIN d USING(v);`)}, ""},
	{"using-qualified", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u), d AS (SELECT v AS v FROM u) SELECT c.v + d.v FROM c JOIN d USING(v);`)}, ""},
	{"using-left", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u), d AS (SELECT v AS v FROM u) SELECT v FROM c LEFT JOIN d USING(v);`)}, ""},
	{"using-right", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u), d AS (SELECT v AS v FROM u) SELECT v FROM c RIGHT JOIN d USING(v);`)}, ""},
	{"using-full", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u), d AS (SELECT v AS v FROM u) SELECT v FROM c FULL JOIN d USING(v);`)}, ""},
	{"using-multi", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v, 1 AS k FROM u), d AS (SELECT v AS v, 1 AS k FROM u) SELECT v + k FROM c JOIN d USING(k, v);`)}, ""},
	{"using-other-name", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v, 1 AS k FROM u), d AS (SELECT 1 AS k) SELECT v FROM c JOIN d USING(k);`)}, ""},
	{"using-column-list", []string{trig798("INSERT", "t", `INSERT INTO log WITH c(v) AS (SELECT v FROM u), d(v) AS (SELECT v FROM u) SELECT v FROM c JOIN d USING(v);`)}, ""},
	{"using-base-left", []string{`CREATE TABLE u2(v)`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM u2 JOIN c USING(v);`)}, ""},
	{"using-base-right", []string{`CREATE TABLE u2(v)`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c RIGHT JOIN u2 USING(v);`)}, ""},
	{"using-base-qualified", []string{`CREATE TABLE u2(v)`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT u2.v + c.v FROM u2 JOIN c USING(v);`)}, ""},
	{"using-subqueries", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v FROM (SELECT v AS v FROM u) JOIN (SELECT v AS v FROM u) USING(v);`)}, ""},
	{"using-view-item", []string{`CREATE VIEW vv AS SELECT v AS v FROM u`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c JOIN vv USING(v);`)}, ""},
	{"using-in-view", []string{`CREATE VIEW vw AS WITH c AS (SELECT v AS v FROM u), d AS (SELECT v AS v FROM u) SELECT v FROM c JOIN d USING(v)`}, ""},
	{"using-nested", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (WITH d AS (SELECT v AS v FROM u) SELECT d.v FROM d JOIN d AS e USING(v)) SELECT v FROM c;`)}, ""},
	{"using-nested-lost", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (WITH d AS (SELECT v FROM u) SELECT v FROM d) SELECT v FROM c JOIN c AS e USING(v);`)}, ""},
	{"natural", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u), d AS (SELECT v AS v FROM u) SELECT v FROM c NATURAL JOIN d;`)}, ""},
	// A view beside the derived table: a reference to its column is the
	// view's, which the rename leaves alone.
	{"view-in-scope", []string{`CREATE VIEW vv AS SELECT v AS q FROM u`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c, vv;`)}, ""},
	{"view-in-scope-qualified", []string{`CREATE VIEW vv AS SELECT v AS q FROM u`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT c.v + vv.q FROM c, vv;`)}, ""},
	{"view-alias", []string{`CREATE VIEW vv AS SELECT v AS v FROM u`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT c.v + vv.v FROM c, vv;`)}, ""},
	{"view-bare", []string{`CREATE VIEW vv AS SELECT v FROM u`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT c.v + vv.v FROM c, vv;`)}, ""},
	{"view-star", []string{`CREATE VIEW vv AS SELECT * FROM u`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT vv.v FROM c, vv;`)}, ""},
	{"view-column-list", []string{`CREATE VIEW vv(v) AS SELECT v FROM u`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT vv.v + c.v FROM c, vv;`)}, ""},
	{"view-in-view", []string{`CREATE VIEW vv AS SELECT v AS q FROM u`, `CREATE VIEW vw AS WITH c AS (SELECT v AS v FROM u) SELECT v FROM c, vv`}, ""},
	{"view-in-cte", []string{`CREATE VIEW vv AS SELECT v AS v FROM u`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u), d AS (SELECT vv.v FROM vv) SELECT c.v + d.v FROM c, d;`)}, ""},
	// An INSTEAD OF trigger is re-resolved after the rename like any other.
	{"instead-of", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c; END`}, ""},
	{"instead-of-qualified", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log WITH c AS (SELECT v FROM u) SELECT c.v FROM c; END`}, ""},
	{"instead-of-derived", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log SELECT v FROM (SELECT v FROM u); END`}, ""},
	{"instead-of-new", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log WITH c AS (SELECT v FROM u WHERE v > new.a) SELECT v FROM c; END`}, ""},
	{"instead-of-old", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF DELETE ON vv BEGIN INSERT INTO log WITH c AS (SELECT v FROM u WHERE v > old.a) SELECT v FROM c; END`}, ""},
	{"instead-of-update", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF UPDATE ON vv BEGIN UPDATE log SET x = (SELECT max(v) FROM (SELECT v FROM u)); END`}, ""},
	{"instead-of-when", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv WHEN (SELECT max(v) FROM (SELECT v FROM u)) > 0 BEGIN INSERT INTO log VALUES(new.a); END`}, ""},
	{"instead-of-plain", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log SELECT v FROM u; END`}, ""},
	{"instead-of-view-body", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE VIEW vb AS SELECT v FROM u`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log SELECT v FROM vb; END`}, ""},
	{"instead-of-new-renamed", []string{`CREATE VIEW vv AS SELECT v FROM u`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT new.v + v FROM c; END`}, ""},
	{"instead-of-new-kept", []string{`CREATE VIEW vv AS SELECT v AS v FROM u`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT new.v + v FROM c; END`}, ""},
	// The first object to fail in creation order is the one C reports.
	{"instead-of-first", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c; END`, `CREATE TRIGGER tr2 AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c; END`}, ""},
	{"instead-of-second", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr2 AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c; END`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c; END`}, ""},
	{"instead-of-before-view", []string{`CREATE VIEW vv AS SELECT a FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vv BEGIN INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c; END`, `CREATE VIEW vw AS WITH c AS (SELECT v FROM u) SELECT v FROM c`}, ""},
	// A USING list the rename leaves naming a column one side lacks: C's
	// re-check fails it ("cannot join using column v - column not present in
	// both tables"), unless another item on the left still has it.
	{"using-lost", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u), d AS (SELECT v AS v FROM u) SELECT d.v FROM c JOIN d USING(v);`)}, ""},
	{"using-renamed", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT c.v FROM c JOIN u USING(v);`)}, ""},
	{"using-renamed-left", []string{`CREATE TABLE u2(v)`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT c.v FROM u JOIN c USING(v);`)}, ""},
	{"using-inner-base", []string{`CREATE TABLE u2(v)`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u2 JOIN u USING(v)) SELECT v FROM c;`)}, ""},
	{"using-view-bare", []string{`CREATE VIEW vv AS SELECT v FROM u`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c JOIN vv USING(v);`)}, ""},
	{"using-plain", []string{`CREATE TABLE u2(v)`, trig798("INSERT", "t", `INSERT INTO log SELECT v FROM u JOIN u2 USING(v);`)}, ""},
	{"using-plain-view", []string{`CREATE TABLE u2(v)`, `CREATE VIEW vw AS SELECT v FROM u2 JOIN u USING(v)`}, ""},
	{"using-plain-left", []string{`CREATE TABLE u2(v)`, trig798("INSERT", "t", `INSERT INTO log SELECT v FROM u LEFT JOIN u2 USING(v);`)}, ""},
	{"using-plain-natural", []string{`CREATE TABLE u2(v)`, trig798("INSERT", "t", `INSERT INTO log SELECT v FROM u NATURAL JOIN u2;`)}, ""},
	{"using-plain-three", []string{`CREATE TABLE u2(v)`, `CREATE TABLE u3(v)`, trig798("INSERT", "t", `INSERT INTO log SELECT u2.v FROM u2, u JOIN u3 USING(v);`)}, ""},
	{"using-plain-delete", []string{`CREATE TABLE u2(v)`, trig798("DELETE", "t", `DELETE FROM log WHERE x IN (SELECT v FROM u JOIN u2 USING(v));`)}, ""},
	{"using-plain-update-from", []string{`CREATE TABLE u2(v)`, trig798("INSERT", "t", `UPDATE log SET x = u.v FROM u JOIN u2 USING(v);`)}, ""},
	{"using-plain-rename-other", []string{`CREATE TABLE u2(v)`, trig798("INSERT", "t", `INSERT INTO log SELECT v FROM u JOIN u2 USING(v);`)}, `ALTER TABLE u2 RENAME COLUMN v TO w`},
	{"using-plain-view-natural", []string{`CREATE TABLE u2(v)`, `CREATE VIEW vw AS SELECT v FROM u2 NATURAL JOIN u`}, ""},
	{"using-plain-view-right", []string{`CREATE TABLE u2(v)`, `CREATE VIEW vw AS SELECT v FROM u2 RIGHT JOIN u USING(v)`}, ""},
	{"using-lost-view", []string{`CREATE VIEW vw AS WITH c AS (SELECT v FROM u), d AS (SELECT v AS v FROM u) SELECT d.v FROM c JOIN d USING(v)`}, ""},
	{"using-lost-other-left", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u), d AS (SELECT v AS v FROM u) SELECT e.v FROM d AS e, c JOIN d USING(v);`)}, ""},
	{"using-lost-left-second", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u), d AS (SELECT v AS v FROM u) SELECT e.v FROM c, d AS e JOIN d USING(v);`)}, ""},
	{"using-lost-subquery", []string{trig798("INSERT", "t", `INSERT INTO log SELECT d.v FROM (SELECT v FROM u) AS c JOIN (SELECT v AS v FROM u) AS d USING(v);`)}, ""},
	{"using-lost-natural", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u), d AS (SELECT v AS v FROM u) SELECT d.v FROM c NATURAL JOIN d;`)}, ""},
	{"using-lost-left-join", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u), d AS (SELECT v AS v FROM u) SELECT d.v FROM c LEFT JOIN d USING(v);`)}, ""},
	{"using-lost-update", []string{trig798("INSERT", "t", `UPDATE log SET x = (WITH c AS (SELECT v FROM u), d AS (SELECT v AS v FROM u) SELECT d.v FROM c JOIN d USING(v));`)}, ""},
	// A compound's ORDER BY expression binds in the first arm, from the left,
	// whose FROM resolves it and whose result list holds an equal expression
	// (resolveOrderByTermToExprList, sqlite3ExprCompare).
	{"order-by-expr", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v+1 FROM u UNION SELECT v FROM c ORDER BY v+1;`)}, ""},
	{"order-by-expr-second", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c UNION SELECT v+1 FROM u ORDER BY v+1;`)}, ""},
	{"order-by-expr-derived", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v+1 FROM c UNION SELECT v+1 FROM u ORDER BY v+1;`)}, ""},
	{"order-by-expr-skip", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT a FROM t UNION SELECT v+1 FROM c UNION SELECT v+1 FROM u ORDER BY v+1;`)}, ""},
	{"order-by-expr-skip-base", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT a FROM t UNION SELECT v+1 FROM u UNION SELECT v+1 FROM c ORDER BY v+1;`)}, ""},
	{"order-by-expr-differs", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v+2 FROM u UNION SELECT v+1 FROM c ORDER BY v+1;`)}, ""},
	{"order-by-expr-term-collate", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v||'' FROM u UNION SELECT v FROM c ORDER BY (v||'') COLLATE nocase DESC;`)}, ""},
	{"order-by-expr-func", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT abs(v) FROM u UNION SELECT v FROM c ORDER BY ABS(v);`)}, ""},
	{"order-by-expr-real", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v*1.0 FROM u UNION SELECT v*1.00 FROM c ORDER BY v*1.00;`)}, ""},
	{"order-by-expr-int-real", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v*1 FROM u UNION SELECT v*1.0 FROM c ORDER BY v*1.0;`)}, ""},
	{"order-by-expr-hex", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v+0x10 FROM u UNION SELECT v FROM c ORDER BY v+16;`)}, ""},
	{"order-by-expr-string", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v||'a' FROM u UNION SELECT v||'A' FROM c ORDER BY v||'A';`)}, ""},
	{"order-by-expr-lost", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v+1 FROM c UNION ALL SELECT 2 ORDER BY v+1;`)}, ""},
	{"order-by-expr-two", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v*v FROM c UNION SELECT v*v FROM u ORDER BY v*v;`)}, ""},
	{"order-by-expr-unary", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT -v FROM u UNION SELECT v FROM c ORDER BY -v;`)}, ""},
	{"order-by-expr-view", []string{`CREATE VIEW vw AS WITH c AS (SELECT v AS v FROM u) SELECT v FROM c UNION SELECT v+1 FROM u ORDER BY v+1`}, ""},
	{"order-by-expr-in-cte", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v+1 AS k FROM u UNION SELECT v FROM u ORDER BY v+1) SELECT k FROM c;`)}, ""},
	{"order-by-expr-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT 1 AS v FROM t UNION SELECT v+1 FROM u ORDER BY v+1;`)}, ""},
	// The term names another column too: each name resolves in the arm, and
	// an arm that leaves one unresolved does not match.
	{"order-by-expr-other-name", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v+a FROM u, t UNION SELECT v FROM c ORDER BY v+a;`)}, ""},
	{"order-by-expr-other-second", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c UNION SELECT v+a FROM u, t ORDER BY v+a;`)}, ""},
	{"order-by-expr-other-derived", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v+a FROM u, t UNION SELECT v+x FROM c, log ORDER BY v+x;`)}, ""},
	{"order-by-expr-other-qualified", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v+a FROM u, t UNION SELECT v FROM c ORDER BY u.v+t.a;`)}, ""},
	{"order-by-expr-other-cte", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v, 1 AS k FROM u) SELECT v*k FROM c UNION SELECT v FROM u ORDER BY v*k;`)}, ""},
	{"order-by-expr-other-lost", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v, 1 AS k FROM u) SELECT v*k FROM c UNION SELECT v FROM u ORDER BY v*k;`)}, ""},
	{"order-by-expr-other-differs", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v+a FROM u, t UNION SELECT a+v FROM c, t ORDER BY a+v;`)}, ""},
	{"order-by-expr-other-view", []string{`CREATE VIEW vw AS WITH c AS (SELECT v AS v FROM u) SELECT v FROM c UNION SELECT v-a FROM u, t ORDER BY v-a`}, ""},
	// A double-quoted name is the column where an arm resolves it, and a
	// string where it does not.
	{"order-by-expr-dq", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT "v"+1 FROM u UNION SELECT v FROM c ORDER BY "v"+1;`)}, ""},
	{"order-by-expr-dq-plain", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v+1 FROM u UNION SELECT v FROM c ORDER BY "v"+1;`)}, ""},
	{"order-by-expr-dq-string-later", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 'x'||1 FROM t UNION SELECT v||1 FROM u ORDER BY "v"||1;`)}, ""},
	{"order-by-dq", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v FROM u UNION SELECT 1 ORDER BY "v";`)}, ""},
	{"order-by-dq-later", []string{trig798("INSERT", "t", `INSERT INTO log SELECT 1 FROM t UNION SELECT v FROM u ORDER BY "v";`)}, ""},
	// CAST, comparisons, NOT, IS NULL, BETWEEN, IN lists and CASE compare as
	// C's nodes do.
	{"order-by-expr-cast", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT CAST(v AS TEXT) FROM u UNION SELECT v FROM c ORDER BY CAST(v AS TEXT);`)}, ""},
	{"order-by-expr-cast-tok", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT CAST(v AS text) FROM u UNION SELECT CAST(v AS TEXT) FROM c ORDER BY CAST(v AS TEXT);`)}, ""},
	{"order-by-expr-compare", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v>1 FROM u UNION SELECT v FROM c ORDER BY v>1;`)}, ""},
	{"order-by-expr-eq", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v==1 FROM u UNION SELECT v FROM c ORDER BY v=1;`)}, ""},
	{"order-by-expr-compare-differs", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v<1 FROM u UNION SELECT v>1 FROM c ORDER BY v>1;`)}, ""},
	{"order-by-expr-not", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT NOT v FROM u UNION SELECT v FROM c ORDER BY NOT v;`)}, ""},
	{"order-by-expr-isnull", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v IS NULL FROM u UNION SELECT v FROM c ORDER BY v ISNULL;`)}, ""},
	{"order-by-expr-between", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT NOT v BETWEEN 1 AND 2 FROM u UNION SELECT v FROM c ORDER BY v NOT BETWEEN 1 AND 2;`)}, ""},
	{"order-by-expr-in", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v IN (1,2) FROM u UNION SELECT v FROM c ORDER BY v IN (1,2);`)}, ""},
	{"order-by-expr-in-differs", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v IN (1,2) FROM u UNION SELECT v IN (1,2,3) FROM c ORDER BY v IN (1,2,3);`)}, ""},
	{"order-by-expr-case", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT CASE v WHEN 1 THEN 'a' ELSE 'b' END FROM u UNION SELECT v FROM c ORDER BY CASE v WHEN 1 THEN 'a' ELSE 'b' END;`)}, ""},
	{"order-by-expr-case-else", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT CASE WHEN v THEN 1 END FROM u UNION SELECT CASE WHEN v THEN 1 ELSE NULL END FROM c ORDER BY CASE WHEN v THEN 1 ELSE NULL END;`)}, ""},
	// A compound's ORDER BY term matches an arm's alias or "*" name, which
	// renames nothing, or the first arm whose result reads the column it
	// resolves to there.
	{"order-by-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c UNION SELECT v FROM c ORDER BY v;`)}, ""},
	{"order-by-lost", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c UNION ALL SELECT 1 ORDER BY v;`)}, ""},
	{"order-by-base-first", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM u UNION SELECT v FROM c ORDER BY v;`)}, ""},
	{"order-by-derived-first", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c UNION SELECT v FROM u ORDER BY v;`)}, ""},
	{"order-by-ordinal", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c UNION SELECT v FROM u ORDER BY 1;`)}, ""},
	{"order-by-collate", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM u UNION SELECT v FROM c ORDER BY v COLLATE nocase;`)}, ""},
	{"order-by-desc", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM u UNION SELECT v FROM c ORDER BY v DESC;`)}, ""},
	{"order-by-qualified", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT c.v FROM c UNION SELECT v FROM u ORDER BY c.v;`)}, ""},
	{"order-by-qualified-base", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT u.v FROM u UNION SELECT v FROM c ORDER BY u.v;`)}, ""},
	{"order-by-second-arm", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT 1 FROM c UNION SELECT v FROM u ORDER BY v;`)}, ""},
	{"order-by-second-arm-qualified", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT 1 FROM c UNION SELECT c.v FROM c ORDER BY c.v;`)}, ""},
	{"order-by-first-resolves", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT 1 FROM u UNION SELECT v FROM c ORDER BY v;`)}, ""},
	{"order-by-other-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v AS z FROM u UNION SELECT v FROM c ORDER BY v;`)}, ""},
	{"order-by-third-arm", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT 1 FROM c UNION SELECT 2 FROM c UNION SELECT v FROM u ORDER BY v;`)}, ""},
	{"order-by-star", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT * FROM c UNION SELECT v FROM u ORDER BY v;`)}, ""},
	{"order-by-star-base", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT * FROM u UNION SELECT v FROM c ORDER BY v;`)}, ""},
	{"order-by-two-terms", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v, 1 FROM u UNION SELECT v, 2 FROM c ORDER BY 2, v;`)}, ""},
	{"order-by-limit", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM c UNION ALL SELECT v FROM u ORDER BY v LIMIT 3;`)}, ""},
	{"order-by-in-cte", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u UNION SELECT v FROM u ORDER BY v) SELECT v FROM c;`)}, ""},
	{"order-by-in-cte-alias", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u UNION SELECT v FROM u ORDER BY v) SELECT v FROM c;`)}, ""},
	{"order-by-subquery", []string{trig798("INSERT", "t", `INSERT INTO log SELECT (WITH c AS (SELECT v AS v FROM u) SELECT v FROM u UNION SELECT v FROM c ORDER BY v LIMIT 1);`)}, ""},
	{"order-by-nested", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT * FROM (SELECT v AS v FROM u UNION SELECT v FROM u ORDER BY v)) SELECT v FROM c;`)}, ""},
	{"order-by-nested-qualified", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u), d AS (SELECT 1 FROM c UNION SELECT u.v FROM u ORDER BY u.v) SELECT c.v FROM c, d;`)}, ""},
	{"order-by-view", []string{`CREATE VIEW vw AS WITH c AS (SELECT v AS v FROM u) SELECT v FROM u UNION SELECT v FROM c ORDER BY v`}, ""},
	{"order-by-view-derived", []string{`CREATE VIEW vw AS SELECT v FROM (SELECT v AS v FROM u UNION SELECT 2 ORDER BY v)`}, ""},
	// A parenthesized join: one leading the FROM is spliced flat; any other is
	// a nested subquery only its own alias reaches.
	// A reference into one fails C's renaming parse before the rename (#842).
	{"nested-bare", []string{trig798("INSERT", "t", `INSERT INTO log SELECT v FROM t JOIN (u JOIN log);`)}, ""},
	{"nested-qualified", []string{trig798("INSERT", "t", `INSERT INTO log SELECT u.v FROM t JOIN (u JOIN log);`)}, ""},
	{"nested-cte", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM t JOIN (c JOIN log);`)}, ""},
	{"nested-cte-qualified", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT c.v FROM t JOIN (c JOIN log);`)}, ""},
	{"paren-leading", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT v FROM (c JOIN t);`)}, ""},
	{"paren-leading-qualified", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT c.v FROM (c JOIN t);`)}, ""},
	{"paren-leading-lost", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM (c JOIN t);`)}, ""},
	{"paren-beside", []string{trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT c.v FROM c, (t JOIN log);`)}, ""},
	{"paren-alias", []string{`CREATE TABLE u2(v)`, `INSERT INTO u2 VALUES(7)`, trig798("INSERT", "t", `INSERT INTO log WITH c AS (SELECT v AS v FROM u) SELECT j.v + c.v FROM c, (u2 JOIN t) AS j;`)}, ""},
	{"paren-in-view", []string{`CREATE VIEW vw AS WITH c AS (SELECT v AS v FROM u) SELECT c.v FROM c, (t JOIN log)`}, ""},
}

var rename798Setup = []string{
	`CREATE TABLE t(a)`, `CREATE TABLE u(v)`, `CREATE TABLE log(x)`,
	`INSERT INTO u VALUES(1),(2)`, `INSERT INTO t VALUES(5)`,
}

// rename798Stmts is the case's DDL, the ALTER, the schema text it leaves, and
// every trigger and view fired or read afterwards.
func rename798Stmts(tc rename798Case) []string {
	alter := tc.alter
	if alter == "" {
		alter = `ALTER TABLE u RENAME COLUMN v TO w`
	}
	stmts := append(append([]string{}, rename798Setup...), tc.ddl...)
	stmts = append(stmts, alter, `SELECT name, sql FROM sqlite_schema ORDER BY name`,
		`INSERT INTO t VALUES(3)`,
		`UPDATE t SET a = a + 1`,
		`INSERT INTO u VALUES(4)`,
		`UPDATE u SET rowid = rowid + 10 WHERE rowid = 1`,
		`DELETE FROM u WHERE rowid = 2`,
		`DELETE FROM t WHERE a = 4`,
		`SELECT x FROM log ORDER BY rowid`,
	)
	for _, s := range tc.ddl {
		switch {
		case strings.HasPrefix(s, "CREATE VIEW vw2 "):
			stmts = append(stmts, `SELECT * FROM vw2`)
		case strings.HasPrefix(s, "CREATE VIEW vw "):
			stmts = append(stmts, `SELECT * FROM vw`)
		case strings.HasPrefix(s, "CREATE VIEW vv "):
			stmts = append(stmts, `INSERT INTO vv VALUES(3)`, `SELECT x FROM log ORDER BY rowid`)
		case strings.HasPrefix(s, "CREATE TABLE t2"):
			stmts = append(stmts, `INSERT INTO t2 VALUES(7)`, `SELECT * FROM t1`)
		}
	}
	return stmts
}

// rename798Run runs stmts on db, one result per statement with the error's
// text, which differ does not compare.
func rename798Run(db *sql.DB, stmts []string) []string {
	out := make([]string, len(stmts))
	for i, s := range stmts {
		if strings.HasPrefix(s, "SELECT") {
			out[i] = boundRows(db, s)
			continue
		}
		if _, err := db.Exec(s); err != nil {
			out[i] = "ERR:" + boundErrShort(err)
		}
	}
	return out
}

func rename798Pair(t *testing.T) (*sql.DB, *sql.DB) {
	t.Helper()
	c, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	m, err := sql.Open("sqlite", t.TempDir()+"/r.db")
	if err != nil {
		t.Fatal(err)
	}
	c.SetMaxOpenConns(1)
	m.SetMaxOpenConns(1)
	t.Cleanup(func() { c.Close(); m.Close() })
	return c, m
}

// TestRenameColumnThroughCTE798 is #798: RENAME COLUMN of a column a trigger
// or view reads through a derived table that outputs a column of the same
// name gives C's result -- its error, or its rewritten text and what the
// object then does -- where it used to be declined.
func TestRenameColumnThroughCTE798(t *testing.T) {
	runRename798(t, "rename798-", rename798Served)
}

// runRename798 compares each case with C: differ's result kinds, then every
// statement's result and error text, JIT on and off.
func runRename798(t *testing.T, prefix string, cases []rename798Case) {
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmts := rename798Stmts(tc)
			differ(t, prefix+tc.name, stmts)
			withAndWithoutJIT(t, func(t *testing.T) {
				c, m := rename798Pair(t)
				want, got := rename798Run(c, stmts), rename798Run(m, stmts)
				for i := range stmts {
					if want[i] != got[i] {
						t.Errorf("%s\n  cgo:   %s\n  musql: %s", stmts[i], want[i], got[i])
					}
				}
			})
		})
	}
}

// TestRenameColumnThroughCTE798Declined pins the shapes still declined: the
// ALTER is refused as unsupported and changes nothing, so the schema is the
// one C had before its own ALTER, and never a different rewrite.
func TestRenameColumnThroughCTE798Declined(t *testing.T) {
	runRename798Declined(t, rename798Declined)
	runRename798Declined(t, rename798Refused)
}

// TestRenameColumnThroughCTE819 is #819: the shapes #798 left declined.
func TestRenameColumnThroughCTE819(t *testing.T) {
	runRename798(t, "rename819-", rename819Served)
}

func runRename798Declined(t *testing.T, cases []rename798Case) {
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withAndWithoutJIT(t, func(t *testing.T) {
				_, m := rename798Pair(t)
				before := append(append([]string{}, rename798Setup...), tc.ddl...)
				schema := `SELECT name, sql FROM sqlite_schema ORDER BY name`
				rename798Run(m, before)
				want := boundRows(m, schema)
				stmts := rename798Stmts(tc)[len(before):]
				got := rename798Run(m, stmts[:2])
				if !strings.Contains(got[0], "unsupported") {
					t.Fatalf("%s: want a decline, got %q", stmts[0], got[0])
				}
				if got[1] != want {
					t.Errorf("schema changed by a declined ALTER\n  before: %s\n  after:  %s", want, got[1])
				}
			})
		})
	}
}
