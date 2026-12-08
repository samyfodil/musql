package engine

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestBoundOrWalksIndex: "b = ?1 OR b > ?1" combines into one range on tb, as
// whereCombineDisjuncts compares two references to one variable equal, and
// "b = ? OR b > ?" walks tb once per disjunct; both read rows in tb's order,
// and re-running the statement with other bindings keeps that walk (#608).
func TestBoundOrWalksIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.musq")
	buildDB(t, path, `CREATE TABLE t(a INTEGER, b INTEGER, c TEXT)`, `CREATE INDEX tb ON t(b)`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	for i := range 60 {
		if err := n.Exec(fmt.Sprintf(`INSERT INTO t VALUES(%d, %d, 'c%d')`, i, i%7, i%5)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := n.Commit(); err != nil {
		t.Fatal(err)
	}
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	walk := func(bs ...int64) []int64 {
		var out []int64
		for _, b := range bs {
			for i := range int64(60) {
				if i%7 == b {
					out = append(out, i)
				}
			}
		}
		return out
	}
	real25, int2, int4, real45 := Value{Typ: Float, F: 2.5}, Value{Typ: Int, I: 2}, Value{Typ: Int, I: 4}, Value{Typ: Float, F: 4.5}
	for _, c := range []struct {
		q    string
		args []Value
		want []int64
	}{
		{`SELECT a FROM t WHERE b = ?1 OR b > ?1`, []Value{real25}, walk(3, 4, 5, 6)},
		{`SELECT a FROM t WHERE b = ?1 OR b > ?1`, []Value{int2}, walk(2, 3, 4, 5, 6)},
		{`SELECT a FROM t WHERE b = ?1 OR b > ?1`, []Value{int4}, walk(4, 5, 6)},
		{`SELECT a FROM t WHERE b = ? OR b > ?`, []Value{real25, real25}, walk(3, 4, 5, 6)},
		{`SELECT a FROM t WHERE b = ? OR b > ?`, []Value{int2, int2}, walk(2, 3, 4, 5, 6)},
		{`SELECT a FROM t WHERE b = ? OR b > ?`, []Value{int2, real45}, walk(2, 5, 6)},
		{`SELECT a FROM t WHERE b = ? OR b < ?`, []Value{int4, real25}, walk(4, 0, 1, 2)},
	} {
		_, rows, err := p.QueryArgs(c.q, c.args)
		if err != nil {
			t.Fatalf("%s %v: %v", c.q, c.args, err)
		}
		var got []int64
		for _, r := range rows {
			got = append(got, r[0].I)
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s %v:\n got  %v\n want %v", c.q, c.args, got, c.want)
		}
	}
}
