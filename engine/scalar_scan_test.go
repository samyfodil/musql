package engine

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestMinMaxCodesItsArgumentOnce: a min() or max() whose anchor row nothing
// reads evaluates its argument once a row, as C's does. With a bare column,
// which reads the row the census picks, the census keeps its own copy.
func TestMinMaxCodesItsArgumentOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.musq")
	buildDB(t, path, `CREATE TABLE t(v INTEGER, s TEXT)`, `INSERT INTO t VALUES (1, 'b'), (2, 'a'), (NULL, 'c')`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, c := range []struct {
		q     string
		calls int
	}{
		{`SELECT max(upper(s)) FROM t`, 1},
		{`SELECT min(upper(s)), count(*) FROM t`, 1},
		{`SELECT max(upper(s)) FROM t GROUP BY v`, 1},
		{`SELECT max(upper(s)), v FROM t`, 2},
		{`SELECT max(upper(s)), v FROM t GROUP BY v % 2`, 2},
	} {
		stmt, err := ParseSelect(c.q)
		if err != nil {
			t.Fatal(err)
		}
		prog, err := compileSelectScan(p, stmt, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		calls := 0
		for _, in := range prog.Insns {
			if in.Op == OpFunction && in.P4 == "upper" {
				calls++
			}
		}
		if calls != c.calls {
			t.Errorf("%s: upper() coded %d times, want %d", c.q, calls, c.calls)
		}
	}
}

// TestScalarFamilyAnswersAsTheCascade: a call that skips the dispatchers its
// name's family rules out answers what the whole cascade answers, for every
// function the executor serves, over arguments of every storage class.
func TestScalarFamilyAnswersAsTheCascade(t *testing.T) {
	samples := []Value{{Typ: Int, I: 3}, {Typ: Float, F: 1.5}, {Typ: Text, S: []byte("ab7")}, {Typ: Blob, S: []byte{0x61, 0xe2}}, {Typ: Null}}
	call := func(f func() (Value, error)) (out string) {
		defer func() {
			if r := recover(); r != nil {
				out = fmt.Sprint("panic: ", r)
			}
		}()
		v, err := f()
		return fmt.Sprintf("%d:%d:%v:%q:%v", v.Typ, v.I, v.F, v.S, err)
	}
	for name := range supportedFuncs {
		if strings.HasPrefix(name, "random") {
			continue // no two calls answer alike
		}
		lo, hi, ok := funcArity(name)
		if !ok {
			lo, hi = 1, 1
		}
		fam := scalarFamilyOf(name)
		for n := lo; n <= min(max(hi, lo), lo+2); n++ {
			for i := range samples {
				args := make([]Value, n)
				for j := range args {
					args[j] = samples[(i+j)%len(samples)]
				}
				for _, enc := range []TextEncoding{UTF8, UTF16LE} {
					var got, want string
					// A call reading the clock (julianday() is now) can see it
					// tick between the two; a real difference repeats.
					for range 3 {
						want = call(func() (Value, error) { return callScalarFuncEnc(name, slices.Clone(args), false, enc, 0) })
						got = call(func() (Value, error) { return callScalarFuncIn(fam, name, slices.Clone(args), false, enc, 0) })
						if got == want {
							break
						}
					}
					if got != want {
						t.Errorf("%s%v (family %d, %v): %s, want %s", name, args, fam, enc, got, want)
					}
				}
			}
		}
	}
}
