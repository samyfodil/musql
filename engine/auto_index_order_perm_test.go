package engine

import (
	"math"
	"math/rand"
	"slices"
	"testing"
)

// autoIndexOrderPerm's radix sort over all-integer keys, and its comparison
// sort over the rest, give the reference order: each column ascending or DESC,
// ties in position, and a trailing rowid the rows already ascend in left to
// their positions.
func TestAutoIndexOrderPermMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	pick := []int64{math.MinInt64, -1 << 40, -300, -1, 0, 1, 2, 255, 256, 1 << 40, math.MaxInt64}
	for trial := range 200 {
		n := 2 + rng.Intn(300)
		cur := &vdbeCursor{}
		for i := range n {
			row := make([]Value, 2)
			for c := range row {
				v := pick[rng.Intn(len(pick))]
				if trial%2 == 0 {
					v = int64(rng.Intn(5))
				}
				row[c] = Value{Typ: Int, I: v}
				if c == 1 && trial%7 == 0 {
					row[c] = Value{Typ: Text, S: []byte{byte('a' + v&3)}}
				}
			}
			cur.rows = append(cur.rows, row)
			rid := rng.Int63n(1000) - 500
			if trial%5 < 2 {
				rid = int64(i*3 - 200) // ascending, which lets the rowid go unsorted
			}
			cur.rowids = append(cur.rowids, uint64(rid))
		}
		key := &autoIndexKey{cols: []int{0, 1}, colls: []string{"BINARY", "BINARY"}, desc: []bool{rng.Intn(2) == 0, rng.Intn(2) == 0}}
		if trial%3 != 1 {
			key.cols, key.colls, key.desc = append(key.cols, xnRowid), append(key.colls, "BINARY"), append(key.desc, rng.Intn(2) == 0)
		}
		want := make([]int, n)
		for i := range want {
			want[i] = i
		}
		at := func(i, k int) Value {
			if key.cols[k] == xnRowid {
				return Value{Typ: Int, I: int64(cur.rowids[i])}
			}
			return cur.rows[i][key.cols[k]]
		}
		slices.SortStableFunc(want, func(a, b int) int {
			for k := range key.cols {
				if c := compareValuesCollatedEnc(at(a, k), at(b, k), "BINARY", UTF8); c != 0 {
					if key.desc[k] {
						return -c
					}
					return c
				}
			}
			return 0
		})
		got, _, ok := autoIndexOrderPerm(cur, key, UTF8, nil, nil, nil)
		if !ok || !slices.Equal(got, want) {
			t.Fatalf("trial %d: key %+v\n got %v\nwant %v", trial, key, got, want)
		}
	}
}
