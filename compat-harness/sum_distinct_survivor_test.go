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
