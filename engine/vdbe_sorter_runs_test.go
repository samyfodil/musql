package engine

import (
	"math/rand"
	"slices"
	"testing"
)

// TestSorterRunsMatchFullSort: a sorter told its loop delivers the leading
// ORDER BY terms in order (nOBSat) sorts each run of them on its own, and
// answers exactly as the full stable sort of the same rows does -- also when
// the rows did not come in that order, which it then sorts whole.
func TestSorterRunsMatchFullSort(t *testing.T) {
	for seed := int64(0); seed < 400; seed++ {
		rng := rand.New(rand.NewSource(seed))
		nKey := 2 + rng.Intn(2)
		nOBSat := 1 + rng.Intn(nKey-1)
		ki := sorterKeyInfo{nKey: nKey, desc: make([]bool, nKey), nulls: make([]NullsOrder, nKey), coll: slices.Repeat([]string{"BINARY"}, nKey)}
		for i := range ki.desc {
			ki.desc[i] = rng.Intn(2) == 0
		}
		var recs [][]Value
		for row := range 1 + rng.Intn(40) {
			rec := make([]Value, nKey+1)
			for k := range nKey {
				switch n := rng.Intn(5); {
				case n == 4:
					rec[k] = Value{Typ: Null}
				case rng.Intn(3) == 0:
					rec[k] = Value{Typ: Text, S: []byte{byte('a' + n)}}
				default:
					rec[k] = Value{Typ: Int, I: int64(n)}
				}
			}
			rec[nKey] = Value{Typ: Int, I: int64(row)}
			recs = append(recs, rec)
		}
		full := newSorter(&ki, UTF8)
		if seed%2 == 0 {
			// The leading terms in order, ties in arrival order.
			slices.SortStableFunc(recs, func(a, b []Value) int {
				switch less, tie := full.keyLessN(a, b, nOBSat); {
				case tie:
					return 0
				case less:
					return -1
				}
				return 1
			})
		}
		runKi := ki
		runKi.nOBSat = nOBSat
		runs := newSorter(&runKi, UTF8)
		for _, r := range recs {
			full.insert(slices.Clone(r))
			runs.insert(slices.Clone(r))
		}
		full.sort(nil)
		runs.sort(nil)
		for i := range full.entries {
			if got, want := runs.entries[i].row[0].I, full.entries[i].row[0].I; got != want {
				t.Fatalf("seed %d nOBSat %d: row %d is %d, the full sort's %d", seed, nOBSat, i, got, want)
			}
		}
	}
}
