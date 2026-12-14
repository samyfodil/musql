package engine

import "strings"

// A comparison of a clean TEXT column with a bound TEXT parameter, answered
// in a compiled program as an integer comparison of keys.
//
// segTextKey packs a value's first 7 bytes, zero-padded, over its length
// (capped at 255). For a bound of at most 7 bytes, two keys order as memcmp
// orders the values, ties by length: where the padded bytes differ, the first
// difference is a real byte against a smaller one or the padding, which is
// where memcmp decides too; where they are equal, the bound is a prefix of the
// other value, and the length decides. Equal keys are equal values. A longer
// bound is not one a key decides, and the statement goes to the loop.

// segTextKeyMax is the longest bound a key compares exactly.
const segTextKeyMax = 7

// segTextKey is b's key, its sign bit flipped so that a signed comparison
// orders keys as unsigned ones.
func segTextKey(b []byte) int64 {
	var k uint64
	for i := range segTextKeyMax {
		k <<= 8
		if i < len(b) {
			k |= uint64(b[i])
		}
	}
	k = k<<8 | uint64(min(len(b), 255))
	return int64(k ^ 1<<63)
}

// textKeys is clean TEXT column col's keys, built once per segment and kept.
func (s *segment) textKeys(col int) ([]int64, bool) {
	cells, heap, ok := segVecColumn(s, col)
	if !ok {
		return nil, false
	}
	s.prefMu.Lock()
	defer s.prefMu.Unlock()
	if k, have := s.keyIdx[col]; have {
		return k, k != nil
	}
	if s.keyIdx == nil {
		s.keyIdx = make(map[int][]int64)
	}
	out := make([]int64, s.nRows)
	for i, raw := range cells[:s.nRows] {
		o, n := uint32(raw), uint32(raw>>32)
		if int(o)+int(n) > len(heap) {
			s.keyIdx[col] = nil
			return nil, false
		}
		out[i] = segTextKey(heap[o : o+n])
	}
	s.keyIdx[col] = out
	return out, true
}

// segTextBound is a register a program reads a bound parameter's key from.
type segTextBound struct {
	reg, param int
}

// segTextKeyCmps is the comparisons of body a program answers over keys: a
// column of cursor (one keyCol admits) against a bound parameter, in
// registers each loaded once and read by such comparisons alone, under the
// BINARY collation and no numeric affinity, which would convert the
// parameter. It returns them as instructions, with the registers holding a
// column's key and those holding a parameter's.
func segTextKeyCmps(body []Instruction, cursor int, keyCol func(int) bool) (cmps map[[4]int]bool, loads, bounds map[int]bool) {
	var rb segRegsBuf
	writes := map[int]int{}
	for _, in := range body {
		_, w, _, ok := segInsnRegsInto(in, &rb)
		if !ok {
			return nil, nil, nil
		}
		for _, r := range w {
			writes[r]++
		}
	}
	colOf, isVar := map[int]int{}, map[int]bool{}
	for _, in := range body {
		switch {
		case in.Op == OpColumn && in.P1 == cursor && writes[in.P3] == 1 && keyCol(in.P2):
			colOf[in.P3] = in.P2
		case in.Op == OpVariable && writes[in.P2] == 1:
			isVar[in.P2] = true
		}
	}
	cand := map[int]bool{}
	for i, in := range body {
		switch in.Op {
		case OpGt, OpGe, OpLt, OpLe, OpEq, OpNe:
		default:
			continue
		}
		coll, _ := in.P4.(string)
		if in.P4 != nil && !strings.EqualFold(coll, "BINARY") || in.P5&(p5JumpIfNull|p5NullEq) != 0 {
			continue
		}
		if aff := affinity(in.P5 & p5AffMask); aff != affText && aff != affNone {
			continue
		}
		_, c1 := colOf[in.P1]
		_, c3 := colOf[in.P3]
		if c1 && isVar[in.P3] || c3 && isVar[in.P1] {
			cand[i] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for i, in := range body {
			r, _, _, _ := segInsnRegsInto(in, &rb)
			for _, x := range r {
				_, isCol := colOf[x]
				if cand[i] || !isCol && !isVar[x] {
					continue
				}
				delete(colOf, x)
				delete(isVar, x)
				changed = true
			}
			if cand[i] {
				_, c1 := colOf[in.P1]
				_, c3 := colOf[in.P3]
				if !(c1 && isVar[in.P3] || c3 && isVar[in.P1]) {
					delete(cand, i)
					changed = true
				}
			}
		}
	}
	if len(cand) == 0 {
		return nil, nil, nil
	}
	cmps, loads, bounds = map[[4]int]bool{}, map[int]bool{}, map[int]bool{}
	for i := range cand {
		in := body[i]
		cmps[[4]int{int(in.Op), in.P1, in.P2, in.P3}] = true
		for _, r := range []int{in.P1, in.P3} {
			if _, ok := colOf[r]; ok {
				loads[r] = true
			} else {
				bounds[r] = true
			}
		}
	}
	return cmps, loads, bounds
}

// segTextKeyCols is the columns segTextKeyCmps would compare by key, were
// each clean TEXT.
func segTextKeyCols(body []Instruction, cursor int) []int {
	_, loads, _ := segTextKeyCmps(body, cursor, func(int) bool { return true })
	var out []int
	for _, in := range body {
		if in.Op == OpColumn && in.P1 == cursor && loads[in.P3] {
			out = append(out, in.P2)
		}
	}
	return out
}
