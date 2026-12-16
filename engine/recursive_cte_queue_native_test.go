package engine

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
)

// issue677Query is issue #677's recursion at depth lv < depth: a two-row CTE
// joined to each popped row, so the queue doubles at every level. pow says
// whether the step multiplies by pow(2, lv), a REAL, or by 1 << lv.
func issue677Query(depth int, pow bool) string {
	mul := "(1<<lv)"
	if pow {
		mul = "pow(2, lv)"
	}
	return fmt.Sprintf(`WITH RECURSIVE t(i) AS (VALUES(0), (1)), a AS (SELECT 1 lv, i x FROM t UNION ALL SELECT lv+1, (i+1)*%s+x FROM t, a WHERE lv<%d) SELECT sum(x) FROM a`, mul, depth)
}

// issue677Sum is what issue677Query sums: level 1 holds 0 and 1, and each row
// of level k gives x + 2^k and x + 2^(k+1) on level k+1, so a level's sum S
// becomes 2S + 3*4^k.
func issue677Sum(depth int) int64 {
	s, total := int64(1), int64(1)
	for k := 1; k < depth; k++ {
		s = 2*s + 3*(int64(1)<<(2*k))
		total += s
	}
	return total
}

// TestRecursiveCTEQueueRunsNatively: a recursive CTE whose step is inlined
// into its queue program (recInlinePeephole) runs round the queue in native
// code, the queue's pop, push and cap check and the step's loads of the
// popped row run as stops it services (serviceCall), and a deterministic
// recursion hands its reader a batch of rows a resume. Issue #677's two
// queries answer what C SQLite does (35184351117315 at depth 22, checked by
// the closed form here at a smaller depth), and every query answers exactly
// what the VDBE alone does, its queue in memory or spilled to a file.
func TestRecursiveCTEQueueRunsNatively(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.musq")
	buildDB(t, path, `CREATE TABLE e(a INTEGER, b INTEGER)`,
		`WITH RECURSIVE g(v) AS (SELECT 1 UNION ALL SELECT v + 1 FROM g WHERE v < 300) INSERT INTO e SELECT v, v * 2 FROM g UNION ALL SELECT v, v * 2 + 1 FROM g`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	const depth = 14
	want := issue677Sum(depth)
	if got := issue677Sum(22); got != 35184351117315 {
		t.Fatalf("closed form at depth 22 is %d, C SQLite answers 35184351117315", got)
	}
	queries := []string{
		issue677Query(depth, false),
		issue677Query(depth, true),
		// The same queue read by a consumer that stops early, by a join,
		// and by an ORDER BY.
		`WITH RECURSIVE t(i) AS (VALUES(0), (1)), a AS (SELECT 1 lv, i x FROM t UNION ALL SELECT lv+1, (i+1)*(1<<lv)+x FROM t, a WHERE lv<12) SELECT lv, x FROM a LIMIT 9 OFFSET 1000`,
		`WITH RECURSIVE t(i) AS (VALUES(0), (1)), a AS (SELECT 1 lv, i x FROM t UNION ALL SELECT lv+1, (i+1)*(1<<lv)+x FROM t, a WHERE lv<10) SELECT count(*), sum(e.b) FROM a JOIN e ON e.a = a.x`,
		`WITH RECURSIVE t(i) AS (VALUES(0), (1)), a AS (SELECT 1 lv, i x FROM t UNION ALL SELECT lv+1, (i+1)*(1<<lv)+x FROM t, a WHERE lv<8) SELECT lv, x FROM a ORDER BY x DESC LIMIT 5`,
		// Every queue discipline: ORDER BY, UNION, LIMIT and OFFSET.
		`WITH RECURSIVE t(i) AS (VALUES(1), (2)), a(lv, x) AS (SELECT 1, 1 UNION ALL SELECT lv+1, x*3+i FROM t, a WHERE lv<9 ORDER BY 2 DESC) SELECT count(*), sum(x), group_concat(x) FROM (SELECT x FROM a LIMIT 40)`,
		`WITH RECURSIVE t(i) AS (VALUES(1), (2)), a(x) AS (SELECT 1 UNION SELECT (x*i+7) % 1000 FROM t, a) SELECT count(*), sum(x) FROM a`,
		`WITH RECURSIVE t(i) AS (VALUES(1), (2)), a(lv, x) AS (SELECT 1, 1 UNION ALL SELECT lv+1, x*2+i FROM t, a LIMIT 3000 OFFSET 17) SELECT count(*), sum(x), max(lv) FROM a`,
		// Text through the queue, and a step that reads a table.
		`WITH RECURSIVE t(i) AS (VALUES('a'), ('b')), a(lv, s) AS (SELECT 1, '' UNION ALL SELECT lv+1, s || i FROM t, a WHERE lv<11) SELECT count(*), max(s), min(s), sum(length(s)) FROM a`,
		`WITH RECURSIVE r(n, d) AS (SELECT 1, 0 UNION ALL SELECT e.b, r.d + 1 FROM r JOIN e ON e.a = r.n WHERE r.d < 8) SELECT count(*), sum(n), max(d) FROM r`,
		// A step that is not deterministic gives its reader a row a resume.
		`WITH RECURSIVE t(i) AS (VALUES(0), (1)), a(lv, x) AS (SELECT 1, 0 UNION ALL SELECT lv+1, x + i + (random() & 0) FROM t, a WHERE lv<12) SELECT count(*), sum(x) FROM a`,
	}
	run := func(jitOn bool, spill int64) (out []string) {
		old, oldSpill := vmJITEnabled, recQueueSpillBytes
		vmJITEnabled, recQueueSpillBytes = jitOn, spill
		defer func() { vmJITEnabled, recQueueSpillBytes = old, oldSpill }()
		for _, q := range queries {
			_, rows, err := p.QueryArgs(fmt.Sprintf("%s -- %v %d", q, jitOn, spill), nil)
			if err != nil {
				out = append(out, "error: "+err.Error())
				continue
			}
			out = append(out, fmt.Sprint(typedRows(rows)))
		}
		return out
	}
	ref := run(false, recQueueSpillBytes)
	if w := fmt.Sprint(typedRows([][]Value{{{Typ: Int, I: want}}})); ref[0] != w {
		t.Errorf("issue #677 with 1<<lv: %s, want %s", ref[0], w)
	}
	if w := fmt.Sprint(typedRows([][]Value{{{Typ: Float, F: float64(want)}}})); ref[1] != w || float64(want) != math.Trunc(float64(want)) {
		t.Errorf("issue #677 with pow(2, lv): %s, want %s", ref[1], w)
	}
	for i, r := range ref {
		if strings.HasPrefix(r, "error:") {
			t.Errorf("%s: %s", queries[i], r)
		}
	}
	vmJITCountSyncs = true
	defer func() { vmJITCountSyncs = false }()
	vmJITCallsServiced.Store(0)
	for _, spill := range []int64{recQueueSpillBytes, 256} {
		got := run(vmJITEnabled, spill)
		for i := range ref {
			if got[i] != ref[i] {
				t.Errorf("spill %d %s:\n got  %.300s\n vdbe %.300s", spill, queries[i], got[i], ref[i])
			}
		}
	}
	if vmJITEnabled && vmJITCallsServiced.Load() < 1<<depth {
		t.Errorf("native code serviced %d queue stops for a queue of %d rows", vmJITCallsServiced.Load(), 1<<depth)
	}
}

// BenchmarkRecursiveCTEIssue677 is issue #677's recursion at depth 20, a
// quarter of the issue's, against which C SQLite 3.53.3 takes about 3 s on a
// homelab x86 core.
func BenchmarkRecursiveCTEIssue677(b *testing.B) {
	path := filepath.Join(b.TempDir(), "q.musq")
	buildDB(b, path, `CREATE TABLE z(a)`)
	p, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer p.Close()
	for _, pow := range []bool{false, true} {
		b.Run(fmt.Sprintf("pow=%v", pow), func(b *testing.B) {
			q := issue677Query(20, pow)
			for b.Loop() {
				if _, _, err := p.QueryArgs(q, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
