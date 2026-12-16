package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/samyfodil/musql/internal/fsstamp"
)

// Where a descriptor has no stamp (the BSDs), the held delta is kept by
// comparing it with a stat of its path, so interleaved connections still sync
// the directory once rather than at every commit.
func TestWithoutDescriptorStampsInterleavedWritersSyncTheDirectoryOnce(t *testing.T) {
	if !dirSyncs {
		t.Skip("no directory sync on this platform")
	}
	ofFileStamp = func(uintptr) (int64, int64, bool, bool) { return 0, 0, false, false }
	defer func() { ofFileStamp = fsstamp.OfFile }()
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
	if n != 1 {
		t.Errorf("six commits by two connections synced the directory %d times, want 1", n)
	}
}

// An ATTACHed database's write session closes at every COMMIT; the next
// transaction's descriptor is for the same delta, whose directory entry is
// already durable, so it syncs nothing.
func TestAttachedCommitsDoNotSyncTheDirectoryEachTime(t *testing.T) {
	if !dirSyncs {
		t.Skip("no directory sync on this platform")
	}
	main := fsyncTestDB(t)
	aux := filepath.Join(t.TempDir(), "aux.musq")
	buildDB(t, aux, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`, `INSERT INTO t VALUES(1, 'a')`)
	w, err := OpenWrite(main)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	if err := w.Exec(`ATTACH '` + aux + `' AS aux`); err != nil {
		t.Fatal(err)
	}
	commit := func(i int) {
		for _, s := range []string{`BEGIN`, fmt.Sprintf(`INSERT INTO aux.t VALUES(%d, 'x')`, i), `COMMIT`} {
			if err := w.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
	}
	commit(100)
	n := dirSyncsOn(t, func() {
		for i := range 6 {
			commit(200 + i)
		}
	})
	if n != 0 {
		t.Errorf("six COMMITs into an attached db synced the directory %d times, want 0", n)
	}
}

// The record of a made-durable entry is the inode's: a delta replaced by
// another file owes its own sync.
func TestAReplacedDeltaOwesItsOwnDirectorySync(t *testing.T) {
	if !dirSyncs {
		t.Skip("no directory sync on this platform")
	}
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	execDB(t, path, `INSERT INTO t VALUES(3, 'c')`)
	if n := dirSyncsOn(t, func() { execDB(t, path, `INSERT INTO t VALUES(4, 'd')`) }); n != 0 {
		t.Fatalf("a commit through a delta already synced synced the directory %d times", n)
	}
	dp := segDeltaPath(path)
	b, err := os.ReadFile(dp)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dp); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dp, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if n := dirSyncsOn(t, func() { execDB(t, path, `INSERT INTO t VALUES(5, 'e')`) }); n != 1 {
		t.Errorf("a commit through a replaced delta synced the directory %d times, want 1", n)
	}
}

// A lock file this open creates has its directory entry synced, and an open
// that finds it does not; a sync that fails fails the open.
func TestCreatingTheLockFileSyncsTheDirectory(t *testing.T) {
	if !dirSyncs {
		t.Skip("no directory sync on this platform")
	}
	path := fsyncTestDB(t)
	os.Remove(path + segmentLockSuffix)
	calls := 0
	syncLockDir = func(string) error { calls++; return nil }
	defer func() { syncLockDir = syncDirStrict }()
	for i, want := range []int{1, 1} {
		lf, err := openSegmentLockFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lf.Close()
		if i == 0 && calls != want {
			t.Fatalf("creating the lock file synced the directory %d times, want %d", calls, want)
		}
	}
	if calls != 1 {
		t.Errorf("opening an existing lock file synced the directory: %d calls", calls)
	}
	os.Remove(path + segmentLockSuffix)
	eio := errors.New("injected EIO")
	syncLockDir = func(string) error { return eio }
	if _, err := openSegmentLockFile(path); !errors.Is(err, eio) {
		t.Errorf("open with the directory sync failing: %v, want its error", err)
	}
}

// When the first of the two unfenced stores lands and the second fails, the
// fence is stored back, so the disk and the next commit see it.
func TestAFailedFenceTakeBackStoresTheFenceAgain(t *testing.T) {
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	cur, ok := readPub(lf)
	if !ok {
		t.Fatal("no record")
	}
	fenced := cur
	fenced.fenced, fenced.fence = true, 0xfeed
	if err := pubStore(lf, fenced, BusyTimeout); err != nil {
		t.Fatal(err)
	}
	eio := errors.New("injected EIO")
	unfenced := 0
	writePubHookForTest = func(r pubRecord) error {
		if !r.fenced {
			if unfenced++; unfenced == 2 {
				return eio
			}
		}
		return nil
	}
	defer func() { writePubHookForTest = nil }()
	if err := clearFence(path, lf, fenced); !errors.Is(err, eio) {
		t.Fatalf("clearFence: %v, want the store's error", err)
	}
	if got, _ := readPub(lf); !got.fenced || got.fence != 0xfeed {
		t.Errorf("after the failed take-back the record is fenced=%v fence=%x, want the fence stored again", got.fenced, got.fence)
	}
}
