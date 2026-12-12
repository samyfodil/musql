package compat

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/samyfodil/musql/driver"
)

// BenchmarkMixedIndex times reads over an indexed INTEGER column that also
// holds a few TEXT values, on musql and on C SQLite over the same 200,000 rows:
//
//	go test -tags sqlite_math_functions -run '^$' -bench BenchmarkMixedIndex ./
func BenchmarkMixedIndex(b *testing.B) {
	const n = 200_000
	queries := []struct{ name, sql string }{
		{"sum_range", "SELECT sum(b) FROM t WHERE b > 4990"},
		{"sum", "SELECT sum(b) FROM t"},
		{"count_range", "SELECT count(*) FROM t WHERE b > 4990"},
		{"rows_range", "SELECT a, b FROM t WHERE b > 4990"},
		{"distinct_order", "SELECT DISTINCT k, b FROM t ORDER BY b"},
		{"order", "SELECT k, b FROM t ORDER BY b"},
		{"not_null", "SELECT count(*) FROM t WHERE c IS NOT NULL"},
		{"not_null_sum", "SELECT sum(a) FROM t WHERE c IS NOT NULL"},
		{"not_null_rows", "SELECT a FROM t WHERE c IS NOT NULL"},
		{"u_distinct_order", "SELECT DISTINCT k, b FROM u ORDER BY b"},
		{"u_order", "SELECT k, b FROM u ORDER BY b"},
	}
	for _, eng := range []struct{ name, driver string }{{"musql", driver.DriverName}, {"c", "sqlite3"}} {
		db, err := sql.Open(eng.driver, filepath.Join(b.TempDir(), "mixed.db"))
		if err != nil {
			b.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		for _, q := range []string{
			"CREATE TABLE t(a INTEGER, b INTEGER, k INTEGER, c INTEGER)",
			"CREATE INDEX tb ON t(b)",
			"CREATE INDEX tc ON t(c)",
			"CREATE TABLE u(k INTEGER, b INTEGER)",
		} {
			if _, err := db.Exec(q); err != nil {
				b.Fatal(err)
			}
		}
		if err := bulkInsert(db, "INSERT INTO t(a,b,k,c) VALUES(?,?,?,?)", n, func(i int) []any {
			var c any
			if i%10 != 0 {
				c = (i * 104729) % 100000
			}
			return []any{i, (i * 7919) % 5000, i % 100, c}
		}); err != nil {
			b.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO t(a,b,k,c) SELECT a+1000000, 'x'||a, k, c FROM t WHERE a <= 50"); err != nil {
			b.Fatal(err)
		}
		if err := bulkInsert(db, "INSERT INTO u(k,b) VALUES(?,?)", n, func(i int) []any {
			return []any{i % 100, (i * 7919) % 5000}
		}); err != nil {
			b.Fatal(err)
		}
		for _, q := range queries {
			b.Run(q.name+"/"+eng.name, func(b *testing.B) {
				for b.Loop() {
					if err := runOne(db, q.sql); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
		db.Close()
	}
}
