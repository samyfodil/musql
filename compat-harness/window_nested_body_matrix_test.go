package compat

import (
	"database/sql"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// windowNestedBodyDeclines is how many queries of TestWindowNestedBodyMatrix
// the engine declines where C answers, and windowNestedBodyOrderOnly how many
// it answers with C's rows in another order. Both may only go down.
const (
	windowNestedBodyDeclines  = 483
	windowNestedBodyOrderOnly = 125
)

// TestWindowNestedBodyMatrix holds windows over a join to a body that is not
// a plain subquery of one table to C's rows in C's order: a subquery holding
// one of its own (in FROM, in WHERE, as a result column), a CTE and a view,
// also beside an EXISTS in the window query's own WHERE, each forward and
// under reverse_unordered_selects (#609). A query may decline or, as pinned,
// hand C's rows over in another order; none may answer other rows.
func TestWindowNestedBodyMatrix(t *testing.T) {
	base := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		`CREATE VIEW vk AS SELECT coalesce(d,'z') k, a FROM u`,
		`CREATE VIEW vko AS SELECT coalesce(d,'z') k, a FROM u ORDER BY d`,
		`CREATE VIEW vkn AS SELECT k, a FROM (SELECT coalesce(d,'z') k, a FROM u)`,
		`CREATE VIEW vkw AS SELECT coalesce(d,'z') k, a FROM u WHERE a IN (SELECT b FROM t)`,
		`CREATE VIEW vke AS SELECT coalesce(d,'z') k, a FROM u WHERE EXISTS (SELECT 1 FROM t WHERE t.b=u.a)`,
	}
	issue := []string{`CREATE INDEX ta ON t(a)`, `CREATE INDEX tcb ON t(c,b)`, `CREATE INDEX ub ON u(a)`}
	configs := []struct {
		name  string
		extra []string
	}{
		{"none", nil},
		{"issue", issue},
		{"analyzed", append(append([]string(nil), issue...), `ANALYZE`)},
		{"covering", []string{`CREATE INDEX tb ON t(b)`, `CREATE INDEX tc ON t(c)`}},
		{"wide", []string{`CREATE INDEX tabc ON t(a,b,c)`, `CREATE INDEX ud ON u(d,a)`}},
	}
	// Each body hands out k and a, read off the table u.
	const plain = `SELECT coalesce(d,'z') k, a FROM u`
	bodies := []struct{ family, with, item string }{
		{"plain", ``, `(` + plain + `)`},
		{"plain", ``, `(` + plain + ` ORDER BY d)`},
		{"nested", ``, `(SELECT k, a FROM (` + plain + `))`},
		{"nested", ``, `(SELECT coalesce(d,'z') k, a FROM (SELECT d, a FROM u WHERE id>0))`},
		{"nested", ``, `(SELECT k, a FROM (` + plain + ` ORDER BY d))`},
		{"nested", ``, `(SELECT k, a FROM (` + plain + `) ORDER BY k)`},
		{"nested", ``, `(` + plain + ` WHERE a IN (SELECT b FROM t))`},
		{"nested", ``, `(` + plain + ` WHERE EXISTS (SELECT 1 FROM t WHERE t.b=u.a))`},
		{"nested", ``, `(` + plain + ` WHERE id <> (SELECT min(id) FROM t))`},
		{"nested", ``, `(` + plain + ` WHERE NOT EXISTS (SELECT 1 FROM t WHERE t.b=u.a))`},
		{"nested", ``, `(` + plain + ` WHERE EXISTS (SELECT 1 FROM t WHERE t.a=u.a AND t.c>'w'))`},
		{"nested", ``, `(SELECT (SELECT max(c) FROM t WHERE t.a=u.a) k, a FROM u)`},
		{"nested", ``, `(SELECT (SELECT max(c) FROM t WHERE t.a=u.a) k, a FROM u WHERE EXISTS (SELECT 1 FROM t WHERE t.b=u.a))`},
		{"nested", ``, `(` + plain + ` WHERE a IN (SELECT b FROM t) ORDER BY d)`},
		{"cte", `WITH x AS (` + plain + `) `, `x`},
		{"cte", `WITH x AS MATERIALIZED (` + plain + `) `, `x`},
		{"cte", `WITH x AS NOT MATERIALIZED (` + plain + `) `, `x`},
		{"cte", `WITH x AS (` + plain + ` ORDER BY d) `, `x`},
		{"cte", `WITH x AS MATERIALIZED (` + plain + ` ORDER BY d) `, `x`},
		{"cte", `WITH x AS (SELECT k, a FROM (` + plain + `)) `, `x`},
		{"cte", `WITH y AS (` + plain + `) `, `(SELECT k, a FROM y)`},
		{"cte", `WITH x AS (` + plain + ` WHERE EXISTS (SELECT 1 FROM t WHERE t.b=u.a)) `, `x`},
		{"view", ``, `vk`},
		{"view", ``, `vko`},
		{"view", ``, `vkn`},
		{"view", ``, `vkw`},
		{"view", ``, `vke`},
		{"view", ``, `(SELECT k, a FROM vk)`},
	}
	joins := []string{
		`t o LEFT JOIN X x ON x.a=o.b`,
		`t o JOIN X x ON x.a=o.b`,
		`X x LEFT JOIN t o ON o.b=x.a`,
		`t o LEFT JOIN X x ON x.a=o.a`,
		`X x JOIN t o ON o.b=x.a`,
		`t o JOIN X x ON x.a=o.b WHERE exists (SELECT 1 FROM u w WHERE w.a=o.a)`,
	}
	wins := []string{
		`lag(o.id) OVER ()`,
		`row_number() OVER ()`,
		`count(*) OVER (PARTITION BY x.k)`,
		`row_number() OVER (ORDER BY x.k)`,
		`count(*) OVER (PARTITION BY x.k || '')`,
		`count(*) OVER (PARTITION BY o.b)`,
	}
	alone := []string{
		`SELECT x.k, x.a, row_number() OVER () FROM X x`,
		`SELECT x.k, lag(x.a) OVER (ORDER BY x.k) FROM X x`,
		`SELECT x.k, count(*) OVER (PARTITION BY x.a) FROM X x`,
	}
	type query struct{ family, sql string }
	var queries []query
	for _, b := range bodies {
		for _, j := range joins {
			for _, w := range wins {
				queries = append(queries, query{b.family, b.with + `SELECT o.id, x.k, ` + w + ` FROM ` + strings.ReplaceAll(j, "X", b.item)})
			}
		}
		for _, a := range alone {
			queries = append(queries, query{b.family, b.with + strings.ReplaceAll(a, "X", b.item)})
		}
	}

	verbose := os.Getenv("WNB_VERBOSE") != ""
	type tally struct{ same, declined, wrong int }
	families := map[string]*tally{}
	declined, orderOnly := 0, 0
	for _, reverse := range []bool{false, true} {
		for _, cfg := range configs {
			name := cfg.name
			pre := append(append([]string(nil), base...), cfg.extra...)
			if reverse {
				name += "/reverse"
				pre = append(pre, `PRAGMA reverse_unordered_selects=1`)
			}
			var got [2][]string
			for e, drv := range []string{"sqlite", "sqlite3"} {
				dsn := ":memory:"
				if drv == "sqlite" {
					dsn = filepath.Join(t.TempDir(), "e.sqlite")
				}
				db, err := sql.Open(drv, dsn)
				if err != nil {
					t.Fatal(err)
				}
				db.SetMaxOpenConns(1)
				for _, q := range pre {
					if _, err := db.Exec(q); err != nil {
						t.Fatalf("%s: %v", q, err)
					}
				}
				got[e] = make([]string, len(queries))
				for i, q := range queries {
					got[e][i] = queryString(t, db, q.sql)
				}
				db.Close()
			}
			for i, q := range queries {
				f := families[q.family+"/"+map[bool]string{false: "forward", true: "reverse"}[reverse]]
				if f == nil {
					f = &tally{}
					families[q.family+"/"+map[bool]string{false: "forward", true: "reverse"}[reverse]] = f
				}
				switch {
				case got[0][i] == got[1][i]:
					f.same++
				case got[0][i] == "ERR":
					f.declined++
					declined++
					if verbose {
						t.Logf("[%s] declined: %s", name, q.sql)
					}
				case multiset(got[0][i]) == multiset(got[1][i]):
					f.wrong++
					orderOnly++
					if verbose {
						t.Logf("[%s] order only: %s", name, q.sql)
					}
				default:
					f.wrong++
					if verbose {
						t.Errorf("[%s] %s\n  engine: %s\n  cgo:    %s", name, q.sql, got[0][i], got[1][i])
					} else {
						t.Errorf("[%s] %s", name, q.sql)
					}
				}
			}
		}
	}
	for _, k := range []string{"plain", "nested", "cte", "view"} {
		for _, d := range []string{"forward", "reverse"} {
			if f := families[k+"/"+d]; f != nil {
				t.Logf("%s/%s: same=%d declined=%d wrong=%d", k, d, f.same, f.declined, f.wrong)
			}
		}
	}
	t.Logf("wrong in order only: %d", orderOnly)
	if declined != windowNestedBodyDeclines {
		t.Errorf("declined %d queries, recorded %d", declined, windowNestedBodyDeclines)
	}
	if orderOnly != windowNestedBodyOrderOnly {
		t.Errorf("%d queries answered in another order, recorded %d", orderOnly, windowNestedBodyOrderOnly)
	}
}

func multiset(s string) string {
	parts := strings.Split(s, " [")
	sort.Strings(parts[1:])
	return strings.Join(parts, " [")
}
