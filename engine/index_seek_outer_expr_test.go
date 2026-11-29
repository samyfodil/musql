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
		"INSERT INTO u VALUES(3, 7), (4, 8)",
		"CREATE TABLE v(id INTEGER PRIMARY KEY, n INT)",
		"INSERT INTO v VALUES(3, 7), (4, 8)",
		"CREATE TABLE t2(id INTEGER PRIMARY KEY, z)",
		"CREATE INDEX t2z ON t2(z)",
		"INSERT INTO t2 SELECT value, value % 50 FROM generate_series(1, 20000)",
		"INSERT INTO t2 VALUES(30000, '7')",
		"CREATE TABLE u2(id INTEGER PRIMARY KEY, w)",
		"INSERT INTO u2 VALUES(1, '7'), (2, '8'), (3, 7)")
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
		// The comparison converts neither side, so the INTEGER probe matches
		// no TEXT the index holds, nor a TEXT probe an INTEGER: only the rows
		// of another class are tested.
		{"SELECT (SELECT max(t.id) FROM t WHERE t.s = u.w) FROM u", true},
		{"SELECT (SELECT max(t2.id) FROM t2 WHERE t2.z = u2.w) FROM u2", true},
		{"SELECT (SELECT count(*) FROM t2 WHERE u2.w = t2.z) FROM u2", true},
		// A NUMERIC comparison makes '7' the INTEGER 7: the scan answers.
		{"SELECT (SELECT max(t.id) FROM t WHERE t.s = v.n) FROM v", false},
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
