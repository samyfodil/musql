package engine

import "testing"

// TestWithoutRowidPKCollation: #561. A WITHOUT ROWID table whose PRIMARY KEY
// names a collation for a column is kept in the key's order under it, not
// under the column's own, and every answer is C's. An ORDER BY ... LIMIT
// read from the segments breaks its ties in that order.
func TestWithoutRowidPKCollation(t *testing.T) {
	SegOrderBytesServedForTest()
	wrCheckShapes(t, wrPKCollSetup, wrPKCollWrites, wrPKCollShapes, func(t *testing.T, written bool) {
		if lists := segPKListsServed.Load(); !written && lists == 0 {
			t.Error("no scan was positioned on the PRIMARY KEY order")
		}
		if n := SegOrderBytesServedForTest(); !written && columnarOn() && n == 0 {
			t.Error("no ORDER BY ... LIMIT read the segments")
		}
	})
}
