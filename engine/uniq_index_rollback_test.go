package engine

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"testing"
)

// conflictIndexes checks every conflict index n's stores hold against one built
// from the rows now, and counts them.
func conflictIndexes(t *testing.T, n *Session, after string) int {
	t.Helper()
	held := 0
	for _, tb := range n.tables {
		if tb.rows == nil {
			continue
		}
		for _, ix := range tb.rows.uqIdx {
			held++
			want := &rsUniqIndex{cols: ix.cols, colls: ix.colls, ipk: ix.ipk, keys: map[string][]uint64{}}
			if ix.entry != nil {
				i := slices.IndexFunc(n.indexes, func(idx *indexMeta) bool { return idx.name == ix.name && indexBelongsTo(idx, tb) })
				if i < 0 {
					t.Fatalf("after %s: a conflict index of %s for %s, which is no more", after, tb.name, ix.name)
				}
				want.entry = uniqEntryFunc(tb, n.indexes[i])
			}
			for rid, vals := range tb.rows.all() {
				want.add(rid, vals)
			}
			if !sameRowidLists(ix.keys, want.keys) || !slices.Equal(sortedCopy(ix.loose), sortedCopy(want.loose)) {
				t.Fatalf("after %s: the conflict index of %s over columns %v %s is not that of its rows", after, tb.name, ix.cols, ix.name)
			}
		}
	}
	return held
}

// TestRollbackKeepsConflictIndex: ROLLBACK and ROLLBACK TO put copies in the
// place of the indexes, and the next write finds the conflict index already
// built instead of building another beside it.
func TestRollbackKeepsConflictIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.musq")
	buildDB(t, path, `CREATE TABLE t(k INT UNIQUE, v)`,
		`INSERT INTO t WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 50) SELECT i, 0 FROM c`) // few enough rows that one write builds the index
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
	exec(`INSERT INTO t VALUES(1000, 1)`)
	built := n.tableNamed("t").rows.uqIdx[0]
	for i := range 5 {
		for _, q := range []string{`BEGIN`, `INSERT INTO t VALUES(%d, 1)`, `SAVEPOINT s`, `INSERT INTO t VALUES(1%d, 1)`, `ROLLBACK TO s`,
			`INSERT INTO t VALUES(1%d, 2)`, `ROLLBACK`, `INSERT INTO t VALUES(%d, 3)`} {
			if q[0] == 'I' {
				q = fmt.Sprintf(q, 2000+i)
			}
			exec(q)
			if held := conflictIndexes(t, n, q); held != 1 {
				t.Fatalf("round %d, %s: %d conflict indexes held, want 1", i, q, held)
			}
		}
	}
	if n.tableNamed("t").rows.uqIdx[0] != built {
		t.Fatal("the conflict index was built again")
	}
	if err := n.Exec(`INSERT INTO t VALUES(2004, 4)`); err == nil {
		t.Fatal("a taken key was accepted")
	}
	exec(`INSERT INTO t VALUES(12004, 4)`)
}

// TestRollbackHoldsNoMoreConflictIndexes: a transaction rolled back, whatever it
// did to the schema and in TEMP too, leaves the conflict indexes there were.
func TestRollbackHoldsNoMoreConflictIndexes(t *testing.T) {
	for name, qs := range map[string][]string{
		"an index created":         {`BEGIN`, `CREATE UNIQUE INDEX u ON t(v, k)`, `INSERT INTO t VALUES(%[1]d, %[1]d)`, `ROLLBACK`},
		"to a savepoint":           {`BEGIN`, `SAVEPOINT s`, `CREATE UNIQUE INDEX u ON t(v, k)`, `INSERT INTO t VALUES(%[1]d, %[1]d)`, `ROLLBACK TO s`, `COMMIT`},
		"an index made again":      {`BEGIN`, `DROP INDEX tv`, `CREATE UNIQUE INDEX tv ON t(v)`, `INSERT INTO t VALUES(%[1]d, %[1]d)`, `ROLLBACK`},
		"a table made again":       {`BEGIN`, `DROP TABLE t`, `CREATE TABLE t(k INT UNIQUE, v)`, `INSERT INTO t VALUES(%[1]d, %[1]d)`, `ROLLBACK`, `INSERT INTO t VALUES(7%[1]d, 7%[1]d)`},
		"a table renamed":          {`BEGIN`, `ALTER TABLE t RENAME TO r`, `INSERT INTO r VALUES(%[1]d, %[1]d)`, `ROLLBACK`},
		"a column dropped":         {`BEGIN`, `ALTER TABLE i DROP COLUMN y`, `INSERT INTO i(a, b) VALUES(%[1]d, %[1]d)`, `ROLLBACK`, `INSERT INTO i(a, b) VALUES(7%[1]d, 7%[1]d)`},
		"a REINDEX":                {`BEGIN`, `REINDEX`, `INSERT INTO t VALUES(%[1]d, %[1]d)`, `ROLLBACK`},
		"a WITHOUT ROWID table":    {`BEGIN`, `CREATE INDEX wv ON w(v)`, `INSERT INTO w VALUES(%[1]d, 1)`, `ROLLBACK`},
		"a TEMP table":             {`BEGIN`, `INSERT INTO tt VALUES(%[1]d, %[1]d)`, `ROLLBACK`},
		"a TEMP table's new index": {`BEGIN`, `CREATE UNIQUE INDEX temp.u ON tt(v, k)`, `INSERT INTO tt VALUES(%[1]d, %[1]d)`, `ROLLBACK`},
	} {
		path := filepath.Join(t.TempDir(), "r.musq")
		buildDB(t, path, `CREATE TABLE t(k INT UNIQUE, v)`, `CREATE UNIQUE INDEX tv ON t(v)`, `CREATE TABLE w(k INT PRIMARY KEY, v) WITHOUT ROWID`,
			`CREATE TABLE i(y, id INTEGER PRIMARY KEY, a UNIQUE, b UNIQUE)`, `INSERT INTO t WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 50) SELECT i, i FROM c`, `INSERT INTO w SELECT k, v FROM t`)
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
		for _, q := range []string{`CREATE TEMP TABLE tt(k INT UNIQUE, v)`, `INSERT INTO tt VALUES(99, 99)`, `INSERT INTO t VALUES(99, 99)`, `INSERT INTO w VALUES(99, 99)`, `INSERT INTO i(a, b) VALUES(99, 99)`} {
			exec(q)
		}
		before := conflictIndexes(t, n, name)
		for i := range 4 {
			for _, q := range qs {
				if q[0] == 'I' {
					q = fmt.Sprintf(q, 2000+i)
				}
				exec(q)
			}
			if held := conflictIndexes(t, n, name); held != before {
				t.Fatalf("%s: %d conflict indexes held after %d rollbacks, %d before", name, held, i+1, before)
			}
		}
		n.Discard()
	}
}

// TestDropColumnLeavesNoConflictIndex: the UNIQUE keys after a dropped column
// move down one, and no index stays over the columns they were.
func TestDropColumnLeavesNoConflictIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path, `CREATE TABLE t(y, z, id INTEGER PRIMARY KEY, a UNIQUE, b UNIQUE)`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	for i, q := range []string{`INSERT INTO t(a, b) VALUES(1, 2)`, `ALTER TABLE t DROP COLUMN y`, `INSERT INTO t(a, b) VALUES(2, 1)`,
		`ALTER TABLE t DROP COLUMN z`, `INSERT INTO t(a, b) VALUES(3, 3)`} {
		if err := n.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if held := conflictIndexes(t, n, q); i%2 == 0 && held != 2 {
			t.Fatalf("%s: %d conflict indexes held, want 2", q, held)
		}
	}
	for _, q := range []string{`INSERT INTO t(a, b) VALUES(2, 9)`, `INSERT INTO t(a, b) VALUES(9, 2)`} {
		if n.Exec(q) == nil {
			t.Fatalf("%s: a taken key was accepted", q)
		}
	}
}

// TestConflictIndexIsExactThroughRollbacks: random writes, savepoints and schema
// changes, kept and rolled back, leave each conflict index that of its rows.
func TestConflictIndexIsExactThroughRollbacks(t *testing.T) {
	for seed := range uint64(12) {
		path := filepath.Join(t.TempDir(), "x.musq")
		buildDB(t, path, `CREATE TABLE t(y, z, id INTEGER PRIMARY KEY, a INT, b TEXT COLLATE NOCASE UNIQUE, c INT, d, UNIQUE(c, a))`,
			`CREATE TABLE w(p INT, q TEXT, PRIMARY KEY(p, q)) WITHOUT ROWID`, `CREATE UNIQUE INDEX td ON t(d)`,
			`INSERT INTO t WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 200) SELECT 0, 0, i, i % 7, 'k' || i, i, i * 2 FROM c`,
			`INSERT INTO w SELECT a, b FROM t`)
		n, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		r := rand.New(rand.NewPCG(seed, 1))
		ran, held := 0, 0
		for range 400 {
			i := r.IntN(400)
			q := []string{
				fmt.Sprintf(`INSERT OR REPLACE INTO t(a, b, c, d) VALUES(%d, 'K%d', %d, %d)`, i%7, i, r.IntN(400), r.IntN(800)),
				fmt.Sprintf(`INSERT OR IGNORE INTO t(a, b, c, d) VALUES(%d, 'x%d', %d, NULL)`, i%7, i, r.IntN(400)),
				fmt.Sprintf(`UPDATE OR IGNORE t SET b = 'k%d', c = c + 1 WHERE id = %d`, r.IntN(400), i),
				fmt.Sprintf(`DELETE FROM t WHERE id = %d`, i),
				fmt.Sprintf(`INSERT OR REPLACE INTO w VALUES(%d, 'k%d')`, i%7, i),
				fmt.Sprintf(`UPDATE OR REPLACE w SET p = p + 1 WHERE q = 'k%d'`, i),
				`BEGIN`, `COMMIT`, `ROLLBACK`, `SAVEPOINT s`, `ROLLBACK TO s`, `RELEASE s`, `BEGIN`, `ROLLBACK`,
				`DELETE FROM w`, `ALTER TABLE t ADD COLUMN e DEFAULT 5`, `ALTER TABLE t DROP COLUMN e`, `DROP INDEX td`,
				`CREATE UNIQUE INDEX td ON t(d)`, `CREATE UNIQUE INDEX td ON t(id, d)`,
				// The columns after these move down one, under the UNIQUE keys.
				`ALTER TABLE t DROP COLUMN y`, `ALTER TABLE t DROP COLUMN z`,
			}[r.IntN(22)]
			if n.Exec(q) == nil { // a COMMIT outside a transaction, or a key taken, fails
				ran++
			}
			held += conflictIndexes(t, n, q)
		}
		if ran < 200 || held < 400 {
			t.Fatalf("seed %d: %d statements ran and %d conflict indexes were looked at: the test shows little", seed, ran, held)
		}
		n.Discard()
	}
}
