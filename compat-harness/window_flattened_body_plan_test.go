package compat

import "testing"

// TestWindowFlattenedBodyPlan holds a window over a subquery C flattens into
// the sub-select sqlite3WindowRewrite builds to C's rows in C's order (#609).
// That sub-select reads the table with only the columns the statement names,
// so an index covering those and no other columns may be the walk whose ties
// a sort keeps or a LIMIT counts; and it is ordered by the innermost window's
// keys, which an index on an expression the body computes may deliver.
func TestWindowFlattenedBodyPlan(t *testing.T) {
	base, _, _ := windowIndexedBodyCases()
	cases := []struct {
		name    string
		indexes []string
		queries []string
	}{
		{"nocase", []string{`CREATE INDEX tcn ON t(c COLLATE NOCASE, a)`, `CREATE INDEX tbd ON t(b DESC)`}, []string{
			`SELECT row_number() OVER (), s FROM (SELECT b v, c s FROM t ORDER BY a)`,
			`SELECT row_number() OVER (), s FROM (SELECT b v, c s FROM t ORDER BY a DESC)`,
			`SELECT row_number() OVER (), s FROM (SELECT b v, c s FROM t ORDER BY a LIMIT 3)`,
			`SELECT row_number() OVER (), s FROM (SELECT b v, c s FROM t WHERE a>1 ORDER BY a)`,
			`SELECT row_number() OVER (), s FROM (SELECT b v, c s, a FROM t ORDER BY a LIMIT 9)`,
			`SELECT lag(s) OVER (), s FROM (SELECT b v, c s FROM t ORDER BY a+0)`,
			`SELECT sum(v) OVER (ROWS BETWEEN 1 PRECEDING AND CURRENT ROW), v FROM (SELECT b*2 v, c s FROM t ORDER BY v)`,
			`SELECT sum(v) OVER (ROWS BETWEEN 1 PRECEDING AND CURRENT ROW), v FROM (SELECT b*2 v, c s FROM t ORDER BY b*2 DESC LIMIT 8)`,
			`SELECT row_number() OVER (), x.s FROM (SELECT b v, c s FROM t ORDER BY a) x`,
			`SELECT row_number() OVER (), * FROM (SELECT b v, c s FROM t ORDER BY a)`,
			`SELECT row_number() OVER (), s FROM (SELECT b v, c s FROM t WHERE v>2 ORDER BY a)`,
			`SELECT row_number() OVER (), s FROM (SELECT b v, c s FROM t ORDER BY v, a LIMIT 6)`,
		}},
		{"covering", []string{`CREATE INDEX tabc ON t(a, b, c)`, `CREATE INDEX tc ON t(c)`, `ANALYZE`}, []string{
			`SELECT row_number() OVER (), s FROM (SELECT b v, c s FROM t ORDER BY c COLLATE NOCASE)`,
			`SELECT row_number() OVER (), s FROM (SELECT b v, c s FROM t ORDER BY c COLLATE NOCASE DESC LIMIT 7)`,
		}},
		{"unique", []string{`CREATE UNIQUE INDEX tbc ON t(b,c,a)`, `CREATE INDEX tad ON t(a DESC, b)`}, []string{
			`SELECT sum(v) OVER (ROWS BETWEEN 1 PRECEDING AND CURRENT ROW), v FROM (SELECT b v, c s FROM t ORDER BY a, id DESC LIMIT 7)`,
			`SELECT sum(v) OVER (ROWS BETWEEN 1 PRECEDING AND CURRENT ROW), v FROM (SELECT b v, c s FROM t ORDER BY a+0)`,
			`SELECT sum(v) OVER (ROWS BETWEEN 1 PRECEDING AND CURRENT ROW), v FROM (SELECT b*2 v, c s FROM t ORDER BY v)`,
		}},
		{"expr", []string{`CREATE INDEX tcb ON t(c,b)`, `CREATE INDEX te ON t(b*2)`}, []string{
			`SELECT row_number() OVER (ORDER BY z), z, s FROM (SELECT b*2 z, c s FROM t)`,
			`SELECT lag(s) OVER (PARTITION BY z ORDER BY s DESC), z, s FROM (SELECT b*2 z, c s FROM t)`,
		}},
		{"exprdesc", []string{`CREATE INDEX ted ON t(b*2 DESC)`}, []string{
			`SELECT row_number() OVER (ORDER BY z), z, s FROM (SELECT b*2 z, c s FROM t)`,
			`SELECT row_number() OVER (ORDER BY z), z, s FROM (SELECT b*2 z, c s FROM t WHERE b*2>3)`,
			`SELECT row_number() OVER (ORDER BY z DESC), z, s FROM (SELECT b*2 z, c s FROM t)`,
		}},
	}
	for _, tc := range cases {
		ddl := append(append([]string(nil), base...), tc.indexes...)
		for _, q := range tc.queries {
			differ(t, tc.name+": "+q, append(append([]string(nil), ddl...), q))
		}
	}
}
