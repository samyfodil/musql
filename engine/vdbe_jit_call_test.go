package engine

import (
	"fmt"
	"testing"
)

// A scalar call native code stops at is run by the entry itself, which then
// goes on natively at the next instruction: the answers are the VDBE's, an
// error included, and a text the call returns is read afresh by what follows.
func TestVMJITServicesScalarCalls(t *testing.T) {
	if !vmJITEnabled {
		t.Skip("JIT not enabled on this platform")
	}
	countSyncs(t)
	p := newSegPair(t,
		`CREATE TABLE a(v INTEGER, r REAL, s TEXT)`,
		`INSERT INTO a SELECT value, value * 0.5, 'X' || value || CASE WHEN value % 3 = 0 THEN 'é' ELSE '' END FROM generate_series(1, 30000)`,
		`INSERT INTO a VALUES (NULL, NULL, NULL), (-9223372036854775808, 1.5, 'big')`)
	queries := []string{
		`SELECT count(*) FROM a WHERE typeof(v) = 'integer'`,
		`SELECT count(*), sum(v) FROM a WHERE lower(s) = 'x5' OR typeof(s) = 'null'`,
		`SELECT count(*), sum(v) FROM a WHERE typeof(s) = 'text' AND v % 3 = 1`,
		`SELECT count(*) FROM a WHERE substr(lower(s), 1, 3) = 'x12'`,
		`SELECT count(*) FROM a WHERE substr(upper(s), 2, 2) = substr(lower(s), 2, 2)`,
		`SELECT sum(v) FROM a WHERE length(s) > 5 AND typeof(r) = 'real'`,
		`SELECT count(*) FROM a WHERE abs(v) > 10`,
		`SELECT count(*) FROM a WHERE abs(v) > 10 AND v < 0`,
		`SELECT v, s FROM a WHERE lower(s) = 'x77' OR lower(s) = 'x29999'`,
	}
	run := func(on bool) []string {
		old := vmJITEnabled
		vmJITEnabled = on
		defer func() { vmJITEnabled = old }()
		var out []string
		for _, q := range queries {
			_, rows, err := p.fast(fmt.Sprintf("%s -- %v", q, on))
			out = append(out, fmt.Sprint(typedRows(rows), err))
		}
		return out
	}
	off := run(false)
	vmJITCallsServiced.Store(0)
	vmJITAggGathered.Store(0)
	on := run(true)
	for i := range queries {
		if off[i] != on[i] {
			t.Errorf("%s:\n JIT off %.300s\n JIT on  %.300s", queries[i], off[i], on[i])
		}
	}
	if vmJITCallsServiced.Load() == 0 {
		t.Error("no scalar call was run by the entry")
	}
	// The segment layout's jump to its rewind and back crosses the
	// aggregate's result, which is no reason not to gather its steps.
	if vmJITAggGathered.Load() == 0 {
		t.Error("native code gathered no aggregate step")
	}
}
