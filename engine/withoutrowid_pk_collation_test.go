package engine

import "testing"

// TestWithoutRowidPKCollation: #561. A WITHOUT ROWID table whose PRIMARY KEY
// names a collation for a column is kept in the key's order under it, not
// under the column's own, and every answer is C's.
func TestWithoutRowidPKCollation(t *testing.T) {
	wrCheckShapes(t, wrPKCollSetup, wrPKCollWrites, wrPKCollShapes, func(t *testing.T, written bool) {
		if lists := segPKListsServed.Load(); !written && lists == 0 {
			t.Error("no scan was positioned on the PRIMARY KEY order")
		}
	})
}
