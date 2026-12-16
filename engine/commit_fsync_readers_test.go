package engine

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// TestReaderNeverSeesUnsyncedCommit: a reader arriving during a commit's fsync
// never reads a batch a power loss could still take away. C SQLite at
// synchronous=FULL publishes only after the sync (wal.c, walIndexWriteHdr
// after sqlite3OsSync; rollback mode keeps EXCLUSIVE until the journal is
// gone).
func TestReaderNeverSeesUnsyncedCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`, `INSERT INTO t VALUES(1, 'a')`)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	inSync := make(chan struct{}, 1)
	release := make(chan struct{})
	datasyncDelta = func(f *os.File) error {
		select {
		case inSync <- struct{}{}:
		default:
		}
		<-release
		return datasyncFile(f)
	}
	defer func() { datasyncDelta = datasyncFile }()
	done := make(chan error, 1)
	go func() {
		if err := w.Exec(`INSERT INTO t VALUES(2, 'b')`); err != nil {
			done <- err
			return
		}
		_, err := w.Commit()
		done <- err
	}()
	select {
	case <-inSync:
	case err := <-done:
		t.Fatalf("commit finished without an fsync: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("commit never reached its fsync")
	}
	r, err := OpenWriteWait(path, 100*time.Millisecond)
	if err == nil {
		_, rows, qerr := r.Query(`SELECT count(*) FROM t`, nil)
		r.Discard()
		if qerr == nil && rows[0][0].I != 1 {
			t.Errorf("a reader saw the batch before its fsync: count = %d", rows[0][0].I)
		}
	} else if !errors.Is(err, ErrBusy) {
		t.Errorf("opening during a commit's fsync: %v, want busy", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// TestFailedCommitFsyncLeavesNothing: a commit whose fsync fails reports the
// error and leaves no batch behind, for a new reader, for its own rebuilt
// session, or for the next writer.
func TestFailedCommitFsyncLeavesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`, `INSERT INTO t VALUES(1, 'a')`)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	// One commit first, so the failed one appends after a batch it verified.
	if err := w.Exec(`INSERT INTO t VALUES(2, 'b')`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	eio := errors.New("injected EIO")
	datasyncDelta = func(*os.File) error { return eio }
	if err := w.Exec(`INSERT INTO t VALUES(3, 'c')`); err != nil {
		datasyncDelta = datasyncFile
		t.Fatal(err)
	}
	_, err = w.Commit()
	datasyncDelta = datasyncFile
	if !errors.Is(err, eio) {
		t.Fatalf("commit: %v, want the fsync's error", err)
	}
	count := func(s *Session) int64 {
		t.Helper()
		_, rows, err := s.Query(`SELECT count(*) FROM t`, nil)
		if err != nil {
			t.Fatal(err)
		}
		return rows[0][0].I
	}
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Discard() })
	if n := count(r); n != 2 {
		t.Errorf("a new reader counts %d rows after the failed commit, want 2", n)
	}
	r.Discard()
	w.Poison()
	if _, err := w.RefreshIfStale(); err != nil {
		t.Fatal(err)
	}
	if n := count(w); n != 2 {
		t.Errorf("the rebuilt session counts %d rows, want 2", n)
	}
	if err := w.Exec(`INSERT INTO t VALUES(4, 'd')`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	r, err = OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	_, rows, err := r.Query(`SELECT group_concat(id) FROM t`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(rows[0][0].S); got != "1,2,4" {
		t.Errorf("ids = %q, want 1,2,4", got)
	}
}

// A commit holds only the writer byte across its fsync and publishes its batch
// in the lock file once the fsync returns (segment_publish.go): readers and new
// connections serve the last publication meanwhile, as C's WAL readers serve
// the last wal-index header (walTryBeginRead) while a writer syncs.

func fsyncIDs(t *testing.T, s *Session) string {
	t.Helper()
	_, rows, err := s.Query(`SELECT group_concat(id) FROM t`, nil)
	if err != nil {
		t.Fatal(err)
	}
	return string(rows[0][0].S)
}

// blockDeltaSync makes the commit fsyncs wait for release and then return
// what result returns; inSync hears of each as it starts.
func blockDeltaSync(t *testing.T, result func(*os.File) error) (inSync <-chan struct{}, release chan<- struct{}) {
	in := make(chan struct{}, 8)
	rel := make(chan struct{})
	datasyncDelta = func(f *os.File) error {
		in <- struct{}{}
		<-rel
		return result(f)
	}
	t.Cleanup(func() { datasyncDelta = datasyncFile })
	return in, rel
}

func startCommit(w *Session, sql string) <-chan error {
	done := make(chan error, 1)
	go func() {
		if err := w.Exec(sql); err != nil {
			done <- err
			return
		}
		_, err := w.Commit()
		done <- err
	}()
	return done
}

func waitSync(t *testing.T, inSync <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-inSync:
	case err := <-done:
		t.Fatalf("commit finished without an fsync: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("commit never reached its fsync")
	}
}

func fsyncTestDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "f.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`, `INSERT INTO t VALUES(1, 'a')`)
	return path
}

// TestReadersDoNotWaitForCommitFsync: while another connection's commit is in
// its fsync, a held reader refreshes, a new connection opens, and CommitState,
// SegmentFileState and PinCommittedFiles read, each within a busy timeout far
// shorter than the fsync, all at the state before the commit. Once the fsync
// returns, the sessions see the commit.
func TestReadersDoNotWaitForCommitFsync(t *testing.T) {
	path := fsyncTestDB(t)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	held, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Discard()
	// A published commit the held reader has not read yet.
	if err := w.Exec(`INSERT INTO t VALUES(2, 'b')`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	var before uint32
	if err := CommitState(path, func(c CommitInfo) error { before = c.Counter; return nil }); err != nil {
		t.Fatal(err)
	}
	inSync, release := blockDeltaSync(t, datasyncFile)
	done := startCommit(w, `INSERT INTO t VALUES(3, 'c')`)
	waitSync(t, inSync, done)
	defer func(was time.Duration) { BusyTimeout = was }(BusyTimeout)
	BusyTimeout = 50 * time.Millisecond

	r, err := OpenWriteWait(path, 50*time.Millisecond)
	if err != nil {
		close(release)
		<-done
		t.Fatalf("opening during another connection's fsync: %v", err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,2" {
		t.Errorf("a new connection during the fsync reads ids %q, want 1,2", got)
	}
	if err := held.Exec(`PRAGMA busy_timeout=50`); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := held.RefreshIfStale(); err != nil {
			t.Errorf("a held reader refreshing during the fsync: %v", err)
		}
		if got := fsyncIDs(t, held); got != "1,2" {
			t.Errorf("a held reader during the fsync reads ids %q, want 1,2", got)
		}
	}
	if err := CommitState(path, func(c CommitInfo) error {
		if c.Counter != before {
			t.Errorf("CommitState during the fsync is at %d, want %d", c.Counter, before)
		}
		return nil
	}); err != nil {
		t.Errorf("CommitState during the fsync: %v", err)
	}
	if ctr, _, err := SegmentFileState(path); err != nil || ctr != before {
		t.Errorf("SegmentFileState during the fsync: %d, %v, want %d", ctr, err, before)
	}
	pinDir := t.TempDir()
	if p, err := PinCommittedFiles(path, pinDir); err != nil {
		t.Errorf("PinCommittedFiles during the fsync: %v", err)
	} else {
		if p.Counter != before {
			t.Errorf("pinned counter %d during the fsync, want %d", p.Counter, before)
		}
		p.Close()
	}
	select {
	case err := <-done:
		t.Fatalf("the commit returned before its fsync did: %v", err)
	default:
	}
	BusyTimeout = 5 * time.Second
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("commit: %v", err)
	}
	for _, s := range []*Session{r, held} {
		if _, err := s.RefreshIfStale(); err != nil {
			t.Fatal(err)
		}
		if got := fsyncIDs(t, s); got != "1,2,3" {
			t.Errorf("after the fsync, ids %q, want 1,2,3", got)
		}
	}
}

// TestNoReaderSeesBatchBeforeItsFsync reads from inside the commit's fsync,
// the last moment before it returns: a reader that waited would deadlock
// against it, and one that read past the publication would see the batch.
func TestNoReaderSeesBatchBeforeItsFsync(t *testing.T) {
	path := fsyncTestDB(t)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	held, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Discard()
	var seen []string
	var readErr error
	datasyncDelta = func(f *os.File) error {
		r, err := OpenWriteWait(path, 50*time.Millisecond)
		if err != nil {
			readErr = err
			return datasyncFile(f)
		}
		defer r.Discard()
		if _, err := held.RefreshIfStale(); err != nil {
			readErr = err
			return datasyncFile(f)
		}
		seen = append(seen, fsyncIDs(t, r)+"/"+fsyncIDs(t, held))
		return datasyncFile(f)
	}
	defer func() { datasyncDelta = datasyncFile }()
	for i := 2; i <= 4; i++ {
		if err := w.Exec(fmt.Sprintf(`INSERT INTO t VALUES(%d, 'x')`, i)); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	datasyncDelta = datasyncFile
	if readErr != nil {
		t.Fatalf("a read inside the fsync: %v", readErr)
	}
	want := []string{"1/1", "1,2/1,2", "1,2,3/1,2,3"}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Errorf("reads inside each fsync saw %q, want %q", seen, want)
	}
}

// TestFailedFsyncNeverServed: a commit whose fsync fails is not published, as
// C's sqlite3WalFrames returns before walIndexWriteHdr: readers never see its
// batch, during the fsync or after it, and the next commit writes over it.
func TestFailedFsyncNeverServed(t *testing.T) {
	path := fsyncTestDB(t)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	held, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Discard()
	eio := errors.New("injected EIO")
	inSync, release := blockDeltaSync(t, func(*os.File) error { return eio })
	done := startCommit(w, `INSERT INTO t VALUES(2, 'b')`)
	waitSync(t, inSync, done)
	r, err := OpenWriteWait(path, 50*time.Millisecond)
	if err != nil {
		close(release)
		<-done
		t.Fatalf("opening during the fsync: %v", err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1" {
		t.Errorf("during the failing fsync, ids %q, want 1", got)
	}
	close(release)
	if err := <-done; !errors.Is(err, eio) {
		t.Fatalf("commit: %v, want the fsync's error", err)
	}
	datasyncDelta = datasyncFile
	for _, s := range []*Session{r, held} {
		if _, err := s.RefreshIfStale(); err != nil {
			t.Fatal(err)
		}
		if got := fsyncIDs(t, s); got != "1" {
			t.Errorf("after the failed fsync, ids %q, want 1", got)
		}
	}
	execDB(t, path, `INSERT INTO t VALUES(3, 'c')`)
	for _, s := range []*Session{r, held} {
		if _, err := s.RefreshIfStale(); err != nil {
			t.Fatal(err)
		}
		if got := fsyncIDs(t, s); got != "1,3" {
			t.Errorf("after the next commit, ids %q, want 1,3", got)
		}
	}
}

// TestNoReaderConvoyBehindACommit: many readers at once, each refreshing and
// querying again and again with a short busy timeout, all go on while a
// commit is held in its fsync.
func TestNoReaderConvoyBehindACommit(t *testing.T) {
	path := fsyncTestDB(t)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	inSync, release := blockDeltaSync(t, datasyncFile)
	done := startCommit(w, `INSERT INTO t VALUES(2, 'b')`)
	waitSync(t, inSync, done)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			r, err := OpenWriteWait(path, 50*time.Millisecond)
			if err != nil {
				errs <- err
				return
			}
			defer r.Discard()
			if err := r.Exec(`PRAGMA busy_timeout=50`); err != nil {
				errs <- err
				return
			}
			for range 20 {
				if _, err := r.RefreshIfStale(); err != nil {
					errs <- err
					return
				}
				_, rows, err := r.Query(`SELECT count(*) FROM t`, nil)
				if err != nil {
					errs <- err
					return
				}
				if rows[0][0].I != 1 {
					errs <- fmt.Errorf("count %d during the fsync, want 1", rows[0][0].I)
					return
				}
			}
		})
	}
	wg.Wait()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	close(errs)
	for err := range errs {
		t.Errorf("a reader during the fsync: %v", err)
	}
}

// TestPrepareCommitReadsThePublishedEnd: a session that opened while another
// connection's batch was written and not yet published took the files' stamp
// with that batch in them. Once the batch is published the stamp is the same,
// and PrepareCommit must still see the commit and refuse, before any other
// database commits.
func TestPrepareCommitReadsThePublishedEnd(t *testing.T) {
	path := fsyncTestDB(t)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	inSync, release := blockDeltaSync(t, datasyncFile)
	done := startCommit(w, `INSERT INTO t VALUES(2, 'b')`)
	waitSync(t, inSync, done)
	a, err := OpenWriteWait(path, 50*time.Millisecond)
	if err != nil {
		close(release)
		<-done
		t.Fatal(err)
	}
	defer a.Discard()
	if got := fsyncIDs(t, a); got != "1" {
		t.Errorf("ids %q, want 1", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := a.Exec(`INSERT INTO t VALUES(3, 'c')`); err != nil {
		t.Fatal(err)
	}
	took, err := a.PrepareCommit()
	if took {
		a.EndWriteTxn()
	}
	if !errors.Is(err, ErrBusy) {
		t.Errorf("PrepareCommit over a commit published since the session read: took=%v err=%v, want busy", took, err)
	}
}

// unpublishedBatch commits sql and then puts the publication back to what it
// was before: the batch is in the delta, whole, and never published, as a
// writer that died between its write and its publication leaves it.
func unpublishedBatch(t *testing.T, path, sql string) {
	t.Helper()
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	before, ok := readPub(lf)
	if !ok {
		t.Fatal("no publication")
	}
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Discard() })
	w.NoSyncOnCommit = true
	if err := w.Exec(sql); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	w.Discard()
	if err := pubStore(lf, before, BusyTimeout); err != nil {
		t.Fatal(err)
	}
}

// TestUnpublishedBatchServedOnlyOnceTheLifetimeEnds: a batch whole in the
// delta and never published is not served while any connection is open --
// C serves the wal-index header, not the frames past it -- and once every
// connection has closed, the next open recovers it, as walIndexRecover reads
// every valid frame, syncing it and the directory first. A commit made while
// a connection was open writes over it instead, and the bytes of it left past
// that commit are never served.
func TestUnpublishedBatchServedOnlyOnceTheLifetimeEnds(t *testing.T) {
	t.Run("recovered", func(t *testing.T) {
		path := fsyncTestDB(t)
		held, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { held.Discard() })
		unpublishedBatch(t, path, `INSERT INTO t VALUES(2, 'b')`)
		r, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Discard() })
		if got := fsyncIDs(t, r); got != "1" {
			t.Errorf("with a connection open, ids %q, want 1", got)
		}
		r.Discard()
		held.Discard()
		syncs, dirSyncs := 0, 0
		datasyncDelta = func(f *os.File) error { syncs++; return datasyncFile(f) }
		defer func() { datasyncDelta = datasyncFile }()
		recoverSyncDir = func(p string) error { dirSyncs++; return syncDirStrict(p) }
		defer func() { recoverSyncDir = syncDirStrict }()
		r, err = OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Discard()
		if got := fsyncIDs(t, r); got != "1,2" {
			t.Errorf("after every connection closed, ids %q, want 1,2", got)
		}
		if syncs != 1 || dirSyncs != 1 {
			t.Errorf("the recovery synced the delta %d and the directory %d times, want 1 and 1", syncs, dirSyncs)
		}
	})
	t.Run("overwritten", func(t *testing.T) {
		path := fsyncTestDB(t)
		held, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { held.Discard() })
		unpublishedBatch(t, path, `INSERT INTO t VALUES(2, printf('%.4000c', 'b'))`)
		if err := held.Exec(`INSERT INTO t VALUES(3, 'c')`); err != nil {
			t.Fatal(err)
		}
		if _, err := held.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := fsyncIDs(t, held); got != "1,3" {
			t.Errorf("after a commit over the batch, ids %q, want 1,3", got)
		}
		held.Discard()
		r, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Discard()
		if got := fsyncIDs(t, r); got != "1,3" {
			t.Errorf("after every connection closed, ids %q, want 1,3", got)
		}
	})
}

// TestRecoverySyncErrorsReported: a recovery that cannot make the batch it
// would serve durable -- the delta's sync or the directory's -- reports the
// error and serves nothing; the next one that can, serves it.
func TestRecoverySyncErrorsReported(t *testing.T) {
	eio := errors.New("injected EIO")
	for _, which := range []string{"delta", "directory"} {
		t.Run(which, func(t *testing.T) {
			path := fsyncTestDB(t)
			unpublishedBatch(t, path, `INSERT INTO t VALUES(2, 'b')`)
			if which == "delta" {
				datasyncDelta = func(*os.File) error { return eio }
			} else {
				recoverSyncDir = func(string) error { return eio }
			}
			_, err := OpenWrite(path)
			datasyncDelta, recoverSyncDir = datasyncFile, syncDirStrict
			if !errors.Is(err, eio) {
				t.Fatalf("an open whose recovery sync failed: %v, want the sync's error", err)
			}
			r, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Discard()
			if got := fsyncIDs(t, r); got != "1,2" {
				t.Errorf("ids %q, want 1,2", got)
			}
		})
	}
}

const (
	commitCrashHelperEnv = "MUSQL_TEST_COMMIT_CRASH_DB"
)

// TestCommitCrashHelper is not a test: TestCrashBetweenWriteAndFsync runs this
// binary with commitCrashHelperEnv naming a database, and this commits a row
// to it, says SYNCING once its batch is written, before its fsync, and waits
// there to be killed.
func TestCommitCrashHelper(t *testing.T) {
	path := os.Getenv(commitCrashHelperEnv)
	if path == "" {
		return
	}
	w, err := OpenWrite(path)
	if err != nil {
		fmt.Println("ERROR", err)
		os.Exit(1)
	}
	t.Cleanup(func() { w.Discard() })
	CommitSyncHookForTest = func() {
		fmt.Println("SYNCING")
		time.Sleep(time.Hour) // until killed
	}
	if err := w.Exec(`INSERT INTO t VALUES(2, 'b')`); err != nil {
		fmt.Println("ERROR", err)
		os.Exit(1)
	}
	_, err = w.Commit()
	fmt.Println("ERROR commit returned", err)
	os.Exit(1)
}

// TestCrashBetweenWriteAndFsync kills a writer process once its batch is
// written, before its fsync. While it waits there, another process reads the
// state before the commit. Once it is dead its batch is whole in the delta,
// and is served only once no connection is left from before: while one is
// open, nothing past the publication is.
func TestCrashBetweenWriteAndFsync(t *testing.T) {
	if runtime.GOOS == "js" || runtime.GOOS == "wasip1" {
		t.Skip("no subprocesses")
	}
	for _, holder := range []bool{true, false} {
		t.Run(fmt.Sprintf("holder=%v", holder), func(t *testing.T) {
			path := fsyncTestDB(t)
			var held *Session
			if holder {
				var err error
				if held, err = OpenWrite(path); err != nil {
					t.Fatal(err)
				}
				defer held.Discard()
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestCommitCrashHelper$", "-test.count=1")
			cmd.Env = append(os.Environ(), commitCrashHelperEnv+"="+path)
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			killed := false
			defer func() {
				if !killed {
					cmd.Process.Kill()
					cmd.Wait()
				}
			}()
			lines := make(chan string, 1)
			go func() {
				sc := bufio.NewScanner(out)
				for sc.Scan() {
					lines <- sc.Text()
				}
				close(lines)
			}()
			select {
			case l := <-lines:
				if l != "SYNCING" {
					t.Fatalf("helper: %q", l)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the helper never reached its fsync")
			}
			r, err := OpenWriteWait(path, 50*time.Millisecond)
			if err != nil {
				t.Fatalf("opening during another process's fsync: %v", err)
			}
			t.Cleanup(func() { r.Discard() })
			if got := fsyncIDs(t, r); got != "1" {
				t.Errorf("during another process's fsync, ids %q, want 1", got)
			}
			r.Discard()
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			cmd.Wait()
			killed = true
			want := "1,2"
			if holder {
				want = "1"
			}
			r, err = OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Discard()
			if got := fsyncIDs(t, r); got != want {
				t.Errorf("after the crash, ids %q, want %s", got, want)
			}
		})
	}
}

// TestStalePublicationFromAReplacedDelta: a record left from a delta since
// replaced by another of the same base is not applied to the new one, whose
// own batches end elsewhere: a reader recovers the publication from the files
// and serves all of them.
func TestStalePublicationFromAReplacedDelta(t *testing.T) {
	dir := t.TempDir()
	path, other := filepath.Join(dir, "f.musq"), filepath.Join(dir, "o.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`, `INSERT INTO t VALUES(1, 'a')`)
	if _, err := CompactSegmentFile(path); err != nil {
		t.Fatal(err)
	}
	seg, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, seg, 0o644); err != nil {
		t.Fatal(err)
	}
	execDB(t, path, `INSERT INTO t VALUES(2, 'b')`)
	execDB(t, path, `INSERT INTO t VALUES(3, 'c')`)
	execDB(t, other, `INSERT INTO t VALUES(7, printf('%.300c', 'x'))`)
	execDB(t, other, `INSERT INTO t VALUES(8, 'y')`)
	execDB(t, other, `INSERT INTO t VALUES(9, printf('%.300c', 'z'))`)
	lf, err := openSegmentLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	stale, _ := readPub(lf)
	delta, err := os.ReadFile(segDeltaPath(other))
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(delta)) <= stale.end {
		t.Fatalf("setup: the new delta (%d bytes) must run past the stale end %d", len(delta), stale.end)
	}
	if err := ReplaceState(path, func() error {
		return os.WriteFile(segDeltaPath(path), delta, 0o644)
	}); err != nil {
		t.Fatal(err)
	}
	if now, _ := readPub(lf); now.gen == stale.gen {
		t.Errorf("a replacement kept the generation %d", now.gen)
	}
	held, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Discard()
	if err := pubStore(lf, stale, BusyTimeout); err != nil {
		t.Fatal(err)
	}
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,7,8,9" {
		t.Errorf("under a stale record, ids %q, want 1,7,8,9", got)
	}
}

// TestLockingModeCommitNotVisibleBeforeFsync: a commit under the
// engine-direct "PRAGMA locking_mode=exclusive" publishes like any other, so a
// reader during its fsync reads the state before it; another connection's
// commit is refused while the mode holds its lock, before it writes.
func TestLockingModeCommitNotVisibleBeforeFsync(t *testing.T) {
	path := fsyncTestDB(t)
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	if err := w.Exec(`PRAGMA locking_mode=exclusive`); err != nil {
		t.Fatal(err)
	}
	if w.segLockFile == nil {
		t.Fatal("the pragma took no lock")
	}
	inSync, release := blockDeltaSync(t, datasyncFile)
	done := startCommit(w, `INSERT INTO t VALUES(2, 'b')`)
	waitSync(t, inSync, done)
	r, err := OpenWriteWait(path, 50*time.Millisecond)
	if err != nil {
		close(release)
		<-done
		t.Fatalf("opening during the fsync: %v", err)
	}
	t.Cleanup(func() { r.Discard() })
	got := fsyncIDs(t, r)
	r.Discard()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got != "1" {
		t.Errorf("a reader during a locking_mode=exclusive commit's fsync reads ids %q, want 1", got)
	}
	datasyncDelta = datasyncFile
	r, err = OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1,2" {
		t.Errorf("after the commit, ids %q, want 1,2", got)
	}
	if err := r.Exec(`PRAGMA busy_timeout=50`); err != nil {
		t.Fatal(err)
	}
	if err := r.Exec(`INSERT INTO t VALUES(3, 'c')`); err != nil {
		t.Fatal(err)
	}
	synced := false
	datasyncDelta = func(f *os.File) error { synced = true; return datasyncFile(f) }
	if _, err := r.Commit(); !errors.Is(err, ErrBusy) {
		t.Errorf("a write beside the locking_mode session: %v, want busy", err)
	}
	if synced {
		t.Error("the refused commit wrote and synced its batch first")
	}
	if err := w.Exec(`INSERT INTO t VALUES(4, 'd')`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(); err != nil {
		t.Errorf("the locking_mode session's next commit: %v", err)
	}
	if got := fsyncIDs(t, w); got != "1,2,4" {
		t.Errorf("the locking_mode session reads ids %q, want 1,2,4", got)
	}
}

// TestLockingModeCommitsExcludeEachOther: two connections in the
// engine-direct exclusive locking mode each hold SHARED, so neither can
// commit while the other holds it, as in C, where each needs EXCLUSIVE.
func TestLockingModeCommitsExcludeEachOther(t *testing.T) {
	path := fsyncTestDB(t)
	var s [2]*Session
	for i := range s {
		w, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Discard()
		for _, q := range []string{`PRAGMA busy_timeout=50`, `PRAGMA locking_mode=exclusive`} {
			if err := w.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		s[i] = w
	}
	if err := s[0].Exec(`INSERT INTO t VALUES(2, 'b')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s[0].Commit(); !errors.Is(err, ErrBusy) {
		t.Errorf("a commit while another locking_mode session holds SHARED: %v, want busy", err)
	}
	s[1].Discard()
	r, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Discard()
	if got := fsyncIDs(t, r); got != "1" {
		t.Errorf("ids %q, want 1", got)
	}
}

// TestHeldLockModesNeverWedgeOrGoStale: a session holding SHARED for the
// driver's locking_mode=exclusive (HoldLockingMode), or a BEGIN EXCLUSIVE
// (BeginWriteTxn), commits on its own lock without waiting on it, and while it
// holds its lock no other connection's commit returns, so its rows are never
// older than a commit that did.
func TestHeldLockModesNeverWedgeOrGoStale(t *testing.T) {
	for _, mode := range []string{"locking_mode", "begin_exclusive"} {
		t.Run(mode, func(t *testing.T) {
			path := fsyncTestDB(t)
			s, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Discard()
			if err := s.Exec(`PRAGMA busy_timeout=50`); err != nil {
				t.Fatal(err)
			}
			if mode == "locking_mode" {
				err = s.HoldLockingMode(false)
			} else {
				err = s.BeginWriteTxn(true)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.RefreshIfStale(); err != nil {
				t.Fatalf("refreshing under its own lock: %v", err)
			}
			// EXCLUSIVE keeps readers out too; SHARED lets one read, and
			// refuses its commit before it writes anything.
			o, err := OpenWriteWait(path, 50*time.Millisecond)
			if mode == "begin_exclusive" {
				if !errors.Is(err, ErrBusy) {
					t.Errorf("opening beside a BEGIN EXCLUSIVE: %v, want busy", err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else {
				defer o.Discard()
				if err := o.Exec(`PRAGMA busy_timeout=50`); err != nil {
					t.Fatal(err)
				}
				if err := o.Exec(`INSERT INTO t VALUES(5, 'e')`); err != nil {
					t.Fatal(err)
				}
				synced := false
				datasyncDelta = func(f *os.File) error { synced = true; return datasyncFile(f) }
				_, err := o.Commit()
				datasyncDelta = datasyncFile
				if !errors.Is(err, ErrBusy) || synced {
					t.Errorf("a commit beside the held SHARED: %v (synced %v), want busy before any write", err, synced)
				}
			}
			start := time.Now()
			if err := s.Exec(`INSERT INTO t VALUES(2, 'b')`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Commit(); err != nil {
				t.Fatalf("committing under its own lock: %v", err)
			}
			if d := time.Since(start); d > time.Second {
				t.Errorf("the commit under its own lock took %v", d)
			}
			if mode == "locking_mode" {
				s.ReleaseLockingMode()
			} else {
				s.EndWriteTxn()
			}
			r, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Discard()
			if got := fsyncIDs(t, r); got != "1,2" {
				t.Errorf("after the commit, ids %q, want 1,2", got)
			}
		})
	}
}

// TestOldVersionFileKeepsTheStateLock: a file of a version before the
// publication is committed as before, with the state byte held across the
// fsync, since a build before the publication may have it open: a reader
// during the fsync waits or fails busy.
func TestOldVersionFileKeepsTheStateLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.musq")
	for _, suffix := range []string{"", segDeltaSuffix} {
		data, err := os.ReadFile(filepath.Join("..", "driver", "testdata", "format", "v9", "fixture.musq"+suffix))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Discard()
	if w.pubFile {
		t.Fatal("a version 9 file was opened under the publication")
	}
	inSync, release := blockDeltaSync(t, datasyncFile)
	done := startCommit(w, `INSERT INTO kinds(id) VALUES (100)`)
	waitSync(t, inSync, done)
	_, err = OpenWriteWait(path, 50*time.Millisecond)
	close(release)
	if derr := <-done; derr != nil {
		t.Fatal(derr)
	}
	if !errors.Is(err, ErrBusy) {
		t.Errorf("opening a version 9 file during a commit's fsync: %v, want busy", err)
	}
	if v, _, _, err := segHead(path); err != nil || v != 9 {
		t.Errorf("the commit left a version %d file (%v), want 9", v, err)
	}
	if _, err := os.Stat(path + segmentLockSuffix); err == nil {
		lf, err := os.Open(path + segmentLockSuffix)
		if err != nil {
			t.Fatal(err)
		}
		defer lf.Close()
		if _, ok := readPub(lf); ok {
			t.Error("a commit to a version 9 file published a record")
		}
	}
}
