package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestReadersDoNotWaitForCommitFsync: a commit's fsync runs after it gives the
// state byte back, so a connection opening (or a reader refreshing) while the
// disk is slow waits for the write, not the fsync. Before, a 1 s fsync failed
// a reader with a 200 ms busy_timeout: "another connection holds the segment
// write lock (read)" -- reads under I/O load.
func TestReadersDoNotWaitForCommitFsync(t *testing.T) {
	defer func(was time.Duration) { BusyTimeout = was }(BusyTimeout)
	BusyTimeout = 200 * time.Millisecond // the second writer's commit wait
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
	t0 := time.Now()
	r, err := OpenWriteWait(path, 200*time.Millisecond)
	if err != nil {
		close(release)
		<-done
		t.Fatalf("opening during a commit's fsync: %v (after %v)", err, time.Since(t0))
	}
	defer r.Discard()
	_, rows, err := r.Query(`SELECT count(*) FROM t`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := rows[0][0].I; n != 2 { // the batch is written: a reader sees it, as in C's WAL at synchronous=NORMAL
		t.Errorf("count = %d, want 2", n)
	}
	// Another writer still waits: the reserved byte is held until the fsync ends.
	w2, err := OpenWriteWait(path, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Discard()
	if err := w2.Exec(`INSERT INTO t VALUES(3, 'c')`); err == nil {
		if _, err = w2.Commit(); err == nil {
			t.Error("a second writer committed during the first one's fsync")
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("commit: %v", err)
	}
}
