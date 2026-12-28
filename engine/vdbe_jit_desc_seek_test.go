package engine

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestVMJITSeekDescendingRowid: an equality index seek whose loop takes a
// key's rows by descending rowid, as "WHERE y.u = h.u ORDER BY y.id DESC"
// does, is walked backward by native code as by the VDBE. Native code once
// walked such a run in the index's ascending order, so the subquery answered
// the key's first row for its last.
func TestVMJITSeekDescendingRowid(t *testing.T) {
	if !vmJITEnabled {
		t.Skip("JIT not enabled on this platform")
	}
	lowEntryThreshold(t)
	path := filepath.Join(t.TempDir(), "d.musq")
	setup := []string{
		"CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, u INT)",
		"INSERT INTO h VALUES(1,'a',3),(2,'b',1),(3,'c',2),(4,'d',5),(5,'e',1),(6,'f',2)",
		"CREATE INDEX hu ON h(u)",
		"CREATE TABLE g(id INTEGER PRIMARY KEY, u INT)",
		"INSERT INTO g SELECT value, value % 7 FROM generate_series(1, 3000)",
		"CREATE INDEX gu ON g(u)",
	}
	buildDB(t, path, setup...)
	queries := []string{
		"SELECT id, (SELECT y.id FROM h y WHERE y.u = h.u ORDER BY y.id DESC) FROM h",
		"SELECT id, (SELECT y.id FROM h y WHERE y.u = h.u ORDER BY y.rowid DESC) FROM h",
		"SELECT id, (SELECT y.id FROM h y WHERE y.u = h.u ORDER BY y.id DESC LIMIT 1 OFFSET 1) FROM h",
		"SELECT id, (SELECT y.id FROM h y WHERE y.u = h.u ORDER BY y.id) FROM h",
		"SELECT id FROM h WHERE id = (SELECT y.id FROM h y WHERE y.u = h.u ORDER BY y.id DESC LIMIT 1)",
		"SELECT h.id, (SELECT group_concat(id) FROM (SELECT y.id FROM h y WHERE y.u = h.u ORDER BY y.id DESC)) FROM h",
		"SELECT x.id, (SELECT y.id FROM h y WHERE y.u = x.u + 0 ORDER BY y.id DESC) FROM h x",
		"SELECT h.id, (SELECT y.id FROM g y WHERE y.u = h.u ORDER BY y.id DESC) FROM h",
		"SELECT h.id, (SELECT group_concat(y.id) FROM (SELECT y.id FROM g y WHERE y.u = h.u ORDER BY y.id DESC LIMIT 5) y) FROM h",
	}
	run := func(jitOn bool) []string {
		old := vmJITEnabled
		vmJITEnabled = jitOn
		defer func() { vmJITEnabled = old }()
		p, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		var out []string
		for _, q := range queries {
			// Twice: the second run is on the machine the first left.
			for range 2 {
				_, rows, err := p.QueryArgs(q, nil)
				out = append(out, fmt.Sprint(typedRows(rows), err))
			}
		}
		return out
	}
	want, got := run(false), run(true)
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s\n  vdbe: %s\n  jit:  %s", queries[i/2], want[i], got[i])
		}
	}
}
