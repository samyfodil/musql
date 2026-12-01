//go:build ((amd64 || arm64) && (unix || windows)) || js

package jit

import (
	"bytes"
	"testing"
)

// textUnicodeModel is POpTextUnicode's contract: the first byte when it is
// ASCII and not NUL, a fallback for any other cell.
func textUnicodeModel(s []byte) (int64, bool) {
	if len(s) == 0 || s[0] == 0 || s[0] >= 0x80 {
		return 0, true
	}
	return int64(s[0]), false
}

// textInstrModel is POpTextInstr's contract: one past the first match's
// offset with only ASCII before it, 0 for none, a fallback otherwise.
func textInstrModel(s, pat []byte) (int64, bool) {
	i := bytes.Index(s, pat)
	if i < 0 {
		return 0, false
	}
	for _, b := range s[:i] {
		if b >= 0x80 {
			return 0, true
		}
	}
	return int64(i + 1), false
}

// TestEmittedTextOpsMatchModels: POpTextUnicode and POpTextInstr answer
// their models' values, overwriting a register that held something else, and
// send exactly the cells their models do to the fallback.
func TestEmittedTextOpsMatchModels(t *testing.T) {
	if !Available {
		t.Skip("no JIT on this platform")
	}
	strs := testTextStrings(47, 3000)
	strs = append(strs, []byte("é9"), []byte("9é9"), []byte("a\x009"), []byte("\x009"), []byte("abcabcab"), []byte("é"))
	cells, heap := textCells(strs)
	n := len(strs)
	run := func(insns []ProgInsn, want []int64) int64 {
		code, err := EmitProgram(insns, 2)
		if err != nil {
			t.Fatal(err)
		}
		kern, err := Map(code)
		if err != nil {
			t.Fatal(err)
		}
		defer kern.Close()
		regs := make([]int64, 8)
		for i := range regs {
			regs[i] = -7 << 40
		}
		var out, ovf int64
		args := &ProgArgs{N: int64(n), Regs: &regs[0], Out: &out, Overflow: &ovf}
		args.Col[0], args.Col[1], args.Heap[0] = &cells[0], &want[0], &heap[0]
		kern.Call2(args)
		return out
	}
	check := func(name string, op POp, pat []byte, model func([]byte) (int64, bool)) {
		want := make([]int64, n)
		var answered, fallbacks int64
		for i, s := range strs {
			v, fb := model(s)
			if fb {
				want[i] = -1
				fallbacks++
				continue
			}
			want[i] = v
			answered++
		}
		matched := run([]ProgInsn{
			{Op: op, A: 1, B: 0, C: ProgNextRow, Pat: pat},
			{Op: POpLoadCol, A: 2, B: 1},
			{Op: POpCmp, A: 3, B: 1, C: 2, Cond: CondE},
			{Op: POpSkipIfZero, A: 3},
			{Op: POpAccCount},
		}, want)
		fell := run([]ProgInsn{
			{Op: op, A: 1, B: 0, C: 2, Pat: pat},
			{Op: POpJump, A: ProgNextRow},
			{Op: POpAccCount},
		}, want)
		if matched != answered || fell != fallbacks {
			t.Errorf("%s: answers matching %d (want %d), fallbacks %d (want %d) of %d", name, matched, answered, fell, fallbacks, n)
		}
	}
	check("unicode", POpTextUnicode, nil, textUnicodeModel)
	for _, pat := range []string{"9", "ab", "\x00", "zzz", "0123456789abcdef", "a\x009"} {
		p := []byte(pat)
		if bytes.IndexByte(p, 0) >= 0 {
			continue
		}
		check("instr "+pat, POpTextInstr, p, func(s []byte) (int64, bool) { return textInstrModel(s, p) })
	}
}
