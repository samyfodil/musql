package compat

import (
	"database/sql"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestInListWithRowsInTheLog: "col IN (list)" over a WITHOUT ROWID table whose
// newest rows are in the log -- changed, removed, removed and put again, new --
// against C, on random rows and lists, by a whole index and by a partial one.
func TestInListWithRowsInTheLog(t *testing.T) {
	for seed := range int64(6) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewSource(seed))
			pureDB, mattnDB, _, _ := openPair(t, "inlistlog")
			pureDB.SetMaxOpenConns(1)
			mattnDB.SetMaxOpenConns(1)
			both := func(q string) { t.Helper(); execBoth(t, pureDB, mattnDB, "write", q) }
			src := func() string {
				if r.Intn(4) == 0 {
					return "NULL"
				}
				return fmt.Sprint(r.Intn(60))
			}
			name := func() string {
				if r.Intn(6) == 0 {
					return "NULL"
				}
				return fmt.Sprintf("'%c%d'", "abAB"[r.Intn(4)], r.Intn(12))
			}
			row := func(a, b int) string {
				return fmt.Sprintf("(%d, %d, %d, %s, %s, %d)", a, b, 1+r.Intn(20)/19, src(), name(), r.Intn(100))
			}
			both(`CREATE TABLE d(id INTEGER PRIMARY KEY, kind TEXT)`)
			both(`CREATE TABLE w(a INTEGER NOT NULL, b INTEGER NOT NULL, co INTEGER NOT NULL, src INTEGER, s TEXT COLLATE NOCASE, v INTEGER, PRIMARY KEY(a, b)) STRICT, WITHOUT ROWID`)
			both([]string{
				`CREATE INDEX w1 ON w(src, b) WHERE src IS NOT NULL`,
				`CREATE INDEX w1 ON w(co, src, b)`,
				`CREATE INDEX w1 ON w(src DESC, b)`,
			}[seed%3])
			both([]string{`CREATE INDEX w2 ON w(s)`, `CREATE INDEX w2 ON w(s, v) WHERE s IS NOT NULL`}[seed%2])
			both(`CREATE VIEW wd AS SELECT w.*, d.kind FROM w JOIN d ON d.id = w.a`)
			var rows []string
			for i := range 1200 {
				rows = append(rows, row(i/4, i%4))
			}
			both(`INSERT INTO w VALUES ` + strings.Join(rows, ", "))
			// It merges the rows. C's moves last_insert_rowid(), which execBoth
			// compares, so d is filled after it.
			for _, db := range []*sql.DB{pureDB, mattnDB} {
				if _, err := db.Exec(`VACUUM`); err != nil {
					t.Fatal(err)
				}
			}
			both(`WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM c WHERE i < 330) INSERT INTO d SELECT i, 'k' || (i % 3) FROM c WHERE i % 7`)

			list := func(one func() string) string {
				vals := make([]string, 1+r.Intn(1<<r.Intn(7)))
				for i := range vals {
					vals[i] = one()
				}
				return strings.Join(append(vals, vals[0]), ", ")
			}
			for round := range 5 {
				for q := range 10 {
					in := `src IN (` + list(src) + `)`
					if q%3 == 2 {
						in = `s IN (` + list(name) + `)`
					}
					for _, sel := range []string{
						`SELECT a, b, src, s FROM w WHERE co = 1 AND %s`,
						`SELECT * FROM w WHERE %s ORDER BY src, b, a`,
						`SELECT a, b, src FROM w WHERE %s ORDER BY src DESC, b DESC, a DESC LIMIT 7`,
						`SELECT a, b, s FROM w WHERE %s ORDER BY a DESC, b DESC LIMIT 5 OFFSET 2`,
						`SELECT count(*), sum(v), min(s) FROM w WHERE %s`,
						`SELECT src, count(*) FROM w WHERE %s GROUP BY src`,
						`SELECT a, b, kind FROM wd WHERE co = 1 AND %s ORDER BY a, b`,
						`SELECT w.a, w.b, d.kind FROM w LEFT JOIN d ON d.id = w.a WHERE %s ORDER BY w.a, w.b`,
						`SELECT d.id, w.b, w.src FROM d LEFT JOIN w ON w.a = d.id AND w.%s WHERE d.id < 90 ORDER BY 1, 2`,
					} {
						queryBoth(t, pureDB, mattnDB, fmt.Sprintf("round %d", round), fmt.Sprintf(sel, in))
					}
				}
				queryBoth(t, pureDB, mattnDB, "count", `SELECT count(*) FROM w`)
				a := r.Intn(280)
				both(fmt.Sprintf(`UPDATE w SET src = %s, v = v + 1 WHERE a BETWEEN %d AND %d`, src(), a, a+r.Intn(12)))
				both(fmt.Sprintf(`UPDATE w SET s = %s WHERE src = %d`, name(), r.Intn(60)))
				a = r.Intn(280)
				both(fmt.Sprintf(`DELETE FROM w WHERE a BETWEEN %d AND %d`, a, a+5))
				both(`INSERT INTO w VALUES ` + row(a, 0) + `, ` + row(a+2, 3) + `, ` + row(400+round, 1))
			}
		})
	}
}
