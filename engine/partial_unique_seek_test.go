package engine

import (
	"fmt"
	"math"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestPartialUniqueSeekFindsWhatAScanDoes: the rows a key of a partial or
// expression index conflicts with are the same by its plain columns in the
// segments, in the index of its computed entries, and read from the whole table:
// over merged files and a log, rows from before a column was added, and rows the
// transaction wrote, replaced, deleted and rolled back.
func TestPartialUniqueSeekFindsWhatAScanDoes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.musq")
	buildDB(t, path,
		`CREATE TABLE a(id INTEGER PRIMARY KEY, x, y TEXT COLLATE NOCASE, z REAL, n INT, v INT AS (n * 2), s TEXT AS (x || 'g') STORED)`,
		`CREATE UNIQUE INDEX ax ON a(x) WHERE x IS NOT NULL`, `CREATE UNIQUE INDEX axy ON a(x, y) WHERE n > 0 AND z = 1`,
		`CREATE UNIQUE INDEX ay ON a(y) WHERE x > 5`, `CREATE UNIQUE INDEX az ON a(z, n) WHERE id % 2`, `CREATE UNIQUE INDEX ai ON a(id, z) WHERE n`,
		`CREATE UNIQUE INDEX ae ON a(n + id)`, `CREATE UNIQUE INDEX al ON a(z, lower(x)) WHERE n <> 4`, `CREATE UNIQUE INDEX av ON a(v, x) WHERE v > 2`,
		`CREATE UNIQUE INDEX ar ON a(s COLLATE RTRIM, abs(n) DESC)`,
		`CREATE TABLE w(p INT, q TEXT, r INT, PRIMARY KEY(p, q)) WITHOUT ROWID`, `CREATE UNIQUE INDEX wq ON w(q) WHERE r > 3`, `CREATE UNIQUE INDEX wr ON w(r, p + 1) WHERE r IS NOT NULL`)
	r := rand.New(rand.NewPCG(7, 5))
	v := func() string { return uniqSeekValue(r) }
	or := func() string { return []string{"IGNORE", "REPLACE"}[r.IntN(2)] }
	write := func(n *Session, count int) {
		for range count {
			q := []string{
				fmt.Sprintf(`INSERT OR %s INTO a(x, y, z, n) VALUES(%s, %s, %d, %d)`, or(), v(), v(), r.IntN(400), r.IntN(9)),
				fmt.Sprintf(`INSERT OR %s INTO a(x, y, z, n) VALUES(%s, %s, 1, %d)`, or(), v(), v(), r.IntN(400)),
				fmt.Sprintf(`INSERT OR %s INTO w VALUES(%d, coalesce(%s, ''), nullif(%d, 0))`, or(), r.IntN(90), v(), r.IntN(9)),
				fmt.Sprintf(`INSERT OR %s INTO w VALUES(%d, coalesce(%s, ''), %d)`, or(), r.IntN(90), v(), r.IntN(400)),
				fmt.Sprintf(`UPDATE OR %s a SET x = %s, n = n + 1 WHERE id = %d`, or(), v(), r.IntN(900)),
				fmt.Sprintf(`DELETE FROM a WHERE id = %d`, r.IntN(900)),
				fmt.Sprintf(`DELETE FROM w WHERE p = %d`, r.IntN(400)),
			}[r.IntN(7)]
			if err := n.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	asked, sought, found := map[string]int{}, map[string]int{}, map[string]int{}
	for round := range 6 {
		n, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		for step := range 6 {
			at := fmt.Sprintf("round %d, step %d", round, step)
			for _, q := range [][]string{nil, {`SAVEPOINT s`}, {`SAVEPOINT s`}, {`ROLLBACK TO s`}, {`ROLLBACK TO s`}, {`RELEASE s`}}[r.IntN(6)] {
				if err := n.Exec(q); err != nil && err.Error() != "engine: no such savepoint: s" {
					t.Fatalf("%s: %v", q, err)
				}
				conflictIndexes(t, n, at+", "+q)
			}
			write(n, []int{12, 400}[boolInt(round == 0)])
			conflictIndexes(t, n, at)
			partialSeeksAgree(t, n, r, at, asked, sought, found)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		switch round {
		case 0, 4:
			execDB(t, path, `VACUUM`)
		case 2:
			execDB(t, path, `ALTER TABLE a ADD COLUMN d INT DEFAULT 7`, `CREATE UNIQUE INDEX ad ON a(d, x) WHERE d = 7`)
		}
	}
	for name := range asked {
		t.Logf("%s: %d of %d keys sought, %d rows found", name, sought[name], asked[name], found[name])
	}
	for name, by := range map[string]string{"ax": "x", "axy": "x", "az": "n", "al": "z", "av": "x", "ad": "d", "wq": "q", "wr": "r",
		"ay": "", "ar": "", "ae": ""} { // of these three no key column can be sought: under a collation, or none at all
		if found[name] < 15 || by != "" && sought[name] < 100 {
			t.Errorf("%s: %d keys sought by %s, %d rows found: the test shows little", name, sought[name], by, found[name])
		}
	}
	if sought["ae"]+sought["ar"] != 0 {
		t.Errorf("%d keys were sought that no column index has", sought["ae"]+sought["ar"])
	}
}

// partialSeeksAgree asks each partial and expression UNIQUE index of n which rows
// a row like a stored one conflicts with.
func partialSeeksAgree(t *testing.T, n *Session, r *rand.Rand, at string, asked, sought, found map[string]int) {
	t.Helper()
	for _, idx := range n.indexes {
		if !idx.unique || !idx.exprOrPartial {
			continue
		}
		tbl := n.tableNamed(idx.table)
		if err := n.ensureTableLoaded(tbl); err != nil {
			t.Fatal(err)
		}
		entry := uniqEntryFunc(tbl, idx)
		entries := map[uint64][]Value{}
		var in []uint64
		for rid, vals := range tbl.rows.all() {
			key, ok, err := entry(rid, vals)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				entries[rid], in = key, append(in, rid)
			}
		}
		slices.Sort(in)
		held := tbl.rows.uqIdx
		var computed []*rsUniqIndex
		for range 25 {
			rid := in[r.IntN(len(in))]
			vals, _ := tbl.rows.get(rid)
			vals = slices.Clone(padStoredRow(tbl.cols, vals))
			for _, c := range idx.colIdx { // now and then another row's value, or the same as a REAL
				if other, _ := tbl.rows.get(in[r.IntN(len(in))]); r.IntN(8) == 0 && c != tbl.ipkIndex {
					vals[c] = padStoredRow(tbl.cols, other)[c]
				} else if vals[c].Typ == Int && r.IntN(8) == 0 {
					vals[c] = Value{Typ: Float, F: float64(vals[c].I)}
				}
			}
			from := rid + uint64(r.IntN(2))*2_000_000 // the row itself, or a new one like it
			key, ok, _ := entry(from, vals)
			if !ok {
				continue
			}
			var want []uint64
			for _, o := range in {
				same := o != from
				for i := range key {
					same = same && compareValuesCollatedEnc(entries[o][i], key[i], effectiveCollation(idx.keys[i].collation), UTF8) == 0
				}
				if same {
					want = append(want, o)
				}
			}
			asked[idx.name]++
			found[idx.name] += len(want)
			for how, work := range map[string]int{"the computed index": math.MaxInt / 2, "the seek": math.MinInt / 2} {
				tbl.rows.uqIdx, tbl.rows.uqWork = nil, work
				if work > 0 {
					tbl.rows.uqIdx = computed
				}
				hits, err := exprIndexConflicts(n.DB, tbl, idx, from, vals)
				if err != nil {
					t.Fatal(err)
				}
				var got []uint64
				for _, h := range hits {
					got = append(got, h.rowid)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("%s, %s, key %v: %s finds %v, a scan %v", at, idx.name, key, how, got, want)
				}
				if work > 0 {
					computed = tbl.rows.uqIdx
				} else if len(tbl.rows.uqIdx) == 0 {
					sought[idx.name]++
				}
			}
		}
		tbl.rows.uqIdx, tbl.rows.uqWork = held, 0
	}
}

// TestPartialUniqueIndexIsNotReadWhole: one-row writes find their conflicts by
// the plain columns of a partial index, and an expression's entries are computed
// once for the session; an UPDATE that touches none of an index's columns, in its
// key or its WHERE, asks it nothing.
func TestPartialUniqueIndexIsNotReadWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.musq")
	fill := ` WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 24000) SELECT i, i, 1, 'x' || i, i FROM c`
	buildDB(t, path, `CREATE TABLE p(id INTEGER PRIMARY KEY, k INT, n INT, c TEXT, free)`, `CREATE UNIQUE INDEX pk ON p(k) WHERE k IS NOT NULL`,
		`CREATE UNIQUE INDEX pn ON p(c, n) WHERE n > 0`, `INSERT INTO p`+fill,
		`CREATE TABLE e(id INTEGER PRIMARY KEY, k INT, n INT, c TEXT, free)`, `CREATE UNIQUE INDEX ek ON e(k * 2) WHERE n = 1`, `INSERT INTO e`+fill, `VACUUM`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	exec := func(q string) {
		t.Helper()
		if err := n.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	held := func(table string) []*rsUniqIndex { return n.tableNamed(table).rows.uqIdx }
	for i := range 8 {
		for _, q := range []string{`UPDATE %s SET free = -1 WHERE id = %d`, `UPDATE OR REPLACE %s SET free = -2 WHERE id = %d`, `INSERT INTO %s(id, free) VALUES(%d, 0) ON CONFLICT(id) DO UPDATE SET free = -3`} {
			exec(fmt.Sprintf(q, "p", 5+i))
			exec(fmt.Sprintf(q, "e", 5+i))
		}
	}
	if w := n.tableNamed("p").rows.uqWork; len(held("p")) != 0 || len(held("e")) != 0 || w > 0 {
		t.Fatalf("updates of a column no index reads built %d and %d conflict indexes, and sought for %d", len(held("p")), len(held("e")), w)
	}
	var built *rsUniqIndex
	for i := range 12 {
		for _, q := range []string{`INSERT INTO %s(k, n, c) VALUES(3%04[2]d, 1, 'n%[2]d')`, `UPDATE %s SET k = 4%04[2]d WHERE id = 9%[2]d`, `UPDATE OR IGNORE %s SET k = 5%04[2]d WHERE id = 8%[2]d`} {
			exec(fmt.Sprintf(q, "p", i))
			exec(fmt.Sprintf(q, "e", i))
		}
		exec([]string{`BEGIN`, `ROLLBACK`}[i%2])
		if len(held("p")) != 0 {
			t.Fatalf("round %d: one-row writes into 24,000 rows built %d conflict indexes", i, len(held("p")))
		}
		if len(held("e")) != 1 || built != nil && held("e")[0] != built {
			t.Fatalf("round %d: %d conflict indexes over an expression, or built again", i, len(held("e")))
		}
		built = held("e")[0]
		conflictIndexes(t, n, fmt.Sprint("round ", i))
	}
	for _, c := range [][2]string{
		{`INSERT INTO p(k) VALUES(77)`, "UNIQUE constraint failed: p.k"},
		{`UPDATE p SET k = 77 WHERE id = 78`, "UNIQUE constraint failed: p.k"},
		{`UPDATE p SET c = 'x77' WHERE id = 78`, "UNIQUE constraint failed: p.c, p.n"},
		{`UPDATE p SET n = 0, c = 'x77' WHERE id = 78`, ""}, // out of the index
		{`UPDATE p SET n = 1 WHERE id = 78`, "UNIQUE constraint failed: p.c, p.n"},
		{`UPDATE e SET k = 77 WHERE id = 78`, "UNIQUE constraint failed: index 'ek'"},
		{`INSERT INTO e(k, n) VALUES(77, 1)`, "UNIQUE constraint failed: index 'ek'"},
		{`INSERT INTO e(k, n) VALUES(77, 2), (77, NULL)`, ""},
	} {
		if err := n.Exec(c[0]); (err == nil) != (c[1] == "") || err != nil && !strings.HasSuffix(err.Error(), c[1]) {
			t.Errorf("%s: %v, want %q", c[0], err, c[1])
		}
	}
	exec(`INSERT INTO p(k, n, c) WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 2000) SELECT 60000 + i, 1, 'y' || i FROM c`)
	if len(held("p")) != 2 {
		t.Fatalf("a bulk insert built %d conflict indexes, want 2", len(held("p")))
	}
	conflictIndexes(t, n, "a bulk insert")
}

// TestPartialUniqueIndexFollowsItsDefinition: an index made again under its name,
// columns renamed or added, here, undone or before a catch-up with another
// connection: the next write asks the index as it is now.
func TestPartialUniqueIndexFollowsItsDefinition(t *testing.T) {
	taken, free := `INSERT INTO t(a, b, n) VALUES(100, 1, 1)`, `INSERT INTO t(a, b, n) VALUES(1, 100, 1)` // for t(abs(a)): 1 to 9 are taken
	for name, c := range map[string]struct {
		first       string   // the index at the start
		change      []string // what changes it
		taken, free string
	}{
		"another expression":    {`abs(a))`, []string{`DROP INDEX u`, `CREATE UNIQUE INDEX u ON t(abs(b))`}, taken, free},
		"another WHERE":         {`a) WHERE n = 2`, []string{`DROP INDEX u`, `CREATE UNIQUE INDEX u ON t(b) WHERE n = 1`}, taken, free},
		"undone":                {`abs(a))`, []string{`BEGIN`, `DROP INDEX u`, `CREATE UNIQUE INDEX u ON t(abs(b))`, `INSERT INTO t(a, b) VALUES(50, 50)`, `ROLLBACK`}, free, taken},
		"undone to a savepoint": {`abs(a))`, []string{`BEGIN`, `SAVEPOINT s`, `DROP INDEX u`, `CREATE UNIQUE INDEX u ON t(abs(b))`, `INSERT INTO t(a, b) VALUES(50, 50)`, `ROLLBACK TO s`, `COMMIT`}, free, taken},
		"renamed":               {`abs(a))`, []string{`ALTER TABLE t RENAME a TO q`, `ALTER TABLE t RENAME b TO a`, `ALTER TABLE t RENAME q TO b`}, taken, free},
		"a column more":         {`abs(a))`, []string{`ALTER TABLE t ADD COLUMN z DEFAULT 4`, `DROP INDEX u`, `CREATE UNIQUE INDEX u ON t(abs(b), z)`}, taken, free},
		"edited out":            {`abs(a))`, []string{`PRAGMA writable_schema = ON`, `DELETE FROM sqlite_schema WHERE name = 'u'`, `PRAGMA writable_schema = RESET`, `CREATE UNIQUE INDEX u ON t(abs(b))`}, taken, free},
		"edited":                {`abs(a))`, []string{`PRAGMA writable_schema = ON`, `UPDATE sqlite_schema SET sql = 'CREATE UNIQUE INDEX u ON t(abs(b))' WHERE name = 'u'`, `PRAGMA writable_schema = RESET`}, taken, free},
		"columns more":          {`abs(v))`, []string{`ALTER TABLE t ADD COLUMN y DEFAULT 4`, `ALTER TABLE t ADD COLUMN w AS (b)`, `INSERT INTO t(a, b) VALUES(60, 60)`, `ALTER TABLE t ADD COLUMN z`}, free, taken},
		"another table":         {`abs(a))`, []string{`DROP TABLE t`, `CREATE TABLE t(b, a, n)`, `CREATE UNIQUE INDEX u ON t(abs(a))`, `INSERT INTO t(a, b) VALUES(1, 1)`}, free, taken},
	} {
		for _, elsewhere := range []bool{false, true} {
			if elsewhere && strings.HasPrefix(name, "undone") {
				continue
			}
			path := filepath.Join(t.TempDir(), "d.musq")
			buildDB(t, path, `CREATE TABLE t(a, b, v AS (a * 2), n)`, `INSERT INTO t WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 9) SELECT i, i, 1 FROM c`)
			n, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			exec := func(q string) {
				t.Helper()
				if err := n.Exec(q); err != nil {
					t.Fatalf("%s: %s: %v", name, q, err)
				}
			}
			commit := func() {
				t.Helper()
				if _, err := n.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			exec(`CREATE UNIQUE INDEX u ON t(` + c.first)
			commit()
			exec(`INSERT INTO t(a, b, n) VALUES(30, 30, 2)`)
			commit()
			if held := n.tableNamed("t").rows.uqIdx; len(held) != 1 {
				t.Fatalf("%s: %d conflict indexes held before: the test shows little", name, len(held))
			}
			for _, q := range c.change {
				exec(q)
			}
			if elsewhere { // n commits the change, then catches up with a row another wrote
				commit()
				execDB(t, path, `INSERT INTO t(a, b, n) VALUES(70, 70, 1)`)
				if moved, err := n.RefreshIfStale(); err != nil || !moved {
					t.Fatal(moved, err)
				}
			}
			if err := n.Exec(c.taken); err == nil {
				t.Errorf("%s, elsewhere %v: %s was accepted", name, elsewhere, c.taken)
			}
			exec(c.free)
			conflictIndexes(t, n, name)
			n.Discard()
		}
	}
}

// TestDroppedUniqueIndexLeavesNoConflictIndex: every write would go on computing
// its entries.
func TestDroppedUniqueIndexLeavesNoConflictIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.musq")
	buildDB(t, path, `CREATE TABLE t(a UNIQUE, b)`, `CREATE UNIQUE INDEX e ON t(abs(b))`, `CREATE UNIQUE INDEX p ON t(b)`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	for i, want := range []int{3, 1} {
		if err := n.Exec(fmt.Sprintf(`INSERT INTO t VALUES(%[1]d, %[1]d)`, i)); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if held := len(n.tableNamed("t").rows.uqIdx); held != want {
				t.Fatalf("%d conflict indexes held, want %d", held, want)
			}
			for _, q := range []string{`DROP INDEX e`, `DROP INDEX p`} {
				if err := n.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if held := len(n.tableNamed("t").rows.uqIdx); held != 1 {
		t.Fatalf("%d conflict indexes held after two DROP INDEX, want that of t(a)", held)
	}
}

// TestUniqueKeyThatCannotBeComputed: an UPDATE is refused for its own row's key,
// not for another's, and one that touches no column of the index passes.
func TestUniqueKeyThatCannotBeComputed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, x INT, y)`, `INSERT INTO t VALUES(1, 1, 1), (2, 2, 2), (3, 3, 3)`,
		`CREATE UNIQUE INDEX u ON t(abs(x))`, `CREATE UNIQUE INDEX i ON t(id % 10) WHERE id < 100`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	for _, c := range [][2]string{
		{`UPDATE t SET x = -9223372036854775808 WHERE id = 2`, "index u: engine: integer overflow"},
		{`UPDATE t SET x = -3 WHERE id = 2`, "UNIQUE constraint failed: index 'u'"},
		{`UPDATE t SET y = 9 WHERE id = 2`, ""},
		{`UPDATE t SET x = -2 WHERE id = 2`, ""},
		{`UPDATE t SET id = 12 WHERE id = 3`, "UNIQUE constraint failed: index 'i'"}, // the key of i follows the rowid
		{`UPDATE t SET id = 102 WHERE id = 3`, ""},
		{`UPDATE t SET id = 92 WHERE id = 102`, "UNIQUE constraint failed: index 'i'"},
		{`UPDATE t SET id = 4 WHERE id = 102`, ""},
	} {
		if err := n.Exec(c[0]); (err == nil) != (c[1] == "") || err != nil && !strings.HasSuffix(err.Error(), c[1]) {
			t.Errorf("%s: %v, want %q", c[0], err, c[1])
		}
		conflictIndexes(t, n, c[0])
	}
}
