package engine

import (
	"path/filepath"
	"testing"
)

// TestUpdateAsksOnlyUniqueIndexesItChanges: a write that leaves a UNIQUE key as
// it was does not build the store's conflict index, which reads the whole table;
// one that changes a key does, and is refused where another row has it.
func TestUpdateAsksOnlyUniqueIndexesItChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "u.musq")
	buildDB(t, path,
		`CREATE TABLE w(a INT, b INT, u INT UNIQUE, q INT, PRIMARY KEY(a, b)) WITHOUT ROWID`,
		`INSERT INTO w VALUES(1, 1, 11, 0), (1, 2, 12, 0), (2, 1, 21, 0)`,
		`CREATE TABLE r(id TEXT PRIMARY KEY, p TEXT REFERENCES r(id) ON UPDATE CASCADE, q INT)`,
		`INSERT INTO r VALUES('a', NULL, 0), ('b', 'a', 0)`)
	for _, c := range []struct {
		table, sql string
		built      int // conflict indexes the statement builds
		err        string
	}{
		{"w", `UPDATE w SET q = q + 1 WHERE a = 1 AND b = 2`, 0, ""},
		{"w", `UPDATE w SET q = 5`, 0, ""},
		{"w", `UPDATE w SET u = u, b = b, q = 6 WHERE a = 1`, 0, ""},
		{"w", `UPDATE w SET u = 13 WHERE a = 1 AND b = 2`, 1, ""},
		{"w", `UPDATE w SET u = 21 WHERE a = 1 AND b = 2`, 1, "engine: UPDATE w: UNIQUE constraint failed: w.u"},
		{"w", `UPDATE w SET b = 1 WHERE a = 1 AND b = 2`, 1, "engine: UPDATE w: UNIQUE constraint failed: w.a, w.b"},
		{"r", `UPDATE r SET q = q + 1 WHERE id = 'a'`, 0, ""},
		{"r", `UPDATE r SET rowid = rowid + 10, q = 2 WHERE id = 'a'`, 0, ""},
		{"r", `UPDATE r SET id = 'b' WHERE id = 'a'`, 1, "engine: UPDATE r: UNIQUE constraint failed: r.id"},
	} {
		db, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = db.ExecReturningArgs(c.sql, nil)
		got := ""
		if err != nil {
			got = err.Error()
		}
		built := len(db.tableNamed(c.table).rows.uqIdx)
		db.Discard()
		if got != c.err || built != c.built {
			t.Errorf("%s: error %q, %d conflict indexes built; want %q, %d", c.sql, got, built, c.err, c.built)
		}
	}
}
