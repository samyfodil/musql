package engine

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestIndexSeekOfOuterExpression: a correlated equality whose outer side is an
// expression over the enclosing row seeks the index, as a bare column does,
// and answers what the scan answers (#425).
func TestIndexSeekOfOuterExpression(t *testing.T) {
	old := vmJITEnabled
	vmJITEnabled = false
	defer func() { vmJITEnabled = old }()
	path := filepath.Join(t.TempDir(), "o.musq")
	buildDB(t, path,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, k INT, s TEXT)",
		"CREATE INDEX ts ON t(s)",
		"CREATE TABLE u(id INTEGER PRIMARY KEY, w)",
		"INSERT INTO t SELECT value, value % 50, 's' || (value % 50) FROM generate_series(1, 20000)",
		"INSERT INTO t VALUES(30000, 1, '7')",
		"INSERT INTO u VALUES(3, 7), (4, 8)")
	execDB(t, path, "VACUUM")
	// A pager of its own per run: its plan cache would hand the second run
	// the first one's program.
	run := func(q string, seek bool) (string, int64) {
		indexSeeksOffForTest = !seek
		defer func() { indexSeeksOffForTest = false }()
		p, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		var rc RowCounter
		p.SetRowCounter(&rc)
		_, rows, err := p.QueryArgs(q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return fmt.Sprint(typedRows(rows)), rc.Read
	}
	for _, c := range []struct {
		q    string
		seek bool
	}{
		{"SELECT (SELECT max(t.id) FROM t WHERE t.s = CAST(u.w AS TEXT)) FROM u", true},
		{"SELECT (SELECT max(t.id) FROM t WHERE t.s = u.w || '') FROM u", true},
		{"SELECT (SELECT max(t.id) FROM t WHERE t.s = 's' || u.w) FROM u", true},
		{"SELECT (SELECT max(t.id) FROM t WHERE 's' || (u.w + 0) = t.s) FROM u", true},
		{"SELECT (SELECT count(*) FROM t WHERE t.s = 's' || (u.w * 2 - u.id)) FROM u", true},
		// A NOCASE key compares under NOCASE, which the BINARY index cannot
		// serve: the scan answers.
		{"SELECT (SELECT max(t.id) FROM t WHERE t.s = 'S' || u.w COLLATE NOCASE) FROM u", false},
		// abs() can raise: not a key evaluated ahead of the scan.
		{"SELECT (SELECT max(t.id) FROM t WHERE t.s = 's' || abs(u.w)) FROM u", false},
	} {
		want, _ := run(c.q, false)
		got, n := run(c.q, true)
		if got != want {
			t.Errorf("%s:\n seek %s\n scan %s", c.q, got, want)
		}
		if seeked := n < 2000; seeked != c.seek {
			t.Errorf("%s: %d rows read, seek %v, want %v", c.q, n, seeked, c.seek)
		}
	}
}
