package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestReaderNeverSeesUnsyncedCommit: a commit holds the state byte across its
// fsync, so a reader arriving meanwhile waits or fails busy and never reads a
// batch a power loss could still take away. C SQLite at synchronous=FULL
// publishes only after the sync (wal.c, walIndexWriteHdr after sqlite3OsSync;
// rollback mode keeps EXCLUSIVE until the journal is gone).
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
