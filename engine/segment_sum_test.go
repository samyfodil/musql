package engine

import (
	"fmt"
	"math"
	"math/rand"
	"testing"
)

// sum(<column>) over a filter, answered from the segments, against the plain
// loop over the same rows (segPair).
func TestColumnarSumMatchesTheLoop(t *testing.T) {
	stmts := []string{`CREATE TABLE t(a INTEGER, v INTEGER)`}
	rng := rand.New(rand.NewSource(11))
	for i := 0; i < 700; i++ {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO t VALUES(%d,%d)`, i-350, rng.Intn(2000)-1000))
	}
	p := newSegPair(t, stmts...)

	cases := []struct {
		sql  string
		args []Value
	}{
		{`SELECT sum(v) FROM t`, nil},
		{`SELECT sum(v) FROM t WHERE a > ?`, []Value{{Typ: Int, I: 0}}},
		{`SELECT sum(v) FROM t WHERE a > ?`, []Value{{Typ: Int, I: -350}}},
		{`SELECT sum(a) FROM t WHERE v < ?`, []Value{{Typ: Int, I: 0}}},
		{`SELECT sum(v) FROM t WHERE a > ? AND a < ?`, []Value{{Typ: Int, I: -10}, {Typ: Int, I: 10}}},
		{`SELECT sum(v) FROM t WHERE a > ?`, []Value{{Typ: Int, I: 100000}}},
	}
	for _, c := range cases {
		want := p.mustPlain(c.sql, c.args...)
		ResetSegFilterCountersForTest()
		got := p.mustFast(c.sql, c.args...)
		served, _ := SegFilterCountersForTest()
		if got[0][0].Typ != want[0][0].Typ || got[0][0].I != want[0][0].I {
			t.Errorf("%s %v: columnar {%v %d}, loop {%v %d}", c.sql, c.args,
				got[0][0].Typ, got[0][0].I, want[0][0].Typ, want[0][0].I)
		}
		if JITEnabled() && served == 0 {
			t.Errorf("%s %v: the fast path never ran; this compares the loop with itself", c.sql, c.args)
		}
	}
}

// An integer sum that overflows raises "integer overflow" in C (sumStep's
// latch): the compiled path raises it where it overflows, without going back
// to the loop.
func TestColumnarSumOverflowsAsTheLoop(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE t(a INTEGER, v INTEGER)`,
		fmt.Sprintf(`INSERT INTO t VALUES(1,%d)`, int64(math.MaxInt64)),
		fmt.Sprintf(`INSERT INTO t VALUES(2,%d)`, int64(math.MaxInt64)))
	_, _, werr := p.plain(`SELECT sum(v) FROM t`)
	ResetSegFilterCountersForTest()
	_, _, gerr := p.fast(`SELECT sum(v) FROM t`)
	served, declined := SegFilterCountersForTest()
	if werr == nil || gerr == nil || werr.Error() != gerr.Error() {
		t.Fatalf("loop err=%v, columnar err=%v", werr, gerr)
	}
	if served != 0 || declined != 0 {
		t.Errorf("served=%d declined=%d: the compiled run should raise the error itself", served, declined)
	}
}

// The unrolled sums against a plain one, over every length remainder, near the
// bound segSumCannotOverflow allows.
func TestSegSumInt64s(t *testing.T) {
	for n := range 20 {
		for _, sign := range []int64{1, -1} {
			vals, live := make([]int64, n), make([]uint8, n)
			var want, flagged int64
			count := 0
			for i := range vals {
				vals[i] = sign * (math.MaxInt64/int64(n) - int64(i))
				want += vals[i]
				if i%3 != 1 {
					live[i], count, flagged = 1, count+1, flagged+vals[i]
				}
			}
			if got, m := segSumFlagged(vals, live); got != flagged || m != count {
				t.Errorf("n=%d sign=%d: flagged %d of %d, want %d of %d", n, sign, got, m, flagged, count)
			}
			if got := segSumInt64s(vals); got != want {
				t.Errorf("n=%d sign=%d: got %d, want %d", n, sign, got, want)
			}
		}
	}
}
