package engine

import (
	"path/filepath"
	"testing"
)

// TestLogRowsCountedNotRead: how many rows a table holds, with rows in the
// log, is known from the log's size. count(*) asks for it, and so does every
// seek of a WITHOUT ROWID table by a column with no whole index, which counts
// as read the rows it left out: testing each row of the log for that made a
// statement of two keys cost as much as the log is long.
func TestLogRowsCountedNotRead(t *testing.T) {
	compactionOffForTest = true
	defer func() { compactionOffForTest = false }()
	path := filepath.Join(t.TempDir(), "w.musq")
	buildDB(t, path,
		`CREATE TABLE d(id INTEGER PRIMARY KEY, kind TEXT)`,
		`CREATE TABLE w(a INT, b INT, src INT, v INT, PRIMARY KEY(a, b)) WITHOUT ROWID`,
		`CREATE INDEX ws ON w(src, b) WHERE src IS NOT NULL`,
		`CREATE VIEW wd AS SELECT w.a, w.b, w.src, d.kind FROM w JOIN d ON d.id = w.a`,
		`WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM c WHERE i < 2999)
		 INSERT INTO w SELECT i / 5, i % 5, nullif(i % 300, 0), i FROM c`,
		`INSERT INTO d SELECT DISTINCT a, 'k' || (a % 3) FROM w`)
	// Rows changed, removed, removed and put again, and new.
	execDB(t, path, `VACUUM`)
	execDB(t, path, `UPDATE w SET v = -v WHERE a >= 200`, `DELETE FROM w WHERE a BETWEEN 10 AND 19`,
		`DELETE FROM w WHERE a = 30`, `INSERT INTO w VALUES(30, 0, 7, 1), (30, 1, NULL, 1)`,
		`INSERT INTO w VALUES(9000, 0, 7, 1)`)
	const total = 3000 - 50 - 3 + 1
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, tc := range []struct {
		q          string
		rows, read int64
	}{
		// Of the 22 rows found, the LIMIT leaves 9 unread.
		{`SELECT a, b FROM w WHERE src IN (7, 8)`, 22, total},
		{`SELECT a, b FROM w WHERE src IN (7, 8, 7, NULL) ORDER BY src, b DESC LIMIT 3`, 3, total - 9},
		{`SELECT a, b, kind FROM wd WHERE src IN (7, 8)`, 21, total + 21},
		{`SELECT count(*) FROM w`, 1, 2},
	} {
		rc := &RowCounter{}
		p.SetRowCounter(rc)
		tested := segDeltaRowsTested.Load()
		_, rows, err := p.Query(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if n := segDeltaRowsTested.Load() - tested; n != 0 {
			t.Errorf("%s: %d rows of the log tested to count them", tc.q, n)
		}
		if int64(len(rows)) != tc.rows || rc.Read != tc.read {
			t.Errorf("%s: %d rows, %d read, want %d and %d", tc.q, len(rows), rc.Read, tc.rows, tc.read)
		}
	}
	if _, rows, err := p.Query(`SELECT count(*) FROM w`); err != nil || rows[0][0].I != total {
		t.Errorf("count(*) = %v (%v), want %d", rows, err, total)
	}
}
