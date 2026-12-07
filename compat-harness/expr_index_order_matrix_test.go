package compat

// An index on an expression serves an ORDER BY or a WHERE term on that
// expression, and the walk C chooses decides the order of tied rows (issue
// #597). Each query runs over each index set, with and without ANALYZE, and
// the rows are compared in order.

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	_ "github.com/samyfodil/musql/driver"
)

var exprOrderTables = []string{
	"CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)",
	"INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')",
	"CREATE TABLE u(k INTEGER PRIMARY KEY, z INT, n TEXT)",
	"INSERT INTO u VALUES (1,4,'p'),(2,18,'q'),(3,4,'r'),(4,2,'s'),(5,18,'t'),(6,7,'u'),(7,NULL,'v')",
	"CREATE TABLE w(k INT PRIMARY KEY, x INT, y TEXT) WITHOUT ROWID",
	"INSERT INTO w VALUES (5,2,'e'),(1,4,'a'),(3,2,'c'),(2,7,'b'),(4,NULL,'d'),(6,2,'f')",
}

var exprOrderIndexSets = []struct {
	name string
	ddl  []string
}{
	{"none", nil},
	{"desc", []string{"CREATE INDEX tb2 ON t(b*2 DESC)"}},
	{"asc", []string{"CREATE INDEX tb2 ON t(b*2)"}},
	{"multi", []string{"CREATE INDEX tab ON t(a+1, b*2 DESC)"}},
	{"mixed", []string{"CREATE INDEX tmx ON t(a, b*2)"}},
	{"coll", []string{"CREATE INDEX tlc ON t(lower(c) COLLATE NOCASE, b*2)"}},
	{"cover", []string{"CREATE INDEX tcv ON t(b*2, c, a)"}},
	{"two", []string{"CREATE INDEX tb2 ON t(b*2 DESC)", "CREATE INDEX tc ON t(c)", "CREATE INDEX tu ON t(upper(c))"}},
	{"unique", []string{"CREATE UNIQUE INDEX tq ON t(b*2, id)"}},
	{"cast", []string{"CREATE INDEX tca ON t(CAST(c AS TEXT))", "CREATE INDEX tab ON t(abs(a-3))"}},
	{"case", []string{"CREATE INDEX tcs ON t(CASE WHEN b>5 THEN 'hi' ELSE 'lo' END, a)"}},
	{"partial", []string{"CREATE INDEX tpe ON t(b*2) WHERE a > 1"}},
	{"worowid", []string{"CREATE INDEX wx ON w(x+1)", "CREATE INDEX wy ON w(upper(y) DESC, x)"}},
	{"concat", []string{"CREATE INDEX tcc ON t(c||'')"}},
	{"float", []string{"CREATE INDEX tf ON t(b*1.5)"}},
	{"length", []string{"CREATE INDEX tl ON t(length(c), c)"}},
	{"uniq1", []string{"CREATE UNIQUE INDEX tuq ON t(id*10)"}},
	{"many", []string{"CREATE INDEX tb2 ON t(b*2)", "CREATE INDEX tb2a ON t(b*2, a)", "CREATE INDEX ta ON t(a)", "CREATE INDEX uz ON u(z)"}},
	{"join", []string{"CREATE INDEX tb2 ON t(b*2, a)", "CREATE INDEX uz ON u(z+0)", "CREATE INDEX un ON u(n, z)"}},
}

var exprOrderQueries = []string{
	"SELECT id, b*2 z FROM t ORDER BY b*2",
	"SELECT id, b*2 z FROM t ORDER BY b*2 DESC",
	"SELECT b*2 z, c FROM t ORDER BY z",
	"SELECT b*2 z, c FROM t ORDER BY z DESC",
	"SELECT id FROM t ORDER BY b*2",
	"SELECT * FROM t ORDER BY b*2",
	"SELECT id, a FROM t ORDER BY b*2 LIMIT 5",
	"SELECT id, a FROM t ORDER BY b*2 DESC LIMIT 5 OFFSET 2",
	"SELECT id, b*2 FROM t ORDER BY b*2, id",
	"SELECT id, b*2 FROM t ORDER BY b*2, id DESC",
	"SELECT id, b*2 FROM t ORDER BY b*2 DESC, id DESC",
	"SELECT id, b*2 FROM t ORDER BY b*2, c",
	"SELECT id FROM t ORDER BY 2*b",
	"SELECT id FROM t ORDER BY +(b*2)",
	"SELECT id FROM t ORDER BY b*2 COLLATE NOCASE",
	"SELECT id, b FROM t WHERE b*2 = 4",
	"SELECT id, b FROM t WHERE b*2 = 18",
	"SELECT id, b FROM t WHERE 4 = b*2",
	"SELECT id, b FROM t WHERE b*2 > 6",
	"SELECT id, b FROM t WHERE b*2 >= 4 AND b*2 < 14",
	"SELECT id, b FROM t WHERE b*2 BETWEEN 4 AND 12",
	"SELECT id, b FROM t WHERE b*2 IN (4, 18)",
	"SELECT id, b FROM t WHERE b*2 IN (18, 4) ORDER BY b*2",
	"SELECT id, b FROM t WHERE b*2 IS NULL",
	"SELECT id, b FROM t WHERE b*2 > 6 ORDER BY b*2",
	"SELECT id, b FROM t WHERE b*2 > 6 ORDER BY b*2 DESC",
	"SELECT id, b FROM t WHERE b*2 = 4 ORDER BY id DESC",
	"SELECT id, b FROM t WHERE b*2 = 4 ORDER BY c",
	"SELECT id, b FROM t WHERE b*2 > 6 LIMIT 3",
	"SELECT id, b FROM t WHERE b*2 = 4 AND a = 1",
	"SELECT id, b FROM t WHERE b*2 = 4 OR b*2 = 18",
	"SELECT count(*) FROM t WHERE b*2 = 4",
	"SELECT group_concat(id) FROM t WHERE b*2 > 6",
	"SELECT group_concat(id) FROM t",
	"SELECT b*2, group_concat(id) FROM t GROUP BY b*2",
	"SELECT b*2, group_concat(id) FROM t GROUP BY b*2 ORDER BY b*2 DESC",
	"SELECT DISTINCT b*2 FROM t",
	"SELECT DISTINCT b*2 FROM t ORDER BY b*2 DESC",
	"SELECT min(b*2), max(b*2) FROM t",
	"SELECT max(b*2), id FROM t",
	"SELECT min(b*2), id FROM t",
	"SELECT id, a+1, b*2 FROM t ORDER BY a+1, b*2",
	"SELECT id, a+1, b*2 FROM t ORDER BY a+1, b*2 DESC",
	"SELECT id, a+1, b*2 FROM t ORDER BY a+1 DESC, b*2",
	"SELECT id FROM t ORDER BY a+1",
	"SELECT id FROM t WHERE a+1 = 2 ORDER BY b*2",
	"SELECT id FROM t WHERE a+1 = 2 ORDER BY b*2 DESC",
	"SELECT id FROM t WHERE a+1 = 2 AND b*2 > 4",
	"SELECT id FROM t WHERE a+1 IN (2, 3) ORDER BY b*2",
	"SELECT id FROM t WHERE a = 1 ORDER BY b*2",
	"SELECT id FROM t WHERE a = 1 ORDER BY b*2 DESC",
	"SELECT id FROM t WHERE a = 1 AND b*2 >= 12",
	"SELECT id, a FROM t ORDER BY a, b*2",
	"SELECT id, a FROM t ORDER BY a DESC, b*2 DESC",
	"SELECT id, c FROM t ORDER BY lower(c) COLLATE NOCASE",
	"SELECT id, c FROM t ORDER BY lower(c)",
	"SELECT id, c FROM t ORDER BY lower(c) COLLATE NOCASE, b*2",
	"SELECT id, c FROM t ORDER BY lower(c) COLLATE NOCASE DESC, b*2 DESC",
	"SELECT id, c FROM t WHERE lower(c) = 'x'",
	"SELECT id, c FROM t WHERE lower(c) = 'X' COLLATE NOCASE",
	"SELECT id, c FROM t WHERE lower(c) COLLATE NOCASE = 'X'",
	"SELECT id, c FROM t WHERE lower(c) COLLATE NOCASE = 'X' ORDER BY b*2 DESC",
	"SELECT id, c FROM t WHERE upper(c) = 'X'",
	"SELECT id, c FROM t WHERE upper(c) >= 'X' ORDER BY upper(c)",
	"SELECT id, c FROM t ORDER BY upper(c)",
	"SELECT id, c FROM t ORDER BY upper(c) DESC LIMIT 4",
	"SELECT id, c FROM t WHERE c = 'X' ORDER BY b*2",
	"SELECT b*2, c, a FROM t ORDER BY b*2",
	"SELECT b*2, c FROM t ORDER BY b*2, c",
	"SELECT b*2, c FROM t ORDER BY b*2, c DESC",
	"SELECT b*2, c, a FROM t WHERE b*2 = 4",
	"SELECT c, a FROM t WHERE b*2 = 18 ORDER BY c",
	"SELECT c, a FROM t",
	"SELECT a, c FROM t LIMIT 4",
	"SELECT t.id, u.k FROM t JOIN u ON u.z = t.b*2",
	"SELECT t.id, u.k FROM u JOIN t ON u.z = t.b*2",
	"SELECT t.id, u.k FROM u, t WHERE t.b*2 = u.z ORDER BY u.k",
	"SELECT t.id, u.k FROM u, t WHERE t.b*2 = u.z ORDER BY u.k DESC",
	"SELECT t.id, u.k FROM u LEFT JOIN t ON t.b*2 = u.z",
	"SELECT t.id, u.k FROM u LEFT JOIN t ON t.b*2 = u.z ORDER BY u.k",
	"SELECT t.id, u.k FROM t LEFT JOIN u ON t.b*2 = u.z ORDER BY t.b*2",
	"SELECT t.id, u.k FROM t, u WHERE u.k = t.a ORDER BY t.b*2",
	"SELECT t.id, u.k FROM t, u WHERE u.k = t.a ORDER BY t.b*2 DESC LIMIT 6",
	"SELECT t.id, u.n FROM u CROSS JOIN t WHERE t.b*2 = u.z AND u.k < 4",
	"SELECT u.k, (SELECT group_concat(id) FROM t WHERE b*2 = u.z) FROM u",
	"SELECT u.k, (SELECT id FROM t WHERE b*2 = u.z ORDER BY b*2 LIMIT 1) FROM u",
	"SELECT id FROM t WHERE b*2 IN (SELECT z FROM u)",
	"SELECT id FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.z = t.b*2)",
	"SELECT id, z FROM (SELECT id, b*2 z FROM t) ORDER BY z",
	"SELECT id, z FROM (SELECT id, b*2 z FROM t) WHERE z = 4",
	"SELECT row_number() OVER (ORDER BY b*2), b, c FROM t",
	"SELECT id, rank() OVER (ORDER BY b*2 DESC) FROM t",
	"SELECT id, sum(a) OVER (PARTITION BY b*2 ORDER BY id) FROM t",
	"SELECT id FROM t ORDER BY b*2, a+1",
	"SELECT id FROM t WHERE b*2 = 4 AND id > 5",
	"SELECT id FROM t WHERE b*2 = 4 AND id IN (2, 8, 14)",
	"SELECT id FROM t WHERE b*2 > 2 AND c = 'w'",
	"SELECT id FROM t WHERE b*2 = 4.0",
	"SELECT id FROM t WHERE b*2 = '4'",
	"SELECT id FROM t WHERE CAST(c AS TEXT) = 'w'",
	"SELECT id FROM t ORDER BY CAST(c AS TEXT)",
	"SELECT id FROM t ORDER BY abs(a-3), id DESC",
	"SELECT id FROM t WHERE abs(a-3) = 1",
	"SELECT id FROM t WHERE abs(a-3) IN (0, 2) ORDER BY abs(a-3) DESC",
	"SELECT id FROM t ORDER BY CASE WHEN b>5 THEN 'hi' ELSE 'lo' END",
	"SELECT id FROM t WHERE CASE WHEN b>5 THEN 'hi' ELSE 'lo' END = 'hi' ORDER BY a",
	"SELECT id FROM t WHERE CASE WHEN b>5 THEN 'hi' ELSE 'lo' END = 'lo' AND a > 1",
	"SELECT id FROM t WHERE b*2 = 4 AND a > 1",
	"SELECT id FROM t WHERE a > 1 ORDER BY b*2",
	"SELECT id FROM t WHERE a > 2 ORDER BY b*2 DESC LIMIT 3",
	"SELECT k FROM w",
	"SELECT k FROM w ORDER BY x+1",
	"SELECT k, y FROM w WHERE x+1 = 3",
	"SELECT k FROM w WHERE x+1 > 2 ORDER BY x+1 DESC",
	"SELECT k FROM w WHERE x+1 IS NULL",
	"SELECT k FROM w ORDER BY upper(y)",
	"SELECT k FROM w ORDER BY upper(y) DESC, x",
	"SELECT k, upper(y) FROM w WHERE upper(y) > 'B'",
	"SELECT w.k, u.k FROM w JOIN u ON u.z = w.x+1",
	"SELECT id FROM t ORDER BY c||''",
	"SELECT id FROM t WHERE c||'' IS NULL",
	"SELECT id FROM t WHERE c||'' = 'w'",
	"SELECT id FROM t WHERE c||'' >= 'x' ORDER BY c||'' DESC",
	"SELECT id FROM t ORDER BY b*1.5",
	"SELECT id FROM t WHERE b*1.5 = 3.0",
	"SELECT id FROM t WHERE b*1.5 > 4",
	"SELECT id FROM t ORDER BY length(c), c",
	"SELECT id FROM t WHERE length(c) = 1 ORDER BY c DESC",
	"SELECT length(c), c FROM t",
	"SELECT id FROM t WHERE id*10 = 30",
	"SELECT id FROM t WHERE id*10 IN (30, 50, 20)",
	"SELECT id FROM t ORDER BY id*10 DESC LIMIT 3",
	"SELECT id FROM t NOT INDEXED ORDER BY b*2",
	"SELECT id FROM t NOT INDEXED WHERE b*2 = 4",
	"SELECT id FROM t WHERE b*2 = 4 UNION ALL SELECT k FROM u",
	"SELECT id FROM t WHERE likely(b*2 = 4)",
	"SELECT id FROM t WHERE b*2 = 4 AND b*2 = 4",
	"SELECT id FROM t WHERE (b*2, a) = (4, 1)",
	"SELECT id FROM t WHERE b*2 IS NOT NULL ORDER BY b*2",
	"SELECT id FROM t WHERE b*2 <> 4 ORDER BY b*2",
	"SELECT id FROM t WHERE NOT (b*2 = 4)",
	"SELECT id FROM t WHERE b*2 = a",
	"SELECT id FROM t WHERE b*2 = a*4",
	"SELECT id FROM t ORDER BY b*2 NULLS LAST",
	"SELECT id FROM t ORDER BY b*2 DESC NULLS FIRST",
	"SELECT id FROM t ORDER BY -(b*2)",
	"SELECT id FROM t ORDER BY t.b*2",
	"SELECT x.id FROM t AS x ORDER BY x.b*2",
	"SELECT x.id, y.id FROM t x JOIN t y ON y.b*2 = x.a*4 ORDER BY x.id",
	"SELECT x.id, y.id FROM t x, t y WHERE x.b*2 = 2 AND y.b*2 = 12",
	"SELECT count(*), sum(b*2) FROM t",
	"SELECT b*2, count(*) FROM t GROUP BY 1 HAVING count(*) > 1",
	"SELECT a, max(b*2) FROM t GROUP BY a",
	"SELECT b*2, a, count(*) FROM t GROUP BY b*2, a",
	"SELECT DISTINCT b*2, a FROM t",
	"SELECT id FROM t WHERE b*2 = (SELECT min(z) FROM u)",
	"SELECT id, (SELECT count(*) FROM u WHERE u.z = t.b*2) FROM t ORDER BY b*2",
	"SELECT id FROM t WHERE b*2 > 4 AND b*2 < 14 ORDER BY id DESC",
	"SELECT id FROM t WHERE b*2 = 4 OR a = 3",
	"SELECT id FROM t WHERE b*2 = 4 OR b*2 > 14",
	"SELECT id FROM t WHERE b*2 < 4 OR b*2 = 4",
	"SELECT id FROM t WHERE b*2 = 4 OR a+1 = 5",
	"SELECT first_value(id) OVER (ORDER BY b*2) FROM t",
	"SELECT id FROM t ORDER BY b*2 LIMIT 3 OFFSET 4",
	"SELECT id FROM (SELECT * FROM t ORDER BY b*2 LIMIT 6)",
	"SELECT u.k, t.id FROM u JOIN t ON t.b*2 = u.z + 0",
	"SELECT u.k, t.id FROM u JOIN t ON t.b*2 = u.z+0 ORDER BY u.z+0",
	"SELECT u.k FROM u ORDER BY z+0",
	"SELECT u.k FROM u WHERE z+0 = 4",
	"SELECT u.k, t.id FROM u JOIN t ON t.b*2 = CAST(u.z AS TEXT)",
	"SELECT u.k, t.id FROM u, t WHERE t.b*2 = u.z AND t.a = 1 ORDER BY t.b*2",
	"SELECT u.k, t.id FROM u, t WHERE t.b*2 = 4 AND u.n = 'p'",
	"SELECT u.k, t.id FROM t, u WHERE t.b*2 = 4 AND u.z = 4 ORDER BY t.id DESC",
	"SELECT u.k, count(t.id) FROM u LEFT JOIN t ON t.b*2 = u.z GROUP BY u.k",
	"SELECT id FROM t WHERE b*2 > 7",
	"SELECT id FROM t WHERE b*3 > 6",
	"SELECT id FROM t WHERE b*2 > 6",
	"SELECT id FROM t ORDER BY b*3",
	"SELECT id FROM t ORDER BY b*2",
	"SELECT id FROM t ORDER BY b*2.0",
	"SELECT id FROM t WHERE b*2 = 5-1",
	"SELECT id FROM t WHERE b*2 = a+3 ORDER BY b*2",
	"SELECT id FROM t WHERE b*2 BETWEEN a AND 12 ORDER BY b*2 DESC",
	"SELECT id FROM t WHERE b*2 IN (SELECT z FROM u WHERE z > 4) ORDER BY b*2",
	"SELECT id FROM t WHERE (SELECT max(z) FROM u WHERE u.z <= t.b*2) = 4",
	"SELECT (SELECT u.k FROM u WHERE u.z = t.b*2 ORDER BY u.k DESC LIMIT 1), id FROM t WHERE b*2 >= 4",
	"SELECT id, c FROM t WHERE lower(c) = 'x' AND b*2 > 2",
	"SELECT id FROM t WHERE upper(c) IS NULL",
	"SELECT id FROM t WHERE b*2 IS NULL OR b*2 = 4",
	"SELECT id FROM t WHERE a+1 = 2 OR a+1 = 3 ORDER BY a+1 DESC",
	"SELECT id FROM t WHERE a = 1 AND b*2 IN (4, 18) ORDER BY b*2 DESC",
	"SELECT x.id, y.k FROM t x LEFT JOIN w y ON y.x+1 = x.a ORDER BY x.b*2, y.k",
	"DELETE FROM t WHERE b*2 = 4 AND id > 6",
	"SELECT id FROM t ORDER BY b*2",
	"UPDATE t SET b = b + 1 WHERE b*2 > 12",
	"SELECT id, b FROM t ORDER BY b*2 DESC",
	"INSERT INTO t(a,b,c) VALUES (9,2,'q')",
	"SELECT id FROM t WHERE b*2 = 4",
	"SELECT id, b*2 FROM t ORDER BY b*2, id DESC",
}

type exprOrderTally struct{ same, declined, wrong int }

func TestExprIndexOrderMatrix(t *testing.T) {
	var total exprOrderTally
	for _, set := range exprOrderIndexSets {
		for _, analyze := range []bool{false, true} {
			name := set.name
			stmts := append(append([]string{}, exprOrderTables...), set.ddl...)
			if analyze {
				name += "+analyze"
				stmts = append(stmts, "ANALYZE")
			}
			setup := len(stmts)
			stmts = append(stmts, exprOrderQueries...)
			t.Run(name, func(t *testing.T) {
				c, m := run(t, "cgo", stmts), run(t, "musql", stmts)
				if len(c) != len(stmts) || len(m) != len(stmts) {
					t.Fatalf("results: cgo %d, musql %d, want %d", len(c), len(m), len(stmts))
				}
				var tally exprOrderTally
				for i := range stmts {
					cb, _ := json.Marshal(c[i])
					mb, _ := json.Marshal(m[i])
					switch {
					case string(cb) == string(mb):
						if i >= setup {
							tally.same++
						}
					case i >= setup && c[i]["kind"] == "rows" && m[i]["kind"] == "error":
						tally.declined++
						t.Errorf("DECLINED %s\n  musql: %s", stmts[i], mb)
					default:
						tally.wrong++
						t.Errorf("WRONG %s\n  cgo:   %s\n  musql: %s", stmts[i], cb, mb)
					}
				}
				t.Logf("%s: same=%d declined=%d wrong=%d", name, tally.same, tally.declined, tally.wrong)
				total.same += tally.same
				total.declined += tally.declined
				total.wrong += tally.wrong
			})
		}
	}
	msg := fmt.Sprintf("expression index order matrix: same=%d declined=%d wrong=%d", total.same, total.declined, total.wrong)
	t.Log(msg)
	fmt.Fprintln(os.Stderr, msg)
}
