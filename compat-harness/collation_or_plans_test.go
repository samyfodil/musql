package compat

import (
	"encoding/json"
	"fmt"
	"testing"
)

// compareWithC runs setup then queries on both engines and counts each query
// as the same answer (rows in order), a decline where C answers, or a
// divergence, which fails the test.
func compareWithC(t *testing.T, name string, setup, queries []string) (same, declined, wrong int) {
	t.Helper()
	stmts := append(setup[:len(setup):len(setup)], queries...)
	cgo, mu := run(t, "cgo", stmts), run(t, "musql", stmts)
	if len(cgo) != len(stmts) || len(mu) != len(stmts) {
		t.Fatalf("%s: %d statements, cgo answered %d, musql %d", name, len(stmts), len(cgo), len(mu))
	}
	for i := len(setup); i < len(stmts); i++ {
		want, _ := json.Marshal(cgo[i])
		got, _ := json.Marshal(mu[i])
		switch {
		case string(want) == string(got):
			same++
		case mu[i]["kind"] == "error" && cgo[i]["kind"] != "error":
			declined++
		default:
			wrong++
			t.Errorf("[%s] %s DIVERGES from C SQLite\n  cgo:   %s\n  musql: %s", name, stmts[i], want, got)
		}
	}
	return same, declined, wrong
}

// TestCollationOrPlansMatchC: an OR of equalities over a declared collation
// compares under the collation of the IN C SQLite forms from it when C's plan
// seeks an index with that IN, and term by term otherwise. Which one depends
// on the indexes, the statistics, the rest of the WHERE, and the ORDER BY,
// GROUP BY and DISTINCT, so each is varied. A statement musql answers has C's
// rows in C's order.
func TestCollationOrPlansMatchC(t *testing.T) {
	wheres := []string{
		"ti.x=sm.n OR ti.x='a'",
		"sm.n=ti.x OR sm.n='B'",
		"ti.x=sm.n OR 'B'=sm.n",
		"ti.x=sm.n OR ti.n=sm.n",
		"sm.n=ti.x OR sm.n=ti.n",
		"sm.n=ti.x OR ti.n=sm.n OR sm.n='c'",
		"ti.n=sm.n OR ti.n=sm.n",
		"ti.x=sm.n OR ti.x=sm.n",
	}
	var qs []string
	for _, w := range wheres {
		for _, from := range []string{"sm, ti", "ti, sm"} {
			f := " FROM " + from + " WHERE "
			qs = append(qs,
				"SELECT sm.k, ti.id"+f+w,
				"SELECT sm.k, ti.id"+f+"("+w+") AND sm.k>1",
				"SELECT sm.k, ti.id"+f+"("+w+") AND ti.id<6 AND sm.k<>3",
				"SELECT sm.k, ti.id"+f+"("+w+") AND ("+w+")",
				"SELECT sm.k, ti.id"+f+"("+w+") AND (ti.id=3 OR sm.k=2)",
				"SELECT sm.k, ti.id"+f+"("+w+") OR (ti.id=3 AND sm.k=2)",
				"SELECT sm.k, ti.id"+f+"likely("+w+")",
				"SELECT sm.k, ti.id"+f+"("+w+") AND ti.n=sm.n",
				"SELECT sm.k, ti.id"+f+"("+w+") AND sm.n='a'",
				"SELECT sm.k, ti.id"+f+"("+w+") AND ti.x>'A'",
				"SELECT DISTINCT sm.n"+f+w,
				"SELECT DISTINCT ti.x, sm.n"+f+w,
				"SELECT sm.n, count(*)"+f+w+" GROUP BY sm.n",
				"SELECT ti.x, count(*), min(sm.k)"+f+w+" GROUP BY ti.x",
				"SELECT ti.x, count(*)"+f+w+" GROUP BY ti.x HAVING count(*)>1",
				"SELECT max(sm.k), min(ti.id), count(*), group_concat(sm.k||ti.id)"+f+w,
				"SELECT sm.k, ti.id"+f+w+" ORDER BY sm.n, ti.id",
				"SELECT sm.k, ti.id"+f+w+" ORDER BY ti.x DESC, sm.k",
				"SELECT sm.k, ti.id"+f+w+" ORDER BY sm.n LIMIT 3",
				"SELECT sm.k, ti.id"+f+w+" LIMIT 4 OFFSET 1",
				"SELECT sm.k, ti.id, row_number() OVER (ORDER BY sm.k, ti.id)"+f+w,
				"SELECT * FROM (SELECT sm.k, ti.id"+f+w+")",
				"SELECT count(*) FROM (SELECT sm.k, ti.id"+f+w+")",
				"SELECT o.k FROM sm o WHERE EXISTS (SELECT 1"+f+"("+w+") AND sm.k=o.k)",
				"SELECT o.k, (SELECT count(*)"+f+"("+w+") AND sm.k=o.k) FROM sm o",
				"SELECT o.id FROM ti o WHERE o.id IN (SELECT ti.id"+f+w+")",
				"SELECT sm.k, ti.id"+f+w+" UNION ALL SELECT 0, 0",
				"WITH c AS (SELECT sm.k AS k, ti.id AS id"+f+w+") SELECT * FROM c",
				"SELECT sm.k, ti.id, s2.k FROM "+from+", sm s2 WHERE ("+w+") AND s2.k=sm.k",
				"SELECT sm.k, ti.id, s2.k FROM "+from+" JOIN sm s2 ON s2.n=ti.n WHERE "+w,
				"SELECT sm.k, ti.id, s2.k FROM "+from+" LEFT JOIN sm s2 ON s2.n=ti.x WHERE "+w,
				"SELECT sm.k, ti.id, s2.k FROM sm s2, "+from+" WHERE ("+w+") AND (s2.n=ti.x OR s2.n=sm.n)",
			)
		}
		qs = append(qs,
			"SELECT sm.k, ti.id FROM sm JOIN ti ON "+w+" WHERE "+w,
			"SELECT sm.k, ti.id FROM sm JOIN ti ON "+w+" WHERE sm.k>1",
			"SELECT sm.k, ti.id FROM ti LEFT JOIN sm ON "+w,
			"SELECT sm.k, ti.id FROM sm LEFT JOIN ti ON "+w,
			"SELECT sm.k, ti.id FROM ti LEFT JOIN sm ON ("+w+") AND sm.k>1",
			"SELECT sm.k, ti.id FROM ti LEFT JOIN sm ON "+w+" WHERE sm.k IS NULL OR ti.id>3",
			"SELECT sm.k, ti.id FROM ti LEFT JOIN sm ON "+w+" WHERE "+w,
			"SELECT sm.k, ti.id FROM ti LEFT JOIN sm ON ti.id=sm.k WHERE "+w,
			"SELECT sm.k, ti.id FROM sm LEFT JOIN ti ON ti.id=sm.k WHERE "+w,
			"SELECT sm.k, ti.id FROM ti CROSS JOIN sm WHERE "+w,
			"SELECT sm.k, ti.id FROM sm CROSS JOIN ti WHERE "+w,
			"SELECT count(*) FROM ti LEFT JOIN sm ON "+w+" GROUP BY ti.id",
			"SELECT sm.k, ti.id FROM sm NOT INDEXED, ti WHERE "+w,
			"SELECT sm.k, ti.id FROM sm, ti NOT INDEXED WHERE "+w,
		)
	}
	colls := []struct{ tin, tix, smn string }{
		{"NOCASE", "", "NOCASE"},
		{"", "", "NOCASE"},
		{"", "NOCASE", ""},
		{"", "RTRIM", "NOCASE"},
		{"NOCASE", "NOCASE", ""},
	}
	indexes := [][]string{
		nil,
		{"CREATE INDEX sm_n ON sm(n)"},
		{"CREATE INDEX ti_x ON ti(x)", "CREATE INDEX sm_n ON sm(n)", "CREATE INDEX ti_n ON ti(n)"},
		{"CREATE UNIQUE INDEX sm_n ON sm(n, k)", "CREATE INDEX ti_x ON ti(x DESC, n)"},
		{"CREATE INDEX sm_n ON sm(n COLLATE BINARY)", "CREATE INDEX sm_n2 ON sm(n COLLATE NOCASE)",
			"CREATE INDEX ti_x ON ti(x COLLATE NOCASE)", "CREATE INDEX ti_x2 ON ti(x COLLATE BINARY)"},
		{"CREATE INDEX sm_n ON sm(n) WHERE n IS NOT NULL", "CREATE INDEX ti_x ON ti(x) WHERE id>2"},
		{"CREATE INDEX sm_n ON sm(lower(n))", "CREATE INDEX ti_x ON ti(x)", "CREATE INDEX sm_kn ON sm(k, n)"},
		{"CREATE INDEX ti_x ON ti(x)", "CREATE INDEX sm_n ON sm(n)", "CREATE INDEX ti_n ON ti(n)", "ANALYZE"},
		{"CREATE INDEX sm_n ON sm(n)", "ANALYZE", "UPDATE sqlite_stat1 SET stat='1000000 500000' WHERE idx='sm_n'", "ANALYZE sqlite_schema"},
		{"CREATE INDEX sm_n ON sm(n)", "PRAGMA automatic_index=off"},
	}
	decl := func(c string) string {
		if c == "" {
			return ""
		}
		return " COLLATE " + c
	}
	same, declined, wrong := 0, 0, 0
	for _, c := range colls {
		for ii, ix := range indexes {
			setup := []string{
				"CREATE TABLE ti(id INTEGER PRIMARY KEY, n TEXT" + decl(c.tin) + ", x TEXT" + decl(c.tix) + ")",
				"CREATE TABLE sm(k INTEGER PRIMARY KEY, n TEXT" + decl(c.smn) + ")",
				"INSERT INTO ti VALUES (1,'a','A'),(2,'b','t4'),(3,'A','a'),(4,'c','B'),(5,'b','T9'),(6,'a ','b '),(7,NULL,'c'),(8,'C',NULL)",
				"INSERT INTO sm VALUES (1,'a'),(2,'B'),(3,'c'),(4,'b '),(5,NULL)",
			}
			s, d, w := compareWithC(t, fmt.Sprintf("n%s-x%s-s%s/ix%d", c.tin, c.tix, c.smn, ii), append(setup, ix...), qs)
			same, declined, wrong = same+s, declined+d, wrong+w
		}
	}
	t.Logf("same=%d declined=%d wrong=%d", same, declined, wrong)
}

// TestCollationOrPlanShapesMatchC: the shapes the declared-collation OR used
// to be declined for, each answered from C's plan now.
func TestCollationOrPlanShapesMatchC(t *testing.T) {
	ta := []string{
		"CREATE TABLE ta(a TEXT COLLATE NOCASE, b TEXT COLLATE NOCASE)",
		"INSERT INTO ta VALUES('AAA','BBB'),('aaa','ccc'),('x','Bbb')",
	}
	cases := []struct {
		name           string
		setup, queries []string
	}{
		{"partial-index", []string{
			"CREATE TABLE te(x,y,c TEXT)",
			"INSERT INTO te(c) VALUES('aaa'),('bbb'),('AAA'),('BBB'),(NULL)",
			"CREATE INDEX te_c ON te(c) WHERE c IS NOT NULL",
		}, []string{
			"SELECT c FROM ta, te WHERE a=c OR b=c",
			"SELECT c FROM te, ta WHERE a=c OR b=c",
			"SELECT c FROM ta, te WHERE c=a OR c=b",
			"SELECT count(*) FROM ta, te WHERE a=c OR b=c",
			"SELECT c FROM ta JOIN te ON a=c OR b=c",
			"SELECT c FROM ta LEFT JOIN te ON a=c OR b=c",
		}},
		{"indexed", []string{
			"CREATE TABLE tb(x,y,c TEXT)",
			"INSERT INTO tb(c) VALUES('aaa'),('bbb'),('AAA'),('BBB'),(NULL)",
			"CREATE INDEX tb_c ON tb(c)",
			"CREATE TABLE tz(z)",
			"INSERT INTO tz VALUES(1),(2)",
		}, []string{
			"SELECT c FROM ta, tb WHERE (a=c OR b=c) AND c<>'zzz'",
			"SELECT c FROM ta, tb WHERE a=c OR a=c",
			"SELECT c FROM tb, ta WHERE a=c OR a=c",
			"SELECT c FROM ta, tb WHERE c=a OR c=a",
			"SELECT c, z FROM ta, tb, tz WHERE a=c OR b=c",
			"SELECT c, z FROM tz, tb, ta WHERE a=c OR b=c",
			"SELECT c FROM ta JOIN tb ON (ta.a=tb.x) WHERE a=c OR b=c",
			"SELECT c FROM ta JOIN tb ON (ta.a<>tb.c) WHERE a=c OR b=c",
			"SELECT c FROM ta LEFT JOIN tb WHERE a=c OR b=c",
			"SELECT c FROM tb LEFT JOIN ta WHERE a=c OR b=c",
			"SELECT c FROM ta LEFT JOIN tb ON a<>c WHERE a=c OR b=c",
			"ANALYZE",
			"SELECT c FROM ta, tb WHERE a=c OR b=c",
			"SELECT c FROM tb, ta WHERE a=c OR b=c",
			"SELECT c FROM ta, tb WHERE c=a OR c=b",
			"SELECT c, z FROM ta, tb, tz WHERE a=c OR b=c",
		}},
		{"other-probe-targets", []string{
			"CREATE TABLE tu(x,y,c TEXT UNIQUE)",
			"INSERT INTO tu(c) VALUES('aaa'),('bbb'),('AAA'),('BBB'),(NULL)",
			"CREATE TABLE tw(c TEXT PRIMARY KEY, z TEXT) WITHOUT ROWID",
			"INSERT INTO tw VALUES('aaa','1'),('bbb','2'),('AAA','3'),('BBB','4')",
			"CREATE TABLE ti(x,y,c INTEGER)",
			"INSERT INTO ti(c) VALUES(1),(2),('AAA'),('bbb')",
			"CREATE INDEX ti_c ON ti(c)",
		}, []string{
			"SELECT c FROM ta, tu WHERE a=c OR b=c",
			"SELECT c FROM tu, ta WHERE a=c OR b=c",
			"SELECT c FROM ta, tu WHERE c=a OR c=b",
			"SELECT c FROM ta, tw WHERE a=c OR b=c",
			"SELECT c FROM tw, ta WHERE a=c OR b=c",
			"SELECT c, z FROM ta, tw WHERE c=a OR c=b",
			"SELECT c FROM ta, ti WHERE a=c OR b=c",
			"SELECT c FROM ti, ta WHERE a=c OR b=c",
			"SELECT c FROM ta, ti WHERE c=a OR c=b",
		}},
	}
	for _, c := range cases {
		if _, declined, _ := compareWithC(t, c.name, append(ta, c.setup...), c.queries); declined != 0 {
			t.Errorf("%s: %d statements declined where C answers", c.name, declined)
		}
	}
}
