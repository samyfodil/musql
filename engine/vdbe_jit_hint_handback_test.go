package engine

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"testing"
)

// TestVMJITIdxSeekHandBackBesideARowidHint: a join table sought by its index
// for each outer row, natively (VSeekIdx), and narrowed by a rowid hint too --
// one rowid, a list or a range. The VDBE follows the rowid hint where native
// code follows the seek, and takes the cursor back (syncIdxSeek) on a row the
// hint skips: each statement has a term native code stops at, on every row.
// With the JIT and without, every row must match, and native code must have
// made the seeks.
func TestVMJITIdxSeekHandBackBesideARowidHint(t *testing.T) {
	if !vmJITEnabled {
		t.Skip("JIT not enabled on this platform")
	}
	lowEntryThreshold(t)
	countSyncs(t)
	p := newSegPair(t,
		`CREATE TABLE doc(id INTEGER PRIMARY KEY, kind INT, v TEXT)`,
		`CREATE INDEX doc_kind ON doc(kind)`,
		`INSERT INTO doc SELECT value, value % 30, 'v' || (value % 5) FROM generate_series(1, 600)`,
		`CREATE TABLE kind(kid INTEGER PRIMARY KEY, code INT, side TEXT)`,
		`INSERT INTO kind SELECT value, value * 7 % 40, CASE WHEN value % 2 THEN 'S' ELSE 'C' END FROM generate_series(1, 30)`,
		// A key of over half the rows, which the VDBE scans for.
		`CREATE TABLE wide(id INTEGER PRIMARY KEY, kind INT, v TEXT)`,
		`CREATE INDEX wide_kind ON wide(kind)`,
		`INSERT INTO wide SELECT value, CASE WHEN value % 4 THEN 2 ELSE value END, 'w' || value FROM generate_series(1, 600)`,
		`CREATE TABLE two(kid INTEGER PRIMARY KEY, code INT, side TEXT)`,
		`INSERT INTO two SELECT value, 2, 'S' FROM generate_series(1, 9)`)
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // a write barrier sends seeks back to the VDBE
	for _, src := range []string{"kind j CROSS JOIN doc x", "two j CROSS JOIN wide x"} {
		for _, hint := range []string{"x.id = k.kid", "x.id IN (7, 9, 300)", "x.id IN (k.kid, 7, 9)", "x.id > 590", "x.id < 9", "x.id < k.kid"} {
			before := vmJITIdxSeeks.Load()
			for _, form := range []string{
				"SELECT k.kid FROM kind k WHERE EXISTS (SELECT 1 FROM %s ON x.kind = j.code WHERE %s AND %s)",
				"SELECT k.kid, (SELECT x.v || j.side FROM %s ON x.kind = j.code WHERE %s AND %s LIMIT 1) FROM kind k",
				"SELECT k.kid, (SELECT count(*) FROM %s ON x.kind = j.code WHERE %s AND %s) FROM kind k",
			} {
				for _, stop := range []string{"x.v COLLATE NOCASE <> 'q'", "x.kind % 0.5 IS NULL"} {
					q := fmt.Sprintf(form, src, stop, hint)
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
			}
			if segCursorsHere() && vmJITIdxSeeks.Load() == before {
				t.Errorf("%s, %s: native code made no seek", src, hint)
			}
		}
	}
}
