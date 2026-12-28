package engine

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"testing"
)

// TestVMJITIdxSeekHandBackOnAWideKey: a join whose index seeks native code
// makes (VSeekIdx), over keys of a few rows, which the VDBE positions on as a
// list, and one of over half the table, whose rows it builds by a scan. The
// cursor is taken back on the wide key with the list of an earlier one still
// on it. With the JIT and without, every row must match, in order.
func TestVMJITIdxSeekHandBackOnAWideKey(t *testing.T) {
	if !vmJITEnabled {
		t.Skip("JIT not enabled on this platform")
	}
	lowEntryThreshold(t)
	countSyncs(t)
	p := newSegPair(t,
		`CREATE TABLE doc(id INTEGER PRIMARY KEY, kind INT, v TEXT)`,
		`CREATE INDEX doc_kind ON doc(kind)`,
		`INSERT INTO doc SELECT value, CASE WHEN value % 4 THEN 2 ELSE value % 30 END, 'v' || value FROM generate_series(1, 600)`,
		`CREATE TABLE kind(kid INTEGER PRIMARY KEY, code INT)`,
		`INSERT INTO kind VALUES(1, 4), (2, 2), (3, 8), (4, 99), (5, 2), (6, 2), (7, NULL), (8, 0)`)
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // a write barrier sends seeks back to the VDBE
	before := vmJITIdxSyncs.Load()
	for _, q := range []string{
		"SELECT k.kid, x.id, json_array(x.v) FROM kind k JOIN doc x ON x.kind = k.code",
		"SELECT k.kid, x.id FROM kind k JOIN doc x ON x.kind = k.code AND x.v COLLATE NOCASE <> 'v9'",
		"SELECT k.kid, x.id, json_array(x.v) FROM kind k LEFT JOIN doc x ON x.kind = k.code",
		"SELECT k.kid, x.id, y.id FROM kind k JOIN doc x ON x.kind = k.code JOIN doc y ON y.kind = x.id AND y.kind % 0.5 IS NULL",
	} {
		run := func(on bool) string {
			vmJITEnabled = on
			defer func() { vmJITEnabled = true }()
			runtime.GC()
			_, rows, err := p.fast(q)
			return fmt.Sprint(typedRows(rows), err)
		}
		if off, on := run(false), run(true); off != on {
			t.Errorf("%s:\n JIT off %.200s\n JIT on  %.200s", q, off, on)
		}
	}
	if segCursorsHere() && vmJITIdxSyncs.Load() == before {
		t.Error("native code handed no seek back: the test checks nothing")
	}
}
