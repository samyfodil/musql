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
		if at, sum, err = writeSegDeltaBatch(f, at, sum, segDeltaVersion, recs, uint32(9+i), 6, nil, nil); err != nil {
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
