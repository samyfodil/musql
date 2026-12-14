package engine

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
)

// An ORDER BY ... LIMIT whose key is integer arithmetic over the columns is
// answered from the blocks, and gives the loop's rows in the loop's order:
// ties in scan order, and a decline wherever the loop's arithmetic would leave
// the integers.
func TestColumnarOrderLimitExpressionKey(t *testing.T) {
	stmts := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, lo INTEGER, hi INTEGER, r REAL, n INTEGER)`,
		`CREATE TABLE big(a INTEGER, b INTEGER)`,
		`CREATE TABLE w(k INTEGER PRIMARY KEY, v INTEGER) WITHOUT ROWID`,
	}
	rng := rand.New(rand.NewSource(634))
	for i := 1; i <= 900; i++ {
		n := "NULL"
		if i%3 != 0 {
			n = fmt.Sprint(rng.Intn(50))
		}
		stmts = append(stmts,
			fmt.Sprintf(`INSERT INTO t VALUES(%d,%d,%d,%d,%s)`, i, rng.Intn(5), rng.Intn(1000)-500, rng.Intn(9), n),
			fmt.Sprintf(`INSERT INTO w VALUES(%d,%d)`, 1000-i, rng.Intn(7)))
	}
	stmts = append(stmts,
		`INSERT INTO big VALUES(9223372036854775807, 1), (-9223372036854775808, -1), (4611686018427387904, 2), (5, 0), (7, 3)`)
	p := newSegPair(t, stmts...)

	queries := []struct {
		sql        string
		wantServed bool
	}{
		{`SELECT id, hi FROM t ORDER BY hi + lo LIMIT 10`, true},
		{`SELECT id, hi FROM t ORDER BY hi + lo DESC LIMIT 10`, true},
		{`SELECT id, lo FROM t ORDER BY lo * 2 LIMIT 25`, true}, // ties: scan order
		{`SELECT id, lo FROM t ORDER BY lo - 7 DESC LIMIT 25`, true},
		{`SELECT id, hi FROM t ORDER BY -hi LIMIT 10`, true},
		{`SELECT id, hi FROM t ORDER BY hi % 7, hi / 3 DESC LIMIT 30`, true},
		{`SELECT id, hi FROM t ORDER BY hi / (lo + 1) LIMIT 10`, true},
		{`SELECT id, hi FROM t ORDER BY id % 10, hi - id LIMIT 15`, true},
		{`SELECT id, hi FROM t ORDER BY lo, hi * hi DESC LIMIT 12`, true},
		{`SELECT id, hi FROM t ORDER BY (hi + 3000000000) * lo LIMIT 10`, true},
		{`SELECT id, hi FROM t ORDER BY hi + lo LIMIT 10 OFFSET 5`, true},
		{`SELECT hi, lo FROM t ORDER BY 1 + lo LIMIT 1000`, true},
		{`SELECT hi, lo FROM t ORDER BY lo LIMIT 1000`, true},
		// The loop's arithmetic leaves the integers: the loop answers.
		{`SELECT id, hi FROM t ORDER BY hi / lo LIMIT 10`, false}, // lo = 0 is NULL
		{`SELECT id, hi FROM t ORDER BY hi % lo LIMIT 10`, false},
		{`SELECT a, b FROM big ORDER BY a + b LIMIT 3`, false},   // overflow is REAL
		{`SELECT a, b FROM big ORDER BY a * 2 LIMIT 3`, false},   // overflow is REAL
		{`SELECT a, b FROM big ORDER BY 0 - a LIMIT 3`, false},   // -MinInt64 is REAL
		{`SELECT a, b FROM big ORDER BY a / b LIMIT 3`, false},   // b = 0, and MinInt64/-1
		{`SELECT id, hi FROM t ORDER BY r + lo LIMIT 10`, false}, // a REAL column
		{`SELECT id, hi FROM t ORDER BY n + lo LIMIT 10`, false}, // a NULL-bearing column
		{`SELECT k, v FROM w ORDER BY v + 1 LIMIT 10`, false},    // WITHOUT ROWID
		{`SELECT id, hi + 1 FROM t ORDER BY hi + lo LIMIT 10`, false},
	}
	check := func(label string) {
		for _, q := range queries {
			want := typedRows(p.mustPlain(q.sql))
			ResetSegFilterCountersForTest()
			got := typedRows(p.mustFast(q.sql))
			served, _ := SegFilterCountersForTest()
			if !slices.Equal(got, want) {
				i := 0
				for i < min(len(got), len(want)) && got[i] == want[i] {
					i++
				}
				t.Errorf("%s: %s: %d rows, loop %d; first difference at row %d", label, q.sql, len(got), len(want), i)
			}
			if JITEnabled() && q.wantServed && served == 0 {
				t.Errorf("%s: %s: the fast path never ran", label, q.sql)
			}
			if JITEnabled() && !q.wantServed && served != 0 {
				t.Errorf("%s: %s: served a key the loop computes outside the integers", label, q.sql)
			}
		}
	}
	check("segments")
	p.delta(`INSERT INTO t VALUES(5000, 0, -499, 1, 1)`, `UPDATE t SET hi = -600 WHERE id = 17`, `DELETE FROM t WHERE id = 3`)
	check("with a log")
}
