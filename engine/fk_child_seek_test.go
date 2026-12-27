package engine

import (
	"fmt"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// TestAParentRowFindsItsChildrenWithoutReadingTheTable: deleting a row other
// tables point to, or moving its key, costs the same among 1,000 child rows and
// among 20,000, over rows the session wrote and over rows a merge put in the
// file. Each used to read every row of every child table, once per parent row.
func TestAParentRowFindsItsChildrenWithoutReadingTheTable(t *testing.T) {
	// Reading a child row whole allocates: each has an INTEGER PRIMARY KEY, or a
	// VIRTUAL column, to fill in.
	for _, tbl := range []struct{ name, parent, child, index, key, row string }{
		{"indexed", `k INTEGER PRIMARY KEY`, `CREATE TABLE child(id INTEGER PRIMARY KEY, k INT REFERENCES parent(k) %s)`, `k`, `%[1]s`, `%[1]s, %[1]s`},
		{"no index", `k INTEGER PRIMARY KEY`, `CREATE TABLE child(id INTEGER PRIMARY KEY, k INT REFERENCES parent(k) %s)`, ``, `%[1]s`, `%[1]s, %[1]s`},
		{"the child's rowid", `k INTEGER PRIMARY KEY`, `CREATE TABLE child(k INTEGER PRIMARY KEY REFERENCES parent(k) %s, x)`, ``, `%[1]s`, `%[1]s, 0`},
		{"without rowid", `k INT UNIQUE`, `CREATE TABLE child(k INT REFERENCES parent(k) %s, n INT, v AS (n), PRIMARY KEY(k, n)) WITHOUT ROWID`, ``, `%[1]s`, `%[1]s, 1`},
		{"two columns", `one INT, k INT, UNIQUE(one, k)`, `CREATE TABLE child(id INTEGER PRIMARY KEY, one INT, k INT, FOREIGN KEY(one, k) REFERENCES parent(one, k) %s)`, `one, k`, `1, %[1]s`, `%[1]s, 1, %[1]s`},
		{"nocase text", `k TEXT COLLATE NOCASE UNIQUE`, `CREATE TABLE child(id INTEGER PRIMARY KEY, k TEXT REFERENCES parent(k) %s)`, ``, `'Key' || %[1]s`, `%[1]s, 'kEY' || %[1]s`},
	} {
		for _, f := range []struct{ name, action, write string }{
			{"DELETE", ``, `DELETE FROM parent WHERE rowid = %d`},
			{"DELETE CASCADE", `ON DELETE CASCADE`, `DELETE FROM parent WHERE rowid = %d`},
			{"UPDATE CASCADE", `ON UPDATE CASCADE`, `UPDATE parent SET k = k || '000000' WHERE rowid = %d`},
			{"REPLACE", `ON DELETE CASCADE`, `INSERT OR REPLACE INTO parent SELECT * FROM parent WHERE rowid = %d`},
		} {
			for _, merged := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/merged=%v", tbl.name, f.name, merged), func(t *testing.T) {
					cost := func(rows int) uint64 {
						path := filepath.Join(t.TempDir(), "k.musq")
						db, err := Create(path)
						if err != nil {
							t.Fatal(err)
						}
						defer func() { db.Discard() }()
						run := func(s string) {
							t.Helper()
							if err := db.Exec(s); err != nil {
								t.Fatalf("%s: %v", s, err)
							}
						}
						run(`CREATE TABLE parent(` + tbl.parent + `)`)
						run(fmt.Sprintf(tbl.child, f.action))
						if tbl.index != "" {
							run(`CREATE INDEX child_key ON child(` + tbl.index + `)`)
						}
						each := fmt.Sprintf(`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d) `, rows)
						run(each + `INSERT INTO parent SELECT ` + fmt.Sprintf(tbl.key, `i`) + ` FROM c`)
						if f.action == "" {
							// The rows deleted are ones nothing points to.
							each += `INSERT INTO child SELECT ` + fmt.Sprintf(tbl.row, `i`) + ` FROM c WHERE i > 100`
						} else {
							each += `INSERT INTO child SELECT ` + fmt.Sprintf(tbl.row, `i`) + ` FROM c`
						}
						run(each)
						if merged {
							db = reopenMerged(t, db, path, "child")
						}
						db.SetForeignKeys(true)
						run(`BEGIN`)
						defer run(`ROLLBACK`)
						for i := 1; i <= 5; i++ {
							run(fmt.Sprintf(f.write, i))
						}
						// The cheapest of three rounds: an index the session builds once,
						// for the writes that follow, is not a cost of each row.
						least := uint64(math.MaxUint64)
						for first := 11; first <= 51; first += 20 {
							var before, after runtime.MemStats
							runtime.ReadMemStats(&before)
							for i := first; i < first+20; i++ {
								run(fmt.Sprintf(f.write, i))
							}
							runtime.ReadMemStats(&after)
							least = min(least, (after.Mallocs-before.Mallocs)/20)
						}
						return least
					}
					if few, many := cost(1000), cost(20000); many > few+few/2+100 {
						t.Errorf("a parent row allocates %d times among 1,000 child rows, %d among 20,000", few, many)
					}
				})
			}
		}
	}
}

// TestFKChildSeekFindsWhatTheWalkFinds asks for the children of every parent
// value, a key of each type against a child of each type, and compares them with
// a walk of the whole child: over rows the session wrote, rows a merge put in the
// file, both at once, rows older than the key column, and a column of one kind
// of value.
func TestFKChildSeekFindsWhatTheWalkFinds(t *testing.T) {
	types := []string{"", "INTEGER", "TEXT", "REAL", "NUMERIC", "TEXT COLLATE NOCASE", "TEXT COLLATE RTRIM", "INTEGER PRIMARY KEY"}
	vals := []string{"5", "'5'", "'05'", "5.0", "5.5", "'5.5'", "'abc'", "'ABC'", "'abc '", "x'35'", "x'616263'", "7", "'5.0'", "-1", "9007199254740993", "9007199254740992.0"}
	seeks, walks := 0, 0
	for _, pt := range types {
		for _, ct := range types {
			for _, state := range []string{"written", "merged", "both", "short", "merged integers", "merged text"} {
				path := filepath.Join(t.TempDir(), "k.musq")
				db, err := Create(path)
				if err != nil {
					t.Fatal(err)
				}
				run := func(s string) {
					t.Helper()
					if err := db.Exec(s); err != nil {
						t.Fatalf("%s: %v", s, err)
					}
				}
				fill := func(from int) {
					for i, v := range vals {
						if state == "merged integers" && strings.ContainsAny(v, "'.") || state == "merged text" && v[0] != '\'' {
							continue
						}
						if strings.Contains(ct, "PRIMARY") {
							if v = []string{"5", "7", "-1", "'8'", "9007199254740993"}[i%5]; from > 0 || i > 4 {
								continue
							}
						}
						run(fmt.Sprintf("INSERT INTO c(n, k) VALUES(%d, %s)", from+i, v))
					}
				}
				run("CREATE TABLE p(k " + strings.Replace(pt+" UNIQUE", "PRIMARY KEY UNIQUE", "PRIMARY KEY", 1) + ")")
				if state == "short" {
					if strings.Contains(ct, "PRIMARY") {
						db.Discard()
						continue
					}
					run("CREATE TABLE c(n)")
					run("INSERT INTO c VALUES(100), (101)")
					run("ALTER TABLE c ADD COLUMN k " + ct + " DEFAULT 5 REFERENCES p(k)")
				} else {
					run("CREATE TABLE c(n, k " + ct + " REFERENCES p(k))")
				}
				fill(0)
				if strings.HasPrefix(state, "merged") || state == "both" {
					db = reopenMerged(t, db, path, "c")
				}
				if state == "both" {
					fill(20)
					run("DELETE FROM c WHERE n IN (1, 3, 21)")
				}
				for _, v := range vals {
					if !strings.Contains(pt, "PRIMARY") || v == "5" || v == "7" || v == "-1" || v == "9007199254740993" {
						run("INSERT OR IGNORE INTO p VALUES(" + v + ")")
					}
				}
				parent, child := db.findTableMeta("p"), db.findTableMeta("c")
				for _, tbl := range []*tableMeta{parent, child} {
					if err := db.ensureTableLoaded(tbl); err != nil {
						t.Fatal(err)
					}
				}
				fk := db.fkOf(child)[0]
				aff := fk.affs[0]
				if aff == affReal {
					aff = affNumeric
				}
				for rid, stored := range parent.rows.all() {
					key := normalizeRow("p", parent.cols, parent.ipkIndex, rid, stored)
					want := map[uint64]bool{}
					for rid, stored := range child.rows.all() {
						v := normalizeRow("c", child.cols, child.ipkIndex, rid, stored)[fk.childIdx[0]]
						if v.Typ != Null && compareValuesCollatedEnc(applyAffinityToValue(v, aff), key[0], fk.colls[0], db.encoding()) == 0 {
							want[rid] = true
						}
					}
					if _, ok := db.fkChildCandidates(fk, key); ok {
						seeks++
					} else {
						walks++
					}
					got, err := db.fkChildRowsMatching(fk, key)
					if err != nil {
						t.Fatal(err)
					}
					if len(got) != len(want) || slices.ContainsFunc(got, func(rid uint64) bool { return !want[rid] }) {
						t.Errorf("parent %q %s, child %q, %s: seek finds %v, the walk %v", pt, valueToText(key[0]), ct, state, got, want)
					}
				}
				db.Discard()
			}
		}
	}
	if seeks == 0 || walks == 0 {
		t.Errorf("%d keys by seek, %d by walk: one of the two is untested", seeks, walks)
	}
}

// reopenMerged is db opened again with every row in the file's segments.
func reopenMerged(t *testing.T, db *Session, path, table string) *Session {
	t.Helper()
	if err := db.Exec(`VACUUM`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	child := db.findTableMeta(table)
	if err := db.ensureTableLoaded(child); err != nil {
		t.Fatal(err)
	}
	if child.rows.seg == nil {
		t.Fatalf("the rows of %s are not read from the file", table)
	}
	return db
}
