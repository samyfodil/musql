package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestRowsTheEngineWritesBesideAStatementsOwnAreKept: a commit in which both a
// statement and the engine itself wrote a table -- sqlite_sequence at the end of
// an INSERT, sqlite_stat1 by ANALYZE, a virtual table's shadow tables -- keeps
// the rows of both. Only the statement's are in the change log.
func TestRowsTheEngineWritesBesideAStatementsOwnAreKept(t *testing.T) {
	seq := []string{"CREATE TABLE t(a INTEGER PRIMARY KEY AUTOINCREMENT, b)", "INSERT INTO t(b) VALUES('w')"}
	fts := []string{"CREATE VIRTUAL TABLE f USING fts5(x)", "INSERT INTO f VALUES('one two')"}
	for _, c := range []struct {
		name  string
		setup []string
		txn   []string
		query string
	}{
		{"a trigger deletes the sequence", append(seq[:2:2], "CREATE TRIGGER r AFTER INSERT ON t BEGIN DELETE FROM sqlite_sequence; END"),
			[]string{"INSERT INTO t(b) VALUES('x'), ('y')"}, "SELECT rowid, name, seq FROM sqlite_sequence"},
		{"the sequence set, then an insert", seq,
			[]string{"UPDATE sqlite_sequence SET seq = 100", "INSERT INTO t(b) VALUES('x')"}, "SELECT rowid, name, seq FROM sqlite_sequence"},
		{"ANALYZE, then its table changed", append(seq[:2:2], "CREATE TABLE u(a, b)", "CREATE INDEX ua ON u(a)", "CREATE INDEX ub ON u(b)", "INSERT INTO u VALUES(1, 2), (3, 2)", "ANALYZE", "INSERT INTO u VALUES(4, 2), (5, 2)"),
			[]string{"ANALYZE", "UPDATE sqlite_stat1 SET stat = '9 9' WHERE idx = 'ua'"}, "SELECT tbl, idx, stat FROM sqlite_stat1 ORDER BY 1, 2"},
		{"an fts5 insert, then its content changed", fts,
			[]string{"INSERT INTO f VALUES('three')", "UPDATE f_content SET c0 = 'uno' WHERE id = 1"}, "SELECT id, c0 FROM f_content"},
		{"an fts5 insert, then its index written", fts,
			[]string{"INSERT INTO f VALUES('three')", "UPDATE f_config SET v = v"}, "SELECT rowid FROM f('three')"},
		{"an fts3 insert, then its content and its segments' list written", []string{"CREATE VIRTUAL TABLE f USING fts3(x)", "INSERT INTO f VALUES('one two')"},
			[]string{"INSERT INTO f VALUES('three')", "UPDATE f_content SET c0x = c0x WHERE docid = 1", "UPDATE f_segdir SET level = level WHERE idx = 0"}, "SELECT rowid, x FROM f WHERE f MATCH 'three'"},
		{"an rtree insert, then its rows written", []string{"CREATE VIRTUAL TABLE r USING rtree(id, a, b)", "INSERT INTO r VALUES(1, 0, 1)"},
			[]string{"INSERT INTO r VALUES(2, 5, 6)", "UPDATE r_rowid SET nodeno = nodeno WHERE rowid = 1", "UPDATE r_node SET data = data"}, "SELECT id, a, b FROM r"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "a.musq")
			buildDB(t, path)
			n, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range c.setup {
				if err := n.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			if _, err := n.Commit(); err != nil {
				t.Fatal(err)
			}
			read := func() string {
				_, rows, err := n.Query(c.query, nil)
				return fmt.Sprint(rows, err)
			}
			for _, q := range c.txn {
				if err := n.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			want := read()
			if _, err := n.Commit(); err != nil {
				t.Fatal(err)
			}
			if got := read(); got != want {
				t.Errorf("after the commit:\n got %s\nwant %s", got, want)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			if n, err = OpenWrite(path); err != nil {
				t.Fatal(err)
			}
			defer n.Close()
			if got := read(); got != want {
				t.Errorf("opened again:\n got %s\nwant %s", got, want)
			}
		})
	}
}

// TestInsertIntoAnAutoincrementTableIsADeltaBatch: such an INSERT is logged
// with the row it leaves in sqlite_sequence, where it once rewrote the whole
// file, and another session takes the number on from there.
func TestInsertIntoAnAutoincrementTableIsADeltaBatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.musq")
	buildDB(t, path, "CREATE TABLE t(a INTEGER PRIMARY KEY AUTOINCREMENT, b)", "INSERT INTO t(b) VALUES(0)")
	was, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var ns [2]*Session
	for i := range ns {
		if ns[i], err = OpenWrite(path); err != nil {
			t.Fatal(err)
		}
		defer ns[i].Close()
	}
	do := func(n *Session, q string) {
		t.Helper()
		if _, err := n.RefreshIfStale(); err != nil {
			t.Fatal(err)
		}
		if err := n.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if _, err := n.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 20; i++ {
		// Each row is gone before the next: only the sequence holds its number.
		do(ns[i%2], fmt.Sprintf("INSERT INTO t(b) VALUES(%d)", i))
		_, rows, err := ns[i%2].Query("SELECT max(a), (SELECT seq FROM sqlite_sequence) FROM t", nil)
		if err != nil || rows[0][0].I != int64(i+1) || rows[0][1].I != int64(i+1) {
			t.Fatalf("insert %d: got %v %v", i, rows, err)
		}
		do(ns[(i+1)%2], "DELETE FROM t WHERE a > 1")
	}
	if now, err := os.Stat(path); err != nil || !os.SameFile(was, now) {
		t.Fatalf("the file was rewritten (%v)", err)
	}
}

// TestRolledBackSequenceIsNotInTheLog: what an undone statement left in
// sqlite_sequence is undone in the change log with it.
func TestRolledBackSequenceIsNotInTheLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.musq")
	buildDB(t, path, "CREATE TABLE p(a INTEGER PRIMARY KEY)", "CREATE TABLE t(a INTEGER PRIMARY KEY AUTOINCREMENT, b REFERENCES p)", "INSERT INTO t(b) VALUES(NULL)")
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"PRAGMA foreign_keys = ON", "BEGIN", "SAVEPOINT s", "INSERT INTO t(b) VALUES(NULL), (NULL)", "ROLLBACK TO s"} {
		if err := n.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// The foreign key is checked after the sequence is written.
	if err := n.Exec("INSERT INTO t(b) VALUES(5)"); err == nil {
		t.Fatal("a row without its parent was taken")
	}
	if err := n.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err = OpenWrite(path); err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	_, rows, err := n.Query("SELECT count(*), (SELECT seq FROM sqlite_sequence) FROM t", nil)
	if err != nil || rows[0][0].I != 1 || rows[0][1].I != 1 {
		t.Fatalf("got %v %v, want one row and a sequence of 1", rows, err)
	}
}
