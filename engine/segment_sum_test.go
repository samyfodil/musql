package engine

import (
	"math"
	"testing"
)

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
