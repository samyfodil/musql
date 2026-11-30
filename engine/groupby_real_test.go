package engine

import (
	"strings"
	"testing"
)

// TestGroupByReadsRealColumnsAsTheSorterDoes: where C's GROUP BY sorts, it
// reads each column back from its sorter record with OP_RealAffinity, so a
// REAL VIRTUAL generated column's MEM_IntReal reaches the aggregates and bare
// columns as a REAL, which a record then stores as one. Where the loop
// delivers the groups (the IPK, an index), C reads the cursor and the value
// stays an integer to a record. Answers are C SQLite 3.53.3's.
func TestGroupByReadsRealColumnsAsTheSorterDoes(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`CREATE INDEX hp ON h(p)`,
		`INSERT INTO h SELECT k, a, p FROM g`,
		`CREATE VIEW v AS SELECT k, p, b x, coalesce(b,0) y FROM g`,
		`CREATE TABLE j(id INTEGER PRIMARY KEY, q INT)`,
		`INSERT INTO j VALUES (1,10),(2,20),(3,30)`,
		`CREATE TABLE t1(x)`, `INSERT INTO t1 SELECT max(b) FROM g GROUP BY p`,
		`CREATE TABLE t2(x)`, `INSERT INTO t2 SELECT b FROM g GROUP BY p`,
		`CREATE TABLE t3(x)`, `INSERT INTO t3 SELECT max(b) FROM h GROUP BY p`,
		`CREATE TABLE t4(x)`, `INSERT INTO t4 SELECT max(b) FROM g`,
		`CREATE TABLE t5(x)`, `INSERT INTO t5 SELECT max(b) FROM h GROUP BY p ORDER BY p DESC`,
		`CREATE TABLE t6(x)`, `INSERT INTO t6 SELECT max(b) FROM g GROUP BY p ORDER BY p DESC`)
	for _, jitOn := range []bool{true, false} {
		old := vmJITEnabled
		vmJITEnabled = jitOn
		for _, c := range []struct{ q, want string }{
			{`SELECT typeof(x) FROM t1`, "real,real,real"},
			{`SELECT typeof(x) FROM t2`, "real,real,real"},
			{`SELECT typeof(x) FROM t3`, "integer,integer,integer"},
			{`SELECT typeof(x) FROM t4`, "integer"},
			{`SELECT quote(m) FROM (SELECT max(b) m FROM g GROUP BY p ORDER BY 1)`, "2.0,3.0,4.0"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY k ORDER BY 1)`, "null,integer,integer,real,integer,integer"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY rowid ORDER BY 1)`, "null,integer,integer,real,integer,integer"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM h GROUP BY p ORDER BY 1)`, "integer,integer,integer"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM g, j WHERE j.id = g.p GROUP BY j.id ORDER BY 1)`, "real,real,real"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM g, j WHERE j.id = g.p GROUP BY g.p ORDER BY 1)`, "real,real,real"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM j, g WHERE j.id = g.p GROUP BY j.q ORDER BY 1)`, "real,real,real"},
			{`SELECT typeof(m) FROM (SELECT max(y) m FROM v GROUP BY p ORDER BY 1)`, "real,real,real"},
			{`SELECT typeof(m) FROM (SELECT y m FROM v GROUP BY p ORDER BY 1)`, "real,real,real"},
			{`SELECT typeof(m) FROM (SELECT max(y) m FROM v GROUP BY k ORDER BY 1)`, "integer,integer,integer,real,integer,integer"},
			{`SELECT typeof(m) FROM (SELECT min(b) m FROM g WHERE b IS NOT NULL GROUP BY p HAVING max(b) > 0 ORDER BY 1)`, "real,real,real"},
			{`SELECT typeof(m), typeof(n) FROM (SELECT max(b) m, b n FROM g GROUP BY p, a % 2 ORDER BY 1)`, "null null,real real,real real,real real,real real,real real"},
			{`SELECT typeof(m) FROM (SELECT count(DISTINCT b), max(b) m FROM g GROUP BY p ORDER BY 2)`, "real,real,real"},
			{`SELECT typeof(m) FROM (SELECT max(b) FILTER (WHERE a > 1) m FROM g GROUP BY p ORDER BY 1)`, "real,real,real"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY b ORDER BY 1)`, "null,real,real,real,real,real"},
			{`SELECT typeof(m), m FROM (SELECT DISTINCT max(b) m FROM g GROUP BY p)`, "real 2,real 3,real 4"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY p UNION SELECT 9)`, "real,real,real,integer"},
			{`SELECT quote(group_concat(b)) FROM g GROUP BY p`, "'1.0,2.0','3.0,2.5','4.0'"},
			{`SELECT typeof(x) FROM t5`, "integer,integer,integer"},
			{`SELECT typeof(x) FROM t6`, "real,real,real"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY k ORDER BY k DESC)`, "real,real,null,real,real,real"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM h GROUP BY p ORDER BY p DESC)`, "real,real,real"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM h GROUP BY p ORDER BY p DESC NULLS LAST)`, "real,real,real"},
			{`SELECT typeof(m) FROM (SELECT max(b) m FROM h GROUP BY p ORDER BY p DESC NULLS FIRST)`, "integer,integer,integer"},
			{`SELECT p FROM h GROUP BY p ORDER BY p DESC`, "3,2,1"},
		} {
			_, rows, err := p.fast(c.q)
			if err != nil {
				t.Errorf("jit=%v %s: %v", jitOn, c.q, err)
				continue
			}
			var got []string
			for _, r := range rows {
				var vs []string
				for _, v := range r {
					vs = append(vs, renderPlain([][]Value{{v}}))
				}
				got = append(got, strings.Join(vs, " "))
			}
			if g := strings.Join(got, ","); g != c.want {
				t.Errorf("jit=%v %s: %s, want %s", jitOn, c.q, g, c.want)
			}
		}
		vmJITEnabled = old
	}
}
