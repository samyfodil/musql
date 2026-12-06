package compat

import (
	"fmt"
	"testing"
)

// DISTINCT over a join whose result reads the inner table, across key
// collations, column types and join shapes: the rows C SQLite answers, the
// first row met of each group of ties included.
func TestDistinctJoinMatrix(t *testing.T) {
	setup := []string{
		"CREATE TABLE ti(id INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, r REAL, b BLOB, x, t TEXT COLLATE RTRIM)",
		"CREATE TABLE sm(k INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, t TEXT COLLATE RTRIM, c TEXT)",
		`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i<6000)
			INSERT INTO ti SELECT i, CASE WHEN i%2 THEN 'n' ELSE 'N' END||(i*7919%60),
			CASE WHEN i%11=0 THEN NULL ELSE i%5*0.5 END,
			CASE WHEN i%13=0 THEN NULL ELSE CAST('b'||(i%3) AS BLOB) END,
			CASE i%4 WHEN 0 THEN i%6 WHEN 1 THEN 'T'||(i%6) WHEN 2 THEN i%6*1.0 ELSE NULL END,
			'k'||(i%4)||CASE WHEN i%3=0 THEN '  ' ELSE '' END FROM s`,
		"INSERT INTO sm SELECT id, n, t, CASE WHEN id%2 THEN 'n' ELSE 'N' END||(id%9) FROM ti WHERE id<=150",
		"INSERT INTO sm VALUES (1001, NULL, NULL, NULL), (1002, 'É1', 'é', 'É'), (1003, 'é1', 'É  ', 'é')",
		"INSERT INTO ti VALUES (30001, NULL, NULL, NULL, NULL, NULL), (30002, 'é1', 1.5, x'00', 'É', 'é '), (30003, 'É1', 1.5, x'00', 'é', 'É')",
		"CREATE INDEX ti_n ON ti(n)",
		"CREATE INDEX ti_t ON ti(t)",
	}
	joins := []string{
		"sm JOIN ti ON ti.n=sm.n",
		"sm JOIN ti ON ti.t=sm.t AND ti.id<400",
		"sm LEFT JOIN ti ON ti.n=sm.n AND ti.id%3=0",
		"sm, ti WHERE ti.n=sm.c AND ti.id<900",
		"sm JOIN ti ON ti.n=sm.n COLLATE BINARY",
	}
	lists := []string{
		"sm.n, ti.id%7",
		"ti.n",
		"sm.n, ti.n",
		"ti.n, ti.r",
		"ti.r, ti.b",
		"ti.x",
		"ti.x, sm.t",
		"sm.t, ti.t, ti.id%2",
		"sm.c, ti.n COLLATE BINARY",
		"lower(ti.n), ti.x IS NULL",
	}
	stmts := append([]string(nil), setup...)
	for _, j := range joins {
		for _, l := range lists {
			stmts = append(stmts,
				fmt.Sprintf("SELECT DISTINCT %s FROM %s", l, j),
				fmt.Sprintf("SELECT count(*) FROM (SELECT DISTINCT %s FROM %s)", l, j),
				fmt.Sprintf("SELECT DISTINCT %s FROM %s LIMIT 5 OFFSET 2", l, j),
				fmt.Sprintf("SELECT DISTINCT %s FROM %s ORDER BY 1 DESC", l, j))
		}
	}
	stmts = append(stmts,
		"SELECT count(*), sum(ti.id) FROM sm JOIN ti ON ti.n=sm.n WHERE sm.n<>'n7' AND ti.n<='N50'",
		"SELECT count(*) FROM sm JOIN ti ON ti.n=sm.n WHERE ti.x<>sm.n AND ti.x>'T3'",
		"SELECT count(*) FROM sm JOIN ti ON ti.t>=sm.t WHERE ti.id<200 AND sm.t<'k2'",
		"SELECT count(DISTINCT ti.n), count(*) FROM sm JOIN ti ON ti.n=sm.n",
	)
	differ(t, "distinct_join_matrix", stmts)

	// Which row stands for its group: of NOCASE ties the spelling met first,
	// and of an INTEGER and the REAL equal to it whichever came first.
	differ(t, "distinct_join_first_met", []string{
		"CREATE TABLE o(k INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE)",
		"CREATE TABLE i(id INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, v)",
		"INSERT INTO o VALUES (1, 'b'), (2, 'A'), (3, 'B'), (4, NULL), (5, 'a')",
		"INSERT INTO i VALUES (1, 'B', 1), (2, 'a', 1.0), (3, 'b', NULL), (4, 'A', 2), (5, NULL, 3), (6, 'b', NULL), (7, 'a', '1')",
		"CREATE INDEX i_n ON i(n)",
		"SELECT DISTINCT o.n FROM o JOIN i ON i.n = o.n",
		"SELECT DISTINCT i.n FROM o JOIN i ON i.n = o.n",
		"SELECT DISTINCT o.n, i.v FROM o JOIN i ON i.n = o.n",
		"SELECT DISTINCT i.v FROM o JOIN i ON i.n = o.n",
		"SELECT DISTINCT o.n, i.n FROM o LEFT JOIN i ON i.n = o.n",
	})
}
