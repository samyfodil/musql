package engine

import (
	"fmt"
	"testing"
)

// TestSemiJoinCountMatchesTheLoop: count(*) under a correlated EXISTS over a
// rowid equality, answered as a semi-join over column blocks, must equal the
// loop's answer -- and must be SERVED for the shapes it claims and decline the
// rest, so a decline cannot pass as a match.
func TestSemiJoinCountMatchesTheLoop(t *testing.T) {
	stmts := []string{
		`CREATE TABLE t (id INTEGER PRIMARY KEY, bid INTEGER, k INTEGER, mixed, n INTEGER)`,
		`CREATE TABLE b (id INTEGER PRIMARY KEY, w REAL, s TEXT)`,
		`CREATE TABLE sparse (id INTEGER PRIMARY KEY, v INTEGER)`,
		`CREATE TABLE e (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE bc (id INTEGER PRIMARY KEY, v INTEGER, nv INTEGER, w REAL, mv, u INTEGER)`,
		`CREATE INDEX bc_v ON bc(v)`,
		`CREATE INDEX bc_nv ON bc(nv)`,
		`CREATE INDEX bc_mv ON bc(mv)`,
		`CREATE TABLE nk (v INTEGER, w REAL)`,
		`CREATE INDEX nk_v ON nk(v)`,
	}
	for i := 0; i < 3000; i++ {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO b VALUES (%d, %d.5, 's%d')`, i*2-500, i%9, i%17))
		nv, mv := fmt.Sprint((i%1700)*3-500), fmt.Sprint(i*2-500)
		if i%13 == 0 {
			nv = "NULL"
		}
		if i%101 == 0 {
			mv = fmt.Sprintf("'%d'", i*2-500)
		}
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO bc VALUES (%d, %d, %s, %d.5, %s, %d)`, i+1, (i%1500)*4-500, nv, i%9, mv, i*2-500))
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO nk VALUES (%d, %d.5)`, (i%2100)*3-400, i%9))
	}
	for i := 0; i < 200; i++ {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO sparse VALUES (%d, %d)`, int64(i)*1_000_000_007-50, i))
	}
	for i := 1; i <= 5000; i++ {
		mixed := fmt.Sprintf("%d", i%4000)
		if i%7 == 0 {
			mixed = fmt.Sprintf("'%d'", i%4000)
		}
		n := fmt.Sprintf("%d", i%3000)
		if i%11 == 0 {
			n = "NULL"
		}
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO t VALUES (%d, %d, %d, %s, %s)`, i, (i*37)%7000-600, i%5, mixed, n))
	}
	p := newSegPair(t, stmts...)
	iv := func(i int64) Value { return Value{Typ: Int, I: i} }
	cases := []struct {
		sql    string
		args   []Value
		served bool
	}{
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid)`, nil, true},
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid AND b.id < ?)`, []Value{iv(1000)}, true},
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE t.bid = b.id AND b.w > 4.5)`, nil, true},
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid AND b.s > 's5')`, nil, true},
		{`SELECT count(*) FROM t WHERE k <> 2 AND EXISTS (SELECT 1 FROM b WHERE b.id = t.bid) AND bid > 100`, nil, true},
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid) AND id > 100`, nil, false}, // the rowid alias in the outer filter
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid) AND EXISTS (SELECT 1 FROM b WHERE b.id = t.id AND b.w < 3)`, nil, true},
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.id)`, nil, true},                               // outer key is the rowid
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM e WHERE e.id = t.bid)`, nil, false},                             // empty inner: no segments to read
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM sparse WHERE sparse.id = t.bid * 1000000007 - 50)`, nil, false}, // an expression key
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.mixed)`, nil, false},                           // a TEXT value in the key
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.n)`, nil, false},                               // NULLs in the key
		{`SELECT count(*) FROM t WHERE NOT EXISTS (SELECT 1 FROM b WHERE b.id = t.bid)`, nil, true},                          // anti-join
		{`SELECT count(*) FROM t WHERE NOT EXISTS (SELECT 1 FROM b WHERE b.id = t.bid AND b.w > 4.5) AND k = 1`, nil, true},
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid) AND NOT EXISTS (SELECT 1 FROM b WHERE b.id = t.id)`, nil, true},
		{`SELECT count(*) FROM t WHERE NOT EXISTS (SELECT 1 FROM b WHERE b.id = t.n)`, nil, false}, // NULL keys: NOT EXISTS is true for them
		// IN over a rowid subquery: the semi-join (segInAsSemi).
		{`SELECT count(*) FROM t WHERE bid IN (SELECT id FROM b WHERE id < ?)`, []Value{iv(1000)}, true},
		{`SELECT count(*) FROM t WHERE bid NOT IN (SELECT id FROM b WHERE w > 4.5)`, nil, true},
		{`SELECT count(*) FROM t WHERE k = 1 AND id IN (SELECT id FROM b)`, nil, true},
		// IN over any other column: the hashed set (in_hash.go).
		{`SELECT count(*) FROM t WHERE bid IN (SELECT w * 2 FROM b)`, nil, true},
		{`SELECT count(*) FROM t WHERE k IN (SELECT length(s) FROM b WHERE w < 3)`, nil, true},
		{`SELECT count(*) FROM t WHERE bid NOT IN (SELECT CASE WHEN id = 4 THEN NULL ELSE id END FROM b)`, nil, true},                    // a NULL in the set
		{`SELECT count(*) FROM t WHERE n IN (SELECT id FROM b)`, nil, false},                                                             // NULLs in the probe column
		{`SELECT count(*) FROM t WHERE bid IN (SELECT id FROM b WHERE b.w > t.k)`, nil, false},                                           // correlated
		{`SELECT count(*) FROM t WHERE (bid, k) IN (SELECT id, 1 FROM b)`, nil, false},                                                   // a row value
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid AND b.id < ?)`, []Value{{Typ: Float, F: 10.5}}, false}, // a REAL bound on the rowid
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid AND b.id < ?)`, []Value{{Typ: Null}}, false},
		// sum(<column>) over the same rows.
		{`SELECT sum(k) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid)`, nil, true},
		{`SELECT sum(bid) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid AND b.w > 4.5) AND k <> 3`, nil, true},
		{`SELECT sum(bid) FROM t WHERE NOT EXISTS (SELECT 1 FROM b WHERE b.id = t.bid AND b.w > 4.5)`, nil, true},
		{`SELECT sum(k) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid AND b.id < ?)`, []Value{iv(-100000)}, true}, // no row: NULL
		{`SELECT sum(k) FROM t WHERE bid IN (SELECT id FROM b WHERE id < ?)`, []Value{iv(1000)}, true},
		{`SELECT sum(k) FROM t WHERE bid IN (SELECT w * 2 FROM b)`, nil, true},
		{`SELECT sum(n) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid)`, nil, false},     // NULLs in the summed column
		{`SELECT sum(mixed) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid)`, nil, false}, // TEXT in it
		{`SELECT sum(k) FROM t WHERE EXISTS (SELECT 1 FROM e WHERE e.id = t.bid)`, nil, false},
		// An indexed INTEGER column of the inner table as the key: repeated
		// values, NULLs, and a TEXT value.
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM bc WHERE bc.v = t.bid)`, nil, true},
		{`SELECT sum(k) FROM t WHERE EXISTS (SELECT 1 FROM bc WHERE bc.v = t.bid AND bc.w > 4.5)`, nil, true},
		{`SELECT sum(bid) FROM t WHERE NOT EXISTS (SELECT 1 FROM bc WHERE t.bid = bc.v)`, nil, true},
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM bc WHERE bc.nv = t.bid)`, nil, true},
		{`SELECT count(*) FROM t WHERE NOT EXISTS (SELECT 1 FROM bc WHERE bc.nv = t.bid)`, nil, true},
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM bc WHERE bc.mv = t.bid)`, nil, false},
		{`SELECT sum(k) FROM t WHERE bid IN (SELECT v FROM bc)`, nil, true},
		{`SELECT sum(k) FROM t WHERE bid NOT IN (SELECT v FROM bc WHERE w < 3)`, nil, true},
		{`SELECT count(*) FROM t WHERE bid IN (SELECT nv FROM bc)`, nil, true},
		{`SELECT count(*) FROM t WHERE bid NOT IN (SELECT nv FROM bc)`, nil, true},                    // a NULL in the set: no row
		{`SELECT count(*) FROM t WHERE bid NOT IN (SELECT nv FROM bc WHERE id % 13 <> 1)`, nil, true}, // and with the rows holding them filtered out
		{`SELECT count(*) FROM t WHERE bid NOT IN (SELECT nv FROM bc WHERE w > 100)`, nil, true},      // an empty set
		{`SELECT count(*) FROM t WHERE bid IN (SELECT mv FROM bc)`, nil, true},
		{`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM bc WHERE bc.u = t.bid)`, nil, true}, // an automatic index
		// An inner table with no INTEGER PRIMARY KEY.
		{`SELECT sum(k) FROM t WHERE EXISTS (SELECT 1 FROM nk WHERE nk.v = t.bid AND nk.w < 5)`, nil, true},
		{`SELECT count(*) FROM t WHERE NOT EXISTS (SELECT 1 FROM nk WHERE nk.v = t.bid)`, nil, true},
		{`SELECT sum(bid) FROM t WHERE bid IN (SELECT v FROM nk WHERE w > 2)`, nil, true},
		{`SELECT count(*) FROM t WHERE id IN (SELECT rowid FROM nk WHERE w > 2)`, nil, true},
		{`SELECT count(*) FROM t WHERE bid NOT IN (SELECT rowid FROM nk)`, nil, true},
	}
	// A sparse inner table, served through the map rather than the bitmap.
	sparseStmts := []string{`CREATE TABLE o (id INTEGER PRIMARY KEY, sid INTEGER)`, `CREATE TABLE sp (id INTEGER PRIMARY KEY, v INTEGER)`}
	for i := 0; i < 300; i++ {
		sparseStmts = append(sparseStmts, fmt.Sprintf(`INSERT INTO sp VALUES (%d, %d)`, int64(i)*1_000_000_007-50, i%3))
		sparseStmts = append(sparseStmts, fmt.Sprintf(`INSERT INTO o VALUES (%d, %d)`, i+1, int64(i%400)*1_000_000_007-50))
	}
	sp := newSegPair(t, sparseStmts...)

	check := func(stage string, p *segPair, sql string, args []Value, served bool) {
		_, want, err := p.plain(sql, args...)
		if err != nil {
			t.Fatalf("%s %s plain: %v", stage, sql, err)
		}
		ResetSegFilterCountersForTest()
		_, got, err := p.fast(sql, args...)
		if err != nil {
			t.Fatalf("%s %s fast: %v", stage, sql, err)
		}
		n, _ := SegFilterCountersForTest()
		if g, w := fmt.Sprint(typedRows(got)), fmt.Sprint(typedRows(want)); g != w {
			t.Errorf("%s %s %v: semi-join %s, loop %s", stage, sql, args, g, w)
		}
		if JITEnabled() && (n > 0) != served {
			t.Errorf("%s %s %v: served=%d, want %v", stage, sql, args, n, served)
		}
	}
	for _, c := range cases {
		check("segments", p, c.sql, c.args, c.served)
	}
	check("sparse", sp, `SELECT count(*) FROM o WHERE EXISTS (SELECT 1 FROM sp WHERE sp.id = o.sid AND sp.v = 1)`, nil, true)
	// Log rows on either side decline, and the loop answers.
	p.delta(`INSERT INTO b VALUES (99999, 1.5, 'x')`, `UPDATE t SET bid = 99999 WHERE id = 3`)
	for _, c := range cases[:3] {
		check("with log", p, c.sql, c.args, false)
	}
}

// TestSemiJoinSumOverflowDeclines: a sum under a semi-join whose magnitudes
// could overflow in some order of addition is left to the loop, which raises C
// SQLite's "integer overflow" or answers, as the order it adds in decides.
func TestSemiJoinSumOverflowDeclines(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE t (id INTEGER PRIMARY KEY, bid INTEGER, v INTEGER)`,
		`CREATE TABLE b (id INTEGER PRIMARY KEY)`,
		`INSERT INTO b VALUES (1), (2), (3)`,
		`INSERT INTO t VALUES (1, 1, 9223372036854775807), (2, 2, 1), (3, 3, -9223372036854775807), (4, 9, 5)`)
	for _, q := range []string{
		`SELECT sum(v) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid)`,
		`SELECT sum(v) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.id = t.bid AND b.id < 3)`,
		`SELECT sum(v) FROM t WHERE NOT EXISTS (SELECT 1 FROM b WHERE b.id = t.bid AND b.id = 2)`,
	} {
		_, want, werr := p.plain(q)
		ResetSegFilterCountersForTest()
		_, got, gerr := p.fast(q)
		n, _ := SegFilterCountersForTest()
		if fmt.Sprint(typedRows(got), gerr) != fmt.Sprint(typedRows(want), werr) {
			t.Errorf("%s: semi-join %v %v, loop %v %v", q, typedRows(got), gerr, typedRows(want), werr)
		}
		if n > 0 {
			t.Errorf("%s: served by the semi-join", q)
		}
	}
}
