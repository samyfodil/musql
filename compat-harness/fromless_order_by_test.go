package compat

import (
	"strings"
	"testing"
)

// TestFromlessOrderByResolves is #758: a SELECT without FROM orders one row,
// so its ORDER BY is never run, but C still resolves every term. An unknown
// column or function there is an error, never a row.
func TestFromlessOrderByResolves(t *testing.T) {
	c, m := boundPair(t, []string{
		`CREATE TABLE t(x, y)`,
		`INSERT INTO t VALUES(5,1),(3,2)`,
		`CREATE TABLE d(a)`,
		`CREATE TABLE e(a)`,
		`CREATE TRIGGER te AFTER INSERT ON e BEGIN INSERT INTO d SELECT new.a ORDER BY nosuch; END`,
		`CREATE TABLE f(a)`,
		`CREATE TRIGGER tf AFTER INSERT ON f BEGIN INSERT INTO d SELECT new.a AS q ORDER BY q+1, abs(q); END`,
	})
	for _, q := range []string{
		`SELECT 1 ORDER BY column1`,
		`SELECT 1 AS a ORDER BY column1`,
		`SELECT 1 ORDER BY nosuch`,
		`SELECT 1 ORDER BY nosuch DESC`,
		`SELECT 1 ORDER BY nosuch COLLATE nocase`,
		`SELECT 1 ORDER BY 1+nosuch`,
		`SELECT 1 ORDER BY 1, nosuch`,
		`SELECT 1 AS a ORDER BY a, b`,
		`SELECT 1 ORDER BY t.x`,
		`SELECT 1 ORDER BY main.t.x`,
		`SELECT 1 ORDER BY rowid`,
		`SELECT 1 ORDER BY nosuchfn(1)`,
		`SELECT 1 ORDER BY abs(1,2)`,
		`SELECT 1 ORDER BY likelihood(1, 2)`,
		`SELECT 1 ORDER BY (SELECT nosuch)`,
		`SELECT 1 ORDER BY x IN (SELECT y FROM t)`,
		`SELECT 1 ORDER BY EXISTS (SELECT nosuch FROM t)`,
		`SELECT 1 ORDER BY CASE WHEN 1 THEN nosuch END`,
		`SELECT 1 WHERE 0 ORDER BY nosuch`,
		`SELECT 1 WHERE nosuch1 ORDER BY nosuch2`,
		`SELECT nosuch1 ORDER BY nosuch2`,
		`SELECT DISTINCT 1 ORDER BY nosuch`,
		`SELECT 1 GROUP BY 1 ORDER BY nosuch`,
		`SELECT * FROM (SELECT 1 ORDER BY column1)`,
		`WITH c AS (SELECT 1 ORDER BY column1) SELECT * FROM c`,
		`SELECT (SELECT 1 ORDER BY nosuch) FROM t`,
		`SELECT (SELECT 1 ORDER BY t.nosuch) FROM t`,
		`SELECT x FROM t WHERE x IN (SELECT 5 ORDER BY nosuch)`,
		`SELECT EXISTS (SELECT 1 ORDER BY nosuch)`,
		`SELECT max(1) ORDER BY nosuch`,
		`SELECT count(*) ORDER BY 2`,
		`SELECT (SELECT max(1) ORDER BY t.nosuch) FROM t`,
		`SELECT 1 ORDER BY ? + nosuch`,
		`SELECT 1 ORDER BY count(nosuch)`,
		`SELECT 1 ORDER BY sum(1) + nosuch`,
		`SELECT 1 ORDER BY group_concat(1, nosuch)`,
		`SELECT 1 ORDER BY count(*) FILTER (WHERE nosuch)`,

		`SELECT 1 AS a ORDER BY a`,
		`SELECT 1 AS a ORDER BY A`,
		`SELECT 1 AS a ORDER BY a+1`,
		`SELECT 1 AS a ORDER BY abs(a)`,
		`SELECT 1 AS "a b" ORDER BY "a b"`,
		`SELECT 1 ORDER BY "nosuch"`,
		`SELECT 1 ORDER BY 'x'`,
		`SELECT 1 ORDER BY NULL`,
		`SELECT 1 ORDER BY 1.5`,
		`SELECT 1 ORDER BY 1 COLLATE nocase`,
		`SELECT 1 ORDER BY 2`,
		`SELECT 1 ORDER BY -1`,
		`SELECT 1 ORDER BY ?`,
		`SELECT 1 ORDER BY random()`,
		`SELECT 1 ORDER BY abs(-9223372036854775808)`,
		`SELECT 1 ORDER BY json_extract('{', '$')`,
		`SELECT 1 ORDER BY max(1,2)`,
		`SELECT 1 ORDER BY count(*)`,
		`SELECT 1 ORDER BY sum(1) + 1`,
		`SELECT 1 ORDER BY count("x")`,
		`SELECT 1 WHERE 0 ORDER BY count(*)`,
		`SELECT (SELECT 1 ORDER BY count(*)) FROM t`,
		`SELECT 1 ORDER BY (SELECT x FROM t)`,
		`SELECT 1 ORDER BY (SELECT x FROM t WHERE x = 99)`,
		`SELECT 1 AS a ORDER BY (SELECT a)`,
		`SELECT 1 ORDER BY row_number() OVER ()`,
		`SELECT 1, 2 ORDER BY 2 DESC, 1`,
		`SELECT 1 WHERE 0 ORDER BY 1`,
		`SELECT (SELECT 1 ORDER BY t.x) FROM t`,
		`SELECT (SELECT y ORDER BY x) FROM t`,
		`SELECT (SELECT 1 AS k ORDER BY k, t.y DESC) FROM t`,
		`WITH c(n) AS (SELECT 2) SELECT 1 ORDER BY (SELECT n FROM c)`,
		`SELECT max(1) ORDER BY 1`,
		`SELECT max(1) AS m ORDER BY m`,
		`SELECT count(*) ORDER BY 'x'`,
		`SELECT count(*) ORDER BY (SELECT x FROM t)`,
		`SELECT sum(2) WHERE 0 ORDER BY 1 DESC`,
		`SELECT (SELECT max(1) ORDER BY t.x) FROM t`,
		`SELECT (SELECT count(*) ORDER BY y) FROM t`,
	} {
		args := []any(nil)
		for range strings.Count(q, "?") {
			args = append(args, 1)
		}
		if cv, mv := boundRows(c, q, args...), boundRows(m, q, args...); cv != mv {
			t.Errorf("%s\n  cgo:   %s\n  musql: %s", q, cv, mv)
		}
	}
	// An aggregate of the enclosing query's column makes that query an
	// aggregate, one row; musql may decline these but must not answer them
	// otherwise.
	for _, q := range []string{
		`SELECT (SELECT 1 ORDER BY sum(t.x)) FROM t`,
		`SELECT x, (SELECT 1 ORDER BY max(t.y)) FROM t`,
		`SELECT (SELECT 1 ORDER BY count(y)) FROM t`,
		`SELECT (SELECT 1 ORDER BY 1 + max((SELECT t.y))) FROM t`,
	} {
		if cv, mv := boundRows(c, q), boundRows(m, q); cv != mv && !strings.HasPrefix(mv, "ERR:") {
			t.Errorf("%s\n  cgo:   %s\n  musql: %s", q, cv, mv)
		}
	}
	for _, s := range []string{
		`INSERT INTO d SELECT 1 ORDER BY column1`,
		`INSERT INTO d SELECT 2 ORDER BY nosuch`,
		`INSERT INTO d SELECT 3 AS a ORDER BY a`,
		`INSERT INTO e VALUES(4)`,
		`INSERT INTO f VALUES(5)`,
		`CREATE TABLE g AS SELECT 6 ORDER BY nosuch`,
		`CREATE VIEW v AS SELECT 7 ORDER BY nosuch`,
	} {
		_, cerr := c.Exec(s)
		_, merr := m.Exec(s)
		if (cerr == nil) != (merr == nil) || (cerr != nil && boundErrShort(cerr) != boundErrShort(merr)) {
			t.Errorf("%s\n  cgo:   %v\n  musql: %v", s, cerr, merr)
		}
	}
	for _, q := range []string{`SELECT a FROM d ORDER BY a`, `SELECT name FROM sqlite_schema WHERE name IN ('g', 'v')`, `SELECT * FROM v`} {
		if cv, mv := boundRows(c, q), boundRows(m, q); cv != mv {
			t.Errorf("%s\n  cgo:   %s\n  musql: %s", q, cv, mv)
		}
	}
}
