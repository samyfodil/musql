package engine

import (
	"path/filepath"
	"testing"
	"time"
)

// TestForeignKeyCheckDoesNotCompareEachChildWithEachParent: 100,000 children of
// 100,000 parents take a fraction of a second. Compared one by one they are
// 5,000,000,000 pairs, a minute or more.
func TestForeignKeyCheckDoesNotCompareEachChildWithEachParent(t *testing.T) {
	db, err := Create(filepath.Join(t.TempDir(), "k.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.Discard() }()
	const each = `WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 100000) `
	for _, s := range []string{`CREATE TABLE parent(k INTEGER PRIMARY KEY)`, `CREATE TABLE child(k INT REFERENCES parent)`,
		each + `INSERT INTO parent SELECT i FROM c`, each + `INSERT INTO child SELECT i FROM c`} {
		if err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	start := time.Now()
	if err := db.Exec(`PRAGMA foreign_key_check`); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("the check took %v", d)
	}
}
