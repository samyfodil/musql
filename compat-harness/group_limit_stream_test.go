package compat

import (
	"strings"
	"testing"
)

// A GROUP BY whose loop delivers its groups (the rowid walk, or an index on
// the key) runs with no sorter in C: each group goes out when the next one
// starts, and a LIMIT used up leaves the loop, so a row past it is never read
// and its VIRTUAL column never computed. Without the index the groups are
// sorted, every row is read, and both engines raise. A sum() past the LIMIT is
// never finalized, so its overflow never raises. A VIRTUAL column read only by
// the WHERE, a key or an aggregate is left out: musql still reads it on every
// row (groupRowsMayRaise). The JIT is set for the process (jit_env_test.go),
// so MUSQL_JIT=0 runs these without it. #700.
//
// Still open: a hashed GROUP BY with a WHERE or HAVING, as in "GROUP BY id
// HAVING max(id) <> 1 LIMIT 1" or "WHERE id > 1 GROUP BY id LIMIT 1", reads
// every row (groupCutOf) and raises where C does not.
func TestGroupLimitStream(t *testing.T) {
	queries := []string{
		"SELECT id, x FROM h GROUP BY id LIMIT 1",
		"SELECT id, x FROM h GROUP BY id LIMIT 2",
		"SELECT id, x FROM h GROUP BY id LIMIT 3",
		"SELECT id, x FROM h GROUP BY id LIMIT 0",
		"SELECT id, x FROM h GROUP BY id LIMIT -1",
		"SELECT id, x FROM h GROUP BY id ORDER BY id LIMIT 2",
		"SELECT id, count(*), x FROM h GROUP BY id LIMIT 2",
		"SELECT id, x FROM h GROUP BY id LIMIT 1 OFFSET 1",
		"SELECT id, x FROM h GROUP BY id LIMIT 2 OFFSET 2",
		"SELECT id, w -> 1 FROM h GROUP BY id LIMIT 1 OFFSET 3",
		"SELECT id, w -> 1 FROM h GROUP BY id LIMIT -1 OFFSET 3",
		"SELECT id FROM h WHERE x IS NOT NULL GROUP BY id LIMIT 2",
		"SELECT DISTINCT x FROM h GROUP BY id LIMIT 2",
		"SELECT DISTINCT u > 0 FROM h GROUP BY id LIMIT 2",
		"SELECT id, u, x FROM h GROUP BY id, u LIMIT 2",
		"SELECT u, id, x FROM h GROUP BY u, id LIMIT 2",
		"SELECT * FROM (SELECT id, x FROM h GROUP BY id LIMIT 2)",
		"SELECT (SELECT x FROM h GROUP BY id)",
		"SELECT (SELECT x FROM h GROUP BY id LIMIT 5)",
		"SELECT (SELECT x FROM h GROUP BY id LIMIT 0)",
		"SELECT (SELECT x FROM h GROUP BY id LIMIT 1 OFFSET 1)",
		"SELECT EXISTS (SELECT x FROM h GROUP BY id)",
		"SELECT u, x FROM h GROUP BY u LIMIT 1",
		"SELECT u, x FROM h GROUP BY u LIMIT 2",
		"SELECT u, x FROM h GROUP BY u LIMIT 3",
		"SELECT u, x FROM h GROUP BY u ORDER BY u LIMIT 2",
		"SELECT u, x FROM h GROUP BY u ORDER BY u DESC LIMIT 1",
		"SELECT u, x FROM h GROUP BY u ORDER BY u DESC LIMIT 2",
		"SELECT u, x FROM h GROUP BY u ORDER BY u DESC LIMIT 3",
		"SELECT u, count(x) FROM h GROUP BY u LIMIT 2",
		"SELECT u, max(x), x FROM h GROUP BY u LIMIT 1",
		"SELECT u, max(id), x FROM h GROUP BY u LIMIT 1",
		"SELECT u, max(id), x FROM h GROUP BY u LIMIT 2",
		"SELECT u, min(id), x FROM h GROUP BY u LIMIT 3",
		"SELECT u, group_concat(id), x FROM h GROUP BY u LIMIT 2",
		"SELECT u, x FROM h GROUP BY u LIMIT 1 OFFSET 1",
		"SELECT u, x FROM h GROUP BY u LIMIT 2 OFFSET 1",
		"SELECT u, x FROM h GROUP BY u HAVING u > 0 LIMIT 1",
		"SELECT u, sum(id) FROM h GROUP BY u HAVING sum(id) > 3 LIMIT 1",
		"SELECT u, count(*) FROM h WHERE u >= 1 GROUP BY u LIMIT 1",
		"SELECT DISTINCT u > 1 FROM h GROUP BY u LIMIT 2",
		"SELECT * FROM (SELECT u, x FROM h GROUP BY u LIMIT 1)",
		"SELECT (SELECT x FROM h GROUP BY u)",
		"SELECT u, x FROM h GROUP BY u",
		"SELECT id, y FROM h GROUP BY id LIMIT 3",
		"SELECT u, max(y), y FROM h GROUP BY u LIMIT 2",
		"SELECT * FROM h GROUP BY id LIMIT 2",
		"SELECT id, x FROM h GROUP BY id ORDER BY id DESC LIMIT 2",
		"SELECT id, x FROM h GROUP BY id ORDER BY id DESC LIMIT 3",
		"SELECT id, x FROM h GROUP BY id ORDER BY id DESC LIMIT 2 OFFSET 1",
		"SELECT id, count(*) FROM h GROUP BY id ORDER BY id DESC LIMIT 3",
		"SELECT u, sum(CASE WHEN u = 1 THEN 9223372036854775807 ELSE 1 END) FROM h GROUP BY u LIMIT 1",
		"SELECT u, sum(CASE WHEN u = 1 THEN 9223372036854775807 ELSE 1 END) FROM h GROUP BY u LIMIT 2",
		"SELECT u, sum(CASE WHEN u = 1 THEN 9223372036854775807 ELSE 1 END) FROM h GROUP BY u LIMIT 1 OFFSET 1",
		"SELECT (SELECT sum(CASE WHEN u = 1 THEN 9223372036854775807 ELSE 1 END) FROM h GROUP BY u)",
		"SELECT u, json(w) FROM h GROUP BY u LIMIT 1",
		"SELECT u, count(*) FROM h GROUP BY u HAVING json(max(w)) IS NOT NULL LIMIT 1",
		"SELECT DISTINCT w -> 0 FROM h GROUP BY id LIMIT 2",
		"CREATE TABLE t2 AS SELECT id, x FROM h GROUP BY id LIMIT 2",
		"SELECT * FROM t2",
		"CREATE TABLE t4(a, b)",
		"INSERT INTO t4 SELECT u, x FROM h GROUP BY u LIMIT 2",
		"SELECT * FROM t4",
	}
	for name, stmts := range orderLimitCases(queries, "ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL",
		"ALTER TABLE h ADD COLUMN y AS (u * 2) VIRTUAL") {
		differ(t, "group-limit-stream-700 "+name, stmts)
	}
}

// An aggregate's argument that raises on a row past the LIMIT, on the hash
// path: where the table is all in segments and the cut leaves a quarter of
// its rows unread (segGroupsCut), the loop takes its groups a batch at a
// time and stops where C's does. Still open, raising where C does not: a
// table with rows in the delta log, read whole; a WHERE, HAVING or DISTINCT
// (groupCutOf); and, without the index on u, the rows C sorts and computes
// the arguments of after.
func TestGroupLimitBatchesSegments(t *testing.T) {
	queries := []string{
		"SELECT u, sum(w -> 1) FROM h GROUP BY u LIMIT 1",
		"SELECT u, sum(w -> 1) FROM h GROUP BY u ORDER BY u DESC LIMIT 2",
		"SELECT u, sum(w -> 1) FROM h GROUP BY u LIMIT 1 OFFSET 1",
		"SELECT id, sum(w -> 1) FROM h GROUP BY id LIMIT 2",
		"SELECT id, sum(w -> 1) FROM h GROUP BY id ORDER BY id DESC LIMIT 2",
		"SELECT id, sum(w -> 1) FROM h GROUP BY id LIMIT 1 OFFSET 1",
	}
	for name, stmts := range orderLimitCases(queries) {
		if strings.HasSuffix(name, "/index-segment") {
			differ(t, "group-limit-batches-700 "+name, stmts)
		}
	}
}

// A LIMIT and OFFSET bound when a statement runs stop the groups as literal
// ones do.
func TestGroupLimitStreamParams(t *testing.T) {
	queries := []struct {
		q    string
		args [][]any
	}{
		{"SELECT id, x FROM h GROUP BY id LIMIT ?", [][]any{{1}, {2}, {3}, {0}, {-1}, {2}}},
		{"SELECT id, x FROM h GROUP BY id LIMIT ? OFFSET ?", [][]any{{1, 1}, {2, 0}, {1, 2}, {0, 1}}},
		{"SELECT u, x FROM h GROUP BY u LIMIT ?", [][]any{{1}, {2}, {3}, {0}}},
		{"SELECT u, max(id), x FROM h GROUP BY u LIMIT ? OFFSET ?", [][]any{{1, 0}, {1, 1}, {2, 0}}},
	}
	for name, stmts := range orderLimitCases(nil, "ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL") {
		pure, mattn, _, _ := openPair(t, "glp")
		for _, s := range stmts {
			execBoth(t, pure, mattn, name, s)
		}
		for _, q := range queries {
			ps, err := pure.Prepare(q.q)
			if err != nil {
				t.Fatalf("%s: pure Prepare(%q): %v", name, q.q, err)
			}
			ms, err := mattn.Prepare(q.q)
			if err != nil {
				t.Fatalf("%s: mattn Prepare(%q): %v", name, q.q, err)
			}
			for _, args := range q.args {
				if p, m := rowsOrError(ps, args), rowsOrError(ms, args); p != m {
					t.Errorf("%s: %s %v: musql %s, C %s", name, q.q, args, p, m)
				}
			}
			ps.Close()
			ms.Close()
		}
	}
}
