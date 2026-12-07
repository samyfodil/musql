package engine

import (
	"strings"
	"testing"
)

// exprIndexOrderCases are the answers of C SQLite 3.53.3 over issue #597's
// table, each with the index set it was asked under and the loop C walks.
var exprIndexOrderCases = []struct {
	index     []string
	sql, want string
	plan      string
}{
	{[]string{"CREATE INDEX tb2 ON t(b*2 DESC)"},
		"SELECT id, b*2 z FROM t ORDER BY b*2",
		"10|2 14|4 8|4 6|4 5|4 2|4 1|6 11|10 3|12 9|14 13|18 12|18 7|18 4|18", "tb2 backwards"},
	{[]string{"CREATE INDEX tb2 ON t(b*2 DESC)"},
		"SELECT b*2 z, c FROM t ORDER BY z",
		"2|X 4|X 4|y 4|y 4|w 4|X 6|w 10|w 12|X 14|x 18| 18|x 18|w 18|y", "tb2 backwards"},
	{[]string{"CREATE INDEX tb2 ON t(b*2 DESC)"},
		"SELECT row_number() OVER (ORDER BY b*2), b, c FROM t",
		"1|1|X 2|2|X 3|2|y 4|2|y 5|2|w 6|2|X 7|3|w 8|5|w 9|6|X 10|7|x 11|9| 12|9|x 13|9|w 14|9|y", "tb2 backwards"},
	{[]string{"CREATE INDEX tb2 ON t(b*2 DESC)"},
		"SELECT id, b FROM t WHERE b*2 > 6",
		"4|9 7|9 12|9 13|9 9|7 3|6 11|5", "SEARCH tb2 (<expr>>?)"},
	{[]string{"CREATE INDEX tb2 ON t(b*2 DESC)"},
		"SELECT id, b FROM t WHERE b*2 IN (18, 4) ORDER BY b*2",
		"14|2 8|2 6|2 5|2 2|2 13|9 12|9 7|9 4|9", "SEARCH tb2 (<expr>=?), backwards"},
	{[]string{"CREATE INDEX tb2 ON t(b*2 DESC)"},
		"SELECT id, b FROM t WHERE b*2 = 4 OR b*2 = 18",
		"4|9 7|9 12|9 13|9 2|2 5|2 6|2 8|2 14|2", "the OR is an IN on the expression"},
	{[]string{"CREATE INDEX tb2 ON t(b*2 DESC)"},
		"SELECT b*2, group_concat(id) FROM t GROUP BY b*2",
		"18|4,7,12,13 14|9 12|3 10|11 6|1 4|2,5,6,8,14 2|10", "tb2 forwards, no sorter"},
	{[]string{"CREATE INDEX tab ON t(a+1, b*2 DESC)"},
		"SELECT id FROM t ORDER BY b*2",
		"10 2 5 8 14 6 1 11 3 9 4 7 12 13", "SCAN tab, covering, then a sorter"},
	{[]string{"CREATE INDEX tab ON t(a+1, b*2 DESC)"},
		"SELECT id FROM t WHERE b*2 = 4.0",
		"2 5 8 14 6", "SCAN tab, covering"},
	{[]string{"CREATE INDEX tpe ON t(b*2) WHERE a > 1"},
		"SELECT id FROM t WHERE CASE WHEN b>5 THEN 'hi' ELSE 'lo' END = 'lo' AND a > 1",
		"10 6 14 1 11", "SCAN tpe"},
	{[]string{"CREATE INDEX tb2 ON t(b*2)", "CREATE INDEX tb2a ON t(b*2, a)", "CREATE INDEX ta ON t(a)"},
		"SELECT id FROM t WHERE b*2 = 4 OR a = 3",
		"2 5 6 8 14 1 13", "MULTI-INDEX OR: tb2, then ta"},
	{[]string{"CREATE INDEX tf ON t(b*1.5)"},
		"SELECT id FROM t WHERE b*1.5 > 4",
		"1 11 3 9 4 7 12 13", "SEARCH tf"},
}

func TestExprIndexOrderFollowsThePlan(t *testing.T) {
	base := []string{
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)",
		"INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')",
	}
	for _, tc := range exprIndexOrderCases {
		p := openWindowFixture(t, append(append([]string{}, base...), tc.index...))
		_, rows, err := p.Query(tc.sql)
		if err != nil {
			t.Errorf("%s: %v", tc.sql, err)
			continue
		}
		out := make([]string, len(rows))
		for i, r := range rows {
			cols := make([]string, len(r))
			for j, v := range r {
				cols[j] = valueToText(v)
			}
			out[i] = strings.Join(cols, "|")
		}
		if got := strings.Join(out, " "); got != tc.want {
			t.Errorf("%s under %v:\n got %s\nwant %s (%s)", tc.sql, tc.index, got, tc.want, tc.plan)
		}
	}
}
