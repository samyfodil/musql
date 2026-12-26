package engine

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/bits"
)

// Zone maps: the minimum and maximum of an int64 column over each run of
// segFilterBatch rows, and over the whole segment. Built on first use and kept
// with the segment, like the NULL indicators (segment_nullidx.go); nothing is
// written to the file, so a file built by any version reads the same.
//
// They answer two questions without touching the rows: can any row of this run
// satisfy a predicate (skip it), and must every row (take it whole). And the
// segment-wide range bounds what a sum over the column can reach.
type segZones struct {
	min, max   int64
	zmin, zmax []int64 // per run of segFilterBatch rows
}

// intZones returns col's zones, or false when col is not a clean int64 block.
func (s *segment) intZones(col int) (*segZones, bool) {
	s.zoneMu.Lock()
	defer s.zoneMu.Unlock()
	if z, ok := s.zones[col]; ok {
		return z, z != nil
	}
	if s.zones == nil {
		s.zones = map[int]*segZones{}
	}
	vals, ok := segCleanInt64Column(s, col)
	if !ok || len(vals) < s.nRows {
		s.zones[col] = nil
		return nil, false
	}
	z := &segZones{min: math.MaxInt64, max: math.MinInt64}
	for lo := 0; lo < s.nRows; lo += segFilterBatch {
		hi := min(lo+segFilterBatch, s.nRows)
		mn, mx := vals[lo], vals[lo]
		for _, v := range vals[lo+1 : hi] {
			mn, mx = min(mn, v), max(mx, v)
		}
		z.zmin, z.zmax = append(z.zmin, mn), append(z.zmax, mx)
		z.min, z.max = min(z.min, mn), max(z.max, mx)
	}
	s.zones[col] = z
	return z, true
}

// zoneVerdict says what a run's range means for p: segZoneNone (no row can
// match), segZoneAll (every row does) or segZoneSome.
const (
	segZoneSome = iota
	segZoneNone
	segZoneAll
)

func segZoneVerdict(p segPred, mn, mx int64) int {
	x := p.Val.I
	switch p.Op {
	case segGT:
		if mx <= x {
			return segZoneNone
		}
		if mn > x {
			return segZoneAll
		}
	case segGE:
		if mx < x {
			return segZoneNone
		}
		if mn >= x {
			return segZoneAll
		}
	case segLT:
		if mn >= x {
			return segZoneNone
		}
		if mx < x {
			return segZoneAll
		}
	case segLE:
		if mn > x {
			return segZoneNone
		}
		if mx <= x {
			return segZoneAll
		}
	case segEQ:
		if x < mn || x > mx {
			return segZoneNone
		}
		if mn == x && mx == x {
			return segZoneAll
		}
	case segNE:
		if mn == x && mx == x {
			return segZoneNone
		}
		if x < mn || x > mx {
			return segZoneAll
		}
	}
	return segZoneSome
}

// segSumCannotOverflow reports whether n values within [mn, mx] sum without any
// partial sum overflowing an int64, in any order: n * max(|mn|, |mx|) fits.
func segSumCannotOverflow(n int, mn, mx int64) bool {
	abs := func(v int64) uint64 {
		if v < 0 {
			return uint64(-(v + 1)) + 1
		}
		return uint64(v)
	}
	hi, lo := bits.Mul64(uint64(n), max(abs(mn), abs(mx)))
	return hi == 0 && lo <= math.MaxInt64
}

// segFilterSumZoned is one segment's sum(col) over rows satisfying preds, all
// integer comparisons on clean int64 columns, when the column's range proves
// the sum cannot overflow. It reports false when that proof or a zone is not
// available; the checked loop answers then.
func segFilterSumZoned(s *segment, preds []segPred, col int) (sum int64, matched int, ok bool) {
	vals, okv := segCleanInt64Column(s, col)
	vz, okz := s.intZones(col)
	if !okv || !okz || !segSumCannotOverflow(s.nRows, vz.min, vz.max) {
		return 0, 0, false
	}
	zones := make([]*segZones, len(preds))
	for i, p := range preds {
		if p.Val.Typ != Int {
			return 0, 0, false
		}
		if zones[i], okz = s.intZones(p.Col); !okz {
			return 0, 0, false
		}
	}
	// The vector kernel takes every run the zone maps leave undecided, as one
	// call per stretch of consecutive such runs; without one, each run is
	// filtered into flags and summed branch-free.
	kern := jitFilterSumKernel(preds)
	var cols [][]int64
	if kern != nil {
		if c, ok := segPredColumns(s, preds); ok && len(vals) >= s.nRows {
			cols = c
			for _, c := range cols {
				if len(c) < s.nRows {
					kern = nil
				}
			}
		} else {
			kern = nil
		}
	}
	pending := -1 // start of the undecided stretch the kernel has yet to take
	flush := func(end int) {
		if pending >= 0 {
			sm, n := jitFilterSumRange(kern, cols, preds, vals, pending, end)
			sum += sm
			matched += n
			pending = -1
		}
	}
	var flags [segFilterBatch]uint8
	for b, lo := 0, 0; lo < s.nRows; b, lo = b+1, lo+segFilterBatch {
		hi := min(lo+segFilterBatch, s.nRows)
		all := true
		skip := false
		for i, p := range preds {
			switch segZoneVerdict(p, zones[i].zmin[b], zones[i].zmax[b]) {
			case segZoneNone:
				skip = true
			case segZoneSome:
				all = false
			}
		}
		if skip || all {
			flush(lo)
		}
		if skip {
			continue
		}
		if !all && kern != nil {
			if pending < 0 {
				pending = lo
			}
			continue
		}
		if all {
			sum += segSumInt64s(vals[lo:hi])
			matched += hi - lo
			continue
		}
		// A copy, not a loop setting each flag: that loop is as sensitive to
		// where it lands as a sum's (segSumInt64s).
		live := flags[:hi-lo]
		copy(live, segAllLive[:])
		for _, p := range preds {
			segApplyPred(s, p, lo, live)
		}
		sm, n := segSumFlagged(vals[lo:hi], live)
		sum += sm
		matched += n
	}
	flush(s.nRows)
	return sum, matched, true
}

// segAllLive is a run's flags before any predicate is applied.
var segAllLive = [segFilterBatch]uint8(bytes.Repeat([]byte{1}, segFilterBatch))

// segSumInt64s adds vals. The caller has proved that no sum of any of them
// overflows (segSumCannotOverflow), so the four partial sums are exact and need
// no check. Unrolled because a loop of one addition a turn runs 1.7x slower
// where the linker happens to lay it across a 64-byte line.
func segSumInt64s(vals []int64) int64 {
	var a, b, c, d int64
	i := 0
	for ; i <= len(vals)-4; i += 4 {
		q := vals[i : i+4 : i+4]
		a += q[0]
		b += q[1]
		c += q[2]
		d += q[3]
	}
	for _, v := range vals[i:] {
		a += v
	}
	return a + b + c + d
}

// segSumFlagged adds the values whose flag in live, 0 or 1, is set, and
// counts them. It is unrolled, and its sums exact, as segSumInt64s is. The
// flags are counted apart, eight a word: in one loop with the four sums, Go
// runs out of registers.
func segSumFlagged(vals []int64, live []uint8) (sum int64, n int) {
	live = live[:len(vals)]
	var a, b, c, d int64
	i := 0
	for ; i <= len(vals)-4; i += 4 {
		q, f := vals[i:i+4:i+4], live[i:i+4:i+4]
		a += q[0] & -int64(f[0])
		b += q[1] & -int64(f[1])
		c += q[2] & -int64(f[2])
		d += q[3] & -int64(f[3])
	}
	for ; i < len(vals); i++ {
		a += vals[i] & -int64(live[i])
	}
	for ; len(live) >= 8; live = live[8:] {
		n += bits.OnesCount64(binary.LittleEndian.Uint64(live))
	}
	for _, f := range live {
		n += int(f)
	}
	return a + b + c + d, n
}

// realWholeMag is the greatest magnitude in REAL column col when every value
// in it is a whole number a double holds exactly (segWholeMag), its NULLs
// aside: what a sum over the column adds without rounding. Kept with the
// segment, as the zones are.
func (s *segment) realWholeMag(col int) (uint64, bool) {
	s.zoneMu.Lock()
	mag, ok := s.wholeMags[col]
	s.zoneMu.Unlock()
	if ok {
		return mag, mag != math.MaxUint64
	}
	mag = math.MaxUint64
	if vals, ok := s.realNullNaN(col); ok && len(vals) >= s.nRows {
		mag = 0
		for _, f := range vals[:s.nRows] {
			if f != f {
				continue
			}
			m := segWholeMag(f)
			if m == math.MaxUint64 {
				mag = m
				break
			}
			mag = max(mag, m)
		}
	}
	s.zoneMu.Lock()
	if s.wholeMags == nil {
		s.wholeMags = map[int]uint64{}
	}
	s.wholeMags[col] = mag
	s.zoneMu.Unlock()
	return mag, mag != math.MaxUint64
}
