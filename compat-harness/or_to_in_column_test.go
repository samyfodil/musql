package compat

import (
	"fmt"
	"testing"
)

// orToInWheres are ORs of equalities with a column on the other side of some.
// C SQLite forms "column IN (...)" from one when a single column sits on a
// side of every disjunct and no other side is a column of another affinity
// (exprAnalyzeOrTerm), and may then seek that column once per outer row.
var orToInWheres = []string{
	"ti.x=sm.n OR ti.n=sm.n",
	"sm.n=ti.x OR sm.n=ti.n",
	"sm.n=ti.x OR ti.n=sm.n OR sm.n='b'",
	"ti.x=sm.n OR ti.n=sm.n OR sm.n='b' OR 'c'=sm.n",
	"ti.x=sm.n OR ti.x='a'",
	"sm.n=ti.x OR sm.n=ti.x",
	"sm.i=ti.i OR sm.i=ti.id",
	"sm.i=ti.i OR sm.i=ti.r",
	"sm.i=ti.i OR sm.i=ti.x",
	"sm.i=ti.i OR sm.i=ti.i+1",
	"sm.r=ti.r OR sm.r=ti.i",
	"sm.r=ti.r OR sm.r=2.5 OR sm.r=ti.r+1",
	"sm.n=ti.x OR sm.n=ti.i",
	"sm.n=ti.b OR sm.n=ti.x",
	"ti.b=sm.n OR ti.b=sm.i",
	"sm.k=ti.id OR sm.k=ti.i",
	"sm.rowid=ti.id OR sm.rowid=3",
	"sm.k=ti.i OR sm.k=ti.x",
	"ti.id=sm.k OR ti.id=sm.i OR ti.id=2",
	"ti.i=sm.i OR ti.i=sm.k OR sm.i=ti.id",
}

func orToInQueries() []string {
	var qs []string
	add := func(from, where string) {
		qs = append(qs,
			"SELECT sm.k, ti.id FROM "+from+where,
			"SELECT sm.k, ti.id FROM "+from+where+" ORDER BY 1,2",
			"SELECT count(*) FROM "+from+where)
	}
	for _, w := range orToInWheres {
		add("sm, ti", " WHERE "+w)
		add("ti, sm", " WHERE "+w)
		add("sm JOIN ti", " ON "+w)
		add("ti JOIN sm", " ON "+w)
		add("ti LEFT JOIN sm", " ON "+w)
		add("sm LEFT JOIN ti", " ON "+w)
		add("ti LEFT JOIN sm ON ti.i=sm.i", " WHERE "+w)
		add("sm JOIN ti ON ti.i=sm.i", " WHERE "+w)
	}
	return qs
}

// TestOrToInColumnListMatchesC: an OR C turns into an IN over a list holding a
// column returns C's rows in C's order, with and without an index on the IN's
// column, over INTEGER, REAL, TEXT and typeless columns and the rowid.
func TestOrToInColumnListMatchesC(t *testing.T) {
	indexes := []struct {
		name  string
		stmts []string
	}{
		{"none", nil},
		{"sm-n", []string{"CREATE INDEX sm_n ON sm(n)"}},
		{"sm-i-r", []string{"CREATE INDEX sm_i ON sm(i)", "CREATE INDEX sm_r ON sm(r)"}},
		{"ti", []string{"CREATE INDEX ti_x ON ti(x)", "CREATE INDEX ti_n ON ti(n)", "CREATE INDEX ti_i ON ti(i)", "CREATE INDEX ti_b ON ti(b)"}},
		{"all", []string{"CREATE INDEX sm_n ON sm(n)", "CREATE INDEX sm_i ON sm(i)", "CREATE INDEX sm_r ON sm(r DESC)",
			"CREATE INDEX ti_x ON ti(x)", "CREATE INDEX ti_n ON ti(n)", "CREATE INDEX ti_i ON ti(i, r)", "CREATE INDEX ti_b ON ti(b)"}},
		{"analyzed", []string{"CREATE INDEX sm_n ON sm(n)", "CREATE INDEX sm_i ON sm(i)", "CREATE INDEX ti_x ON ti(x)", "ANALYZE"}},
	}
	queries := orToInQueries()
	same, declined, wrong := 0, 0, 0
	for _, coll := range []string{"", " COLLATE NOCASE"} {
		for _, ix := range indexes {
			name := fmt.Sprintf("coll=%q/%s", coll, ix.name)
			setup := []string{
				"CREATE TABLE ti(id INTEGER PRIMARY KEY, n TEXT" + coll + ", x TEXT, i INTEGER, r REAL, b)",
				"CREATE TABLE sm(k INTEGER PRIMARY KEY, n TEXT" + coll + ", i INTEGER, r REAL)",
				"INSERT INTO ti VALUES (1,'a','A',1,1.0,'a'),(2,'b','t4',2,2.5,2),(3,'A','a',3,3.0,'3'),(4,'c','B',1,4.0,x'61')," +
					"(5,'b','T9',NULL,5.0,NULL),(6,'3','2',3,2.0,3.0),(7,NULL,'c',7,NULL,'c'),(8,'C','3',6,1.5,'B')",
				"INSERT INTO sm VALUES (1,'a',1,1.0),(2,'B',2,2.0),(3,'c',3,3.0),(4,'3',NULL,2.5),(5,NULL,5,NULL),(6,'2',7,7.0),(7,'A',3,3.5)",
			}
			s, d, w := compareWithC(t, name, append(setup, ix.stmts...), queries)
			same, declined, wrong = same+s, declined+d, wrong+w
		}
	}
	t.Logf("same=%d declined=%d wrong=%d", same, declined, wrong)
	if declined != 0 {
		t.Errorf("%d statements declined where C answers", declined)
	}
}
