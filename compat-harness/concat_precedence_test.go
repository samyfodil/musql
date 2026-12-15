// "||", "->" and "->>" share a tier tighter than "* / %", which is tighter
// than "+ -", then "& | << >>", then the comparisons (parse.y). So
// "2 * 3 || 4" is 68, "1 + 2 || 3" is 24, "'[1,' || '2]' -> 1" is '2'.
package compat

import (
	"fmt"
	"strings"
	"testing"
)

var concatPrecedenceOthers = []string{
	"*", "/", "%", "+", "-", "&", "|", "<<", ">>",
	"=", "==", "<>", "!=", "<", "<=", ">", ">=", "IS", "IS NOT",
	"AND", "OR", "LIKE", "GLOB",
}

func TestConcatPrecedenceOperatorPairs(t *testing.T) {
	triples := [][3]string{
		{"2", "3", "4"},
		{"3.5", "'4'", "2"},
		{"'7'", "x'35'", "'x'"},
		{"NULL", "2", "3"},
		{"10", "7", "'x'"},
		{"'1e2'", "3", "-1"},
		{"x'3132'", "0.5", "NULL"},
	}
	var stmts []string
	for _, o := range concatPrecedenceOthers {
		var cols []string
		for _, v := range triples {
			cols = append(cols,
				fmt.Sprintf("%s %s %s || %s", v[0], o, v[1], v[2]),
				fmt.Sprintf("%s || %s %s %s", v[0], v[1], o, v[2]),
				fmt.Sprintf("typeof(%s %s %s || %s)", v[0], o, v[1], v[2]),
				fmt.Sprintf("typeof(%s || %s %s %s)", v[0], v[1], o, v[2]))
		}
		stmts = append(stmts, "SELECT "+strings.Join(cols, ", "))
	}
	jsonPairs := [][3]string{
		{`'{"a":2,"b":"x","c":3.5,"d":null}'`, "'$.a'", "3"},
		{`'{"a":2,"b":"x","c":3.5,"d":null}'`, "'$.b'", "'4'"},
		{`'{"a":2,"b":"x","c":3.5,"d":null}'`, "'c'", "2.5"},
		{`'{"a":2,"b":"x","c":3.5,"d":null}'`, "'$.d'", "x'35'"},
		{`'[5,"6",7.5]'`, "1", "NULL"},
		{`'[5,"6",7.5]'`, "0", "'7'"},
	}
	for _, arrow := range []string{"->", "->>"} {
		for _, o := range concatPrecedenceOthers {
			var cols []string
			for _, v := range jsonPairs {
				cols = append(cols,
					fmt.Sprintf("%s %s %s %s %s", v[0], arrow, v[1], o, v[2]),
					fmt.Sprintf("%s %s %s %s %s", v[2], o, v[0], arrow, v[1]),
					fmt.Sprintf("typeof(%s %s %s %s %s)", v[0], arrow, v[1], o, v[2]))
			}
			stmts = append(stmts, "SELECT "+strings.Join(cols, ", "))
		}
	}
	stmts = append(stmts,
		// The three tight operators against each other: one tier, left to right.
		`SELECT '[1,' || '2]' -> 1, '[1,' || '2]' ->> 1, '{"a":' || '"q"}' ->> 'a' || 'z'`,
		`SELECT '{"a":[4,5]}' -> 'a' -> 1, '{"a":[4,5]}' -> 'a' ->> 1, '{"a":[4,5]}' ->> 'a' || 'x'`,
		`SELECT '[1,' || '2]' -> 0 || 3, typeof('[1,' || '2]' ->> 0 || 3)`,
		`SELECT 'x' || '[9]' -> 0`,
		`SELECT 2 * 3 || 4, 1 + 2 || 3, 10 % 7 || 'x', 6 / 2 || 1, 9 - 1 || 2`,
		`SELECT 1 || 2 * 3 || 4, 2 * 3 || 4 * 5, 1 + 2 || 3 + 4, 1 - 2 || 3 - 4, 2 * 3 || 4 + 5 * 6 || 7`,
		`SELECT 1 << 2 || 3, 1 | 2 || 3, 6 & 2 || 3, 2 || 1 >> 1, 1 + 2 || 3 << 1`,
		// Unary operators bind tighter than every binary one; NOT is its own tier.
		`SELECT - 2 || 3, + '2' || 3, ~ 2 || 3, - 'a' || 'b', 2 || - 3, 2 || ~ 3, 2 || + 'x'`,
		`SELECT - 2 * 3 || 4, ~ 1 + 2 || 3, - '[5]' -> 0, - '[5]' ->> 0, ~ '[5]' ->> 0`,
		`SELECT NOT 0 || 1, NOT 1 || 0, 'a' || NOT 0 = 1, NOT '[0]' ->> 0, 2 * NOT 0 || 1`,
		// COLLATE binds tighter than "||".
		`SELECT 'a' || 'B' COLLATE NOCASE = 'AB', 'A' COLLATE NOCASE || 'b' = 'ab', 'B' || 'a' COLLATE NOCASE < 'bA'`,
		`SELECT 1 + 2 || 3 COLLATE NOCASE, 2 * 3 || 4 COLLATE RTRIM = '68  ', '[1]' -> 0 COLLATE NOCASE`,
		`SELECT ('a' || 'B') COLLATE NOCASE = 'ab', 'x' || 'a' COLLATE NOCASE IN ('XA')`,
	)
	differ(t, "concat precedence operator pairs", stmts)
}

func TestConcatPrecedenceInSchema(t *testing.T) {
	differAlter(t, "concat precedence in schema", []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, i INTEGER, r REAL, s TEXT, b BLOB, n, j TEXT)`,
		`INSERT INTO t VALUES(1, 2, 3.5, '4', x'35', NULL, '{"a":2}'), (2, 10, 0.5, 'x', x'', 7, '[3,"4"]'), (3, -3, 1e3, '12', x'3132', 'y', '{"a":"z"}'), (4, NULL, NULL, NULL, NULL, NULL, NULL)`,

		`SELECT id, i * 2 || 1, i + r || s, s || i % 3, b || i * 2, n || i - 1, j -> '$.a' || 1, r / 2 || i FROM t ORDER BY id`,
		`SELECT j || '' ->> '$.a' FROM t WHERE id IN (1, 3) ORDER BY id`,
		`SELECT id FROM t WHERE i * 2 || 1 = 42 ORDER BY id`,
		`SELECT id FROM t WHERE s || i + 1 > 40 ORDER BY id`,
		`SELECT id FROM t WHERE i * 2 || 1 > 50 AND i - 1 || 0 < 100 ORDER BY id`,
		`SELECT id FROM t ORDER BY i * 3 || 1, id`,
		`SELECT id FROM t ORDER BY s || i + 1 DESC, id`,
		`SELECT i * 2 || 1 AS k, count(*) FROM t GROUP BY i * 2 || 1 ORDER BY 1`,

		`CREATE TABLE d(k INTEGER PRIMARY KEY, a DEFAULT (2 * 3 || 4), b DEFAULT (1 + 2 || 3), c DEFAULT ('[1,' || '2]' -> 1), e DEFAULT (10 % 7 || 'x'))`,
		`INSERT INTO d(k) VALUES(1)`,
		`SELECT a, typeof(a), b, typeof(b), c, e, typeof(e) FROM d`,

		`CREATE TABLE c(x CHECK (x * 2 || 0 > 100))`,
		`INSERT INTO c VALUES(3)`,
		`INSERT INTO c VALUES(6)`,
		`INSERT INTO c VALUES('a')`,
		`SELECT x FROM c ORDER BY rowid`,

		`CREATE TABLE g(x, y AS (x * 2 || 1), z AS (x + 1 || 0) STORED, w AS (x || 1 * 2), v AS ('[7,8,9]' -> x - 1))`,
		`INSERT INTO g(x) VALUES(2), (3.5), ('a'), (NULL), (x'31')`,
		`SELECT x, y, typeof(y), z, typeof(z), w, typeof(w), v FROM g ORDER BY rowid`,
		`SELECT x FROM g WHERE y = 42 OR z = 30`,

		`CREATE TABLE ix(a, b)`,
		`INSERT INTO ix VALUES(2, 1), (3, 0), (1, 5), ('a', 2), (NULL, 1), (2.5, 4)`,
		`CREATE INDEX ixe ON ix(a * 2 || b)`,
		`CREATE INDEX ixp ON ix(a) WHERE a + 1 || 0 > 25`,
		`INSERT INTO ix VALUES(4, 2), (9, 9)`,
		`SELECT a, b FROM ix WHERE a * 2 || b = 42`,
		`SELECT a, b FROM ix INDEXED BY ixe WHERE a * 2 || b > 50 ORDER BY a * 2 || b`,
		`SELECT a FROM ix WHERE a + 1 || 0 > 25 AND a > 0 ORDER BY a`,
		`SELECT a, b FROM ix ORDER BY a * 2 || b, rowid`,
		`PRAGMA integrity_check`,

		`CREATE VIEW v AS SELECT id, i * 2 || 1 AS c1, s || r * 2 AS c2, j -> '$.a' || 'q' AS c3, i + 1 || 2 FROM t`,
		`SELECT * FROM v ORDER BY id`,
		`SELECT id FROM v WHERE c1 = 42`,

		`CREATE TABLE lg(v)`,
		`CREATE TRIGGER tr AFTER INSERT ON ix BEGIN INSERT INTO lg VALUES(new.a * 2 || new.b); END`,
		`INSERT INTO ix VALUES(5, 5)`,
		`SELECT v, typeof(v) FROM lg`,

		`UPDATE t SET n = i * 2 || 1 WHERE id = 1 RETURNING n, typeof(n), i + 1 || 0`,

		`ALTER TABLE ix RENAME COLUMN a TO aa`,
		`ALTER TABLE t RENAME COLUMN i TO ii`,
		`ALTER TABLE g RENAME TO g2`,
		`ALTER TABLE d ADD COLUMN q AS (k * 2 || 1)`,
		`SELECT q, typeof(q) FROM d`,
		`SELECT type, name, tbl_name, sql FROM sqlite_schema ORDER BY name`,
		`SELECT * FROM v ORDER BY id`,
		`SELECT aa, b FROM ix WHERE aa * 2 || b = 42`,
		`SELECT x, y, z, w FROM g2 ORDER BY rowid`,
		`PRAGMA integrity_check`,
	})
}
