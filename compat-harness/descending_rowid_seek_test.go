package compat

import (
	"fmt"
	"testing"
)

// TestSeekReadsRowidsDownward: the last row of a key, by max() of the rowid or
// ORDER BY ... DESC, for each row of an enclosing query. The index is read
// downward and the loop stops at the first row it keeps, so an answer from the
// other end is another row's.
func TestSeekReadsRowidsDownward(t *testing.T) {
	m, c := openJournalModePair(t, true)
	for _, s := range []string{
		`CREATE TABLE doc(id INTEGER PRIMARY KEY, kind INT, day INT, v TEXT)`,
		`CREATE INDEX doc_kind ON doc(kind)`,
		`WITH RECURSIVE s(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM s WHERE n < 600)
			INSERT INTO doc SELECT n, n % 20, n % 3, 'v' || n FROM s`,
		`CREATE TABLE pair(id INTEGER PRIMARY KEY, kind INT, day INT, v TEXT)`,
		`CREATE INDEX pair_kind_day ON pair(kind, day)`,
		`INSERT INTO pair SELECT * FROM doc`,
		`CREATE TABLE kind(kid INTEGER PRIMARY KEY, code INT, day INT)`,
		`INSERT INTO kind VALUES(1, 4, 0), (2, 2, 1), (3, 8, 2), (4, 99, 0), (5, 2, 2), (6, NULL, 1), (7, 0, 0)`,
		`VACUUM`,
	} {
		mustExec(t, c, s)
		mustExec(t, m, s)
	}
	n, bad := 0, 0
	check := func() {
		for _, tbl := range []string{"doc", "pair"} {
			for _, form := range []string{
				"(SELECT max(x.id) FROM %s x WHERE x.kind = k.code AND %s)",
				"(SELECT max(x.rowid) FROM %s x WHERE x.kind = k.code AND x.day = k.day AND %s)",
				"(SELECT min(x.id) FROM %s x WHERE x.kind = k.code AND %s)",
				"(SELECT x.v FROM %s x WHERE x.kind = k.code AND %s ORDER BY x.id DESC LIMIT 1)",
				"(SELECT x.v FROM %s x WHERE x.kind = k.code AND %s ORDER BY x.id DESC LIMIT 1 OFFSET 2)",
				"(SELECT x.v FROM %s x WHERE x.kind = k.code AND x.day = k.day AND %s ORDER BY x.id DESC LIMIT 1)",
				"(SELECT x.v FROM %s x WHERE x.kind = k.code AND %s ORDER BY x.kind DESC, x.day DESC, x.id DESC LIMIT 1)",
				"(SELECT x.v FROM %s x WHERE x.kind = k.code AND %s ORDER BY x.id LIMIT 1)",
			} {
				for _, term := range []string{"1", "x.v IS NOT NULL", "x.id > 9", "json_array(x.v) IS NOT NULL", "x.v COLLATE NOCASE > 'V3'"} {
					q := "SELECT k.kid, " + fmt.Sprintf(form, tbl, term) + " FROM kind k ORDER BY 1"
					n++
					if want, got := typedRows(c, q), typedRows(m, q); want != got {
						if bad++; bad <= 5 {
							t.Errorf("%s\n C     %.300s\n musql %.300s", q, want, got)
						}
					}
				}
			}
		}
	}
	check()
	for _, s := range []string{`DELETE FROM doc WHERE id > 580`, `INSERT INTO doc VALUES(900, 2, 1, 'new')`, `DELETE FROM pair WHERE id > 580`} {
		mustExec(t, c, s)
		mustExec(t, m, s)
	}
	check()
	t.Logf("%d of %d statements differ from C", bad, n)
}
