//go:build ((amd64 || arm64) && (unix || windows)) || js

package jit

import (
	"math"
	"math/rand/v2"
	"testing"
	"unsafe"
)

// kbnStepInt64 is func.c's kahanBabuskaNeumaierStepInt64.
func kbnStepInt64(s, e *float64, v int64) {
	if v <= -4503599627370496 || v >= 4503599627370496 {
		sm := v % 16384
		kbnStep(s, e, float64(v-sm))
		kbnStep(s, e, float64(sm))
		return
	}
	kbnStep(s, e, float64(v))
}

// TestFAccSumIntMatchesStepInt64: POpFAccSumInt adds INTEGERs to the float
// sum exactly as kahanBabuskaNeumaierStepInt64 does, the split from 2^52 up
// included, from a seeded state, counting each row.
func TestFAccSumIntMatchesStepInt64(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 8))
	edges := []int64{0, 1, -1, 1<<52 - 1, 1 << 52, 1<<52 + 1, -(1<<52 - 1), -(1 << 52), -(1<<52 + 1),
		1<<53 + 16383, -(1<<53 + 16385), math.MaxInt64, math.MinInt64, math.MaxInt64 - 16383, math.MinInt64 + 1}
	vs := append([]int64(nil), edges...)
	for len(vs) < 4000 {
		switch r.IntN(4) {
		case 0:
			vs = append(vs, int64(r.Uint64()))
		case 1:
			vs = append(vs, r.Int64N(1<<20)-1<<19)
		default:
			vs = append(vs, int64(r.Uint64()>>uint(r.IntN(64))))
		}
	}
	seed := [2]float64{9.2233720368547758e18, -1024}
	code, err := EmitProgram([]ProgInsn{{Op: POpLoadCol, A: 0, B: 0}, {Op: POpFAccSumInt, A: 0, B: 1}}, 1)
	if err != nil {
		t.Fatal(err)
	}
	kern, err := Map(code)
	if err != nil {
		t.Fatal(err)
	}
	defer kern.Close()
	regs := make([]int64, 4)
	var out, ovf int64
	args := &ProgArgs{N: int64(len(vs)), Regs: &regs[0], Out: &out, Overflow: &ovf, FAcc: seed}
	args.Col[0] = (*int64)(unsafe.Pointer(&vs[0]))
	kern.Call2(args)
	s, e := seed[0], seed[1]
	for _, v := range vs {
		kbnStepInt64(&s, &e, v)
	}
	if math.Float64bits(args.FAcc[0]) != math.Float64bits(s) || math.Float64bits(args.FAcc[1]) != math.Float64bits(e) || regs[1] != int64(len(vs)) || ovf != 0 {
		t.Errorf("kernel (%v, %v, %d, ovf %d), Go (%v, %v, %d)", args.FAcc[0], args.FAcc[1], regs[1], ovf, s, e, len(vs))
	}
	// Each value alone from zero, so one wrong step shows by itself.
	for _, v := range edges {
		args := &ProgArgs{N: 1, Regs: &regs[0], Out: &out, Overflow: &ovf}
		args.Col[0] = (*int64)(unsafe.Pointer(&v))
		kern.Call2(args)
		var s, e float64
		kbnStepInt64(&s, &e, v)
		if args.FAcc[0] != s || args.FAcc[1] != e {
			t.Errorf("%d: kernel (%v, %v), Go (%v, %v)", v, args.FAcc[0], args.FAcc[1], s, e)
		}
	}
}
