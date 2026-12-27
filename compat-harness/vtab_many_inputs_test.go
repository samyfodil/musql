package compat

import (
	"encoding/json"
	"testing"
)

// A table-valued function's hidden columns are its inputs, and C takes them
// from every equality the statement writes on one: an IN runs the function once
// for each value (engine/vtab_input_terms.go).

var vtabInputsSetup = []string{
	`CREATE TABLE t(id INTEGER PRIMARY KEY, a, b)`,
	`INSERT INTO t VALUES (1,'[1,2]','[3]'),(2,'[4]','[4]'),(3,NULL,'[5]'),(4,'[]','{"x":7}')`,
	// n's index holds everything a read of k and x needs, so C walks it.
	`CREATE TABLE n(k INTEGER PRIMARY KEY, x, y)`,
	`INSERT INTO n VALUES (1,'[5,6]','[1]'),(2,'[3]','[2,1]'),(3,NULL,'[7]'),(4,'[5,6]','[5,6]')`,
	`CREATE INDEX nx ON n(x)`,
	`CREATE TABLE w(json, root)`,
	`INSERT INTO w VALUES('[1,2]','$'),('{"a":[8,9]}','$.a'),('[1,2]','$[1]')`,
	`CREATE TABLE nm(nm TEXT, o TEXT)`,
	`INSERT INTO nm VALUES('t','n'),('n','w'),('zz','t')`,
	`CREATE INDEX nmi ON nm(nm)`,
	`CREATE VIRTUAL TABLE tok USING fts3tokenize(simple)`,
	`CREATE TABLE log(k, v)`,
	`CREATE TABLE f(a, b)`,
}

func vtabInputsLikeC(t *testing.T, stmts ...string) {
	t.Helper()
	all := append(append([]string{}, vtabInputsSetup...), stmts...)
	cgo, mush := run(t, "cgo", all), run(t, "musql", all)
	for i, s := range all {
		if i < len(vtabInputsSetup) && cgo[i]["kind"] == "error" {
			t.Fatalf("C SQLite refuses the setup %q: %v", s, cgo[i])
		}
		want, _ := json.Marshal(cgo[i])
		if got, _ := json.Marshal(mush[i]); string(got) != string(want) {
			t.Errorf("%s\n  C SQLite: %s\n  musql:    %s", s, want, got)
		}
	}
}

func TestFunctionRunsOnceForEachValueOfItsInput(t *testing.T) {
	vtabInputsLikeC(t,
		`SELECT count(*) FROM json_each WHERE json IN ('[1,2]','[3]')`,
		`SELECT count(*) FROM json_each WHERE json='[1,2]' OR json='[3]'`,
		`SELECT rowid, * FROM json_each WHERE json IN ('[1,2]','[3]')`,
		`SELECT value, json FROM json_each WHERE json IN ('[3]','[1,2]','[3]',NULL)`,
		`SELECT value FROM json_each WHERE json IN (NULL)`,
		`SELECT value FROM json_each WHERE json IN ()`,
		`SELECT value FROM json_each WHERE json IN (5,'6',5)`,
		`SELECT value FROM json_each WHERE json=5 OR json='5'`,
		`SELECT value FROM json_each WHERE json NOT IN ('[1,2]')`,
		`SELECT value FROM json_each WHERE json IN ('[1,2]','[3]') AND key=0`,
		`SELECT value FROM json_each WHERE (json='[1,2]' OR json='[3]') AND value>1`,
		`SELECT value FROM json_each WHERE json IN ('[1,2]','[3]') AND json IN ('[3]','[4]')`,
		`SELECT value FROM json_each WHERE json='[3]' AND json IN ('[1,2]','[3]')`,
		`SELECT value FROM json_each('[3]') WHERE json IN ('[1,2]','[3]')`,
		`SELECT value FROM json_each WHERE json COLLATE nocase IN ('["A"]','["a"]')`,
		`SELECT value, root FROM json_each WHERE json IN ('{"a":[1],"b":[2]}','{"a":[3]}') AND root IN ('$.a','$.b')`,
		`SELECT value FROM json_each WHERE json='{"a":[1],"b":[2]}' AND (root='$.b' OR root='$.a')`,
		`SELECT value FROM json_each WHERE (json,root)=('{"a":[1]}','$.a')`,
		`SELECT value FROM json_each WHERE (json,root) IN (VALUES('{"a":[1]}','$.a'),('[2]','$'))`,
		`SELECT value FROM json_each WHERE (json,root) IN (SELECT json, root FROM w)`,
		`SELECT value FROM json_each WHERE json IN (SELECT a FROM t)`,
		`SELECT value FROM json_each WHERE json IN (SELECT a FROM t UNION ALL SELECT b FROM t)`,
		`SELECT value FROM json_each WHERE json IN (VALUES('[3]'),('[1,2]'))`,
		`SELECT value FROM json_each WHERE json IN ('[3]','[1,2]') LIMIT 2`,
		`SELECT value FROM json_each WHERE json IN ('[3]','[1,2]') ORDER BY value DESC LIMIT 1 OFFSET 1`,
		`SELECT sum(value), max(json) FROM json_each WHERE json IN ('[3]','[1,2]')`,
		`SELECT value FROM json_each WHERE json IN ('[3]','[4]') UNION ALL SELECT value FROM json_each WHERE json IN ('[2]','[1]')`,

		`SELECT fullkey, atom FROM json_tree WHERE json IN ('[1,[2]]','{"a":3}')`,
		`SELECT atom FROM json_tree WHERE json='[1,2]' OR json='[3]'`,
		`SELECT value FROM jsonb_each WHERE json IN ('[1,2]','[3]')`,
		`SELECT atom FROM jsonb_tree WHERE json IN ('[1,2]','[3]') AND root='$[0]'`,

		`SELECT name FROM pragma_table_info WHERE arg IN ('t','n','zz')`,
		`SELECT name FROM pragma_table_info WHERE arg='t' OR arg='n'`,
		`SELECT name FROM pragma_table_info WHERE arg IN ('t','n') AND schema IN ('main','temp')`,
		`SELECT name FROM pragma_table_xinfo WHERE (arg,schema) IN (VALUES('t','main'))`,
		`SELECT name FROM pragma_index_list WHERE arg IN (SELECT name FROM sqlite_master)`,

		`SELECT * FROM tok WHERE input IN ('b a','c')`,
		`SELECT * FROM tok WHERE input='b a' OR input='c'`,
		`SELECT token FROM tok WHERE input IN (SELECT nm FROM nm)`,
	)
}

func TestFunctionTakesItsInputFromAJoinClause(t *testing.T) {
	vtabInputsLikeC(t,
		`SELECT t.id, e.value FROM t JOIN json_each ON json_each.json IN (t.a, t.b) JOIN json_each e USING(json)`,
		`SELECT t.id, e.value FROM t JOIN json_each e ON e.json IN (t.a, t.b)`,
		`SELECT t.id, e.value FROM t JOIN json_each e ON e.json=t.a`,
		`SELECT t.id, e.value FROM t, json_each e WHERE e.json IN (t.a, t.b, '[9]')`,
		`SELECT t.id, e.value FROM json_each e, t WHERE e.json IN (t.a, t.b)`,
		`SELECT t.id, e.value FROM t JOIN json_each e ON e.json IN (SELECT t.a)`,
		`SELECT t.id, e.value FROM t JOIN json_each e ON e.json IN (SELECT x FROM n WHERE n.k=t.id UNION SELECT t.b)`,
		`SELECT t.id, e.value FROM t JOIN json_each e ON e.json IN ('[3]','[1,2]') AND e.value=t.id`,
		`SELECT w.root, e.value FROM w JOIN json_each e USING(json)`,
		`SELECT w.root, e.value FROM w JOIN json_each e USING(json, root)`,
		`SELECT w.root, e.value FROM w JOIN json_each e ON (e.json, e.root) IN (SELECT w.json, w.root)`,
		`SELECT w.root, e.value FROM w JOIN json_each e ON e.json=w.json AND e.root IN (w.root,'$')`,
		`SELECT t.id, e.value, u.value FROM t JOIN json_each e ON e.json IN (t.a, t.b) JOIN json_tree u ON u.json IN (t.b)`,

		`SELECT t.id, e.value FROM t LEFT JOIN json_each e ON e.json IN (t.a, t.b)`,
		`SELECT t.id, e.value FROM t LEFT JOIN json_each e ON e.json=t.a AND e.value>1`,
		`SELECT t.id, e.value FROM t LEFT JOIN json_each e ON e.json IN ('[1]','[2]') AND e.value=t.id`,
		`SELECT t.id, e.value FROM t LEFT JOIN json_each e ON 1 WHERE e.json IN (t.a, t.b)`,
		`SELECT t.id, e.value FROM t LEFT JOIN json_each e ON 1 WHERE e.json='[1]'`,

		// A RIGHT JOIN leaves the functions before it their own ON. An IN makes it
		// an inner join, an equality with a virtual table's column does not.
		`SELECT e.value, t.id FROM json_each e RIGHT JOIN t ON 1 WHERE e.json='[1]'`,
		`SELECT e.value, t.id FROM json_each e RIGHT JOIN t ON 1 WHERE e.json IN ('[1]','[2]')`,
		`SELECT e.value, t.id FROM json_each e RIGHT JOIN t ON e.json=t.a`,
		`SELECT e.value, t.id, w.root FROM w JOIN json_each e ON e.json='[1]' RIGHT JOIN t ON e.value=t.id`,
		`SELECT p.name, t.id FROM pragma_table_info p RIGHT JOIN t ON 1 WHERE p.arg='zz'`,

		`SELECT id FROM t WHERE EXISTS (SELECT 1 FROM json_each WHERE json IN (t.a, t.b) AND value=4)`,
		`SELECT id FROM t WHERE id IN (SELECT value FROM json_each WHERE json IN ('[1]','[4]'))`,
		`SELECT id FROM t WHERE id IN (SELECT value FROM json_each WHERE json IN (t.a, t.b))`,
		`SELECT id, (SELECT group_concat(value) FROM json_each WHERE json IN (t.a, t.b)) FROM t`,
		`SELECT id, (SELECT value FROM json_each WHERE json IN (t.b, t.a) ORDER BY value DESC LIMIT 1) FROM t`,

		`SELECT nm.nm, p.name FROM nm JOIN pragma_table_info p ON p.arg IN (nm.nm, nm.o)`,
		`SELECT nm.nm, p.name FROM nm LEFT JOIN pragma_table_info p ON p.arg=nm.nm`,
		`SELECT m.name, l.name FROM sqlite_master m JOIN pragma_index_list l ON l.arg=m.name`,
		`SELECT nm.nm, k.token FROM nm JOIN tok k ON k.input IN (nm.nm, nm.o)`,
		`SELECT nm.nm, k.token FROM nm LEFT JOIN tok k ON k.input=nm.nm`,
	)
}

// The nesting and the walk are C's planner's: n's covering index when nothing
// else of n is read, the function first when n's key is its value.
func TestFunctionJoinReadsRowsInCsOrder(t *testing.T) {
	vtabInputsLikeC(t,
		`SELECT n.k, e.value FROM n, json_each(n.x) e`,
		`SELECT n.k, e.value FROM n, json_each(n.y) e`,
		`SELECT n.k, e.value FROM n, json_each e WHERE e.json=n.x`,
		`SELECT n.k, e.value FROM n JOIN json_each e ON e.json IN (n.x)`,
		`SELECT n.k, n.y, e.value FROM n JOIN json_each e ON e.json IN (n.x)`,
		`SELECT n.k, e.value FROM n, json_each e WHERE e.json IN ('[1,2]','[3]')`,
		`SELECT n.k, e.value FROM json_each('[1,2]') e, n`,
		`SELECT n.k, e.value FROM n, json_each('[2,1]') e WHERE n.k=e.value`,
		`SELECT n.k, e.value FROM n JOIN json_each e ON n.k=e.value AND e.json IN ('[2,1]','[4]')`,
		`SELECT n.k, e.value FROM n LEFT JOIN json_each(n.x) e`,
		`SELECT n.k, e.value FROM n LEFT JOIN json_each e ON e.json IN (n.x)`,
		`SELECT t.id, n.k, e.value FROM t JOIN n ON t.id=n.k JOIN json_each e ON e.json IN (n.x, t.a)`,
		`SELECT n.k, e.value FROM n, json_each(n.x) e LIMIT 2 OFFSET 1`,
		`SELECT group_concat(n.k||':'||e.value) FROM n, json_each e WHERE e.json IN (n.x, n.y)`,
		`SELECT DISTINCT e.value FROM n, json_each(n.x) e ORDER BY e.value`,
		// CROSS JOIN keeps the function inside n, and so does a LEFT JOIN: a
		// comparison with a virtual table's column does not make it an inner one.
		`SELECT n.k, e.value FROM n CROSS JOIN json_each('[1,2]') e WHERE e.value=n.k`,
		`SELECT n.k, e.value FROM n CROSS JOIN json_each e WHERE e.value=n.k AND e.json IN ('[1,2]','[4]')`,
		`SELECT n.k, e.value FROM n LEFT JOIN json_each('[1,2]') e WHERE e.value=n.k`,
		`SELECT n.k, e.value FROM n, json_each e WHERE e.json='[2]' AND e.json='[2]'`,
		`SELECT nm.nm, p.name FROM nm, pragma_table_info(nm.nm) p`,
		`SELECT nm.nm, k.token FROM nm, tok k WHERE k.input=nm.nm`,
	)
}

func TestWritesReadAFunctionOfManyInputs(t *testing.T) {
	vtabInputsLikeC(t,
		`UPDATE t SET b=(SELECT group_concat(value) FROM json_each WHERE json IN (t.a, t.b)) WHERE id<4`,
		`SELECT * FROM t`,
		`UPDATE n SET y=e.value FROM json_each e WHERE e.json IN ('[1,2]','[3]') AND n.k=e.value`,
		`SELECT * FROM n`,
		`DELETE FROM n WHERE k IN (SELECT value FROM json_each WHERE json='[1]' OR json='[4]')`,
		`SELECT * FROM n`,
		`INSERT INTO t(id, a) SELECT 10+value, json FROM json_each WHERE json IN ('[1,2]','[3]')`,
		`SELECT * FROM t`,
		// A trigger's body names the function as a table, and NEW's columns
		// have no affinity in an expression, so the OR is an IN.
		`CREATE TRIGGER f1 AFTER INSERT ON f BEGIN
			INSERT INTO log SELECT key, value FROM json_each WHERE json IN (NEW.a, NEW.b);
			INSERT INTO log SELECT 'or', value FROM json_each WHERE json=NEW.a OR json=NEW.b;
			DELETE FROM t WHERE id IN (SELECT value FROM json_each WHERE json=NEW.a);
		END`,
		`INSERT INTO f VALUES('[2,9]','[8]'),('[11]',NULL)`,
		`SELECT * FROM log`,
		`SELECT id FROM t`,
	)
}

// Where C reads the input from a clause this engine does not follow it into, or
// runs each side of an OR and drops the rows whose rowid a side before it gave,
// the statement is refused: it gave no row, silently.
func TestFunctionInputIsRefusedWhereItIsNotRead(t *testing.T) {
	queries := []string{
		`SELECT value FROM json_each WHERE (json='[1,2]' AND key=1) OR (json='[3]' AND key=0)`,
		`SELECT t.id, e.value FROM t, json_each e WHERE e.json=t.a OR e.json=t.b`,
		`SELECT t.id, e.value FROM t RIGHT JOIN json_each e ON e.json=t.a`,
		`SELECT t.id, e.value FROM t RIGHT JOIN json_each e ON t.id=e.value WHERE e.json='[1,9]'`,
		`SELECT t.id, e.value FROM t JOIN (n JOIN json_each e ON e.json=n.x) ON t.id=n.k`,
		`SELECT t.id, e.value FROM t JOIN (n LEFT JOIN json_each e ON e.json=n.x) ON t.id=n.k`,
	}
	all := append(append([]string{}, vtabInputsSetup...), queries...)
	cgo, mush := run(t, "cgo", all), run(t, "musql", all)
	for i := len(vtabInputsSetup); i < len(all); i++ {
		if rows, _ := cgo[i]["rows"].([]any); len(rows) == 0 {
			t.Errorf("%s: C SQLite gives no row (%v)", all[i], cgo[i])
		}
		if mush[i]["kind"] != "error" {
			t.Errorf("%s: musql answers %v; compare it with C SQLite's rows instead", all[i], mush[i])
		}
	}
}
