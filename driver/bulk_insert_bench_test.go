package driver

import "testing"

// BenchmarkBulkInsertFK seeds 4000 items (16000 rows) with FKs enforced.
func BenchmarkBulkInsertFK(b *testing.B) {
	for i := 0; i < b.N; i++ {
		bulkInsert(b, 4000, true, true)
	}
}
