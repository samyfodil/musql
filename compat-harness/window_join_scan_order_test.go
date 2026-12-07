package compat

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// windowJoinScanOrderDeclines is how many queries of
// TestWindowJoinScanOrderMatrix the engine declines where C answers.
const windowJoinScanOrderDeclines = 49

// TestWindowJoinScanOrderMatrix holds windows over a join to C's rows in C's
// order: the window's sort keeps the join's order among tied rows, so each
// table of the join must be walked as C walks it, a covering index included
// (#589). A query may decline; none may differ.
func TestWindowJoinScanOrderMatrix(t *testing.T) {
	base := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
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
		{"noncovering", []string{`CREATE INDEX tc ON t(c)`, `CREATE INDEX ta ON t(a)`, `CREATE INDEX ud ON u(d)`}},
		{"widestat", []string{`CREATE INDEX tabc ON t(a,b,c)`, `CREATE INDEX tcb ON t(c,b)`, `ANALYZE`}},
		{"real", append(append([]string(nil), issue...), `CREATE TABLE r(x REAL)`)},
		{"realnone", []string{`CREATE TABLE r(x REAL)`}},
		{"nocase", []string{`DROP TABLE u`, `CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT COLLATE NOCASE)`,
			`INSERT INTO u VALUES (1,1,'p'),(2,2,'Q'),(3,3,'P'),(4,1,'r'),(5,2,'q'),(6,9,NULL)`, `CREATE INDEX tcb ON t(c,b)`, `CREATE INDEX ub ON u(a)`}},
	}
	// Each join reads o (the table t) and k from x (the table u, plain or as
	// a subquery); the window keys are spelled over o and K.
	joins := []struct{ from, k string }{
		{`t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=o.b`, `x.k`},
		{`t o LEFT JOIN (SELECT d k, a FROM u) x ON x.a=o.b`, `x.k`},
		{`t o LEFT JOIN u x ON x.a=o.b`, `x.d`},
		{`t o JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=o.b`, `x.k`},
		{`t o JOIN u x ON x.a=o.b`, `x.d`},
		{`t o, u x WHERE x.a=o.b`, `x.d`},
		{`u x LEFT JOIN t o ON o.b=x.a`, `x.d`},
		{`(SELECT coalesce(d,'z') k, a FROM u) x LEFT JOIN t o ON o.b=x.a`, `x.k`},
		{`u x JOIN t o ON o.b=x.a`, `x.d`},
		{`(SELECT coalesce(d,'z') k, a FROM u) x JOIN t o ON o.b=x.a`, `x.k`},
		{`t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=o.a`, `x.k`},
		{`t o LEFT JOIN u x ON x.a=o.a`, `x.d`},
		{`t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u ORDER BY d) x ON x.a=o.b`, `x.k`},
		{`u x LEFT JOIN (SELECT id, a, b, c FROM t ORDER BY c) o ON o.a=x.a`, `x.d`},
		{`u x JOIN (SELECT id, a, b FROM t ORDER BY b) o ON o.a=x.a`, `x.d`},
	}
	wins := []string{
		`count(*) OVER (PARTITION BY K)`,
		`row_number() OVER (ORDER BY K)`,
		`lag(o.id) OVER ()`,
		`count(*) OVER (PARTITION BY o.b)`,
		`lag(o.id) OVER (PARTITION BY K)`,
		`row_number() OVER (PARTITION BY K ORDER BY o.b)`,
		`count(*) OVER (ORDER BY K DESC)`,
		`count(*) OVER (PARTITION BY o.a)`,
		`count(*) OVER (PARTITION BY K || '')`,
		`row_number() OVER (ORDER BY K COLLATE NOCASE, o.b)`,
	}
	var queries []string
	for _, j := range joins {
		for _, w := range wins {
			queries = append(queries, `SELECT o.id, `+j.k+`, `+strings.ReplaceAll(w, "K", j.k)+` FROM `+j.from)
		}
	}
	queries = append(queries,
		`SELECT o.id, count(*) OVER (PARTITION BY o.b) FROM t o`,
		`SELECT o.id, o.c, row_number() OVER (ORDER BY o.b) FROM t o`,
		`SELECT o.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=o.b WHERE o.b>1`,
		`SELECT o.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=o.b ORDER BY x.k`,
		`SELECT o.id, x.k, o.c, count(*) OVER (PARTITION BY x.k) FROM t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=o.b`,
		`SELECT o.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t o NOT INDEXED LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=o.b`,
		`SELECT o.id, x.d, count(*) OVER (PARTITION BY x.d) FROM t o LEFT JOIN u x ON x.a=o.b LEFT JOIN u y ON y.id=o.id`,
		`SELECT o.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t o LEFT JOIN (SELECT CAST(d AS TEXT) k, a FROM u) x ON x.a=o.b`,
		`SELECT o.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t o LEFT JOIN (SELECT d COLLATE NOCASE k, a FROM u) x ON x.a=o.b`,
		`SELECT o.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t o LEFT JOIN (SELECT upper(d) k, a FROM u) x ON x.a=o.b`,
		`SELECT o.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t o LEFT JOIN (SELECT a+1 k, a FROM u) x ON x.a=o.b`,
		`SELECT o.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t o LEFT JOIN (SELECT DISTINCT coalesce(d,'z') k, a FROM u) x ON x.a=o.b`,
		`SELECT o.id, x.k, x.d, count(*) OVER (PARTITION BY x.k) FROM t o LEFT JOIN (SELECT coalesce(d,'z') k, a, d FROM u) x ON x.a=o.b`,
		`SELECT o.id, x.k, lag(o.id) OVER (PARTITION BY x.k ORDER BY o.b) FROM t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=o.b`,
		`SELECT o.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u WHERE id>1) x ON x.a=o.b`,
		`SELECT o.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=o.b WHERE x.k IS NOT NULL`,
	)

	verbose := os.Getenv("WJSO_VERBOSE") != ""
	same, declined, wrong := 0, 0, 0
	for _, cfg := range configs {
		steps := append(append(append([]string(nil), base...), cfg.extra...), queries...)
		first := len(base) + len(cfg.extra)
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
			got[e] = make([]string, len(steps))
			for i, q := range steps {
				got[e][i] = queryString(t, db, q)
			}
			db.Close()
		}
		cs, cd, cw := 0, 0, 0
		for i := first; i < len(steps); i++ {
			switch {
			case got[0][i] == got[1][i]:
				cs++
			case got[0][i] == "ERR":
				cd++
				t.Logf("[%s] declined: %s", cfg.name, steps[i])
			default:
				cw++
				if verbose {
					t.Errorf("[%s] %s\n  engine: %s\n  cgo:    %s", cfg.name, steps[i], got[0][i], got[1][i])
				} else {
					t.Errorf("[%s] %s", cfg.name, steps[i])
				}
			}
		}
		t.Logf("[%s] same=%d declined=%d wrong=%d", cfg.name, cs, cd, cw)
		same, declined, wrong = same+cs, declined+cd, wrong+cw
	}
	t.Logf("total same=%d declined=%d wrong=%d", same, declined, wrong)
	if declined != windowJoinScanOrderDeclines {
		t.Errorf("declined %d queries, recorded %d", declined, windowJoinScanOrderDeclines)
	}
}
