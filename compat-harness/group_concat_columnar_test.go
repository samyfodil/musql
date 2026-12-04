package compat

import (
	"strings"
	"testing"
)

// groupConcatSetup is a rowid table and two WITHOUT ROWID ones, one read
// through an index, holding the same rows out of key order: INTEGER, TEXT
// and REAL columns and one of every storage class, NULL among them.
var groupConcatSetup = []string{
	`CREATE TABLE gr(id INTEGER PRIMARY KEY, k INT, a INT, p INT, s TEXT, r REAL, n)`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 3000) INSERT INTO gr(k,a,p,s,r,n) SELECT (value*7919)%3001 - 1500, value, value%20, 'x' || value, value/7.0, CASE value%5 WHEN 0 THEN NULL WHEN 1 THEN value - 900 WHEN 2 THEN value*1.5 WHEN 3 THEN 't' || value ELSE CAST('b' || value AS BLOB) END FROM g`,
	`CREATE TABLE gb(k INT PRIMARY KEY, a INT, p INT, s TEXT, r REAL, n) WITHOUT ROWID`,
	`CREATE INDEX gbp ON gb(p)`,
	`INSERT INTO gb SELECT k, a, p, s, r, n FROM gr`,
	`CREATE TABLE gc(p INT, k INT, a INT, s TEXT, r REAL, n, PRIMARY KEY (p, k DESC)) WITHOUT ROWID`,
	`INSERT INTO gc SELECT p, k, a, s, r, n FROM gr`,
	`VACUUM`,
}

// groupConcatWrites leaves rows in the log beside them, and rows stored
// before a column was added.
var groupConcatWrites = []string{
	`INSERT INTO gr(k,a,p,s,r,n) VALUES (-5000, 30001, 7, 'new', 0.5, NULL), (30000, 30002, 7, NULL, -1e300, 'last')`,
	`INSERT INTO gb VALUES (-5000, 30001, 7, 'new', 0.5, NULL), (30000, 30002, 7, NULL, -1e300, 'last')`,
	`INSERT INTO gc(k,a,p,s,r,n) VALUES (-5000, 30001, 7, 'new', 0.5, NULL), (30000, 30002, 7, NULL, -1e300, 'last')`,
	`UPDATE gr SET s = s || '!' WHERE a % 10 = 0`,
	`DELETE FROM gb WHERE a % 7 = 0`,
	`UPDATE gc SET r = -r WHERE a % 9 = 0`,
	`ALTER TABLE gr ADD COLUMN d DEFAULT 'dflt'`,
	`ALTER TABLE gb ADD COLUMN d DEFAULT 2.5`,
}

// groupConcatQueries is group_concat under a GROUP BY of one INTEGER key:
// arguments of every class, separators that are text, empty, NULL, a number,
// a BLOB and a column, beside other aggregates and bare columns, under a
// WHERE and a HAVING, DISTINCT and ordered.
func groupConcatQueries() []string {
	var out []string
	for _, t := range []string{"gr", "gb", "gc"} {
		for _, q := range []string{
			`SELECT p, group_concat(k) FROM %s GROUP BY p`,
			`SELECT p, length(group_concat(k)) FROM %s GROUP BY p`,
			`SELECT p, group_concat(k, '-') FROM %s GROUP BY p ORDER BY p DESC`,
			`SELECT p, count(*), sum(a), min(a), max(k), group_concat(a, '') FROM %s GROUP BY p`,
			`SELECT p, group_concat(s, NULL) FROM %s GROUP BY p`,
			`SELECT p, group_concat(r, 7) FROM %s GROUP BY p`,
			`SELECT p, group_concat(n, x'7c7c') FROM %s GROUP BY p`,
			`SELECT p, group_concat(n) FROM %s WHERE k < -1200 GROUP BY p`,
			`SELECT p, group_concat(k, '+') FROM %s WHERE a > 2500 AND k < 900 GROUP BY p`,
			`SELECT p + 1, group_concat(k) FROM %s GROUP BY p + 1`,
			`SELECT p, a, s, group_concat(k) FROM %s GROUP BY p`,
			`SELECT p, max(a), k, group_concat(s, ' ') FROM %s GROUP BY p`,
			`SELECT p, string_agg(k, ', ') FROM %s GROUP BY p`,
			`SELECT a % 7, group_concat(k) FROM %s WHERE k < -1300 GROUP BY a % 7`,
			`SELECT p, group_concat(k) FROM %s GROUP BY p HAVING count(*) > 10`,
			`SELECT p, group_concat(k) FROM %s WHERE k < 0 GROUP BY p HAVING length(group_concat(k)) > 380`,
			`SELECT a, group_concat(s) FROM %s WHERE a < 40 GROUP BY a`,
			`SELECT p, group_concat(k, a) FROM %s WHERE k < -1400 GROUP BY p`,
			`SELECT p, group_concat(DISTINCT a % 3) FROM %s GROUP BY p`,
			`SELECT p, group_concat(k ORDER BY a) FROM %s WHERE k < -1400 GROUP BY p`,
			`SELECT p, group_concat(k), count(*) FROM %s GROUP BY p`,
			`SELECT p, group_concat(s), group_concat(r, '; ') FROM %s WHERE a < 200 GROUP BY p`,
		} {
			out = append(out, strings.ReplaceAll(q, "%s", t))
		}
	}
	return out
}

func groupConcatStatements() []string {
	var stmts []string
	stmts = append(stmts, groupConcatSetup...)
	stmts = append(stmts, groupConcatQueries()...)
	stmts = append(stmts, groupConcatWrites...)
	stmts = append(stmts, groupConcatQueries()...)
	return stmts
}

// TestGroupConcatColumnar: #535. A group_concat the columnar GROUP BY fills
// a group at a time answers as C does, over the segments and with writes in
// the log beside them.
func TestGroupConcatColumnar(t *testing.T) {
	differ(t, "group-concat-columnar", groupConcatStatements())
}

// TestGroupConcatColumnarEngineDirect is the same statements replayed as the
// corpus replays a segment, engine-direct.
func TestGroupConcatColumnarEngineDirect(t *testing.T) {
	tally := runTCLSegment(t, "group-concat-columnar", groupConcatStatements(), map[string]int{})
	if tally.unsupported != 0 || tally.wrong != 0 || tally.panics != 0 {
		t.Fatalf("tally %+v: want no declines, wrong answers or panics", tally)
	}
}
