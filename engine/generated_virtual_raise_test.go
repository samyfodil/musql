package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A VIRTUAL column added by ADD COLUMN can raise over an older row. C computes
// it only where it is read, so only that read raises, and no rewrite of the
// file loses the row.

// genRaiseFixture is i(value, j, g AS json_extract(j,'$')) holding (1,'bad'),
// whose g raises, and (7,'1'). sameTxn adds the column in the transaction
// that wrote the rows.
func genRaiseFixture(t *testing.T, sameTxn bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "g.musq")
	stmts := []string{`CREATE TABLE i(value INT, j TEXT)`, `INSERT INTO i VALUES(1,'bad'),(7,'1')`}
	alter := `ALTER TABLE i ADD COLUMN g AS (json_extract(j,'$')) VIRTUAL`
	if sameTxn {
		buildDB(t, path, append(stmts, alter)...)
	} else {
		buildDB(t, path, stmts...)
		execDB(t, path, alter)
	}
	return path
}

// genRows renders q's rows as "a,b;c,d", or returns the error.
func genRows(t *testing.T, path, q string) (string, error) {
	t.Helper()
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	_, rows, err := n.Query(q, nil)
	if err != nil {
		return "", err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		cells := make([]string, len(r))
		for k, v := range r {
			switch v.Typ {
			case Null:
				cells[k] = "NULL"
			case Int:
				cells[k] = fmt.Sprint(v.I)
			case Float:
				cells[k] = fmt.Sprint(v.F)
			default:
				cells[k] = string(v.S)
			}
		}
		out = append(out, strings.Join(cells, ","))
	}
	return strings.Join(out, ";"), nil
}

func wantGenRows(t *testing.T, path, q, want string) {
	t.Helper()
	got, err := genRows(t, path, q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if got != want {
		t.Fatalf("%s:\n got %q\nwant %q", q, got, want)
	}
}

func wantGenRaise(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "malformed JSON") {
		t.Fatalf("%s: err = %v, want malformed JSON", what, err)
	}
}

// execOne runs one statement in its own transaction and returns its error.
func execOne(t *testing.T, path, stmt string) error {
	t.Helper()
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Discard() })
	if err := n.Exec(stmt); err != nil {
		n.Discard()
		return err
	}
	return n.Close()
}

func TestVirtualGeneratedRaiseKeepsItsRow(t *testing.T) {
	for _, sameTxn := range []bool{false, true} {
		t.Run(fmt.Sprintf("sameTxn=%v", sameTxn), func(t *testing.T) {
			path := genRaiseFixture(t, sameTxn)
			wantGenRows(t, path, `SELECT value, j FROM i`, "1,bad;7,1")
			wantGenRows(t, path, `SELECT count(*) FROM i`, "2")
			wantGenRows(t, path, `SELECT sum(value) FROM i`, "8")
			wantGenRows(t, path, `SELECT value FROM i WHERE value = 7 AND g > 0`, "7")
			wantGenRows(t, path, `SELECT g FROM i WHERE value = 7`, "1")
			wantGenRows(t, path, `SELECT j FROM i ORDER BY j`, "1;bad")
			for _, q := range []string{
				`SELECT g FROM i`,
				`SELECT * FROM i`,
				`SELECT value FROM i WHERE g > 0`,
				`SELECT value FROM i ORDER BY g`,
				`SELECT count(g) FROM i`,
			} {
				_, err := genRows(t, path, q)
				wantGenRaise(t, err, q)
			}
		})
	}
}

func TestVirtualGeneratedRaiseWrites(t *testing.T) {
	path := genRaiseFixture(t, false)
	// The new row's g is computed, and over the bad row it raises.
	wantGenRaise(t, execOne(t, path, `UPDATE i SET value = value + 100`), "UPDATE every row")
	wantGenRows(t, path, `SELECT value, j FROM i`, "1,bad;7,1")
	if err := execOne(t, path, `UPDATE i SET value = value + 100 WHERE value = 7`); err != nil {
		t.Fatal(err)
	}
	wantGenRows(t, path, `SELECT value, j, g FROM i WHERE value > 1`, "107,1,1")
	// RETURNING reads the whole old row, g included.
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Discard() })
	_, _, rerr := n.ExecReturning(`DELETE FROM i WHERE value = 1 RETURNING value`, nil)
	n.Discard()
	wantGenRaise(t, rerr, "DELETE ... RETURNING")
	wantGenRows(t, path, `SELECT value, j FROM i`, "1,bad;107,1")
	if err := execOne(t, path, `DELETE FROM i WHERE value = 1`); err != nil {
		t.Fatal(err)
	}
	wantGenRows(t, path, `SELECT value, j FROM i`, "107,1")
}

func TestVirtualGeneratedRaiseSurvivesRewrites(t *testing.T) {
	t.Run("vacuum", func(t *testing.T) {
		path := genRaiseFixture(t, false)
		execDB(t, path, `VACUUM`)
		wantGenRows(t, path, `SELECT value, j FROM i`, "1,bad;7,1")
		_, err := genRows(t, path, `SELECT g FROM i`)
		wantGenRaise(t, err, "SELECT g after VACUUM")
	})
	t.Run("compact", func(t *testing.T) {
		path := genRaiseFixture(t, false)
		execDB(t, path, `INSERT INTO i(value, j) VALUES(8, '8')`, `DELETE FROM i WHERE value = 7`)
		if did, err := CompactSegmentFile(path); err != nil || !did {
			t.Fatalf("CompactSegmentFile = %v, %v", did, err)
		}
		wantGenRows(t, path, `SELECT value, j, typeof(j) FROM i`, "1,bad,text;8,8,text")
	})
	// Enough commits to take the delta past the compaction threshold, written to
	// the table itself and to another one; each commit's own compaction rewrites
	// the whole file.
	for _, target := range []string{"i", "other"} {
		t.Run("writes to "+target, func(t *testing.T) {
			path := genRaiseFixture(t, false)
			execDB(t, path, `CREATE TABLE other(v TEXT)`)
			stmt := `INSERT INTO other VALUES('"' || hex(zeroblob(2000)) || '"')`
			if target == "i" {
				stmt = `INSERT INTO i(value, j) VALUES(100, '"' || hex(zeroblob(2000)) || '"')`
			}
			compacted, prev, k := false, int64(0), 0
			for ; k < 2000 && !compacted; k++ {
				execDB(t, path, stmt)
				st, err := os.Stat(segDeltaPath(path))
				size := int64(0)
				if err == nil {
					size = st.Size()
				}
				compacted = k > 0 && size < prev
				prev = size
			}
			if !compacted {
				t.Fatalf("no compaction after %d commits", k)
			}
			want := "2"
			if target == "i" {
				want = fmt.Sprint(2 + k)
			}
			wantGenRows(t, path, `SELECT count(*) FROM i`, want)
			wantGenRows(t, path, `SELECT value, j FROM i WHERE value < 100`, "1,bad;7,1")
		})
	}
}

// genManyFixture is i(value, j) holding 1..500 as JSON, plus (1000,'bad') when
// bad, with g added after; compact moves the rows into a segment, where g's
// stored cells are not its values.
func genManyFixture(t *testing.T, bad, compact bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "g.musq")
	stmts := []string{`CREATE TABLE i(value INT, j TEXT)`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<500) INSERT INTO i SELECT x, CAST(x AS TEXT) FROM c`}
	if bad {
		stmts = append(stmts, `INSERT INTO i VALUES(1000,'bad')`)
	}
	buildDB(t, path, stmts...)
	execDB(t, path, `ALTER TABLE i ADD COLUMN g AS (json_extract(j,'$')) VIRTUAL`)
	if compact {
		if _, err := CompactSegmentFile(path); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestVirtualGeneratedReadsTakeTheComputedValue(t *testing.T) {
	for _, compact := range []bool{false, true} {
		path := genManyFixture(t, false, compact)
		for range 3 {
			wantGenRows(t, path, `SELECT count(*) FROM i WHERE g IS NULL`, "0")
			wantGenRows(t, path, `SELECT count(*) FROM i WHERE g IS NOT NULL`, "500")
			wantGenRows(t, path, `SELECT count(*), sum(g) FROM i WHERE g > 250`, "250,93875")
			if err := execOne(t, path, `DELETE FROM i WHERE g IS NULL`); err != nil {
				t.Fatal(err)
			}
			if err := execOne(t, path, `UPDATE i SET value = value + 1 WHERE g IS NULL`); err != nil {
				t.Fatal(err)
			}
			wantGenRows(t, path, `SELECT count(*), sum(value) FROM i`, "500,125250")
		}
	}
}

// A write whose WHERE reads g reads it for the row whose g raises, so the
// statement fails and changes nothing, as in C, however many times it runs.
func TestVirtualGeneratedRaiseFailsWritesThatReadIt(t *testing.T) {
	for _, compact := range []bool{false, true} {
		path := genManyFixture(t, true, compact)
		for range 3 {
			for _, w := range []string{`DELETE FROM i WHERE g = 5`, `DELETE FROM i WHERE g IS NULL`, `DELETE FROM i WHERE g IS NOT NULL`,
				`UPDATE i SET value = value + 1 WHERE g > 499`, `UPDATE i SET value = value + 1 WHERE g IS NULL`} {
				wantGenRaise(t, execOne(t, path, w), w)
				wantGenRows(t, path, `SELECT count(*), sum(value) FROM i`, "501,126250")
			}
			_, err := genRows(t, path, `SELECT count(*) FROM i WHERE g IS NULL`)
			wantGenRaise(t, err, "count where g is null")
		}
	}
}

// The columnar ORDER BY ... LIMIT read g's stored cell: the error of the row
// whose g raises became a NULL sort key, and a column that never raises read
// NULL for every row written before it was added (#696).
func TestVirtualGeneratedOrderLimitComputes(t *testing.T) {
	for _, compact := range []bool{false, true} {
		path := genManyFixture(t, true, compact)
		execDB(t, path, `ALTER TABLE i ADD COLUMN y AS (value * 2) VIRTUAL`)
		for _, q := range []string{
			`SELECT value, g FROM i ORDER BY g LIMIT 1`,
			`SELECT value FROM i ORDER BY g DESC LIMIT 1`,
			`SELECT g FROM i ORDER BY g LIMIT 2 OFFSET 3`,
		} {
			_, err := genRows(t, path, q)
			wantGenRaise(t, err, q)
		}
		wantGenRows(t, path, `SELECT value, y FROM i ORDER BY y DESC LIMIT 2`, "1000,2000;500,1000")
		wantGenRows(t, path, `SELECT value FROM i ORDER BY y LIMIT 1`, "1")
		wantGenRows(t, path, `SELECT value, g FROM i WHERE value < 3 ORDER BY g DESC LIMIT 1`, "2,2")
	}
}

// A VIRTUAL column's cells are its values wherever a write computed them: one
// declared with its table, or one ADD COLUMN computed for the rows it found.
// The columnar paths answer from them, and decline only a column holding a
// cell that is not its value, here g's NULL for the row whose g raises (#696).
func TestVirtualGeneratedColumnarServed(t *testing.T) {
	if !JITEnabled() {
		t.Skip("the columnar paths are the JIT's")
	}
	path := filepath.Join(t.TempDir(), "v.musq")
	buildDB(t, path, `CREATE TABLE k(id INTEGER PRIMARY KEY, a INT, j TEXT, b AS (a * 2) VIRTUAL)`,
		`WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<300) INSERT INTO k(id, a, j) SELECT i, i % 50, CASE WHEN i = 7 THEN 'bad' ELSE i END FROM c`)
	execDB(t, path, `VACUUM`)
	served := func(q, want string) {
		t.Helper()
		before, declined := segFilterServed.Load(), segVirtualDeclined.Load()
		wantGenRows(t, path, q, want)
		if segFilterServed.Load() == before || segVirtualDeclined.Load() != declined {
			t.Fatalf("%s: not answered from the segments", q)
		}
	}
	served(`SELECT id, b FROM k ORDER BY b DESC, id LIMIT 2`, "49,98;99,98")
	served(`SELECT count(*) FROM (SELECT DISTINCT b FROM k)`, "50")
	served(`SELECT min(b), max(b) FROM k`, "0,98")
	served(`SELECT max(b) FROM k WHERE a < 10`, "18")
	served(`SELECT count(b), sum(b) FROM k WHERE b > 90`, "24,2280")
	execDB(t, path, `ALTER TABLE k ADD COLUMN c AS (a + id) VIRTUAL`)
	served(`SELECT id, c FROM k ORDER BY c DESC LIMIT 1`, "299,348")
	served(`SELECT min(c), max(c) FROM k`, "2,348")
	served(`SELECT a, b FROM k GROUP BY a ORDER BY a LIMIT 2`, "0,0;1,2")
	execDB(t, path, `INSERT INTO k(id, a, j) VALUES(301, 60, '1')`)
	served(`SELECT min(c), max(c), max(b) FROM k`, "2,361,120")
	execDB(t, path, `ALTER TABLE k ADD COLUMN g AS (json_extract(j, '$')) VIRTUAL`)
	served(`SELECT id, c FROM k ORDER BY c LIMIT 1`, "1,2")
	// A bare column, or an ORDER BY or window over the groups, is read from
	// the group's whole row, which no OpColumn names.
	for _, q := range []string{
		`SELECT id FROM k ORDER BY g LIMIT 1`,
		`SELECT a, g FROM k GROUP BY a`,
		`SELECT a FROM k GROUP BY a ORDER BY g`,
		`SELECT a, row_number() OVER (ORDER BY g) FROM k GROUP BY a`,
	} {
		declined := segVirtualDeclined.Load()
		_, err := genRows(t, path, q)
		wantGenRaise(t, err, q)
		if segVirtualDeclined.Load() == declined {
			t.Fatalf("%s: g's NULL cell was taken for its value", q)
		}
	}
}

// Cells that are not a VIRTUAL column's values, as files hold them: a NULL in
// every row, which ADD COLUMN wrote before it computed the column, and rows
// stored by their stored slots alone, as a conversion from C's format wrote
// them before it computed the cells, where every cell from b on is out of its
// place. The cutter takes the rows as such a build wrote them, and a write and
// a VACUUM rewrite them.
func TestVirtualGeneratedCellsNotValues(t *testing.T) {
	for _, short := range []bool{false, true} {
		t.Run(fmt.Sprintf("short=%v", short), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.musq")
			b, err := NewBuilder(path)
			if err != nil {
				t.Fatal(err)
			}
			bt, err := b.Table("k", `CREATE TABLE k(id INTEGER PRIMARY KEY, a INT, b AS (a * 2) VIRTUAL, c INT)`, 1)
			if err != nil {
				t.Fatal(err)
			}
			for i := int64(1); i <= 20; i++ {
				row := []Value{{Typ: Null}, {Typ: Int, I: 100 - i}, {Typ: Null}, {Typ: Int, I: i * 3}}
				if short {
					row = slices.Delete(row, 2, 3)
				}
				if err := bt.cut.add(uint64(i), row); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.Finish(); err != nil {
				t.Fatal(err)
			}
			check := func(cTop string) {
				t.Helper()
				wantGenRows(t, path, `SELECT id, b FROM k ORDER BY b DESC LIMIT 1`, "1,198")
				wantGenRows(t, path, `SELECT id, c FROM k ORDER BY c DESC LIMIT 2`, cTop)
				wantGenRows(t, path, `SELECT count(*) FROM (SELECT DISTINCT b FROM k)`, "20")
				wantGenRows(t, path, `SELECT c, b FROM k GROUP BY c ORDER BY c LIMIT 1`, "3,198")
				wantGenRows(t, path, `SELECT a FROM k GROUP BY a ORDER BY b DESC LIMIT 1`, "99")
				wantGenRows(t, path, `SELECT count(*) FROM k p JOIN k q ON q.b = p.a + p.a`, "20")
				wantGenRows(t, path, `SELECT count(*) FROM k p JOIN k q ON q.c = p.c`, "20")
				wantGenRows(t, path, `SELECT sum(b) FROM k`, "3580")
			}
			check("20,60;19,57")
			wantGenRows(t, path, `SELECT c, count(*) FROM k GROUP BY c ORDER BY c DESC LIMIT 1`, "60,1")
			wantGenRows(t, path, `SELECT min(b), max(b), count(b) FROM k`, "160,198,20")
			wantGenRows(t, path, `SELECT max(c), min(c) FROM k WHERE a < 95`, "60,18")
			execDB(t, path, `UPDATE k SET c = c + 1 WHERE id = 20`)
			check("20,61;19,57")
			execDB(t, path, `VACUUM`)
			check("20,61;19,57")
		})
	}
}

// A segment built from rows holding the error of a VIRTUAL column's new parse,
// as one of a file an old build wrote is rebuilt (legacy_concat.go): that cell
// is not the column's value, which here the expression computes for every row.
func TestVirtualGeneratedErrorCellNotValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "e.musq")
	b, err := NewBuilder(path)
	if err != nil {
		t.Fatal(err)
	}
	bt, err := b.Table("k", `CREATE TABLE k(id INTEGER PRIMARY KEY, a INT, b AS (a * 2) VIRTUAL)`, 1)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 20; i++ {
		cell := Value{Typ: Int, I: (100 - i) * 2}
		if i == 5 {
			cell = Value{Typ: valueGenErr, S: []byte("boom")}
		}
		if err := bt.Add(i, []Value{{Typ: Null}, {Typ: Int, I: 100 - i}, cell}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	wantGenRows(t, path, `SELECT min(b), max(b), count(b), sum(b) FROM k`, "160,198,20,3580")
	wantGenRows(t, path, `SELECT count(*) FROM k WHERE b > 185`, "7")
	wantGenRows(t, path, `SELECT id, b FROM k ORDER BY b DESC LIMIT 1 OFFSET 4`, "5,190")
}

// A conversion hands the Builder stored rows, and it writes them at full width,
// each VIRTUAL cell computed, so the columnar paths answer from the cells as
// they do for a table created here. g's cell is NULL for the row whose g
// raises, and a read of g runs its loop (#705).
func TestVirtualGeneratedBuilderServed(t *testing.T) {
	if !JITEnabled() {
		t.Skip("the columnar paths are the JIT's")
	}
	path := filepath.Join(t.TempDir(), "b.musq")
	b, err := NewBuilder(path)
	if err != nil {
		t.Fatal(err)
	}
	bt, err := b.Table("k", `CREATE TABLE k(id INTEGER PRIMARY KEY, a INT, b AS (a * 2) VIRTUAL, c INT, j TEXT, g AS (json_extract(j, '$')) VIRTUAL, d AS (id + c) VIRTUAL)`, 1)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 300; i++ {
		j := fmt.Sprint(i)
		if i == 7 {
			j = "bad"
		}
		if err := bt.Add(i, []Value{{Typ: Null}, {Typ: Int, I: i % 50}, {Typ: Int, I: i * 3}, {Typ: Text, S: []byte(j)}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	served := func(q, want string) {
		t.Helper()
		before, declined := segFilterServed.Load(), segVirtualDeclined.Load()
		wantGenRows(t, path, q, want)
		if segFilterServed.Load() == before || segVirtualDeclined.Load() != declined {
			t.Fatalf("%s: not answered from the segments", q)
		}
	}
	served(`SELECT id, b FROM k ORDER BY b DESC, id LIMIT 2`, "49,98;99,98")
	served(`SELECT id, c FROM k ORDER BY c DESC LIMIT 1`, "300,900")
	served(`SELECT id, d FROM k ORDER BY d DESC LIMIT 1`, "300,1200")
	served(`SELECT count(*) FROM (SELECT DISTINCT b FROM k)`, "50")
	served(`SELECT a, sum(d) FROM k GROUP BY a ORDER BY a LIMIT 2`, "0,4200;1,3024")
	served(`SELECT sum(d) FROM k`, "180600")
	served(`SELECT count(*) FROM k WHERE d > 600`, "150")
	for _, q := range []string{
		`SELECT id FROM k ORDER BY g LIMIT 1`,
		`SELECT a, g FROM k GROUP BY a`,
	} {
		declined := segVirtualDeclined.Load()
		_, err := genRows(t, path, q)
		wantGenRaise(t, err, q)
		if segVirtualDeclined.Load() == declined {
			t.Fatalf("%s: g's NULL cell was taken for its value", q)
		}
	}
}
