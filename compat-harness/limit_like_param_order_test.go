package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// limitLikeParamDeclines is how many statements of TestLimitLikeParamOrder
// the engine declines where C answers.
const limitLikeParamDeclines = 0

// TestLimitLikeParamOrder holds a LIMIT or OFFSET with no ORDER BY over a
// join filtered by LIKEs with bound patterns to C's rows in C's order (#655).
// C plans such a LIKE with the value bound, and so does the engine. The
// shapes vary the OR, the LIMIT and OFFSET, the join order and kind, the
// indexes, where the rows are stored, and reverse_unordered_selects.
func TestLimitLikeParamOrder(t *testing.T) {
	base := []string{
		`CREATE TABLE i(id INTEGER PRIMARY KEY, vis INT, sk TEXT, c INT)`,
		`CREATE TABLE v(id INTEGER PRIMARY KEY, item INT, name TEXT)`,
	}
	rows := []string{
		`WITH RECURSIVE r(k) AS (SELECT 1 UNION ALL SELECT k+1 FROM r WHERE k<50) INSERT INTO i SELECT k, k%2, 'x'||k, 50-k FROM r`,
		`WITH RECURSIVE r(k) AS (SELECT 1 UNION ALL SELECT k+1 FROM r WHERE k<50) INSERT INTO v SELECT k, k, 'n'||k FROM r`,
		`WITH RECURSIVE r(k) AS (SELECT 3 UNION ALL SELECT k+3 FROM r WHERE k<48) INSERT INTO v SELECT 100-k, k, 'm'||k FROM r`,
	}
	indexes := map[string]string{
		"ic": `CREATE INDEX ic ON i(c)`,
		"iv": `CREATE INDEX iv ON i(vis)`,
		"vi": `CREATE INDEX vi ON v(item)`,
	}
	var configs [][]string
	for mask := 0; mask < 8; mask++ {
		var c []string
		for b, n := range []string{"ic", "iv", "vi"} {
			if mask&(1<<b) != 0 {
				c = append(c, n)
			}
		}
		configs = append(configs, c)
	}
	// An index holding a LIKE's column: its range terms can reach a loop.
	configs = append(configs, []string{"ic", "iv", "vi", "isk"}, []string{"iv", "vi", "vname"})
	indexes["isk"] = `CREATE INDEX isk ON i(sk)`
	indexes["vname"] = `CREATE INDEX vname ON v(name)`

	type query struct {
		q    string
		args []any
	}
	var queries []query
	pats := [][2]string{{"%1%", "%1%"}, {"x1%", "n1%"}, {"%3", "m%"}}
	two := []string{
		`SELECT i.id FROM i JOIN v ON v.item=i.id WHERE i.vis=1 AND (i.sk LIKE ? OR v.name LIKE ?) LIMIT 3`,
		`SELECT i.id FROM i JOIN v ON v.item=i.id WHERE i.vis=1 AND (i.sk LIKE ? OR v.name LIKE ?) LIMIT 1`,
		`SELECT i.id, v.id FROM i JOIN v ON v.item=i.id WHERE i.vis=1 AND (i.sk LIKE ? OR v.name LIKE ?) LIMIT 4 OFFSET 2`,
		`SELECT i.id, v.name FROM i JOIN v ON v.item=i.id WHERE i.vis=1 AND (i.sk LIKE ? OR v.name LIKE ?) LIMIT -1 OFFSET 3`,
		`SELECT i.id, v.id FROM i JOIN v ON v.item=i.id WHERE (i.sk LIKE ? OR v.name LIKE ?) LIMIT 5`,
		`SELECT i.id, v.id FROM i JOIN v ON v.item=i.id WHERE i.c>10 AND (i.sk LIKE ? OR v.name LIKE ?) LIMIT 3`,
		`SELECT v.id, i.id FROM v JOIN i ON v.item=i.id WHERE i.vis=1 AND (i.sk LIKE ? OR v.name LIKE ?) LIMIT 3`,
		`SELECT v.id, i.id FROM v, i WHERE v.item=i.id AND i.vis=1 AND (v.name LIKE ? OR i.sk LIKE ?) LIMIT 3 OFFSET 1`,
		`SELECT i.id, v.id FROM i LEFT JOIN v ON v.item=i.id WHERE i.vis=1 AND (i.sk LIKE ? OR v.name LIKE ?) LIMIT 3`,
		`SELECT i.id, v.id FROM i LEFT JOIN v ON v.item=i.id AND v.name LIKE ? WHERE i.vis=1 AND i.sk NOT LIKE ? LIMIT 4`,
		`SELECT i.id, v.id FROM i JOIN v ON v.item=i.id WHERE i.vis=1 AND (like(?, i.sk) OR v.name GLOB ?) LIMIT 3`,
		`SELECT i.id, v.id FROM i JOIN v ON v.item=i.id WHERE i.vis=1 AND (i.sk LIKE ? OR v.name LIKE ? OR i.c=7) LIMIT 3`,
		`SELECT i.id, v.id FROM i JOIN v ON v.item=i.id WHERE i.vis=1 AND (i.sk LIKE ? OR i.sk LIKE ?) LIMIT 3`,
		`SELECT i.id FROM i WHERE i.sk LIKE ? OR i.c LIKE ? LIMIT 3`,
		`SELECT i.id FROM i WHERE i.vis=1 AND (i.c=7 OR i.sk LIKE ?) AND i.sk NOT LIKE ? LIMIT 3`,
	}
	one := []string{
		`SELECT i.id FROM i JOIN v ON v.item=i.id WHERE i.vis=1 AND i.sk LIKE ? LIMIT 3`,
		`SELECT i.id, v.id FROM i JOIN v ON v.item=i.id WHERE i.vis=1 AND v.name LIKE ? LIMIT 3`,
		`SELECT v.id, i.id FROM v JOIN i ON v.item=i.id WHERE v.name LIKE ? LIMIT 2 OFFSET 2`,
		`SELECT i.id, v.id FROM i LEFT JOIN v ON v.item=i.id WHERE i.sk LIKE ? LIMIT 4`,
		`SELECT i.id FROM i WHERE i.sk LIKE ? LIMIT 3`,
		`SELECT i.id FROM i WHERE i.vis=1 AND i.sk LIKE ? LIMIT 2 OFFSET 1`,
		`SELECT i.id FROM i WHERE i.c>5 AND i.sk GLOB ? LIMIT 3`,
		`SELECT (SELECT v.id FROM v WHERE v.item=i.id AND v.name LIKE ?) FROM i WHERE i.vis=0 LIMIT 5`,
		// A LIKE over an expression: the planner does not take these.
		`SELECT i.id FROM i WHERE lower(i.sk) LIKE ? LIMIT 3`,
		`SELECT group_concat(i.id) FROM i WHERE lower(i.sk) LIKE ?`,
		`SELECT i.id, count(*) FROM i WHERE lower(i.sk) LIKE ?`,
		`SELECT (SELECT v.id FROM v WHERE lower(v.name) LIKE ?) FROM i WHERE i.vis=1 LIMIT 2`,
	}
	for _, p := range pats {
		for _, q := range two {
			queries = append(queries, query{q, []any{p[0], p[1]}})
		}
		for _, q := range one {
			queries = append(queries, query{q, []any{p[0]}})
			queries = append(queries, query{q, []any{p[1]}})
		}
	}

	answer := func(db *sql.DB, q string, args []any) string {
		rs, err := db.Query(q, args...)
		if err != nil {
			return "ERR"
		}
		defer rs.Close()
		cols, _ := rs.Columns()
		var b strings.Builder
		for rs.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for k := range vals {
				ptrs[k] = &vals[k]
			}
			if err := rs.Scan(ptrs...); err != nil {
				return "ERR"
			}
			fmt.Fprintf(&b, " %v", vals)
		}
		if rs.Err() != nil {
			return "ERR"
		}
		return b.String()
	}

	declined, wrong := 0, 0
	for _, cfg := range configs {
		for _, compact := range []bool{false, true} {
			setup := append([]string(nil), base...)
			for _, n := range cfg {
				setup = append(setup, indexes[n])
			}
			setup = append(setup, rows...)
			if compact {
				setup = append(setup, `VACUUM`)
			}
			name := strings.Join(cfg, ",")
			if compact {
				name += " compacted"
			}
			var got [2][]string
			for e, drv := range []string{"sqlite", "sqlite3"} {
				db, err := sql.Open(drv, filepath.Join(t.TempDir(), "e.db"))
				if err != nil {
					t.Fatal(err)
				}
				db.SetMaxOpenConns(1)
				for _, s := range setup {
					if _, err := db.Exec(s); err != nil {
						t.Fatalf("%s: %s: %v", drv, s, err)
					}
				}
				for _, rev := range []string{"0", "1"} {
					if _, err := db.Exec(`PRAGMA reverse_unordered_selects=` + rev); err != nil {
						t.Fatal(err)
					}
					for _, q := range queries {
						got[e] = append(got[e], answer(db, q.q, q.args))
					}
				}
				db.Close()
			}
			for k := range got[0] {
				q := queries[k%len(queries)]
				where := fmt.Sprintf("[%s reverse=%v] %s %q", name, k >= len(queries), q.q, q.args)
				switch {
				case got[0][k] == got[1][k]:
				case got[0][k] == "ERR":
					declined++
					t.Logf("declined: %s", where)
				default:
					wrong++
					t.Errorf("%s\n  musql: %s\n  cgo:   %s", where, got[0][k], got[1][k])
				}
			}
		}
	}
	t.Logf("statements=%d declined=%d wrong=%d", 2*len(queries)*2*len(configs), declined, wrong)
	if declined != limitLikeParamDeclines {
		t.Errorf("declined %d statements, recorded %d", declined, limitLikeParamDeclines)
	}
}

// TestLikeParamRebind runs each statement prepared once with patterns that
// do and do not give the LIKE optimization a prefix, twice over on the same
// connection, under both settings of case_sensitive_like. C re-prepares the
// statement whenever such a pattern is bound again (sqlite3VdbeSetVarmask),
// so its plan, and the order of a LIMIT with no ORDER BY, follows the value;
// a program the engine keeps across executions must not keep the first's.
func TestLikeParamRebind(t *testing.T) {
	base := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT, b TEXT COLLATE NOCASE, n INT, k TEXT)`,
		`WITH RECURSIVE r(k) AS (SELECT 1 UNION ALL SELECT k+1 FROM r WHERE k<64)
		 INSERT INTO t SELECT k,
		   CASE k%8 WHEN 0 THEN 'ab' WHEN 1 THEN 'AB' WHEN 2 THEN 'Abc' WHEN 3 THEN 'xab'
		     WHEN 4 THEN 'b' WHEN 5 THEN 'a_c' WHEN 6 THEN '12' ELSE 'ab%' END || (k*7%11),
		   CASE k%5 WHEN 0 THEN 'Ab' WHEN 1 THEN 'aB' WHEN 2 THEN 'ba' WHEN 3 THEN 'ab' ELSE '1' END || (k*5%13),
		   CASE WHEN k%6=0 THEN 'x'||k ELSE k*3%17 END,
		   CASE k%3 WHEN 0 THEN 'AB' ELSE 'ab' END || (k%9)
		 FROM r`,
		`UPDATE t SET a=CAST(a AS BLOB) WHERE id%13=0`,
	}
	indexes := map[string]string{
		"ta": `CREATE INDEX ta ON t(a)`,
		"tb": `CREATE INDEX tb ON t(b)`,
		"tn": `CREATE INDEX tn ON t(n)`,
		"tl": `CREATE INDEX tl ON t(lower(k))`,
		"tp": `CREATE INDEX tp ON t(b) WHERE n > 5`,
	}
	configs := [][]string{nil, {"ta", "tb", "tn"}, {"ta", "tb", "tn", "tl", "tp"}}
	one := []string{
		`SELECT id FROM t WHERE a LIKE ? LIMIT 4`,
		`SELECT id, b FROM t WHERE b LIKE ? LIMIT 4`,
		`SELECT id FROM t WHERE a GLOB ? LIMIT 4`,
		`SELECT id FROM t WHERE n LIKE ? LIMIT 4`,
		`SELECT id FROM t WHERE k LIKE ? AND id > 3 LIMIT 4`,
		`SELECT id FROM t WHERE lower(k) LIKE ? LIMIT 4`,
		`SELECT t.id, u.id FROM t JOIN t AS u ON u.n=t.id WHERE t.a LIKE ? LIMIT 5`,
		`SELECT id FROM t WHERE a LIKE ? ESCAPE '\' LIMIT 4`,
		`SELECT id FROM t WHERE rowid LIKE ? LIMIT 4`,
		`SELECT count(*), min(id) FROM t WHERE a LIKE ?`,
		`SELECT id FROM t WHERE a LIKE ?1 OR b LIKE ?1 LIMIT 4`,
		`SELECT id FROM t WHERE b LIKE ? AND n > 5 LIMIT 4`,
		`SELECT id, (SELECT u.id FROM t AS u WHERE u.n=t.id AND u.a LIKE ?) FROM t WHERE id < 20 LIMIT 6`,
		`SELECT id FROM t WHERE id IN (SELECT n FROM t AS u WHERE u.a LIKE ?) LIMIT 4`,
		`SELECT id FROM t WHERE EXISTS (SELECT 1 FROM t AS u WHERE u.n=t.id AND u.b LIKE ?) LIMIT 4`,
		`SELECT x FROM (SELECT id AS x FROM t WHERE a LIKE ? LIMIT 3)`,
		`WITH c AS (SELECT id, a FROM t WHERE a LIKE ?) SELECT id FROM c LIMIT 3`,
		`SELECT id FROM t WHERE a LIKE ? UNION ALL SELECT id FROM t WHERE b LIKE 'a%' LIMIT 5`,
	}
	two := []string{
		`SELECT id FROM t WHERE (a LIKE ? OR a LIKE ?) LIMIT 4`,
		`SELECT id FROM t WHERE a LIKE ? AND b LIKE ? LIMIT 4`,
		`SELECT id FROM t WHERE (b LIKE ? OR b GLOB ?) LIMIT 4`,
	}
	pats := []any{"ab%", "%b", "AB%", "a_c%", "ab", `a\_c%`, "12%", "1%", "-%", "a*", "A?c*",
		int64(12), []byte("ab%"), nil, "x%", "b%", "ab%"}

	type run struct {
		q    string
		args []any
	}
	answer := func(st *sql.Stmt, args []any) string {
		rs, err := st.Query(args...)
		if err != nil {
			return "ERR"
		}
		defer rs.Close()
		cols, _ := rs.Columns()
		var b strings.Builder
		for rs.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for k := range vals {
				ptrs[k] = &vals[k]
			}
			if err := rs.Scan(ptrs...); err != nil {
				return "ERR"
			}
			fmt.Fprintf(&b, " %v", vals)
		}
		if rs.Err() != nil {
			return "ERR"
		}
		return b.String()
	}

	declined, wrong, total := 0, 0, 0
	for _, cfg := range configs {
		for _, compact := range []bool{false, true} {
			setup := append([]string(nil), base...)
			for _, n := range cfg {
				setup = append(setup, indexes[n])
			}
			if compact {
				setup = append(setup, `VACUUM`)
			}
			name := strings.Join(cfg, ",")
			if compact {
				name += " compacted"
			}
			var got [2][]string
			var runs []run
			for e, drv := range []string{"sqlite", "sqlite3"} {
				db, err := sql.Open(drv, filepath.Join(t.TempDir(), "e.db"))
				if err != nil {
					t.Fatal(err)
				}
				db.SetMaxOpenConns(1)
				for _, s := range setup {
					if _, err := db.Exec(s); err != nil {
						t.Fatalf("%s: %s: %v", drv, s, err)
					}
				}
				stmts := map[string]*sql.Stmt{}
				for _, q := range append(append([]string(nil), one...), two...) {
					st, err := db.Prepare(q)
					if err != nil {
						t.Fatalf("%s: prepare %s: %v", drv, q, err)
					}
					stmts[q] = st
				}
				runs = runs[:0]
				for _, csl := range []string{"0", "1"} {
					if _, err := db.Exec(`PRAGMA case_sensitive_like=` + csl); err != nil {
						t.Fatal(err)
					}
					for range 2 {
						for _, q := range one {
							for _, p := range pats {
								runs = append(runs, run{q, []any{p}})
								got[e] = append(got[e], answer(stmts[q], []any{p}))
							}
						}
						for _, q := range two {
							for i, p := range pats {
								args := []any{p, pats[(i+3)%len(pats)]}
								runs = append(runs, run{q, args})
								got[e] = append(got[e], answer(stmts[q], args))
							}
						}
					}
				}
				for _, st := range stmts {
					st.Close()
				}
				db.Close()
			}
			for k := range got[0] {
				total++
				where := fmt.Sprintf("[%s csl=%d] %s %q", name, k*2/len(got[0]), runs[k].q, runs[k].args)
				switch {
				case got[0][k] == got[1][k]:
				case got[0][k] == "ERR":
					declined++
					t.Logf("declined: %s", where)
				default:
					wrong++
					t.Errorf("%s\n  musql: %s\n  cgo:   %s", where, got[0][k], got[1][k])
				}
			}
		}
	}
	t.Logf("statements=%d declined=%d wrong=%d", total, declined, wrong)
	if declined != 0 {
		t.Errorf("declined %d statements", declined)
	}
}
