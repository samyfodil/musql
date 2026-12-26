package compat

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// A LIMIT or OFFSET bound at run time sizes the sorter as a literal does, each
// run of a prepared statement by its own arguments. Not over an index that
// delivers the ORDER BY: the planner declines a parameter LIMIT, so this
// engine sorts where C walks the index.
func TestOrderLimitDeferredParams(t *testing.T) {
	queries := []struct {
		q    string
		args [][]any
	}{
		{"SELECT id, x FROM h ORDER BY u LIMIT ?", [][]any{{1}, {2}, {3}, {0}, {-1}, {1}}},
		{"SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT ?)", [][]any{{1}, {2}, {3}, {0}, {-1}, {2}}},
		{"SELECT x FROM (SELECT id, x FROM h ORDER BY u LIMIT ?)", [][]any{{1}, {2}, {3}}},
		{"SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT ?) WHERE id > 0", [][]any{{1}, {2}, {3}, {0}}},
		{"SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT ? OFFSET ?) WHERE id > 0", [][]any{{1, 1}, {2, 0}, {1, 2}, {0, 1}, {2, -3}, {1, int64(9223372036854775807)}}},
		{"SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 1 OFFSET ?) WHERE id > 0", [][]any{{0}, {1}, {2}, {5}}},
		{"SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 0 OFFSET ?) WHERE id > 0", [][]any{{"abc"}}},
		{"SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT ? OFFSET ?) WHERE id > 0", [][]any{{0, "abc"}, {"abc", 0}, {1, "abc"}}},
		{"SELECT * FROM (SELECT u, id FROM h ORDER BY u DESC, id LIMIT ? OFFSET ?) WHERE id > 0", [][]any{{2, 1}, {3, 0}, {10, 2}}},
		{"SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u LIMIT ?) ORDER BY id", [][]any{{1}, {2}, {3}, {0}}},
		{"SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u DESC LIMIT ?) ORDER BY id", [][]any{{1}, {2}, {3}}},
		{"SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u LIMIT ? OFFSET ?) ORDER BY id", [][]any{{1, 1}, {2, 1}, {1, 3}}},
		{"SELECT id FROM h WHERE id IN (SELECT x FROM (SELECT id, x FROM h ORDER BY u LIMIT ?)) ORDER BY id", [][]any{{1}, {2}, {3}}},
		{"SELECT (SELECT x FROM (SELECT id, x FROM h ORDER BY u LIMIT ?))", [][]any{{1}, {2}, {3}}},
		{"SELECT (SELECT group_concat(id) FROM (SELECT id FROM h ORDER BY u LIMIT ?))", [][]any{{2}, {3}}},
	}
	for _, rows := range []struct{ name, insert string }{{"late", orderLimitRowsLate}, {"early", orderLimitRowsEarly}} {
		for _, store := range []string{"", "VACUUM"} {
			pure, mattn, _, _ := openPair(t, "olp")
			for _, s := range []string{orderLimitTable, rows.insert, "ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL", store} {
				if s != "" {
					execBoth(t, pure, mattn, rows.name, s)
				}
			}
			for _, q := range queries {
				ps, err := pure.Prepare(q.q)
				if err != nil {
					t.Fatalf("%s: pure Prepare(%q): %v", rows.name, q.q, err)
				}
				ms, err := mattn.Prepare(q.q)
				if err != nil {
					t.Fatalf("%s: mattn Prepare(%q): %v", rows.name, q.q, err)
				}
				for _, args := range q.args {
					p, m := rowsOrError(ps, args), rowsOrError(ms, args)
					if p != m {
						t.Errorf("%s/%s: %s %v: musql %s, C %s", rows.name, store, q.q, args, p, m)
					}
				}
				ps.Close()
				ms.Close()
			}
		}
	}
}

// rowsOrError is a statement's rows, or "ERR" for any error.
func rowsOrError(st *sql.Stmt, args []any) string {
	rs, err := st.Query(args...)
	if err != nil {
		return "ERR"
	}
	defer rs.Close()
	cols, err := rs.Columns()
	if err != nil {
		return "ERR"
	}
	var out []string
	for rs.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rs.Scan(ptrs...); err != nil {
			return "ERR"
		}
		cells := make([]string, len(vals))
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			cells[i] = fmt.Sprint(v)
		}
		out = append(out, strings.Join(cells, "|"))
	}
	if rs.Err() != nil {
		return "ERR"
	}
	return "[" + strings.Join(out, " ; ") + "]"
}
