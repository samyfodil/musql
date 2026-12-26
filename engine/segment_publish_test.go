package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samyfodil/musql/internal/fsio"
	"github.com/samyfodil/musql/internal/mmapfile"
)

// A publication that fails after the batch's fsync fails the commit and leaves
// a batch no one is ever served: not by the connections still open, and not by
// the recovery once the last of them closes. No connection can hold the
// publication byte there (a locking-mode holder waits for the commit byte), so
// a raw lock stands in, held past BusyTimeout: the store waits that long
// whatever the session's busy timeout, since nothing it can meet is a long hold.
func TestFailedPublishAfterSyncIsNeverServed(t *testing.T) {
	defer func(d time.Duration) { BusyTimeout = d }(BusyTimeout)
	BusyTimeout = 300 * time.Millisecond
	path := fsyncTestDB(t)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Discard() })
	if err := w.Exec(`PRAGMA busy_timeout=100`); err != nil {
		t.Fatal(err)
	}
	held, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { held.Discard() })
	inSync, release := blockDeltaSync(t, datasyncFile)
	done := startCommit(w, `INSERT INTO t VALUES(2, 'b')`)
	waitSync(t, inSync, done)
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := acquireLock(lf, segPubByte, 1, false, time.Second); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	close(release)
	cerr := <-done
	if cerr == nil {
		t.Fatal("commit succeeded with its publication held off")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("publication waited %v, want BusyTimeout (300ms)", took)
	}
	releaseLock(lf, segPubByte, 1)
	if _, err := held.RefreshIfStale(); err != nil {
		t.Fatal(err)
	}
	if got := fsyncIDs(t, held); got != "1" {
		t.Errorf("after the failed publication, ids %q, want 1", got)
	}
	held.Discard()
	w.Discard()
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1" {
		t.Errorf("commit failed (%v) but after the last connection closed, ids %q, want 1", cerr, got)
	}
}

// A connection entering locking_mode=exclusive while another's commit is
// between its fsync and its publication waits for the publication, as C's
// SHARED is not granted inside a writer's EXCLUSIVE: taking the publication
// byte then would fail a commit whose batch is already on disk.
func TestLockingModeSharedWaitsForAnInFlightCommit(t *testing.T) {
	path := fsyncTestDB(t)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Discard()
	inSync, release := blockDeltaSync(t, datasyncFile)
	done := startCommit(w, `INSERT INTO t VALUES(2, 'b')`)
	waitSync(t, inSync, done)
	held := make(chan error, 1)
	go func() { held <- s.HoldLockingMode(false) }()
	select {
	case err := <-held:
		close(release)
		<-done
		t.Fatalf("locking mode's SHARED granted during a commit's fsync (%v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := <-held; err != nil {
		t.Fatalf("locking mode after the commit: %v", err)
	}
	if _, err := s.RefreshIfStale(); err != nil {
		t.Fatal(err)
	}
	if got := fsyncIDs(t, s); got != "1,2" {
		t.Errorf("locking-mode reader sees %q, want 1,2", got)
	}
	s.ReleaseLockingMode()
}

func copyFormatFixture(t *testing.T, version string) string {
	path := filepath.Join(t.TempDir(), "old.musq")
	for _, suffix := range []string{"", segDeltaSuffix} {
		data, err := os.ReadFile(filepath.Join("..", "driver", "testdata", "format", version, "fixture.musq"+suffix))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func kindsCount(t *testing.T, s *Session) int64 {
	t.Helper()
	_, rows, err := s.Query(`SELECT count(*) FROM kinds WHERE id >= 100`, nil)
	if err != nil {
		t.Fatal(err)
	}
	return rows[0][0].I
}

// A session opened on a version 9 file, which another connection then
// compacts into the publication's version without moving its counter, commits
// under the publication: its commit is published, seen by the next connection,
// and not written over by the next commit.
func TestCommitAfterPromotionToThePublication(t *testing.T) {
	for _, tc := range []struct {
		name          string
		refresh, tail bool
	}{
		{"refreshed", true, false},
		{"unrefreshed", false, false},
		{"tail", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := copyFormatFixture(t, "v9")
			a, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Discard()
			b, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { b.Discard() })
			if !tc.tail {
				b.maxSize = 1 << 40 // as PRAGMA max_size: no written-ahead tail
			}
			did, err := b.CompactIfLargerThan(0)
			if err != nil || !did {
				t.Fatalf("compact: %v %v", did, err)
			}
			b.Discard()
			if v, _, _, _ := segHead(path); v != segFileVersion {
				t.Fatalf("version after compaction %d", v)
			}
			if tc.refresh {
				if _, err := a.RefreshIfStale(); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.Exec(`INSERT INTO kinds(id) VALUES (100)`); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Commit(); err != nil {
				t.Fatalf("a's commit: %v", err)
			}
			c, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { c.Discard() })
			if n := kindsCount(t, c); n != 1 {
				t.Errorf("a new connection after a's commit sees %d rows, want 1", n)
			}
			if err := c.Exec(`INSERT INTO kinds(id) VALUES (101)`); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Commit(); err != nil {
				t.Fatalf("c's commit: %v", err)
			}
			c.Discard()
			a.Discard()
			d, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Discard()
			if n := kindsCount(t, d); n != 2 {
				t.Errorf("after both commits returned success, %d of the 2 rows survive", n)
			}
		})
	}
}

// A record left at "replacement in progress" (end -1, as a failed install
// leaves it) is recovered by a session that holds the writer byte itself
// (BEGIN IMMEDIATE), under that lock: OFD locks conflict between descriptors,
// so taking the byte again on another would wait for itself.
func TestRefreshRecoversUnderItsOwnWriterByte(t *testing.T) {
	path := fsyncTestDB(t)
	a, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Discard()
	if err := a.Exec(`PRAGMA busy_timeout=200`); err != nil {
		t.Fatal(err)
	}
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := readPub(lf)
	if err := pubStore(lf, pubRecord{gen: cur.gen + 1, end: -1}, BusyTimeout); err != nil {
		t.Fatal(err)
	}
	lf.Close()
	if err := a.BeginWriteTxn(false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RefreshIfStale(); err != nil {
		t.Fatalf("refresh under its own writer byte: %v", err)
	}
	if got := fsyncIDs(t, a); got != "1" {
		t.Errorf("ids %q, want 1", got)
	}
	a.EndWriteTxn()
}

// A publication stored fenced -- by a writer that could not zero the batch it
// failed to publish -- is not extended by the recovery once every connection
// has closed, and the next commit, written over that batch, is served.
func TestFencedPublicationIsNeverExtended(t *testing.T) {
	path := fsyncTestDB(t)
	unpublishedBatch(t, path, `INSERT INTO t VALUES(2, 'b')`)
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := readPub(lf)
	cur.fenced = true
	if err := pubStore(lf, cur, BusyTimeout); err != nil {
		t.Fatal(err)
	}
	lf.Close()
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Discard() })
	if got := fsyncIDs(t, r); got != "1" {
		t.Errorf("after the last connection closed, ids %q, want 1", got)
	}
	if err := r.Exec(`INSERT INTO t VALUES(3, 'c')`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit(); err != nil {
		t.Fatal(err)
	}
	r.Discard()
	r, err = OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,3" {
		t.Errorf("after the next commit, ids %q, want 1,3", got)
	}
}

// A compaction holds readers off for its rename alone: while it syncs the
// file it built, and the directory after the rename, a new connection opens
// and a held one refreshes within a busy timeout far shorter than either sync,
// and both read every row.
func TestReadersDoNotWaitForACompactionsSyncs(t *testing.T) {
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	held, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Discard()
	if err := held.Exec(`PRAGMA busy_timeout=50`); err != nil {
		t.Fatal(err)
	}
	type syncCall struct {
		kind    string
		release chan struct{}
	}
	calls := make(chan syncCall)
	hold := func(kind string) {
		c := syncCall{kind, make(chan struct{})}
		calls <- c
		<-c.release
	}
	syncSegFile = func(p string) error { hold("file"); return fsyncSegFile(p) }
	syncDir = func(p string) error { hold("dir"); return syncDirStrict(p) }
	defer func() { syncSegFile, syncDir = fsyncSegFile, syncDirStrict }()
	done := make(chan error, 1)
	go func() {
		_, err := CompactSegmentFile(path)
		done <- err
	}()
	read := func(when string) {
		t.Helper()
		r, err := OpenWriteWait(path, 50*time.Millisecond)
		if err != nil {
			t.Errorf("opening %s: %v", when, err)
			return
		}
		defer r.Discard()
		if got := fsyncIDs(t, r); got != "1,2" {
			t.Errorf("a new connection %s reads %q, want 1,2", when, got)
		}
		if _, err := held.RefreshIfStale(); err != nil {
			t.Errorf("refreshing %s: %v", when, err)
		} else if got := fsyncIDs(t, held); got != "1,2" {
			t.Errorf("a held connection %s reads %q, want 1,2", when, got)
		}
	}
	for want := []string{"file", "dir", "dir"}; len(want) > 0; want = want[1:] {
		var c syncCall
		select {
		case c = <-calls:
		case err := <-done:
			t.Fatalf("compaction ended (%v) before its %s sync", err, want[0])
		}
		if c.kind != want[0] {
			t.Fatalf("sync of the %s, want the %s", c.kind, want[0])
		}
		read("during the compaction's " + c.kind + " sync")
		close(c.release)
	}
	if err := <-done; err != nil {
		t.Fatalf("compaction: %v", err)
	}
	if _, err := os.Stat(segDeltaPath(path)); !os.IsNotExist(err) {
		t.Errorf("the delta is still there after the compaction: %v", err)
	}
}

// storeReplacementInProgress stores the record a replacement that stopped
// after its first store leaves: a new generation, end -1.
func storeReplacementInProgress(t *testing.T, path string) {
	t.Helper()
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	cur, _ := readPub(lf)
	if err := pubStore(lf, pubRecord{gen: cur.gen + 1, end: -1}, BusyTimeout); err != nil {
		t.Fatal(err)
	}
}

// A connection holding locking_mode=exclusive's SHARED lock, which holds the
// publication byte shared, refreshes over a record a stopped replacement left:
// it recovers through its own lock file instead of waiting for itself, and
// another connection opens after it.
func TestLockingModeReaderRecoversAStaleRecord(t *testing.T) {
	path := fsyncTestDB(t)
	a, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Discard()
	if err := a.Exec(`PRAGMA busy_timeout=300`); err != nil {
		t.Fatal(err)
	}
	storeReplacementInProgress(t, path)
	if err := a.HoldLockingMode(false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RefreshIfStale(); err != nil {
		t.Fatalf("locking-mode reader refreshing over a stale record: %v", err)
	}
	if got := fsyncIDs(t, a); got != "1" {
		t.Errorf("ids %q, want 1", got)
	}
	b, err := OpenWriteWait(path, 300*time.Millisecond)
	if err != nil {
		t.Fatalf("another connection opening beside the locking-mode reader: %v", err)
	}
	t.Cleanup(func() { b.Discard() })
	b.Discard()
}

// A recovery run under BEGIN IMMEDIATE inside locking_mode=exclusive's SHARED
// lock stores through the lock file that holds the publication byte shared:
// the hold survives it, so once the write transaction ends another
// connection's commit is still refused, as C's SHARED refuses its EXCLUSIVE.
func TestLockingModeHoldSurvivesARecovery(t *testing.T) {
	path := fsyncTestDB(t)
	a, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Discard()
	if err := a.Exec(`PRAGMA busy_timeout=300`); err != nil {
		t.Fatal(err)
	}
	b, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Discard()
	if err := b.Exec(`PRAGMA busy_timeout=300`); err != nil {
		t.Fatal(err)
	}
	if err := a.HoldLockingMode(false); err != nil {
		t.Fatal(err)
	}
	// Through a's own descriptor: it holds the publication byte shared, so
	// another could not store.
	cur, _ := readPub(a.lockFile)
	if err := writePub(a.lockFile, pubRecord{gen: cur.gen + 1, end: -1}); err != nil {
		t.Fatal(err)
	}
	if err := a.BeginWriteTxn(false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RefreshIfStale(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	a.EndWriteTxn()
	if !a.pubShared {
		t.Fatal("the locking mode no longer says it holds the publication byte")
	}
	if err := b.Exec(`INSERT INTO t VALUES(6, 'y')`); err != nil {
		return // refused at the statement: what is wanted
	}
	if _, err := b.Commit(); err == nil {
		t.Error("another connection committed under the locking mode's SHARED lock")
	}
}

// PRAGMA busy_timeout=0 means try once: a commit against a connection holding
// locking_mode=exclusive's SHARED lock is refused before it writes or syncs
// anything, at once, not after the global busy timeout.
func TestZeroBusyTimeoutCommitRefusedBeforeItWrites(t *testing.T) {
	path := fsyncTestDB(t)
	a, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Discard()
	b, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Discard()
	if err := b.Exec(`PRAGMA busy_timeout=0`); err != nil {
		t.Fatal(err)
	}
	if err := a.HoldLockingMode(false); err != nil {
		t.Fatal(err)
	}
	synced := 0
	datasyncDelta = func(f *os.File) error { synced++; return datasyncFile(f) }
	defer func() { datasyncDelta = datasyncFile }()
	if err := b.Exec(`INSERT INTO t VALUES(5, 'x')`); err != nil {
		return
	}
	start := time.Now()
	_, cerr := b.Commit()
	took := time.Since(start)
	if cerr == nil {
		t.Fatal("committed under the locking mode's SHARED lock")
	}
	if took > time.Second || synced > 0 {
		t.Errorf("a busy_timeout=0 commit synced its batch %d times and failed after %v", synced, took)
	}
}

// A compaction that stops after publishing its file and before removing the
// old delta (the old delta's inode is linked aside at its first directory sync
// and put back after) leaves that inode at the delta's path, mapped by a
// session holding a read transaction on the old generation. The next commit
// replaces it rather than writing its header and batch into it, so the held
// transaction goes on reading what it read.
func TestCommitNeverWritesIntoAnotherFilesDelta(t *testing.T) {
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb')`)
	held, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Discard()
	if err := held.Exec(`BEGIN`); err != nil {
		t.Fatal(err)
	}
	rows := func(s *Session) string {
		_, rows, err := s.Query(`SELECT group_concat(id||':'||v) FROM t`, nil)
		if err != nil {
			return "error: " + err.Error()
		}
		return string(rows[0][0].S)
	}
	before := rows(held)
	dpath := segDeltaPath(path)
	aside := dpath + ".aside"
	linked := false
	syncDir = func(p string) error {
		if !linked {
			linked = true
			if err := os.Link(dpath, aside); err != nil {
				t.Errorf("link: %v", err)
			}
		}
		return syncDirStrict(p)
	}
	defer func() { syncDir = syncDirStrict }()
	if did, err := CompactSegmentFile(path); err != nil || !did {
		t.Fatalf("compact: %v %v", did, err)
	}
	syncDir = syncDirStrict
	if err := os.Rename(aside, dpath); err != nil {
		t.Fatal(err)
	}
	execDB(t, path, `INSERT INTO t VALUES(3, 'zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz')`)
	if after := rows(held); after != before {
		t.Errorf("a held read transaction's rows changed under it: %q -> %q", before, after)
	}
	if err := held.Exec(`COMMIT`); err != nil {
		t.Fatal(err)
	}
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,2,3" {
		t.Errorf("ids %q, want 1,2,3", got)
	}
}

// A crash between a compaction's rename and its final store leaves the new
// file, the old delta, and a record saying a replacement is in progress. The
// old delta names the old file, so it is no log of the new one, which holds
// every row: the next open serves the file alone.
func TestOpenAfterACrashBetweenRenameAndPublication(t *testing.T) {
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	dpath := segDeltaPath(path)
	aside := dpath + ".aside"
	if err := os.Link(dpath, aside); err != nil {
		t.Fatal(err)
	}
	if did, err := CompactSegmentFile(path); err != nil || !did {
		t.Fatalf("compact: %v %v", did, err)
	}
	if err := os.Rename(aside, dpath); err != nil {
		t.Fatal(err)
	}
	storeReplacementInProgress(t, path)
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatalf("open after the crash: %v", err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,2" {
		t.Errorf("ids %q, want 1,2", got)
	}
	if err := r.Exec(`INSERT INTO t VALUES(3, 'c')`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := fsyncIDs(t, r); got != "1,2,3" {
		t.Errorf("after a commit, ids %q, want 1,2,3", got)
	}
}

// A replacement that begins over a fenced publication and stops before it
// installs anything leaves no publication for the recovery to stop at: the
// fenced batch is zeroed before it begins, so that recovery does not serve the
// failed commit.
func TestStoppedReplacementNeverServesAFencedBatch(t *testing.T) {
	path := fsyncTestDB(t)
	unpublishedBatch(t, path, `INSERT INTO t VALUES(2, 'b')`)
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := readPub(lf)
	cur.fenced = true
	if err := pubStore(lf, cur, BusyTimeout); err != nil {
		t.Fatal(err)
	}
	lf.Close()
	stop := errors.New("stopped")
	if err := withSegmentWriteLock(path, func(lf *os.File) error {
		return pubReplace(path, lf, func() error { return stop })
	}); !errors.Is(err, stop) {
		t.Fatalf("replacement: %v", err)
	}
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1" {
		t.Errorf("ids %q, want 1", got)
	}
}

// Readers never fail a commit: under PRAGMA busy_timeout=0, connections that
// only load the publication, as every read and refresh does, take no lock a
// commit waits for, so no commit beside them fails, before its fsync or after.
func TestReadersNeverFailABusyTimeoutZeroCommit(t *testing.T) {
	for _, readers := range []int{1, 4} {
		t.Run(fmt.Sprint(readers), func(t *testing.T) {
			path := fsyncTestDB(t)
			w, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { w.Discard() })
			defer func() { w.Discard() }()
			if err := w.Exec(`PRAGMA busy_timeout=0`); err != nil {
				t.Fatal(err)
			}
			var stop atomic.Bool
			var wg sync.WaitGroup
			for range readers {
				lf, err := openSegmentLockFile(path)
				if err != nil {
					t.Fatal(err)
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer lf.Close()
					for !stop.Load() {
						pubLoad(lf)
					}
				}()
			}
			fails := 0
			var first error
			for i := range 300 {
				if err := w.Exec(fmt.Sprintf(`INSERT INTO t VALUES(%d, 'x')`, 100+i)); err != nil {
					t.Fatal(err)
				}
				if _, err := w.Commit(); err != nil {
					if fails++; first == nil {
						first = err
					}
					w.Discard()
					if w, err = OpenWrite(path); err != nil {
						t.Fatal(err)
					}
					if err := w.Exec(`PRAGMA busy_timeout=0`); err != nil {
						t.Fatal(err)
					}
				}
			}
			stop.Store(true)
			wg.Wait()
			if fails > 0 {
				t.Errorf("%d of 300 commits failed beside readers; first: %v", fails, first)
			}
		})
	}
}

// A segment file older than the delta beside it -- an older file put back, a
// compaction's rename that never reached the disk, a copy taken across a
// compaction -- is refused: the delta holds acknowledged commits the file
// lacks. Neither an open's recovery, nor a reader of a record publishing the
// file alone, nor a commit serves the file alone or replaces the delta.
func TestOldFileBesideNewerDeltaIsRefused(t *testing.T) {
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if did, err := CompactSegmentFile(path); err != nil || !did {
		t.Fatalf("compact: %v %v", did, err)
	}
	execDB(t, path, `INSERT INTO t VALUES(3, 'c')`)
	compacted, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dpath := segDeltaPath(path)
	delta, err := os.ReadFile(dpath)
	if err != nil {
		t.Fatal(err)
	}
	putFile := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(path+".tmp", b, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	putFile(old)
	if r, err := OpenWrite(path); !errors.Is(err, errDeltaNotForThisFile) {
		if err == nil {
			t.Errorf("opened, ids %q", fsyncIDs(t, r))
			r.Discard()
		}
		t.Fatalf("open beside a newer delta: %v, want errDeltaNotForThisFile", err)
	}

	// A record publishing the old file alone, with the lifetime live so no
	// recovery runs: the reader refuses the delta rather than ignoring it.
	_, ctr, pages, err := segHead(path)
	if err != nil {
		t.Fatal(err)
	}
	alone := pubRecord{gen: 7, endCtr: ctr, endPages: pages, baseCtr: ctr, basePages: pages}
	live, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if err := acquireLock(live, segLiveByte, 1, false, BusyTimeout); err != nil {
		t.Fatal(err)
	}
	if err := withSegmentWriteLock(path, func(lf *os.File) error { return pubStore(lf, alone, BusyTimeout) }); err != nil {
		t.Fatal(err)
	}
	if r, err := OpenWrite(path); !errors.Is(err, errDeltaNotForThisFile) {
		if err == nil {
			t.Errorf("opened, ids %q", fsyncIDs(t, r))
			r.Discard()
		}
		t.Errorf("read beside a newer delta: %v, want errDeltaNotForThisFile", err)
	}
	recs := []SegDeltaRecord{{Table: 0, Rowid: 4, Vals: []Value{{Typ: Null}, {Typ: Text, S: []byte("d")}}}}
	if err := withSegmentWriteLock(path, func(lf *os.File) error {
		return appendSegmentDeltaAt(path, ctr, pages, recs, ctr+1, pages, nil, syncNormal, true)
	}); !errors.Is(err, errDeltaNotForThisFile) {
		t.Errorf("commit beside a newer delta: %v, want errDeltaNotForThisFile", err)
	}
	releaseLock(live, segLiveByte, 1)
	if now, err := os.ReadFile(dpath); err != nil || string(now) != string(delta) {
		t.Fatalf("the newer delta changed (%v)", err)
	}

	putFile(compacted)
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,2,3" {
		t.Errorf("the file the delta names put back: ids %q, want 1,2,3", got)
	}
}

// A writer that died between its write and its publication, with another
// connection live: a replacement that stops before installing anything
// publishes no end, and the recovery after it replays the whole log -- which
// stops at the zeros the replacement wrote past the published end, so the dead
// writer's batch is not served while a connection is live.
func TestStoppedReplacementNeverServesADeadWritersBatch(t *testing.T) {
	path := fsyncTestDB(t)
	held, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Discard()
	unpublishedBatch(t, path, `INSERT INTO t VALUES(2, 'b')`)
	stop := errors.New("stopped")
	if err := withSegmentWriteLock(path, func(lf *os.File) error {
		return pubReplace(path, lf, func() error { return stop })
	}); !errors.Is(err, stop) {
		t.Fatalf("replacement: %v", err)
	}
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1" {
		t.Errorf("with a connection live, ids %q after a stopped replacement, want 1", got)
	}
	if err := r.Exec(`INSERT INTO t VALUES(3, 'c')`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := fsyncIDs(t, r); got != "1,3" {
		t.Errorf("after a commit, ids %q, want 1,3", got)
	}
}

// A stale delta left beside a compacted file that cannot be renamed over --
// on Windows, a handle held open elsewhere -- is written in place where no
// delta is mapped, so commits go on; where deltas are mapped, the commit fails
// rather than write into it, and nothing is lost.
func TestStaleDeltaHeldOpenStillTakesCommits(t *testing.T) {
	for _, writable := range []bool{true, false} {
		t.Run(fmt.Sprint(writable), func(t *testing.T) {
			path := fsyncTestDB(t)
			execDB(t, path, `INSERT INTO t VALUES(2, 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb')`)
			dpath := segDeltaPath(path)
			stale, err := os.ReadFile(dpath)
			if err != nil {
				t.Fatal(err)
			}
			if did, err := CompactSegmentFile(path); err != nil || !did {
				t.Fatalf("compact: %v %v", did, err)
			}
			if err := os.WriteFile(dpath, stale, 0o644); err != nil {
				t.Fatal(err)
			}
			held := errors.New("held open")
			renameOverStaleDelta = func(string, uint32, uint32) error { return held }
			staleDeltaWritable = func(err error) bool { return writable && errors.Is(err, held) }
			defer func() {
				renameOverStaleDelta = func(segPath string, ctr, pages uint32) error { return writeDeltaTail(segPath, ctr, pages, 0) }
				staleDeltaWritable = func(err error) bool { return !mmapfile.CanMapAt && fsio.HeldOpen(err) }
			}()
			w, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { w.Discard() })
			if err := w.Exec(`INSERT INTO t VALUES(3, 'c')`); err != nil {
				t.Fatal(err)
			}
			_, cerr := w.Commit()
			w.Discard()
			want := "1,2,3"
			if !writable {
				want = "1,2"
				if !errors.Is(cerr, held) {
					t.Errorf("commit: %v, want the rename's error", cerr)
				}
			} else if cerr != nil {
				t.Fatalf("commit: %v", cerr)
			}
			r, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Discard()
			if got := fsyncIDs(t, r); got != want {
				t.Errorf("ids %q, want %s", got, want)
			}
		})
	}
}

// A rewrite commit (CREATE TABLE) under PRAGMA busy_timeout=0 is not failed
// by readers that hold the pin only while they read the files.
func TestReadersNeverFailABusyTimeoutZeroRewrite(t *testing.T) {
	path := fsyncTestDB(t)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Discard() })
	defer func() { w.Discard() }()
	if err := w.Exec(`PRAGMA busy_timeout=0`); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				CommitState(path, func(CommitInfo) error { return nil })
			}
		}()
	}
	fails := 0
	var first error
	for i := range 40 {
		if err := w.Exec(fmt.Sprintf(`CREATE TABLE t%d(x)`, i)); err != nil {
			if fails++; first == nil {
				first = err
			}
			w.Discard()
			if w, err = OpenWrite(path); err != nil {
				t.Fatal(err)
			}
			if err := w.Exec(`PRAGMA busy_timeout=0`); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if _, err := w.Commit(); err != nil {
			if fails++; first == nil {
				first = err
			}
		}
	}
	stop.Store(true)
	wg.Wait()
	if fails > 0 {
		t.Errorf("%d of 40 CREATE TABLEs failed beside readers; first: %v", fails, first)
	}
}

// An install whose rename fails leaves the database as it was: path's delta,
// holding acknowledged commits, is removed only once the new file is in.
func TestInstallThatFailsItsRenameKeepsTheDelta(t *testing.T) {
	shm, err := os.MkdirTemp("/dev/shm", "musql-install-")
	if err != nil {
		t.Skip("no /dev/shm")
	}
	defer os.RemoveAll(shm)
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	other := filepath.Join(t.TempDir(), "src.musq")
	buildDB(t, other, `CREATE TABLE u(x)`)
	b, err := os.ReadFile(other)
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(shm, "src.musq") // another file system: the rename fails
	if err := os.WriteFile(src, b, 0o644); err != nil {
		t.Fatal(err)
	}
	var ctr uint32
	if err := CommitState(path, func(c CommitInfo) error { ctr = c.Counter; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := InstallSegmentFile(path, src, ctr); err == nil {
		t.Skip("the rename across file systems succeeded")
	}
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,2" {
		t.Errorf("after an install that failed, ids %q, want 1,2", got)
	}
}

// pubSlots is the lock file's two record slots as they stand.
func pubSlots(t *testing.T, f *os.File) []byte {
	t.Helper()
	b := make([]byte, 2*pubSlotSize)
	if n, err := fsio.ReadAt(f, b, pubSlotOff); n < len(b) {
		t.Fatalf("read the record slots: %d bytes, %v", n, err)
	}
	return b
}

// restorePubSlots puts the lock file's record slots back to b, as a power
// loss leaves a lock file whose later stores never reached the disk.
func restorePubSlots(t *testing.T, path string, b []byte) {
	t.Helper()
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if _, err := fsio.WriteAt(lf, b, pubSlotOff); err != nil {
		t.Fatal(err)
	}
}

// fencedCommit runs sql in a commit whose fsync fails and whose batch cannot
// be zeroed after, so it is fenced, and returns the record slots it left and
// the fence.
func fencedCommit(t *testing.T, path, sql string) ([]byte, uint64) {
	t.Helper()
	eio := errors.New("injected EIO")
	datasyncDelta = func(*os.File) error { return eio }
	datasyncUnpublish = func(*os.File) error { return eio }
	w, err := OpenWrite(path)
	if err == nil {
		if err = w.Exec(sql); err == nil {
			_, err = w.Commit()
		}
	}
	datasyncDelta, datasyncUnpublish = datasyncFile, datasyncFile
	if w != nil {
		w.Discard()
	}
	if !errors.Is(err, eio) {
		t.Fatalf("commit with its syncs failing: %v, want the sync's error", err)
	}
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	r, ok := readPub(lf)
	if !ok || !r.fenced || r.fence == 0 {
		t.Fatalf("after the failed commit, record %+v, want it fenced naming its batch", r)
	}
	return pubSlots(t, lf), r.fence
}

// A fence names the batch it fences: a lock file left at a fenced record --
// by a power loss, its later stores never synced, or by a stale copy -- does
// not stop the recovery at a different batch acknowledged in its place.
func TestAFenceStopsOnlyAtItsOwnBatch(t *testing.T) {
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	slots, _ := fencedCommit(t, path, `INSERT INTO t VALUES(3, 'c')`)
	execDB(t, path, `INSERT INTO t VALUES(4, 'd')`)
	restorePubSlots(t, path, slots)
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,2,4" {
		t.Errorf("ids %q, want 1,2,4: the acknowledged commit past the fence", got)
	}
}

// A commit retried after it was fenced writes the very batch the fence names.
// It takes the fence back, the lock file synced, before it writes, so the
// lock file a power loss leaves -- as of its last sync -- does not fence the
// acknowledged retry.
func TestARetryOfAFencedCommitSurvivesPowerLoss(t *testing.T) {
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	disk, fence := fencedCommit(t, path, `INSERT INTO t VALUES(3, 'c')`)
	syncLockFile = func(f *os.File) error {
		disk = pubSlots(t, f)
		return fsyncFile(f, false)
	}
	defer func() { syncLockFile = func(f *os.File) error { return fsyncFile(f, false) } }()
	execDB(t, path, `INSERT INTO t VALUES(3, 'c')`)
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := readPub(lf)
	lf.Close()
	if cur.cksum != fence {
		t.Fatalf("the retry's batch ends with %x, the fenced one with %x: not the same batch", cur.cksum, fence)
	}
	restorePubSlots(t, path, disk)
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,2,3" {
		t.Errorf("ids %q, want 1,2,3: the acknowledged retry", got)
	}
}

// A retry of a fenced commit whose taking back of the fence could not sync
// the lock file: the disk may still fence the batch the retry writes again,
// so the fence stays for the commit after, which takes it back synced before
// it writes. The lock file a power loss leaves -- as of its last sync --
// does not fence the acknowledged retry.
func TestARetryAfterAFailedFenceSyncSurvivesPowerLoss(t *testing.T) {
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	disk, fence := fencedCommit(t, path, `INSERT INTO t VALUES(3, 'c')`)
	eio := errors.New("injected EIO")
	syncLockFile = func(*os.File) error { return eio }
	defer func() { syncLockFile = func(f *os.File) error { return fsyncFile(f, false) } }()
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Discard() })
	err = w.Exec(`INSERT INTO t VALUES(3, 'c')`)
	if err == nil {
		_, err = w.Commit()
	}
	w.Discard()
	if !errors.Is(err, eio) {
		t.Fatalf("commit with the lock file's sync failing: %v, want the sync's error", err)
	}
	syncLockFile = func(f *os.File) error {
		disk = pubSlots(t, f)
		return fsyncFile(f, false)
	}
	execDB(t, path, `INSERT INTO t VALUES(3, 'c')`)
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := readPub(lf)
	lf.Close()
	if cur.cksum != fence {
		t.Fatalf("the retry's batch ends with %x, the fenced one with %x: not the same batch", cur.cksum, fence)
	}
	restorePubSlots(t, path, disk)
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,2,3" {
		t.Errorf("ids %q, want 1,2,3: the acknowledged retry", got)
	}
}

// A fence is synced: a power loss that keeps a failed commit's batch, and
// loses the zeros that could not be synced over it, leaves the lock file
// fencing that batch, not at the record before it, which the recovery after
// the last connection would extend over the batch.
func TestAFailedCommitsFenceSurvivesPowerLoss(t *testing.T) {
	path := fsyncTestDB(t)
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	disk := pubSlots(t, lf)
	lf.Close()
	syncLockFile = func(f *os.File) error {
		disk = pubSlots(t, f)
		return fsyncFile(f, false)
	}
	defer func() { syncLockFile = func(f *os.File) error { return fsyncFile(f, false) } }()
	dpath := segDeltaPath(path)
	var batch []byte
	eio := errors.New("injected EIO")
	datasyncDelta = func(*os.File) error {
		batch, _ = os.ReadFile(dpath)
		return eio
	}
	datasyncUnpublish = func(*os.File) error { return eio }
	w, err := OpenWrite(path)
	if err == nil {
		if err = w.Exec(`INSERT INTO t VALUES(3, 'c')`); err == nil {
			_, err = w.Commit()
		}
	}
	datasyncDelta, datasyncUnpublish = datasyncFile, datasyncFile
	if w != nil {
		w.Discard()
	}
	if !errors.Is(err, eio) || batch == nil {
		t.Fatalf("commit with its syncs failing: %v, want the sync's error", err)
	}
	if err := os.WriteFile(dpath, batch, 0o644); err != nil {
		t.Fatal(err)
	}
	restorePubSlots(t, path, disk)
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,2" {
		t.Errorf("ids %q, want 1,2: the failed commit was served", got)
	}
}

// A connection under PRAGMA locking_mode=exclusive commits its own BEGIN
// IMMEDIATE transaction, at both file versions, and still keeps another
// connection's commit out after it.
func TestLockingModeExclusiveThenBeginImmediateCommits(t *testing.T) {
	for _, tc := range []struct{ name, insert, other string }{
		{"v10", `INSERT INTO t VALUES(2, 'b')`, `INSERT INTO t VALUES(3, 'c')`},
		{"v9", `INSERT INTO kinds(id) VALUES (100)`, `INSERT INTO kinds(id) VALUES (101)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := fsyncTestDB(t)
			if tc.name == "v9" {
				path = copyFormatFixture(t, "v9")
			}
			s, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Discard()
			for _, q := range []string{`PRAGMA busy_timeout=200`, `PRAGMA locking_mode=exclusive`} {
				if err := s.Exec(q); err != nil {
					t.Fatal(q, err)
				}
			}
			if tc.name == "v9" {
				kindsCount(t, s)
			} else {
				fsyncIDs(t, s)
			}
			if s.segLockFile == nil {
				t.Fatal("locking_mode=exclusive took no lock")
			}
			if err := s.BeginWriteTxn(false); err != nil {
				t.Fatal(err)
			}
			if err := s.Exec(tc.insert); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Commit(); err != nil {
				t.Fatalf("its own commit: %v", err)
			}
			o, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer o.Discard()
			if err := o.Exec(`PRAGMA busy_timeout=50`); err != nil {
				t.Fatal(err)
			}
			oerr := o.Exec(tc.other)
			if oerr == nil {
				_, oerr = o.Commit()
			}
			if !errors.Is(oerr, ErrBusy) {
				t.Errorf("another connection's commit beside the held lock: %v, want BUSY", oerr)
			}
		})
	}
}

// A commit whose delta's name is not yet durable -- a delta it creates, or a
// fresh one it renames over a stale one -- and a rewrite, whose file's name
// is not, report a directory sync that fails rather than acknowledge what a
// power loss can take back. The appends publish nothing; the rewrite's file
// is in place.
func TestDirectorySyncFailureFailsTheCommit(t *testing.T) {
	eio := errors.New("injected EIO")
	for _, tc := range []struct{ name, sql, want string }{
		{"created", `INSERT INTO t VALUES(3, 'c')`, "1,2"},
		{"stale", `INSERT INTO t VALUES(3, 'c')`, "1,2"},
		{"rewrite", `CREATE TABLE u(x)`, "1,2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := fsyncTestDB(t)
			execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
			dpath := segDeltaPath(path)
			stale, err := os.ReadFile(dpath)
			if err != nil {
				t.Fatal(err)
			}
			if did, err := CompactSegmentFile(path); err != nil || !did {
				t.Fatalf("compact: %v %v", did, err)
			}
			switch tc.name {
			case "created":
				if err := os.Remove(dpath); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			case "stale":
				if err := os.WriteFile(dpath, stale, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			w, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { w.Discard() })
			syncDeltaDir = func(string) error { return eio }
			syncDir = func(string) error { return eio }
			err = w.Exec(tc.sql)
			if err == nil {
				_, err = w.Commit()
			}
			syncDeltaDir, syncDir = syncDirStrict, syncDirStrict
			w.Discard()
			if !errors.Is(err, eio) {
				t.Fatalf("commit with its directory sync failing: %v, want the sync's error", err)
			}
			r, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Discard()
			if got := fsyncIDs(t, r); got != tc.want {
				t.Errorf("ids %q, want %s", got, tc.want)
			}
		})
	}
}
