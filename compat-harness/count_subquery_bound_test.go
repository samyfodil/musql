package compat

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestAggregateOverASubquerysBound: an aggregate whose WHERE compares a column
// with a scalar subquery, over the 36 pairs of six column types. The comparison
// converts the column's value too where the subquery's type asks for it, a TEXT
// '05' against an INTEGER 5.
func TestAggregateOverASubquerysBound(t *testing.T) {
	m, c := openJournalModePair(t, true)
	run := func(s string) {
		mustExec(t, c, s)
		mustExec(t, m, s)
	}
	types := []string{"INTEGER", "TEXT", "REAL", "NUMERIC", "BLOB", ""}
	stored := map[string]string{"text": "('5'), ('05'), ('1'), ('x'), ('7'), ('5.0')", "int": "(5), (1), (7), (2), (5), (0)", "both": "(5), ('5'), ('05'), (1), ('x'), (5.0), (NULL)"}
	run(`CREATE TABLE k(id INTEGER PRIMARY KEY, g INT)`)
	run(`INSERT INTO k VALUES(1, 1), (2, 1), (3, 2), (4, 2), (5, 3), (6, 3)`)
	for i, typ := range types {
		run(fmt.Sprintf(`CREATE TABLE a%d(id INTEGER PRIMARY KEY, v %s)`, i, typ))
		run(fmt.Sprintf(`INSERT INTO a%d(v) VALUES(5), ('5'), (1)`, i))
		for name, rows := range stored {
			run(fmt.Sprintf(`CREATE TABLE %s%d(id INTEGER PRIMARY KEY, v %s, n INT DEFAULT 3)`, name, i, typ))
			run(fmt.Sprintf(`INSERT INTO %s%d(v) VALUES%s`, name, i, rows))
		}
	}
	n, bad := 0, 0
	for i := range types {
		for j := range types {
			for name := range stored {
				for _, form := range []string{
					"SELECT count(*) FROM %[1]s d WHERE d.v <= (SELECT v FROM a%[2]d WHERE id = 1)",
					"SELECT count(*) FROM %[1]s d WHERE d.v = (SELECT v FROM a%[2]d WHERE id = 2) AND n = 3",
					"SELECT count(*) FROM %[1]s d WHERE d.v = (SELECT max(v) FROM a%[2]d)",
					"SELECT count(*) FROM %[1]s d WHERE d.v BETWEEN (SELECT v FROM a%[2]d WHERE id = 3) AND (SELECT v FROM a%[2]d WHERE id = 1)",
					"SELECT count(*) FROM %[1]s d WHERE d.v = (SELECT CAST(v AS INTEGER) FROM a%[2]d WHERE id = 1)",
					"SELECT sum(n), count(*) FROM %[1]s d WHERE d.v > (SELECT v FROM a%[2]d WHERE id = 3)",
					"SELECT n, count(*) FROM %[1]s d WHERE d.v >= (SELECT v FROM a%[2]d WHERE id = 1) GROUP BY n",
					"SELECT count(*) FROM k JOIN %[1]s d ON d.id = k.id WHERE d.v <= (SELECT v FROM a%[2]d WHERE id = 1)",
					"SELECT count(*) FROM k WHERE EXISTS (SELECT 1 FROM %[1]s d WHERE d.id = k.id AND d.v <= (SELECT v FROM a%[2]d WHERE id = 1))",
					"SELECT g, count(*) FROM k JOIN %[1]s d ON d.id = k.id WHERE d.v = (SELECT v FROM a%[2]d WHERE id = 1) GROUP BY g ORDER BY g",
				} {
					q := fmt.Sprintf(form, fmt.Sprint(name, i), j)
					n++
					if want, got := typedRows(c, q), typedRows(m, q); want != got {
						if bad++; bad <= 6 {
							t.Errorf("%q against %q: %s\n C     %.300s\n musql %.300s", types[i], types[j], q, want, got)
						}
					}
				}
			}
		}
	}
	t.Logf("%d of %d statements differ from C", bad, n)

	// A column of the type asked for is still counted without the loop.
	for q, want := range map[string]bool{
		"SELECT count(*) FROM int0 WHERE v <= (SELECT v FROM a0 WHERE id = 1)":  true,
		"SELECT count(*) FROM text1 WHERE v <= (SELECT v FROM a1 WHERE id = 1)": true,
		"SELECT count(*) FROM int4 WHERE v <= 5":                                true,
		"SELECT count(*) FROM text1 WHERE v <= (SELECT v FROM a0 WHERE id = 1)": false,
	} {
		if got := strings.Contains(typedRows(m, "EXPLAIN "+q), "SegFilterCount"); got != want && os.Getenv("MUSQL_JIT") != "0" {
			t.Errorf("%s: counted by the column kernels %v, want %v", q, got, want)
		}
	}
}
