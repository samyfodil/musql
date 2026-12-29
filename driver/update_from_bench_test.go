package driver

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// UPDATE ... FROM over a table, a subquery C materializes, and a join, each
// matching every target row twice.
func benchUpdateFrom(b *testing.B, update string) {
	db, err := sql.Open("sqlite", filepath.Join(b.TempDir(), "u.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER, b TEXT)",
		"CREATE TABLE s(k INTEGER, x INTEGER, y TEXT)",
		"CREATE TABLE w(k INTEGER, z TEXT)",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<200) INSERT INTO t SELECT i, 0, '' FROM n",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<400) INSERT INTO s SELECT (i+1)/2, i, 'y'||i FROM n",
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<200) INSERT INTO w SELECT i, 'z'||i FROM n",
	} {
		if _, err := db.Exec(q); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := db.Exec(update); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkUpdateFromTable(b *testing.B) {
	benchUpdateFrom(b, "UPDATE t SET a=s.x, b=s.y FROM s WHERE t.id=s.k")
}

func BenchmarkUpdateFromLimit(b *testing.B) {
	benchUpdateFrom(b, "UPDATE t SET a=s.x, b=s.y FROM (SELECT * FROM s LIMIT 300) AS s WHERE t.id=s.k")
}

func BenchmarkUpdateFromJoin(b *testing.B) {
	benchUpdateFrom(b, "UPDATE t SET a=s.x, b=w.z FROM s JOIN w ON w.k=s.k WHERE t.id=s.k")
}

func BenchmarkUpdatePlain(b *testing.B) {
	benchUpdateFrom(b, "UPDATE t SET a=a+1 WHERE id%3=0")
}
