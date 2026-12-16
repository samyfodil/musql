package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"testing"
)

// TestSegmentDeltaZeroTailEndsTheLog: zeros after the last batch are the
// unwritten tail, not history, and the next commit appends over them.
func TestSegmentDeltaZeroTailEndsTheLog(t *testing.T) {
	segPath := deltaFixture(t, 6, `UPDATE t SET k = 42 WHERE id = 20`)
	good := renderT(t, segPath)
	deltaPath := segDeltaPath(segPath)
	data := deltaLogical(t, segPath)
	baseCtr, basePages, err := SegmentFileBase(segPath)
	if err != nil {
		t.Fatal(err)
	}
	tailed := append(append([]byte(nil), data...), make([]byte, 4096)...)
	if err := os.WriteFile(deltaPath, tailed, 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := replaySegDelta(tailed, baseCtr, basePages, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.bytes != int64(len(data)) || st.batches != 1 {
		t.Errorf("replay reached byte %d after %d batches, want %d after 1", st.bytes, st.batches, len(data))
	}
	if got := renderT(t, segPath); got != good {
		t.Errorf("a zero tail changed the answer\n before:\n%s\n after:\n%s", good, got)
	}
	stmt := `INSERT INTO t VALUES(500,5,'over the tail')`
	execDB(t, segPath, stmt)
	want := renderT(t, noDeltaFixture(t, 6, `UPDATE t SET k = 42 WHERE id = 20`, stmt))
	if got := renderT(t, segPath); got != want {
		t.Errorf("a commit over a zero tail\n want:\n%s\n got:\n%s", want, got)
	}

	// A half-written batch inside the zeros is torn, like any other.
	torn := append(append([]byte(nil), data...), 0x40, 0, 0, 0, 0, 0, 0, 0, 0xde, 0xad)
	torn = append(torn, make([]byte, 4096)...)
	st2, err := replaySegDelta(torn, baseCtr, basePages, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st2.bytes != int64(len(data)) || st2.batches != 1 {
		t.Errorf("a torn batch in the tail: byte %d after %d batches, want %d after 1", st2.bytes, st2.batches, len(data))
	}
}

// TestSegmentDeltaEmptyBatchIsNotHistory: a zero-length batch whose trailer
// checksums correctly is still the end of the log. Without the rule it
// would replay as a commit and move the counter.
func TestSegmentDeltaEmptyBatchIsNotHistory(t *testing.T) {
	segPath := deltaFixture(t, 6, `UPDATE t SET k = 42 WHERE id = 20`)
	data := deltaLogical(t, segPath)
	baseCtr, basePages, err := SegmentFileBase(segPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := replaySegDelta(data, baseCtr, basePages, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := segDeltaLenWidth(st.version)
	b := make([]byte, w+8)
	binary.LittleEndian.PutUint32(b[w:], st.endCtr+1)
	binary.LittleEndian.PutUint32(b[w+4:], st.endPages)
	b = binary.LittleEndian.AppendUint64(b, segDeltaChecksum(st.version, b, st.cksum))
	st2, err := replaySegDelta(append(append([]byte(nil), data...), b...), baseCtr, basePages, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st2.batches != st.batches || st2.endCtr != st.endCtr {
		t.Errorf("an empty batch replayed: %d batches, counter %d; want %d, %d", st2.batches, st2.endCtr, st.batches, st.endCtr)
	}
}

// TestSegmentDeltaCreateSyncsDirectory: the commit that creates the delta
// makes its directory entry durable; later appends through the same
// descriptor need not.
func TestSegmentDeltaCreateSyncsDirectory(t *testing.T) {
	segPath := deltaFixture(t, 6)
	// The VACUUM left a written-ahead tail (none on js, deltaTailWanted);
	// without one, the commit creates it.
	if err := os.Remove(segDeltaPath(segPath)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var calls int
	orig := syncDeltaDir
	syncDeltaDir = func(p string) error { calls++; return orig(p) }
	defer func() { syncDeltaDir = orig }()
	w, err := OpenWrite(segPath)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	for i, q := range []string{`UPDATE t SET k = 1 WHERE id = 20`, `UPDATE t SET k = 2 WHERE id = 20`} {
		err := w.Exec(q)
		if err == nil {
			_, err = w.Commit()
		}
		if err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Fatalf("after commit %d the directory was synced %d times, want 1", i+1, calls)
		}
	}
}

// Two connections committing in turn each sync the directory once, through
// the descriptor each holds, not once a commit: the reopen that catches a
// connection up with the other's commit keeps its descriptor.
func TestInterleavedWritersSyncTheDirectoryOnceEach(t *testing.T) {
	if !dirSyncs {
		t.Skip("no directory sync on this platform")
	}
	path := fsyncTestDB(t)
	var ws [2]*Session
	for i := range ws {
		w, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Discard()
		ws[i] = w
	}
	n := dirSyncsOn(t, func() {
		for i := range 6 {
			w := ws[i%2]
			_, err := w.RefreshIfStale()
			if err == nil {
				err = w.Exec(fmt.Sprintf(`INSERT INTO t VALUES(%d, 'x')`, i+10))
			}
			if err == nil {
				_, err = w.Commit()
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	})
	if n != 2 {
		t.Errorf("six commits by two connections synced the directory %d times, want 2", n)
	}
}

// dirSyncsOn counts the delta directory syncs while fn runs.
func dirSyncsOn(t *testing.T, fn func()) int {
	t.Helper()
	calls := 0
	syncDeltaDir = func(p string) error { calls++; return syncDirStrict(p) }
	defer func() { syncDeltaDir = syncDirStrict }()
	fn()
	return calls
}

// noDeltaDB is fsyncTestDB at two rows, compacted and without a delta, so the
// next commit creates one.
func noDeltaDB(t *testing.T) string {
	t.Helper()
	if !dirSyncs {
		t.Skip("no directory sync on this platform")
	}
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	if _, err := CompactSegmentFile(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(segDeltaPath(path)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return path
}

// failCommit runs sql in a commit that fails with the error fail injects.
func failCommit(t *testing.T, path, sql string, fail func(error) func()) {
	t.Helper()
	eio := errors.New("injected EIO")
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Discard() })
	restore := fail(eio)
	err = w.Exec(sql)
	if err == nil {
		_, err = w.Commit()
	}
	restore()
	w.Discard()
	if !errors.Is(err, eio) {
		t.Fatalf("commit with an injected failure: %v", err)
	}
	if _, err := os.Stat(segDeltaPath(path)); err != nil {
		t.Fatalf("the delta the failed commit created: %v", err)
	}
}

// A delta left by a commit whose directory sync failed has a name a power
// loss can take back: the next commit through it syncs the directory before
// it is acknowledged, though it did not create the file.
func TestDeltaLeftByAFailedDirSyncIsDirSyncedByTheNextCommit(t *testing.T) {
	path := noDeltaDB(t)
	failCommit(t, path, `INSERT INTO t VALUES(3, 'c')`, func(eio error) func() {
		syncDeltaDir = func(string) error { return eio }
		return func() { syncDeltaDir = syncDirStrict }
	})
	if n := dirSyncsOn(t, func() { execDB(t, path, `INSERT INTO t VALUES(4, 'd')`) }); n == 0 {
		t.Error("a commit into a delta whose directory entry was never synced was acknowledged without a directory sync")
	}
}

// So is a delta left by a commit whose own sync failed after it created it.
func TestDeltaLeftByAFailedWriteIsDirSyncedByTheNextCommit(t *testing.T) {
	path := noDeltaDB(t)
	failCommit(t, path, `INSERT INTO t VALUES(3, 'c')`, func(eio error) func() {
		datasyncDelta = func(*os.File) error { return eio }
		return func() { datasyncDelta = datasyncFile }
	})
	if n := dirSyncsOn(t, func() { execDB(t, path, `INSERT INTO t VALUES(4, 'd')`) }); n == 0 {
		t.Error("a commit into a delta whose directory entry was never synced was acknowledged without a directory sync")
	}
}

// And a delta created under synchronous=OFF, which syncs nothing: the first
// durable commit into it syncs its directory.
func TestDeltaCreatedUnsyncedIsDirSyncedByTheFirstDurableCommit(t *testing.T) {
	path := noDeltaDB(t)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Discard() })
	w.NoSyncOnCommit = true
	if err := w.Exec(`INSERT INTO t VALUES(3, 'c')`); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(segDeltaPath(path)); err != nil {
		t.Fatalf("delta: %v", err)
	}
	if n := dirSyncsOn(t, func() { execDB(t, path, `INSERT INTO t VALUES(4, 'd')`) }); n == 0 {
		t.Error("a synchronous=FULL commit was acknowledged into a delta whose directory was never synced")
	}
}

// deltaLogical is segPath's delta up to the end of its last batch: the file,
// less any written-ahead tail.
func deltaLogical(t *testing.T, segPath string) []byte {
	t.Helper()
	data, err := os.ReadFile(segDeltaPath(segPath))
	if err != nil {
		t.Fatal(err)
	}
	baseCtr, basePages, err := SegmentFileBase(segPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := replaySegDelta(data, baseCtr, basePages, nil)
	if err != nil {
		t.Fatal(err)
	}
	return data[:st.bytes]
}
