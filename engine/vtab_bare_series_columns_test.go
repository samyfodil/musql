package engine

import (
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
)

// TestBareSeriesColumnsReadNoRows: a derived table over generate_series with
// no arguments, whose columns the compiler reads before the series' bounds are
// known, takes them from the module's declaration. Reading them by running the
// series built up to 2^24 rows of the unbounded default first.
func TestBareSeriesColumnsReadNoRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.musq")
	buildDB(t, path, "CREATE TABLE z(x)")
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	q := `SELECT group_concat(value) FROM (SELECT value FROM generate_series WHERE start IN (1,2) AND stop = 3 LIMIT 2 OFFSET 2)`
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, rows, err := p.Query(q)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(typedRows(rows)); got != `[3:"3,2"|]` {
		t.Errorf("%s = %s", q, got)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 64<<20 {
		t.Errorf("%s allocated %d MB", q, n>>20)
	}
}
