package compat

import (
	"fmt"
	"testing"
)

// TestSubqueryColumnKeepsItsType: "(SELECT i.k)", whose result column is a
// column of the enclosing query, is compared under that column's type
// (sqlite3ExprAffinity's TK_SELECT case), in a value, in a WHERE with an index
// on the other side and without, and two levels up. So is the column of a
// subquery with a WITH, and of one that is the column of an IN's subquery.
func TestSubqueryColumnKeepsItsType(t *testing.T) {
	m, c := openJournalModePair(t, true)
	types := []string{"INTEGER", "TEXT", "REAL", "NUMERIC", "BLOB", ""}
	run := func(s string) {
		mustExec(t, c, s)
		mustExec(t, m, s)
	}
	for i, typ := range types {
		for _, tbl := range []string{"i", "t"} {
			run(fmt.Sprintf(`CREATE TABLE %s%d(id INTEGER PRIMARY KEY, k %s, n INT)`, tbl, i, typ))
			run(fmt.Sprintf(`INSERT INTO %s%d VALUES(1, 5, 1), (2, '5', 1), (3, '05', 2), (4, 5.0, 2), (5, 'x', 3), (6, NULL, 3), (7, x'35', 1), (8, '5.0', 2)`, tbl, i))
		}
		run(fmt.Sprintf(`CREATE TABLE x%d(id INTEGER PRIMARY KEY, k %s, n INT)`, i, typ))
		run(fmt.Sprintf(`INSERT INTO x%d SELECT * FROM t%d`, i, i))
		run(fmt.Sprintf(`CREATE INDEX x%dk ON x%d(k)`, i, i))
	}
	n, bad := 0, 0
	for i := range types {
		for j := range types {
			for _, form := range []string{
				"SELECT i.id, t.id, t.k = (SELECT i.k), (SELECT i.k) < t.k, t.k IS (SELECT i.k) FROM i%[1]d i, t%[2]d t ORDER BY 1, 2",
				"SELECT i.id, t.id, t.k = (SELECT i.k FROM i%[1]d j LIMIT 1), t.k = (SELECT j.k FROM i%[1]d j WHERE j.id = i.id) FROM i%[1]d i, t%[2]d t ORDER BY 1, 2",
				"SELECT i.id, t.id, t.k BETWEEN (SELECT i.k) AND 9, CASE t.k WHEN (SELECT i.k) THEN 1 END FROM i%[1]d i, t%[2]d t ORDER BY 1, 2",
				"SELECT i.id, t.id, t.k = (SELECT (SELECT i.k)), t.k = (SELECT i.k + 0), t.k = (SELECT CAST(i.k AS TEXT)) FROM i%[1]d i, t%[2]d t ORDER BY 1, 2",
				"SELECT i.id, t.id FROM i%[1]d i, t%[2]d t WHERE t.k = (SELECT i.k) ORDER BY 1, 2",
				"SELECT i.id, x.id FROM i%[1]d i, x%[2]d x WHERE x.k = (SELECT i.k) ORDER BY 1, 2",
				"SELECT i.id, x.id FROM i%[1]d i CROSS JOIN x%[2]d x ON (SELECT i.k) = x.k AND x.n < 3 ORDER BY 1, 2",
				"SELECT i.id, x.id FROM i%[1]d i LEFT JOIN x%[2]d x ON x.k >= (SELECT i.k) ORDER BY 1, 2",
				"SELECT i.id, (SELECT count(*) FROM x%[2]d x WHERE x.k = (SELECT i.k)) FROM i%[1]d i ORDER BY 1",
				"SELECT i.id, (SELECT group_concat(id) FROM (SELECT x.id FROM x%[2]d x WHERE x.k > (SELECT i.k) ORDER BY x.id)) FROM i%[1]d i ORDER BY 1",
				"SELECT x.id FROM x%[2]d x WHERE EXISTS (SELECT 1 FROM i%[1]d i WHERE i.k = (SELECT x.k)) ORDER BY 1",
				"SELECT i.n, max(i.k) = (SELECT i.n) FROM i%[1]d i, t%[2]d t GROUP BY i.n ORDER BY 1",
				"SELECT i.id, x.id FROM i%[1]d i JOIN x%[2]d x ON x.k IN (SELECT i.k) ORDER BY 1, 2",
				"SELECT i.id, x.id FROM i%[1]d i JOIN x%[2]d x ON x.k IN (SELECT (SELECT i.k)) ORDER BY 1, 2",
				"SELECT i.id, t.id, t.k IN (SELECT (SELECT i.k)), (t.k, 1) IN (SELECT (SELECT i.k), 1) FROM i%[1]d i, t%[2]d t ORDER BY 1, 2",
				"SELECT i.id, x.id FROM i%[1]d i JOIN x%[2]d x ON x.k = (WITH w AS (SELECT 1) SELECT i.k FROM w) ORDER BY 1, 2",
				"SELECT t.id, t.k = (WITH w AS (SELECT * FROM i%[1]d) SELECT k FROM w WHERE id = 1) FROM t%[2]d t ORDER BY 1",
				"SELECT x.id FROM x%[2]d x WHERE x.k = (WITH w(q) AS (SELECT k FROM i%[1]d WHERE id = 1) SELECT q FROM w) ORDER BY 1",
			} {
				q := fmt.Sprintf(form, i, j)
				n++
				if want, got := typedRows(c, q), typedRows(m, q); want != got {
					if bad++; bad <= 6 {
						t.Errorf("%q against %q: %s\n C     %.300s\n musql %.300s", types[i], types[j], q, want, got)
					}
				}
			}
		}
	}
	t.Logf("%d of %d statements differ from C", bad, n)
}
