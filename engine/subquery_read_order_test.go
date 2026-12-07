package engine

import (
	"path/filepath"
	"testing"
)

// TestSubqueryReadOrder pins the order a subquery's table is read in where
// it follows the columns C counts as used: a result column the enclosing
// query never names is computed as NULL, yet the columns it read keep the
// table off a covering index (disableUnusedSubqueryResultColumns leaves the
// colUsed of name resolution), and a flattened subquery probed through an
// automatic index hands each probe's rows in the order of the other columns
// the statement reads (constructAutomaticIndex). Every answer is C SQLite
// 3.53.3's.
func TestSubqueryReadOrder(t *testing.T) {
	base := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
	}
	indexed := append(append([]string(nil), base...),
		`CREATE INDEX ta ON t(a)`, `CREATE INDEX tcb ON t(c,b)`, `CREATE INDEX ub ON u(a)`)
	type pin struct{ q, want string }
	for _, db := range []struct {
		name string
		ddl  []string
		pins []pin
	}{
		{"plain", base, []pin{
			{`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`, `1||X 1|2|w 1|2|y 1|2|X 1|6|x 1|7|w 1|9|y 2|9|X 2|1|X 2|2|w 2|5|x 3|9|w 3|3| 4|9|X 4|2|w 4|2|y 4|2|X 4|6|x 4|7|w 4|9|y`},
			{`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b+0 v, c s, a FROM t) x ON x.a=u.a`, `1||X 1|2|w 1|2|y 1|2|X 1|6|x 1|7|w 1|9|y 2|9|X 2|1|X 2|2|w 2|5|x 3|9|w 3|3| 4|9|X 4|2|w 4|2|y 4|2|X 4|6|x 4|7|w 4|9|y`},
			{`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t WHERE b>2) x ON x.a=u.a`, `1||X 1|6|x 1|7|w 1|9|y 2|9|w 2|5|x 3|9|w 3|3| 4|9|X 4|6|x 4|7|w 4|9|y`},
			{`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a WHERE u.d='p'`, `1||X 1|2|w 1|2|y 1|2|X 1|6|x 1|7|w 1|9|y 3|9|w 3|3|`},
			{`SELECT u.id, lag(x.v) OVER (ORDER BY x.s), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`, `3|| 1|9|X 1|2|X 2|6|X 2|1|X 4|2|X 4|2|X 1|6|w 1|2|w 2|9|w 3|5|w 4|3|w 4|2|w 1|9|x 2|7|x 4|9|x 1|7|y 1|2|y 4|9|y 4|2|y`},
			{`SELECT * FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`, `1|1|p|2|X|1 1|1|p|2|w|1 1|1|p|2|y|1 1|1|p|6|X|1 1|1|p|7|x|1 1|1|p|9|w|1 1|1|p|9|y|1 2|2|q|1|X|2 2|2|q|2|X|2 2|2|q|5|w|2 2|2|q|9|x|2 3|3|p|3|w|3 3|3|p|9||3 4|1|r|2|X|1 4|1|r|2|w|1 4|1|r|2|y|1 4|1|r|6|X|1 4|1|r|7|x|1 4|1|r|9|w|1 4|1|r|9|y|1`},
			{`SELECT u.id, lag(x.v) OVER (), x.s, w.d FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a LEFT JOIN u w ON w.id=x.v`, `1||X|q 1|2|w|q 1|2|y|q 1|2|X| 1|6|x| 1|7|w| 1|9|y| 2|9|X|p 2|1|X|q 2|2|w| 2|5|x| 3|9|w|p 3|3|| 4|9|X|q 4|2|w|q 4|2|y|q 4|2|X| 4|6|x| 4|7|w| 4|9|y|`},
			{`WITH x AS (SELECT b v, c s, a FROM t) SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN x ON x.a=u.a`, `1||X 1|2|w 1|2|y 1|2|X 1|6|x 1|7|w 1|9|y 2|9|X 2|1|X 2|2|w 2|5|x 3|9|w 3|3| 4|9|X 4|2|w 4|2|y 4|2|X 4|6|x 4|7|w 4|9|y`},
		}},
		{"indexed", indexed, []pin{
			{`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1)`, `X|2 X|6 y|9 w|2 y|2`},
			{`SELECT y FROM (SELECT a y, c||b x FROM t LIMIT 5 OFFSET 2)`, `1 1 1 4 1`},
			{`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t UNION ALL SELECT a+1, c, b FROM t LIMIT 8 OFFSET 3)`, `y|9 w|2 y|2 w|9 y|2 x|7 X|1 w|5`},
			{`SELECT x, b FROM (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) WHERE b>2`, `X|6 y|9`},
			{`SELECT x, s.b, u.id FROM u JOIN (SELECT a+0 y, c x, b FROM t LIMIT 5 OFFSET 1) s ON s.b=u.a`, `X|2|2 w|2|2 y|2|2`},
			{`SELECT group_concat(x), b FROM (SELECT a+0 y, c x, b FROM t LIMIT 9 OFFSET 1) GROUP BY b`, `X|1 X,w,y,y|2 X|6 x|7 y,w|9`},
			{`SELECT x, b FROM (SELECT x, b, y+1 z FROM (SELECT a+0 y, c x, b FROM t) LIMIT 5 OFFSET 1)`, `X|2 X|6 y|9 w|2 y|2`},
			{`SELECT x, b FROM (SELECT t.a+u.a y, t.c x, t.b FROM t, u LIMIT 9 OFFSET 1)`, `w|3 w|3 w|3 X|2 X|2 X|2 X|2 X|6 X|6`},
			{`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t) x ON x.a=u.a`, `1||X 1|2|X 1|6|y 1|9|w 1|2|w 1|9|y 1|2|x 4|7|X 4|2|X 4|6|y 4|9|w 4|2|w 4|9|y 4|2|x 2|7|X 2|1|w 2|5|x 2|9|X 3|2|w 3|3|`},
			{`SELECT u.id, lag(x.d) OVER (), x.d FROM t u LEFT JOIN (SELECT d, a FROM u) x ON x.a=u.a`, `2||p 2|p|r 3|r|p 3|p|r 4|r|p 4|p|r 5|r|p 5|p|r 7|r|p 7|p|r 8|r|p 8|p|r 9|r|p 9|p|r 10|r|q 11|q|q 12|q|q 14|q|q 1|q|p 13|p|p 6|p|`},
		}},
	} {
		path := filepath.Join(t.TempDir(), db.name+".musq")
		buildDB(t, path, db.ddl...)
		p, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range db.pins {
			_, rows, err := p.Query(tc.q)
			if err != nil {
				t.Errorf("%s: %s: %v", db.name, tc.q, err)
				continue
			}
			if got := renderShell(rows); got != tc.want {
				t.Errorf("%s: %s:\n got  %s\n want %s", db.name, tc.q, got, tc.want)
			}
		}
		p.Close()
	}
}
