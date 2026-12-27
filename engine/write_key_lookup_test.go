package engine

import (
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
)

// keyLookupTables are the ways a table keeps its key: over the rowid or not,
// of one column or two, of text under a collation, or as an index of its own.
var keyLookupTables = []struct{ name, create, key, of string }{
	{"without rowid", `CREATE TABLE paper(id INTEGER PRIMARY KEY, state TEXT) WITHOUT ROWID`, `%[1]s`, `id = %[1]s`},
	{"rowid, unique column", `CREATE TABLE paper(id INT UNIQUE, state TEXT)`, `%[1]s`, `id = %[1]s`},
	{"two columns", `CREATE TABLE paper(id INT, part INT, state TEXT, PRIMARY KEY(id, part)) WITHOUT ROWID`, `%[1]s, 1`, `id = %[1]s AND part = 1`},
	{"nocase text", `CREATE TABLE paper(id TEXT COLLATE NOCASE PRIMARY KEY, state TEXT) WITHOUT ROWID`, `'Key' || %[1]s`, `id = 'kEY' || %[1]s`},
}

// TestAWriteFindsARowByKeyWithoutReadingTheTable: a statement of a write
// transaction that reads another table by its whole key costs the same among
// 1,000 rows and among 20,000, in a trigger or in its own subquery, over rows
// the session wrote and over rows a merge put in the file. Each used to index
// the key's column again, one allocation for every row of the table.
func TestAWriteFindsARowByKeyWithoutReadingTheTable(t *testing.T) {
	for _, tbl := range keyLookupTables {
		state := func(id string) string {
			return `(SELECT state FROM paper WHERE ` + fmt.Sprintf(tbl.of, id) + `)`
		}
		for _, f := range []struct {
			name, trigger, write string
			// copies is a statement that reads the rows as they stood when it
			// began: it copies the map of the rows written since the merge.
			copies bool
		}{
			{"trigger WHEN", `BEFORE INSERT ON line WHEN ` + state(`NEW.paper`) + ` = 'sealed' BEGIN SELECT RAISE(ABORT, 'SEALED'); END`, `INSERT INTO line VALUES(%[1]d, %[2]d)`, false},
			{"trigger body SELECT", `AFTER INSERT ON line BEGIN SELECT RAISE(ABORT, 'SEALED') WHERE ` + state(`NEW.paper`) + ` = 'sealed'; END`, `INSERT INTO line VALUES(%[1]d, %[2]d)`, false},
			{"trigger body UPDATE", `AFTER INSERT ON line BEGIN UPDATE note SET n = n + 1 WHERE ` + state(`NEW.paper`) + ` = 'sealed'; END`, `INSERT INTO line VALUES(%[1]d, %[2]d)`, true},
			{"INSERT SELECT", ``, `INSERT INTO line SELECT %[1]d, %[2]d WHERE ` + state(`%[1]d`) + ` = 'draft'`, true},
			{"UPDATE WHERE", ``, `UPDATE note SET n = n + 1 WHERE ` + state(`%[1]d`) + ` = 'draft'`, true},
			{"DELETE WHERE", ``, `DELETE FROM note WHERE ` + state(`%[1]d`) + ` = 'sealed'`, true},
		} {
			for _, merged := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/merged=%v", tbl.name, f.name, merged), func(t *testing.T) {
					cost := func(rows int) (allocs, bytes uint64) {
						db, err := Create(filepath.Join(t.TempDir(), "k.musq"))
						if err != nil {
							t.Fatal(err)
						}
						defer db.Discard()
						run := func(s string) {
							t.Helper()
							if err := db.Exec(s); err != nil {
								t.Fatalf("%s: %v", s, err)
							}
						}
						run(tbl.create)
						run(`CREATE TABLE line(paper INT, n INT)`)
						run(`CREATE TABLE note(n INT)`)
						run(`INSERT INTO note VALUES(1)`)
						run(fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d) INSERT INTO paper SELECT %s, 'sealed' FROM c`, rows, fmt.Sprintf(tbl.key, `i`)))
						if f.trigger != "" {
							run(`CREATE TRIGGER g ` + f.trigger)
						}
						next := rows
						paper := func(writes int) {
							next++
							run(`BEGIN IMMEDIATE`)
							run(fmt.Sprintf(`INSERT INTO paper VALUES(%s, 'draft')`, fmt.Sprintf(tbl.key, fmt.Sprint(next))))
							for n := range writes {
								run(fmt.Sprintf(f.write, next, n))
							}
							run(`COMMIT`)
						}
						if merged {
							// Enough seeks beside the file's rows that the store
							// starts an index of its own (prefersEqIndex).
							run(`VACUUM`)
							run(`BEGIN IMMEDIATE`)
							for range 100 {
								next++
								run(fmt.Sprintf(`INSERT INTO paper VALUES(%s, 'draft')`, fmt.Sprintf(tbl.key, fmt.Sprint(next))))
							}
							for i := range 250 {
								if _, _, err := db.Query(`SELECT `+state(fmt.Sprint(next-i%100)), nil); err != nil {
									t.Fatal(err)
								}
							}
							run(`COMMIT`)
						}
						paper(5)
						paper(5)
						var before, after runtime.MemStats
						runtime.ReadMemStats(&before)
						for range 10 {
							paper(5)
						}
						runtime.ReadMemStats(&after)
						return (after.Mallocs - before.Mallocs) / 10, (after.TotalAlloc - before.TotalAlloc) / 10
					}
					allocs, bytes := cost(1000)
					allocsBig, bytesBig := cost(20000)
					if allocsBig > allocs+allocs/2+500 {
						t.Errorf("a transaction allocates %d times among 1,000 rows, %d among 20,000", allocs, allocsBig)
					}
					if !f.copies && bytesBig > bytes+bytes/2+100_000 {
						t.Errorf("a transaction allocates %d bytes among 1,000 rows, %d among 20,000", bytes, bytesBig)
					}
				})
			}
		}
	}
}
