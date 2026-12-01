//go:build ((amd64 || arm64) && (unix || windows)) || js

package jit

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
)

// serModel is what VSerOpen and VSerRewind make of a series' inputs: its
// values, or exit when native code leaves the filter to the VDBE.
func serModel(start, stop, step int64, eq *int64, null bool) (vals []int64, exit bool) {
	if step < 0 {
		return nil, true
	}
	if step == 0 {
		step = 1
	}
	if null || start > stop {
		return nil, false
	}
	if eq != nil {
		x := *eq
		if x < start || x > stop || uint64(x-start)%uint64(step) != 0 {
			return nil, false
		}
		return []int64{x}, false
	}
	n := (uint64(stop)-uint64(start))/uint64(step) + 1
	if n == 0 || n > math.MaxInt64 {
		return nil, true
	}
	for v, i := start, uint64(0); i < n; i, v = i+1, v+step {
		vals = append(vals, v)
	}
	return vals, false
}

// TestVMSeriesCursor: a loop over a series cursor native code opens,
// filters, walks and closes reads the values and inputs seriesFilter makes,
// for steps of 0 and more, an equality on the value or none, a NULL input,
// and the inputs from registers or as the engine set them; a negative step
// exits at the rewind, the cursor opened and nothing read.
func TestVMSeriesCursor(t *testing.T) {
	if !Available {
		t.Skip("no JIT on this platform")
	}
	noGC(t)
	// r0..r3 inputs; r4 the value; r5 the sum of values; r6 the count;
	// r7 the step column of the last value; r8 = 1.
	prog := func(more []int) []VInsn {
		return []VInsn{
			{Op: VSerOpen, A: 0, More: more},
			{Op: VSerRewind, A: 0, T: 7},
			{Op: VSerCol, A: 0, B: 0, C: 4},
			{Op: VAdd, A: 4, B: 5, C: 5},
			{Op: VAdd, A: 8, B: 6, C: 6},
			{Op: VSerCol, A: 0, B: 3, C: 7},
			{Op: VSerNext, A: 0, T: 2},
			{Op: VSerClose, A: 0},
			{Op: VExit},
		}
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 4000; i++ {
		start, stop := rng.Int64N(41)-20, rng.Int64N(41)-20
		step := rng.Int64N(9) - 2
		var eq *int64
		x := rng.Int64N(51) - 25
		if rng.IntN(2) == 0 {
			eq = &x
		}
		null := rng.IntN(15) == 0
		fromRegs := rng.IntN(2) == 0
		regs := make([]tvalue, 9)
		regs[5], regs[6], regs[8] = tvalue{Typ: tvInt}, tvalue{Typ: tvInt}, tvalue{Typ: tvInt, I: 1}
		cur := &VCursor{Rewind: 1, Pos: -1, Last: -1}
		in := [4]int64{start, stop, step, x}
		more := []int{-1, -1, -1, -1}
		if eq != nil {
			cur.SEq = 1
		}
		for k := range 4 {
			if fromRegs && (k < 3 || eq != nil) {
				more[k] = k
				regs[k] = tvalue{Typ: tvInt, I: in[k]}
			} else {
				cur.SArg[k] = in[k]
			}
		}
		if null {
			if fromRegs {
				regs[1] = tvalue{Typ: tvNull}
			} else {
				cur.SNullC = 1
			}
		}
		if rng.IntN(3) == 0 {
			// Left open and filtered: State 3.
			p := prog(more)
			p[7] = VInsn{Op: VGoto, T: 8}
			if pc := runVMCursor(t, p, regs, nil, cur, 0); pc == 8 && cur.State != 3 {
				t.Fatalf("an open, filtered cursor: state %d", cur.State)
			}
			if null && fromRegs && cur.SNull != 1<<1 {
				t.Fatalf("a NULL stop: SNull %b", cur.SNull)
			}
			continue
		}
		pc := runVMCursor(t, prog(more), regs, nil, cur, 0)
		vals, exit := serModel(start, stop, step, eq, null)
		name := func() string {
			return fmt.Sprintf("start %d stop %d step %d", start, stop, step)
		}
		if exit {
			if pc != 1 || cur.Ok != 1 || cur.Pos != -1 || cur.State != 1 {
				t.Fatalf("%s: stopped at %d with ok %d pos %d state %d, want the rewind's exit on an open cursor", name(), pc, cur.Ok, cur.Pos, cur.State)
			}
			continue
		}
		var sum int64
		for _, v := range vals {
			sum += v
		}
		if pc != 8 || regs[5].I != sum || regs[6].I != int64(len(vals)) {
			t.Fatalf("%s eq %v null %v: pc %d sum %d count %d, want 8 %d %d", name(), eq, null, pc, regs[5].I, regs[6].I, sum, len(vals))
		}
		if len(vals) > 0 && (regs[7].I != max(step, 1) || regs[4].I != vals[len(vals)-1]) {
			t.Fatalf("%s: last value %d step column %d", name(), regs[4].I, regs[7].I)
		}
		if cur.Ok != 0 || cur.State != 2 || cur.Steps != int64(len(vals)) {
			t.Fatalf("%s: closed cursor ok %d state %d steps %d", name(), cur.Ok, cur.State, cur.Steps)
		}
	}
}

// TestVMSeriesCursorExits: what native code leaves to the VDBE exits with
// the registers and cursor as they were: an input that is not an INTEGER or
// NULL, a cursor the engine did not ready, a column read before the first
// value, and the 2^64 or 2^63 values of the whole range.
func TestVMSeriesCursorExits(t *testing.T) {
	if !Available {
		t.Skip("no JIT on this platform")
	}
	noGC(t)
	regs := []tvalue{{Typ: tvReal, F: 1}, {Typ: tvInt, I: 9}}
	cur := &VCursor{Rewind: 1, Pos: 5, N: 7, Ok: 1}
	if pc := runVMCursor(t, []VInsn{{Op: VSerOpen, A: 0, More: []int{0, 1, -1, -1}}, {Op: VExit}}, regs, nil, cur, 0); pc != 0 || cur.Pos != 5 || cur.N != 7 {
		t.Fatalf("a REAL input: pc %d pos %d n %d", pc, cur.Pos, cur.N)
	}
	cur = &VCursor{Pos: 5, N: 7, Ok: 1}
	for _, op := range []VOp{VSerOpen, VSerRewind, VSerClose} {
		if pc := runVMCursor(t, []VInsn{{Op: op, A: 0, More: []int{-1, -1, -1, -1}}, {Op: VExit}}, regs, nil, cur, 0); pc != 0 || cur.Pos != 5 || cur.Ok != 1 {
			t.Fatalf("op %d on a cursor the engine did not ready: pc %d pos %d ok %d", op, pc, cur.Pos, cur.Ok)
		}
	}
	cur = &VCursor{Rewind: 1, Ok: 1, Pos: -1, N: 3}
	regs[1] = tvalue{Typ: tvInt, I: 9}
	if pc := runVMCursor(t, []VInsn{{Op: VSerCol, A: 0, B: 0, C: 1}, {Op: VExit}}, regs, nil, cur, 0); pc != 0 || regs[1].I != 9 {
		t.Fatalf("a column before the first value: pc %d r1 %+v", pc, regs[1])
	}
	cur = &VCursor{Rewind: 1, Ok: 1, Pos: -1, SArg: [4]int64{math.MinInt64, math.MaxInt64, 1}}
	if pc := runVMCursor(t, []VInsn{{Op: VSerRewind, A: 0, T: 1}, {Op: VExit}}, regs, nil, cur, 0); pc != 0 || cur.Pos != -1 {
		t.Fatalf("the whole range: pc %d pos %d", pc, cur.Pos)
	}
	cur = &VCursor{Rewind: 1, Ok: 1, Pos: -1, SArg: [4]int64{math.MinInt64, math.MaxInt64, 2}}
	if pc := runVMCursor(t, []VInsn{{Op: VSerRewind, A: 0, T: 1}, {Op: VExit}}, regs, nil, cur, 0); pc != 0 || cur.Pos != -1 {
		t.Fatalf("2^63 values: pc %d pos %d", pc, cur.Pos)
	}
}

// TestVMSeriesBound: VSerBound is seriesValueBound of an INTEGER under each
// operator, and exits for any other value or operator and where the bound
// would be past either end.
func TestVMSeriesBound(t *testing.T) {
	if !Available {
		t.Skip("no JIT on this platform")
	}
	noGC(t)
	prog := []VInsn{{Op: VSerBound, A: 0, B: 1, C: 2}, {Op: VExit}}
	vals := []int64{0, 1, -1, 7, math.MaxInt64, math.MinInt64, math.MaxInt64 - 1, math.MinInt64 + 1}
	for _, v := range vals {
		for op := int64(-1); op <= 5; op++ {
			regs := []tvalue{{Typ: tvInt, I: v}, {Typ: tvInt, I: op}, {Typ: tvInt, I: 42}}
			pc := runVMCursor(t, prog, regs, nil, &VCursor{}, 0)
			want, exit := v, false
			switch op {
			case 1:
				want, exit = v+1, v == math.MaxInt64
			case 3:
				want, exit = v-1, v == math.MinInt64
			case 0, 2, 4:
			default:
				exit = true
			}
			if exit {
				if pc != 0 || regs[2].I != 42 {
					t.Fatalf("%d op %d: pc %d r2 %+v, want an exit with r2 kept", v, op, pc, regs[2])
				}
				continue
			}
			if pc != 1 || regs[2].Typ != tvInt || regs[2].I != want {
				t.Fatalf("%d op %d: pc %d r2 %+v, want %d", v, op, pc, regs[2], want)
			}
		}
	}
	for _, regs := range [][]tvalue{
		{{Typ: tvReal, F: 1}, {Typ: tvInt}, {Typ: tvInt, I: 42}},
		{{Typ: tvNull}, {Typ: tvInt}, {Typ: tvInt, I: 42}},
		{{Typ: tvInt, I: 3}, {Typ: tvNull}, {Typ: tvInt, I: 42}},
	} {
		if pc := runVMCursor(t, prog, regs, nil, &VCursor{}, 0); pc != 0 || regs[2].I != 42 {
			t.Fatalf("%+v: pc %d r2 %+v, want an exit", regs[:2], pc, regs[2])
		}
	}
}
