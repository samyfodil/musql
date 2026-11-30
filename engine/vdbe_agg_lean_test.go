package engine

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestAggStepLeanMatchesAggStep: every answer, error included, is the generic
// step's.
func TestAggStepLeanMatchesAggStep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.musq")
	buildDB(t, path, `CREATE TABLE t(g INTEGER, a, b REAL, c TEXT)`,
		`INSERT INTO t VALUES (1, 1, 1.5, '12abc'), (1, NULL, NULL, NULL), (2, 9223372036854775807, 2.0, '3'),
			(2, 1, -0.5, 'x'), (3, '7', 1e308, '1e308'), (3, 2.5, 1e308, ''), (1, -4, 0.25, '0x10'), (4, NULL, NULL, NULL)`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	queries := []string{
		`SELECT count(*), count(a), sum(b), total(c), avg(b) FROM t`,
		`SELECT sum(a) FROM t`,
		`SELECT sum(a) FROM t WHERE g <> 2`,
		`SELECT sum(c), avg(c), total(a) FROM t`,
		`SELECT g, count(*), sum(b), avg(a) FROM t WHERE g <> 2 GROUP BY g ORDER BY g`,
		`SELECT g, sum(b) FROM t GROUP BY g HAVING count(a) > 1 ORDER BY sum(b)`,
		`SELECT g, count(a) FROM t GROUP BY g ORDER BY avg(b) DESC, g`,
		`SELECT count(*), sum(DISTINCT g), max(a) FROM t`,
		`SELECT count(*) FILTER (WHERE g > 1), sum(g) FROM t`,
		`SELECT g, a, sum(b) FROM t GROUP BY g ORDER BY g`,
		`SELECT sum(b), count(*) FROM t`,
		`WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM r WHERE x < 1000) SELECT sum(x), count(*), avg(x), total(x * 0.5) FROM r`,
		`WITH RECURSIVE r(x) AS (SELECT 9223372036854775000 UNION ALL SELECT x + 100 FROM r WHERE x < 9223372036854775700) SELECT sum(x) FROM r`,
		`SELECT min(a), max(a), min(b), max(b), min(c), max(c), count(*) FROM t`,
		`SELECT g, min(c), max(a), sum(b) FROM t GROUP BY g ORDER BY g`,
		`SELECT max(c COLLATE NOCASE), min(c COLLATE NOCASE), max(c) FROM t`,
		`SELECT max(x), min(x), count(x) FROM (SELECT c || a AS x FROM t LIMIT 100)`,
		`SELECT max(x), min(x) FROM (SELECT CASE WHEN g = 2 THEN c ELSE a END AS x FROM t)`,
	}
	run := func(off bool) []string {
		old := aggStepLeanOff
		aggStepLeanOff = off
		defer func() { aggStepLeanOff = old }()
		var out []string
		for _, q := range queries {
			_, rows, err := p.QueryArgs(fmt.Sprintf("%s -- %v", q, off), nil)
			out = append(out, fmt.Sprint(rows, err))
		}
		return out
	}
	want, got := run(true), run(false)
	for i := range want {
		if want[i] != got[i] {
			t.Errorf("%s:\n aggStep %s\n lean    %s", queries[i], want[i], got[i])
		}
	}
}

// TestAggStepLeanKeptPerPlan: correlated bodies whose accumulator sets have
// the same shape, one lean and one not, run in turn on the machines the pool
// hands between them, and each steps as its own plan says.
func TestAggStepLeanKeptPerPlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.musq")
	buildDB(t, path, `CREATE TABLE b(id INTEGER PRIMARY KEY, g INTEGER, w REAL)`, `CREATE INDEX b_g ON b(g)`,
		`WITH RECURSIVE r(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM r WHERE i < 999) INSERT INTO b SELECT i, i % 20, i % 7 FROM r`,
		`CREATE TABLE t(k INTEGER)`,
		`WITH RECURSIVE r(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM r WHERE i < 99) INSERT INTO t SELECT i % 25 FROM r`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	queries := []string{
		`SELECT k, (SELECT count(*) FROM b WHERE b.g = t.k), (SELECT count(*) FILTER (WHERE b.w > 3) FROM b WHERE b.g = t.k) FROM t`,
		`SELECT k, (SELECT sum(b.w) FROM b WHERE b.g = t.k), (SELECT sum(DISTINCT b.w) FROM b WHERE b.g = t.k), (SELECT total(b.w) FROM b WHERE b.g = t.k) FROM t`,
	}
	run := func(off bool) []string {
		old := aggStepLeanOff
		aggStepLeanOff = off
		defer func() { aggStepLeanOff = old }()
		var out []string
		for _, q := range queries {
			_, rows, err := p.QueryArgs(fmt.Sprintf("%s -- %v", q, off), nil)
			out = append(out, fmt.Sprint(rows, err))
		}
		return out
	}
	want, got := run(true), run(false)
	for i := range want {
		if want[i] != got[i] {
			t.Errorf("%s:\n aggStep %s\n lean    %s", queries[i], want[i], got[i])
		}
	}
}

// A program run again resets its min() and max() to templates whose argument
// collation is yet to be resolved, which the lean step must wait for as it
// did the first time.
func TestAggStepLeanCollationOnRerun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.musq")
	buildDB(t, path, `CREATE TABLE t(g INTEGER, y TEXT, z TEXT COLLATE NOCASE)`,
		`INSERT INTO t VALUES (1, 'abc', 'abc'), (1, 'ABC', 'ABC'), (1, 'BCD', 'BCD'), (2, 'def ', 'def '), (2, 'DEF', 'DEF'), (2, NULL, NULL)`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, q := range []string{
		`SELECT min(y COLLATE nocase), max(y COLLATE nocase) FROM t`,
		`SELECT min(y || '' COLLATE nocase) FROM t`,
		`SELECT min(CAST(y AS TEXT) COLLATE nocase) FROM t`,
		`SELECT min(z), max(z COLLATE rtrim) FROM t`,
		`SELECT g, min(y COLLATE nocase), max(z) FROM t GROUP BY g ORDER BY g`,
	} {
		var first string
		for i := range 3 {
			_, rows, err := p.QueryArgs(q, nil)
			got := fmt.Sprint(typedRows(rows), err)
			if i == 0 {
				first = got
			} else if got != first {
				t.Errorf("%s: run %d answered %s, the first %s", q, i+1, got, first)
			}
		}
	}
}
