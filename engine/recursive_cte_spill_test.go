package engine

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"testing"
	"time"
)

// TestRecursiveCTEQueueSpillMatchesMemory: a UNION ALL recursive CTE whose
// queue outgrows recQueueSpillBytes keeps its tail in a temp file. Forced to
// spill almost at once, every query must answer exactly as it does in memory:
// the same rows, values and order, across every storage class and a queue
// that grows, drains and grows again.
func TestRecursiveCTEQueueSpillMatchesMemory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.musq")
	buildDB(t, path, `CREATE TABLE edge(a INTEGER, b INTEGER)`,
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 400)
		 INSERT INTO edge SELECT i, i * 2 FROM c UNION ALL SELECT i, i * 2 + 1 FROM c`)
	queries := []string{
		// Wide frontier: breadth-first over a binary tree.
		`WITH RECURSIVE r(n, d) AS (SELECT 1, 0 UNION ALL SELECT edge.b, r.d + 1 FROM r JOIN edge ON edge.a = r.n WHERE r.d < 9)
		 SELECT n, d FROM r`,
		// Every storage class through the queue.
		`WITH RECURSIVE c(i, t, f, b, z, e) AS (
		   SELECT 1, 'x''y' || char(0, 10, 233, 128512), 2.0, x'00ff', NULL, ''
		   UNION ALL
		   SELECT i + 1, t || i, f * -1.5, b || x'7f', CASE WHEN i % 3 = 0 THEN NULL ELSE i * 9223372036854 END, e || ''
		   FROM c WHERE i < 300)
		 SELECT i, t, typeof(t), f, typeof(f), hex(b), z, typeof(z), e, typeof(e) FROM c`,
		// A bounded one: LIMIT and OFFSET over a frontier that doubles.
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT edge.b FROM c JOIN edge ON edge.a = c.i LIMIT 600 OFFSET 7) SELECT i FROM c`,
	}
	want := make([]string, len(queries))
	for i, q := range queries {
		var err error
		if want[i], err = queryDB(t, path, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	old := recQueueSpillBytes
	recQueueSpillBytes = 256
	defer func() { recQueueSpillBytes = old }()
	oldBlock := recQueueBlockBytes
	recQueueBlockBytes = 96
	defer func() { recQueueBlockBytes = oldBlock }()
	for i, q := range queries {
		recQueueSpilled = 0
		got, err := queryDB(t, path, q)
		if err != nil {
			t.Fatalf("spilled %s: %v", q, err)
		}
		if got != want[i] {
			t.Errorf("spilled answer differs for %s", q)
		}
		if recQueueSpilled == 0 {
			t.Errorf("nothing was spilled, so this compared memory with itself: %s", q)
		}
	}
}

// TestRecQueueDiskKeepsFIFOOrder drives the queue directly through every
// transition SQL reaches only by luck: growing past the threshold, draining the
// file to empty, refilling memory, and spilling again, in random interleavings
// of push and pop against a plain slice as the reference FIFO.
func TestRecQueueDiskKeepsFIFOOrder(t *testing.T) {
	old := recQueueSpillBytes
	recQueueSpillBytes = 256
	defer func() { recQueueSpillBytes = old }()
	oldBlock := recQueueBlockBytes
	recQueueBlockBytes = 96
	defer func() { recQueueBlockBytes = oldBlock }()
	rng := rand.New(rand.NewSource(5))
	q := newRecQueue(&recQueueSpec{name: "q", nCol: 2, unionAll: true}, UTF8)
	var ref [][]Value
	next := 0
	spilledBefore := recQueueSpilled
	for step := 0; step < 20000; step++ {
		if len(ref) == 0 || rng.Intn(100) < 52 {
			row := []Value{{Typ: Int, I: int64(next)}, {Typ: Text, S: []byte(fmt.Sprintf("row-%d-%s", next, string(rune('a'+next%26))))}}
			next++
			ref = append(ref, append([]Value(nil), row...))
			q.push(row)
			continue
		}
		got, ok := q.pop()
		if q.disk != nil && q.disk.err != nil {
			t.Fatalf("step %d: %v", step, q.disk.err)
		}
		if !ok {
			t.Fatalf("step %d: queue empty with %d rows expected", step, len(ref))
		}
		want := ref[0]
		ref = ref[1:]
		if got[0].I != want[0].I || string(got[1].S) != string(want[1].S) {
			t.Fatalf("step %d: popped %d %q, want %d %q", step, got[0].I, got[1].S, want[0].I, want[1].S)
		}
	}
	for len(ref) > 0 {
		got, ok := q.pop()
		if !ok || got[0].I != ref[0][0].I {
			t.Fatalf("drain: got %v %v, want %d", got, ok, ref[0][0].I)
		}
		ref = ref[1:]
	}
	if _, ok := q.pop(); ok {
		t.Fatal("queue yields a row after draining")
	}
	if recQueueSpilled == spilledBefore {
		t.Fatal("nothing was spilled")
	}
}

// TestRecQueueDiskReusesItsFile: a queue that stays long while rows pass
// through it keeps its file as large as the queue, not as everything it ever
// held, and gives the file back when it drains.
func TestRecQueueDiskReusesItsFile(t *testing.T) {
	old, oldBlock := recQueueSpillBytes, recQueueBlockBytes
	recQueueSpillBytes, recQueueBlockBytes = 256, 512
	defer func() { recQueueSpillBytes, recQueueBlockBytes = old, oldBlock }()
	q := newRecQueue(&recQueueSpec{name: "q", nCol: 2, unionAll: true}, UTF8)
	row := func(i int) []Value {
		return []Value{{Typ: Int, I: int64(i)}, {Typ: Text, S: []byte(fmt.Sprintf("payload-%09d", i))}}
	}
	const pending = 2000
	next, want := 0, 0
	for ; next < pending; next++ {
		q.push(row(next))
	}
	if q.disk == nil {
		t.Fatal("nothing was spilled")
	}
	filled := q.disk.nfile
	for range 100 * pending {
		got, ok := q.pop()
		if !ok || got[0].I != int64(want) || string(got[1].S) != string(row(want)[1].S) {
			t.Fatalf("popped %v %v, want row %d (%v)", got, ok, want, q.disk.err)
		}
		want++
		q.push(row(next))
		next++
	}
	if q.disk.nfile > filled+filled/4 { // later rowids encode a byte longer
		t.Errorf("the file grew from %d blocks to %d under a queue of constant length", filled, q.disk.nfile)
	}
	for ; want < next; want++ {
		if got, ok := q.pop(); !ok || got[0].I != int64(want) {
			t.Fatalf("drain: popped %v %v, want row %d (%v)", got, ok, want, q.disk.err)
		}
	}
	if _, ok := q.pop(); ok {
		t.Fatal("queue yields a row after draining")
	}
	if st, err := q.disk.f.f.Stat(); err != nil || st.Size() != 0 {
		t.Errorf("drained queue file: size %d, err %v, want an empty file", st.Size(), err)
	}
}

// TestRecQueueFIFOCopiesTheRow: OpRecQueuePush hands the FIFO its registers,
// not a row of its own, and the FIFO keeps its rows in one slab it compacts
// as it goes. Pushing from one reused buffer through frontiers wide and narrow,
// every row must come back as it was pushed, its subtype cleared, and the
// buffer's own subtype left alone.
func TestRecQueueFIFOCopiesTheRow(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	q := newRecQueue(&recQueueSpec{name: "q", nCol: 2, unionAll: true}, UTF8)
	buf := make([]Value, 2)
	var ref []int
	next, compacted := 0, 0
	for step := 0; step < 200000; step++ {
		grow := 30
		if step/20000%2 == 0 {
			grow = 70
		}
		if len(ref) == 0 || rng.Intn(100) < grow {
			buf[0] = Value{Typ: Int, I: int64(next), Subtype: 74}
			buf[1] = Value{Typ: Text, S: []byte(fmt.Sprint("r", next))}
			q.push(buf)
			if buf[0].Subtype != 74 {
				t.Fatal("push cleared its caller's subtype")
			}
			ref = append(ref, next)
			next++
			continue
		}
		head := q.head
		got, ok := q.pop()
		if q.head < head {
			compacted++
		}
		if !ok || len(got) != 2 || got[0].I != int64(ref[0]) || string(got[1].S) != fmt.Sprint("r", ref[0]) || got[0].Subtype != 0 {
			t.Fatalf("step %d: popped %v %v, want %d", step, got, ok, ref[0])
		}
		ref = ref[1:]
		if q.len() != len(ref) {
			t.Fatalf("step %d: len %d, want %d", step, q.len(), len(ref))
		}
	}
	if q.disk != nil {
		t.Fatal("the queue spilled, so the slab was not what answered")
	}
	if compacted == 0 {
		t.Fatal("the slab was never compacted")
	}
}

// TestRecursiveCTEStreamedQueueStaysOnDisk: a streamed recursion of more rows
// than the row cap there was, whose frontier reaches two million rows, answers
// with its queue in the temp file and a heap that does not grow with it.
func TestRecursiveCTEStreamedQueueStaysOnDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.musq")
	buildDB(t, path, `CREATE TABLE t(a)`)
	old := recQueueSpillBytes
	recQueueSpillBytes = 1 << 20
	defer func() { recQueueSpillBytes = old }()
	// The heap the earlier tests leave behind lets garbage pile up to its own
	// size before a collection; a low GOGC keeps the peak close to what is live.
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapAlloc
	var peak atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
			runtime.ReadMemStats(&ms)
			peak.Store(max(peak.Load(), ms.HeapAlloc))
		}
	}()
	got, err := queryDB(t, path, `WITH RECURSIVE x(v, i) AS (SELECT 0, 0
		UNION ALL SELECT v*2, i+1 FROM x WHERE i < 21 UNION ALL SELECT v*2+1, i+1 FROM x WHERE i < 21)
		SELECT count(*), max(v) FROM x`)
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := queryDB(t, path, `SELECT 4194303, 2097151`); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if grew := int64(peak.Load()) - int64(base); grew > 64<<20 {
		t.Errorf("heap grew by %d MiB over a queue of %d MiB", grew>>20, 2097152*120>>20)
	}
}
