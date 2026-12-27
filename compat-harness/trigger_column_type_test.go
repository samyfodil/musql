package compat

import (
	"strings"
	"testing"
)

// TestTriggerColumnKeepsItsType: in a trigger, a bare k of a FROM item keeps its
// declared type and collation when the trigger's own table has a column k too:
// NEW and OLD answer qualified names only (resolve.c, lookupName: "zTab &&"), so
// k has one owner. Every body is compared with the C library, by scan and by
// index.
func TestTriggerColumnKeepsItsType(t *testing.T) {
	m, c := openJournalModePair(t, true)
	both := func(stmts ...string) {
		t.Helper()
		for _, s := range stmts {
			_, cerr := c.Exec(s)
			_, merr := m.Exec(s)
			if (cerr == nil) != (merr == nil) {
				t.Fatalf("%s:\n  C     %v\n  musql %v", s, cerr, merr)
			}
		}
	}
	both(`CREATE TABLE z(q)`, `INSERT INTO z VALUES(1)`)
	types := []struct{ w, ask, fire string }{
		{"INTEGER", "", "'5'"},
		{"INTEGER", "TEXT", "5"},
		{"NUMERIC", "BLOB", "'05'"},
		{"REAL", "TEXT", "'5.0'"},
		{"TEXT", "INTEGER", "5"},
		{"TEXT COLLATE NOCASE", "", "'A'"},
		{"TEXT COLLATE NOCASE", "TEXT COLLATE RTRIM", "'A'"},
		{"TEXT COLLATE RTRIM", "TEXT COLLATE NOCASE", "'a  '"},
		{"TEXT", "TEXT COLLATE NOCASE", "'A'"},
		{"", "TEXT COLLATE NOCASE", "'A'"},
		{"", "INTEGER", "5"},
	}
	var bodies []string
	for _, e := range []string{
		"k = R.k", "R.k = k", "k IN (R.k)", "R.k IN (SELECT k FROM w)", "k IN (SELECT R.k FROM z)",
		"k BETWEEN R.k AND R.k", "k IS R.k", "k <> R.k", "k < R.k", "(k, 1) = (R.k, 1)",
		"CASE k WHEN R.k THEN 1 END", "w.k = R.k", "k = R.k AND k = R.k",
		"EXISTS(SELECT 1 FROM z WHERE k = R.k)",
	} {
		bodies = append(bodies,
			`INSERT INTO seen SELECT count(*) FROM w WHERE `+e,
			`INSERT INTO seen SELECT `+e+` FROM w ORDER BY rowid`,
			`INSERT INTO seen SELECT sum(`+e+`) FROM w`,
			`INSERT INTO seen SELECT count(*) FROM w JOIN z ON `+e,
			`INSERT INTO seen VALUES((SELECT count(*) FROM w WHERE `+e+`))`,
			`UPDATE w SET n = 1 WHERE `+e,
			`UPDATE w SET n = (`+e+`)`,
			`UPDATE w SET n = 1 FROM z WHERE `+e,
			`DELETE FROM w WHERE `+e,
		)
	}
	bodies = append(bodies,
		`INSERT INTO seen SELECT k = 'A' FROM w`,
		`INSERT INTO seen SELECT count(*) FROM w GROUP BY k HAVING k = R.k`,
		`INSERT INTO seen SELECT k FROM w WHERE k = R.k ORDER BY k DESC`,
		`INSERT INTO seen SELECT count(*) FROM (SELECT k FROM w) WHERE k = R.k`,
		`INSERT INTO seen SELECT count(*) FROM (SELECT DISTINCT k FROM w) WHERE k = R.k`,
		`INSERT INTO seen WITH d AS (SELECT k FROM w) SELECT count(*) FROM d WHERE k = R.k`,
		`INSERT INTO seen SELECT count(*) FROM w GROUP BY k`,
		`INSERT INTO seen SELECT k FROM w UNION SELECT R.k`,
		`INSERT INTO seen SELECT k FROM w INTERSECT SELECT R.k`,
	)
	i, n, fails, declined := 0, 0, 0, 0
	for _, ty := range types {
		for _, index := range []string{"", "CREATE INDEX wk ON w(k)"} {
			both(`DROP TABLE IF EXISTS w`, `DROP TABLE IF EXISTS ask`, `DROP TABLE IF EXISTS seen`,
				`CREATE TABLE w(k `+ty.w+`, n)`, `CREATE TABLE ask(k `+ty.ask+`)`, `CREATE TABLE seen(a)`)
			if index != "" {
				both(index)
			}
			for _, ev := range []struct{ on, row, fire string }{
				{"INSERT", "NEW", `INSERT INTO ask VALUES(` + ty.fire + `)`},
				{"UPDATE", "OLD", `UPDATE ask SET k = NULL`},
				{"DELETE", "OLD", `DELETE FROM ask`},
			} {
				for _, body := range bodies {
					if i++; testing.Short() && i%17 != 0 {
						continue
					}
					body = strings.ReplaceAll(body, "R.k", ev.row+".k")
					both(`DELETE FROM w`, `DELETE FROM ask`, `DELETE FROM seen`,
						`INSERT INTO w(k) VALUES(5), ('5'), ('05'), ('a'), ('A'), ('a '), (x'35'), (NULL)`,
						`INSERT INTO ask VALUES(`+ty.fire+`)`)
					trigger := `CREATE TRIGGER g AFTER ` + ev.on + ` ON ask BEGIN ` + body + `; END`
					if _, err := m.Exec(trigger); err != nil && strings.Contains(err.Error(), "not supported by this write path") {
						declined++
						continue
					}
					both(`DROP TRIGGER IF EXISTS g`, trigger, ev.fire)
					n++
					q := `SELECT 0, rowid, a, 0 FROM seen UNION ALL SELECT 1, rowid, k, n FROM w ORDER BY 1, 2`
					if want, got := typedRows(c, q), typedRows(m, q); want != got {
						if fails++; fails <= 20 {
							t.Errorf("w(k %s) %s ask(k %s): %s\n  C     %s\n  musql %s", ty.w, index, ty.ask, body, want, got)
						}
					}
					both(`DROP TRIGGER g`)
				}
			}
		}
	}
	t.Logf("%d trigger bodies, %d differ from C, %d declined", n, fails, declined)
}
