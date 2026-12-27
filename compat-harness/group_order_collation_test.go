package compat

import (
	"fmt"
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

// TestGroupedOrderByTakesTheResultColumnsCollation: an ORDER BY term of a GROUP
// BY query that names a result column, by its number or its alias, is a copy of
// that column's expression (sqlite3ResolveOrderGroupBy), COLLATE included.
func TestGroupedOrderByTakesTheResultColumnsCollation(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	words := []string{"a", "A", "b", "B", "ab", "Ab", "aB ", "ab ", "a ", "A  ", "_", "[", "Z", "z", "É", "é", "", " "}
	val := func() string {
		switch r.Intn(12) {
		case 0:
			return "NULL"
		case 1:
			return fmt.Sprint(r.Intn(5))
		case 2:
			return "x'4142'"
		}
		return "'" + words[r.Intn(len(words))] + "'"
	}
	// Written and declared collations, bare, wrapped and beside an aggregate.
	exprs := []string{"b COLLATE NOCASE", "b COLLATE RTRIM", "b COLLATE BINARY", "n", "r", "b", "n COLLATE BINARY", "n COLLATE RTRIM", "+n",
		"CAST(b AS TEXT) COLLATE NOCASE", "CAST(b COLLATE NOCASE AS TEXT)", "b || 'x' COLLATE NOCASE", "(b COLLATE NOCASE) || c",
		"coalesce(b COLLATE NOCASE, 'M')", "CASE WHEN c > 1 THEN b COLLATE NOCASE ELSE 'M' END"}
	aggs := []string{"count(*)", "max(b)", "min(b) COLLATE NOCASE", "max(b COLLATE NOCASE)", "max(n)", "min(n) || '' COLLATE RTRIM", "sum(c)"}

	var qs []string
	for _, e := range exprs {
		for _, dir := range []string{"", " DESC", " COLLATE BINARY", " COLLATE NOCASE DESC", " DESC NULLS LAST"} {
			qs = append(qs,
				"SELECT "+e+", count(*) FROM t GROUP BY 1 ORDER BY 1"+dir,
				"SELECT "+e+" AS k, count(*) FROM t GROUP BY k ORDER BY k"+dir,
				"SELECT "+e+" AS k, count(*) FROM t GROUP BY 1 HAVING count(*) > 1 ORDER BY k"+dir,
				"SELECT "+e+", count(*) FROM t GROUP BY "+e+" ORDER BY "+e+dir,
				"SELECT DISTINCT "+e+", count(*) FROM t GROUP BY 1 ORDER BY 1"+dir,
				"SELECT DISTINCT "+e+" AS k, sum(id) FROM t GROUP BY k, c ORDER BY k"+dir+", 2",
				"SELECT "+e+" AS k, c, count(*) FROM t GROUP BY 1, 2 ORDER BY k"+dir+", 2 DESC",
				"SELECT c, "+e+", sum(id) FROM t GROUP BY 1, 2 ORDER BY 2"+dir+", 1",
				"SELECT "+e+", count(*) FROM t GROUP BY 1 ORDER BY 1"+dir+" LIMIT 3 OFFSET 1",
				"SELECT * FROM (SELECT "+e+" AS k, count(*) FROM t GROUP BY 1 ORDER BY 1"+dir+" LIMIT 5)",
				"SELECT k, m FROM (SELECT "+e+" AS k, sum(id) AS m FROM t GROUP BY 1) ORDER BY k"+dir+", m",
				"SELECT group_concat(k, '|') FROM (SELECT "+e+" AS k FROM t GROUP BY 1 ORDER BY 1"+dir+")",
				"SELECT "+e+" AS k, count(*), row_number() OVER (ORDER BY min(id)) FROM t GROUP BY 1 ORDER BY k"+dir)
		}
		qs = append(qs, "SELECT DISTINCT "+e+" FROM t ORDER BY 1", "SELECT DISTINCT "+e+" AS k FROM t ORDER BY k DESC",
			"SELECT "+e+" AS k, count(*) FROM t GROUP BY 1 ORDER BY +k, 2")
		for _, a := range aggs {
			qs = append(qs,
				"SELECT "+e+" AS k, "+a+" AS m FROM t GROUP BY 1 ORDER BY 2, 1",
				"SELECT "+e+" AS k, "+a+" AS m FROM t GROUP BY k ORDER BY m DESC, k DESC",
				"SELECT id % 7, "+a+" AS m, "+e+" FROM t GROUP BY 1 ORDER BY m, 1")
		}
	}
	qs = append(qs,
		"SELECT b, count(*) FROM t GROUP BY b COLLATE NOCASE ORDER BY b",
		"SELECT b COLLATE NOCASE, count(*) FROM t GROUP BY b COLLATE NOCASE ORDER BY b",
		"SELECT b, count(*) FROM t GROUP BY b COLLATE NOCASE ORDER BY 1",
		"SELECT b, count(*) FROM t GROUP BY 1 COLLATE NOCASE ORDER BY 1",
		"SELECT b COLLATE NOCASE, count(*) FROM t GROUP BY b ORDER BY 1, 2",
		"SELECT b COLLATE NOCASE AS c, count(*) FROM t GROUP BY b ORDER BY c, 2",
		"SELECT k, x FROM v ORDER BY 1", "SELECT k, x FROM v ORDER BY k DESC", "SELECT * FROM v", "SELECT max(k), x FROM v GROUP BY x ORDER BY 1, 2",
		"SELECT b COLLATE NOCASE, count(*) FROM t GROUP BY 1 UNION ALL SELECT n, 1 FROM t GROUP BY 1 ORDER BY 1, 2",
		"WITH q AS (SELECT b COLLATE NOCASE AS k, count(*) AS x FROM t GROUP BY 1 ORDER BY 1 LIMIT 4) SELECT * FROM q",
		"SELECT t.b COLLATE NOCASE, count(*) FROM t JOIN t u ON u.id = t.c GROUP BY 1 ORDER BY 1",
		"SELECT id, (SELECT o.b COLLATE NOCASE FROM t o WHERE o.c = t.c GROUP BY 1 ORDER BY 1 LIMIT 1) FROM t ORDER BY id")

	// Which spelling stands for a group ('ab' or 'AB') can differ from C beside a
	// min() or max(), or when an index is walked. It is another matter than the
	// order, so there the rows are compared without their case and end spaces.
	spelling := regexp.MustCompile(` *,`)
	fold := func(s string) string { return strings.ToUpper(spelling.ReplaceAllString(s, ",")) }
	bad, total := 0, 0
	for _, index := range []string{"", "CREATE INDEX i ON t(b)", "CREATE INDEX i ON t(b COLLATE NOCASE)", "CREATE INDEX i ON t(n, c)"} {
		m, c := openJournalModePair(t, true)
		run := func(s string) {
			mustExec(t, c, s)
			mustExec(t, m, s)
		}
		run(`CREATE TABLE t(id INTEGER PRIMARY KEY, b TEXT, n TEXT COLLATE NOCASE, r TEXT COLLATE RTRIM, c INT)`)
		run(`CREATE VIEW v AS SELECT b COLLATE NOCASE AS k, count(*) AS x FROM t GROUP BY 1 ORDER BY 1`)
		var rows []string
		for i := range 80 {
			rows = append(rows, fmt.Sprintf("(%d, %s, %s, %s, %d)", i+1, val(), val(), val(), r.Intn(4)))
		}
		run("INSERT INTO t VALUES" + strings.Join(rows, ", "))
		if index != "" {
			run(index)
		}
		for _, q := range qs {
			total++
			if want, got := typedRows(c, q), typedRows(m, q); want != got && (index == "" && !strings.Contains(q, "max(") && !strings.Contains(q, "min(") || fold(want) != fold(got)) {
				if bad++; bad <= 6 {
					t.Errorf("%s\n%s\n C     %.300s\n musql %.300s", index, q, want, got)
				}
			}
		}
	}
	t.Logf("%d of %d statements differ from C", bad, total)
}
