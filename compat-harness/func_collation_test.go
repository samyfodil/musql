package compat

import (
	"fmt"
	"testing"
)

// TestFunctionsCompareUnderTheCollation: nullif() and the min() and max() of
// several arguments compare under the collation of the first argument that has
// one, a column's declared one included, wherever they are written.
func TestFunctionsCompareUnderTheCollation(t *testing.T) {
	m, c := openJournalModePair(t, true)
	run := func(s string) {
		mustExec(t, c, s)
		mustExec(t, m, s)
	}
	run(`CREATE TABLE t(id INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, r TEXT COLLATE RTRIM, b TEXT, x)`)
	run(`INSERT INTO t VALUES(1, 'Five', 'Five ', 'FIVE', 'five'), (2, 'five', 'five', 'five  ', 5), (3, 'Ab', 'ab ', 'aB', NULL),
		(4, NULL, 'zz', 'ZZ', 'zz '), (5, 'abc', 'ABC', 'abd', x'616263'), (6, 'B', 'a', 'C', 2.5)`)
	run(`CREATE VIEW v AS SELECT id, n AS vn, n || '' AS vc, nullif(n, 'FIVE') AS vf FROM t`)
	run(`CREATE TABLE log(a, b, c)`)
	args := []string{"n", "r", "b", "x", "'FIVE'", "'five '", "NULL", "id", "+n", "CAST(n AS TEXT)", "n || ''", "b COLLATE NOCASE", "'Five' COLLATE RTRIM", "(SELECT n)", "upper(n)"}
	var exprs []string
	for _, a := range args {
		for _, b := range args {
			exprs = append(exprs, fmt.Sprintf("nullif(%s, %s)", a, b), fmt.Sprintf("min(%s, %s)", a, b), fmt.Sprintf("max(%s, %s)", a, b),
				fmt.Sprintf("min(id, %s, %s)", a, b), fmt.Sprintf("max(%s, x, %s)", a, b), fmt.Sprintf("max('m', 'M', %s, %s)", a, b))
		}
	}
	var qs []string
	for _, e := range exprs {
		qs = append(qs, "SELECT id, "+e+" FROM t ORDER BY id", "SELECT id FROM t WHERE "+e+" IS NULL ORDER BY id")
	}
	for _, e := range []string{"nullif(n, 'FIVE')", "min(n, 'B', b)", "max(b, n)", "nullif(b COLLATE NOCASE, n)", "max(n, r, 'five')"} {
		qs = append(qs,
			"SELECT "+e+", count(*) FROM t GROUP BY "+e+" ORDER BY min(id)",
			"SELECT n, count(*), nullif(n, 'FIVE'), max(n, 'c') FROM t GROUP BY n HAVING "+e+" IS NOT NULL ORDER BY 1",
			"SELECT DISTINCT "+e+" FROM t ORDER BY 1",
			"SELECT id, "+e+" FROM t ORDER BY "+e+", id",
			"SELECT id, count("+e+") OVER (ORDER BY id) FROM t ORDER BY id",
			"SELECT id, (SELECT "+e+") FROM t ORDER BY id",
			"SELECT id, (SELECT group_concat(nullif(t.n, o.n)) FROM t o) FROM t ORDER BY id",
			"SELECT count("+e+"), max("+e+") FROM t",
			"SELECT id FROM t WHERE "+e+" = 'ab' ORDER BY id",
			"SELECT CASE WHEN "+e+" IS NULL THEN id END FROM t ORDER BY id",
			"WITH c AS (SELECT * FROM t) SELECT id, "+e+" FROM c ORDER BY id")
	}
	qs = append(qs, "SELECT id, max('m', 'M', +id, n), min(rowid, 'B', 'a', n), max(CAST(id AS TEXT), 'm', 'M', n) FROM t ORDER BY id",
		"SELECT id, max(id, 'm', 'M', n) FROM (SELECT id, n FROM t LIMIT 9) ORDER BY id",
		"SELECT id, nullif(vn, 'FIVE'), nullif(vc, 'FIVE'), vf, max(vn, 'c') FROM v ORDER BY id",
		"SELECT nullif(max(n), 'FIVE'), nullif(max(n) COLLATE NOCASE, 'FIVE'), min(max(n), 'ZZ') FROM t")
	check := func(qs []string) {
		bad := 0
		for _, q := range qs {
			if want, got := typedRows(c, q), typedRows(m, q); want != got {
				if bad++; bad <= 6 {
					t.Errorf("%s\n C     %.300s\n musql %.300s", q, want, got)
				}
			}
		}
		t.Logf("%d of %d statements differ from C", bad, len(qs))
	}
	check(qs)

	run(`CREATE TABLE g(k TEXT COLLATE NOCASE, gen TEXT AS (nullif(k, 'FIVE')) STORED, CHECK (max(k, 'b') <> 'q'))`)
	run(`CREATE INDEX gx ON g(nullif(k, 'AB'))`)
	run(`CREATE INDEX gp ON g(k) WHERE nullif(k, 'FIVE') IS NOT NULL`)
	run(`CREATE TRIGGER tr AFTER INSERT ON g BEGIN INSERT INTO log VALUES(nullif(new.k, 'FIVE'), max(new.k, 'c'), nullif('FIVE', new.k)); END`)
	run(`INSERT INTO g(k) SELECT n FROM t`)
	run(`UPDATE g SET k = nullif(k, 'B') WHERE min(k, 'zz') = 'b'`)
	check([]string{
		"SELECT k, gen FROM g ORDER BY rowid", "SELECT * FROM log ORDER BY rowid", "SELECT k FROM g WHERE nullif(k, 'AB') IS NULL ORDER BY rowid",
		"SELECT k FROM g WHERE nullif(k, 'AB') > 'a' ORDER BY rowid", "SELECT count(*) FROM g WHERE nullif(k, 'FIVE') IS NOT NULL AND k > 'a'", "PRAGMA integrity_check",
	})
}
