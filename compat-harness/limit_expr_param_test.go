package compat

import (
	"strings"
	"testing"
)

// TestLimitExpressionWithParameter is #714: LIMIT and OFFSET take any
// expression, parameters included, through every body, and a prepared
// statement reads the value of each run.
func TestLimitExpressionWithParameter(t *testing.T) {
	c, m := boundPair(t, []string{
		`CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, u INT)`,
		`INSERT INTO h VALUES(1,'a',3),(2,'b',1),(3,'c',2),(4,'d',5),(5,'e',1),(6,'f',2)`,
		`CREATE TABLE d(a)`,
		`CREATE INDEX hu ON h(u)`,
	})
	// Each query holds one "§", replaced by each operand form.
	queries := []string{
		`SELECT id FROM h ORDER BY u, id LIMIT §`,
		`SELECT id FROM h ORDER BY w LIMIT §`,
		`SELECT id FROM h LIMIT §`,
		`SELECT id FROM h ORDER BY u, id LIMIT 2 OFFSET §`,
		`SELECT id FROM h ORDER BY id LIMIT §, 2`,
		`SELECT id FROM h ORDER BY id LIMIT 2, §`,
		`SELECT id FROM h LIMIT § OFFSET 1`,
		`SELECT id FROM h WHERE u>0 LIMIT -1 OFFSET §`,
		`SELECT 7 LIMIT §`,
		`SELECT 7 LIMIT 1 OFFSET §`,
		`SELECT count(*) FROM h LIMIT §`,
		`SELECT max(u) FROM h LIMIT §`,
		`SELECT DISTINCT u FROM h LIMIT §`,
		`SELECT DISTINCT u FROM h ORDER BY u LIMIT §`,
		`SELECT u, count(*) FROM h GROUP BY u LIMIT §`,
		`SELECT u, count(*) FROM h GROUP BY u ORDER BY u DESC LIMIT §`,
		`SELECT id, sum(u) OVER (ORDER BY id) FROM h LIMIT §`,
		`SELECT id, sum(u) OVER (ORDER BY id) FROM h ORDER BY id DESC LIMIT §`,
		`SELECT x.id, y.id FROM h x JOIN h y ON y.u=x.u ORDER BY x.id, y.id LIMIT §`,
		`SELECT id FROM h UNION ALL SELECT 9 LIMIT §`,
		`SELECT id FROM h UNION SELECT 9 ORDER BY 1 DESC LIMIT §`,
		`SELECT id FROM h EXCEPT SELECT 1 LIMIT 2 OFFSET §`,
		`SELECT u FROM h INTERSECT SELECT u FROM h LIMIT §`,
		`VALUES(1),(2),(3) UNION ALL SELECT 4 LIMIT §`,
		`SELECT * FROM (SELECT id FROM h LIMIT §)`,
		`SELECT * FROM (SELECT id FROM h ORDER BY u, id LIMIT §)`,
		`SELECT * FROM (SELECT id FROM h ORDER BY u, id LIMIT §) ORDER BY id DESC LIMIT 2`,
		`SELECT * FROM (SELECT id FROM h UNION ALL SELECT 9 LIMIT §)`,
		`SELECT count(*) FROM (SELECT id FROM h LIMIT §)`,
		`SELECT (SELECT id FROM h ORDER BY u, id LIMIT 1 OFFSET §)`,
		`SELECT id, (SELECT y.id FROM h y WHERE y.u=h.u ORDER BY y.id DESC LIMIT §) FROM h`,
		`SELECT id FROM h WHERE EXISTS(SELECT 1 FROM h y WHERE y.u=h.u AND y.id<>h.id LIMIT §)`,
		`SELECT id FROM h WHERE id IN (SELECT id FROM h ORDER BY u, id LIMIT §) ORDER BY id`,
		`SELECT id FROM h WHERE id IN (SELECT id FROM h UNION SELECT 9 LIMIT §) ORDER BY id`,
		`WITH x AS (SELECT id FROM h ORDER BY u, id LIMIT §) SELECT * FROM x ORDER BY id`,
		`WITH x AS MATERIALIZED (SELECT id FROM h LIMIT §) SELECT a.id, b.id FROM x a, x b`,
		`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r LIMIT §) SELECT n FROM r LIMIT 10`,
		`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n<20) SELECT n FROM r LIMIT §`,
		`SELECT group_concat(id) FROM (SELECT id FROM h ORDER BY u, id LIMIT §)`,
		`SELECT value FROM json_each('[1,2,3,4]') LIMIT §`,
		`DELETE FROM d RETURNING a`,
		`INSERT INTO d SELECT id FROM h ORDER BY u, id LIMIT § RETURNING a`,
		`INSERT INTO d SELECT id FROM h LIMIT § RETURNING a`,
		`UPDATE d SET a=a+(SELECT id FROM h LIMIT 1 OFFSET §) RETURNING a`,
		`DELETE FROM d WHERE a IN (SELECT id FROM h ORDER BY u, id LIMIT §) RETURNING a`,
		`DELETE FROM d LIMIT §`,
		`UPDATE d SET a=1 LIMIT §`,
	}
	forms := []string{`?1`, `?1 + 0`, `?1 * 2`, `?1 + ?1`, `(?1) - 1`, `?1 || ''`, `CASE WHEN ?1 > 1 THEN ?1 END`, `coalesce(?1, 2) + 0`, `?1 + (SELECT 1)`}
	args := []any{2, 0, 1, 3, -1, "2", "x", 1.0, 1.5, nil, []byte("2"), 4}
	var n, declined int
	for _, q := range queries {
		for _, f := range forms {
			q := strings.Replace(q, "§", f, 1)
			if !strings.Contains(q, "?1") {
				continue
			}
			cs, cerr := c.Prepare(q)
			ms, merr := m.Prepare(q)
			if cerr != nil || merr != nil {
				if cerr == nil || merr == nil || boundErrShort(cerr) != boundErrShort(merr) {
					n++
					t.Errorf("prepare %s\n  cgo:    %v\n  musql: %v", q, cerr, merr)
				}
				continue
			}
			for _, a := range args {
				cv := preparedRows(cs, a)
				mv := preparedRows(ms, a)
				if cv != mv {
					n++
					if true {
						t.Errorf("%s with %#v\n  cgo:    %s\n  musql: %s", q, a, cv, mv)
					}
				}
			}
			cs.Close()
			ms.Close()
		}
	}
	// LIMIT 0 leaves before the OFFSET is read.
	for _, q := range []string{
		`SELECT id FROM h LIMIT ?1 + 0 OFFSET ?2 + 0`,
		`SELECT id FROM h ORDER BY u, id LIMIT ?1 + 0 OFFSET ?2 + 0`,
		`SELECT u, count(*) FROM h GROUP BY u LIMIT ?1 OFFSET ?2`,
		`SELECT * FROM (SELECT id FROM h LIMIT ?1 + 0 OFFSET ?2 + 0)`,
		`SELECT id FROM h UNION ALL SELECT 9 LIMIT ?1 + 0 OFFSET ?2 + 0`,
		`SELECT id FROM h ORDER BY id LIMIT :off + 0, $n * 1`,
	} {
		for _, a := range [][]any{{0, "x"}, {0, nil}, {1, "x"}, {"x", "y"}, {2, 1}, {0, 2}, {3, -5}, {-1, 2}} {
			cv := boundRows(c, q, a...)
			mv := boundRows(m, q, a...)
			if cv != mv {
				n++
				t.Errorf("%s with %v\n  cgo:    %s\n  musql: %s", q, a, cv, mv)
			}
		}
	}
	if n > 0 {
		t.Errorf("%d diverged (%d declines)", n, declined)
	}
}
