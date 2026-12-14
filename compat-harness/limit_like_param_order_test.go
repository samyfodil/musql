package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// limitLikeParamDeclines is how many statements of TestLimitLikeParamOrder
// the engine declines where C answers: a LIKE whose column an index holds,
// where the bound value can change C's plan, and a two-way OR of LIKEs over
// one column, whose range terms C may combine into one.
const limitLikeParamDeclines = 636

// TestLimitLikeParamOrder holds a LIMIT or OFFSET with no ORDER BY over a
// join filtered by LIKEs with bound patterns to C's rows in C's order (#655).
// C plans such a LIKE with the value bound; where its column is in no index
// that value cannot change the plan, so the order is C's. The shapes vary the
// OR, the LIMIT and OFFSET, the join order and kind, the indexes, where the
// rows are stored, and reverse_unordered_selects. A statement may decline;
// none may differ.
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
