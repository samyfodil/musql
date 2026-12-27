package engine

import (
	"path/filepath"
	"testing"
)

// A converted file holds a REAL column's integral values as integers, as C's
// records do, and a generated column reads them as REALs. An UPDATE and an
// ADD COLUMN compute the VIRTUAL cells the columnar paths then answer from:
// computed over the integer, r / 2 was 1 for r = 3, not 1.5.
func TestGeneratedReadsStoredIntegerAsReal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.musq")
	b, err := NewBuilder(path)
	if err != nil {
		t.Fatal(err)
	}
	bt, err := b.Table("k", `CREATE TABLE k(id INTEGER PRIMARY KEY, w INT, r REAL, rv AS (r / 2) VIRTUAL)`, 1)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 300; i++ {
		if err := bt.Add(i, []Value{{Typ: Null}, {Typ: Int, I: i}, {Typ: Int, I: i}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	wantGenRows(t, path, `SELECT sum(rv) FROM k`, "22575")
	execDB(t, path, `UPDATE k SET w = w + 1`)
	execDB(t, path, `VACUUM`)
	wantGenRows(t, path, `SELECT sum(rv) FROM k`, "22575")
	wantGenRows(t, path, `SELECT id, rv FROM k ORDER BY rv DESC LIMIT 2`, "300,150;299,149.5")
	wantGenRows(t, path, `SELECT id, r, typeof(r) FROM k WHERE id = 3`, "3,3,real")
	execDB(t, path, `ALTER TABLE k ADD COLUMN h AS (r / 8) VIRTUAL`)
	wantGenRows(t, path, `SELECT sum(h) FROM k`, "5643.75")
	wantGenRows(t, path, `SELECT id, h FROM k ORDER BY h DESC LIMIT 2`, "300,37.5;299,37.375")
}
