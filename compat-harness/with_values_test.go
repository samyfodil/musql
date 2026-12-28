package compat

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestWithValues is #722: "WITH ... VALUES" is a select statement.
func TestWithValues(t *testing.T) {
	c, m := boundPair(t, []string{
		`CREATE TABLE u(a INTEGER PRIMARY KEY, b TEXT)`,
		`INSERT INTO u VALUES(1,'x'),(2,'y'),(3,'z')`,
	})
	const x = `WITH x(a) AS (VALUES(1),(2)) `
	for _, tc := range []struct {
		q    string
		args []any
	}{
		{x + `VALUES(3)`, nil},
		{x + `VALUES((SELECT max(a) FROM x))`, nil},
		{x + `VALUES(1, 'b', NULL, x'01', 1.5)`, nil},
		{x + `VALUES((SELECT min(a) FROM x), 2), (3, (SELECT max(a) FROM x))`, nil},
		{x + `VALUES((SELECT a FROM x)),(4),(5)`, nil},
		{x + `VALUES(3 IN x), (1 IN x)`, nil},
		{x + `VALUES(EXISTS(SELECT * FROM x WHERE a=2))`, nil},
		{x + `VALUES(1) UNION SELECT a FROM x`, nil},
		{x + `VALUES(9) UNION ALL SELECT a FROM x ORDER BY 1 DESC`, nil},
		{x + `VALUES(9),(8) EXCEPT SELECT a FROM x ORDER BY 1 LIMIT 1`, nil},
		{x + `VALUES(1) INTERSECT VALUES(1)`, nil},
		{x + `VALUES(3) UNION ALL SELECT a FROM x LIMIT 2 OFFSET 1`, nil},
		{x + `VALUES(3) ORDER BY 1`, nil},
		{x + `VALUES(3) LIMIT 1`, nil},
		{x + `VALUES(3),(4) ORDER BY 1`, nil},
		{x + `VALUES(3);`, nil},
		{`-- c` + "\n" + `/* d */ with x as (select 1) values(2)`, nil},
		{`WITH x AS MATERIALIZED (SELECT a FROM u) VALUES((SELECT sum(a) FROM x))`, nil},
		{`WITH x AS NOT MATERIALIZED (SELECT a FROM u), y(n) AS (SELECT count(*) FROM x) VALUES((SELECT n FROM y))`, nil},
		{`WITH u(a) AS (VALUES(7)) VALUES((SELECT a FROM u)), ((SELECT count(*) FROM main.u))`, nil},
		{`WITH RECURSIVE r(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM r WHERE n<5) VALUES((SELECT sum(n) FROM r))`, nil},
		{`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n<5) VALUES(0) UNION ALL SELECT n FROM r`, nil},
		{x + `VALUES((SELECT b FROM u WHERE a=(SELECT max(a) FROM x)))`, nil},
		{x + `VALUES(?)`, []any{5}},
		{x + `VALUES(?, ?)`, []any{5, "s"}},
		{x + `VALUES(?2, ?1, ?2)`, []any{"a", "b"}},
		{x + `VALUES(:p, @q, $r, :p)`, []any{sql.Named("p", 1), sql.Named("q", 2), sql.Named("r", 3)}},
		{x + `VALUES(?),(?) UNION ALL SELECT a+? FROM x`, []any{5, 6, 10}},
		{`WITH x(a) AS (VALUES(?),(?)) VALUES((SELECT sum(a) FROM x)+?)`, []any{1, 2, 100}},
		{`WITH x(a) AS (SELECT b FROM u WHERE a>?) VALUES((SELECT group_concat(a) FROM x), ?)`, []any{1, nil}},
		{x + `VALUES(zz)`, nil},
		{x + `VALUES(1),(2,3)`, nil},
		{x + `VALUES((SELECT a FROM nosuch))`, nil},
		{`WITH x AS (SELECT 1), x AS (SELECT 2) VALUES(1)`, nil},
		{x + `VALUES`, nil},
	} {
		// The driver resolves names at run time, so an error C has at prepare is
		// compared as the run's.
		cs, cerr := c.Prepare(tc.q)
		ms, merr := m.Prepare(tc.q)
		switch {
		case merr != nil:
			if cerr == nil || boundErrShort(cerr) != boundErrShort(merr) {
				t.Errorf("prepare %s\n  cgo:   %v\n  musql: %v", tc.q, cerr, merr)
			}
		case cerr != nil:
			if mv := preparedRows(ms, tc.args...); mv != "ERR:"+boundErrShort(cerr) {
				t.Errorf("%s\n  cgo:   %v\n  musql: %s", tc.q, cerr, mv)
			}
		default:
			// Twice: the second run takes the cached plan.
			for range 2 {
				if cv, mv := preparedRows(cs, tc.args...), preparedRows(ms, tc.args...); cv != mv {
					t.Errorf("%s with %v\n  cgo:   %s\n  musql: %s", tc.q, tc.args, cv, mv)
				}
			}
		}
		if cv, mv := boundRows(c, tc.q, tc.args...), boundRows(m, tc.q, tc.args...); cv != mv {
			t.Errorf("unprepared %s with %v\n  cgo:   %s\n  musql: %s", tc.q, tc.args, cv, mv)
		}
	}
}

// TestWithValuesExecExplainTx runs "WITH ... VALUES" through the other routes.
func TestWithValuesExecExplainTx(t *testing.T) {
	c, m := boundPair(t, []string{`CREATE TABLE u(a)`, `INSERT INTO u VALUES(1)`})
	const q = `WITH x(a) AS (SELECT a FROM u) VALUES((SELECT max(a) FROM x))`
	for _, db := range []*sql.DB{c, m} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("exec: %v", err)
		}
		st, err := db.Prepare(q)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Exec(); err != nil {
			t.Fatalf("prepared exec: %v", err)
		}
		st.Close()
		// The bytecode differs from C's; only that there is one.
		for _, e := range []string{`EXPLAIN `, `EXPLAIN QUERY PLAN `} {
			rows, err := db.Query(e + q)
			if err != nil {
				t.Fatalf("%s: %v", e, err)
			}
			for rows.Next() {
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("%s: %v", e, err)
			}
			rows.Close()
		}
	}
	for _, db := range []*sql.DB{c, m} {
		if _, err := db.Exec(`BEGIN; INSERT INTO u VALUES(2)`); err != nil {
			t.Fatal(err)
		}
	}
	if cv, mv := boundRows(c, q), boundRows(m, q); cv != mv {
		t.Errorf("in a transaction\n  cgo:   %s\n  musql: %s", cv, mv)
	}
}

// TestWithValuesAttached reads an attached database from "WITH ... VALUES".
func TestWithValuesAttached(t *testing.T) {
	c, m := boundPair(t, []string{`CREATE TABLE u(a)`, `INSERT INTO u VALUES(1)`})
	dir := t.TempDir()
	for name, db := range map[string]*sql.DB{"c": c, "m": m} {
		for _, s := range []string{
			`ATTACH '` + filepath.Join(dir, name) + `' AS aux`,
			`CREATE TABLE aux.v(b)`,
			`INSERT INTO aux.v VALUES(10)`,
		} {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	queries := []string{
		`WITH x AS (SELECT 1) VALUES((SELECT b FROM aux.v))`,
		`WITH x AS (SELECT b FROM aux.v) VALUES((SELECT * FROM x))`,
		`WITH x AS (SELECT a FROM u) VALUES((SELECT a FROM x), (SELECT b FROM v))`,
		`VALUES((SELECT b FROM aux.v))`,
		`VALUES((SELECT a FROM u), (SELECT b FROM aux.v))`,
	}
	for _, begin := range []bool{false, true} {
		for _, q := range queries {
			if cv, mv := boundRows(c, q), boundRows(m, q); cv != mv {
				t.Errorf("tx=%v %s\n  cgo:   %s\n  musql: %s", begin, q, cv, mv)
			}
		}
		for _, db := range []*sql.DB{c, m} {
			if _, err := db.Exec(`BEGIN; INSERT INTO aux.v VALUES(11)`); !begin && err != nil {
				t.Fatal(err)
			}
		}
	}
}
