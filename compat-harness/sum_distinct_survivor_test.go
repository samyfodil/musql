package compat

import (
	"fmt"
	"testing"
)

// TestSumDistinctSurvivorMatchesC: sum, total and avg of DISTINCT values over
// an indexed column keep the value C SQLite's index walk meets first among
// equal ones -- REAL 1.0 before INTEGER 1 when an index on (a, b) orders them
// so, which makes the sum a REAL -- where the column can hold both. A column
// whose affinity stores them alike is answered from the table's own scan.
func TestSumDistinctSurvivorMatchesC(t *testing.T) {
	setup := []string{
		"CREATE TABLE t(a, b, c)",
		"INSERT INTO t VALUES (3,'x',10), (1,'Y',20), (2,'x',30), (2,'z',40), (NULL,'w',50), (1.0,'X',60)",
		"CREATE INDEX t_ab ON t(a, b)",
		"CREATE TABLE d(a, b)",
		"INSERT INTO d SELECT a, b FROM t",
		"CREATE INDEX d_ab ON d(a DESC, b)",
		"CREATE TABLE n(a NUMERIC, b)",
		"INSERT INTO n SELECT a, b FROM t",
		"CREATE INDEX n_ab ON n(a, b)",
		"CREATE TABLE i(a INTEGER, b)",
		"INSERT INTO i SELECT a, b FROM t",
		"CREATE INDEX i_ab ON i(a, b)",
		"CREATE TABLE r(a REAL, b)",
		"INSERT INTO r SELECT a, b FROM t",
		"CREATE INDEX r_ab ON r(a, b)",
		"CREATE TABLE s(a TEXT COLLATE NOCASE, b)",
		"INSERT INTO s VALUES ('1e0','x'), ('1E0','a'), ('2','y'), ('x','b'), ('X','c')",
		"CREATE INDEX s_ab ON s(a, b)",
	}
	var queries []string
	for _, tbl := range []string{"t", "d", "n", "i", "r", "s"} {
		for _, q := range []string{
			"SELECT sum(DISTINCT a) FROM %s",
			"SELECT total(DISTINCT a) FROM %s",
			"SELECT avg(DISTINCT a) FROM %s",
			"SELECT count(DISTINCT a) FROM %s",
			"SELECT sum(DISTINCT a) FROM %s WHERE a >= 1",
			"SELECT sum(DISTINCT a) FROM %s WHERE a IS NOT NULL",
			"SELECT sum(DISTINCT a) FROM %s ORDER BY 1",
			"SELECT sum(DISTINCT a) + 0 FROM %s",
			"SELECT typeof(sum(DISTINCT a)) FROM %s",
		} {
			queries = append(queries, fmt.Sprintf(q, tbl))
		}
	}
	if _, declined, wrong := compareWithC(t, "sum-distinct-survivor", setup, queries); declined != 0 || wrong != 0 {
		t.Errorf("%d wrong, %d declined where C answers", wrong, declined)
	}
}

// TestSumDistinctMinInt64Survivor: INTEGER and NUMERIC affinity keep the REAL
// -9223372036854775808.0 a REAL (sqlite3VdbeIntegerAffinity wants ix >
// SMALLEST_INT64), so such a column holds it beside the equal INTEGER
// -9223372036854775808 and the walk again picks the survivor. Whichever one the
// table's own scan meets first, the answer is C's or a decline, never another
// storage class.
func TestSumDistinctMinInt64Survivor(t *testing.T) {
	var setup, queries []string
	for _, tbl := range []string{"i", "n"} {
		aff := map[string]string{"i": "INTEGER", "n": "NUMERIC"}[tbl]
		for v, rows := range []string{
			"(-9223372036854775808,'Y'), (-9223372036854775808.0,'X'), (5,'z')",
			"(-9223372036854775808.0,'Y'), (-9223372036854775808,'X'), (5,'z')",
		} {
			name := fmt.Sprintf("%s%d", tbl, v)
			setup = append(setup,
				fmt.Sprintf("CREATE TABLE %s(a %s, b)", name, aff),
				fmt.Sprintf("INSERT INTO %s VALUES %s", name, rows),
				fmt.Sprintf("CREATE INDEX %s_ab ON %s(a, b)", name, name))
			for _, q := range []string{
				"SELECT a, typeof(a) FROM %s ORDER BY b",
				"SELECT sum(DISTINCT a) FROM %s",
				"SELECT typeof(sum(DISTINCT a)) FROM %s",
				"SELECT total(DISTINCT a) FROM %s",
				"SELECT avg(DISTINCT a) FROM %s",
				"SELECT count(DISTINCT a) FROM %s",
			} {
				queries = append(queries, fmt.Sprintf(q, name))
			}
		}
	}
	if _, declined, wrong := compareWithC(t, "sum-distinct-minint64", setup, queries); wrong != 0 {
		t.Errorf("%d wrong (%d declined)", wrong, declined)
	} else {
		t.Logf("%d declined", declined)
	}
}
