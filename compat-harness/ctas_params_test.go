package compat

// CREATE TABLE ... AS SELECT with bound parameters (#713).

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

func ctasDump(t *testing.T, db *sql.DB, q string) string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		return "error: " + err.Error()
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	fmt.Fprintln(&b, cols)
	vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for _, v := range vals {
			fmt.Fprintf(&b, "%T:%v|", v, v)
		}
		b.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		return "error: " + err.Error()
	}
	return b.String()
}

func TestCTASBoundParameters(t *testing.T) {
	c, m := boundPair(t, []string{
		`CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, u INT)`,
		`INSERT INTO h VALUES(1,'a',3),(2,'b',1),(3,'c',2)`,
	})
	for i, st := range []struct {
		create string
		runs   [][]any // the statement runs once per entry, the table dropped in between
	}{
		{`CREATE TABLE t AS SELECT ? AS v`, [][]any{{7}, {"x"}, {2.5}, {nil}, {[]byte("z")}}},
		{`CREATE TABLE t AS SELECT ?`, [][]any{{7}}},
		{`CREATE TABLE t AS SELECT id FROM h WHERE u > ?`, [][]any{{1}, {2}, {0}}},
		{`CREATE TEMP TABLE t AS SELECT id, w FROM h WHERE u = ?`, [][]any{{3}, {1}}},
		{`CREATE TABLE IF NOT EXISTS t AS SELECT id FROM h ORDER BY id LIMIT ?`, [][]any{{2}, {1}}},
		{`CREATE TABLE t AS SELECT id FROM h ORDER BY id LIMIT ? OFFSET ?`, [][]any{{1, 1}, {2, 0}}},
		{`CREATE TABLE t AS SELECT ?2 AS a, ?1 AS b, ? AS c`, [][]any{{1, 2, 3}}},
		{`CREATE TABLE t AS SELECT :a AS a, @b AS b, :a AS c FROM h WHERE id = $d`,
			[][]any{{sql.Named("a", 5), sql.Named("b", "q"), sql.Named("d", 2)}, {6, 7, 3}}},
		{`CREATE TABLE t AS SELECT w, ? AS k FROM h UNION ALL SELECT ?, id FROM h WHERE u < ? ORDER BY 1, 2`, [][]any{{1, "n", 3}}},
		{`CREATE TABLE t AS WITH q(x) AS (SELECT ?) SELECT x, x + ? AS y FROM q`, [][]any{{1, 2}, {10, 20}}},
		{`CREATE TABLE t AS SELECT * FROM (SELECT ? AS v, id FROM h WHERE u >= ?) WHERE id > ?`, [][]any{{"d", 2, 0}, {"e", 1, 1}}},
		{`CREATE TABLE t AS SELECT u, count(*) AS n FROM h GROUP BY u HAVING u > ? ORDER BY u`, [][]any{{1}}},
		{`CREATE TABLE t AS SELECT (SELECT w FROM h WHERE id = ?) AS w, CAST(? AS INT) AS n`, [][]any{{3, "9"}}},
	} {
		// Each shape through a prepared statement, then unprepared.
		for _, prepared := range []bool{true, false} {
			var ps [2]*sql.Stmt
			for j, args := range st.runs {
				var got [2]string
				for k, db := range []*sql.DB{c, m} {
					run := db.Exec
					if prepared {
						if ps[k] == nil {
							p, err := db.Prepare(st.create)
							if err != nil {
								t.Fatalf("%d %s: prepare (%d): %v", i, st.create, k, err)
							}
							ps[k] = p
							defer p.Close()
						}
						run = func(_ string, a ...any) (sql.Result, error) { return ps[k].Exec(a...) }
					}
					if _, err := run(st.create, args...); err != nil {
						got[k] = "exec failed: " + err.Error()
						continue
					}
					got[k] = ctasDump(t, db, `SELECT * FROM t`) + ctasDump(t, db, `SELECT name, type FROM pragma_table_info('t')`)
				}
				if got[0] != got[1] || strings.HasPrefix(got[0], "exec failed") {
					t.Errorf("%s %v (prepared=%v, run %d)\n cgo:  %s\n musql: %s", st.create, args, prepared, j, got[0], got[1])
				}
				for _, db := range []*sql.DB{c, m} {
					if _, err := db.Exec(`DROP TABLE IF EXISTS t`); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
	}

	// IF NOT EXISTS over an existing table takes the arguments and does nothing.
	for _, db := range []*sql.DB{c, m} {
		if _, err := db.Exec(`CREATE TABLE t(z)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS t AS SELECT ? AS v`, 1); err != nil {
			t.Errorf("if not exists: %v", err)
		}
	}
	// musql refuses a wrong count, as for every statement (mattn does not).
	for _, args := range [][]any{nil, {1, 2}} {
		if _, err := m.Exec(`CREATE TABLE t2 AS SELECT ? AS v`, args...); err == nil {
			t.Errorf("%d arguments for one parameter: accepted", len(args))
		}
	}
	const q = `SELECT name, sql FROM sqlite_master WHERE name LIKE 't%' ORDER BY name`
	if a, b := ctasDump(t, c, q), ctasDump(t, m, q); a != b {
		t.Errorf("catalog:\n cgo:  %s\n musql: %s", a, b)
	}

	// Inside a transaction, and into an attached database.
	for _, db := range []*sql.DB{c, m} {
		for _, s := range []string{`ATTACH '` + t.TempDir() + `/aux.db' AS aux`, `BEGIN`} {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
		for _, s := range []string{`CREATE TABLE x AS SELECT w FROM h WHERE u > ?`, `CREATE TABLE aux.y AS SELECT w FROM h WHERE u < ?`} {
			if _, err := db.Exec(s, 2); err != nil {
				t.Errorf("%s: %v", s, err)
			}
		}
		if _, err := db.Exec(`COMMIT`); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{`SELECT * FROM x`, `SELECT * FROM aux.y`} {
		if a, b := ctasDump(t, c, q), ctasDump(t, m, q); a != b {
			t.Errorf("%s:\n cgo:  %s\n musql: %s", q, a, b)
		}
	}
}
