//go:build ((amd64 || arm64) && (unix || windows)) || js

package jit

import (
	"bytes"
	"math/rand"
	"testing"
)

func testTextAccStrings(rng *rand.Rand, n int) [][]byte {
	out := [][]byte{nil, {0}, {0, 0}, {0x7f}, {0x80}, {0xff}, {0xff, 0}, []byte("abcdefgh"), []byte("abcdefghi"),
		[]byte("abcdefg"), []byte("abcdefgh\x00"), []byte("abcdefgh\xff"), bytes.Repeat([]byte{0xff}, 17)}
	alphabet := []byte{0, 1, 'a', 'b', 0x7f, 0x80, 0xc3, 0xfe, 0xff}
	for len(out) < n {
		// Shared prefixes of every length, so words, the byte tail and the
		// lengths each decide some comparisons.
		b := append([]byte(nil), out[rng.Intn(len(out))]...)
		if len(b) > 0 && rng.Intn(3) == 0 {
			b = b[:rng.Intn(len(b))]
		}
		for range rng.Intn(20) {
			b = append(b, alphabet[rng.Intn(len(alphabet))])
		}
		out = append(out, b)
	}
	return out
}

// TestEmittedTextAccMatchesBinary: POpTextAccMin and POpTextAccMax keep the
// cell whose bytes bytes.Compare (the BINARY collation) puts first or last,
// over every row, over the rows a filter keeps, and across a service stop.
func TestEmittedTextAccMatchesBinary(t *testing.T) {
	if !Available {
		t.Skip("no JIT on this platform")
	}
	defer SetFusion(true)
	rng := rand.New(rand.NewSource(47))
	pool := testTextAccStrings(rng, 2000)
	for _, fused := range []bool{true, false} {
		SetFusion(fused)
		for _, op := range []POp{POpTextAccMin, POpTextAccMax} {
			for _, shape := range []string{"all", "filtered", "service"} {
				insns := []ProgInsn{{Op: POpLoadCol, A: 1, B: 0}}
				switch shape {
				case "filtered":
					insns = append(insns,
						ProgInsn{Op: POpLoadCol, A: 3, B: 1},
						ProgInsn{Op: POpSetConst, A: 4, B: 0},
						ProgInsn{Op: POpCmp, A: 5, B: 3, C: 4, Cond: CondNE},
						ProgInsn{Op: POpSkipIfZero, A: 5})
				case "service":
					insns = append(insns, ProgInsn{Op: POpService, A: 0})
				}
				insns = append(insns, ProgInsn{Op: op, A: 1, B: 2, C: 0})
				code, err := EmitProgram(insns, 2)
				if err != nil {
					t.Fatal(err)
				}
				kern, err := Map(code)
				if err != nil {
					t.Fatal(err)
				}
				for trial := range 300 {
					strs := make([][]byte, 1+rng.Intn(60))
					keep := make([]int64, len(strs))
					for i := range strs {
						strs[i] = pool[rng.Intn(len(pool))]
						keep[i] = int64(rng.Intn(3))
					}
					var want []byte
					rows := int64(0)
					for i, s := range strs {
						if shape == "filtered" && keep[i] == 0 {
							continue
						}
						c := bytes.Compare(s, want)
						if rows == 0 || op == POpTextAccMin && c < 0 || op == POpTextAccMax && c > 0 {
							want = s
						}
						rows++
					}
					cells, heap := textCells(strs)
					regs := make([]int64, 8)
					var out, ovf int64
					args := &ProgArgs{N: int64(len(strs)), Regs: &regs[0], Out: &out, Overflow: &ovf}
					args.Col[0], args.Col[1], args.Heap[0], args.HeapLen[0] = &cells[0], &keep[0], &heap[0], int64(len(heap))
					runWithServices(t, kern, args, len(strs), func(int, int) {})
					if regs[2] != rows {
						t.Fatalf("fused=%v op %d %s trial %d: counted %d rows, want %d", fused, op, shape, trial, regs[2], rows)
					}
					if rows == 0 {
						if out != -1 {
							t.Fatalf("fused=%v op %d %s trial %d: no rows left %#x", fused, op, shape, trial, out)
						}
						continue
					}
					if got := heap[uint32(out) : uint32(out)+uint32(out>>32)]; !bytes.Equal(got, want) {
						t.Fatalf("fused=%v op %d %s trial %d: kept %q, want %q", fused, op, shape, trial, got, want)
					}
				}
				kern.Close()
			}
		}
	}
}
