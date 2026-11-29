package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestSeriesCorrelatedBoundOnce: a generate_series filtered by the outer row
// computes each bound once, for its filter, and the residual test of the
// constraint reads that value rather than computing it again.
func TestSeriesCorrelatedBoundOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.musq")
	buildDB(t, path, "CREATE TABLE z(x)")
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, tc := range []struct {
		q      string
		want   string
		bounds int
	}{
		{`SELECT sum(value) FROM generate_series(1,1000) a WHERE EXISTS (SELECT 1 FROM generate_series(1,2000,2) b WHERE a.value = b.value)`, "250000", 1},
		{`SELECT count(*) FROM generate_series(1,100) a WHERE EXISTS (SELECT 1 FROM generate_series(1,200,3) b WHERE b.value >= a.value AND b.value <= a.value + 1)`, "67", 2},
		{`SELECT sum((SELECT count(*) FROM generate_series(1,50) b WHERE b.value < a.value)) FROM generate_series(1,10) a`, "45", 1},
		{`SELECT sum((SELECT max(b.value) FROM generate_series(1,50) b WHERE b.value = a.value * 7)) FROM generate_series(1,10) a`, "196", 1},
	} {
		_, rows, err := p.Query(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if got := fmt.Sprint(typedRows(rows)); got != "[1:"+tc.want+"|]" {
			t.Errorf("%s = %s, want %s", tc.q, got, tc.want)
		}
		_, ops, err := p.Query("EXPLAIN " + tc.q)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, r := range ops {
			if string(r[1].S) == "Function" && strings.Contains(string(r[5].S), "series_value_bound") {
				n++
			}
		}
		if n != tc.bounds {
			t.Errorf("%s: %d bound calls, want %d", tc.q, n, tc.bounds)
		}
	}
}

// TestMachineKeepsOnlyItsProgramsScans: a pooled machine comes to a program
// without the scans another program kept on it, which it could never use and
// which, filling the list, kept it from keeping its own.
func TestMachineKeepsOnlyItsProgramsScans(t *testing.T) {
	stale := make([]keptVtab, maxKeptVtab)
	for i := range stale {
		stale[i] = keptVtab{ds: &derivedSource{}, s: &vtabStream{}}
	}
	other, prog := &Program{}, &Program{}
	spare := &vdbe{vtKept: stale, vtKeptBy: other}
	if m := prog.getMachineFrom(&spare); len(m.vtKept) != 0 {
		t.Errorf("another program's %d kept scans handed on", len(m.vtKept))
	}
	own := []keptVtab{{ds: &derivedSource{}, s: &vtabStream{}}}
	spare = &vdbe{vtKept: own, vtKeptBy: prog}
	if m := prog.getMachineFrom(&spare); len(m.vtKept) != 1 {
		t.Errorf("the program's own kept scan dropped")
	}
}
