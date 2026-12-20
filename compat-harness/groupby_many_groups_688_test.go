package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/samyfodil/musql/driver"
)

// openGroup688 builds t(a, x, y) on one engine: n rows whose x takes about
// 120,000 values, more than the bulk walk's dense arrays hold, and y both
// signs.
func openGroup688(tb testing.TB, drv string, n int) *sql.DB {
	tb.Helper()
	db, err := sql.Open(drv, filepath.Join(tb.TempDir(), "g.db"))
	if err != nil {
		tb.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	tb.Cleanup(func() { db.Close() })
	if _, err := db.Exec("CREATE TABLE t(a INTEGER PRIMARY KEY, x INTEGER, y INTEGER)"); err != nil {
		tb.Fatal(err)
	}
	if err := bulkInsert(db, "INSERT INTO t VALUES(?,?,?)", n, func(a int) []any {
		return []any{a, (a * 7919) % 120007, a%1000 - 500}
	}); err != nil {
		tb.Fatal(err)
	}
	if _, err := db.Exec("VACUUM"); err != nil {
		tb.Fatal(err)
	}
	return db
}

// TestGroupByManyGroups688 compares, row for row and in order, GROUP BYs with
// more groups than the dense arrays hold against C SQLite (#688): the groups
// alone, counted through a subquery, their aggregates, a HAVING, a descending
// ORDER BY, a LIMIT, computed and negated keys, the rowid as the key, and a
// DISTINCT beside them; then again with rows in the delta log.
func TestGroupByManyGroups688(t *testing.T) {
	const n = 150_000
	queries := []string{
		"SELECT count(x) FROM (SELECT x FROM t GROUP BY x)",
		"SELECT x FROM t GROUP BY x",
		"SELECT x, count(*), sum(y), min(y), max(y) FROM t GROUP BY x",
		"SELECT x, count(*), total(y), avg(y) FROM t GROUP BY x HAVING count(*) > 1",
		"SELECT x, count(*) FROM t GROUP BY x ORDER BY x DESC",
		"SELECT x, count(*) FROM t GROUP BY x LIMIT 5 OFFSET 100000",
		"SELECT x % 90001 k, count(*), sum(y) FROM t GROUP BY k",
		"SELECT -x k, count(*), sum(y) FROM t GROUP BY k",
		"SELECT a, count(*), sum(x) FROM t GROUP BY a",
		"SELECT count(*), sum(c) FROM (SELECT x, count(*) c FROM t GROUP BY x)",
		"SELECT count(*) FROM (SELECT DISTINCT x FROM t)",
	}
	mu := openGroup688(t, driver.DriverName, n)
	c := openGroup688(t, "sqlite3", n)
	check := func(stage string) {
		t.Helper()
		for _, q := range queries {
			want, werr := queryRows634(c, q)
			got, gerr := queryRows634(mu, q)
			if werr != nil || gerr != nil {
				t.Fatalf("%s %q: musql err %v, C err %v", stage, q, gerr, werr)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s %q: musql %d rows, C %d rows; first difference %s", stage, q, len(got), len(want), firstDiff634(got, want))
			}
		}
	}
	check("built")
	for _, db := range []*sql.DB{mu, c} {
		if _, err := db.Exec(fmt.Sprintf("INSERT INTO t VALUES(%d, 7, 1), (%d, 120006, -2), (%d, 99999999, 3)", n+1, n+2, n+3)); err != nil {
			t.Fatal(err)
		}
	}
	check("delta")
}
