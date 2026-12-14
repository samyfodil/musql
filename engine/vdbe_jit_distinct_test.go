package engine

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"testing"
)

// A DISTINCT test and a comparison under a collation, which native code has
// no form for, are run by the entry itself, which goes on natively either way
// out of them: the rows are the VDBE's, in its order, the first row met of
// each group of NOCASE ties included.
func TestVMJITServicesDistinctAndCollatedCompares(t *testing.T) {
	if !vmJITEnabled {
		t.Skip("JIT not enabled on this platform")
	}
	countSyncs(t)
	lowEntryThreshold(t)
	p := newSegPair(t,
		`CREATE TABLE ti(id INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, r REAL, b BLOB, x)`,
		`CREATE TABLE sm(k INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, t TEXT COLLATE RTRIM)`,
		`INSERT INTO ti SELECT value, CASE WHEN value % 2 THEN 'n' ELSE 'N' END || (value * 7919 % 100),
			CASE WHEN value % 11 = 0 THEN NULL ELSE value % 5 * 0.5 END,
			CASE WHEN value % 13 = 0 THEN NULL ELSE CAST('b' || (value % 3) AS BLOB) END,
			CASE value % 4 WHEN 0 THEN value % 6 WHEN 1 THEN 'T' || (value % 6) WHEN 2 THEN value % 6 * 1.0 ELSE NULL END
			FROM generate_series(1, 20000)`,
		`INSERT INTO sm SELECT id, n, 'k' || (id % 4) || CASE WHEN id % 2 THEN '  ' ELSE '' END FROM ti WHERE id <= 300`,
		`INSERT INTO sm VALUES (1001, NULL, NULL), (1002, 'É1', 'é'), (1003, 'é1', 'É  ')`,
		`INSERT INTO ti VALUES (30001, NULL, NULL, NULL, NULL), (30002, 'é1', 1.5, x'00', 'É'), (30003, 'É1', 1.5, x'00', 'é')`,
		`CREATE INDEX ti_n ON ti(n)`)
	queries := []string{
		`SELECT count(*) FROM (SELECT DISTINCT sm.n, ti.id % 7 FROM sm JOIN ti ON ti.n = sm.n)`,
		`SELECT DISTINCT sm.n, ti.id % 3 FROM sm JOIN ti ON ti.n = sm.n`,
		`SELECT DISTINCT ti.n FROM sm JOIN ti ON ti.n = sm.n`,
		`SELECT DISTINCT ti.n, ti.r FROM sm JOIN ti ON ti.n = sm.n`,
		`SELECT DISTINCT ti.r, ti.b FROM sm JOIN ti ON ti.n = sm.n`,
		`SELECT DISTINCT ti.x FROM sm JOIN ti ON ti.n = sm.n`,
		`SELECT DISTINCT ti.x, sm.t FROM sm JOIN ti ON ti.n = sm.n`,
		`SELECT DISTINCT sm.t, ti.id % 2 FROM sm JOIN ti ON ti.n = sm.n`,
		`SELECT DISTINCT sm.n, ti.r FROM sm LEFT JOIN ti ON ti.n = sm.n`,
		`SELECT DISTINCT sm.n, ti.id % 3 FROM sm JOIN ti ON ti.n = sm.n LIMIT 7 OFFSET 3`,
		`SELECT DISTINCT sm.n, ti.id % 3 FROM sm JOIN ti ON ti.n = sm.n ORDER BY 2 DESC, 1`,
		`SELECT DISTINCT ti.n FROM sm JOIN ti ON ti.n = sm.n WHERE ti.n < 'N5' AND sm.t >= 'k2'`,
		`SELECT DISTINCT ti.id % 5 FROM sm, ti WHERE ti.n = sm.n AND sm.t = 'k1'`,
		`SELECT count(*), sum(ti.id) FROM sm JOIN ti ON ti.n = sm.n WHERE sm.n <> 'n7' AND ti.n <= 'N50'`,
		`SELECT count(*) FROM sm JOIN ti ON ti.n = sm.n WHERE ti.x <> sm.n AND ti.x > 'T3'`,
		`SELECT count(*) FROM (SELECT DISTINCT a.n, b.n FROM sm a JOIN sm b ON a.t = b.t)`,
		`SELECT DISTINCT n FROM ti WHERE id > 19990`,
		`SELECT count(DISTINCT ti.n), count(*) FROM sm JOIN ti ON ti.n = sm.n`,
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
	on := run(true)
	for i := range queries {
		if off[i] != on[i] {
			t.Errorf("%s:\n JIT off %.300s\n JIT on  %.300s", queries[i], off[i], on[i])
		}
	}
	if vmJITCallsServiced.Load() == 0 {
		t.Error("no DISTINCT test or comparison was run by the entry")
	}
}

// The first row met stands for its group: of NOCASE ties, the spelling the
// scan reaches first, and of an INTEGER and the REAL equal to it, whichever
// came first.
func TestDistinctKeepsFirstMet(t *testing.T) {
	for _, on := range []bool{false, true} {
		if on && !vmJITEnabled {
			continue
		}
		old := vmJITEnabled
		vmJITEnabled = on
		lowEntryThreshold(t)
		p := newSegPair(t,
			`CREATE TABLE o(k INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE)`,
			`CREATE TABLE i(id INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, v)`,
			`INSERT INTO o VALUES (1, 'b'), (2, 'A'), (3, 'B'), (4, NULL), (5, 'a')`,
			`INSERT INTO i VALUES (1, 'B', 1), (2, 'a', 1.0), (3, 'b', NULL), (4, 'A', 2), (5, NULL, 3), (6, 'b', NULL), (7, 'a', '1')`,
			`CREATE INDEX i_n ON i(n)`)
		for _, c := range []struct{ q, want string }{
			{`SELECT DISTINCT o.n FROM o JOIN i ON i.n = o.n`, `["b"]["A"]`},
			{`SELECT DISTINCT i.n FROM o JOIN i ON i.n = o.n`, `["a"]["B"]`},
			{`SELECT DISTINCT o.n, i.v FROM o JOIN i ON i.n = o.n`, `["b" 1]["b" NULL]["A" 1.0]["A" 2]["A" "1"]`},
			{`SELECT DISTINCT i.v FROM o JOIN i ON i.n = o.n`, `[1][NULL][2]["1"]`},
			{`SELECT DISTINCT o.n, i.n FROM o LEFT JOIN i ON i.n = o.n`, `["b" "B"]["A" "a"][NULL NULL]`},
		} {
			_, rows, err := p.fast(fmt.Sprintf("%s -- %v", c.q, on))
			if err != nil {
				t.Fatalf("%s: %v", c.q, err)
			}
			if got := showRows(rows); got != c.want {
				t.Errorf("JIT %v: %s:\n got  %s\n want %s", on, c.q, got, c.want)
			}
		}
		vmJITEnabled = old
	}
}

// A scan whose DISTINCT test native code runs itself is entered once and goes
// round its loop natively through the test, to the VDBE only for each new row
// (here the sorter's insert), with the VDBE's rows: the first spelling of a
// NOCASE group, an INTEGER and its equal REAL as one, NULLs as one.
func TestVMJITDistinctLoopGoesOnThroughItsTest(t *testing.T) {
	if !vmJITEnabled {
		t.Skip("JIT not enabled on this platform")
	}
	countSyncs(t)
	p := newSegPair(t,
		`CREATE TABLE u(k INTEGER, b INTEGER, n TEXT COLLATE NOCASE, r)`,
		`INSERT INTO u SELECT value % 100, (value * 7919) % 500,
			CASE WHEN value % 3 THEN 'n' ELSE 'N' END || (value % 7),
			CASE value % 5 WHEN 0 THEN NULL WHEN 1 THEN value % 4 WHEN 2 THEN (value % 4) * 1.0 WHEN 3 THEN 'x' || (value % 2) ELSE 0.5 END
			FROM generate_series(1, 20000)`)
	p.delta(`INSERT INTO u VALUES (NULL, 7, NULL, NULL), (NULL, 7, 'é', 1.0), (3, NULL, 'É', 1)`)
	queries := []string{
		`SELECT DISTINCT k, b FROM u ORDER BY b`,
		`SELECT DISTINCT k, b FROM u ORDER BY b DESC, k`,
		`SELECT DISTINCT b FROM u ORDER BY b LIMIT 5 OFFSET 3`,
		`SELECT DISTINCT n, k % 3 FROM u ORDER BY 2, 1`,
		`SELECT DISTINCT r, k % 2 FROM u ORDER BY 1, 2`,
		`SELECT DISTINCT k + b FROM u WHERE k < 50 ORDER BY 1`,
		`SELECT DISTINCT k, b FROM u`,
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
	// With no GC cycle running, whose write barrier sends every copy of a
	// TEXT or BLOB back to the VDBE while it lasts.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	runtime.GC()
	vmJITCallsServiced.Store(0)
	CountVMJITCursorEntersForTest(true)
	defer CountVMJITCursorEntersForTest(false)
	VMJITCursorEntersForTest()
	on := run(true)
	for i := range queries {
		if off[i] != on[i] {
			t.Errorf("%s:\n JIT off %.300s\n JIT on  %.300s", queries[i], off[i], on[i])
		}
	}
	if n := vmJITCallsServiced.Load(); n < 20000 {
		t.Errorf("%d DISTINCT tests run by an entry, want one a row", n)
	}
	if n := VMJITCursorEntersForTest(); n == 0 || n > 20000 {
		t.Errorf("%d entries, want fewer than one a row", n)
	}
}

// showRows is rows as text: a REAL with its point, a TEXT quoted.
func showRows(rows [][]Value) string {
	s := ""
	for _, r := range rows {
		s += "["
		for i, v := range r {
			if i > 0 {
				s += " "
			}
			switch v.Typ {
			case Null:
				s += "NULL"
			case Int:
				s += fmt.Sprint(v.I)
			case Float:
				s += fmt.Sprintf("%.1f", v.F)
			default:
				s += fmt.Sprintf("%q", v.S)
			}
		}
		s += "]"
	}
	return s
}
