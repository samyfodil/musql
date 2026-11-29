package engine

import (
	"fmt"
	"strings"
	"testing"
)

// TestSubqueryInlineAggregateMatchesSubProgram: a correlated scalar subquery
// whose body aggregates, relocated into its parent with an accumulator slot
// of its own (aggSlotSwap), answers as the per-row sub-program does, with and
// without native code. The parent aggregates too, plain and grouped, or not
// at all; several bodies sit in one query, one inside another; a HAVING or an
// OFFSET leaves a body without its row; a body's sum overflows; bodies read
// a bound parameter, NULL keys and rows the log holds; and results that read
// the enclosing row. Its query plan is the sub-program's.
func TestSubqueryInlineAggregateMatchesSubProgram(t *testing.T) {
	stmts := []string{
		`CREATE TABLE t (id INTEGER PRIMARY KEY, k INTEGER, s TEXT)`,
		`CREATE TABLE b (id INTEGER PRIMARY KEY, label TEXT, w REAL, g INTEGER)`,
		`CREATE INDEX b_g ON b(g)`,
		`CREATE TABLE h (id INTEGER PRIMARY KEY, g INTEGER, v INTEGER)`,
		`CREATE INDEX h_g ON h(g)`,
		`INSERT INTO h VALUES (1, 3, 9223372036854775807), (2, 3, 1), (3, 4, 5)`,
	}
	for i := 0; i < 500; i++ {
		g := fmt.Sprint(i % 40)
		if i%17 == 0 {
			g = "NULL"
		}
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO b VALUES (%d, 'l%d', %d.25, %s)`, i, i%9, i%13, g))
	}
	for i := 1; i <= 300; i++ {
		k := fmt.Sprint(i % 45)
		if i%23 == 0 {
			k = "NULL"
		}
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO t VALUES (%d, %s, 'l%d')`, i, k, i%11))
	}
	p := newSegPair(t, stmts...)
	queries := []string{
		`SELECT sum((SELECT count(*) FROM b WHERE b.g = t.k)) FROM t`,
		`SELECT sum((SELECT sum(b.g) FROM b WHERE b.g = t.k)), count(*) FROM t`,
		`SELECT t.id, (SELECT count(*) FROM b WHERE b.g = t.k), (SELECT total(b.w) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT max((SELECT count(*) FROM b WHERE b.g = t.k)), min((SELECT avg(b.w) FROM b WHERE b.g = t.k)) FROM t`,
		`SELECT t.k, count(*), sum((SELECT count(b.w) FROM b WHERE b.g = t.k)) FROM t GROUP BY t.k ORDER BY t.k`,
		`SELECT t.id, (SELECT count(*) FROM b WHERE b.g = t.k HAVING count(*) > 12) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT count(*) FROM b WHERE b.g = t.k LIMIT 1 OFFSET 1) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT max(b.label) FROM b WHERE b.g = t.k), (SELECT min(b.w) FILTER (WHERE b.w > 3) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT count(DISTINCT b.label) FROM b WHERE b.g = t.k), (SELECT group_concat(b.label, ',') FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT avg(b.w) FROM b WHERE b.g = t.k AND b.w > (SELECT count(*) FROM b AS b2 WHERE b2.g = t.k)) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT count(*) + t.k FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT count(*) FROM t WHERE (SELECT count(*) FROM b WHERE b.g = t.k) > 12`,
		`SELECT t.id, (SELECT count(*) FROM b WHERE b.g = t.k), (SELECT sum(b.w) FROM b WHERE b.g = t.k) FROM t`,
		`SELECT t.id, (SELECT count(*) FROM b WHERE b.g = t.k) FROM t WHERE t.id < 200 AND t.k IS NOT NULL`,
		`SELECT t.id FROM t ORDER BY (SELECT sum(b.g) FROM b WHERE b.g = t.k) DESC, t.id LIMIT 20`,
		`SELECT t.id, (SELECT count(*) FROM b WHERE b.g = t.k AND b.id < ?) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT sum(h.v) FROM h WHERE h.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT total(h.v) FROM h WHERE h.g = t.k) FROM t ORDER BY t.id`,
		`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.g = t.k AND b.w > (SELECT avg(b2.w) FROM b AS b2 WHERE b2.g = t.k))`,
		`SELECT t.id, (SELECT CASE WHEN t.k > 3 THEN max(b.w) ELSE t.s END FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT count(*) + (SELECT t.k) FROM b WHERE b.g = t.k), (SELECT sum(b.g) * t.id FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
	}
	arg := Value{Typ: Int, I: 250}
	answer := func(rows [][]Value, err error) string {
		if err != nil {
			return "error: " + err.Error()
		}
		return fmt.Sprint(typedRows(rows))
	}
	vmJITCountSyncs = true
	t.Cleanup(func() { vmJITCountSyncs = false })
	run := func(stage string) {
		gathered := vmJITAggGathered.Load()
		for _, q := range queries {
			_, want, werr := p.plain(q, arg)
			w := answer(want, werr)
			for _, jitOn := range []bool{true, false} {
				old := vmJITEnabled
				vmJITEnabled = jitOn
				_, got, gerr := p.fast(q, arg)
				vmJITEnabled = old
				if g := answer(got, gerr); g != w {
					t.Errorf("%s jit=%v %s:\n inlined     %.300s\n sub-program %.300s", stage, jitOn, q, g, w)
				}
			}
		}
		if vmJITAggGathered.Load() == gathered {
			t.Errorf("%s: native code gathered no step", stage)
		}
	}
	run("segments")
	inlined := 0
	for _, q := range queries {
		_, ops, err := p.fast("EXPLAIN "+q, arg)
		if err != nil {
			t.Fatal(err)
		}
		_, wantPlan, werr := p.plain("EXPLAIN QUERY PLAN "+q, arg)
		_, gotPlan, gerr := p.fast("EXPLAIN QUERY PLAN "+q, arg)
		if w, g := answer(wantPlan, werr), answer(gotPlan, gerr); g != w {
			t.Errorf("plan of %s:\n inlined     %s\n sub-program %s", q, g, w)
		}
		left := false
		for _, r := range ops {
			if string(r[1].S) == "Subquery" && r[6].I&int64(p5Correlated) != 0 {
				left = true
			}
		}
		if !left {
			inlined++
		} else if !strings.Contains(q, "+ t.k") && !strings.Contains(q, "EXISTS") {
			t.Logf("kept a sub-program: %s", q)
		}
	}
	if inlined < len(queries)/2 {
		t.Errorf("only %d of %d queries had every correlated subquery inlined", inlined, len(queries))
	}
	p.delta(`INSERT INTO b VALUES (1000, 'new', 1.5, 7)`, `DELETE FROM b WHERE id = 3`, `UPDATE t SET k = 7 WHERE id = 2`, `INSERT INTO h VALUES (9, 7, 2)`)
	run("with log")
}
