package engine

import (
	"fmt"
	"testing"
)

// TestTextMinMaxOverSegments: min() and max() of a TEXT column answer as the
// VDBE does -- multi-byte, malformed and NUL-holding text, prefixes, the empty
// string, across segments, under a filter, a service block and a delta -- and
// the compiled program answers only those that compare by BINARY over UTF-8.
func TestTextMinMaxOverSegments(t *testing.T) {
	setup := []string{
		`CREATE TABLE t(k INTEGER PRIMARY KEY, s TEXT, n TEXT COLLATE NOCASE, v INTEGER, u, w TEXT)`,
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 140000)
		 INSERT INTO t SELECT i,
			CASE i % 9 WHEN 0 THEN 'x' || i WHEN 1 THEN char(256 + i % 50) || i WHEN 2 THEN 'ab' || char(0) || i
				WHEN 3 THEN '' WHEN 4 THEN CAST(x'c3' || CAST(i % 7 AS BLOB) AS TEXT) WHEN 5 THEN 'zz' || (i % 100)
				WHEN 6 THEN printf('%08d', i) WHEN 7 THEN 'abcdefgh' || i ELSE 'abcdefg' END
				|| CASE WHEN i = 70001 THEN char(1114111) ELSE '' END,
			CASE i % 4 WHEN 0 THEN 'Abc' || i WHEN 1 THEN 'abd' || (i % 10) WHEN 2 THEN 'ABZ' ELSE 'aaa' END,
			i % 1000,
			CASE i % 3 WHEN 0 THEN i ELSE 'u' || i END,
			CASE WHEN i % 5 = 0 THEN NULL ELSE 'w' || i END
		 FROM c`,
	}
	queries := []string{
		`SELECT max(s) FROM t`,
		`SELECT min(s) FROM t`,
		`SELECT max(s), min(s) FROM t`,
		`SELECT max(s), count(*) FROM t`,
		`SELECT count(s), min(s) FROM t`,
		`SELECT min(s), sum(v) FROM t`,
		`SELECT max(s) FROM t WHERE v > 990`,
		`SELECT min(s) FROM t WHERE v < 0`,
		`SELECT max(s) FROM t WHERE v % 3 = 1`,
		`SELECT min(s) FROM t WHERE typeof(v) = 'integer' AND v < 500`,
		`SELECT max(s) FROM t WHERE instr(v, 7) = 0`,
		`SELECT min(s) FROM t WHERE unicode(s) > 200`,
		`SELECT max(s) FROM t WHERE s LIKE 'ab%'`,
		`SELECT min(s) FROM t WHERE length(s) > 8`,
		`SELECT max(+s) FROM t`,
		`SELECT max(DISTINCT s) FROM t`,
		`SELECT max(s COLLATE BINARY) FROM t`,
		`SELECT max(s COLLATE NOCASE) FROM t`,
		`SELECT min(s COLLATE RTRIM) FROM t`,
		`SELECT min(n), max(n) FROM t`,
		`SELECT min(n COLLATE BINARY), max(n COLLATE BINARY) FROM t`,
		`SELECT min(u), max(u) FROM t`,
		`SELECT min(w), max(w) FROM t`,
		`SELECT max(s || '') FROM t`,
		`SELECT sum(s) FROM t`,
		`SELECT count(DISTINCT s), max(s) FROM t`,
	}
	for _, enc := range []string{"UTF-8", "UTF-16le"} {
		p := newSegPair(t, append([]string{"PRAGMA encoding = '" + enc + "'"}, setup...)...)
		check := func(stage string) {
			t.Helper()
			before := segTextExtremeRuns.Load()
			for _, q := range queries {
				want := fmt.Sprint(typedRows(p.mustPlain(q)))
				if got := fmt.Sprint(typedRows(p.mustFast(q))); got != want {
					t.Errorf("%s %s %s:\n  loop    %.300s\n  program %.300s", enc, stage, q, want, got)
				}
			}
			n := segTextExtremeRuns.Load() - before
			if enc == "UTF-8" && stage == "segments" && jitEnabled && n < 16 {
				t.Errorf("%s: %d TEXT extremes answered by the program, want at least 16", stage, n)
			} else if enc != "UTF-8" && n != 0 {
				t.Errorf("%s %s: %d TEXT extremes answered by the program, want none", enc, stage, n)
			}
		}
		check("segments")
		p.delta(`INSERT INTO t(k, s, n, v) VALUES (200000, char(1114111) || 'z', 'zz', 7)`,
			`UPDATE t SET s = '' WHERE k = 70001`, `DELETE FROM t WHERE k % 9 = 3`)
		check("delta")
	}
}
