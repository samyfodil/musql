package compat

import (
	"fmt"
	"testing"
)

// TestSubqueryReadsEachRowOnce: a subquery run again for each outer row, whose
// cursor native code closes itself after a key of three rows. The next key has
// one row merged and one in the log, so its rows are built: each is read once.
// Each statement is asked again, for a run where native code stops elsewhere.
func TestSubqueryReadsEachRowOnce(t *testing.T) {
	for _, table := range []string{
		`CREATE TABLE w(code INT, v INT); CREATE INDEX wc ON w(code)`,
		`CREATE TABLE w(code INT, v INT, PRIMARY KEY(code, v)) WITHOUT ROWID`,
		`CREATE TABLE w(v INT, code INT, PRIMARY KEY(code, v)) WITHOUT ROWID`,
	} {
		m, c := openJournalModePair(t, true)
		for _, s := range []string{
			`CREATE TABLE o(id INTEGER PRIMARY KEY, n INT)`,
			`INSERT INTO o(n) VALUES(NULL), (1), (2), (0)`,
			table,
			`INSERT INTO w(code, v) VALUES(0, 6), (2, 7), (2, 8), (2, 9)`,
			`VACUUM`,
			`INSERT INTO w(code, v) VALUES(0, 7)`,
		} {
			mustExec(t, c, s)
			mustExec(t, m, s)
		}
		for _, agg := range []string{"count(*)", "sum(w.v)", "max(w.v)", "group_concat(w.v)"} {
			for _, more := range []string{"", " AND w.v > 6", " AND random() IS NOT NULL"} {
				q := "SELECT o.id, (SELECT " + agg + " FROM w WHERE w.code = CAST(o.n AS INT)" + more + ") FROM o"
				for want, run := typedRows(c, q), 0; run < 20; run++ {
					if got := typedRows(m, q); want != got {
						t.Errorf("%s\n%s, run %d\n C     %s\n musql %s", table, q, run, want, got)
						break
					}
				}
			}
		}
	}
}

// TestSubqueryCursorNativeCodeClosed: a subquery run again for each outer row,
// whose index native code does not seek (the last day first) and whose cursor
// it opens and closes itself. One key holds over half the table, so its rows
// are a list built by a scan where another key's are read in the segment.
func TestSubqueryCursorNativeCodeClosed(t *testing.T) {
	m, c := openJournalModePair(t, true)
	for _, s := range []string{
		`CREATE TABLE doc(id INTEGER PRIMARY KEY, kind INT, day INT, v TEXT)`,
		`CREATE INDEX doc_kind_day ON doc(kind, day)`,
		`WITH RECURSIVE s(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM s WHERE n < 300)
			INSERT INTO doc SELECT n, CASE WHEN n % 4 THEN 2 ELSE n % 20 END, n % 3, 'v' || n FROM s`,
		`CREATE TABLE kind(kid INTEGER PRIMARY KEY, code INT)`,
		`INSERT INTO kind VALUES(1, 4), (2, 2), (3, 8), (4, 99), (5, 2), (6, NULL), (7, 0), (8, 2), (9, 12), (10, 3)`,
		`VACUUM`,
	} {
		mustExec(t, c, s)
		mustExec(t, m, s)
	}
	n, bad := 0, 0
	for _, form := range []string{
		"(SELECT max(x.id) FROM doc x WHERE x.kind = k.code AND %s AND %s)",
		"(SELECT max(x.day) FROM doc x WHERE x.kind = k.code AND %s AND %s)",
		"(SELECT x.id FROM doc x WHERE x.kind = k.code AND %s AND %s ORDER BY x.day DESC LIMIT 1)",
		"(SELECT x.id FROM doc x WHERE x.kind = k.code AND %s AND %s ORDER BY x.day DESC, x.id LIMIT 1)",
		"(SELECT x.id FROM doc x WHERE x.kind = k.code AND %s AND %s ORDER BY x.id DESC LIMIT 1)",
	} {
		for _, term := range []string{"random() IS NOT NULL", "json_array(x.v) IS NOT NULL", "x.v COLLATE NOCASE > 'V3'", "1"} {
			for _, bound := range []string{"x.id < 50", "x.id > 200", "x.day < 2", "1"} {
				q := "SELECT k.kid, " + fmt.Sprintf(form, term, bound) + " FROM kind k ORDER BY 1"
				n++
				if want, got := typedRows(c, q), typedRows(m, q); want != got {
					if bad++; bad <= 5 {
						t.Errorf("%s\n C     %.300s\n musql %.300s", q, want, got)
					}
				}
			}
		}
	}
	t.Logf("%d of %d statements differ from C", bad, n)
}
