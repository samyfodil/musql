package engine_test

import (
	"bytes"
	"cmp"
	"fmt"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/samyfodil/musql/engine"
)

// TestOrderByMatchesReference: ORDER BY over an unindexed table, long enough
// for the sorter's radix path, answers what a stable sort of the rows in
// rowid order does -- INTEGER keys, TEXT keys, keys mixing NULLs, REALs and
// TEXT, several keys, DESC, and under LIMIT and OFFSET.
func TestOrderByMatchesReference(t *testing.T) {
	db, err := engine.Create(filepath.Join(t.TempDir(), "order.musq"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Discard() })
	mustExec(t, db, `CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c)`)
	rng := rand.New(rand.NewSource(634))
	const n = 3000
	type row struct {
		id   int64
		a    int64
		b    string
		c    engine.Value
		cSQL string
	}
	rows := make([]row, n)
	for i := range rows {
		r := row{id: int64(i + 1), a: int64(rng.Intn(101) - 50), b: fmt.Sprintf("k%02d", rng.Intn(60))}
		switch rng.Intn(4) {
		case 0:
			r.c, r.cSQL = engine.Value{Typ: engine.Null}, "NULL"
		case 1:
			f := float64(rng.Intn(40)) - 19.5
			r.c, r.cSQL = engine.Value{Typ: engine.Float, F: f}, fmt.Sprintf("%g", f)
		case 2:
			s := fmt.Sprintf("s%d", rng.Intn(30))
			r.c, r.cSQL = engine.Value{Typ: engine.Text, S: []byte(s)}, "'"+s+"'"
		default:
			v := int64(rng.Intn(40) - 20)
			r.c, r.cSQL = engine.Value{Typ: engine.Int, I: v}, fmt.Sprint(v)
		}
		rows[i] = r
	}
	for lo := 0; lo < n; lo += 500 {
		var vals []string
		for _, r := range rows[lo:min(lo+500, n)] {
			vals = append(vals, fmt.Sprintf("(%d,%d,'%s',%s)", r.id, r.a, r.b, r.cSQL))
		}
		mustExec(t, db, "INSERT INTO t VALUES"+strings.Join(vals, ","))
	}
	// classOf and numOf order c as SQLite does: NULL, then numbers by value,
	// then TEXT by its bytes.
	classOf := func(v engine.Value) int {
		switch v.Typ {
		case engine.Null:
			return 0
		case engine.Int, engine.Float:
			return 1
		}
		return 2
	}
	numOf := func(v engine.Value) float64 {
		if v.Typ == engine.Int {
			return float64(v.I)
		}
		return v.F
	}
	cmpC := func(x, y engine.Value) int {
		if c := cmp.Compare(classOf(x), classOf(y)); c != 0 {
			return c
		}
		if classOf(x) == 1 {
			return cmp.Compare(numOf(x), numOf(y))
		}
		return bytes.Compare(x.S, y.S)
	}
	// dOf is d, a key mixing NULLs, INTEGERs and TEXT with no REAL.
	dOf := func(a int64, b string) engine.Value {
		switch a % 3 {
		case 0:
			return engine.Value{Typ: engine.Null}
		case 1, -1:
			return engine.Value{Typ: engine.Int, I: a}
		}
		return engine.Value{Typ: engine.Text, S: []byte(b)}
	}
	keys := map[string]func(x, y row) int{
		"a":   func(x, y row) int { return cmp.Compare(x.a, y.a) },
		"b":   func(x, y row) int { return strings.Compare(x.b, y.b) },
		"c":   func(x, y row) int { return cmpC(x.c, y.c) },
		"id":  func(x, y row) int { return cmp.Compare(x.id, y.id) },
		"a+1": func(x, y row) int { return cmp.Compare(x.a, y.a) },
		"d":   func(x, y row) int { return cmpC(dOf(x.a, x.b), dOf(y.a, y.b)) },
	}
	for _, tc := range []struct {
		order         string
		limit, offset int
	}{
		{"a", -1, 0},
		{"a DESC", -1, 0},
		{"a, b DESC", -1, 0},
		{"b DESC, a", -1, 0},
		{"c", -1, 0},
		{"c DESC, a", -1, 0},
		{"a DESC, c", -1, 0},
		{"a+1", -1, 0},
		{"a", 37, 11},
		{"b, c DESC", 50, 0},
		{"c", 25, 2990},
		{"d", -1, 0},
		{"d DESC, a", -1, 0},
	} {
		want := slices.Clone(rows)
		slices.SortStableFunc(want, func(x, y row) int {
			for _, term := range strings.Split(tc.order, ", ") {
				name, desc := strings.CutSuffix(term, " DESC")
				if c := keys[name](x, y); c != 0 {
					if desc {
						return -c
					}
					return c
				}
			}
			return 0
		})
		q := "SELECT id, a, b FROM t ORDER BY " + strings.ReplaceAll(tc.order, "d", "CASE a % 3 WHEN 0 THEN NULL WHEN 1 THEN a WHEN -1 THEN a ELSE b END")
		if tc.limit >= 0 {
			q += fmt.Sprintf(" LIMIT %d OFFSET %d", tc.limit, tc.offset)
			want = want[min(tc.offset, n):min(tc.offset+tc.limit, n)]
		}
		_, got, err := db.Query(q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: %d rows, want %d", q, len(got), len(want))
		}
		for i, w := range want {
			g := got[i]
			if g[0].I != w.id || g[1].I != w.a || string(g[2].S) != w.b {
				t.Fatalf("%s: row %d is (%d,%d,%s), want (%d,%d,%s)", q, i, g[0].I, g[1].I, g[2].S, w.id, w.a, w.b)
			}
		}
	}
}
