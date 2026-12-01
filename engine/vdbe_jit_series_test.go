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

// TestVMJITSeriesCursorsRunNatively: a generate_series cursor whose inputs are
// INTEGERs or NULLs, filtered on an equality at most and with a positive step,
// is opened, filtered, walked and closed by native code, which hands it back
// to the VDBE where it stops; any other input, a negative step, an ORDER BY,
// LIMIT or range constraint the series consumes, or 2^63 values or more stay
// the VDBE's. Every answer is the VDBE's.
func TestVMJITSeriesCursorsRunNatively(t *testing.T) {
	if !vmJITEnabled {
		t.Skip("JIT not enabled on this platform")
	}
	countSyncs(t)
	s, err := Create(filepath.Join(t.TempDir(), "s.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	queries := []string{
		`SELECT sum(i) FROM (SELECT value i FROM generate_series(1,3000) a WHERE EXISTS (SELECT value FROM generate_series(1,6000,2) b WHERE a.value = b.value))`,
		`WITH t AS (SELECT value i FROM generate_series(1,3000) a WHERE EXISTS (SELECT value FROM generate_series(1,6000,2) b WHERE a.value = b.value)) SELECT sum(i) FROM t`,
		`SELECT count(*) FROM generate_series(1,3000) a WHERE NOT EXISTS (SELECT 1 FROM generate_series(1,6000,3) b WHERE b.value = a.value)`,
		`SELECT count(*) FROM generate_series(-20,20) a WHERE EXISTS (SELECT 1 FROM generate_series(-9223372036854775808, 9223372036854775807, 7) b WHERE b.value = a.value * 7)`,
		`SELECT sum((SELECT sum(value) FROM generate_series(a.value, a.value + 5) b)) FROM generate_series(1,300) a`,
		`SELECT sum((SELECT count(*) || ':' || coalesce(sum(value), 'n') FROM generate_series(1, 50, a.value - 3) b) + 0), group_concat((SELECT count(*) FROM generate_series(1, 50, a.value - 3)), ',') FROM generate_series(-2, 10) a`,
		`SELECT group_concat((SELECT count(*) || '/' || coalesce(sum(value), '-') FROM generate_series(1, CASE WHEN a.value % 3 = 0 THEN NULL ELSE a.value END) b), ',') FROM generate_series(1,30) a`,
		`SELECT group_concat((SELECT count(*) FROM generate_series(1, CAST(a.value AS TEXT)) b), ',') FROM generate_series(1,30) a`,
		`SELECT group_concat((SELECT count(*) FROM generate_series(1, a.value * 1.5) b), ',') FROM generate_series(1,30) a`,
		`SELECT sum(b.start + b.stop + b.step + b.value + b.rowid), count(*) FROM generate_series(1,100) a, generate_series(a.value, a.value * 2, 3) b`,
		`SELECT count(*) FROM generate_series(1,300) a WHERE EXISTS (SELECT 1 FROM generate_series(1,600) b WHERE b.value = CAST(a.value AS TEXT))`,
		`SELECT count(*) FROM generate_series(1,300) a WHERE EXISTS (SELECT 1 FROM generate_series(1,600,4) b WHERE b.value >= a.value * 2)`,
		`SELECT group_concat((SELECT group_concat(value, '.') FROM (SELECT value FROM generate_series(1, a.value) ORDER BY value DESC)), ',') FROM generate_series(1,12) a`,
		`SELECT group_concat((SELECT sum(value) FROM (SELECT value FROM generate_series(1, a.value) LIMIT 3)), ',') FROM generate_series(1,12) a`,
		`SELECT count(*), sum(b.value) FROM generate_series(1,200) a JOIN generate_series(1, a.value) b ON 1`,
		`SELECT group_concat((SELECT count(*) || '/' || max(value) FROM generate_series(9223372036854775800, 9223372036854775807, a.value) b), ',') FROM generate_series(1,9) a`,
		`SELECT group_concat((SELECT count(*) FROM generate_series(a.value, 5) b), ',') FROM generate_series(1,9) a`,
		`SELECT count(*) FROM generate_series(1,400) a WHERE EXISTS (SELECT 1 FROM generate_series(a.value, 900, a.value % 7) b WHERE b.value = 2 * a.value)`,
		`SELECT count(*) FROM generate_series(1,400) a WHERE EXISTS (SELECT 1 FROM generate_series(1, 900, 3) b WHERE b.value = CASE WHEN a.value % 5 = 0 THEN NULL ELSE a.value END)`,
		`SELECT sum(i) FROM (SELECT value i FROM generate_series(1,3000) a WHERE value IN (SELECT value FROM generate_series(1,6000,2) b))`,
		`SELECT sum((SELECT count(*) FROM generate_series(1, a.value) b WHERE b.value IN (2, 5, a.value))) FROM generate_series(1,60) a`,
		`SELECT count(*) FROM generate_series(1,300) a WHERE EXISTS (SELECT 1 FROM generate_series(1,600,4) b WHERE b.value > a.value * 2)`,
		`SELECT count(*) FROM generate_series(1,300) a WHERE EXISTS (SELECT 1 FROM generate_series(1,600,4) b WHERE b.value < a.value - 250)`,
		`SELECT count(*) FROM generate_series(9223372036854775800, 9223372036854775807) a WHERE EXISTS (SELECT 1 FROM generate_series(9223372036854775790, 9223372036854775807) b WHERE b.value > a.value)`,
		`SELECT count(*) FROM generate_series(-9223372036854775808, -9223372036854775800) a WHERE EXISTS (SELECT 1 FROM generate_series(-9223372036854775808, -9223372036854775790) b WHERE b.value < a.value)`,
		`SELECT count(*) FROM generate_series(1,300) a WHERE EXISTS (SELECT 1 FROM generate_series(1,600) b WHERE b.value = a.value * 0.5)`,
		`SELECT count(*) FROM generate_series(1,300) a WHERE EXISTS (SELECT 1 FROM generate_series(1,600) b WHERE b.value >= a.value * 1.5 AND b.value <= a.value * 1.5 + 1)`,
	}
	run := func(on bool) (out []string) {
		old := vmJITEnabled
		vmJITEnabled = on
		defer func() { vmJITEnabled = old }()
		for _, q := range queries {
			_, rows, err := s.Query(fmt.Sprintf("%s -- %v", q, on), nil)
			out = append(out, fmt.Sprint(rows, err))
		}
		return out
	}
	want := run(false)
	vmJITSeriesSyncs.Store(0)
	got := run(true)
	for i, q := range queries {
		if want[i] != got[i] {
			t.Errorf("%s:\n vdbe %.300s\n jit  %.300s", q, want[i], got[i])
		}
	}
	if n := vmJITSeriesSyncs.Load(); n == 0 {
		t.Errorf("no series cursor was moved natively")
	}
	vmJITSeriesSyncs.Store(0)
	if _, _, err := s.Query(queries[0]+" -- again", nil); err != nil {
		t.Fatal(err)
	}
	if n := vmJITSeriesSyncs.Load(); n == 0 || n > 100 {
		t.Errorf("the correlated EXISTS took its series back %d times: native code should walk the 3000 outer rows itself", n)
	}
}
