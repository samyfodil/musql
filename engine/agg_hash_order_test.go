package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// A GROUP BY whose ORDER BY asks for exactly the order the hash drain already
// emits must NOT build a sorter -- and one that asks for any other order must.
//
// Both directions are asserted. The first is the optimization; the second is
// what keeps it honest, because the cheap way to "pass" the first is to take
// the hash path for every ORDER BY, which would silently emit ascending group
// order for a query that asked for descending.
func TestGroupByOrderKeyUsesHashDrain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "h.musq")
	db, err := Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Discard() })
	db.Exec(`CREATE TABLE t(k INTEGER, j INTEGER, v INTEGER)`)
	for i := 0; i < 60; i++ {
		db.Exec(fmt.Sprintf(`INSERT INTO t VALUES(%d,%d,%d)`, i%5, i%3, i))
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	rp, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer rp.Close()

	// wantSort: an ORDER BY sorter follows the drain, which only then may
	// emit groups out of the ORDER BY's order.
	for _, tc := range []struct {
		sql      string
		wantHash bool
		wantSort bool
	}{
		{`SELECT k, count(*), sum(v) FROM t GROUP BY k ORDER BY k`, true, false},
		{`SELECT k, j, count(*) FROM t GROUP BY k, j ORDER BY k, j`, true, false},
		{`SELECT k, count(*) FROM t GROUP BY k ORDER BY k LIMIT 2`, true, false},
		// The DESC the ORDER BY pushes onto the keys reverses the drain, which
		// then emits the groups in the ORDER BY's order.
		{`SELECT k, count(*) FROM t GROUP BY k ORDER BY k DESC`, true, false},
		{`SELECT k, j, count(*) FROM t GROUP BY k, j ORDER BY k DESC, j`, true, false},
		{`SELECT k, count(*) FROM t GROUP BY k ORDER BY k DESC NULLS LAST`, true, false},
		// Not the hash drain's order: sorted after it.
		{`SELECT k, count(*) FROM t GROUP BY k ORDER BY k DESC NULLS FIRST`, true, true},
		{`SELECT k, count(*) FROM t GROUP BY k ORDER BY k NULLS LAST`, true, true},
		{`SELECT k, j, count(*) FROM t GROUP BY k, j ORDER BY j, k`, true, true},
		// A PREFIX of the keys leaves the rest unordered, so it is not the same
		// order and must not be claimed.
		{`SELECT k, j, count(*) FROM t GROUP BY k, j ORDER BY k`, true, true},
		// An expression that is not a group key at all.
		{`SELECT k, count(*) FROM t GROUP BY k ORDER BY count(*)`, true, true},
	} {
		stmt, perr := ParseSelect(tc.sql)
		if perr != nil {
			t.Fatalf("%s: %v", tc.sql, perr)
		}
		prog, cerr := compileSelectScan(rp, stmt, nil)
		if cerr != nil {
			t.Fatalf("%s: %v", tc.sql, cerr)
		}
		hash, sorters := false, 0
		for _, in := range prog.Insns {
			switch in.Op {
			case OpHashAggData, OpHashAggDrain:
				hash = true
			case OpSorterOpen:
				sorters++
			}
		}
		if sort := sorters > 0 && (hash || sorters > 1); sort != tc.wantSort {
			t.Errorf("%s: ORDER BY sorter=%v, want %v", tc.sql, sort, tc.wantSort)
		}
		if hash != tc.wantHash {
			t.Errorf("%s: hash drain=%v, want %v", tc.sql, hash, tc.wantHash)
		}
	}
}

// ...and the answers must be identical either way. The order is the whole
// claim, so comparing a rendered, order-SENSITIVE string is the point: a hash
// drain that grouped correctly but emitted groups in a different sequence would
// pass any order-insensitive check.
func TestGroupByOrderKeyAnswersIdentically(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "h2.musq")
	db, err := Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Discard() })
	db.Exec(`CREATE TABLE t(k INTEGER, j INTEGER, v INTEGER)`)
	for i := 0; i < 400; i++ {
		n := fmt.Sprintf("%d", (i*7)%11)
		if i%23 == 0 {
			n = "NULL"
		}
		db.Exec(fmt.Sprintf(`INSERT INTO t VALUES(%s,%d,%d)`, n, i%4, i-200))
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	rp, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer rp.Close()

	for _, pair := range [][2]string{
		// Each ascending query against its own DESC twin, whose drain runs
		// the keys descending and whose rows must be the exact reverse.
		{`SELECT k, count(*), sum(v) FROM t GROUP BY k ORDER BY k`,
			`SELECT k, count(*), sum(v) FROM t GROUP BY k ORDER BY k DESC`},
		{`SELECT k, j, count(*) FROM t GROUP BY k, j ORDER BY k, j`,
			`SELECT k, j, count(*) FROM t GROUP BY k, j ORDER BY k DESC, j DESC`},
	} {
		asc := renderQuery(t, rp, pair[0])
		desc := renderQuery(t, rp, pair[1])
		if len(asc) != len(desc) {
			t.Fatalf("%s: %d rows, reversed twin %d", pair[0], len(asc), len(desc))
		}
		for i := range asc {
			if asc[i] != desc[len(desc)-1-i] {
				t.Errorf("%s row %d: %q, DESC twin (reversed) %q",
					pair[0], i, asc[i], desc[len(desc)-1-i])
			}
		}
	}

	// Mixed directions against the ORDER BY sorter, which an expression that
	// is not the group key forces.
	for _, pair := range [][2]string{
		{`SELECT k, j, count(*) FROM t GROUP BY k, j ORDER BY k DESC, j`,
			`SELECT k, j, count(*) FROM t GROUP BY k, j ORDER BY k+0 DESC, j+0`},
		{`SELECT k, j, count(*) FROM t GROUP BY k, j ORDER BY k, j DESC`,
			`SELECT k, j, count(*) FROM t GROUP BY k, j ORDER BY k+0, j+0 DESC`},
	} {
		got, want := renderQuery(t, rp, pair[0]), renderQuery(t, rp, pair[1])
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s:\n%v\nsorted:\n%v", pair[0], got, want)
		}
	}
}
