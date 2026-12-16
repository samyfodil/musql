package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samyfodil/musql/cloud/store"
	"github.com/samyfodil/musql/engine"
)

// TestStreamSeesACommitThatMovesNeitherStamp: a commit written into the
// delta's written-ahead tail keeps its size, and one landing within the
// mtime tick of the last round keeps its mtime; the commit counter moves
// either way, and the next round copies it.
func TestStreamSeesACommitThatMovesNeitherStamp(t *testing.T) {
	db := filepath.Join(t.TempDir(), "app.musq")
	n, err := engine.Create(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`CREATE TABLE t(a)`, `INSERT INTO t VALUES (1)`} {
		if err := n.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	commit := func(q string) {
		t.Helper()
		w, err := engine.OpenWrite(db)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Exec(q); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	commit(`INSERT INTO t VALUES (2)`)
	delta := db + ".delta"
	f, err := os.OpenFile(delta, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	var calls atomic.Int32
	syncHistory = func(*store.History) error {
		if calls.Add(1) == 1 {
			before, err := os.Stat(delta)
			if err != nil {
				t.Error(err)
				return nil
			}
			commit(`INSERT INTO t VALUES (3)`)
			os.Chtimes(delta, before.ModTime(), before.ModTime())
			if after, err := os.Stat(delta); err != nil || after.Size() != before.Size() {
				t.Errorf("setup: the commit did not land in the tail (%v)", err)
			}
		}
		return nil
	}
	pushHistory = func(*mirror, context.Context, *store.History) (int64, error) { return 0, nil }
	t.Cleanup(func() {
		syncHistory = (*store.History).Sync
		pushHistory = (*mirror).push
	})
	a := &app{env: Env{Stderr: io.Discard}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.stream(ctx, nil, nil, db, time.Millisecond, 0) }()
	for deadline := time.Now().Add(2 * time.Second); calls.Load() < 2 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	got := calls.Load()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got < 2 {
		t.Errorf("the stream synced %d times: the commit inside the tail and the tick was never copied", got)
	}
}
