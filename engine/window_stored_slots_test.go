package engine

import (
	"errors"
	"slices"
	"testing"
)

func windowAppendKeep(t *testing.T, p *ReadOnlyPager, sql string) []int {
	t.Helper()
	stmt, err := ParseSelect(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	prog, err := compileSelectScanRow(p, stmt, nil, nil)
	if err != nil {
		t.Fatalf("compile %q: %v", sql, err)
	}
	for _, in := range prog.Insns {
		if in.Op == OpWindowAppend {
			return in.P4.(*windowAppendShape).keep
		}
	}
	t.Fatalf("compile %q: no OpWindowAppend", sql)
	return nil
}

// A window batch stores only the columns and rowids something reads, as C's
// window sub-select carries only the columns its outer query names.
func TestWindowBatchStoresOnlyReadSlots(t *testing.T) {
	p := openWindowFixture(t, []string{
		`CREATE TABLE w(a INTEGER, b TEXT, c REAL, d)`,
		`INSERT INTO w VALUES (1,'x',1.5,NULL),(2,'y',2.5,x'01'),(3,'z',1.5,'t')`,
		`CREATE TABLE s(x)`,
		`INSERT INTO s VALUES (10),(20)`,
	})
	// w's columns are slots 0-3, then its rowid, then the operands.
	for _, tc := range []struct {
		sql  string
		keep []int
		want string
	}{
		{`SELECT sum(a) OVER () FROM w`, []int{5}, "6|6|6"},
		{`SELECT b, sum(a) OVER (PARTITION BY c) FROM w ORDER BY b`, []int{1, 5, 6}, "x 4|y 2|z 4"},
		{`SELECT rowid, count(*) OVER (ORDER BY c, a) FROM w ORDER BY rowid`, []int{4, 5, 6}, "1 1|2 3|3 2"},
		{`SELECT (SELECT max(x) FROM s WHERE x > a), sum(a) OVER () FROM w`, nil, "20 6|20 6|20 6"},
		{`SELECT json_group_array(a) OVER (ORDER BY a) FROM w`, nil, "[1]|[1,2]|[1,2,3]"},
	} {
		if got := windowAppendKeep(t, p, tc.sql); !slices.Equal(got, tc.keep) {
			t.Errorf("%s: stores %v, want %v", tc.sql, got, tc.keep)
		}
		_, rows, err := p.Query(tc.sql)
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		if got := renderPlain(rows); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.sql, got, tc.want)
		}
	}

	// Over a join no column of either source is stored, but each rowid is
	// when the peer-loop check tells the sources' rows apart by it.
	keep := windowAppendKeep(t, p, `SELECT sum(w.a) OVER () FROM w, s`)
	if len(keep) == 0 || keep[0] < 5 {
		t.Errorf("a join's batch stores %v, which includes a column", keep)
	}
	if _, rows, err := p.Query(`SELECT max(i), min(i), count(*) FROM (SELECT sum(w.a) OVER () i FROM w, s)`); err != nil || renderPlain(rows) != "12 12 6" {
		t.Errorf("sum over a join: %v, %v", renderPlain(rows), err)
	}
	// Both sources vary within the one peer group, so the order the rows
	// step in is not proven: the rows' rowids, not their unread columns,
	// show that, and the statement still declines.
	q := `SELECT group_concat(s.x) OVER (ROWS 1 PRECEDING) FROM w, s`
	if _, rows, err := p.Query(q); !errors.Is(err, errVDBEUnsupported) {
		t.Errorf("%s: got %v, %v; want a decline", q, renderPlain(rows), err)
	}
}
