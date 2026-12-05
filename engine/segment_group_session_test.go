package engine

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestColumnarGroupBareInSession: a GROUP BY with a bare column over a WITHOUT
// ROWID table is summed by the bulk walk from a write session that loaded the
// table, whose segments are the file's own bytes opened a second time, and
// answers as the loop does.
func TestColumnarGroupBareInSession(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE wc(p INT, k INT, a INT, PRIMARY KEY (p, k DESC)) WITHOUT ROWID`,
		`INSERT INTO wc SELECT value % 50, (value * 7919) % 20011, value FROM generate_series(1, 20000)`)
	queries := []string{
		`SELECT p, a, count(*) FROM wc GROUP BY p`,
		`SELECT p, max(k), a FROM wc GROUP BY p`,
		`SELECT p, min(k), a FROM wc WHERE k > 300 GROUP BY p`,
	}
	want := make([]string, len(queries))
	for i, q := range queries {
		want[i] = fmt.Sprint(typedRows(p.mustPlain(q)))
	}
	n, err := OpenWrite(filepath.Clean(p.path))
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	if err := n.Exec(`UPDATE wc SET a = a WHERE p = 1 AND k < 0`); err != nil {
		t.Fatal(err)
	}
	for i, q := range queries {
		before := segGroupBulkHits.Load()
		_, rows, err := n.Query(q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := fmt.Sprint(typedRows(rows)); got != want[i] {
			t.Errorf("%s:\n session %s\n plain   %s", q, got, want[i])
		}
		if JITEnabled() && segGroupBulkHits.Load() == before {
			t.Errorf("%s: the bulk walk did not answer", q)
		}
	}
}

// TestSegmentSameBytes: a segment read into a copy of its own, as a platform
// without mapping reads it, is the segment the file holds.
func TestSegmentSameBytes(t *testing.T) {
	a := &segment{buf: []byte{1, 2, 3, 4}}
	if !a.sameBytes(&segment{buf: a.buf}) || !a.sameBytes(&segment{buf: []byte{1, 2, 3, 4}}) {
		t.Error("a segment over the same bytes did not match")
	}
	if a.sameBytes(&segment{buf: []byte{1, 2, 3, 5}}) || a.sameBytes(&segment{buf: a.buf[:3]}) || a.sameBytes(&segment{}) {
		t.Error("a segment over other bytes matched")
	}
}
