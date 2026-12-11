package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/samyfodil/musql/driver"
)

// BenchmarkOrIndex times one-table ORs C SQLite answers through its indexes,
// the IN and combined-range forms and the MULTI-INDEX OR, on musql and on C
// SQLite over the same 200,000 rows:
//
//	go test -tags sqlite_math_functions -run '^$' -bench BenchmarkOrIndex ./
func BenchmarkOrIndex(b *testing.B) {
	const n = 200_000
	queries := []struct{ name, sql string }{
		{"in", "SELECT a FROM t WHERE b = 2 OR b = 3"},
		{"range", "SELECT a FROM t WHERE b = 2 OR b > 4990"},
		{"multi", "SELECT a FROM t WHERE b = 2 OR c = 'c3'"},
		{"multi_range", "SELECT a FROM t WHERE c = 'c3' OR b > 4990"},
		{"multi_count", "SELECT count(*) FROM t WHERE b = 2 OR c = 'c3'"},
		{"multi_count3", "SELECT count(*) FROM t WHERE b = 2 OR c = 'c3' OR c = 'c7'"},
		{"multi_count_range", "SELECT count(*) FROM t WHERE c = 'c3' OR b > 4990"},
		{"multi_count_in", "SELECT count(*) FROM t WHERE b IN (2, 3) OR c = 'c3'"},
		{"multi_sum", "SELECT sum(a) FROM t WHERE b = 2 OR c = 'c3'"},
		{"multi_sum_expr", "SELECT sum(a + 1) FROM t WHERE b = 2 OR c = 'c3'"},
		{"multi_filter", "SELECT sum(a) FILTER (WHERE a > 3) FROM t WHERE b = 2 OR c = 'c3'"},
		{"multi_group_concat", "SELECT group_concat(a) FROM t WHERE b = 2 OR c = 'c3'"},
		{"multi_count_distinct", "SELECT count(DISTINCT b) FROM t WHERE b = 2 OR c = 'c3'"},
		{"multi_sum_distinct", "SELECT sum(DISTINCT a) FROM t WHERE b = 2 OR c = 'c3'"},
	}
	for _, eng := range []struct{ name, driver string }{{"musql", driver.DriverName}, {"c", "sqlite3"}} {
		db, err := sql.Open(eng.driver, filepath.Join(b.TempDir(), "or.db"))
		if err != nil {
			b.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		for _, q := range []string{
			"CREATE TABLE t(a INTEGER, b INTEGER, c TEXT)",
			"CREATE INDEX tb ON t(b)",
			"CREATE INDEX tc ON t(c)",
		} {
			if _, err := db.Exec(q); err != nil {
				b.Fatal(err)
			}
		}
		if err := bulkInsert(db, "INSERT INTO t(a,b,c) VALUES(?,?,?)", n, func(i int) []any {
			return []any{i, (i * 7919) % 5000, fmt.Sprintf("c%d", (i*104729)%1000)}
		}); err != nil {
			b.Fatal(err)
		}
		// TEXT values in the INTEGER column b, which sort after every number.
		if _, err := db.Exec("INSERT INTO t(a,b,c) SELECT a+1000000, 'x'||a, 'z' FROM t WHERE a <= 50"); err != nil {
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
