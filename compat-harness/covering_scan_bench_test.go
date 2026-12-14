package compat

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samyfodil/musql/driver"
)

// BenchmarkCoveringScan times a lone DISTINCT aggregate C SQLite answers by
// walking a covering index, on an index of INTEGERs (t.b), of TEXT (t.c) and
// of INTEGERs with TEXT among them (m.b), and count() over them, over a range
// of t.c and over the unindexed u.d of every class and NULL among them, on
// musql and on C SQLite over the same 200,000 rows each, and logs the size of
// musql's file and how long its VACUUM took:
//
//	go test -tags sqlite_math_functions -run '^$' -bench BenchmarkCoveringScan ./
func BenchmarkCoveringScan(b *testing.B) {
	const n = 200_000
	queries := []struct{ name, sql string }{
		{"int", "SELECT count(DISTINCT b) FROM t"},
		{"text", "SELECT count(DISTINCT c) FROM t"},
		{"mixed", "SELECT count(DISTINCT b) FROM m"},
		{"sum_text", "SELECT sum(DISTINCT c) FROM t"},
		{"avg_mixed", "SELECT avg(DISTINCT b) FROM m"},
		{"text_order", "SELECT c FROM t ORDER BY c LIMIT 10 OFFSET 100000"},
		{"nocase", "SELECT count(DISTINCT c COLLATE NOCASE) FROM t"},
		{"count_star", "SELECT count(*) FROM t"},
		{"count_int", "SELECT count(b) FROM t"},
		{"count_text", "SELECT count(c) FROM t"},
		{"count_text_gt", "SELECT count(c) FROM t WHERE c > 'c5'"},
		{"count_mixed", "SELECT count(d) FROM u"},
	}
	for _, eng := range []struct{ name, driver string }{{"musql", driver.DriverName}, {"c", "sqlite3"}} {
		path := filepath.Join(b.TempDir(), "cover.db")
		db, err := sql.Open(eng.driver, path)
		if err != nil {
			b.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		for _, q := range []string{
			"CREATE TABLE t(a INTEGER, b INTEGER, c TEXT)",
			"CREATE INDEX tb ON t(b)",
			"CREATE INDEX tc ON t(c)",
			"CREATE TABLE m(a INTEGER, b INTEGER)",
			"CREATE INDEX mb ON m(b)",
			"CREATE TABLE u(a INTEGER, d)",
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
		if err := bulkInsert(db, "INSERT INTO m(a,b) VALUES(?,?)", n, func(i int) []any {
			if i%50 == 0 {
				return []any{i, fmt.Sprintf("x%d", i%977)}
			}
			return []any{i, (i * 7919) % 5000}
		}); err != nil {
			b.Fatal(err)
		}
		if err := bulkInsert(db, "INSERT INTO u(a,d) VALUES(?,?)", n, func(i int) []any {
			switch i % 5 {
			case 0:
				return []any{i, nil}
			case 1:
				return []any{i, fmt.Sprintf("d%d", i%311)}
			case 2:
				return []any{i, float64(i) + 0.5}
			}
			return []any{i, i}
		}); err != nil {
			b.Fatal(err)
		}
		start := time.Now()
		if _, err := db.Exec("VACUUM"); err != nil {
			b.Fatal(err)
		}
		took := time.Since(start)
		if st, err := os.Stat(path); err == nil {
			fmt.Printf("%s: VACUUM %v, file %d bytes\n", eng.name, took, st.Size())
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
