package engine

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"testing"
)

// TestWriteSeekWithoutRowidMatchesWalk: an UPDATE or DELETE that seeks a
// WITHOUT ROWID table by a column equality returns the rows a whole walk does,
// in the same order, and leaves the same table, over random writes with and
// without a log behind them.
func TestWriteSeekWithoutRowidMatchesWalk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.musq")
	schema := []string{
		`CREATE TABLE s(co INT, loc INT, p INT, q INT NOT NULL, PRIMARY KEY(co, loc, p)) WITHOUT ROWID`,
		`CREATE TABLE d(k INTEGER PRIMARY KEY DESC, g INT, v) WITHOUT ROWID`,
		`CREATE TABLE n(k TEXT COLLATE NOCASE PRIMARY KEY, g INT, r REAL) WITHOUT ROWID`,
	}
	for i := range 400 {
		j := (i * 167) % 400 // written out of key order
		schema = append(schema,
			fmt.Sprintf(`INSERT INTO s VALUES(%d, %d, %d, %d)`, 1+j%2, j%3, j, j),
			fmt.Sprintf(`INSERT INTO d VALUES(%d, %d, 'v%d')`, j, j%7, j),
			fmt.Sprintf(`INSERT INTO n VALUES('Key%d', %d, %d)`, j, j%5, j%9))
	}
	buildDB(t, path, schema...)
	execDB(t, path, `VACUUM`)
	execDB(t, path, `INSERT INTO s VALUES(1, 0, 9001, 5)`, `INSERT INTO d VALUES(-4, 3, 'log')`, `DELETE FROM d WHERE k = 10`)

	db := func() *Session {
		n, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { n.Discard() })
		return n
	}
	seek, walk := db(), db()
	run := func(n *Session, off bool, q string) [][]Value {
		writeIndexSeekOffForTest = off
		defer func() { writeIndexSeekOffForTest = false }()
		_, ret, err := n.ExecReturningArgs(q, nil)
		out := copyRows(ret)
		if err != nil {
			out = append(out, []Value{{Typ: Text, S: []byte(err.Error())}})
		}
		return out
	}
	rng := rand.New(rand.NewPCG(7, 11))
	served := writeIndexSeeksServed.Load()
	for i := range 600 {
		g, k := rng.IntN(7), rng.IntN(420)
		q := []string{
			fmt.Sprintf(`UPDATE s SET q = q - 1 WHERE co = %d AND loc = %d AND p = %d RETURNING p, q`, 1+k%2, k%3, k),
			fmt.Sprintf(`UPDATE s SET q = q + 3 WHERE loc = %d AND co = 1 RETURNING co, loc, p, q`, g),
			fmt.Sprintf(`UPDATE OR REPLACE d SET k = k + 1 WHERE g = %d RETURNING k, g, v`, g),
			fmt.Sprintf(`UPDATE OR IGNORE d SET k = k - 1, g = %d WHERE g IN (%d, 2) RETURNING k, g`, k%7, g),
			fmt.Sprintf(`UPDATE d SET k = k + 1 WHERE g = %d RETURNING k`, g),
			fmt.Sprintf(`DELETE FROM d WHERE g = %d AND k > %d RETURNING k, v`, g, k),
			fmt.Sprintf(`INSERT OR REPLACE INTO d VALUES(%d, %d, 'n%d') RETURNING k`, k, g, i),
			fmt.Sprintf(`UPDATE n SET g = %d WHERE k = 'kEY%d' RETURNING k, g, r`, g, k),
			fmt.Sprintf(`UPDATE n SET r = r + 1 WHERE r = %d RETURNING k, r`, g),
			fmt.Sprintf(`DELETE FROM n WHERE g = '%d' AND k < 'key%d' RETURNING k`, g, k%40),
			fmt.Sprintf(`UPDATE s SET q = 1 WHERE p = %d AND abs(q - %d - 9223372036854775807 - 1) > 0 RETURNING p`, k, k),
		}[rng.IntN(11)]
		want, got := run(walk, true, q+" -- walk"), run(seek, false, q)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("write %d, %s\n got %v\nwant %v", i, q, got, want)
		}
	}
	if writeIndexSeeksServed.Load()-served < 100 {
		t.Fatal("the writes did not seek")
	}
	for _, q := range []string{`SELECT * FROM s ORDER BY co, loc, p`, `SELECT * FROM d ORDER BY k`, `SELECT * FROM n ORDER BY k`} {
		_, want, err := walk.Query(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, got, err := seek.Query(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(copyRows(got), copyRows(want)) {
			t.Fatalf("%s: the tables differ after the same writes", q)
		}
	}
}
