package engine

import "testing"

// TestWindowJoinScanOrder holds a window over a join to C's rows in C's
// order where the window's keys leave rows tied: the sort keeps them in the
// order the join loop delivers them, and C plans that loop in the sub-select
// sqlite3WindowRewrite makes, the subquery flattened into it. Measured
// against C SQLite 3.53.3 (#589).
//
// With the indexes C walks the outer table through the covering index tcb
// and probes the subquery's table through ub, whose rows each probe hands
// over by rowid. Without them, and with an index covering the outer table's
// columns, C reads the subquery's table through an automatic index ordered
// by d, a column the subquery does not hand out: the subquery is flattened
// here too, its column copied into the window's key, or, where the key is
// not d, the subquery's rows carry d past its own columns for the probe's
// order. So does a moved ORDER BY over d, and a probe of an index covering
// columns the subquery does not hand out. A body whose ORDER BY
// the sub-select sorts by runs without it, so an index it would walk for
// that order does not reorder a probe's rows, unless C walks that index for
// the sub-select's ORDER BY too, the first FROM item or not.
func TestWindowJoinScanOrder(t *testing.T) {
	base := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
	}
	const partitioned = `SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k) FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=u.b`
	t.Run("issue indexes", func(t *testing.T) {
		setup := append(append([]string{}, base...), `CREATE INDEX ta ON t(a)`, `CREATE INDEX tcb ON t(c,b)`, `CREATE INDEX ub ON u(a)`)
		intRealAnswers(t, setup, []intRealCase{
			{partitioned, `13||7 3||7 11||7 7||7 9||7 12||7 4||7 10|p|2 1|p|2 2|q|5 14|q|5 5|q|5 6|q|5 8|q|5 10|r|1`},
			{`SELECT u.id, lag(x.k) OVER (), x.k FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=u.b`,
				`13|| 10||p 10|p|r 2|r|q 14|q|q 3|q| 5||q 1|q|p 11|p| 7|| 9|| 12|| 6||q 8|q|q 4|q|`},
			{`SELECT u.id, lag(x.v) OVER (), x.s FROM u LEFT JOIN (SELECT b v, c s, a FROM t ORDER BY c) x ON x.a=u.a`,
				`3|| 1|9|X 1|2|X 4|6|X 4|2|X 2|6|X 2|1|X 1|2|w 1|2|w 4|9|w 4|2|w 2|9|w 3|5|w 1|3|x 4|7|x 2|7|x 1|9|y 1|9|y 4|2|y 4|9|y`},
			{`SELECT u.id, lag(x.v) OVER (), x.s FROM u JOIN (SELECT b v, c s, a FROM t ORDER BY c, b) x ON x.a=u.a`,
				`3|| 2|9|X 1|1|X 4|2|X 2|2|X 1|2|X 4|6|X 1|6|w 4|2|w 3|2|w 2|3|w 1|5|w 4|9|w 1|9|x 4|7|x 2|7|x 1|9|y 4|2|y 1|2|y 4|9|y`},
			{`SELECT u.id, lag(x.v) OVER (), x.s FROM (SELECT b v, c s, a FROM t ORDER BY c) x LEFT JOIN u ON x.a=u.a`,
				`3|| 2|9|X 1|1|X 4|2|X 2|2|X 1|2|X 4|6|X 1|6|w 4|2|w 3|2|w 2|3|w 1|5|w 4|9|w 1|9|x 4|7|x 2|7|x |9|y 1|2|y 4|2|y 1|2|y 4|9|y`},
		}, nil)
	})
	t.Run("no index", func(t *testing.T) {
		intRealAnswers(t, base, []intRealCase{
			{partitioned, `3||7 4||7 7||7 9||7 11||7 12||7 13||7 1|p|2 10|p|2 2|q|5 5|q|5 6|q|5 8|q|5 14|q|5 10|r|1`},
			{`SELECT u.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t u LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=u.b`,
				`3||7 4||7 7||7 9||7 11||7 12||7 13||7 1|p|2 10|p|2 2|q|5 5|q|5 6|q|5 8|q|5 14|q|5 10|r|1`},
			{`SELECT o.id, x.k, row_number() OVER (ORDER BY x.k COLLATE NOCASE, o.b) FROM t o JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=o.b`,
				`10|p|1 1|p|2 2|q|3 5|q|4 6|q|5 8|q|6 14|q|7 10|r|8`},
			{`SELECT o.id, x.k, lag(o.id) OVER () FROM t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u ORDER BY d) x ON x.a=o.b`,
				`3|| 4||3 7||4 9||7 11||9 12||11 13||12 1|p|13 10|p|1 2|q|10 5|q|2 6|q|5 8|q|6 14|q|8 10|r|14`},
			{`SELECT u.id, lag(x.v) OVER (), x.s FROM (SELECT b v, c s, a FROM t ORDER BY c) x LEFT JOIN u ON x.a=u.a`,
				`3|| 1|9|X 4|2|X 1|2|X 4|6|X 2|6|X 2|1|X 3|2|w 1|3|w 4|2|w 1|2|w 4|9|w 2|9|w 1|5|x 4|7|x 2|7|x 1|9|y 4|9|y |9|y 1|2|y 4|2|y`},
		}, nil)
	})
	t.Run("covering index", func(t *testing.T) {
		setup := append(append([]string{}, base...), `CREATE INDEX tb ON t(b)`, `CREATE INDEX tc ON t(c)`)
		intRealAnswers(t, setup, []intRealCase{
			{partitioned, `11||7 3||7 9||7 4||7 7||7 12||7 13||7 10|p|2 1|p|2 2|q|5 5|q|5 6|q|5 8|q|5 14|q|5 10|r|1`},
		}, nil)
	})
	t.Run("wide index", func(t *testing.T) {
		setup := append(append([]string{}, base...), `CREATE INDEX tabc ON t(a,b,c)`, `CREATE INDEX tcb ON t(c,b)`, `ANALYZE`)
		intRealAnswers(t, setup, []intRealCase{
			{`SELECT o.id, x.k, count(*) OVER (PARTITION BY x.k || '') FROM t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u) x ON x.a=o.b`,
				`13||7 3||7 11||7 7||7 9||7 12||7 4||7 10|p|2 1|p|2 2|q|5 14|q|5 5|q|5 6|q|5 8|q|5 10|r|1`},
			{`SELECT o.id, x.d, lag(o.id) OVER () FROM u x JOIN (SELECT id, a, b FROM t ORDER BY b) o ON o.a=x.a`,
				`10|q| 2|p|10 5|p|2 8|p|5 14|q|8 2|r|14 5|r|2 8|r|5 1|p|8 11|q|1 3|p|11 3|r|3 9|p|3 9|r|9 7|p|9 4|p|7 12|q|4 13|p|12 7|r|13 4|r|7`},
			{`SELECT o.id, x.k, lag(o.id) OVER () FROM t o LEFT JOIN (SELECT coalesce(d,'z') k, a FROM u ORDER BY d) x ON x.a=o.b`,
				`13|| 3||13 11||3 7||11 9||7 12||9 4||12 10|p|4 1|p|10 2|q|1 14|q|2 5|q|14 6|q|5 8|q|6 10|r|8`},
		}, nil)
	})
}
