package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/samyfodil/musql/driver"
)

// openGroup634 builds #634's table on one engine: t(a, sec, k, b) with n rows
// over 63,000 sec values, indexed on sec and on (sec, k), then ANALYZEd. typed
// declares the columns INTEGER and creates the indexes after the rows, as the
// issue's measurement does; otherwise the columns have no type and the indexes
// are there first.
func openGroup634(tb testing.TB, drv string, n int, typed bool) *sql.DB {
	tb.Helper()
	db, err := sql.Open(drv, filepath.Join(tb.TempDir(), "g.db"))
	if err != nil {
		tb.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	tb.Cleanup(func() { db.Close() })
	exec := func(qs ...string) {
		for _, q := range qs {
			if _, err := db.Exec(q); err != nil {
				tb.Fatal(err)
			}
		}
	}
	indexes := []string{"CREATE INDEX t_sec ON t(sec)", "CREATE INDEX t_sec_k ON t(sec, k)"}
	if typed {
		exec("CREATE TABLE t(a INTEGER PRIMARY KEY, sec INTEGER, k INTEGER, b INTEGER)")
	} else {
		exec("CREATE TABLE t(a INTEGER PRIMARY KEY, sec, k, b)")
		exec(indexes...)
	}
	if err := bulkInsert(db, "INSERT INTO t VALUES(?,?,?,?)", n, func(a int) []any {
		return []any{a, (a * 7919) % 63000, a % 50, (a * 7919) % 200000}
	}); err != nil {
		tb.Fatal(err)
	}
	if typed {
		exec(indexes...)
	}
	exec("ANALYZE")
	return db
}

func queryRows634(db *sql.DB, q string) ([][]any, error) {
	rows, err := db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out [][]any
	for rows.Next() {
		row := make([]any, len(cols))
		scan := make([]any, len(cols))
		for i := range row {
			scan[i] = &row[i]
		}
		if err := rows.Scan(scan...); err != nil {
			return nil, err
		}
		for i, v := range row {
			if b, ok := v.([]byte); ok {
				row[i] = string(b)
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// TestGroupByIndex634 compares, row for row and in order, GROUP BYs over an
// indexed column of 100k and 200k rows against C SQLite: the plain count, other
// aggregates, HAVING, a descending ORDER BY, a WHERE on the key, a TEXT key, NULL
// keys, and rows in the delta log.
func TestGroupByIndex634(t *testing.T) {
	if testing.Short() {
		t.Skip("builds 200k-row tables")
	}
	queries := []string{
		"SELECT sec, count(*) FROM t GROUP BY sec",
		"SELECT sec, count(*), sum(b), min(k), max(b) FROM t GROUP BY sec",
		"SELECT sec, count(*), avg(b) FROM t GROUP BY sec HAVING count(*) > 3",
		"SELECT sec, count(*) FROM t GROUP BY sec ORDER BY sec DESC",
		"SELECT sec, count(*) FROM t WHERE sec BETWEEN 1000 AND 20000 GROUP BY sec",
		"SELECT sec, count(*) FROM t WHERE sec > 62000 GROUP BY sec",
		"SELECT sec, k, count(*) FROM t GROUP BY sec, k",
		"SELECT count(*) FROM t GROUP BY sec",
		"SELECT sec, count(k) FROM t GROUP BY sec",
		"SELECT k, count(*) FROM t GROUP BY k",
		"SELECT (b % 7) || 'x', count(*), sum(k) FROM t GROUP BY 1",
		"SELECT k, sum(b) FROM t GROUP BY k",
	}
	for _, run := range []struct {
		n     int
		typed bool
	}{{100_000, true}, {200_000, true}, {200_000, false}} {
		n := run.n
		mu := openGroup634(t, driver.DriverName, n, run.typed)
		c := openGroup634(t, "sqlite3", n, run.typed)
		check := func(stage string) {
			t.Helper()
			stage = fmt.Sprintf("typed=%v %s", run.typed, stage)
			for _, q := range queries {
				want, werr := queryRows634(c, q)
				got, gerr := queryRows634(mu, q)
				if (werr != nil) != (gerr != nil) {
					t.Fatalf("%d %s %q: musql err %v, C err %v", n, stage, q, gerr, werr)
				}
				// C hands out the groups before the one that overflows; musql
				// sums them all first. The statement fails on both.
				if werr != nil {
					continue
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%d %s %q: musql %d rows, C %d rows; first difference %s", n, stage, q, len(got), len(want), firstDiff634(got, want))
				}
			}
		}
		check("built")
		exec := func(qs ...string) {
			for _, q := range qs {
				for _, db := range []*sql.DB{mu, c} {
					if _, err := db.Exec(q); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		exec(fmt.Sprintf("INSERT INTO t VALUES(%d, 5, 1, 1), (%d, 62999, 2, 2)", n+1, n+2))
		check("inserted")
		exec(fmt.Sprintf("INSERT INTO t VALUES(%d, 70000, 2, 2), (%d, NULL, 3, 3), (%d, NULL, 4, 4)", n+3, n+4, n+5),
			"UPDATE t SET sec = sec + 1 WHERE a % 1000 = 7",
			"DELETE FROM t WHERE a % 997 = 3")
		check("delta")
		exec("UPDATE t SET sec = 'x' || (sec % 500) WHERE a % 3 = 0",
			"UPDATE t SET sec = (sec % 700) + 0.5 WHERE a % 11 = 0")
		check("mixed")
		exec("UPDATE t SET b = 9223372036854775000 WHERE a % 50000 = 1")
		check("overflow")
	}
}

func firstDiff634(got, want [][]any) string {
	for i := range min(len(got), len(want)) {
		if !reflect.DeepEqual(got[i], want[i]) {
			return fmt.Sprintf("row %d: musql %v, C %v", i, got[i], want[i])
		}
	}
	return "in length"
}

// BenchmarkGroupByIndex634 times #634's GROUP BY over an indexed column at 100k
// and 200k rows; each engine builds its table inside its own sub-benchmark, so
// "-bench 'GroupByIndex634/.*/musql'" profiles musql alone:
//
//	go test -tags sqlite_math_functions -run '^$' -bench BenchmarkGroupByIndex634 ./
func BenchmarkGroupByIndex634(b *testing.B) {
	for _, n := range []int{100_000, 200_000} {
		for _, eng := range []struct{ name, driver string }{{"musql", driver.DriverName}, {"c", "sqlite3"}} {
			b.Run(fmt.Sprintf("%dk/%s", n/1000, eng.name), func(b *testing.B) {
				db := openGroup634(b, eng.driver, n, true)
				for b.Loop() {
					if err := runOne(db, "SELECT sec, count(*) FROM t GROUP BY sec"); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
