package engine

import (
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// TestVMJITSeriesLoopsStayInTheVDBE: a live generate_series scan reads one row
// per module call, which native code can neither make nor read in place, so
// an entry that reads its row copies it out first. The entries inside such a
// loop were each too light for a copy, so the VDBE declined them on every
// row, after the check, and an entry at a subroutine's Return ran just the
// Return. The correlated EXISTS over a series took 1.6x as long as the VDBE
// alone. Every answer is the VDBE's, and no entry is left that the VDBE always
// declines or that starts at a Return.
func TestVMJITSeriesLoopsStayInTheVDBE(t *testing.T) {
	if !vmJITEnabled {
		t.Skip("JIT not enabled on this platform")
	}
	s, err := Create(filepath.Join(t.TempDir(), "s.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	queries := []string{
		`SELECT sum(i) FROM (SELECT value i FROM generate_series(1,3000) a WHERE EXISTS (SELECT value FROM generate_series(1,6000,2) b WHERE a.value = b.value))`,
		`WITH t AS (SELECT value i FROM generate_series(1,3000) a WHERE EXISTS (SELECT value FROM generate_series(1,6000,3) b WHERE a.value = b.value)) SELECT sum(i), count(*) FROM t`,
		`SELECT count(*) FROM generate_series(1,3000) a WHERE NOT EXISTS (SELECT 1 FROM generate_series(1,6000,2) b WHERE b.value = a.value)`,
		`SELECT sum(a.value) FROM generate_series(1,3000) a, generate_series(1,6000,2) b WHERE a.value = b.value`,
		`SELECT sum(value) FROM generate_series(1,3000) WHERE value IN (SELECT value FROM generate_series(1,6000,2))`,
		`SELECT sum((SELECT count(*) FROM generate_series(1,50) b WHERE b.value < a.value)) FROM generate_series(1,400) a`,
	}
	run := func(on bool) (out []string) {
		old := vmJITEnabled
		vmJITEnabled = on
		defer func() { vmJITEnabled = old }()
		for _, q := range queries {
			cols, rows, err := s.Query(fmt.Sprintf("%s -- %v", q, on), nil)
			out = append(out, fmt.Sprint(cols, rows, err))
		}
		return out
	}
	want, got := run(false), run(true)
	for i, q := range queries {
		if want[i] != got[i] {
			t.Errorf("%s:\n vdbe %.300s\n jit  %.300s", q, want[i], got[i])
		}
		prog := cachedPlanOf(s, q+" -- true")
		if prog == nil {
			t.Fatalf("%s: no cached plan", q)
		}
		jx := (*vmJIT)(atomic.LoadPointer(&prog.vmJIT))
		if jx == nil || jx == noVMJIT {
			continue
		}
		series := map[int]bool{}
		for _, in := range prog.Insns {
			if ds, ok := in.P4.(*derivedSource); ok && in.Op == OpOpenDerived && seriesStreamed(ds) {
				series[in.P1] = true
			}
		}
		for pc, e := range jx.entry {
			if !e || jx.resumeOnly != nil && jx.resumeOnly[pc] {
				continue
			}
			if prog.Insns[pc].Op == OpReturn {
				t.Errorf("%s: an entry at the Return at %d", q, pc)
			}
			if jx.light == nil || jx.light[pc] < 0 {
				continue
			}
			n := 0
			for _, cc := range jx.fill[pc] {
				if series[cc.cursor] {
					n++
				}
			}
			if n > int(jx.light[pc]) {
				t.Errorf("%s: the entry at %d copies %d series rows, past its limit %d", q, pc, n, jx.light[pc])
			}
		}
	}
}
