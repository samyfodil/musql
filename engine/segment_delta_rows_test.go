package engine

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestCheckedRecordAlwaysDecodes: a record checkRecord passes decodes under
// every mask, which deltaRows.decode relies on, over valid records with bytes
// changed and cut.
func TestCheckedRecordAlwaysDecodes(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	var buf []Value
	passed := 0
	for range 300000 {
		vals := make([]Value, rng.IntN(12))
		for i := range vals {
			switch rng.IntN(5) {
			case 0:
				vals[i] = Value{Typ: Int, I: rng.Int64() >> rng.IntN(64)}
			case 1:
				vals[i] = Value{Typ: Float, F: rng.Float64()}
			case 2:
				vals[i] = Value{Typ: Text, S: make([]byte, rng.IntN(90))}
			case 3:
				vals[i] = Value{Typ: Blob, S: make([]byte, rng.IntN(20))}
			}
		}
		rec := appendRecord(nil, vals)
		for range rng.IntN(4) {
			rec[rng.IntN(len(rec))] = byte(rng.Uint32())
		}
		if rng.IntN(3) == 0 {
			rec = rec[:rng.IntN(len(rec)+1)]
		}
		if checkRecord(rec, &buf) != nil {
			continue
		}
		passed++
		for _, mask := range []columnMask{allColumns, 0, columnMask(rng.Uint64())} {
			if _, err := decodeRecordMaskedInto(rec, nil, mask); err != nil {
				t.Fatalf("record %x passed the check and fails under mask %x: %v", rec, mask, err)
			}
		}
	}
	if passed < 1000 {
		t.Fatalf("only %d records passed the check", passed)
	}
}

// heapNow is the heap in use once what nobody holds is collected.
func heapNow() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// TestReplayedLogIsHeldEncoded: a replayed log takes memory for where its rows
// are, not for the rows; decoded, they took 4.5 times the log. A replay for
// where the log ends keeps nothing.
func TestReplayedLogIsHeldEncoded(t *testing.T) {
	compactionOffForTest = true
	defer func() { compactionOffForTest = false }()
	path := filepath.Join(t.TempDir(), "h.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, s TEXT)`, `INSERT INTO t VALUES(0, 0, 0, 'x')`)
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	s.NoSyncOnCommit = true
	for i := range 60 {
		mustCommit(t, s, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1000)
			INSERT INTO t SELECT %d*1000+i, i, i*7, 'a row of the log, of sixty bytes or so, as '||i FROM n`, i))
	}
	log := s.deltaEnd
	ctr, pages := s.baseCtr, s.basePages
	s.Discard()
	m, data, err := mapSegDelta(segDeltaPath(path))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	for _, c := range []struct {
		name string
		base func(int, int64) ([]Value, bool)
		most int64
	}{
		{"rows", func(int, int64) ([]Value, bool) { return nil, false }, log * 3 / 2},
		{"end", nil, log / 50},
	} {
		before := heapNow()
		st, err := replaySegDelta(data[:log], ctr, pages, c.base)
		if err != nil {
			t.Fatal(err)
		}
		if got := heapNow() - before; got > c.most {
			t.Errorf("%s: a log of %d bytes is held in %d", c.name, log, got)
		}
		if st.bytes != log {
			t.Errorf("%s: the log ends at %d, want %d", c.name, st.bytes, log)
		}
		if c.base != nil && st.live[0].len() != 60000 {
			t.Errorf("%d rows, want 60000", st.live[0].len())
		}
	}
}

// TestWalkOfDeltaRowsFollowsPutsAndKills: a walk meets every row there is once,
// as it is, in the order the rows were written, whatever was put or killed since
// the walk before.
func TestWalkOfDeltaRowsFollowsPutsAndKills(t *testing.T) {
	d := newDeltaRows(nil)
	want := map[int64]int64{}
	r := rand.New(rand.NewPCG(1, 2))
	for i := range int64(3000) {
		rid := r.Int64N(500)
		if r.IntN(4) == 0 {
			d.kill(rid)
			delete(want, rid)
		} else {
			d.putVals(rid, []Value{{Typ: Int, I: i}})
			want[rid] = i
		}
		if r.IntN(3) == 0 {
			continue
		}
		n, last := 0, int64(-1)
		d.each(allColumns, func(rid int64, vals []Value) bool {
			if w, ok := want[rid]; !ok || w != vals[0].I || vals[0].I <= last {
				t.Fatalf("step %d: row %d is %d after %d, want %d (%v)", i, rid, vals[0].I, last, w, ok)
			}
			n, last = n+1, vals[0].I
			return true
		})
		if n != len(want) {
			t.Fatalf("step %d: %d rows, want %d", i, n, len(want))
		}
	}
}

// TestPatchedRowIsHeldOnce: an UPDATE of a small column of a wide row is a few
// bytes in the log and a whole row in memory, and only the last one is kept.
func TestPatchedRowIsHeldOnce(t *testing.T) {
	doc := bytes.Repeat([]byte("x"), 100000)
	base := func(int, int64) ([]Value, bool) { return []Value{{Typ: Null}, {Typ: Int}, {Typ: Text, S: doc}}, true }
	path := filepath.Join(t.TempDir(), "p.delta")
	if err := writeSegDeltaHeader(path, 5, 6); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	hdr := segDeltaHeader(5, 6)
	at, sum := int64(segDeltaHdrSize), segDeltaChecksum(segDeltaVersion, hdr[:24], 0)
	const n = 1500
	for i := range n {
		row := []Value{{Typ: Null}, {Typ: Int, I: int64(i)}, {Typ: Text, S: doc}}
		recs := []SegDeltaRecord{{Rowid: int64(1 + i%2), Vals: row, patch: []bool{false, true, false}}}
		if at, sum, err = writeSegDeltaBatch(f, at, sum, segDeltaVersion, recs, uint32(9+i), 6, nil); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before := heapNow()
	st, err := replaySegDelta(data, 5, 6, base)
	if err != nil {
		t.Fatal(err)
	}
	if got := heapNow() - before; got > 5<<20 {
		t.Errorf("a log of %d bytes that updates two rows of %d is held in %d", len(data), len(doc), got)
	}
	for rid, want := range map[int64]int64{1: n - 2, 2: n - 1} {
		if row := st.live[0].row(rid); len(row) != 3 || row[1].I != want || !bytes.Equal(row[2].S, doc) {
			t.Errorf("row %d is not its last update, %d", rid, want)
		}
	}
}

// TestSessionHoldsTheLogOnceAndEncoded: a session's memory for its log stays
// under the log's own size, whether it replayed the log or wrote it. Decoded
// and held twice, it was nine times that.
func TestSessionHoldsTheLogOnceAndEncoded(t *testing.T) {
	compactionOffForTest = true
	defer func() { compactionOffForTest = false }()
	path := filepath.Join(t.TempDir(), "h.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, s TEXT)`, `INSERT INTO t VALUES(0, 0, 0, 'x')`)
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	s.NoSyncOnCommit = true
	before := heapNow()
	for i := range 60 {
		mustCommit(t, s, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1000)
			INSERT INTO t SELECT %d*1000+i, i, i*7, 'a row of the log '||i FROM n`, i))
	}
	log := s.deltaEnd
	if log < 1<<20 {
		t.Fatalf("the log is %d bytes: the rows did not go to it", log)
	}
	if got := heapNow() - before; got > 3*log {
		t.Errorf("writing a log of %d bytes left %d bytes held", log, got)
	}
	want := render(t, s, `SELECT count(*), sum(a), sum(b), max(s) FROM t`)
	for _, tb := range s.tables {
		if tb.rows != nil && len(tb.rows.m) != 0 {
			t.Errorf("%s holds %d committed rows decoded", tb.name, len(tb.rows.m))
		}
	}
	s.Discard()
	s = nil
	before = heapNow()
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := render(t, r, `SELECT count(*), sum(a), sum(b), max(s) FROM t`); got != want {
		t.Fatalf("reopened: %s, want %s", got, want)
	}
	if got := heapNow() - before; got > 2*log {
		t.Errorf("replaying a log of %d bytes left %d bytes held", log, got)
	}
	t.Logf("log %d bytes", log)
}

// TestSessionReadsOneView: a session has one read of its file and log, kept
// current by its own commits, also after it rewrote the file (a schema change, a
// VACUUM, a compaction), after another's commit, and after a load that went to
// the log as a segment.
func TestSessionReadsOneView(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, s TEXT)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<5000) INSERT INTO t SELECT i, i%10, 'row '||i FROM n`)
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Discard()
	n, next := 5000, 5000
	check := func(after string) {
		t.Helper()
		for range 2 { // the second commit finds the view the first one moved
			next++
			n++
			mustCommit(t, s, fmt.Sprintf(`INSERT INTO t VALUES(%d, 3, 'one more')`, next))
			for _, q := range []string{`SELECT count(*), min(a) >= 0 FROM t WHERE id > 0`, `SELECT sum(a >= 0), 1 FROM t`} {
				if got, want := render(t, s, q), render(t, s, fmt.Sprintf(`VALUES(%d, 1)`, n)); got != want {
					t.Errorf("after %s: %s: %s, want %s", after, q, got, want)
				}
			}
		}
		if s.segColumns != nil || s.srcBehind {
			t.Errorf("after %s the session holds a second view of the file", after)
		}
		for _, tb := range s.tables {
			if tb.rows != nil && len(tb.rows.m) != 0 {
				t.Errorf("after %s %s holds %d committed rows decoded", after, tb.name, len(tb.rows.m))
			}
		}
	}
	check("opening")
	mustCommit(t, s, `BEGIN`, `UPDATE t SET a = 4 WHERE id = 2`, `COMMIT`)
	check("a transaction")
	mustCommit(t, s, `CREATE INDEX ta ON t(a)`)
	check("a schema change")
	mustCommit(t, s, `VACUUM`)
	check("a VACUUM")
	if _, err := s.CompactIfLargerThan(1); err != nil {
		t.Fatal(err)
	}
	execDB(t, path, `DELETE FROM t WHERE id = 1`)
	n--
	if _, err := s.RefreshIfStale(); err != nil {
		t.Fatal(err)
	}
	check("another connection's commit")
	mustCommit(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<9000) INSERT INTO t(a, s) SELECT i%10, 'loaded '||i FROM n`)
	n, next = n+9000, next+9000
	check("a load")
}

// TestViewBesideAVirtualTable: a rewrite cannot re-base a session that has a
// virtual table, whose stores keep their rows; its columnar view is a read of its
// own then, opened once and moved by each commit after, not once a commit.
func TestViewBesideAVirtualTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, a INT)`, `INSERT INTO t VALUES(1, 1),(2, 2)`)
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Discard()
	mustCommit(t, s, `CREATE VIRTUAL TABLE f USING fts5(c)`, `INSERT INTO f VALUES('apple')`)
	mustCommit(t, s, `CREATE INDEX ta ON t(a)`)
	var view *ReadOnlyPager
	for i := 3; i < 9; i++ {
		mustCommit(t, s, fmt.Sprintf(`INSERT INTO t VALUES(%d, %d)`, i, i))
		if got, want := render(t, s, `SELECT count(*), max(a) FROM t WHERE a > 0`), render(t, s, fmt.Sprintf(`VALUES(%d, %d)`, i, i)); got != want {
			t.Fatalf("commit %d: %s, want %s", i, got, want)
		}
		if i == 3 {
			view = s.segColumns
		}
		if view == nil || s.segColumns != view || s.segColumnsStale {
			t.Fatalf("commit %d: the view was read again", i)
		}
	}
	// A transaction does not see through it what another connection commits.
	mustCommit(t, s, `CREATE INDEX tb ON t(a, id)`)
	if err := s.Exec(`BEGIN`); err != nil {
		t.Fatal(err)
	}
	execDB(t, path, `INSERT INTO t VALUES(100, 100)`)
	if got, want := render(t, s, `SELECT count(*), max(a) FROM t WHERE a > 0`), render(t, s, `VALUES(8, 8)`); got != want {
		t.Fatalf("in a transaction %s, want %s", got, want)
	}
	if err := s.Exec(`ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RefreshIfStale(); err != nil {
		t.Fatal(err)
	}
	if got, want := render(t, s, `SELECT count(*), max(a) FROM t WHERE a > 0`), render(t, s, `VALUES(9, 100)`); got != want {
		t.Fatalf("after it %s, want %s", got, want)
	}
	if got, want := render(t, s, `SELECT count(*) FROM f WHERE f MATCH 'apple'`), render(t, s, `VALUES(1)`); got != want {
		t.Fatalf("the virtual table reads %s", got)
	}
}

// TestSpilledCommitStaysOutOfMemory: the rows of a transaction too big for memory
// do not come back into it with the view its commit moves.
func TestSpilledCommitStaysOutOfMemory(t *testing.T) {
	saved := rowSpillThreshold
	rowSpillThreshold, compactionOffForTest = 1<<20, true
	defer func() { rowSpillThreshold, compactionOffForTest = saved, false }()
	path := filepath.Join(t.TempDir(), "s.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, b BLOB)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<4000) INSERT INTO t SELECT i, x'00' FROM n`)
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Discard()
	SpilledRowsForTest()
	before := heapNow()
	mustCommit(t, s, `UPDATE t SET b = randomblob(4000 + id % 3)`)
	if SpilledRowsForTest() == 0 {
		t.Fatal("nothing spilled")
	}
	if got := heapNow() - before; got > 8<<20 {
		t.Errorf("a commit of 16 MB left %d bytes held", got)
	}
	q := `SELECT count(*), sum(length(b)) FROM t WHERE id > 0`
	want := render(t, s, `VALUES(4000, 16004000)`)
	if got := render(t, s, q); got != want {
		t.Errorf("rows %s, want %s", got, want)
	}
	mustCommit(t, s, `DELETE FROM t WHERE id = 3`)
	if got, want := render(t, s, q), render(t, s, `VALUES(3999, 16000000)`); got != want {
		t.Errorf("after a delete rows %s, want %s", got, want)
	}
}

// TestAbsorbCommitAppliesAllOrNothing: a batch the view cannot take whole
// leaves it as it was.
func TestAbsorbCommitAppliesAllOrNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, a INT)`, `INSERT INTO t VALUES(1, 1)`)
	execDB(t, path, `INSERT INTO t VALUES(2, 2)`)
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Discard()
	st := deltaStateOf(s.src)
	if st == nil {
		t.Fatal("no log to move")
	}
	live, batches := st.live[0].len(), st.batches
	put := SegDeltaRecord{Table: 0, Rowid: 9, Vals: []Value{{Typ: Null}, {Typ: Int, I: 9}}}
	if s.absorbCommit([]SegDeltaRecord{put, {Catalog: []byte{1}}}, nil, nil) {
		t.Fatal("a bad record was taken in")
	}
	if st.live[0].len() != live || st.batches != batches {
		t.Fatal("a refused batch moved the view")
	}
}
