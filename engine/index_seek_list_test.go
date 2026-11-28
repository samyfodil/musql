package engine

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// An index seek that runs once is positioned on the segment rows, as a
// correlated one is, rather than each row fetched and built (idxList). These
// tests answer every query that way and with the lazy segment rows off, which
// builds every row as before, over segments alone, with rows in the log, and
// with the session's own writes, and require the same typed answer.

var idxListSchema = []string{
	`CREATE TABLE b(id INTEGER PRIMARY KEY, label TEXT, w REAL, g INTEGER, h, s TEXT COLLATE NOCASE)`,
	`CREATE INDEX b_g ON b(g)`,
	`CREATE INDEX b_h ON b(h)`,
	`CREATE INDEX b_gw ON b(g, w DESC)`,
	`CREATE UNIQUE INDEX b_label ON b(label)`,
	`CREATE INDEX b_s ON b(s)`,
	`CREATE TABLE t(id INTEGER PRIMARY KEY, k, kt TEXT)`,
}

func idxListData() []string {
	var out []string
	for i := 1; i <= 2000; i++ {
		g := fmt.Sprint(i % 50)
		if i%97 == 0 {
			g = "NULL"
		}
		var h string
		switch i % 4 {
		case 0:
			h = fmt.Sprint(i % 20)
		case 1:
			h = fmt.Sprintf("%d.0", i%20)
		case 2:
			h = fmt.Sprintf("'%d'", i%20)
		default:
			h = fmt.Sprintf("x'%02x'", i%20)
		}
		// An integer into the REAL column is stored REAL.
		w := fmt.Sprint(i % 7)
		if i%2 == 0 {
			w = fmt.Sprintf("%d.5", i%7)
		}
		out = append(out, fmt.Sprintf(`INSERT INTO b VALUES(%d, 'l%d', %s, %s, %s, '%s')`, i, i, w, g, h, []string{"abc", "ABC", "Abc ", "x"}[i%4]))
	}
	for i := 1; i <= 120; i++ {
		k := fmt.Sprint(i % 60)
		switch i % 10 {
		case 3:
			k = "NULL"
		case 4:
			k = fmt.Sprintf("'%d'", i%20)
		case 5:
			k = fmt.Sprintf("%d.0", i%20)
		}
		out = append(out, fmt.Sprintf(`INSERT INTO t VALUES(%d, %s, '%d')`, i, k, i%25))
	}
	return out
}

var idxListQueries = []string{
	`SELECT t.id, (SELECT count(*) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
	`SELECT sum((SELECT count(*) FROM b WHERE b.g = t.k)) FROM t`,
	`SELECT t.id, (SELECT sum(b.w) FROM b WHERE b.g = t.k), (SELECT max(b.id) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
	`SELECT t.id, (SELECT b.label FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
	`SELECT t.id, (SELECT group_concat(b.id || ':' || typeof(b.h) || ':' || quote(b.h)) FROM b WHERE b.h = t.k) FROM t ORDER BY t.id`,
	`SELECT t.id, (SELECT count(*) FROM b WHERE b.h = t.kt) FROM t ORDER BY t.id`,
	`SELECT t.id, (SELECT group_concat(b.id) FROM b WHERE b.g = t.k AND b.w > 2.0) FROM t ORDER BY t.id`,
	`SELECT t.id, (SELECT count(*) FROM b WHERE b.s = 'abc') FROM t WHERE t.id < 4 ORDER BY t.id`,
	`SELECT t.id, (SELECT b.id FROM b WHERE b.label = 'l' || t.id) FROM t ORDER BY t.id`,
	`SELECT id, w, typeof(w), g, quote(h) FROM b WHERE g = 7`,
	`SELECT id, typeof(h), quote(h) FROM b WHERE h = 3`,
	`SELECT id, quote(h) FROM b WHERE h = '3'`,
	`SELECT count(*), sum(w) FROM b WHERE g = 7.0`,
	`SELECT count(*) FROM b WHERE g = '7'`,
	`SELECT count(*) FROM b WHERE g = NULL`,
	`SELECT count(*) FROM b WHERE g IS NULL`,
	`SELECT t.id, b.id, b.w FROM t, b WHERE b.g = 7 AND t.id < 6 ORDER BY 1, 2`,
	`SELECT t.id, b.id FROM t JOIN b ON b.g = 7 AND b.w < t.id WHERE t.id < 9 ORDER BY 1, 2`,
	`SELECT id, w FROM b WHERE g = 7 ORDER BY w DESC, id`,
	`SELECT id FROM b WHERE g = 7 AND w = 3.5`,
	`SELECT id, label FROM b WHERE label = 'l77'`,
	`SELECT count(*) FROM b WHERE g = 7 AND id IN (SELECT id FROM b WHERE g = 7)`,
	`SELECT g, count(*) FROM b WHERE g = 11 GROUP BY g`,
}

func idxListCheck(t *testing.T, ask func(q string) ([][]Value, error)) {
	t.Helper()
	for _, q := range idxListQueries {
		got, gerr := ask(q)
		restore := SetSegLazyRowsForTest(false)
		want, werr := ask(q)
		restore()
		if gerr != nil || werr != nil {
			if (gerr == nil) != (werr == nil) {
				t.Fatalf("%s: err %v, reference err %v", q, gerr, werr)
			}
			continue
		}
		if g, w := typedRows(got), typedRows(want); !slices.Equal(g, w) {
			t.Fatalf("%s:\n got %v\nwant %v", q, strings.Join(g, " "), strings.Join(w, " "))
		}
	}
}

func newIdxListDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "idxlist.musq")
	buildDB(t, path, append(slices.Clone(idxListSchema), idxListData()...)...)
	execDB(t, path, `VACUUM`)
	return path
}

func askDB(path string) func(q string) ([][]Value, error) {
	return func(q string) ([][]Value, error) {
		n, err := OpenWrite(path)
		if err != nil {
			return nil, err
		}
		defer n.Discard()
		_, rows, err := n.Query(q, nil)
		return rows, err
	}
}

var idxListWrites = []string{
	`UPDATE b SET g = 7 WHERE id IN (1, 2, 3)`,
	`UPDATE b SET g = 8 WHERE id IN (57, 107)`,
	`UPDATE b SET h = 3.0 WHERE id = 10`,
	`UPDATE b SET h = '3' WHERE id = 11`,
	`UPDATE b SET w = 9 WHERE id = 207`,
	`DELETE FROM b WHERE id IN (257, 307, 7)`,
	`INSERT INTO b VALUES(5001, 'l5001', 4, 7, 3, 'ABC')`,
	`INSERT INTO b VALUES(5002, 'l5002', NULL, 7, x'03', 'abc')`,
	`INSERT INTO b VALUES(5003, 'l5003', 1.5, NULL, NULL, NULL)`,
	`UPDATE b SET label = 'l77x' WHERE id = 77`,
	`UPDATE b SET label = 'l77' WHERE id = 5003`,
}

func TestIndexSeekListSegments(t *testing.T) {
	path := newIdxListDB(t)
	idxListsServed.Store(0)
	if _, err := askDB(path)(idxListQueries[1]); err != nil {
		t.Fatal(err)
	}
	if idxListsServed.Load() == 0 {
		t.Fatal("no subquery's index seek was a segment list")
	}
	idxListCheck(t, askDB(path))
}

func TestIndexSeekListLogRows(t *testing.T) {
	path := newIdxListDB(t)
	execDB(t, path, idxListWrites...)
	idxListCheck(t, askDB(path))
}

func TestIndexSeekListSessionWrites(t *testing.T) {
	path := newIdxListDB(t)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	if _, _, err := n.Query(idxListQueries[1], nil); err != nil {
		t.Fatal(err)
	}
	for _, s := range idxListWrites {
		if err := n.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	idxListCheck(t, func(q string) ([][]Value, error) {
		_, rows, err := n.Query(q, nil)
		return rows, err
	})
}

// A statement that writes the table its once-run seek reads sees the rows as
// they were when the seek began, as the built rows did.
func TestIndexSeekListWriteReadsSnapshot(t *testing.T) {
	var answers []string
	for _, lazy := range []bool{true, false} {
		path := newIdxListDB(t)
		restore := SetSegLazyRowsForTest(lazy)
		n, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{
			`INSERT INTO b(label, w, g) SELECT 'n' || t.id || '-' || b.id, b.w, 7 FROM t, b WHERE b.g = 7 AND t.id < 4`,
			`UPDATE b SET w = w + 1 WHERE id IN (SELECT id FROM b WHERE g = 7)`,
		} {
			if err := n.Exec(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
		_, rows, err := n.Query(`SELECT count(*), sum(w) FROM b WHERE g = 7`, nil)
		n.Discard()
		restore()
		if err != nil {
			t.Fatal(err)
		}
		answers = append(answers, typedRows(rows)...)
	}
	// 40 rows hold g = 7, and the INSERT adds three for each.
	if len(answers) != 2 || answers[0] != answers[1] || !strings.HasPrefix(answers[0], "1:160|") {
		t.Fatalf("%v", answers)
	}
}
