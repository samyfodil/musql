package compat

import (
	"fmt"
	"testing"
)

// TestRowidHintBesideAnIndexSeek: a join table sought by its index for each
// outer row, which its rowid narrows too -- to one the enclosing query names,
// to a list, or to a range. Native code walks the index seek's rows, and each
// statement has a term it stops at, on rows the rowid rules out.
func TestRowidHintBesideAnIndexSeek(t *testing.T) {
	m, c := openJournalModePair(t, true)
	series := `WITH RECURSIVE s(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM s WHERE n < %d) `
	for _, s := range []string{
		`CREATE TABLE doc(id INTEGER PRIMARY KEY, kind INT, v TEXT)`,
		`CREATE INDEX doc_kind ON doc(kind)`,
		fmt.Sprintf(series, 600) + `INSERT INTO doc SELECT n, n % 30, 'v' || (n % 5) FROM s`,
		`CREATE TABLE kind(kid INTEGER PRIMARY KEY, code INT, side TEXT)`,
		fmt.Sprintf(series, 30) + `INSERT INTO kind SELECT n, n * 7 % 40, CASE WHEN n % 2 THEN 'S' ELSE 'C' END FROM s`,
		`VACUUM`,
	} {
		mustExec(t, c, s)
		mustExec(t, m, s)
	}
	n, bad := 0, 0
	for _, hint := range []string{"x.id = k.kid", "x.id = k.kid + 200", "x.id IN (7, 9, 300)", "x.id IN (k.kid, 7, 9)",
		"(x.id = k.kid OR x.id = 9)", "x.id > 590", "x.id < 9", "x.id < k.kid", "x.id BETWEEN 5 AND k.kid"} {
		for _, form := range []string{
			"SELECT k.kid FROM kind k WHERE EXISTS (SELECT 1 FROM kind j CROSS JOIN doc x ON x.kind = j.code WHERE %s AND %s AND j.side = 'S') ORDER BY 1",
			"SELECT k.kid FROM kind k WHERE k.kid NOT IN (SELECT x.id FROM kind j CROSS JOIN doc x ON x.kind = j.code WHERE %s AND %s) ORDER BY 1",
			"SELECT k.kid, (SELECT x.v FROM kind j CROSS JOIN doc x ON x.kind = j.code WHERE %s AND %s ORDER BY x.id, j.kid LIMIT 1) FROM kind k ORDER BY 1",
			"SELECT k.kid, (SELECT count(*) FROM kind j CROSS JOIN doc x ON x.kind = j.code WHERE %s AND %s) FROM kind k ORDER BY 1",
		} {
			for _, stop := range []string{"x.v COLLATE NOCASE <> 'q'", "random() IS NOT NULL", "x.kind % 0.5 IS NULL", "json_array(x.v) <> 'q'"} {
				q := fmt.Sprintf(form, stop, hint)
				n++
				if want, got := typedRows(c, q), typedRows(m, q); want != got {
					if bad++; bad <= 5 {
						t.Errorf("%s\n C     %.200s\n musql %.200s", q, want, got)
					}
				}
			}
		}
	}
	// The same name inside and outside, and no JOIN order asked for.
	for _, q := range []string{
		`SELECT k.id FROM doc k WHERE k.kind IN (SELECT x.kind FROM doc x JOIN kind k ON k.code = x.kind WHERE x.id = k.id AND k.side = 'S') ORDER BY 1`,
		`SELECT k.id FROM doc k WHERE k.kind NOT IN (SELECT x.kind FROM doc x JOIN kind k ON k.code = x.kind WHERE x.id = k.id AND k.side = 'S') ORDER BY 1`,
	} {
		n++
		if want, got := typedRows(c, q), typedRows(m, q); want != got {
			bad++
			t.Errorf("%s\n C     %.200s\n musql %.200s", q, want, got)
		}
	}
	t.Logf("%d of %d statements differ from C", bad, n)
}
