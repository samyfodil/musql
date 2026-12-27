package compat

import (
	"database/sql"
	"strings"
	"testing"
)

// TestRecursiveCTEParameterLimit is #721: a recursive CTE's LIMIT and OFFSET
// read the value of each run of a prepared statement.
func TestRecursiveCTEParameterLimit(t *testing.T) {
	c, m := boundPair(t, []string{
		`CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT)`,
		`INSERT INTO h VALUES(1,'a'),(2,'b'),(3,'c')`,
		`CREATE TABLE d(a)`,
	})
	// The WHERE ends the recursion where a LIMIT is negative.
	const r = `WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n<9 `
	args := [][]any{
		{4, 2}, {3, 2}, {0, 1}, {0, "x"}, {1, 0}, {2, -3}, {-1, 2},
		{"3", 1.0}, {1.5, 0}, {nil, 0}, {2, nil}, {"x", "y"}, {4, 2},
	}
	for _, q := range []string{
		r + `LIMIT ?1) SELECT group_concat(n) FROM r`,
		r + `LIMIT ?1 OFFSET ?2) SELECT group_concat(n) FROM r`,
		r + `LIMIT ?2, ?1) SELECT group_concat(n) FROM r`,
		r + `LIMIT -1 OFFSET ?1) SELECT group_concat(n) FROM r`,
		r + `LIMIT 4 OFFSET ?1) SELECT group_concat(n) FROM r`,
		r + `LIMIT ?1 OFFSET 2) SELECT group_concat(n) FROM r`,
		r + `LIMIT ?1+1) SELECT group_concat(n) FROM r`,
		r + `LIMIT (SELECT ?1)) SELECT group_concat(n) FROM r`,
		r + `LIMIT (SELECT count(*) FROM h) OFFSET ?1) SELECT group_concat(n) FROM r`,
		r + `LIMIT ?1) SELECT n FROM r LIMIT 3`,
		r + `LIMIT ?1) SELECT n FROM r LIMIT 3 OFFSET 1`,
		r + `LIMIT ?1) SELECT a.n, b.n FROM r a, r b`,
		r + `LIMIT ?1) SELECT (SELECT sum(n) FROM r), (SELECT count(*) FROM r)`,
		r + `LIMIT ?1) SELECT * FROM (SELECT n FROM r) ORDER BY n DESC`,
		r + `LIMIT ?1) SELECT id, w FROM h WHERE id IN r`,
		r + `LIMIT ?1) SELECT id, (SELECT max(n) FROM r WHERE n<=h.id) FROM h`,
		`SELECT * FROM (` + r + `LIMIT ?1) SELECT n FROM r)`,
		`SELECT (` + r + `LIMIT ?1 OFFSET ?2) SELECT total(n) FROM r)`,
		`SELECT id, (` + r + `AND n<h.id+3 LIMIT ?1) SELECT group_concat(n) FROM r) FROM h`,
		`INSERT INTO d ` + r + `LIMIT ?1 OFFSET ?2) SELECT n FROM r RETURNING a`,
		r + `LIMIT ?1) INSERT INTO d SELECT n FROM r RETURNING a`,
		`WITH RECURSIVE r(n) AS (SELECT 1 UNION SELECT n%5+1 FROM r LIMIT ?1) SELECT group_concat(n) FROM r`,
		`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n*2 FROM r WHERE n<9 UNION ALL SELECT n*2+1 FROM r WHERE n<9 ORDER BY 1 LIMIT ?1 OFFSET ?2) SELECT group_concat(n) FROM r`,
		`WITH x(m) AS (VALUES(2)), r(n) AS (SELECT m FROM x UNION ALL SELECT n+1 FROM r WHERE n<9 LIMIT ?1) SELECT group_concat(n) FROM r`,
		r + `LIMIT :lim OFFSET $off) SELECT group_concat(n) FROM r`,
		r + `LIMIT ?2 OFFSET ?1) SELECT group_concat(n) FROM r`,
		// The issue's own shape, with nothing but the LIMIT to end it.
		`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r LIMIT ?1*?1) SELECT group_concat(n) FROM r`,
	} {
		cs, cerr := c.Prepare(q)
		ms, merr := m.Prepare(q)
		if cerr != nil || merr != nil {
			if cerr == nil || merr == nil || boundErrShort(cerr) != boundErrShort(merr) {
				t.Errorf("prepare %s\n  cgo:    %v\n  musql: %v", q, cerr, merr)
			}
			continue
		}
		n := 0
		for n < 3 {
			// The oracle refuses any other argument count.
			if rows, err := cs.Query(make([]any, n)...); err == nil {
				rows.Close()
				break
			}
			n++
		}
		for _, a := range args {
			for _, db := range []*sql.DB{c, m} {
				if _, err := db.Exec(`DELETE FROM d`); err != nil {
					t.Fatal(err)
				}
			}
			a := a[:min(n, len(a))]
			if strings.Contains(q, "?1*?1") {
				if k, ok := a[0].(int); !ok || k > 100 {
					continue
				}
			}
			if cv, mv := preparedRows(cs, a...), preparedRows(ms, a...); cv != mv {
				t.Errorf("%s with %#v\n  cgo:    %s\n  musql: %s", q, a, cv, mv)
			}
		}
		cs.Close()
		ms.Close()
	}
	// CREATE TABLE AS binds no parameter here (#721 is not about that), so it
	// runs the same per-run bound from an expression.
	for _, q := range []string{
		`CREATE TABLE c0 AS ` + r + `LIMIT 1+2) SELECT n FROM r`,
		`CREATE TABLE c1 AS ` + r + `LIMIT (SELECT count(*) FROM h) OFFSET 1+0) SELECT n FROM r`,
	} {
		for _, db := range []*sql.DB{c, m} {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		sel := `SELECT group_concat(n) FROM ` + q[13:15]
		if cv, mv := boundRows(c, sel), boundRows(m, sel); cv != mv {
			t.Errorf("%s\n  cgo:    %s\n  musql: %s", q, cv, mv)
		}
	}
}

// TestRecursiveCTELimitSubquerySlots: a subquery in a recursive CTE's LIMIT or
// OFFSET has a cache slot of the queue program's own, apart from those of an
// arm inlined into it.
func TestRecursiveCTELimitSubquerySlots(t *testing.T) {
	c, m := boundPair(t, []string{`CREATE TABLE h(id INTEGER PRIMARY KEY)`, `INSERT INTO h VALUES(1),(2),(3)`})
	for _, q := range []string{
		`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+(SELECT count(*) FROM h) FROM r WHERE n<20 LIMIT (SELECT 9) OFFSET (SELECT 1)) SELECT group_concat(n) FROM r`,
		`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n<9 LIMIT (SELECT 3) OFFSET (SELECT 1)) SELECT group_concat(n) FROM r`,
		`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+(SELECT max(id) FROM h) FROM r WHERE n<20 LIMIT (SELECT count(*) FROM h)) SELECT group_concat(n) FROM r`,
	} {
		if cv, mv := boundRows(c, q), boundRows(m, q); cv != mv {
			t.Errorf("%s\n  cgo:    %s\n  musql: %s", q, cv, mv)
		}
	}
}
