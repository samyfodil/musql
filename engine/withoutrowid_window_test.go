package engine

import (
	"errors"
	"path/filepath"
	"testing"
)

var wrWindowSetup = append(append([]string(nil), wrIndexWalkSetup...),
	`CREATE VIEW wzv AS SELECT a, c, d FROM wz WHERE d > 5`)

// TestWithoutRowidWindow: #542. A window over a WITHOUT ROWID table takes its
// rows in the order of the loop C plans under the window's keys, so the rows
// those keys leave tied are numbered, lagged and framed as C's are: read from
// the table, from a subquery, view or CTE C flattens into it, and in a join.
func TestWithoutRowidWindow(t *testing.T) {
	wrCheckShapes(t, wrWindowSetup, wrIndexWalkWrites, wrWindowShapes, func(*testing.T, bool) {})
}

// TestWithoutRowidWindowDeclines: where the loop C plans is not followed, a
// window whose rows tie is declined, never answered in another order.
func TestWithoutRowidWindowDeclines(t *testing.T) {
	for _, written := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "w.musq")
		buildDB(t, path, wrWindowSetup...)
		if written {
			execDB(t, path, wrIndexWalkWrites...)
		}
		p, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, sh := range wrWindowDeclines {
			want := sh.clean
			if written {
				want = sh.written
			}
			_, rows, err := p.Query(sh.q)
			if errors.Is(err, errVDBEUnsupported) {
				continue
			}
			if err != nil {
				t.Errorf("%s: %v", sh.q, err)
			} else if got := wrRender(rows); got != want {
				t.Errorf("%s\n got: %q\nwant: %q", sh.q, got, want)
			}
		}
		p.Close()
	}
}
