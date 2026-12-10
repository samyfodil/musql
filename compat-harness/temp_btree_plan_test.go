package compat

import (
	"slices"
	"testing"
)

// tempBTreePlanSetup is the schema of #625: no index on k or v, one on sec,
// tables with no index, one rowid alias, indexes of several widths, and a
// WITHOUT ROWID table.
var tempBTreePlanSetup = []string{
	"CREATE TABLE t (id INTEGER PRIMARY KEY, sec INTEGER, k INTEGER, v INTEGER, bid INTEGER, payload TEXT)",
	"CREATE TABLE b (id INTEGER PRIMARY KEY, label TEXT)",
	"CREATE INDEX idx_t_sec ON t(sec)",
	"CREATE TABLE n (a, b)",
	"CREATE TABLE m (a, b, c)",
	"CREATE INDEX m_abc ON m(a, b, c)",
	"CREATE INDEX m_b ON m(b)",
	"CREATE INDEX m_ab ON m(a, b)",
	"CREATE TABLE w (a PRIMARY KEY, b) WITHOUT ROWID",
	"CREATE INDEX w_b ON w(b)",
	"WITH RECURSIVE r(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM r WHERE x<300) " +
		"INSERT INTO t SELECT x, x%7, x%11, x%13, x%5, 'p'||x FROM r",
	"INSERT INTO b VALUES (1,'a'),(2,'b'),(3,'c'),(4,'d')",
	"INSERT INTO n VALUES (1,2),(1,2),(3,4)",
	"INSERT INTO m VALUES (1,2,3),(1,2,4),(2,2,3)",
	"INSERT INTO w VALUES (1,2),(2,2),(3,4)",
}

// TestTempBTreePlansMatchC: the "USE TEMP B-TREE FOR ..." lines C SQLite
// prints where it sorts or deduplicates (#625), and the order it lists a
// counting join's tables in, match. A sort or set C does not code, because
// its loop delivers the order or the distinct rows, gets no line.
func TestTempBTreePlansMatchC(t *testing.T) {
	plans := []string{
		// GROUP BY with no usable index; the ORDER BY it delivers is not sorted again.
		"SELECT k, count(*), sum(v) FROM t GROUP BY k ORDER BY k",
		"SELECT k, count(*) FROM t GROUP BY k",
		"SELECT k, count(*) FROM t GROUP BY k ORDER BY k DESC",
		"SELECT k, count(*) FROM t GROUP BY k ORDER BY count(*)",
		"SELECT k, count(*) FROM t GROUP BY k ORDER BY k COLLATE NOCASE",
		"SELECT k FROM t GROUP BY k HAVING count(*) > 1",
		"SELECT k FROM t GROUP BY k LIMIT 2",
		"SELECT k, group_concat(v) FROM t GROUP BY k",
		"SELECT c, count(*) FROM m GROUP BY c",
		"SELECT b.label, count(*) FROM t JOIN b ON t.bid = b.id GROUP BY b.label",
		"SELECT k FROM t WHERE v > (SELECT count(*) FROM b) GROUP BY k",
		"SELECT k, sum((SELECT count(*) FROM b WHERE b.id = t.bid)) FROM t GROUP BY k",
		// ORDER BY a scan does or does not deliver.
		"SELECT id, v FROM t ORDER BY v DESC, id DESC LIMIT 20",
		"SELECT id, v FROM t ORDER BY v",
		"SELECT id FROM t ORDER BY id",
		"SELECT id FROM t ORDER BY id DESC",
		"SELECT * FROM t ORDER BY k LIMIT 3",
		"SELECT k FROM t ORDER BY k COLLATE NOCASE",
		"SELECT k, v FROM t WHERE sec = 1 ORDER BY v",
		"SELECT id FROM t WHERE sec = 1 ORDER BY id",
		"SELECT id FROM t WHERE sec = 1 ORDER BY k",
		"SELECT t.k, b.label FROM t JOIN b ON t.bid = b.id ORDER BY t.k",
		"SELECT k, (SELECT count(*) FROM b WHERE b.id = t.bid) FROM t ORDER BY v",
		"SELECT k FROM t WHERE k IN (SELECT id FROM b ORDER BY label LIMIT 1) ORDER BY v",
		// DISTINCT: deduplicated in a temp b-tree, rewritten into a GROUP BY by
		// an ORDER BY of the result set, or already distinct by the rowid or a
		// one-row loop.
		"SELECT DISTINCT k FROM t",
		"SELECT DISTINCT k, v FROM t",
		"SELECT DISTINCT k FROM t LIMIT 2",
		"SELECT DISTINCT k FROM t ORDER BY k",
		"SELECT DISTINCT k FROM t ORDER BY k DESC",
		"SELECT DISTINCT k, v FROM t ORDER BY v, k",
		"SELECT DISTINCT k FROM t ORDER BY v",
		"SELECT DISTINCT id, k FROM t",
		"SELECT DISTINCT id FROM b",
		"SELECT DISTINCT label FROM b",
		"SELECT DISTINCT a FROM n",
		"SELECT DISTINCT k FROM t WHERE id = 1",
		"SELECT DISTINCT k FROM t WHERE sec = 1",
		"SELECT DISTINCT t.k FROM t JOIN b ON t.bid = b.id",
		"SELECT DISTINCT b.label FROM t JOIN b ON t.bid = b.id ORDER BY 1",
		"SELECT DISTINCT count(*) FROM t GROUP BY k",
		"SELECT DISTINCT count(*) FROM t GROUP BY k ORDER BY 1",
		"SELECT DISTINCT k FROM t GROUP BY k ORDER BY k",
		// An aggregate call's own DISTINCT or ORDER BY.
		"SELECT count(DISTINCT k) FROM t",
		"SELECT COUNT(DISTINCT k), sum(DISTINCT v), count(DISTINCT k) FROM t",
		"SELECT group_concat(DISTINCT k) FROM t",
		"SELECT group_concat(v ORDER BY k) FROM t",
		"SELECT count(DISTINCT k) FROM t WHERE sec = 1",
		"SELECT count(DISTINCT b.label) FROM t JOIN b ON t.bid = b.id",
		"SELECT count(DISTINCT id) FROM b",
		"SELECT count(DISTINCT rowid) FROM b",
		"SELECT count(DISTINCT a) FROM n",
		"SELECT k, count(DISTINCT v) FROM t GROUP BY k",
		"SELECT k FROM t GROUP BY k HAVING count(DISTINCT v) > 1",
		// count(*) over a table with no index to count instead.
		"SELECT count(*) FROM n",
		"SELECT count(*) FROM b",
		"SELECT count(*) FROM w",
		"SELECT count(*) FROM t WHERE sec = 1",
		// A counting join lists its tables in loop order, with and without a WHERE.
		"SELECT count(*) FROM t JOIN b ON t.bid = b.id WHERE t.sec = 1",
		"SELECT count(*) FROM t JOIN b ON t.bid = b.id",
		"SELECT t.id, b.id FROM t JOIN b ON t.bid = b.id WHERE t.sec = 1",
		"SELECT t.id, b.id FROM t JOIN b ON t.bid = b.id",
	}
	if _, declined, _ := compareWithC(t, "temp-btree", tempBTreePlanSetup, plans); declined != 0 {
		t.Errorf("%d statements declined where C answers", declined)
	}
	plansMatchC(t, tempBTreePlanSetup, plans)
}

// TestCountStarPlanSaysWhatItScans: C SQLite counts the rows of a table's
// narrowest index (select.c's OP_Count path) and says "SCAN t USING COVERING
// INDEX i". musql counts the table itself and opens no index, so its line
// names no index; the count is the same.
func TestCountStarPlanSaysWhatItScans(t *testing.T) {
	for _, tc := range []struct{ q, c, musql string }{
		{"SELECT count(*) FROM t", "0:SCAN t USING COVERING INDEX idx_t_sec", "0:SCAN t"},
		{"SELECT count(*) FROM m", "0:SCAN m USING COVERING INDEX m_b", "0:SCAN m"},
	} {
		if _, declined, _ := compareWithC(t, "count-star", tempBTreePlanSetup, []string{tc.q}); declined != 0 {
			t.Errorf("%s declined", tc.q)
		}
		got := slices.Concat(explainPlans(t, "sqlite3", tempBTreePlanSetup, []string{tc.q}), explainPlans(t, "sqlite", tempBTreePlanSetup, []string{tc.q}))
		if want := []string{tc.c, tc.musql}; !slices.Equal(got, want) {
			t.Errorf("EXPLAIN QUERY PLAN %s: got %q, want %q", tc.q, got, want)
		}
	}
}
