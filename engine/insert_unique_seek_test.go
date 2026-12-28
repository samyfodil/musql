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

// uniqSeekSchema holds a UNIQUE key of every kind: a rowid table's, a WITHOUT
// ROWID table's, over the rowid's alias, under each collation, and over a
// computed column.
var uniqSeekSchema = []string{
	`CREATE TABLE a(id INTEGER PRIMARY KEY, x, y TEXT COLLATE NOCASE, z TEXT COLLATE RTRIM, n INT, UNIQUE(x), UNIQUE(y, n), UNIQUE(z, x), UNIQUE(id, n))`,
	`CREATE TABLE w(p INT, q TEXT, r REAL, PRIMARY KEY(p, q)) WITHOUT ROWID`,
	`CREATE TABLE c(k INT, UNIQUE(k))`,
	`CREATE TABLE g(a INT, b INT AS (a % 300) UNIQUE, s INT AS (a % 400) STORED UNIQUE)`,
	`CREATE TABLE d(o, id INTEGER PRIMARY KEY, y TEXT COLLATE NOCASE UNIQUE, z TEXT COLLATE RTRIM UNIQUE, n INT, b TEXT, UNIQUE(b, n))`,
}

// uniqSeekValue is one of a few values, so that keys collide across storage
// classes, letter case and trailing spaces.
func uniqSeekValue(r *rand.Rand) string {
	i := r.IntN(400)
	return []string{fmt.Sprint(i), fmt.Sprintf("%d.0", i), fmt.Sprintf("%d.5", i), fmt.Sprintf("'%d'", i), fmt.Sprintf("'k%d'", i),
		fmt.Sprintf("'K%d'", i), fmt.Sprintf("'k%d  '", i), fmt.Sprintf("x'6b%02x'", i%256), "NULL"}[r.IntN(9)]
}

// TestUniqueSeekFindsWhatAScanDoes: the rows a key conflicts with are the same
// sought in the segments, asked of the conflict index, and read from the whole
// table: over merged files and a log, rows from before a column was added, and
// rows the transaction wrote, replaced, deleted and rolled back.
func TestUniqueSeekFindsWhatAScanDoes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "u.musq")
	buildDB(t, path, uniqSeekSchema...)
	r := rand.New(rand.NewPCG(3, 5))
	v := func() string { return uniqSeekValue(r) }
	or := func() string { return []string{"IGNORE", "REPLACE"}[r.IntN(2)] }
	write := func(n *Session, count int) {
		for range count {
			q := []string{
				fmt.Sprintf(`INSERT OR %s INTO a(x, y, z, n) VALUES(%s, %s, %s, %d)`, or(), v(), v(), v(), r.IntN(9)),
				fmt.Sprintf(`INSERT OR %s INTO w VALUES(%d, coalesce(%s, ''), %d)`, or(), r.IntN(90), v(), r.IntN(9)),
				fmt.Sprintf(`INSERT OR %s INTO c(k) VALUES(%s)`, or(), v()),
				fmt.Sprintf(`INSERT OR %s INTO g(a) VALUES(%d)`, or(), r.IntN(4000)),
				fmt.Sprintf(`INSERT OR %s INTO d(y, z, n, b) VALUES('%s%d', 'k%d%s', %d, 'k%d')`, or(), []string{"k", "K"}[r.IntN(2)], r.IntN(400), r.IntN(400), []string{"", " "}[r.IntN(2)], r.IntN(9), r.IntN(400)),
				fmt.Sprintf(`UPDATE OR %s a SET x = %s, n = n + 1 WHERE id = %d`, or(), v(), r.IntN(900)),
				fmt.Sprintf(`DELETE FROM a WHERE x = %s`, v()),
				fmt.Sprintf(`DELETE FROM w WHERE p = %d`, r.IntN(400)),
			}[r.IntN(8)]
			if err := n.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	asked, answered, found := map[string]int{}, map[string]int{}, map[string]int{}
	for round := range 6 {
		n, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		for step := range 12 {
			for _, q := range [][]string{nil, {`SAVEPOINT s`}, {`SAVEPOINT s`}, {`ROLLBACK TO s`}, {`ROLLBACK TO s`}, {`RELEASE s`}}[r.IntN(6)] {
				if err := n.Exec(q); err != nil && err.Error() != "engine: no such savepoint: s" {
					t.Fatalf("%s: %v", q, err)
				}
			}
			write(n, []int{12, 500}[boolInt(round == 0)])
			uniqSeeksAgree(t, n, r, fmt.Sprintf("round %d, step %d", round, step), asked, answered, found)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		switch round {
		case 0:
			execDB(t, path, `VACUUM`)
		case 2:
			execDB(t, path, `ALTER TABLE c ADD COLUMN d INT DEFAULT 7`, `CREATE UNIQUE INDEX cd ON c(d, k)`)
		case 4:
			execDB(t, path, `VACUUM`, `ALTER TABLE d DROP COLUMN o`)
		}
	}
	for name := range asked {
		t.Logf("%s: %d of %d keys sought, %d rows found", name, answered[name], asked[name], found[name])
	}
	for _, name := range []string{"a(x)", "a(y,n)", "a(z,x)", "a(id,n)", "w(p,q)", "c(k)", "c(d,k)", "g(s)", "d(b,n)"} {
		if answered[name] < 100 || found[name] < 50 {
			t.Errorf("%s: %d keys sought, %d rows found: the test shows little", name, answered[name], found[name])
		}
	}
	if answered["g(b)"] != 0 {
		t.Error("a VIRTUAL column, which no segment holds, was sought")
	}
}

// uniqSeeksAgree asks each UNIQUE key of n of the segments, of the conflict
// index and of the whole table, for values some row holds and others.
func uniqSeeksAgree(t *testing.T, n *Session, r *rand.Rand, at string, asked, answered, found map[string]int) {
	t.Helper()
	for _, idx := range n.indexes {
		if !idx.unique || idx.exprOrPartial {
			continue
		}
		tbl := n.tableNamed(idx.table)
		if err := n.ensureTableLoaded(tbl); err != nil {
			t.Fatal(err)
		}
		colls, ok := uniqCollations(idx)
		if !ok {
			t.Fatalf("%s: no collations", idx.name)
		}
		name := idx.table + "(" + strings.Join(idx.cols, ",") + ")"
		var all, written []uint64
		for rid := range tbl.rows.all() {
			all = append(all, rid)
			if _, ok := tbl.rows.m[rid]; ok {
				written = append(written, rid)
			}
		}
		slices.Sort(all)
		slices.Sort(written)
		matching := func(cand []Value, rowids []uint64) []uint64 {
			var out []uint64
			for _, rid := range rowids {
				if vals, have := tbl.rows.get(rid); have && uniqueKeyMatches(n.DB, tbl, idx, cand, rid, vals) {
					out = append(out, rid)
				}
			}
			slices.Sort(out)
			return out
		}
		held := tbl.rows.uqIdx
		for range 25 {
			cand := make([]Value, len(idx.colIdx))
			for i := range cand {
				cand[i] = []Value{{Typ: Int, I: int64(r.IntN(400))}, {Typ: Int, I: int64(r.IntN(9))}, {Typ: Float, F: float64(r.IntN(800)) / 2},
					{Typ: Text, S: fmt.Appendf(nil, "%d", r.IntN(400))}, {Typ: Text, S: fmt.Appendf(nil, "k%d", r.IntN(400))},
					{Typ: Text, S: fmt.Appendf(nil, "K%d ", r.IntN(400))}, {Typ: Blob, S: []byte{'k', byte(r.IntN(256))}}}[r.IntN(7)]
			}
			if rids := [][]uint64{nil, all, written}[r.IntN(3)]; len(rids) > 0 {
				rid := rids[r.IntN(len(rids))]
				vals, _ := tbl.rows.get(rid)
				for i, c := range idx.colIdx {
					cand[i] = indexColumnValue(tbl, rid, padStoredRow(tbl.cols, vals), c)
					if cand[i].Typ == Int && r.IntN(4) == 0 {
						cand[i] = Value{Typ: Float, F: float64(cand[i].I)} // the same key
					}
				}
			}
			if slices.ContainsFunc(cand, func(v Value) bool { return v.Typ == Null }) {
				continue
			}
			asked[name]++
			want := matching(cand, all)
			tbl.rows.uqIdx, tbl.rows.uqWork = nil, math.MaxInt/2
			if rowids, ok := tbl.rows.uniqConflictCandidates(tbl, idx, cand, UTF8); !ok || !slices.Equal(matching(cand, rowids), want) {
				t.Fatalf("%s, %s, key %v: the conflict index finds %v (%v), a scan %v", at, name, cand, rowids, ok, want)
			}
			tbl.rows.uqIdx, tbl.rows.uqWork = nil, math.MinInt/2
			rowids, ok := tbl.rows.segUniqCandidates(tbl, idx.colIdx, colls, cand)
			if !ok {
				continue
			}
			answered[name]++
			found[name] += len(want)
			if got := matching(cand, rowids); !slices.Equal(got, want) {
				t.Fatalf("%s, %s, key %v: the seek finds %v, a scan %v", at, name, cand, got, want)
			}
		}
		tbl.rows.uqIdx, tbl.rows.uqWork = held, 0
	}
}

// TestConflictIndexIsBuiltForManyRows: a few inserts seek the segments, a key of
// two columns by the one that tells its rows apart, with 500 rows in the log;
// a bulk insert, and many small ones, build the conflict indexes.
func TestConflictIndexIsBuiltForManyRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "i.musq")
	buildDB(t, path, `CREATE TABLE t(k INT UNIQUE, firm INT, UNIQUE(firm, k))`,
		`INSERT INTO t WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 24000) SELECT i, 1 FROM c`,
		`CREATE TABLE u(a INT, b INT, UNIQUE(a, b))`, `INSERT INTO u SELECT k % 95, k / 95 FROM t WHERE k <= 9000`, `VACUUM`)
	execDB(t, path, `INSERT INTO t SELECT k + 24000, 1 FROM t LIMIT 500`)
	for name, more := range map[string]func(exec func(string)){
		"a bulk insert": func(exec func(string)) {
			exec(`INSERT INTO t WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 2000) SELECT 40000 + i, 1 FROM c`)
		},
		"many transactions": func(exec func(string)) {
			for i := range 100 {
				exec(`BEGIN`)
				exec(fmt.Sprintf(`INSERT INTO t VALUES(%d, 1)`, 50000+i))
				exec(`ROLLBACK`)
			}
		},
	} {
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
		built := func() int { return len(n.tableNamed("t").rows.uqIdx) }
		for i := range 20 {
			exec(fmt.Sprintf(`INSERT INTO t VALUES(%d, 1)`, 30000+i))
			exec(fmt.Sprintf(`INSERT INTO u VALUES(%d, 94)`, 71+i))
		}
		if len(n.tableNamed("u").rows.uqIdx) != 1 {
			t.Fatalf("%s: 20 seeks that read 70 rows or more each did not build the conflict index", name)
		}
		if built() != 0 {
			t.Fatalf("%s: 20 inserts into 24,500 rows built a conflict index", name)
		}
		if w := n.tableNamed("t").rows.uqWork; w < 40*uniqSeekCost+2*500/uniqWalkShare {
			t.Fatalf("%s: 20 inserts cost %d: the log's rows were not counted", name, w)
		}
		for _, k := range []int{7, 30005} {
			if err := n.Exec(fmt.Sprintf(`INSERT INTO t VALUES(%d, 1)`, k)); err == nil || err.Error() != "engine: INSERT into t: UNIQUE constraint failed: t.firm, t.k" {
				t.Fatalf("%s: a taken key %d: %v", name, k, err)
			}
		}
		more(exec)
		if built() != 2 {
			t.Fatalf("%s built %d conflict indexes, want 2", name, built())
		}
		n.Discard()
	}
}

// TestConflictIndexIsBuiltAcrossCatchUps: what the seeks have cost moves with a
// connection that catches up with another's commits, or two that take turns
// would seek for ever.
func TestConflictIndexIsBuiltAcrossCatchUps(t *testing.T) {
	path, a, b := catchUpPair(t)
	execDB(t, path, `INSERT INTO c WITH RECURSIVE i(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM i WHERE n < 1700) SELECT 't', x'ff', n, n FROM i`, `VACUUM`)
	for i := range 100 {
		s := []*Session{a, b}[i%2]
		if _, err := s.RefreshIfStale(); err != nil {
			t.Fatal(err)
		}
		mustCommit(t, s, fmt.Sprintf(`INSERT INTO c VALUES('t', x'fe', '%d', 0)`, i))
		if i < 4 && len(s.tableNamed("c").rows.uqIdx) != 0 {
			t.Fatalf("insert %d into 2,000 rows built the conflict index", i)
		}
	}
	for _, s := range []*Session{a, b} {
		if len(s.tableNamed("c").rows.uqIdx) != 1 {
			t.Fatal("50 inserts in turn with another connection's did not build the conflict index")
		}
	}
}

// TestCatchUpKeepsColumnIndexes: a session that catches up with another's
// commits reads the same bytes, and does not check their column indexes again;
// after a VACUUM of the other's it reads another file, and opens its own.
func TestCatchUpKeepsColumnIndexes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k.musq")
	buildDB(t, path, `CREATE TABLE t(i INT UNIQUE, s TEXT UNIQUE, n TEXT UNIQUE)`,
		`INSERT INTO t WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 5000)
			SELECT i, 'k' || (i * 7919 % 5003), iif(i % 2, 'n' || i, NULL) FROM c`, `VACUUM`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	segment := func() *segment { return n.src.segs.byRoot[n.tableNamed("t").rootPage][0] }
	mustCommit(t, n, `INSERT INTO t VALUES(6000, 'k6000', 'n6000')`)
	for i := range 3 {
		was := segment()
		execDB(t, path, fmt.Sprintf(`INSERT INTO t VALUES(%d, 'k%d', NULL)`, 7000+i, 7000+i))
		if moved, err := n.RefreshIfStale(); err != nil || !moved {
			t.Fatal(moved, err)
		}
		now := segment()
		if now == was {
			t.Fatal("the catch-up kept the segment: the test shows nothing")
		}
		if now.diskIdx[0] == nil || now.diskIdx[1] == nil || now.partIdx[2] == nil {
			t.Fatalf("catch-up %d left the column indexes behind: %d and %d are open", i, len(now.diskIdx), len(now.partIdx))
		}
		if now.diskIdx[1].codec != segIdxCodecBytesPerm {
			t.Fatal("the TEXT column's index holds its own values: the test shows little")
		}
		was.cols, was.heap = nil, nil // no kept index reads the old one
		for _, q := range []string{`INSERT INTO t VALUES(77, 'x', 'x')`, `INSERT INTO t VALUES(-1, 'k77', 'x')`, `INSERT INTO t VALUES(-1, 'x', 'n77')`} {
			if n.Exec(q) == nil {
				t.Fatalf("catch-up %d: %s stored a taken key", i, q)
			}
		}
	}
	execDB(t, path, `DELETE FROM t WHERE i = 77`, `VACUUM`)
	if _, err := n.RefreshIfStale(); err != nil {
		t.Fatal(err)
	}
	if s := segment(); len(s.diskIdx) != 0 {
		t.Fatal("another file's segment got the old one's indexes")
	}
	mustCommit(t, n, `INSERT INTO t VALUES(77, 'x', 'n77')`)
}

// TestKeyOverTheRowidNeedsNoIndex: a UNIQUE key holding the INTEGER PRIMARY KEY
// names its one row, in a table no file holds too.
func TestKeyOverTheRowidNeedsNoIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k.musq")
	buildDB(t, path, `CREATE TABLE p(id INTEGER PRIMARY KEY, firm INT, UNIQUE(firm, id))`,
		`INSERT INTO p WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 100) SELECT i, 1 FROM c`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	for _, q := range []string{`CREATE TEMP TABLE q(id INTEGER PRIMARY KEY, firm INT, UNIQUE(firm, id))`,
		`INSERT INTO p(firm) SELECT 1 FROM p`, `INSERT INTO temp.q SELECT * FROM p`, `UPDATE p SET firm = 2`, `UPDATE p SET id = id + 1000`} {
		if err := n.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, tb := range n.tables {
		if tb.rows != nil && len(tb.rows.uqIdx) != 0 {
			t.Errorf("%s: a conflict index was built", tb.name)
		}
	}
}
