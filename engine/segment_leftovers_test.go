package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dirNames is what dir holds, in order.
func dirNames(t *testing.T, dir string) string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return fmt.Sprint(names)
}

// TestRewriteRemovesACrashsLeftovers: a rewrite killed at any point leaves
// files up to the database's size beside it, and nothing removed them. The next
// rewrite does, a schema change or a compaction, and touches no file but those:
// not another database's, nor a copy someone named by hand.
func TestRewriteRemovesACrashsLeftovers(t *testing.T) {
	memWas, syncWas := segWriterMemBytes, syncSegFile
	t.Cleanup(func() { segWriterMemBytes, syncSegFile = memWas, syncWas })
	for _, c := range []struct {
		name    string
		rewrite func(path string) error
	}{
		{"schema change", func(path string) error {
			s, err := OpenWrite(path)
			if err != nil {
				return err
			}
			defer s.Discard()
			if err := s.Exec(`CREATE INDEX IF NOT EXISTS tv ON t(v)`); err != nil {
				return err
			}
			_, err = s.Commit()
			return err
		}},
		{"compaction", func(path string) error {
			_, err := CompactSegmentFile(path)
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "a.musq")
			buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`, `INSERT INTO t VALUES(1, 'one')`)
			execDB(t, path, `INSERT INTO t VALUES(2, 'two')`)
			want := dirNames(t, dir)

			// What a kill leaves: the scratch before the new file is whole, and
			// the new file before it takes the database's name.
			segWriterMemBytes = 0
			w, err := newSegFileWriterFor(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := w.addSegment(0, []byte("cut")); err != nil {
				t.Fatal(err)
			}
			w.scratch.Close()
			left := []string{w.scratch.Name()}
			killed := errors.New("killed")
			syncSegFile = func(tmp string) error {
				left = append(left, tmp)
				return killed
			}
			if err := c.rewrite(path); !errors.Is(err, killed) {
				t.Fatalf("the rewrite was not cut: %v", err)
			}
			syncSegFile, segWriterMemBytes = syncWas, memWas
			for _, f := range append(left, path+".delta-7.tmp") {
				if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ours := []string{"a.musq.delta-20261227", "a.musq.compact-old.tmp", "a.musq.compact-.tmp", "b.musq.compact-1.tmp", "a.musq2.ddl-1.tmp", ".segments-5"}
			for _, f := range ours {
				if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.rewrite(path); err != nil {
				t.Fatal(err)
			}
			for _, f := range ours {
				if err := os.Remove(filepath.Join(dir, f)); err != nil {
					t.Errorf("a file that is not a leftover is gone: %v", err)
				}
			}
			if got := dirNames(t, dir); got != want && got != "[a.musq a.musq.lock]" {
				t.Errorf("left %s", got)
			}
			if got, err := queryDB(t, path, `SELECT id, v FROM t ORDER BY id`); err != nil || !strings.Contains(got, "one") || !strings.Contains(got, "two") {
				t.Errorf("the rows are %q, %v", got, err)
			}
		})
	}
}
