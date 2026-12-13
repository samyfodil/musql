package compat

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/samyfodil/musql/driver"
)

// BenchmarkMixedIndex times reads over an indexed INTEGER column that also
// holds a few TEXT values, and over one that holds only INTEGERs, on musql and
// on C SQLite over the same 200,000 rows:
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
		{"u_order_multi", "SELECT k, b FROM u ORDER BY k DESC, b"},
		{"u_order_text", "SELECT k, b FROM u ORDER BY 'x' || b"},
		{"u_order_limit", "SELECT k, b FROM u ORDER BY b LIMIT 10"},
		{"u_order_expr_limit", "SELECT k, b FROM u ORDER BY b + k LIMIT 10"},
		{"sum_a_range", "SELECT sum(a) FROM t WHERE b > 4990"},
		{"a_range", "SELECT a FROM t WHERE b > 4990"},
		{"order_range", "SELECT a, b FROM t WHERE b > 4990 ORDER BY b"},
		{"between_rows", "SELECT a FROM t WHERE b BETWEEN 100 AND 110"},
		{"wide_count", "SELECT count(*) FROM t WHERE b > 1000"},
		{"wide_sum", "SELECT sum(b) FROM t WHERE b > 1000"},
		{"wide_sum_a", "SELECT sum(a) FROM t WHERE b > 1000"},
		{"v_sum_range", "SELECT sum(b) FROM v WHERE b > 2490"},
		{"v_count_range", "SELECT count(*) FROM v WHERE b > 2490"},
		{"v_rows_range", "SELECT a FROM v WHERE b > 2490"},
		{"v_neg_rows", "SELECT a FROM v WHERE b < -2490"},
		{"v_not_null", "SELECT count(*) FROM v WHERE b IS NOT NULL"},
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
			"CREATE TABLE v(a INTEGER, b INTEGER)",
			"CREATE INDEX vb ON v(b)",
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
		if _, err := db.Exec("INSERT INTO v(a,b) SELECT k*1000+rowid, b-2500 FROM u"); err != nil {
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
