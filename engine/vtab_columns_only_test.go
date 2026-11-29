package engine

import (
	"path/filepath"
	"runtime"
	"testing"
)

// TestVtabColumnsOnlyReadsNoRows: learning a derived table's columns does not
// read the virtual table under it. A bare generate_series there was read whole
// -- 2^24 rows, its cap -- before the outer query ran with the constraints that
// bound it, which ran a wasm build out of memory.
func TestVtabColumnsOnlyReadsNoRows(t *testing.T) {
	p, err := OpenOrCreate(filepath.Join(t.TempDir(), "s.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, c := range []struct{ q, want string }{
		{`SELECT group_concat(value) FROM (SELECT value FROM generate_series WHERE start IN (1,2) AND stop = 3 LIMIT 2 OFFSET 2)`, "3,2"},
		{`SELECT count(*) FROM (SELECT value FROM generate_series WHERE start = 5 AND stop = 9)`, "5"},
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, rows, err := p.Query(c.q, nil)
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		if got := renderPlain(rows); got != c.want {
			t.Errorf("%s: %s, want %s", c.q, got, c.want)
		}
		if n := after.TotalAlloc - before.TotalAlloc; n > 64<<20 {
			t.Errorf("%s: allocated %d MiB", c.q, n>>20)
		}
	}
}
