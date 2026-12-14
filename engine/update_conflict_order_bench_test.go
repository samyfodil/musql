package engine

import (
	"path/filepath"
	"testing"
)

// BenchmarkUpdateConflictOrder is an UPDATE whose UNIQUE collisions IGNORE or
// FAIL, which visits rows in C's one-pass plan order, against a plain UPDATE,
// over each shape of plan: an equality seek, an IN list, a range and a scan.
// Each iteration runs inside one transaction, so a commit does not drown it.
func BenchmarkUpdateConflictOrder(b *testing.B) {
	for _, bc := range []struct {
		name, sql string
	}{
		{"ignore-eq", `UPDATE OR IGNORE t SET u = k WHERE k = 3`},
		{"ignore-in", `UPDATE OR IGNORE t SET u = k WHERE k IN (3, 5)`},
		{"ignore-range", `UPDATE OR IGNORE t SET u = k WHERE k BETWEEN 3 AND 4`},
		{"ignore-scan", `UPDATE OR IGNORE t SET u = k WHERE v >= 0`},
		{"plain-eq", `UPDATE t SET v = v + 1 WHERE k = 3`},
		{"fail-eq", `UPDATE OR FAIL t SET u = u + 0 WHERE k = 3`},
	} {
		b.Run(bc.name, func(b *testing.B) {
			db, err := Create(filepath.Join(b.TempDir(), "b.musq"))
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			for _, s := range []string{
				`CREATE TABLE t(id INTEGER PRIMARY KEY, k INTEGER, u INTEGER, v INTEGER)`,
				`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 20000) INSERT INTO t SELECT i, i % 10, i * 10 + 100, i FROM c`,
				`CREATE INDEX tk ON t(k)`,
				`CREATE UNIQUE INDEX tu ON t(u)`,
				`BEGIN`,
			} {
				if err := db.Exec(s); err != nil {
					b.Fatal(err)
				}
			}
			if err := db.Exec(bc.sql); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := db.Exec(bc.sql); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if err := db.Exec(`ROLLBACK`); err != nil {
				b.Fatal(err)
			}
		})
	}
}
