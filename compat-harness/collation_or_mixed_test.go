package compat

import (
	"encoding/json"
	"fmt"
	"sort"
	"testing"
)

// collationOrMixedWheres are ORs holding a cross-table column equality next to
// a term that is not an equality on the same column, so C SQLite forms no IN
// from them (exprAnalyzeOrTerm) and compares each term under its own collation.
var collationOrMixedWheres = []string{
	"ti.x=sm.n OR ti.x>'T3'",
	"sm.n=ti.x OR ti.id>4",
	"ti.x=sm.n OR ti.id>4",
	"ti.x=sm.n OR ti.id=4",
	"sm.n=ti.x OR sm.k=2",
	"ti.x=sm.n COLLATE NOCASE OR ti.x>'T3'",
	"ti.x COLLATE RTRIM=sm.n OR sm.k<2",
	"ti.x=sm.n OR ti.x>'T3' OR sm.k=3",
	"sm.n=ti.x OR ti.x IS NULL OR ti.id BETWEEN 2 AND 3",
	"(ti.x=sm.n OR ti.x>'T3') AND ti.id<>2",
	"ti.x=sm.n OR (ti.id>4 AND sm.k<3)",
	"sm.n=ti.x OR ti.x LIKE 't%'",
	"ti.x=sm.n OR ti.n=sm.n OR ti.id>6",
	"ti.x=sm.n OR sm.n IN ('a','c')",
	"ti.x=sm.n OR sm.k IN (2)",
	"ti.x=sm.n OR ti.rowid=4",
}

// collationOrEqualityWheres are ORs of equalities only. C SQLite forms an IN
// from one when a single column sits on a side of every disjunct, and the IN
// compares under that column's collation.
var collationOrEqualityWheres = []string{
	"ti.x=sm.n OR ti.x='a'",
	"sm.n=ti.x OR sm.n='B'",
	"sm.n=ti.x OR ti.x='a'",
	"ti.x=sm.n OR 'B'=sm.n",
	"ti.x=sm.n OR ti.n=sm.n",
	"sm.n=ti.x OR sm.n=ti.n",
	"ti.x=sm.n OR ti.x=sm.n COLLATE NOCASE",
}

var collationOrFroms = []string{
	"sm JOIN ti ON ti.n=sm.n",
	"sm, ti",
	"ti, sm",
	"sm LEFT JOIN ti ON ti.n=sm.n",
	"ti LEFT JOIN sm ON ti.n=sm.n",
}

func collationOrQueries(wheres []string) []string {
	var qs []string
	for _, from := range collationOrFroms {
		for _, w := range wheres {
			qs = append(qs,
				"SELECT sm.k, ti.id FROM "+from+" WHERE "+w,
				"SELECT sm.k, ti.id FROM "+from+" WHERE "+w+" ORDER BY 1,2",
				"SELECT count(*) FROM "+from+" WHERE "+w)
		}
	}
	return qs
}

// collationOrMatrix runs queries over every pairing of declared collations and
// indexes and compares rows with C SQLite, and their order too if ordered.
func collationOrMatrix(t *testing.T, queries []string, ordered bool) (same, declined, wrong int) {
	canon := func(r map[string]any) string {
		if rows, ok := r["rows"].([]any); ok && !ordered {
			keys := make([]string, len(rows))
			for i, row := range rows {
				b, _ := json.Marshal(row)
				keys[i] = string(b)
			}
			sort.Strings(keys)
			b, _ := json.Marshal(keys)
			return string(b)
		}
		b, _ := json.Marshal(r)
		return string(b)
	}
	colls := []struct{ tin, tix, smn string }{
		{"NOCASE", "", "NOCASE"},
		{"", "", "NOCASE"},
		{"", "NOCASE", ""},
		{"NOCASE", "NOCASE", "NOCASE"},
		{"", "RTRIM", ""},
		{"", "", "RTRIM"},
		{"RTRIM", "", "NOCASE"},
		{"", "NOCASE", "RTRIM"},
		{"BINARY", "BINARY", "NOCASE"},
	}
	indexes := []struct {
		name  string
		stmts []string
	}{
		{"none", nil},
		{"ti-x", []string{"CREATE INDEX ti_x ON ti(x)"}},
		{"sm-n", []string{"CREATE INDEX sm_n ON sm(n)"}},
		{"all", []string{"CREATE INDEX ti_x ON ti(x)", "CREATE INDEX sm_n ON sm(n)", "CREATE INDEX ti_n ON ti(n)"}},
		{"ti-x-nocase", []string{"CREATE INDEX ti_xc ON ti(x COLLATE NOCASE)", "CREATE INDEX sm_nb ON sm(n COLLATE BINARY)"}},
	}
	decl := func(c string) string {
		if c == "" {
			return ""
		}
		return " COLLATE " + c
	}
	for _, c := range colls {
		for _, ix := range indexes {
			name := fmt.Sprintf("n%s-x%s-s%s/%s", c.tin, c.tix, c.smn, ix.name)
			setup := []string{
				"CREATE TABLE ti(id INTEGER PRIMARY KEY, n TEXT" + decl(c.tin) + ", x TEXT" + decl(c.tix) + ")",
				"CREATE TABLE sm(k INTEGER PRIMARY KEY, n TEXT" + decl(c.smn) + ")",
				"INSERT INTO ti VALUES (1,'a','A'),(2,'b','t4'),(3,'A','a'),(4,'c','B'),(5,'b','T9'),(6,'a ','b '),(7,NULL,'c'),(8,'C',NULL)",
				"INSERT INTO sm VALUES (1,'a'),(2,'B'),(3,'c'),(4,'b '),(5,NULL)",
			}
			setup = append(setup, ix.stmts...)
			stmts := append(setup, queries...)
			cgo, mu := run(t, "cgo", stmts), run(t, "musql", stmts)
			if len(cgo) != len(stmts) || len(mu) != len(stmts) {
				t.Fatalf("%s: %d statements, cgo answered %d, musql %d", name, len(stmts), len(cgo), len(mu))
			}
			for i := len(setup); i < len(stmts); i++ {
				want, got := canon(cgo[i]), canon(mu[i])
				switch {
				case want == got:
					same++
				case mu[i]["kind"] == "error" && cgo[i]["kind"] != "error":
					declined++
					t.Logf("[%s] %s\n  declined where C answers %s", name, stmts[i], want)
				default:
					wrong++
					t.Errorf("[%s] %s DIVERGES from C SQLite\n  cgo:   %s\n  musql: %s", name, stmts[i], want, got)
				}
			}
		}
	}
	t.Logf("same=%d declined=%d wrong=%d", same, declined, wrong)
	return same, declined, wrong
}

// TestCollationOrMixedTermsMatchC: every statement is answered, as C does.
func TestCollationOrMixedTermsMatchC(t *testing.T) {
	if _, declined, _ := collationOrMatrix(t, collationOrQueries(collationOrMixedWheres), true); declined != 0 {
		t.Errorf("%d statements declined where C answers", declined)
	}
}

// TestCollationOrEqualityTermsMatchC: an OR C may turn into an IN, which
// compares under its column's collation, is answered with C's rows in C's
// order.
func TestCollationOrEqualityTermsMatchC(t *testing.T) {
	if _, declined, _ := collationOrMatrix(t, collationOrQueries(collationOrEqualityWheres), true); declined != 0 {
		t.Errorf("%d statements declined where C answers", declined)
	}
}
