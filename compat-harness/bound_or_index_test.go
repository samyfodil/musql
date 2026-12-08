package compat

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// TestBoundOrWalksIndex: an OR of comparisons whose operands are bound
// parameters reads rows in the order C does. "b = ?1 OR b > ?1" combines into
// one range on the index, as two references to one variable compare equal in
// whereCombineDisjuncts; "b = ? OR b > ?" walks the index once per disjunct.
// No ORDER BY, so the walk order itself is compared, and a prepared statement
// re-run with other bindings must keep answering as C does (#608).
func TestBoundOrWalksIndex(t *testing.T) {
	setup := []string{
		`CREATE TABLE t(a INTEGER, b INTEGER, c TEXT)`,
		`CREATE INDEX tb ON t(b)`,
		`CREATE TABLE u(a INTEGER, b INTEGER, c TEXT)`,
	}
	for i := range 60 {
		setup = append(setup,
			fmt.Sprintf(`INSERT INTO t VALUES(%d, %d, 'c%d')`, i, i%7, i%5),
			fmt.Sprintf(`INSERT INTO u VALUES(%d, %d, 'c%d')`, i, i%7, i%5))
	}
	c, m := boundPair(t, setup)
	wheres := []struct {
		w string
		n int
	}{
		{`b = ?1 OR b > ?1`, 1},
		{`b > ?1 OR b = ?1`, 1},
		{`b = ?1 OR b < ?1`, 1},
		{`b < ?1 OR b = ?1`, 1},
		{`b = ?1 OR b >= ?1`, 1},
		{`b <= ?1 OR b < ?1`, 1},
		{`b < ?1 OR b > ?1`, 1},
		{`b = ?1 OR ?1 < b`, 1},
		{`b = :x OR b > :x`, 1},
		{`b = $x OR b > $x`, 1},
		{`b = ?2 OR b > ?2`, 2},
		{`b = ? OR b > ?`, 2},
		{`b > ? OR b = ?`, 2},
		{`b = ? OR b < ?`, 2},
		{`b = ?1 OR b > ?2`, 2},
		{`b = ? OR b > ?1`, 1},
		{`b = ?1 OR b > ?01`, 1},
		{`b BETWEEN ?1 AND ?2 OR b = ?1`, 2},
		{`b = ?1 OR b BETWEEN ?1 AND ?2`, 2},
		{`(b = ?1 AND c = 'c1') OR b > ?1`, 1},
		{`b = ?1 OR b > ?1 OR b < ?2`, 2},
		{`b = 2.5 OR b > ?1`, 1},
		{`b = ?1 OR b > 2.5`, 1},
		{`b = ?1 OR b = ?1`, 1},
		{`b = ? OR b = ?`, 2},
	}
	bindings := [][]any{
		{2.5, 2.5},
		{2, 2},
		{2, 4.5},
		{4.5, 1},
		{3.0, 5},
		{"3", 4},
	}
	n := 0
	for _, tab := range []string{"t", "u"} {
		for _, w := range wheres {
			q := `SELECT a FROM ` + tab + ` WHERE ` + w.w
			cs, err := c.Prepare(q)
			if err != nil {
				t.Fatalf("cgo prepare %s: %v", q, err)
			}
			ms, err := m.Prepare(q)
			if err != nil {
				t.Fatalf("musql prepare %s: %v", q, err)
			}
			for _, b := range bindings {
				args := bindArgs(w.w, b[:w.n])
				cv, mv := stmtRows(cs, args), stmtRows(ms, args)
				if cv != mv {
					n++
					t.Errorf("%s with %v\n  cgo:   %s\n  musql: %s", q, b, cv, mv)
				}
				if cv, mv := boundRows(c, q, args...), boundRows(m, q, args...); cv != mv {
					n++
					t.Errorf("unprepared %s with %v\n  cgo:   %s\n  musql: %s", q, b, cv, mv)
				}
			}
			cs.Close()
			ms.Close()
		}
	}
	if n > 0 {
		t.Errorf("%d bound OR walks diverged", n)
	}
}

// bindArgs names the arguments for a named parameter's statement.
func bindArgs(w string, b []any) []any {
	if strings.Contains(w, ":x") || strings.Contains(w, "$x") {
		return []any{sql.Named("x", b[0])}
	}
	return b
}

func stmtRows(st *sql.Stmt, args []any) string {
	rows, err := st.Query(args...)
	if err != nil {
		return "ERR:" + boundErrShort(err)
	}
	defer rows.Close()
	var out string
	for rows.Next() {
		var v any
		if err := rows.Scan(&v); err != nil {
			return "SCANERR:" + err.Error()
		}
		out += fmt.Sprintf("%v,", v)
	}
	if rows.Err() != nil {
		return "ERR:" + boundErrShort(rows.Err())
	}
	return out
}
