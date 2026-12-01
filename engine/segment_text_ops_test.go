package engine

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestNativeTextUnicodeInstrMatchTheLoop: unicode(col) and instr(col, 'lit')
// over a clean TEXT column run as the kernel's POpTextUnicode and
// POpTextInstr -- the service block for an empty cell, a NUL or non-ASCII
// first byte, or a match with non-ASCII before it -- and answer as the loop.
func TestNativeTextUnicodeInstrMatchTheLoop(t *testing.T) {
	rng := rand.New(rand.NewSource(53))
	alpha := []string{"a", "b", "7", "9", "x", "é", "€", "ab"}
	for _, withNull := range []bool{false, true} {
		stmts := []string{`CREATE TABLE t(id INTEGER PRIMARY KEY, s TEXT, k INTEGER)`}
		for i := 1; i <= 3000; i++ {
			var b strings.Builder
			for range rng.Intn(30) {
				b.WriteString(alpha[rng.Intn(len(alpha))])
			}
			v := "'" + b.String() + "'"
			switch {
			case withNull && i%13 == 0:
				v = "NULL"
			case i%17 == 0:
				v = "'ab' || char(0) || '9é'"
			case i%19 == 0:
				v = "char(0) || 'x9'"
			case i%23 == 0:
				v = "'é9ab'"
			}
			stmts = append(stmts, fmt.Sprintf(`INSERT INTO t VALUES(%d, %s, %d)`, i, v, i%7))
		}
		// unicode() of an empty cell or a NUL first is NULL, which declines;
		// u has neither, so its unicode() is served.
		stmts = append(stmts, `CREATE TABLE u(id INTEGER PRIMARY KEY, s TEXT, k INTEGER)`,
			`INSERT INTO u SELECT * FROM t WHERE unicode(s) IS NOT NULL`)
		p := newSegPair(t, stmts...)
		for _, q := range []string{
			`SELECT sum(unicode(s)) FROM u`,
			`SELECT max(unicode(s)), min(unicode(s)) FROM u`,
			`SELECT count(*) FROM u WHERE unicode(s) = 97`,
			`SELECT sum(unicode(s)) FROM t`,
			`SELECT sum(instr(s, '9')) FROM t`,
			`SELECT sum(instr(s, 'ab')), count(*) FROM t`,
			`SELECT max(instr(s, 'x7')) FROM t`,
			`SELECT count(*) FROM t WHERE instr(s, '7') > 3`,
			`SELECT count(*) FROM t WHERE instr(s, 'b9') = 0 OR k = 2`,
			`SELECT sum(instr(s, 'zzzzzzzzzzzzzzzzz')) FROM t`, // a 17-byte needle: not native
			`SELECT sum(instr(s, '€')) FROM t`,                 // a non-ASCII needle: not native
			`SELECT sum(instr('xab79', s)) FROM t`,
		} {
			_, want, werr := p.plain(q)
			ResetSegFilterCountersForTest()
			_, got, gerr := p.fast(q)
			served, _ := SegFilterCountersForTest()
			if (werr == nil) != (gerr == nil) {
				t.Fatalf("null=%v %s: kernel error %v, loop error %v", withNull, q, gerr, werr)
			}
			if g, w := fmt.Sprint(typedRows(got)), fmt.Sprint(typedRows(want)); g != w {
				t.Errorf("null=%v %s:\n kernel %s\n loop   %s", withNull, q, g, w)
			}
			if JITEnabled() && served == 0 && !withNull && q != `SELECT sum(unicode(s)) FROM t` {
				t.Errorf("null=%v %s: not served", withNull, q)
			}
		}
	}
}
