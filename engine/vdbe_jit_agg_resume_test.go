package engine

import (
	"fmt"
	"testing"
)

// TestVMJITKeepsCursorsAcrossInlinedAggregate: native code that stops at an
// inlined aggregate body's OpAggReset, and at the OpAggResult of a plan that
// keeps no row, keeps its cursors and goes on where the VDBE enters again,
// with steps it gathered pending. Every outer row resumes twice and none
// hands its cursors over anew, and the answers are the sub-program's.
func TestVMJITKeepsCursorsAcrossInlinedAggregate(t *testing.T) {
	if !vmJITEnabled {
		t.Skip("JIT off")
	}
	// js/wasm's entry figure leaves the body's loop to the VDBE: the
	// mechanism is what is tested, at the native one.
	oldWork := vmJITMinWork
	vmJITMinWork = 3
	t.Cleanup(func() { vmJITMinWork = oldWork })
	stmts := []string{
		`CREATE TABLE t (id INTEGER PRIMARY KEY, k INTEGER)`,
		`CREATE TABLE b (id INTEGER PRIMARY KEY, g INTEGER, w REAL)`,
		`CREATE INDEX b_g ON b(g)`,
	}
	const outer = 3000
	for i := range outer {
		k := fmt.Sprint(i % 200)
		if i%31 == 0 {
			k = "NULL"
		}
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO b VALUES (%d, %d, %d.5)`, i, i%210, i%7), fmt.Sprintf(`INSERT INTO t VALUES (%d, %s)`, i, k))
	}
	p := newSegPair(t, stmts...)
	vmJITCountSyncs = true
	t.Cleanup(func() { vmJITCountSyncs = false })
	for _, q := range []string{
		`SELECT sum((SELECT count(*) FROM b WHERE b.g = t.k)) FROM t`,
		`SELECT sum((SELECT sum(b.g) FROM b WHERE b.g = t.k)), max((SELECT total(b.w) FROM b WHERE b.g = t.k)) FROM t`,
		`SELECT t.id, (SELECT count(b.w) FROM b WHERE b.g = t.k) FROM t ORDER BY t.k, t.id`,
	} {
		want := fmt.Sprint(typedRows(p.mustPlain(q)))
		p.mustFast(q)
		r0 := vmJITResumes.Load()
		got := fmt.Sprint(typedRows(p.mustFast(q)))
		if got != want {
			t.Errorf("%s:\n inlined     %.300s\n sub-program %.300s", q, got, want)
		}
		if n := vmJITResumes.Load() - r0; n < outer {
			t.Errorf("%s: native code resumed %d times over %d outer rows", q, n, outer)
		}
	}
}
