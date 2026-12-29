package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestSegJoinFailingRowsMatchLoop holds the join kernel to the loop where an
// aggregate's argument or a GROUP BY key raises an error on some row of its
// table (#776): abs() of the smallest integer, json_extract() of malformed
// JSON. The loop computes it only on the joined rows it steps, so a row no
// joined row reaches answers as if it were not there, and one that is reached
// raises -- never a NULL. Unary minus and arithmetic that overflow turn REAL
// and a zero divisor gives NULL: no error, on any row.
func TestSegJoinFailingRowsMatchLoop(t *testing.T) {
	setup := []string{
		`CREATE TABLE a(id INTEGER PRIMARY KEY, x, n TEXT COLLATE NOCASE, v INT)`,
		`CREATE TABLE b(k INTEGER PRIMARY KEY, aid INT, w INT)`,
		`INSERT INTO a(x, n, v) VALUES (1,'p',5),(1.0,'P',6),(2,'q',-9223372036854775808),(3,'r',7),(3,'R',8)`,
		`INSERT INTO b(aid, w) VALUES (1,10),(2,20),(4,40),(5,50)`,
		// c reaches a's smallest integer, twice, and a row a does not hold.
		`CREATE TABLE c(k INTEGER PRIMARY KEY, aid INT, w INT)`,
		`INSERT INTO c(aid, w) VALUES (1,10),(3,30),(9,90),(3,31)`,
		`CREATE TABLE d(id INTEGER PRIMARY KEY, j TEXT)`,
		`INSERT INTO d VALUES (1,'{"x":4}'),(2,'not json'),(3,'{"x":6}'),(5,'{"x":1}')`,
	}
	type q struct {
		sql   string
		serve bool   // the kernel answers it
		err   string // the error the loop raises, "" for none
	}
	const overflow = "integer overflow"
	queries := []q{
		// The issue's: the smallest integer is on a row nothing joins.
		{`SELECT sum(abs(a.v)) FROM b JOIN a ON a.id = b.aid WHERE b.aid % 2 = 1`, true, ""},
		{`SELECT b.aid, sum(abs(a.v)) FROM b JOIN a ON a.id = b.aid WHERE b.aid % 2 = 1 GROUP BY b.aid`, true, ""},
		{`SELECT b.aid, total(abs(a.v)) FROM b JOIN a ON a.id = b.aid WHERE b.aid % 2 = 1 GROUP BY b.aid`, true, ""},
		{`SELECT b.aid, max(abs(a.v)) FROM b JOIN a ON a.id = b.aid WHERE b.aid % 2 = 1 GROUP BY b.aid`, true, ""},
		{`SELECT b.aid, sum(abs(a.v)) FROM b JOIN a ON a.id = b.aid WHERE b.aid <> 2 GROUP BY b.aid`, true, ""},
		{`SELECT b.aid, sum(abs(a.v)) FROM b JOIN a ON a.id = b.aid GROUP BY b.aid HAVING b.aid % 2 = 1`, true, ""},
		{`SELECT sum(abs(a.v)), count(abs(a.v)), min(abs(a.v)), avg(abs(a.v)) FROM b JOIN a ON a.id = b.aid`, true, ""},
		{`SELECT abs(a.v), count(*), sum(b.w) FROM b JOIN a ON a.id = b.aid GROUP BY abs(a.v)`, true, ""},
		{`SELECT b.aid, sum(abs(a.v)) FROM b LEFT JOIN a ON a.id = b.aid AND a.v > 5 GROUP BY b.aid`, true, ""},
		{`SELECT sum(abs(a.v)), count(*) FROM c LEFT JOIN a ON a.id = c.aid AND a.v > 0`, true, ""},
		{`SELECT sum(-a.v), sum(a.v * 2), sum(a.v + a.v), sum(a.v / 0), sum(a.v % 0) FROM b JOIN a ON a.id = b.aid`, true, ""},
		{`SELECT sum(json_extract(d.j, '$.x')) FROM b JOIN d ON d.id = b.aid WHERE b.aid <> 2`, true, ""},
		{`SELECT b.aid, sum(abs(a.v)), count(random()) FROM b JOIN a ON a.id = b.aid GROUP BY b.aid`, true, ""},
		{`SELECT sum(abs(a.v + b.w - b.w)) FROM b JOIN a ON a.id = b.aid`, true, ""},
		// A joined row holds it: the loop raises.
		{`SELECT sum(abs(a.v)) FROM c JOIN a ON a.id = c.aid`, false, overflow},
		{`SELECT c.aid, max(abs(a.v)) FROM c JOIN a ON a.id = c.aid GROUP BY c.aid`, false, overflow},
		{`SELECT abs(a.v), count(*) FROM c JOIN a ON a.id = c.aid GROUP BY abs(a.v)`, false, overflow},
		{`SELECT c.aid, total(abs(a.v)) FROM c LEFT JOIN a ON a.id = c.aid GROUP BY c.aid`, false, overflow},
		{`SELECT sum(abs(a.v)) FROM c LEFT JOIN a ON a.id = c.aid`, false, overflow},
		{`SELECT c.aid, sum(abs(a.v)), count(random()) FROM c JOIN a ON a.id = c.aid GROUP BY c.aid`, false, overflow},
		{`SELECT sum(abs(a.v + c.w - c.w)) FROM c JOIN a ON a.id = c.aid`, false, overflow},
		{`SELECT sum(a.v) FROM c JOIN a ON a.id = c.aid`, false, overflow},
		{`SELECT sum(json_extract(d.j, '$.x')) FROM b JOIN d ON d.id = b.aid`, false, "malformed JSON"},
		{`SELECT sum(abs(-9223372036854775807 - 1)) FROM b JOIN a ON a.id = b.aid`, false, overflow},
		// Overflowing arithmetic turns REAL, a zero divisor gives NULL.
		{`SELECT sum(-a.v), sum(a.v * 2), sum(a.v + a.v), sum(a.v / 0), sum(a.v % 0), total(a.v) FROM c JOIN a ON a.id = c.aid`, true, ""},
		{`SELECT c.aid, sum(-a.v), sum(a.v - 1), max(a.v * 2) FROM c LEFT JOIN a ON a.id = c.aid GROUP BY c.aid`, true, ""},
		// abs() not called on the joined row that holds the value.
		{`SELECT sum(abs(a.v)) FILTER (WHERE a.v > 0) FROM c JOIN a ON a.id = c.aid`, true, ""},
		{`SELECT c.aid, sum(abs(a.v)) FILTER (WHERE a.v > 0) FROM c JOIN a ON a.id = c.aid GROUP BY c.aid`, true, ""},
		{`SELECT sum(CASE WHEN a.v > 0 THEN abs(a.v) END) FROM c JOIN a ON a.id = c.aid`, true, ""},
		{`SELECT sum(abs(-9223372036854775807 - 1)) FROM b JOIN a ON a.id = b.aid WHERE b.aid > 100`, true, ""},
	}
	run := func(off bool) []string {
		segPeepholesOffForTest = off
		defer func() { segPeepholesOffForTest = false }()
		db, err := OpenOrCreate(filepath.Join(t.TempDir(), "f.musq"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, s := range setup {
			if _, _, err := db.ExecArgs(s, nil); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			db.CommitIfAutocommit()
		}
		var out []string
		for _, tc := range queries {
			SegJoinHitsForTest()
			_, rows, err := db.Query(tc.sql, nil)
			hits := SegJoinHitsForTest()
			if tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("%s: error %v, want %q", tc.sql, err, tc.err)
			}
			if tc.err == "" && err != nil {
				t.Errorf("%s: %v", tc.sql, err)
			}
			if !off && columnarOn() && tc.serve && hits == 0 {
				t.Errorf("not served by the join kernel: %s", tc.sql)
			}
			out = append(out, fmt.Sprint(rows, err))
		}
		return out
	}
	want, got := run(true), run(false)
	for i := range want {
		if want[i] != got[i] {
			t.Errorf("%s:\n  loop   %s\n  kernel %s", queries[i].sql, want[i], got[i])
		}
	}
}
