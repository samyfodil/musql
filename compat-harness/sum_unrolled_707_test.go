package compat

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

// sum() over a segment's cells is added four lanes at a time where no order of
// additions can overflow (#707). The cases sit on both sides of that bound:
// lengths of every remainder, values as large as it admits, sums that overflow
// at the last row, in the middle, or in one lane only while the whole fits,
// MinInt64, NULLs, and rows in segments and in the log. The JIT is set for the
// process (jit_env_test.go), so MUSQL_JIT=0 runs these without it.
func TestSumUnrolledOverflowEdges(t *testing.T) {
	const mx, mn = math.MaxInt64, math.MinInt64
	lit := func(v any) string {
		switch v {
		case nil:
			return "NULL"
		case int64(mn):
			return "(-9223372036854775807-1)"
		}
		return fmt.Sprint(v)
	}
	insert := func(vals []any) string {
		rows := make([]string, len(vals))
		for i, v := range vals {
			rows[i] = "(" + lit(v) + ")"
		}
		return "INSERT INTO t(c) VALUES" + strings.Join(rows, ",")
	}
	// n values of MaxInt64/n - under: at under=0 the sum of the magnitudes
	// is at the edge of int64, at under=1 just inside what the four lanes'
	// answer is served for.
	edge := func(n int, under int64, sign func(i int) int64) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = sign(i) * (mx/int64(n) - under)
		}
		return out
	}
	pos := func(int) int64 { return 1 }
	neg := func(int) int64 { return -1 }
	alt := func(i int) int64 { return 1 - 2*int64(i&1) }
	lane := func(i int) int64 { // lane 0 positive, the rest negative
		if i%4 == 0 {
			return 1
		}
		return -1
	}

	type c = struct {
		name        string
		seg, logged []any
	}
	cases := []c{
		{"short1", []any{int64(mx)}, nil},
		{"short1min", []any{int64(mn)}, nil},
		{"lastRow", []any{int64(mx - 5), int64(1), int64(1), int64(1), int64(1), int64(1), int64(1)}, nil},
		{"middle", []any{int64(1), int64(2), int64(mx), int64(1), int64(-9), int64(-9), int64(-9), int64(-9), int64(0)}, nil},
		{"middleNeg", []any{int64(-1), int64(mn), int64(9), int64(9), int64(9)}, nil},
		{"laneOnly", []any{int64(mx / 2), int64(-mx / 2), int64(0), int64(0), int64(mx / 2), int64(-mx / 2), int64(0), int64(0), int64(mx / 2), int64(-mx / 2)}, nil},
		{"laneFits", []any{int64(mx), int64(-mx), int64(0), int64(0), int64(mx), int64(-mx), int64(0), int64(0), int64(mx)}, nil},
		{"minExact", []any{int64(mn / 2), int64(mn / 2)}, nil},
		{"minPast", []any{int64(mn / 2), int64(mn / 2), int64(-1)}, nil},
		{"minThenBack", []any{int64(mn), int64(1), int64(1), int64(1), int64(1), int64(-1)}, nil},
		{"nulls", []any{nil, int64(mx / 3), nil, nil, int64(mx / 3), int64(mx / 3), nil, int64(1), nil}, nil},
		{"nullsOver", []any{nil, int64(mx), nil, int64(1), nil}, nil},
		{"loggedOver", []any{int64(mx - 3), int64(1), int64(1), int64(1), int64(0)}, []any{int64(1)}},
		{"loggedFits", []any{int64(mx - 3), int64(1), int64(1), int64(1), int64(0)}, []any{int64(-1), int64(1), nil}},
		{"loggedMiddle", []any{int64(mx - 3), int64(1), int64(1), int64(1), int64(0)}, []any{int64(5), int64(-10)}},
	}
	for n := 1; n <= 13; n++ {
		for _, s := range []struct {
			name string
			f    func(int) int64
		}{{"pos", pos}, {"neg", neg}, {"alt", alt}, {"lane", lane}} {
			for under := range int64(2) {
				cases = append(cases, c{fmt.Sprintf("edge_%s_%d_%d", s.name, n, under), edge(n, under, s.f), nil})
			}
		}
		cases = append(cases, c{fmt.Sprintf("edgeLogged_%d", n), edge(n, 1, pos), []any{int64(1), int64(n)}})
	}
	reads := []string{
		"SELECT sum(c) FROM t",
		"SELECT sum(c) FROM t WHERE id > 0",
		"SELECT sum(c) FROM t WHERE c > 0",
		"SELECT sum(c) FROM t WHERE c <> 1",
		"SELECT total(c) FROM t",
		"SELECT avg(c) FROM t",
		"SELECT count(c), min(c), max(c) FROM t",
	}
	for _, tc := range cases {
		stmts := []string{"CREATE TABLE t(id INTEGER PRIMARY KEY, c INT)", insert(tc.seg), "VACUUM"}
		if tc.logged != nil {
			stmts = append(stmts, insert(tc.logged))
		}
		differ(t, tc.name, append(stmts, reads...))
	}

	// More rows than one run of the zone maps, so runs are taken whole,
	// skipped and filtered, at the bound and past it.
	for _, n := range []int{2047, 2049, 4099, 6001} {
		for _, over := range []int{-1, 0, 1} {
			big := int64(mx)/int64(n) + int64(over)
			stmts := []string{
				"CREATE TABLE t(id INTEGER PRIMARY KEY, c INT)",
				fmt.Sprintf("WITH RECURSIVE s(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM s WHERE i<%d) INSERT INTO t SELECT i, CASE WHEN i%%11=0 THEN NULL ELSE %d - i%%3 END FROM s", n, big),
				"VACUUM",
				fmt.Sprintf("SELECT sum(c) FROM t WHERE id > %d", n/2),
				fmt.Sprintf("SELECT sum(c) FROM t WHERE c > %d", big-2),
			}
			differ(t, fmt.Sprintf("runs_%d_%d", n, over), append(append(stmts, reads...),
				fmt.Sprintf("INSERT INTO t(c) VALUES(%d),(%d)", big, big),
				"SELECT sum(c) FROM t", "SELECT total(c) FROM t"))
		}
	}
}
