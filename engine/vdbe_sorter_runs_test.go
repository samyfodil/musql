package engine

import (
	"cmp"
	"math"
	"math/rand"
	"slices"
	"testing"
)

// TestSorterRadixMatchesStableSort: a sorter of INTEGER keys long enough to
// sort by radix orders them, ascending and descending, ties in arrival order,
// exactly as a stable sort on the keys does.
func TestSorterRadixMatchesStableSort(t *testing.T) {
	edges := []int64{math.MinInt64, math.MinInt64 + 1, -1, 0, 1, math.MaxInt64 - 1, math.MaxInt64}
	for seed := int64(0); seed < 40; seed++ {
		rng := rand.New(rand.NewSource(seed))
		nKey := 1 + rng.Intn(3)
		ki := sorterKeyInfo{nKey: nKey, desc: make([]bool, nKey), nulls: make([]NullsOrder, nKey), coll: slices.Repeat([]string{"BINARY"}, nKey)}
		for i := range ki.desc {
			ki.desc[i] = rng.Intn(2) == 0
		}
		var recs [][]Value
		for row := range sortKeyRadixMin + rng.Intn(3000) {
			rec := make([]Value, nKey+1)
			for k := range nKey {
				v := int64(rng.Intn(50)) - 25
				switch rng.Intn(4) {
				case 0:
					v = edges[rng.Intn(len(edges))]
				case 1:
					v = rng.Int63() - rng.Int63()
				}
				rec[k] = Value{Typ: Int, I: v}
			}
			rec[nKey] = Value{Typ: Int, I: int64(row)}
			recs = append(recs, rec)
		}
		s := newSorter(&ki, UTF8)
		for _, r := range recs {
			s.insert(slices.Clone(r))
		}
		s.sort(nil)
		slices.SortStableFunc(recs, func(a, b []Value) int {
			for k := range nKey {
				if c := cmp.Compare(a[k].I, b[k].I); c != 0 {
					if ki.desc[k] {
						return -c
					}
					return c
				}
			}
			return 0
		})
		got := sortedFirsts(s)
		for i := range recs {
			if got, want := got[i], recs[i][nKey].I; got != want {
				t.Fatalf("seed %d: row %d is %d, the stable sort's %d", seed, i, got, want)
			}
		}
	}
}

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
		want := sortedFirsts(full)
		for i, got := range sortedFirsts(runs) {
			if want := want[i]; got != want {
				t.Fatalf("seed %d nOBSat %d: row %d is %d, the full sort's %d", seed, nOBSat, i, got, want)
			}
		}
	}
}

// sortedFirsts drains a sorted sorter, returning each row's first payload
// value.
func sortedFirsts(s *vdbeSorter) []int64 {
	var out []int64
	for i := range s.order {
		s.pos = i
		out = append(out, s.data()[0].I)
	}
	return out
}
