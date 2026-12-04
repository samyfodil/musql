package engine

import (
	"errors"
	"strings"
	"testing"
)

// planOrderFixture is tables whose answers show the loop C's planner chose:
// a rowid table with two covering indexes under ANALYZE (issue #554), WITHOUT
// ROWID tables with secondary indexes, a NOT NULL column, a partial index
// beside a descending one, and hand-written statistics.
var planOrderFixture = []string{
	"CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)",
	"INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')",
	"CREATE INDEX ta ON t(a)",
	"CREATE INDEX tcb ON t(c,b)",
	"CREATE TABLE w(k INTEGER, c0, c1 TEXT COLLATE NOCASE, PRIMARY KEY(k)) WITHOUT ROWID",
	"CREATE INDEX wc0 ON w(c0)",
	"INSERT INTO w VALUES (1,'x','y'),(2,'b','Y'),(3,'a','q'),(4,'m','Q'),(5,'c','y')",
	"CREATE TABLE wp(k INTEGER, c0 INTEGER, c3 INT, PRIMARY KEY(k,c0)) WITHOUT ROWID",
	"INSERT INTO wp VALUES (1,0,5),(4,0,0),(2,1,2),(3,6,1),(5,5,1),(6,2,1),(7,5,2),(8,1,0)",
	"CREATE TABLE r(c0 INT, c2 INT)",
	"INSERT INTO r VALUES (9,0),(3,1),(7,0),(1,2),(6,5),(8,NULL)",
	"CREATE TABLE n(k INTEGER, c0, c1 TEXT, PRIMARY KEY(c0,k)) WITHOUT ROWID",
	"CREATE INDEX nk ON n(k, c1, c0)",
	"INSERT INTO n VALUES (1,1,'a'),(2,1,'b'),(3,1,'c'),(4,0,'d'),(5,0,'e'),(6,1,'f'),(7,0,'g'),(8,2,'h')",
	"CREATE TABLE nn(id INTEGER PRIMARY KEY, a INT NOT NULL, b)",
	"CREATE INDEX nna ON nn(a, b)",
	"INSERT INTO nn VALUES (1,5,'p'),(2,3,'q'),(3,4,'r'),(4,1,'s'),(5,2,'t')",
	"CREATE TABLE g(k INTEGER, c0 INTEGER, c1 CHAR(3), c2 INT, PRIMARY KEY(k)) WITHOUT ROWID",
	"CREATE INDEX g0 ON g(c1 DESC, c2, c0)",
	"CREATE INDEX g1 ON g(c0) WHERE c1 IS NOT NULL",
	"INSERT INTO g VALUES (1,1,'a',1),(2,2,'b',2),(3,3,'c',1),(4,4,'d',NULL),(5,5,'a',1),(6,1,'e',3),(7,1,NULL,3),(8,2,'f',1)",
	"CREATE TABLE h(k INTEGER, c0 INTEGER, c1 CHAR(3), c2 INT, PRIMARY KEY(k)) WITHOUT ROWID",
	"CREATE INDEX h0 ON h(c1, c2, c0)",
	"CREATE INDEX h1 ON h(c0) WHERE c1 IS NOT NULL",
	"INSERT INTO h SELECT * FROM g",
	"CREATE TABLE s(id INTEGER PRIMARY KEY, c0 NUMERIC, c1, c2 VARCHAR(100))",
	"CREATE INDEX s0 ON s(c2, c1 DESC)",
	"WITH RECURSIVE q(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM q WHERE n<30) INSERT INTO s SELECT n, n % 10, 't' || (n*7919 % 1000), 'v' || (n*31 % 12) FROM q",
	"ANALYZE t",
	"INSERT INTO sqlite_stat1 VALUES('s','s0','150 10 1')",
	"ANALYZE sqlite_master",
}

// planOrderCases are the answers of C SQLite 3.53.3 built without
// SQLITE_ENABLE_STAT4, with the plan it prints. A STAT4 build prices a full
// scan of an analyzed table two lower (where.c:4168) and scans t itself where
// this build walks tcb: that build is not the oracle.
var planOrderCases = []struct{ sql, want, plan string }{
	{"SELECT group_concat(c) FROM t", "X,X,X,X,w,w,w,w,x,x,y,y,y", "SCAN t USING COVERING INDEX tcb"},
	{"SELECT c, id FROM t LIMIT 3", "|13 X|10 X|2", "SCAN t USING COVERING INDEX tcb"},
	{"SELECT group_concat(a) FROM t", "1,1,1,1,1,1,1,2,2,2,2,3,3,4", "SCAN t USING COVERING INDEX ta"},
	{"SELECT k FROM w LIMIT 3", "3 2 5", "SCAN w USING COVERING INDEX wc0"},
	{"SELECT k, c0 FROM w LIMIT 2 OFFSET 1", "2|b 5|c", "SCAN w USING COVERING INDEX wc0"},
	{"SELECT (SELECT k FROM w)", "3", "SCAN CONSTANT ROW; SCALAR SUBQUERY 1; SCAN w USING COVERING INDEX wc0"},
	{"SELECT r.c0, wp.c3 FROM r JOIN wp ON r.c2 = wp.c0 LIMIT 5", "9|5 9|0 3|2 3|0 7|5", "SCAN r; BLOOM FILTER ON wp (c0=?); SEARCH wp USING AUTOMATIC COVERING INDEX (c0=?)"},
	{"SELECT group_concat(c0) FROM n WHERE c0 IS NOT NULL", "1,1,1,0,0,1,0,2", "SCAN n USING COVERING INDEX nk"},
	{"SELECT group_concat(b) FROM nn WHERE a IS NOT NULL", "p,q,r,s,t", "SCAN nn"},
	{"SELECT b FROM nn WHERE a IS NOT NULL LIMIT 2", "p q", "SCAN nn"},
	{"SELECT c1, count(*) FROM g GROUP BY c1 LIMIT 3", planOrderDeclines, "SCAN g USING COVERING INDEX g0"},
	{"SELECT c1, count(*) FROM h GROUP BY c1 LIMIT 3", "|1 a|2 b|1", "SCAN h USING COVERING INDEX h0"},
	{"SELECT DISTINCT c2, c1 FROM s WHERE c0 IN (9)", "v3|t271 v1|t461 v11|t651", "SCAN s; USE TEMP B-TREE FOR DISTINCT"},
	{"SELECT DISTINCT c2, c1 FROM s WHERE c0 = 9", "v3|t271 v1|t461 v11|t651", "SCAN s; USE TEMP B-TREE FOR DISTINCT"},
	{"SELECT DISTINCT c2, c1 FROM s WHERE c0 IN (9, 8)", "v1|t461 v11|t651 v3|t271 v4|t732 v6|t542 v8|t352", "SCAN s USING INDEX s0; USE TEMP B-TREE FOR DISTINCT"},
	{"SELECT DISTINCT c2, c1 FROM s WHERE c0 = 1 OR c0 IN (1)", "v3|t299 v5|t109 v7|t919", "SCAN s USING INDEX s0; USE TEMP B-TREE FOR DISTINCT"},
	{"SELECT DISTINCT c2, c1 FROM s WHERE c0 = 1 OR c0 = +1", "v3|t299 v5|t109 v7|t919", "SCAN s USING INDEX s0; USE TEMP B-TREE FOR DISTINCT"},
}

func TestScanOrderFollowsThePlan(t *testing.T) {
	p := openWindowFixture(t, planOrderFixture)
	for _, tc := range planOrderCases {
		_, rows, err := p.Query(tc.sql)
		if tc.want == planOrderDeclines {
			if !errors.Is(err, errVDBEUnsupported) {
				t.Errorf("%s: got %v, %v; want a decline", tc.sql, rows, err)
			}
			continue
		}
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
			t.Errorf("%s:\n got %s\nwant %s (%s)", tc.sql, got, tc.want, tc.plan)
		}
	}
}

// planOrderDeclines marks a statement whose answer needs a loop the port does
// not plan: g's chain holds a partial index, and C keeps the last groups by
// walking g0 where a sorter would keep the first.
const planOrderDeclines = "\x00"
