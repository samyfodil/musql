package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	_ "github.com/samyfodil/musql/driver"
)

// TestCompoundScalarSubqueryAffinity: a compound used as a value takes the
// affinity of its rightmost arm (sqlite3ExprAffinity, TK_SELECT), not the type
// a FROM item folds across its arms (#780). A scalar subquery's affinity can
// differ from the column it is compared with, so the comparison may convert
// the column's values ('05' = 5), which the segment kernels do not do.
func TestCompoundScalarSubqueryAffinity(t *testing.T) {
	setup := []string{
		`CREATE TABLE i(id INTEGER PRIMARY KEY, k INTEGER)`,
		`INSERT INTO i VALUES(1, 5)`,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, k TEXT)`,
		`INSERT INTO t VALUES(1,'5'),(2,'05'),(3,'5.0'),(4,'x')`,
		`CREATE TABLE b(id INTEGER PRIMARY KEY, y BLOB)`,
		`INSERT INTO b VALUES(1, 5)`,
		`CREATE TABLE r(id INTEGER PRIMARY KEY, v REAL)`,
		`INSERT INTO r VALUES(1, 5.0)`,
		`CREATE TABLE s(id INTEGER PRIMARY KEY, w TEXT)`,
		`INSERT INTO s VALUES(1, '5')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, k, v REAL, n INTEGER)`,
		`INSERT INTO u VALUES(1, 5, 5.0, 5), (2, '5', 5.5, 6), (3, 5.0, 4.0, 7)`,
		`CREATE TABLE big(id INTEGER PRIMARY KEY, k TEXT)`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<3000)
		 INSERT INTO big SELECT x, CASE x%4 WHEN 0 THEN '5' WHEN 1 THEN '05' WHEN 2 THEN '5.0' ELSE 'x' END FROM c`,
	}
	queries := []string{
		`SELECT count(*) FROM t WHERE t.k = (SELECT k FROM i UNION ALL SELECT 9)`,
		`SELECT count(*) FROM i, t WHERE t.k = (SELECT i.k UNION ALL SELECT 9)`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT k FROM i UNION SELECT 'q')`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT k FROM i EXCEPT SELECT 9)`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT k FROM i INTERSECT SELECT k FROM i)`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT 5 UNION ALL SELECT k FROM i)`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT k FROM i UNION ALL SELECT y FROM b)`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT k FROM i UNION ALL SELECT v FROM r)`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT y FROM b UNION ALL SELECT 9)`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT k FROM i UNION ALL VALUES(9),(10))`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT k FROM i UNION ALL SELECT 9 ORDER BY 1 LIMIT 1)`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT 1 UNION ALL SELECT k FROM i UNION ALL SELECT 9 LIMIT 1 OFFSET 1)`,
		`SELECT count(*) FROM t WHERE (SELECT k FROM i UNION ALL SELECT 9) = t.k`,
		`SELECT count(*) FROM t WHERE t.k = (VALUES(5),('x'))`,
		`SELECT count(*) FROM t WHERE t.k IN ((SELECT k FROM i UNION ALL SELECT 9), 7)`,
		`SELECT count(*) FROM t WHERE t.k BETWEEN (SELECT k FROM i UNION ALL SELECT 9) AND '5'`,
		`SELECT count(*) FROM big WHERE k = (SELECT k FROM i UNION ALL SELECT 9)`,
		`SELECT count(*) FROM big WHERE k = (SELECT 5 UNION ALL SELECT k FROM i)`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT k FROM i)`,
		`SELECT count(*) FROM t WHERE t.k > (SELECT k FROM i)`,
		`SELECT count(*) FROM t WHERE t.k = (SELECT k FROM i) AND id > 1`,
		`SELECT sum(id) FROM t WHERE t.k = (SELECT k FROM i)`,
		`SELECT count(*) FROM big WHERE k = (SELECT k FROM i)`,
		`SELECT count(*) FROM big WHERE k = (SELECT k FROM i) AND id < 2000`,
		`SELECT sum(id) FROM big WHERE k = (SELECT k FROM i)`,
		`SELECT count(*) FROM u WHERE k = (SELECT w FROM s)`,
		`SELECT count(*) FROM u WHERE k = (SELECT k FROM i)`,
		`SELECT count(*) FROM u WHERE v = (SELECT w FROM s)`,
		`SELECT count(*) FROM u WHERE n < (SELECT w || '9' FROM s)`,
		`SELECT count(*) FROM big b WHERE EXISTS(SELECT 1 FROM t WHERE t.id = b.id AND t.k = (SELECT k FROM i))`,
		`SELECT count(*) FROM big b, t WHERE t.id = b.id AND b.k = (SELECT k FROM i)`,
		`SELECT id, k = (SELECT k FROM i UNION ALL SELECT 9) FROM t ORDER BY id`,
		`SELECT (SELECT k FROM i UNION ALL SELECT 9) = '5'`,
		`SELECT (SELECT 9 UNION ALL SELECT k FROM i) = '9'`,
		`SELECT (SELECT k FROM i UNION ALL SELECT y FROM b) = '5'`,
		`SELECT CASE (SELECT k FROM i UNION ALL SELECT 9) WHEN '5' THEN 'hit' ELSE 'miss' END`,
	}
	got := map[string]string{}
	for _, drv := range []string{"sqlite", "sqlite3"} {
		dsn := ":memory:"
		if drv == "sqlite" {
			dsn = filepath.Join(t.TempDir(), "e.db")
		}
		db, err := sql.Open(drv, dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		for _, q := range setup {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %s: %v", drv, q, err)
			}
		}
		for _, q := range queries {
			_, rows, err := queryAll(db, q)
			ans := fmt.Sprint(rows)
			if err != nil {
				ans = "error: " + err.Error()
			}
			if drv == "sqlite" {
				got[q] = ans
			} else if got[q] != ans {
				t.Errorf("%s\n  musql: %s\n  C:     %s", q, got[q], ans)
			}
		}
		db.Close()
	}
}
