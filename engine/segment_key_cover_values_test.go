package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// valueCoverRow is a row of TestKeyCoverValues' table: c TEXT with NULLs, d
// of every storage class.
type valueCoverRow struct {
	rowid int64
	c, d  Value
}

func valueCoverRows(n int) []valueCoverRow {
	rows := make([]valueCoverRow, n)
	for i := range rows {
		v := int64(i + 1)
		r := valueCoverRow{rowid: v}
		switch {
		case v%101 == 0:
		case v%7 == 0:
			r.c = Value{Typ: Text, S: fmt.Appendf(nil, "K%d", v*7919%1009)}
		default:
			r.c = Value{Typ: Text, S: fmt.Appendf(nil, "k%d", v*7919%1009)}
		}
		switch v % 5 {
		case 0:
			r.d = Value{Typ: Int, I: v * 31 % 97}
		case 1:
			r.d = Value{Typ: Float, F: float64(v%13) + 0.5}
		case 2:
			r.d = Value{Typ: Text, S: fmt.Appendf(nil, "x%d", v%7)}
		case 3:
			r.d = Value{Typ: Blob, S: fmt.Appendf(nil, "b%d", v%3)}
		}
		rows[i] = r
	}
	return rows
}

// TestKeyCoverValues: an index on a TEXT column, or on a column holding
// every storage class, has its order stored too (file version 9): a walk
// that reads the key alone scans it, ascending or from the last row back,
// ties in rowid order and the classes in C's order. Rows the delta log holds
// are walked by the merge until a compaction orders them again, and an index
// that does not compare BINARY has no order kept.
func TestKeyCoverValues(t *testing.T) {
	const n = 150000
	rows := valueCoverRows(n)
	walk := func(get func(valueCoverRow) Value, desc bool, from, to int) string {
		rs := slices.Clone(rows)
		slices.SortStableFunc(rs, func(x, y valueCoverRow) int { return compareValuesCollatedEnc(get(x), get(y), "BINARY", UTF8) })
		if desc {
			slices.Reverse(rs)
		}
		out := make([][]Value, 0, len(rs))
		for _, r := range rs {
			out = append(out, []Value{{Typ: Int, I: r.rowid}, get(r)})
		}
		return renderPlain(out[from:min(to, len(out))])
	}
	distinct := func(get func(valueCoverRow) Value) string {
		seen := map[string]bool{}
		for _, r := range rows {
			if v := get(r); v.Typ != Null {
				seen[fmt.Sprint(v.Typ, string(v.S), v.I, v.F)] = true
			}
		}
		return fmt.Sprint(len(seen))
	}
	c := func(r valueCoverRow) Value { return r.c }
	d := func(r valueCoverRow) Value { return r.d }
	setup := []string{
		`CREATE TABLE t(a INTEGER, c TEXT, d)`,
		fmt.Sprintf(`INSERT INTO t SELECT value,
			CASE WHEN value %% 101 = 0 THEN NULL WHEN value %% 7 = 0 THEN 'K' || (value * 7919 %% 1009) ELSE 'k' || (value * 7919 %% 1009) END,
			CASE value %% 5 WHEN 0 THEN value * 31 %% 97 WHEN 1 THEN (value %% 13) + 0.5 WHEN 2 THEN 'x' || (value %% 7)
				WHEN 3 THEN CAST('b' || (value %% 3) AS BLOB) ELSE NULL END
			FROM generate_series(1, %d)`, n),
		`CREATE INDEX tc ON t(c)`,
		`CREATE INDEX td ON t(d)`,
		`CREATE TABLE w(c TEXT COLLATE NOCASE)`,
		`INSERT INTO w SELECT c FROM t`,
		`CREATE INDEX wc ON w(c)`,
		`CREATE TABLE u(c TEXT, d)`,
		`INSERT INTO u SELECT c, d FROM t`,
		`CREATE INDEX udc ON u(d, c)`,
	}
	pairs := func() string {
		rs := slices.Clone(rows)
		slices.SortStableFunc(rs, func(x, y valueCoverRow) int {
			if c := compareValuesCollatedEnc(x.d, y.d, "BINARY", UTF8); c != 0 {
				return c
			}
			return compareValuesCollatedEnc(x.c, y.c, "BINARY", UTF8)
		})
		out := make([][]Value, 0, len(rs))
		for _, r := range rs {
			out = append(out, []Value{r.d, r.c})
		}
		return renderPlain(out)
	}
	type query struct {
		q, want string
		cover   bool
	}
	queries := func() []query {
		return []query{
			{`SELECT rowid, c FROM t ORDER BY c`, walk(c, false, 0, n), true},
			{`SELECT rowid, c FROM t ORDER BY c DESC LIMIT 7 OFFSET 70000`, walk(c, true, 70000, 70007), true},
			{`SELECT count(DISTINCT c) FROM t`, distinct(c), true},
			{`SELECT rowid, d FROM t ORDER BY d`, walk(d, false, 0, n), true},
			{`SELECT rowid, d FROM t ORDER BY d DESC`, walk(d, true, 0, n), true},
			{`SELECT count(DISTINCT d) FROM t`, distinct(d), true},
			{`SELECT count(*) FROM (SELECT c FROM w ORDER BY c)`, fmt.Sprint(n), false},
			{`SELECT d, c FROM u ORDER BY d, c`, pairs(), true},
		}
	}
	for _, mem := range []int64{segWriterMemBytes, 1 << 16} {
		old := segWriterMemBytes
		segWriterMemBytes = mem
		p := newSegPair(t, setup...)
		segWriterMemBytes = old
		check := func(stage string, logged bool) {
			for _, jitOn := range []bool{true, false} {
				old := vmJITEnabled
				vmJITEnabled = jitOn
				_, ask := coverSession(t, p.path)
				for _, q := range queries() {
					covers := segKeyCovers.Load()
					if got := ask(q.q); got != q.want {
						t.Errorf("mem=%d jit=%v %s %s:\n%.300s\nwant %.300s", mem, jitOn, stage, q.q, got, q.want)
					}
					if got := segKeyCovers.Load() != covers; got != (q.cover && !logged) {
						t.Errorf("mem=%d jit=%v %s %s: read the file's order: %v", mem, jitOn, stage, q.q, got)
					}
				}
				vmJITEnabled = old
			}
		}
		check("compacted", false)
		p.delta(`UPDATE t SET c = 'a', d = 'a' WHERE rowid = 5`, `UPDATE u SET c = 'a', d = 'a' WHERE rowid = 5`)
		rows[4].c = Value{Typ: Text, S: []byte("a")}
		rows[4].d = rows[4].c
		check("in the log", true)
		p.delta(`VACUUM`)
		check("compacted again", false)
		carried := segOrdersCarried.Load()
		p.delta(`VACUUM`)
		check("carried", false)
		if segOrdersCarried.Load() == carried {
			t.Errorf("mem=%d: a VACUUM of unchanged tables built their orders again", mem)
		}
		rows = valueCoverRows(n)
	}
	_, ask := coverSession(t, newSegPair(t, setup...).path)
	if got := ask(`EXPLAIN QUERY PLAN SELECT count(DISTINCT c) FROM t`); !strings.HasSuffix(got, "SCAN t USING COVERING INDEX tc") {
		t.Errorf("plan %q", got)
	}
}
