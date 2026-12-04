package engine

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// wrRender is rows as wrPKOrderShapes spells C's: columns joined by "|",
// rows by a newline, a REAL with its fraction and a BLOB as x'..'.
func wrRender(rows [][]Value) string {
	var sb strings.Builder
	for i, r := range rows {
		if i > 0 {
			sb.WriteByte('\n')
		}
		for j, v := range r {
			if j > 0 {
				sb.WriteByte('|')
			}
			switch v.Typ {
			case Null:
				sb.WriteString("NULL")
			case Int:
				sb.WriteString(strconv.FormatInt(v.I, 10))
			case Float:
				s := strconv.FormatFloat(v.F, 'g', -1, 64)
				if a := math.Abs(v.F); a >= 1e-4 && a < 1e16 {
					s = strconv.FormatFloat(v.F, 'f', -1, 64)
				}
				if !strings.ContainsAny(s, ".einN") {
					s += ".0"
				}
				sb.WriteString(s)
			case Text:
				sb.Write(v.S)
			case Blob:
				fmt.Fprintf(&sb, "x'%X'", v.S)
			}
		}
	}
	return sb.String()
}

// wrAnswer is q's answer rendered, or its error.
func wrAnswer(query func(string) ([][]Value, error), q string) string {
	rows, err := query(q)
	if err != nil {
		return "ERROR " + err.Error()
	}
	return wrRender(rows)
}

// TestWithoutRowidPKOrder: #535. A WITHOUT ROWID table is read in PRIMARY KEY
// order without its rows being built and sorted, sought by its key and its
// indexes, and grouped by the columnar walk, and every answer is C's: for
// DESC, composite, NOCASE, REAL and mixed-class keys, over the segments
// alone, with committed writes in the log beside them, with a session's own
// writes over them, and in a session that wrote nothing. Each is checked
// against the answer of the read that builds and sorts the rows as well.
func TestWithoutRowidPKOrder(t *testing.T) {
	wrCheckShapes(t, wrPKOrderSetup, wrPKOrderWrites, wrPKOrderShapes, func(t *testing.T, written bool) {
		if lists := segPKListsServed.Load(); !written && lists == 0 {
			t.Error("no scan was positioned on the PRIMARY KEY order")
		}
	})
}

// wrCheckShapes reads shapes over setup's tables: the segments alone, with
// writes committed in the log beside them, with a session's own writes over
// them, and in a session that wrote nothing. Each answer is checked against
// C's, and against that of the read that builds and sorts the rows. served
// is run after each mode's reads.
func wrCheckShapes(t *testing.T, setup, writes []string, shapes []struct{ q, clean, written string }, served func(t *testing.T, written bool)) {
	for _, mode := range []string{"segments", "log", "session", "idle session"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "w.musq")
			buildDB(t, path, setup...)
			written := mode == "log" || mode == "session"
			var query func(string) ([][]Value, error)
			switch mode {
			case "segments", "log":
				if written {
					execDB(t, path, writes...)
				}
				p, err := Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				query = func(q string) ([][]Value, error) { _, rows, err := p.Query(q); return rows, err }
			default:
				n, err := OpenWrite(path)
				if err != nil {
					t.Fatal(err)
				}
				defer n.Discard()
				for _, s := range writes {
					if !written {
						break
					}
					if err := n.Exec(s); err != nil {
						t.Fatalf("%q: %v", s, err)
					}
				}
				query = func(q string) ([][]Value, error) { _, rows, err := n.Query(q, nil); return rows, err }
			}
			segPKListsServed.Store(0)
			segPKSeeksServed.Store(0)
			segPKPicksServed.Store(0)
			for _, sh := range shapes {
				want := sh.clean
				if written {
					want = sh.written
				}
				// Twice: the second run reads the lists the first one left.
				for range 2 {
					if got := wrAnswer(query, sh.q); got != want {
						t.Errorf("%s\n got: %q\nwant: %q", sh.q, got, want)
						break
					}
				}
				pkListsOffForTest = true
				got := wrAnswer(query, sh.q)
				pkListsOffForTest = false
				if got != want {
					t.Errorf("%s (rows built and sorted)\n got: %q\nwant: %q", sh.q, got, want)
				}
			}
			served(t, written)
		})
	}
}

// TestWithoutRowidPKOrderAfterAddColumn: rows stored before an ALTER TABLE
// ADD COLUMN, narrower than the table, read in key order with the column's
// default, beside the rows written after it; and a table with no row reads
// as one.
func TestWithoutRowidPKOrderAfterAddColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.musq")
	buildDB(t, path,
		`CREATE TABLE small(k INT PRIMARY KEY, v TEXT) WITHOUT ROWID`,
		`INSERT INTO small VALUES (5,'e'),(3,'c'),(9,'i'),(1,'a'),(7,'g')`,
		`CREATE TABLE none(k INT PRIMARY KEY, v TEXT) WITHOUT ROWID`,
	)
	execDB(t, path,
		`ALTER TABLE small ADD COLUMN w TEXT DEFAULT 'dflt'`,
		`INSERT INTO small VALUES (6,'f','six'),(0,'z','zero')`,
	)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	query := func(q string) ([][]Value, error) { _, rows, err := p.Query(q); return rows, err }
	for _, tc := range [][2]string{
		{`SELECT * FROM small`, "0|z|zero\n1|a|dflt\n3|c|dflt\n5|e|dflt\n6|f|six\n7|g|dflt\n9|i|dflt"},
		{`SELECT * FROM small WHERE k = 7`, "7|g|dflt"},
		{`SELECT k, w FROM small WHERE k > 4`, "5|dflt\n6|six\n7|dflt\n9|dflt"},
		{`SELECT w, count(*), v FROM small GROUP BY w`, "dflt|5|a\nsix|1|f\nzero|1|z"},
		{`SELECT count(*), w, v FROM small`, "7|zero|z"},
		{`SELECT group_concat(w || k) FROM small WHERE k < 7`, "zero0,dflt1,dflt3,dflt5,six6"},
		// A table with no row.
		{`SELECT * FROM none`, ""},
		{`SELECT * FROM none WHERE k = 1`, ""},
		{`SELECT count(*), v FROM none`, "0|NULL"},
		{`SELECT v, count(*), k FROM none GROUP BY v`, ""},
	} {
		if got := wrAnswer(query, tc[0]); got != tc[1] {
			t.Errorf("%s\n got: %q\nwant: %q", tc[0], got, tc[1])
		}
	}
}

// TestWithoutRowidPKOrderServed: the reads #535 names take the paths made
// for them, and the PRIMARY KEY order is sorted once for a table, not once a
// statement.
func TestWithoutRowidPKOrderServed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.musq")
	buildDB(t, path, wrPKOrderSetup...)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	run := func(q string) {
		t.Helper()
		if _, _, err := p.Query(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	served := func(name string, counter interface{ Load() int64 }, q string, want bool) {
		t.Helper()
		before := counter.Load()
		run(q)
		if got := counter.Load() > before; got != want {
			t.Errorf("%s: %s served %v, want %v", q, name, got, want)
		}
	}
	segPKOrdersBuilt.Store(0)
	served("PRIMARY KEY order scan", &segPKListsServed, `SELECT k FROM wa WHERE a % 500 = 0`, true)
	served("PRIMARY KEY order scan", &segPKListsServed, `SELECT * FROM wa WHERE a > 2990`, true)
	served("PRIMARY KEY order scan", &segPKListsServed, `SELECT k FROM wc WHERE a % 500 = 0`, true)
	for range 3 {
		run(`SELECT k FROM wa WHERE a % 500 = 0`)
		run(`SELECT k FROM wc WHERE a % 500 = 0`)
	}
	if n := segPKOrdersBuilt.Load(); n != 2 {
		t.Errorf("the PRIMARY KEY order was sorted %d times for two tables", n)
	}
	// A seek reads the rows its key names and no scan.
	served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT * FROM wa WHERE k = 1234`, true)
	served("PRIMARY KEY order scan", &segPKListsServed, `SELECT * FROM wa WHERE k = 1234`, false)
	served("index seek", &segIndexSeeksServed, `SELECT * FROM wb WHERE p = 7 AND a < 500`, true)
	served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT k FROM wc WHERE p = 7 AND k > 2900`, true)
	// A NOCASE key, which no column index answers, is sought in the order.
	served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT * FROM wt WHERE name = 'n0007'`, true)
	served("PRIMARY KEY order scan", &segPKListsServed, `SELECT * FROM wt WHERE name = 'n0007'`, false)
	served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT b FROM wm WHERE a = 'zz'`, false)
	served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT k FROM wa WHERE k BETWEEN 10 AND 20`, true)
	served("PRIMARY KEY order scan", &segPKListsServed, `SELECT k FROM wa WHERE k BETWEEN 10 AND 20`, false)
	if !columnarOn() {
		return
	}
	// The columnar walk: a bare column, one beside a min() or max(), and an
	// index's order where each group's rows run in the PRIMARY KEY's.
	served("columnar GROUP BY", &segGroupBulkHits, `SELECT p, a, count(*) FROM wa GROUP BY p`, true)
	served("columnar GROUP BY", &segGroupBulkHits, `SELECT p, a, count(*) FROM wb GROUP BY p`, true)
	served("columnar GROUP BY", &segGroupBulkHits, `SELECT p, a, count(*) FROM wc GROUP BY p ORDER BY p DESC`, true)
	served("columnar GROUP BY", &segGroupBulkHits, `SELECT p, max(k), a FROM wc GROUP BY p`, true)
	served("columnar GROUP BY", &segFilterServed, `SELECT p, group_concat(k) FROM wa WHERE k < 60 GROUP BY p`, true)
	served("first row aggregate", &segAggFirstServed, `SELECT count(*), a FROM wa`, true)
	served("first row aggregate", &segAggFirstServed, `SELECT count(*), a, k FROM wc`, true)
}

// TestWithoutRowidPKOrderAcrossSegments: a table of several segments, its
// rows out of key order in each, answers as the read that builds and sorts
// its rows does: an INTEGER key, a composite one with a DESC column, a TEXT
// key, and one whose rows were written in key order.
func TestWithoutRowidPKOrderAcrossSegments(t *testing.T) {
	if testing.Short() {
		t.Skip("three tables of 150,000 rows")
	}
	const n = 2*segmentRows + 20000
	fill := func(table, cols, exprs string) string {
		return fmt.Sprintf(`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < %d) INSERT INTO %s(%s) SELECT %s FROM g`, n, table, cols, exprs)
	}
	path := filepath.Join(t.TempDir(), "w.musq")
	buildDB(t, path,
		`CREATE TABLE wa(k INT PRIMARY KEY, a INT, p INT) WITHOUT ROWID`,
		fill("wa", "k,a,p", "(value*7919)%200003, (value*31)%977, value%100"),
		`CREATE TABLE wc(p INT, k INT, a INT, PRIMARY KEY (p, k DESC)) WITHOUT ROWID`,
		fill("wc", "k,a,p", "(value*7919)%200003, (value*31)%977, value%100"),
		`CREATE TABLE wt(k TEXT PRIMARY KEY, a INT, p INT) WITHOUT ROWID`,
		fill("wt", "k,a,p", "'k' || ((value*7919)%200003), (value*31)%977, value%100"),
		`CREATE TABLE ws(k INT PRIMARY KEY, a INT, p INT) WITHOUT ROWID`,
		fill("ws", "k,a,p", "value, (value*31)%977, value%100"),
		`CREATE TABLE r(k INT, a INT, p INT)`,
		fill("r", "k,a,p", "(value*7919)%200003, (value*31)%977, value%100"),
	)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	// ref compiles with the columnar recognisers off: the plain loop.
	ref, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ref.Close()
	query := func(q string) ([][]Value, error) { _, rows, err := p.Query(q); return rows, err }
	plain := func(q string) ([][]Value, error) {
		segPeepholesOffForTest, pkListsOffForTest = true, true
		defer func() { segPeepholesOffForTest, pkListsOffForTest = false, false }()
		_, rows, err := ref.Query(q)
		return rows, err
	}
	for _, table := range []string{"wa", "wc", "wt", "ws", "r"} {
		key := "12345"
		if table == "wt" {
			key = "'k12345'"
		}
		for _, q := range []string{
			`SELECT count(*), sum(a), min(k), max(k) FROM (SELECT * FROM %[1]s)`,
			`SELECT * FROM %[1]s WHERE k = %[2]s`,
			`SELECT k, a FROM %[1]s WHERE p = 7 AND a < 30`,
			`SELECT * FROM %[1]s WHERE a = 976 AND p > 90`,
			`SELECT k FROM %[1]s WHERE a = 5 AND p < 3`,
			`SELECT k FROM %[1]s ORDER BY k LIMIT 5 OFFSET 99990`,
			`SELECT k, a FROM %[1]s ORDER BY k DESC LIMIT 10`,
			`SELECT p, a, k, count(*) FROM %[1]s GROUP BY p`,
			`SELECT p, a, k, count(*) FROM %[1]s GROUP BY p ORDER BY p DESC`,
			`SELECT p, a, k, count(*) FROM %[1]s WHERE a > 500 GROUP BY p`,
			`SELECT p, max(k), a FROM %[1]s GROUP BY p`,
			`SELECT p, min(a), k FROM %[1]s GROUP BY p`,
			`SELECT p, max(a), k, count(*), sum(a) FROM %[1]s GROUP BY p`,
			`SELECT a, min(p), k FROM %[1]s GROUP BY a ORDER BY a DESC`,
			`SELECT p, max(a), min(a), k FROM %[1]s GROUP BY p`,
			`SELECT count(*), a, k FROM %[1]s`,
			`SELECT p, length(group_concat(k)), substr(group_concat(k), 1, 40) FROM %[1]s GROUP BY p`,
			`SELECT p, substr(group_concat(a), 1, 40) FROM %[1]s WHERE a > 777 GROUP BY p`,
		} {
			q = fmt.Sprintf(q, table, key)
			if got, want := wrAnswer(query, q), wrAnswer(plain, q); got != want {
				if len(got) > 300 {
					got = got[:300]
				}
				if len(want) > 300 {
					want = want[:300]
				}
				t.Errorf("%s\n got: %q\nwant: %q", q, got, want)
			}
		}
	}
}

// TestWithoutRowidRowsRead: a seek of a WITHOUT ROWID table counts the rows C
// reads for it: those its key names where C has an index to seek, the
// PRIMARY KEY or a declared one, and the whole table where C scans.
func TestWithoutRowidRowsRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.musq")
	buildDB(t, path, wrPKOrderSetup...)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, tc := range []struct {
		q    string
		read int64
	}{
		{`SELECT * FROM wa WHERE k = 77`, 1},
		{`SELECT * FROM wa WHERE k > 2990`, 10},
		{`SELECT * FROM wa WHERE k IN (1, 2, 3)`, 3},
		{`SELECT * FROM wa WHERE p = 7`, 3000},
		{`SELECT * FROM wa WHERE a > 2990`, 3000},
		{`SELECT * FROM wa`, 3000},
		{`SELECT count(*), a FROM wa`, 3000},
		{`SELECT count(*), a FROM wa WHERE p = 7`, 3000},
		{`SELECT p, a, count(*) FROM wa GROUP BY p`, 3000},
		{`SELECT * FROM wb WHERE p = 7`, 150},
	} {
		rc := &RowCounter{}
		p.SetRowCounter(rc)
		if _, _, err := p.Query(tc.q); err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if rc.Read != tc.read {
			t.Errorf("%s: %d rows read, want %d", tc.q, rc.Read, tc.read)
		}
	}
}
