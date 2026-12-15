package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A publication that fails after the batch's fsync -- another connection holds
// the publication byte past the committer's busy timeout -- fails the commit
// within the session's own busy timeout, and leaves a batch no one is ever
// served: not by the connections still open, and not by the recovery once the
// last of them closes.
func TestFailedPublishAfterSyncIsNeverServed(t *testing.T) {
	path := fsyncTestDB(t)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Exec(`PRAGMA busy_timeout=100`); err != nil {
		t.Fatal(err)
	}
	held, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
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
		t.Errorf("publication waited %v, want the session's busy timeout (100ms)", took)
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
			if !tc.tail {
				b.maxSize = 1 << 40 // as PRAGMA max_size: no written-ahead tail
			}
			did, err := b.CompactIfLargerThan(0)
			if err != nil || !did {
				t.Fatalf("compact: %v %v", did, err)
			}
			b.Discard()
			if v, _, _, _ := segHead(path); v != segPubVersion {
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
	syncDir = func(p string) error { hold("dir"); return fsyncDirBestEffort(p) }
	defer func() { syncSegFile, syncDir = fsyncSegFile, fsyncDirBestEffort }()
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
