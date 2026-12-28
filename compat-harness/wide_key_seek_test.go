package compat

import (
	"fmt"
	"testing"
)

// TestJoinSeeksANarrowKeyThenAWideOne: a join's index seek of a key few rows
// hold, then of one over half the table holds, whose rows a scan builds. Each
// statement has a term native code stops at, so the cursor changes hands on
// both.
func TestJoinSeeksANarrowKeyThenAWideOne(t *testing.T) {
	m, c := openJournalModePair(t, true)
	for _, s := range []string{
		`CREATE TABLE doc(id INTEGER PRIMARY KEY, kind INT, v TEXT)`,
		`CREATE INDEX doc_kind ON doc(kind)`,
		`WITH RECURSIVE s(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM s WHERE n < 600)
			INSERT INTO doc SELECT n, CASE WHEN n % 4 THEN 2 ELSE n % 30 END, 'v' || n FROM s`,
		`CREATE TABLE kind(kid INTEGER PRIMARY KEY, code INT)`,
		`INSERT INTO kind VALUES(1, 4), (2, 2), (3, 8), (4, 99), (5, 2), (6, 2), (7, NULL), (8, 0)`,
		`VACUUM`,
	} {
		mustExec(t, c, s)
		mustExec(t, m, s)
	}
	check := func() {
		t.Helper()
		for _, form := range []string{
			"SELECT k.kid, x.id, %s FROM kind k JOIN doc x ON x.kind = k.code ORDER BY 1, 2",
			"SELECT k.kid, x.id, %s FROM kind k LEFT JOIN doc x ON x.kind = k.code ORDER BY 1, 2",
			"SELECT k.kid, count(x.id), count(%s) FROM kind k LEFT JOIN doc x ON x.kind = k.code GROUP BY k.kid",
			"SELECT DISTINCT k.kid FROM kind k JOIN doc x ON x.kind = k.code WHERE %s IS NOT NULL ORDER BY 1",
			"SELECT k.kid, x.id, y.id FROM kind k JOIN doc x ON x.kind = k.code JOIN doc y ON y.kind = x.id WHERE %s IS NOT NULL ORDER BY 1, 2, 3",
			"SELECT k.kid FROM kind k WHERE EXISTS (SELECT 1 FROM kind j JOIN doc x ON x.kind = j.code WHERE j.kid <= k.kid AND x.id > 590 AND %s IS NOT NULL) ORDER BY 1",
		} {
			for _, stop := range []string{"json_array(x.v)", "(x.v COLLATE NOCASE > 'v3')", "(x.kind % 0.5 IS NULL)", "x.v"} {
				q := fmt.Sprintf(form, stop)
				if want, got := typedRows(c, q), typedRows(m, q); want != got {
					t.Errorf("%s\n C     %.200s\n musql %.200s", q, want, got)
				}
			}
		}
	}
	check()
	for _, s := range []string{`UPDATE doc SET kind = 4 WHERE id % 50 = 0`, `DELETE FROM doc WHERE id % 61 = 0`, `INSERT INTO doc VALUES(900, 8, 'new'), (901, 2, 'new')`} {
		mustExec(t, c, s)
		mustExec(t, m, s)
	}
	check()
}
