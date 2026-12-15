package engine

import (
	"os"
	"path/filepath"
	"testing"
)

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
