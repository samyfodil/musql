package engine

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
)

// TestGroupWithLogRowsMatchesRowWalk: a GROUP BY answered from the segments
// with rows in the log beside them is the answer of the row loop, over inserts,
// updates and deletes, keys that compare equal and are not identical, and sums
// close to int64's end.
func TestGroupWithLogRowsMatchesRowWalk(t *testing.T) {
	compactionOffForTest = true
	defer func() { compactionOffForTest = false }()
	path := filepath.Join(t.TempDir(), "g.musq")
	stmts := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, p INT, a TEXT, n TEXT COLLATE NOCASE, r, q INT, h INT, f)`,
		`CREATE INDEX tp ON t(p)`, `CREATE INDEX ta ON t(a)`, `CREATE INDEX tn ON t(n)`, `CREATE INDEX tr ON t(r)`, `CREATE INDEX tf ON t(f)`,
		`CREATE TABLE w(p INT, k INT, q INT, PRIMARY KEY(p, k)) WITHOUT ROWID`,
		`WITH RECURSIVE i(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM i WHERE i < 6000)
			INSERT INTO t SELECT i, (i*37)%900, 'k'||(i%11), CASE i%3 WHEN 0 THEN 'Ab' WHEN 1 THEN 'aB' ELSE 'c' END||(i%4), CASE i%2 WHEN 0 THEN i%7 ELSE (i%7)*1.0 END, i%50, i, (i%9)*1.0 FROM i`,
		`INSERT INTO w SELECT h%40, h, q FROM t WHERE h < 2000`,
	}
	buildDB(t, path, stmts...)
	execDB(t, path, `VACUUM`)
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Discard()
	forms := []string{
		`SELECT p, sum(q), sum(h) FROM t GROUP BY p`,
		`SELECT p, sum(q), sum(h) FROM t GROUP BY p ORDER BY 3 DESC, 1 LIMIT 20`,
		`SELECT a, sum(q), avg(h), count(*) FROM t GROUP BY a`,
		`SELECT n, sum(q) FROM t GROUP BY n`,
		`SELECT r, typeof(r), total(q) FROM t GROUP BY r`,
		`SELECT p, sum(q) FROM t WHERE h > 100 GROUP BY p HAVING sum(q) > 90`,
		`SELECT f, typeof(f), total(q) FROM t GROUP BY f`,
		`SELECT f, count(*), max(h) FROM t GROUP BY f`,
		`SELECT p, sum(q), max(k) FROM w GROUP BY p`,
		`SELECT n, count(*), max(h) FROM t GROUP BY n`,
	}
	first := []string{`UPDATE t SET n = 'AB1', r = 3, a = 'k5' WHERE id = 1`, `UPDATE t SET n = 'aB2', r = 4.0 WHERE id = 2`, `UPDATE t SET n = 'ab0', r = 5 WHERE id = 3`, `UPDATE t SET f = 8 WHERE id = 1`}
	rng := rand.New(rand.NewPCG(3, 4))
	compare := func(at string) {
		t.Helper()
		for _, q := range forms {
			got := renderOrErr(s, q)
			// A LIMIT in a FROM subquery keeps the statement on the row loop.
			loop := strings.Replace(q, "FROM t", "FROM (SELECT * FROM t ORDER BY id LIMIT -1)", 1)
			want := renderOrErr(s, strings.Replace(loop, "FROM w", "FROM (SELECT * FROM w ORDER BY p, k LIMIT -1)", 1))
			if got != want {
				t.Fatalf("%s: %s\n got %.600s\nwant %.600s", at, q, got, want)
			}
		}
	}
	compare("clean")
	before := segGroupBulkHits.Load()
	for _, q := range first { // a log row before every other row of its group
		mustCommit(t, s, q)
		compare(q)
	}
	for i := range 60 {
		k, p := 1+rng.IntN(6300), rng.IntN(950)
		q := []string{
			fmt.Sprintf(`INSERT INTO t VALUES(NULL, %d, 'k%d', 'AB%d', %d, 7, 9, 2.0)`, p, k%13, k%5, k%7),
			fmt.Sprintf(`INSERT OR REPLACE INTO t VALUES(%d, %d, 'k1', 'ab%d', %d.0, 7, 9, 3)`, k, p, k%5, k%7),
			fmt.Sprintf(`UPDATE t SET n = 'AB1', r = 3, q = q + 1 WHERE id = %d`, k),
			fmt.Sprintf(`UPDATE t SET p = %d, a = 'K%d' WHERE id < %d`, p, k%3, 1+rng.IntN(9)),
			fmt.Sprintf(`DELETE FROM t WHERE id = %d`, k),
			fmt.Sprintf(`UPDATE w SET q = q + 5 WHERE p = %d AND k > %d`, k%40, k/4),
			fmt.Sprintf(`INSERT OR REPLACE INTO w VALUES(%d, %d, 1)`, k%45, k),
			`UPDATE t SET a = NULL, q = NULL WHERE id = 77`,
			fmt.Sprintf(`UPDATE t SET q = %d WHERE id = %d`, int64(1)<<62, k),
		}[min(rng.IntN(7+i/50*2), 8)]
		mustCommit(t, s, q)
		if i%3 == 0 || i >= 50 {
			compare(fmt.Sprintf("write %d, %s", i, q))
		}
	}
	if JITEnabled() && segGroupBulkHits.Load() == before {
		t.Fatal("no GROUP BY was answered from the segments with rows in the log")
	}
}

func renderOrErr(s *Session, q string) string {
	_, rows, err := s.Query(q, nil)
	if err != nil {
		return err.Error()
	}
	return fmt.Sprint(typedRows(rows))
}

// TestGroupKeyIsItsFirstRowsWithLogRows: a group is output under the key of its
// first row, though that row is in the log and its key only equals the others'
// (5 beside 5.0). The answers are C SQLite's.
func TestGroupKeyIsItsFirstRowsWithLogRows(t *testing.T) {
	compactionOffForTest = true
	defer func() { compactionOffForTest = false }()
	path := filepath.Join(t.TempDir(), "k.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, r, q INT)`, `CREATE INDEX tr ON t(r)`,
		`INSERT INTO t VALUES(1, 9.0, 1), (2, 9.0, 1), (3, 9.0, 1), (4, 5.0, 1), (5, 5.0, 2), (6, 5.0, 2)`,
		`CREATE TABLE w(id INTEGER PRIMARY KEY, r, q INT) WITHOUT ROWID`, `CREATE INDEX wr ON w(r)`, `INSERT INTO w SELECT * FROM t`)
	execDB(t, path, `VACUUM`)
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Discard()
	mustCommit(t, s, `UPDATE t SET r = 5 WHERE id = 2`, `UPDATE w SET r = 5 WHERE id = 2`)
	for q, want := range map[string]string{
		`SELECT typeof(r), count(*) FROM t GROUP BY r`: "integer 4 real 2 ",
		`SELECT typeof(r), sum(q) FROM t GROUP BY r`:   "integer 6 real 2 ",
		`SELECT typeof(r), count(*) FROM w GROUP BY r`: "integer 4 real 2 ",
		`SELECT typeof(r), sum(q) FROM w GROUP BY r`:   "integer 6 real 2 ",
	} {
		_, rows, err := s.Query(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, r := range rows {
			got += fmt.Sprintf("%s %d ", r[0].S, r[1].I)
		}
		if got != want {
			t.Errorf("%s: %s, want %s", q, got, want)
		}
	}
}

// TestGroupSumOverflowsInRowOrderWithLogRows: a sum whose running total leaves
// int64 only in the rows' own order fails as C SQLite's does, though the row
// that comes first is in the log.
func TestGroupSumOverflowsInRowOrderWithLogRows(t *testing.T) {
	compactionOffForTest = true
	defer func() { compactionOffForTest = false }()
	path := filepath.Join(t.TempDir(), "o.musq")
	buildDB(t, path, `CREATE TABLE t(id INTEGER PRIMARY KEY, k TEXT, q INT)`, `CREATE INDEX tk ON t(k)`,
		`INSERT INTO t VALUES(1, 'a', 0), (2, 'a', 10), (3, 'a', -20), (4, 'b', 1)`,
		`CREATE TABLE w(id INTEGER PRIMARY KEY, k TEXT, q INT) WITHOUT ROWID`, `CREATE INDEX wk ON w(k)`, `INSERT INTO w SELECT * FROM t`)
	execDB(t, path, `VACUUM`)
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Discard()
	for _, tb := range []string{"t", "w"} {
		mustCommit(t, s, `UPDATE `+tb+` SET q = 9223372036854775807 WHERE id = 1`)
		if got := renderOrErr(s, `SELECT k, sum(q) FROM `+tb+` GROUP BY k`); !strings.Contains(got, "integer overflow") {
			t.Errorf("%s: got %s, want C SQLite's integer overflow", tb, got)
		}
	}
}
