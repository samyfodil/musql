package engine

import (
	"path/filepath"
	"testing"
)

// TestWithoutRowidIndexWalk: #565. A WITHOUT ROWID table is read in the
// order of the loop C walks, and every answer is C's: a CREATE INDEX index
// for an IN list, a range or a covered scan; the PRIMARY KEY backwards for an
// ORDER BY against its direction; and groups of a key column under a COLLATE
// in the key's order.
func TestWithoutRowidIndexWalk(t *testing.T) {
	wrCheckShapes(t, wrIndexWalkSetup, wrIndexWalkWrites, wrIndexWalkShapes, func(t *testing.T, written bool) {
		if lists := segPKListsServed.Load(); !written && lists == 0 {
			t.Error("no scan was positioned on an order list")
		}
	})
}

// TestWithoutRowidIndexWalkReadsOrderList: an index walked whole, forwards
// or backwards, is read from its order list, kept with the segments, rather
// than the table's rows built and sorted.
func TestWithoutRowidIndexWalkReadsOrderList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.musq")
	buildDB(t, path, wrIndexWalkSetup...)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, q := range []string{
		`SELECT name, k FROM wx ORDER BY name LIMIT 5`,
		`SELECT c FROM wz LIMIT 12`,
		`SELECT a, b, c FROM wz ORDER BY c DESC LIMIT 8`,
		`SELECT a, b, d FROM wz WHERE d > 37 LIMIT 12`,
	} {
		for range 2 {
			lists, sorts, built := segPKListsServed.Load(), autoIndexOrdersBuilt.Load(), idxSeekRowsBuilt.Load()
			if _, _, err := p.Query(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			if segPKListsServed.Load() == lists {
				t.Errorf("%s: no order list was read", q)
			}
			if n := idxSeekRowsBuilt.Load() - built; n != 0 {
				t.Errorf("%s: %d rows built", q, n)
			}
			if sorts == autoIndexOrdersBuilt.Load() {
				t.Errorf("%s: the loop's order was not asked for", q)
			}
		}
	}
	orders := segPKOrdersBuilt.Load()
	for range 3 {
		for _, q := range []string{`SELECT c FROM wz LIMIT 12`, `SELECT d, c FROM wz LIMIT 12`, `SELECT a, b FROM wz LIMIT 3`} {
			if _, _, err := p.Query(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	// wzd's and the PRIMARY KEY's; wzc's was sorted above.
	if n := segPKOrdersBuilt.Load() - orders; n > 2 {
		t.Errorf("%d orders sorted for three reads of each of three indexes", n)
	}
}
