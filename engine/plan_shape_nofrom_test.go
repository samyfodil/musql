package engine

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestPlanShapeNoFrom: a SELECT with no FROM shares its shape's program as
// one over a table does, and answers and names its columns as the statement
// compiled with its own literals does.
func TestPlanShapeNoFrom(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.musq")
	buildDB(t, path, `CREATE TABLE t(a INTEGER, b INTEGER)`, `INSERT INTO t VALUES(1, 5), (2, 6)`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	fresh, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	pairs := []struct {
		a, b   string
		shared bool
	}{
		{`SELECT - 72 * 81 AS col0`, `SELECT - 13 * 81 AS col0`, true},
		{`SELECT 5`, `SELECT 7`, true},
		{`SELECT ALL 30 AS col0, 'x'`, `SELECT ALL 31 AS col0, 'y'`, true},
		{`SELECT DISTINCT 4, - 70 AS col1`, `SELECT DISTINCT 5, - 71 AS col1`, true},
		{`SELECT 5 + 3, 2 * 4 AS x`, `SELECT 6 + 3, 9 * 4 AS x`, true},
		{`SELECT ALL - 39 * - 34 + + 12 AS col2`, `SELECT ALL - 40 * - 35 + + 13 AS col2`, true},
		{`SELECT count(*) + 5, - 7 * sum(3)`, `SELECT count(*) + 6, - 8 * sum(3)`, true},
		{`SELECT 5 LIMIT 2`, `SELECT 6 LIMIT 2`, true},
		{`SELECT 5 WHERE 3 > 2`, `SELECT 6 WHERE 3 > 2`, true},
		{`SELECT 5 + 1`, `SELECT 5.5 + 1`, false},
		{`SELECT 5`, `SELECT 'x'`, false},
		{`SELECT -9223372036854775808`, `SELECT -9223372036854775807`, false},
		{`SELECT -0.5, abs(-0.5)`, `SELECT -0.0, abs(-0.0)`, false},
		// Kept as written: a function's arguments, a comparison with no
		// column, and a result column a GROUP BY or ORDER BY may match.
		{`SELECT COALESCE(55, 9) + 4`, `SELECT COALESCE(56, 9) + 4`, false},
		{`SELECT 5 = 5.0`, `SELECT 6 = 6.0`, false},
		{`SELECT 5 GROUP BY 1`, `SELECT 6 GROUP BY 1`, false},
		{`SELECT 5 AS x ORDER BY 1`, `SELECT 6 AS x ORDER BY 1`, false},
		{`SELECT (SELECT 5) + 4`, `SELECT (SELECT 6) + 4`, false},
	}
	for round := range 2 {
		for _, pr := range pairs {
			for k, q := range []string{pr.a, pr.b, pr.b} {
				before := planShapeHits.Load()
				cols, got, gerr := p.QueryArgs(q, nil)
				wcols, want, werr := freshQuery(t, fresh, q, nil)
				if fmt.Sprint(cols, got, gerr) != fmt.Sprint(wcols, want, werr) {
					t.Errorf("round %d %s:\n got  %q %v %v\n want %q %v %v", round, q, cols, got, gerr, wcols, want, werr)
				}
				if hit := planShapeHits.Load() > before; k == 1 && round == 0 && hit != pr.shared {
					t.Errorf("%s: reused the shape's program %v, want %v", q, hit, pr.shared)
				}
			}
		}
	}
	args := []Value{{Typ: Int, I: 4}}
	for i, q := range []string{`SELECT ? * 3 AS c`, `SELECT ? * 5 AS c`, `SELECT ? * 5 AS c`} {
		args[0].I = int64(i + 4)
		_, got, gerr := p.QueryArgs(q, args)
		_, want, werr := freshQuery(t, fresh, q, args)
		if fmt.Sprint(got, gerr) != fmt.Sprint(want, werr) {
			t.Errorf("%s %v: got %v %v, want %v %v", q, args, got, gerr, want, werr)
		}
	}
}

// TestPlanShapeSpelledText: a statement run by its shape's program is kept
// under its own text, so a repeat binds its literals without a lex; the texts
// kept replace one another, never a compiled program, and fill at most half
// the cache.
func TestPlanShapeSpelledText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.musq")
	buildDB(t, path, `CREATE TABLE t(a INTEGER, b INTEGER)`, `INSERT INTO t VALUES(1, 5), (2, 6), (3, 5)`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	const kept = `SELECT b FROM t ORDER BY a`
	if _, _, err := p.QueryArgs(kept, nil); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SELECT a FROM t WHERE b = 5`, `SELECT a FROM t WHERE b = 6`, `SELECT 2 + 3`, `SELECT 4 + 3`} {
		if _, _, err := p.QueryArgs(q, nil); err != nil {
			t.Fatal(err)
		}
	}
	for q, want := range map[string]string{
		`SELECT a FROM t WHERE b = 6`: `[a] [[2]]`,
		`SELECT 4 + 3`:                `[4 + 3] [[7]]`,
	} {
		e := p.cachedPlan(q)
		if e == nil || e.spelled == nil || e.spelled.prog == nil {
			t.Fatalf("%s is not kept under its text", q)
		}
		before := planShapeHits.Load()
		cols, rows, err := p.QueryArgs(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(cols, " [[", rows[0][0].I, "]]"); len(rows) != 1 || got != want {
			t.Errorf("%s: got %s, want %s", q, got, want)
		}
		if planShapeHits.Load() != before {
			t.Errorf("%s: lexed again", q)
		}
	}
	if types, ok := p.ResultDeclTypes(`SELECT a FROM t WHERE b = 6`); !ok || fmt.Sprint(types) != "[INTEGER]" {
		t.Errorf("declared types %v %v", types, ok)
	}
	before := planShapeHits.Load()
	const n = 3 * planCacheMax
	for i := range n {
		if _, _, err := p.QueryArgs(fmt.Sprintf(`SELECT a FROM t WHERE b = %d`, i+10), nil); err != nil {
			t.Fatal(err)
		}
	}
	if hits := planShapeHits.Load() - before; hits != n {
		t.Errorf("%d of %d statements reused the shape's program", hits, n)
	}
	counts := func() (spelled int, compiled map[string]bool) {
		compiled = map[string]bool{}
		for k, e := range p.planCacheFor() {
			switch {
			case e.spelled != nil && e.spelled.prog != nil:
				spelled++
			case e.spelled == nil && e.shape == nil:
				compiled[k] = true
			}
		}
		return spelled, compiled
	}
	spelled, was := counts()
	if spelled != planCacheMax/2 || len(p.planCacheFor()) > planCacheMax {
		t.Errorf("%d texts kept, %d entries", spelled, len(p.planCacheFor()))
	}
	if e := p.cachedPlan(kept); e == nil || e.spelled != nil {
		t.Error("a compiled program was dropped for a text")
	}
	// A compiled program needing room displaces the oldest text kept.
	limit := 2
	compile := func(k int) {
		t.Helper()
		for range k {
			if _, _, err := p.QueryArgs(fmt.Sprintf(`SELECT b FROM t ORDER BY a LIMIT %d`, limit), nil); err != nil {
				t.Fatal(err)
			}
			limit++
		}
	}
	const over = 50
	added := planCacheMax - len(p.planCacheFor()) + over
	compile(added)
	if sp, now := counts(); sp != spelled-over || len(now) != len(was)+added {
		t.Errorf("after %d compiles: %d texts kept (was %d), %d compiled (was %d)", added, sp, spelled, len(now), len(was))
	}
	// A cache full of compiled programs keeps them all: a text takes the
	// place of another text, or is not kept.
	compile(planCacheMax)
	shaped := func(i int) {
		t.Helper()
		if _, _, err := p.QueryArgs(fmt.Sprintf(`SELECT a FROM t WHERE b = %d`, i), nil); err != nil {
			t.Fatal(err)
		}
	}
	shaped(5000)
	_, was = counts()
	for i := range n {
		shaped(i + 6000)
	}
	if _, now := counts(); fmt.Sprint(now) != fmt.Sprint(was) {
		t.Errorf("compiled programs went from %d to %d", len(was), len(now))
	}
}
