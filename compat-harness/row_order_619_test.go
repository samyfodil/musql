package compat

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// rowOrder619Declines is how many queries of TestRowOrder619 the engine
// declines where C answers.
const rowOrder619Declines = 0

// TestRowOrder619 holds a join on a subquery's rowid, and a MATERIALIZED CTE
// read under reverse_unordered_selects, to C's rows in C's order with no
// ORDER BY (#619). A query may decline; none may differ.
func TestRowOrder619(t *testing.T) {
	base := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		`CREATE TABLE w(p, q)`,
		`INSERT INTO w VALUES (3,'a'),(1,'b'),(2,'c'),(1,'d'),(5,'e')`,
		`CREATE TABLE rw(rowid TEXT, v)`,
		`INSERT INTO rw VALUES ('k',1),('j',2),('i',3)`,
		`CREATE TABLE wr(k PRIMARY KEY, v) WITHOUT ROWID`,
		`INSERT INTO wr VALUES (2,'x'),(1,'y')`,
		`CREATE VIEW vr AS SELECT rowid, b FROM t`,
	}
	indexes := []string{`CREATE INDEX ta ON t(a)`, `CREATE INDEX tcb ON t(c,b)`, `CREATE INDEX ub ON u(a)`}
	configs := []struct {
		name  string
		extra []string
	}{
		{"plain", nil},
		{"indexed", indexes},
		{"analyzed", append(append([]string(nil), indexes...), `ANALYZE`)},
	}
	joins := []string{
		`SELECT x.r, u.id FROM (SELECT b v, rowid r FROM t) x, t u WHERE u.id=x.r+1`,
		`SELECT x.r, u.id FROM (SELECT b v, rowid r FROM t) x, t u WHERE x.r+1=u.id`,
		`SELECT x.r, u.id FROM (SELECT b v, rowid r FROM t) x JOIN t u ON u.id=x.r+1`,
		`SELECT x.r, u.id FROM (SELECT b v, rowid r FROM t) x JOIN t u ON x.r+1=u.id`,
		`SELECT x.r, u.id FROM t u, (SELECT b v, rowid r FROM t) x WHERE u.id=x.r+1`,
		`SELECT x.r, u.id FROM (SELECT b v, id r FROM t) x, t u WHERE u.id=x.r+1`,
		`SELECT x.r, u.id FROM (SELECT b v, rowid r FROM t) x, t u WHERE u.id=x.r`,
		`SELECT x.r, u.id FROM (SELECT b v, rowid r FROM t) x, t u WHERE u.id=x.r-1`,
		`SELECT x.r, u.id FROM (SELECT b v, rowid r FROM t) x, u WHERE u.id=x.r+1`,
		`SELECT x.r, u.id FROM (SELECT b v, rowid r FROM t) x, t u WHERE u.a=x.r+1`,
		`SELECT x.r, u.id, x.v FROM (SELECT b v, rowid r FROM t WHERE a=1) x, t u WHERE u.id=x.r+1`,
		`SELECT x.r, u.id FROM (SELECT b v, rowid r FROM t LIMIT 20) x, t u WHERE u.id=x.r+1`,
		`SELECT x.r, u.id FROM (SELECT b v, rowid r FROM t LIMIT 6 OFFSET 2) x, t u WHERE u.id=x.r+1`,
		`WITH x AS (SELECT b v, rowid r FROM t) SELECT x.r, u.id FROM x, t u WHERE u.id=x.r+1`,
		`WITH x AS MATERIALIZED (SELECT b v, rowid r FROM t) SELECT x.r, u.id FROM x, t u WHERE u.id=x.r+1`,
		`SELECT t.id, u.id FROM t, t u WHERE u.id=t.id+1`,
		`SELECT t.id, u.id FROM t, t u WHERE u.id=t.rowid+1`,
	}
	ctes := []string{
		`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) SELECT x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 0) SELECT x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 3) SELECT x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t LIMIT 5) SELECT x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t) SELECT x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t) SELECT x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t WHERE a=1) SELECT x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) SELECT x, b FROM s WHERE b>2`,
		`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t ORDER BY b LIMIT 5 OFFSET 1) SELECT x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t ORDER BY b) SELECT x, b FROM s`,
		`WITH s AS NOT MATERIALIZED (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) SELECT x, b FROM s`,
		`WITH s AS NOT MATERIALIZED (SELECT a+0 y, c x, b FROM t) SELECT x, b FROM s`,
		`WITH s AS (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) SELECT x, b FROM s`,
		`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`,
		`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) SELECT s.x, u.id FROM s, u WHERE u.a=s.y`,
		`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) SELECT x, b FROM s LIMIT 3`,
		`WITH s AS MATERIALIZED (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) SELECT count(*) FROM s`,
	}
	more := []string{
		`SELECT x.id, x.b FROM (SELECT rowid, b FROM t) x WHERE x.b>5`,
		`SELECT * FROM (SELECT rowid, b FROM t) x, u WHERE u.id=x.id`,
		`SELECT x.rowid FROM (SELECT rowid r, b FROM t) x`,
		`SELECT r, u.d FROM (SELECT oid AS r, b FROM t) x, u WHERE u.a=x.r`,
		`SELECT x.r, u.id FROM (SELECT _rowid_ r FROM t WHERE rowid>5) x, u WHERE u.id+8=x.r`,
		`SELECT x.v, u.id FROM (SELECT b v FROM t WHERE rowid%2=0) x, u WHERE u.a=x.v`,
		`SELECT x.r, x.z, u.id FROM (SELECT rowid r, rowid*2 z FROM t) x, u WHERE u.id=x.r`,
		`SELECT x.r, w2.p FROM (SELECT rowid r, p FROM w) x, w w2 WHERE w2.rowid=x.r+1`,
		`SELECT x.r, w2.q FROM (SELECT rowid r, p FROM w) x, w w2 WHERE w2.p=x.r`,
		`SELECT x.r, w2.q FROM (SELECT rowid r, p FROM w) x, w w2 WHERE w2.rowid=x.p AND w2.oid>1`,
		`SELECT x.r, w2.q FROM (SELECT rowid r, p FROM w) x JOIN w w2 ON w2._rowid_=x.r+1`,
		`SELECT x.r, x.v, u.id FROM (SELECT rowid r, v FROM rw) x, u WHERE u.id=x.v`,
		`SELECT x.r FROM (SELECT rowid r FROM wr) x`,
		`SELECT u.id, x.r FROM u LEFT JOIN (SELECT rowid r, a FROM t) x ON x.a=u.a`,
		`SELECT u.id, x.r FROM u LEFT JOIN (SELECT rowid r, a FROM t) x ON x.r=u.id+10`,
		`SELECT t.rowid, u.id FROM t, u WHERE u.id=t.rowid AND t.rowid IN (SELECT rowid FROM t WHERE a=1)`,
		`SELECT count(*), group_concat(x.r) FROM (SELECT rowid r, b FROM t) x, u WHERE u.a=x.b`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<5) SELECT x FROM c`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4) SELECT c.x, u.id FROM c, u WHERE u.a=c.x`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4) SELECT c.x, u.id FROM u, c WHERE u.a=c.x`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4) SELECT c.x, u.id FROM c, u`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4) SELECT c.x, u.id FROM c, u WHERE u.id=c.x`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4 LIMIT 2) SELECT c.x, u.id FROM u, c WHERE u.a=c.x`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION SELECT x+1 FROM c WHERE x<4) SELECT c.x, u.id FROM u, c WHERE u.a=c.x`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4 ORDER BY 1 DESC) SELECT c.x, u.id FROM c, u WHERE u.a=c.x`,
		`WITH RECURSIVE c(x) AS MATERIALIZED (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4) SELECT c.x, u.id FROM c, u WHERE u.a=c.x`,
		`WITH RECURSIVE c(x) AS MATERIALIZED (SELECT 1 UNION SELECT x+1 FROM c WHERE x<4) SELECT c.x, u.id FROM c, u`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4) SELECT c.x, w.q, u.id FROM c, w, u WHERE w.p=c.x AND u.a=w.p`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4) SELECT c.x, c2.x FROM c, c c2 WHERE c2.x=c.x+1`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4) SELECT c.x, x2.d FROM c, (SELECT a, d FROM u LIMIT 3) x2 WHERE x2.a=c.x`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4) SELECT c.x, u.id FROM c LEFT JOIN u ON u.a=c.x`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4) SELECT group_concat(c.x||'.'||u.id) FROM c, u WHERE u.a=c.x`,
		`WITH s AS (SELECT c x, b FROM t LIMIT 5 OFFSET 1) SELECT s1.x, s2.x FROM s s1, s s2 WHERE s1.b=s2.b`,
		`WITH s AS (SELECT c x, b FROM t LIMIT 5 OFFSET 1) SELECT x, (SELECT count(*) FROM s) FROM s`,
		`WITH s AS (SELECT c x, b FROM t) SELECT x FROM s WHERE b=2 UNION ALL SELECT x FROM s WHERE b=9`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT DISTINCT x FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT x, count(*) FROM s GROUP BY x`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT group_concat(x) FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT x, b FROM s ORDER BY b`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT x, b FROM s WHERE x='w'`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT max(b), x FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t WHERE a=1 UNION ALL SELECT d, a FROM u) SELECT x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t WHERE a=1 UNION SELECT d, a FROM u) SELECT x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT s.x, u.id FROM u, s WHERE s.b=u.a`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT s.x, u.id FROM u JOIN s ON s.b=u.id`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT s.x, u.id FROM u LEFT JOIN s ON s.b=u.id`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t ORDER BY c LIMIT 6) SELECT s.x, u.id FROM u, s WHERE s.b=u.a`,
		`SELECT p.v, q.s FROM (SELECT b v FROM t LIMIT 3) p, (SELECT c s FROM t LIMIT 2) q`,
		`SELECT p.v, q.s FROM (SELECT b v FROM t LIMIT 3) p, (SELECT c s, b FROM t LIMIT 6) q WHERE q.b=p.v`,
		`SELECT x.v, x.r FROM (SELECT b v, rowid r FROM t) x WHERE x.r IN (SELECT rowid FROM t WHERE a=1)`,
		`SELECT x.v FROM (SELECT b v, a FROM t) x WHERE x.a IN (SELECT rowid FROM u)`,
		`SELECT x.v FROM (SELECT b v, a FROM t) x WHERE x.a IN (SELECT u.oid FROM u WHERE d='p')`,
		`SELECT x.v FROM (SELECT b v, a FROM t) x WHERE x.a IN (SELECT rowid FROM (SELECT id FROM u))`,
		`SELECT x.v FROM (SELECT b v, a FROM t) x WHERE x.a IN (SELECT rowid FROM wr)`,
		`SELECT x.v FROM (SELECT b v, a FROM t) x WHERE EXISTS (SELECT 1 FROM wr WHERE wr.k=x.a AND rowid>0)`,
		`SELECT x.v FROM (SELECT b v, a FROM t) x WHERE EXISTS (SELECT 1 FROM u WHERE u.rowid=x.a)`,
		`SELECT x.v, (SELECT max(rowid) FROM u WHERE u.a=x.a) FROM (SELECT b v, a FROM t) x`,
		`SELECT x.v, u.d FROM (SELECT b v, a FROM t WHERE a IN (SELECT rowid FROM u)) x, u WHERE u.a=x.a`,
		`SELECT x.v, u.d FROM (SELECT b v, a FROM t WHERE a IN (SELECT a FROM u WHERE rowid>1)) x, u WHERE u.a=x.a`,
		`SELECT x.v, u.d FROM (SELECT b v, a FROM t WHERE rowid IN (SELECT rowid FROM t WHERE c='w')) x, u WHERE u.a=x.a`,
		`SELECT x.v, u.d FROM (SELECT b v, a FROM t) x, u WHERE u.a=x.a AND EXISTS (SELECT 1 FROM t t2 WHERE t2.rowid=u.id)`,
		`SELECT x.v, u.d FROM (SELECT b v, a FROM t) x, u WHERE u.a=x.a AND u.id IN (SELECT rowid FROM u WHERE d<>'q')`,
		`SELECT x.oid, x.a FROM (SELECT oid, a FROM t) x WHERE x.oid IN (SELECT rowid FROM u)`,
		`SELECT x.rowid FROM (SELECT rowid, b FROM t) x`,
		`SELECT x.ROWID FROM (SELECT ROWID, b FROM t) x`,
		`SELECT x.oid FROM (SELECT t.oid, b FROM t) x`,
		`SELECT x.rowid FROM (SELECT oid, b FROM t) x`,
		`SELECT rowid FROM (SELECT rowid, b FROM t)`,
		`SELECT x.rowid FROM (SELECT b, rowid FROM t) x WHERE x.rowid>3`,
		`SELECT x.rowid, u.d FROM (SELECT rowid, a FROM t) x JOIN u ON u.a=x.a`,
		`SELECT x.rowid FROM (SELECT rowid, v FROM rw) x`,
		`WITH c AS (SELECT rowid, b FROM t) SELECT c.rowid FROM c`,
		`SELECT vr.id FROM vr`,
		`SELECT vr.rowid FROM vr`,
		`SELECT * FROM vr WHERE id>3`,
		`SELECT vr.id, u.d FROM vr, u WHERE u.id=vr.b`,
		`SELECT x.v, u.d FROM (SELECT b v, a FROM t) x JOIN u USING (a)`,
		`SELECT x.v, u.d FROM u JOIN (SELECT b v, a FROM t) x USING (a)`,
		`SELECT x.v, u.d FROM (SELECT b v, a FROM t) x LEFT JOIN u USING (a)`,
		`SELECT x.v, u.d FROM u LEFT JOIN (SELECT b v, a FROM t WHERE b>2) x USING (a)`,
		`SELECT x.v, u.d FROM (SELECT b v, a FROM t) x NATURAL JOIN u`,
		`SELECT x.v, u.d FROM (SELECT b v, a FROM t WHERE c>'X') x JOIN u USING (a)`,
		`SELECT x.v, y.d FROM (SELECT b v, a FROM t) x JOIN (SELECT a, d FROM u) y USING (a)`,
		`WITH x AS (SELECT b v, a FROM t) SELECT x.v, u.d FROM x JOIN u USING (a)`,
		`SELECT x.v, u.d FROM (SELECT b v, a FROM t) x JOIN u USING (a) ORDER BY 1`,
		`SELECT DISTINCT x.v FROM (SELECT b v, a FROM t) x JOIN u USING (a)`,
		`SELECT group_concat(x.v) FROM (SELECT b v, a FROM t) x JOIN u USING (a)`,
		`SELECT a, v, d FROM (SELECT b v, a FROM t) x JOIN u USING (a) ORDER BY v`,
		`SELECT * FROM (SELECT b v, a FROM t) x JOIN u USING (a) ORDER BY v`,
		`SELECT * FROM (SELECT b v, a FROM t) x, u WHERE x.a=u.a ORDER BY v`,
		`SELECT * FROM u, (SELECT b v, a FROM t) x WHERE x.a=u.a ORDER BY d`,
		`SELECT DISTINCT * FROM (SELECT b v, a FROM t) x, u WHERE x.a=u.a`,
		`SELECT * FROM (SELECT b v, a FROM t WHERE b>1) x, u WHERE x.a=u.a ORDER BY v LIMIT 5`,
		`WITH x AS (SELECT b v, a FROM t) SELECT * FROM x, u WHERE x.a=u.a ORDER BY v`,
		`SELECT * FROM vr, u WHERE vr.b=u.a ORDER BY u.d`,
		`SELECT a, x.v, u.d FROM (SELECT b v, a FROM t) x JOIN u USING (a)`,
		`SELECT *, a FROM (SELECT b v, a FROM t) x, u USING (a) ORDER BY v`,
		`SELECT x.v, u.d FROM (SELECT b v, a FROM t) x CROSS JOIN u USING (a)`,
		`SELECT a, group_concat(v) FROM (SELECT b v, a FROM t) x JOIN u USING (a) GROUP BY a`,
		`SELECT * FROM (SELECT b v, a FROM t) x JOIN u USING (a) JOIN w ON w.p=u.id`,
		`SELECT x.v, u.d, y.d FROM (SELECT b v, a FROM t) x JOIN u USING (a) JOIN (SELECT a, d FROM u) y USING (a)`,
		`SELECT row_number() OVER (), x.v, u.d FROM (SELECT b v, a FROM t) x JOIN u USING (a)`,
		`SELECT row_number() OVER (), a, x.v FROM (SELECT b v, a FROM t) x JOIN u USING (a)`,
		`SELECT lag(u.d) OVER (), x.v FROM (SELECT b v, a FROM t) x LEFT JOIN u USING (a)`,
		`SELECT row_number() OVER (), x.v, u.d FROM (SELECT b v, a FROM t) x NATURAL JOIN u`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT row_number() OVER (), x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t) SELECT lag(b) OVER (), x FROM s WHERE b>2`,
		`WITH s AS MATERIALIZED (SELECT DISTINCT c x, b FROM t) SELECT row_number() OVER (), x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t ORDER BY b) SELECT row_number() OVER (), x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t) SELECT row_number() OVER (), sum(b) OVER (ROWS 1 PRECEDING), x FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t) SELECT row_number() OVER (), lag(b) OVER (ORDER BY x), x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t) SELECT lag(b) OVER (ORDER BY x), row_number() OVER (), x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t) SELECT row_number() OVER (PARTITION BY x), sum(b) OVER (), x, b FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t ORDER BY c) SELECT lag(b) OVER (ORDER BY b), row_number() OVER () FROM s`,
		`WITH s AS (SELECT c x, b FROM t) SELECT row_number() OVER (), x, (SELECT count(*) FROM s) FROM s`,
		`WITH s AS (SELECT DISTINCT c x, b FROM t) SELECT row_number() OVER (), x, b FROM s`,
		`WITH s AS (SELECT DISTINCT c x, b FROM t) SELECT row_number() OVER (), lag(b) OVER (ORDER BY x), x FROM s`,
		`SELECT lag(v) OVER w, s FROM (SELECT b v, c s FROM t LIMIT 5) WINDOW w AS (ORDER BY s)`,
		`SELECT row_number() OVER (w ORDER BY v), v, s FROM (SELECT b v, c s FROM t) WINDOW w AS (PARTITION BY s)`,
		`SELECT coalesce(lag(v) OVER w, -1), s FROM (SELECT b v, c s FROM t) WINDOW w AS (ORDER BY s)`,
		`SELECT row_number() OVER (), u.id, x.v FROM u LEFT JOIN (SELECT a, b v FROM t) x ON x.a=u.a`,
		`SELECT row_number() OVER (), u.id, x.v FROM (SELECT DISTINCT a, b v FROM t) x JOIN u ON x.a=u.a`,
		`SELECT lag(x.v) OVER (ORDER BY u.id), row_number() OVER (), u.id, x.v FROM u LEFT JOIN (SELECT DISTINCT a, b v FROM t) x ON x.a=u.a`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT min(b), x FROM s`,
		`WITH s AS MATERIALIZED (SELECT c x, b FROM t LIMIT 6) SELECT count(*), x FROM s`,
		`WITH s AS MATERIALIZED (SELECT DISTINCT c x, b FROM t) SELECT max(b), x FROM s`,
		`SELECT max(b), c FROM (SELECT c, b FROM t LIMIT 6)`,
		`SELECT count(*), c FROM (SELECT DISTINCT c, b FROM t)`,
	}
	var queries []string
	queries = append(queries, joins...)
	queries = append(queries, ctes...)
	queries = append(queries, more...)
	queries = append(queries, `PRAGMA reverse_unordered_selects=1`)
	queries = append(queries, ctes...)
	queries = append(queries, joins...)
	queries = append(queries, more...)
	queries = append(queries, `PRAGMA reverse_unordered_selects=0`)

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
		name := cfg.name
		for i := first; i < len(steps); i++ {
			switch steps[i] {
			case `PRAGMA reverse_unordered_selects=1`:
				name = cfg.name + " reversed"
			case `PRAGMA reverse_unordered_selects=0`:
				name = cfg.name
			}
			switch {
			case got[0][i] == got[1][i]:
				cs++
			case got[0][i] == "ERR":
				cd++
				t.Logf("[%s] declined: %s", name, steps[i])
			default:
				cw++
				t.Errorf("[%s] %s\n  engine: %s\n  cgo:    %s", name, steps[i], got[0][i], got[1][i])
			}
		}
		t.Logf("[%s] same=%d declined=%d wrong=%d", cfg.name, cs, cd, cw)
		same, declined, wrong = same+cs, declined+cd, wrong+cw
	}
	t.Logf("total same=%d declined=%d wrong=%d", same, declined, wrong)
	if declined != rowOrder619Declines {
		t.Errorf("declined %d queries, recorded %d", declined, rowOrder619Declines)
	}
}
