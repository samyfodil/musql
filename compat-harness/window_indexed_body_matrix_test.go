package compat

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// windowIndexedBodyDeclines is how many queries of
// TestWindowIndexedBodyMatrix the engine declines where C answers.
const windowIndexedBodyDeclines = 0

// TestWindowIndexedBodyMatrix holds windows over a DISTINCT, ORDER BY or
// LIMIT subquery of a table to C's rows in C's order, with and without
// indexes and statistics (#593). A query may decline; none may differ.
func TestWindowIndexedBodyMatrix(t *testing.T) {
	base, configs, queries := windowIndexedBodyCases()
	if declined := windowIndexedBodyRun(t, base, configs, queries); declined != windowIndexedBodyDeclines {
		t.Errorf("declined %d queries, recorded %d", declined, windowIndexedBodyDeclines)
	}
}

type windowIndexedBodyConfig struct {
	name  string
	extra []string
}

func windowIndexedBodyCases() (base []string, configs []windowIndexedBodyConfig, queries []string) {
	base = []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		`CREATE VIEW vo AS SELECT b v, c s FROM t LIMIT 6 OFFSET 2`,
		`CREATE VIEW vd AS SELECT DISTINCT b v, c s FROM t`,
		`CREATE VIEW vs AS SELECT b v, c s FROM t ORDER BY a`,
	}
	indexes := []string{`CREATE INDEX ta ON t(a)`, `CREATE INDEX tcb ON t(c,b)`, `CREATE INDEX ub ON u(a)`}
	configs = []windowIndexedBodyConfig{
		{"plain", nil},
		{"indexed", indexes},
		{"analyzed", append(append([]string(nil), indexes...), `ANALYZE`)},
		{"expr", append(append([]string(nil), indexes...), `CREATE INDEX te ON t(b*2)`)},
		{"unique", []string{`CREATE UNIQUE INDEX tbc ON t(b,c,a)`, `CREATE INDEX tad ON t(a DESC, b)`}},
		{"exprdesc", []string{`CREATE INDEX ted ON t(b*2 DESC)`}},
		{"nocase", []string{`CREATE INDEX tcn ON t(c COLLATE NOCASE, a)`, `CREATE INDEX tbd ON t(b DESC)`}},
		{"covering", []string{`CREATE INDEX tabc ON t(a, b, c)`, `CREATE INDEX tc ON t(c)`, `ANALYZE`}},
	}
	one := []string{
		`SELECT DISTINCT a v FROM t`,
		`SELECT DISTINCT c v FROM t`,
		`SELECT DISTINCT a v FROM t WHERE a>1`,
		`SELECT DISTINCT a v FROM t LIMIT 3`,
		`SELECT DISTINCT b v FROM t LIMIT 3 OFFSET 1`,
		`SELECT DISTINCT a v FROM t ORDER BY a DESC`,
		`SELECT DISTINCT b*2 v FROM t`,
		`SELECT a v FROM t ORDER BY a`,
		`SELECT a v FROM t ORDER BY c`,
		`SELECT b v FROM t ORDER BY a LIMIT 5`,
		`SELECT b v FROM t ORDER BY a DESC LIMIT 5 OFFSET 2`,
		`SELECT b v FROM t ORDER BY c, b`,
		`SELECT b v FROM t ORDER BY c DESC, b DESC LIMIT 6`,
		`SELECT b v FROM t WHERE a=1 ORDER BY c`,
		`SELECT b*2 v FROM t ORDER BY a`,
	}
	oneWin := []string{
		`row_number() OVER (), v`,
		`lag(v) OVER (), v`,
		`row_number() OVER (ORDER BY v), v`,
		`lag(v, 2) OVER (ORDER BY v DESC)`,
	}
	two := []string{
		`SELECT DISTINCT b v, c s FROM t`,
		`SELECT DISTINCT a v, c s FROM t`,
		`SELECT DISTINCT c s, b v FROM t`,
		`SELECT DISTINCT b v, c s FROM t WHERE a=1`,
		`SELECT DISTINCT b v, c s FROM t LIMIT 4`,
		`SELECT DISTINCT b v, c s FROM t LIMIT 4 OFFSET 2`,
		`SELECT DISTINCT a v, c s FROM t LIMIT 6 OFFSET 2`,
		`SELECT DISTINCT b v, c s FROM t ORDER BY c`,
		`SELECT DISTINCT b v, c s FROM t ORDER BY c, b`,
		`SELECT DISTINCT b v, c s FROM t ORDER BY b DESC LIMIT 5`,
		`SELECT b v, c s FROM t ORDER BY a`,
		`SELECT b v, c s FROM t ORDER BY a LIMIT 3`,
		`SELECT b v, c s FROM t ORDER BY a DESC`,
		`SELECT b v, c s FROM t ORDER BY a LIMIT 5 OFFSET 3`,
		`SELECT b v, c s FROM t ORDER BY c`,
		`SELECT b v, c s FROM t ORDER BY c, b LIMIT 6`,
		`SELECT b v, c s FROM t ORDER BY c DESC, b`,
		`SELECT b v, c s FROM t ORDER BY b`,
		`SELECT id v, c s FROM t ORDER BY a`,
		`SELECT b v, c s FROM t WHERE a>1 ORDER BY a`,
		`SELECT b v, c s FROM t ORDER BY id DESC`,
		`SELECT b v, c s FROM t ORDER BY a, id DESC LIMIT 7`,
		`SELECT b v, c s FROM t ORDER BY a+0`,
		`SELECT b v, c s, a FROM t ORDER BY a LIMIT 9`,
		`SELECT b*2 v, c s FROM t ORDER BY v`,
		`SELECT b*2 v, c s FROM t ORDER BY b*2 DESC LIMIT 8`,
		`SELECT DISTINCT b*2 v, c s FROM t`,
		`SELECT DISTINCT a v, c COLLATE NOCASE s FROM t`,
		`SELECT b v, c s FROM t ORDER BY c COLLATE NOCASE`,
		`SELECT b v, c s FROM t ORDER BY c COLLATE NOCASE DESC LIMIT 7`,
		`SELECT b v, c s FROM t WHERE c IN ('w','X') ORDER BY b`,
		`SELECT DISTINCT b v, c s FROM t WHERE c>'X' ORDER BY c DESC`,
		`SELECT b v, c s FROM t ORDER BY b DESC, c`,
	}
	twoWin := []string{
		`row_number() OVER (), v, s`,
		`row_number() OVER (), s`,
		`lag(s) OVER (), v`,
		`row_number() OVER (ORDER BY s), v, s`,
		`row_number() OVER (ORDER BY v DESC), v, s`,
		`lag(v) OVER (PARTITION BY s), v, s`,
		`first_value(v) OVER (PARTITION BY s ORDER BY v), s`,
		`sum(v) OVER (ROWS BETWEEN 1 PRECEDING AND CURRENT ROW), v`,
	}
	for _, b := range one {
		for _, w := range oneWin {
			queries = append(queries, `SELECT `+w+` FROM (`+b+`)`)
		}
	}
	for _, b := range two {
		for _, w := range twoWin {
			queries = append(queries, `SELECT `+w+` FROM (`+b+`)`)
		}
	}
	queries = append(queries,
		`WITH x AS MATERIALIZED (SELECT b v, c s FROM t) SELECT row_number() OVER (), v, s FROM x WHERE s>'X'`,
		`WITH x AS MATERIALIZED (SELECT b v, c s FROM t) SELECT row_number() OVER (ORDER BY v), v, s FROM x WHERE v>2`,
		`WITH x AS MATERIALIZED (SELECT DISTINCT b v, c s FROM t) SELECT row_number() OVER (), v, s FROM x`,
		`WITH x AS MATERIALIZED (SELECT b v, c s FROM t ORDER BY a) SELECT row_number() OVER (), v, s FROM x`,
		`WITH x AS (SELECT a w FROM t) SELECT row_number() OVER (), w, (SELECT count(*) FROM x) FROM x`,
		`WITH x AS (SELECT b v, c s FROM t) SELECT row_number() OVER (), x.v, y.s FROM x, x y WHERE x.v=y.v AND x.s='w'`,
		`WITH x AS (SELECT DISTINCT a w FROM t) SELECT row_number() OVER (), w FROM x`,
		`WITH x AS (SELECT b v, c s FROM t ORDER BY a LIMIT 4) SELECT lag(s) OVER (), v FROM x`,
		`SELECT row_number() OVER (), v, s FROM vo`,
		`SELECT row_number() OVER (ORDER BY s), v, s FROM vo`,
		`SELECT lag(v) OVER (), s FROM vo`,
		`SELECT row_number() OVER (), v, s FROM vd`,
		`SELECT lag(v) OVER (PARTITION BY s), v FROM vd`,
		`SELECT row_number() OVER (), v, s FROM vs`,
		`SELECT row_number() OVER (ORDER BY v), v, s FROM vs`,
		`SELECT row_number() OVER (), v, s FROM (SELECT * FROM (SELECT b v, c s FROM t LIMIT 5))`,
		`SELECT row_number() OVER (), v, s FROM (SELECT * FROM (SELECT b v, c s FROM t ORDER BY a LIMIT 5))`,
		`SELECT row_number() OVER (), v, s FROM (SELECT * FROM (SELECT DISTINCT b v, c s FROM t))`,
		`SELECT lag(v) OVER (ORDER BY s), s FROM (SELECT * FROM (SELECT b v, c s FROM t LIMIT 8) LIMIT 6)`,
		`SELECT row_number() OVER (), v, r FROM (SELECT b v, rowid r FROM t)`,
		`SELECT row_number() OVER (), v, r FROM (SELECT b v, rowid r FROM t LIMIT 5)`,
		`SELECT row_number() OVER (), s FROM (SELECT c s, rowid r FROM t ORDER BY a)`,
		`SELECT row_number() OVER (), v FROM (SELECT b v FROM t UNION ALL SELECT a FROM u)`,
		`SELECT row_number() OVER (), v FROM (SELECT a v FROM t UNION ALL SELECT a FROM t)`,
		`SELECT lag(v) OVER (ORDER BY v), v FROM (SELECT a v FROM t UNION ALL SELECT a FROM u)`,
		`SELECT u.id, (SELECT group_concat(n||':'||v) FROM (SELECT row_number() OVER () n, v FROM (SELECT b v FROM t WHERE t.a=u.a))) FROM u`,
		`SELECT u.id, (SELECT group_concat(n||':'||v) FROM (SELECT row_number() OVER () n, v FROM (SELECT DISTINCT b v FROM t WHERE t.a=u.a))) FROM u`,
		`SELECT u.id, (SELECT group_concat(n||':'||v) FROM (SELECT row_number() OVER () n, v FROM (SELECT b v FROM t WHERE t.a=u.a AND c>'X'))) FROM u`,
		`SELECT u.id, (SELECT group_concat(n||':'||v) FROM (SELECT lag(v) OVER () n, v FROM (SELECT b v FROM t WHERE t.a>u.a))) FROM u`,
		`SELECT u.id, (SELECT group_concat(n||':'||s) FROM (SELECT row_number() OVER () n, s FROM (SELECT c s FROM t WHERE t.b>u.a))) FROM u`,
		`SELECT u.id, (SELECT group_concat(n||':'||v||s) FROM (SELECT row_number() OVER () n, v, s FROM (SELECT b v, c s FROM t WHERE t.a=u.a))) FROM u`,
		`SELECT u.id, (SELECT group_concat(n||':'||v) FROM (SELECT row_number() OVER () n, v FROM (SELECT b v, c s FROM t WHERE t.a=u.a))) FROM u`,
		`SELECT u.id, (SELECT group_concat(n||':'||v||s) FROM (SELECT row_number() OVER (ORDER BY s) n, v, s FROM (SELECT b v, c s FROM t WHERE t.a=u.a))) FROM u`,
		`SELECT u.id, (SELECT group_concat(n||':'||v||s) FROM (SELECT row_number() OVER (ORDER BY v) n, v, s FROM (SELECT b v, c s FROM t WHERE t.a=u.a))) FROM u`,
		`SELECT u.id, (SELECT group_concat(n||':'||v||s) FROM (SELECT row_number() OVER (PARTITION BY s) n, v, s FROM (SELECT b v, c s FROM t WHERE t.a=u.a))) FROM u`,
		`SELECT u.id, (SELECT group_concat(n||':'||v) FROM (SELECT lag(s) OVER (ORDER BY v) n, v FROM (SELECT b v, c s FROM t WHERE t.a=u.a AND c>'X'))) FROM u`,
		`SELECT u.id, (SELECT group_concat(n||':'||v) FROM (SELECT row_number() OVER (ORDER BY s DESC) n, v FROM (SELECT b v, c s, a FROM t WHERE t.a>=u.a))) FROM u`,
		`SELECT row_number() OVER (), u.id, x.v FROM u LEFT JOIN (SELECT a, b v FROM t) x ON x.a=u.a`,
		`SELECT row_number() OVER (), u.id, x.v FROM u LEFT JOIN (SELECT DISTINCT a, b v FROM t) x ON x.a=u.a`,
		`SELECT row_number() OVER (ORDER BY u.id), u.id, x.v FROM u LEFT JOIN (SELECT a, b v FROM t ORDER BY c LIMIT 6) x ON x.a=u.a`,
		`SELECT row_number() OVER w, v, s FROM (SELECT b v, c s FROM t LIMIT 5) WINDOW w AS ()`,
		`SELECT row_number() OVER w, v, s FROM (SELECT b v, c s FROM t ORDER BY a LIMIT 5) WINDOW w AS ()`,
		`SELECT lag(v) OVER w, s FROM (SELECT b v, c s FROM t LIMIT 5) WINDOW w AS (ORDER BY s)`,
		`SELECT row_number() OVER (), v, s FROM (SELECT b v, c s FROM t LIMIT 1+2)`,
		`SELECT row_number() OVER (), v, s FROM (SELECT b v, c s FROM t ORDER BY a LIMIT 1+2)`,
		`SELECT row_number() OVER (ORDER BY s), v, s FROM (SELECT b v, c s FROM t LIMIT 2*3 OFFSET 1)`,
		`SELECT row_number() OVER (), z FROM (SELECT b*2 z FROM t)`,
		`SELECT row_number() OVER (), z FROM (SELECT b*2 z FROM t LIMIT 4)`,
		`SELECT lag(z) OVER (), z, s FROM (SELECT b*2 z, c s FROM t)`,
		`SELECT row_number() OVER (ORDER BY z), z, s FROM (SELECT b*2 z, c s FROM t)`,
		`SELECT row_number() OVER (ORDER BY b*2), b, c FROM t`,
		`SELECT lag(c) OVER (), b FROM t WHERE b*2>3`,
		`SELECT row_number() OVER (ORDER BY z), z, s FROM (SELECT b*2 z, c s FROM t WHERE b*2>3)`,
		`SELECT lag(s) OVER (), z FROM (SELECT b*2 z, c s FROM t WHERE b*2>3)`,
		`SELECT lag(s) OVER (), z FROM (SELECT b*2 z, c s FROM t) WHERE z>3`,
		`SELECT lag(s) OVER (), z FROM (SELECT b*2 z, c s FROM t AS q) AS w WHERE w.z>3 AND s<>'w'`,
		`SELECT row_number() OVER (ORDER BY z), z, s FROM (SELECT b*2 z, c s FROM t) WHERE z>3`,
		`SELECT lag(v) OVER (), s FROM (SELECT b v, c s FROM t) WHERE s>'X' AND v<9`,
		`SELECT lag(z) OVER (PARTITION BY s), z FROM (SELECT b*2 z, c s FROM t WHERE a<4) WHERE z BETWEEN 4 AND 14`,
		`SELECT lag(s) OVER (), z FROM (SELECT b*2 z, c s FROM t WHERE b*2>3 LIMIT 9 OFFSET 1)`,
		`SELECT row_number() OVER (), u.id, x.z FROM u JOIN (SELECT a, b*2 z FROM t) x ON x.z=u.a*2`,
		`SELECT row_number() OVER (ORDER BY a), a, c FROM t WHERE a>1`,
		`SELECT row_number() OVER (), u.id, x.v FROM u JOIN (SELECT a, b v FROM t) x ON x.a=u.a`,
		`SELECT row_number() OVER (), u.id, x.v, x.s FROM u LEFT JOIN (SELECT a, b v, c s FROM t) x ON x.a=u.a`,
		`SELECT row_number() OVER (), u.id, x.a FROM u LEFT JOIN (SELECT a, b v FROM t) x ON x.a=u.a`,
		`PRAGMA reverse_unordered_selects=1`,
		`SELECT row_number() OVER (), v, s FROM (SELECT b v, c s FROM t)`,
		`SELECT row_number() OVER (), v, s FROM (SELECT b v, c s FROM t LIMIT 4)`,
		`SELECT row_number() OVER (), v, s FROM (SELECT DISTINCT b v, c s FROM t)`,
		`SELECT row_number() OVER (), v, s FROM (SELECT b v, c s FROM t ORDER BY a)`,
		`SELECT row_number() OVER (ORDER BY s), v, s FROM (SELECT b v, c s FROM t)`,
		`SELECT lag(v) OVER (PARTITION BY s), v FROM (SELECT b v, c s FROM t ORDER BY a LIMIT 9)`,
		`PRAGMA reverse_unordered_selects=0`,
	)
	return base, configs, queries
}

// windowIndexedBodyRun compares every query under every config with C and
// returns how many the engine declined.
func windowIndexedBodyRun(t *testing.T, base []string, configs []windowIndexedBodyConfig, queries []string) int {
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
				t.Errorf("[%s] %s\n  engine: %s\n  cgo:    %s", cfg.name, steps[i], got[0][i], got[1][i])
			}
		}
		t.Logf("[%s] same=%d declined=%d wrong=%d", cfg.name, cs, cd, cw)
		same, declined, wrong = same+cs, declined+cd, wrong+cw
	}
	t.Logf("total same=%d declined=%d wrong=%d", same, declined, wrong)
	return declined
}

// windowIndexedBodyReverseDeclines is how many queries of
// TestWindowIndexedBodyMatrixReverse the engine declines where C answers.
const windowIndexedBodyReverseDeclines = 0

// TestWindowIndexedBodyMatrixReverse is TestWindowIndexedBodyMatrix under
// PRAGMA reverse_unordered_selects, which walks every loop of a statement
// that asks no order backwards (whereReverseScanOrder): the window's
// sub-select where the window has no keys, and a body C codes by a plan of
// its own where that body has no ORDER BY.
func TestWindowIndexedBodyMatrixReverse(t *testing.T) {
	base, configs, queries := windowIndexedBodyCases()
	base = append(base, `PRAGMA reverse_unordered_selects=1`)
	var kept []string
	for _, q := range queries {
		if q != `PRAGMA reverse_unordered_selects=0` {
			kept = append(kept, q)
		}
	}
	if declined := windowIndexedBodyRun(t, base, configs, kept); declined != windowIndexedBodyReverseDeclines {
		t.Errorf("declined %d queries, recorded %d", declined, windowIndexedBodyReverseDeclines)
	}
}
