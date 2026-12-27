package compat

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// writeKeyLookupSchema holds a key of every kind, and an ask table whose
// triggers write to seen what they find under the key they are asked for: in a
// WHEN, in a SELECT, in an EXISTS, an IN and a LIMIT 1 of the body, and in the
// WHERE of a body's own UPDATE and DELETE.
var writeKeyLookupSchema = []string{
	`CREATE TABLE r(id INTEGER PRIMARY KEY, k INT UNIQUE, s TEXT COLLATE NOCASE UNIQUE, any UNIQUE, state TEXT)`,
	`CREATE TABLE w(k INTEGER PRIMARY KEY, state TEXT) WITHOUT ROWID`,
	`CREATE TABLE two(a INT, b TEXT, state TEXT, PRIMARY KEY(a, b)) WITHOUT ROWID`,
	`CREATE TABLE n(s TEXT COLLATE NOCASE PRIMARY KEY, state TEXT) WITHOUT ROWID`,
	`CREATE TABLE ask(p, q)`,
	`CREATE TABLE seen(at TEXT, a, b, c, d, e)`,
	`CREATE TABLE tally(k INT UNIQUE, n INT)`,
	`INSERT INTO tally WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM c WHERE i < 90) SELECT i, 0 FROM c`,
	`CREATE TRIGGER sealed BEFORE INSERT ON ask WHEN (SELECT state FROM w WHERE k = NEW.p) = 'sealed' BEGIN SELECT RAISE(ABORT, 'SEALED'); END`,
	`CREATE TRIGGER look AFTER INSERT ON ask BEGIN
		INSERT INTO seen VALUES('by key', (SELECT state FROM r WHERE k = NEW.p), (SELECT state FROM r WHERE id = NEW.p), (SELECT state FROM w WHERE k = NEW.p),
			(SELECT state FROM two WHERE a = NEW.p AND b = NEW.q), (SELECT id FROM r WHERE any = NEW.p));
		INSERT INTO seen VALUES('by text', (SELECT state FROM r WHERE s = NEW.q), (SELECT state FROM n WHERE s = NEW.q), (SELECT state FROM n WHERE s = NEW.q COLLATE BINARY),
			(SELECT k FROM r WHERE any = NEW.q), (SELECT group_concat(b) FROM (SELECT b FROM two WHERE a = NEW.p ORDER BY b)));
		INSERT INTO seen VALUES('forms', EXISTS(SELECT 1 FROM w WHERE k = NEW.p), NEW.p IN (SELECT k FROM r WHERE k = NEW.p), (SELECT state FROM w WHERE k = NEW.p LIMIT 1),
			(SELECT count(*) FROM w WHERE k BETWEEN NEW.p AND NEW.p + 3), (SELECT count(*) FROM r WHERE k IN (NEW.p, NEW.p + 1)));
		INSERT INTO seen SELECT 'select', k, state, NULL, NULL, NULL FROM w WHERE k = NEW.p;
		UPDATE tally SET n = n + 1 WHERE k = NEW.p AND EXISTS(SELECT 1 FROM w WHERE k = NEW.p);
		DELETE FROM two WHERE a = NEW.p AND (SELECT state FROM w WHERE k = NEW.p) = 'gone';
		DELETE FROM tally WHERE k > 80 AND EXISTS(SELECT 1 FROM tally AS t WHERE t.k = tally.k - 1);
	END`,
	`CREATE TRIGGER moved AFTER UPDATE OF k ON w BEGIN
		INSERT INTO seen VALUES('moved', OLD.k, (SELECT state FROM w WHERE k = OLD.k), NEW.k, (SELECT state FROM w WHERE k = NEW.k), (SELECT count(*) FROM w)); END`,
	`CREATE TRIGGER leaving BEFORE DELETE ON w BEGIN INSERT INTO seen VALUES('leaving', OLD.k, (SELECT state FROM w WHERE k = OLD.k), NULL, NULL, NULL); END`,
	`CREATE TRIGGER left AFTER DELETE ON w BEGIN INSERT INTO seen VALUES('left', OLD.k, (SELECT state FROM w WHERE k = OLD.k), NULL, NULL, NULL); END`,
}

var writeKeyLookupDump = []string{
	`SELECT * FROM seen ORDER BY rowid`, `SELECT * FROM r ORDER BY id`, `SELECT * FROM w ORDER BY k`,
	`SELECT * FROM two ORDER BY a, b`, `SELECT * FROM n ORDER BY s`, `SELECT * FROM tally ORDER BY k`,
}

func writeKeyLookupRows(rows int, merged bool) []string {
	from := fmt.Sprintf(` FROM (WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < %d) SELECT i FROM c)`, rows)
	out := append(append([]string(nil), writeKeyLookupSchema...),
		`INSERT INTO r SELECT i, i * 2, 'Key' || i, CASE i % 3 WHEN 0 THEN i WHEN 1 THEN CAST(i AS TEXT) ELSE i + 0.5 END, 'old'`+from,
		`INSERT INTO w SELECT i, 'old'`+from,
		`INSERT INTO two SELECT i / 3, 'Key' || i, 'old'`+from,
		`INSERT INTO n SELECT 'Key' || i, 'old'`+from)
	if merged {
		out = append(out, `VACUUM`)
	}
	return out
}

// TestAWriteFindsTheRowItWroteByItsKey: a trigger and a subquery of a write
// look up by key a row the same transaction inserted, updated, deleted, put
// back, moved to another key, and rolled back to a savepoint, and find what C
// SQLite finds.
func TestAWriteFindsTheRowItWroteByItsKey(t *testing.T) {
	for _, merged := range []bool{false, true} {
		for _, rows := range []int{3, 600} {
			stmts := append(writeKeyLookupRows(rows, merged),
				`BEGIN IMMEDIATE`,
				`INSERT INTO w VALUES(5000, 'draft')`, `INSERT INTO r VALUES(5000, 5000, 'Five', '5000', 'draft')`,
				`INSERT INTO two VALUES(5000, 'x', 'draft'), (5000, 'y', 'draft')`, `INSERT INTO n VALUES('Five', 'draft')`,
				`INSERT INTO ask VALUES(5000, 'x')`, `INSERT INTO ask VALUES('5000', 'FIVE')`, `INSERT INTO ask VALUES(5000.0, 'five ')`,
				`INSERT INTO ask VALUES(x'35303030', x'46697665')`, `INSERT INTO ask VALUES(NULL, NULL)`, `INSERT INTO ask VALUES(1, 'key1')`,
				`SAVEPOINT a`,
				`UPDATE w SET state = 'sealed' WHERE k = 5000`, `UPDATE r SET state = 'sealed' WHERE k = 5000`,
				`INSERT INTO ask VALUES(5000, 'x')`, `INSERT INTO ask VALUES('5000', 'x')`,
				`INSERT INTO seen SELECT 'class', (SELECT state FROM w WHERE k = '5000'), (SELECT state FROM r WHERE k = ' 5000.0'), (SELECT id FROM r WHERE any = 5000), (SELECT id FROM r WHERE any = '5000'), (SELECT state FROM r WHERE s = x'46697665')`,
				`UPDATE tally SET n = n + 1000 WHERE k = 1 AND (SELECT state FROM w WHERE k = '5000') = 'sealed'`,
				`SAVEPOINT b`,
				`DELETE FROM w WHERE k = 5000`, `DELETE FROM r WHERE k = 5000`, `INSERT INTO ask VALUES(5000, 'five')`,
				`INSERT INTO w VALUES(5000, 'back')`, `INSERT INTO r VALUES(6000, 5000, 'FIVE', 5000, 'back')`, `INSERT INTO ask VALUES(5000, 'five')`,
				`UPDATE w SET k = 5001 WHERE k = 5000`, `UPDATE r SET k = 5001, s = 'Six' WHERE k = 5000`,
				`INSERT INTO ask VALUES(5000, 'five')`, `INSERT INTO ask VALUES(5001, 'SIX')`,
				`ROLLBACK TO b`, `INSERT INTO ask VALUES(5000, 'five')`, `INSERT INTO ask VALUES(5001, 'six')`,
				`ROLLBACK TO a`, `INSERT INTO ask VALUES(5000, 'five')`,
				`UPDATE w SET k = k + 10000 WHERE k <= 2`, `INSERT INTO ask VALUES(1, 'key1')`, `INSERT INTO ask VALUES(10001, 'key1')`,
				`ALTER TABLE w ADD COLUMN more INT DEFAULT 7`, `INSERT INTO ask VALUES(3, 'key3')`,
				`INSERT INTO seen SELECT 'more', k, more, state, NULL, NULL FROM w WHERE k = 5000`,
				`INSERT INTO seen SELECT 'more', count(*), more, NULL, NULL, NULL FROM w WHERE more = 7`,
				`COMMIT`,
				`INSERT INTO ask VALUES(5000, 'five')`,
				`BEGIN`, `DELETE FROM w WHERE k = 5000`, `INSERT INTO ask VALUES(5000, 'x')`, `ROLLBACK`, `INSERT INTO ask VALUES(5000, 'x')`)
			cfaDiffer(t, fmt.Sprintf("write key lookup/merged=%v/%d rows", merged, rows), append(stmts, writeKeyLookupDump...))
		}
	}
}

// TestKeyLookupsOfRandomWritesMatchOracle: the same over random writes,
// savepoints and lookups, over few enough keys that most are ones the
// transaction has just written, moved or taken away.
func TestKeyLookupsOfRandomWritesMatchOracle(t *testing.T) {
	for seed := range uint64(8) {
		r := rand.New(rand.NewPCG(seed, 23))
		rows := []int{10, 400}[seed/2%2]
		stmts := writeKeyLookupRows(rows, seed%2 == 0)
		key := func() int {
			if r.IntN(3) == 0 {
				return 1 + r.IntN(rows)
			}
			return rows + r.IntN(30)
		}
		// The same key as another class: its REAL, its text.
		as := func(k int) string {
			return fmt.Sprintf([]string{`%d`, `%d`, `%d.0`, `'%d'`, `' %d'`}[r.IntN(5)], k)
		}
		or := func() string { return []string{"", " OR IGNORE", " OR REPLACE"}[r.IntN(3)] }
		state := func() string { return []string{`'draft'`, `'sealed'`, `'gone'`, `NULL`}[r.IntN(4)] }
		for range 500 {
			k, j := key(), key()
			stmts = append(stmts, []string{
				fmt.Sprintf(`INSERT%s INTO w VALUES(%d, %s)`, or(), k, state()),
				fmt.Sprintf(`INSERT%s INTO r VALUES(NULL, %d, 'kEY%d', %s, %s)`, or(), k, j, as(k), state()),
				fmt.Sprintf(`INSERT%s INTO two VALUES(%d, 'Key%d', %s)`, or(), k, j, state()),
				fmt.Sprintf(`INSERT%s INTO n VALUES('KEY%d', %s)`, or(), k, state()),
				fmt.Sprintf(`UPDATE w SET state = %s WHERE k = %s`, state(), as(k)),
				fmt.Sprintf(`UPDATE%s w SET k = %d WHERE k = %d`, or(), j, k),
				fmt.Sprintf(`UPDATE%s r SET k = %d, s = 'Key%d', any = %s WHERE k = %s`, or(), j, j, as(j), as(k)),
				fmt.Sprintf(`UPDATE%s n SET s = 'key%d' WHERE s = 'KEY%d'`, or(), j, k),
				fmt.Sprintf(`DELETE FROM w WHERE k = %d`, k),
				fmt.Sprintf(`DELETE FROM r WHERE any = %s`, as(k)),
				fmt.Sprintf(`DELETE FROM n WHERE s = 'key%d'`, k),
				fmt.Sprintf(`INSERT INTO ask VALUES(%s, 'KEY%d')`, as(k), j), fmt.Sprintf(`INSERT INTO ask VALUES(%s, 'Key%d')`, as(k), k),
				fmt.Sprintf(`INSERT INTO ask VALUES(%d, 'key%d')`, k, j), fmt.Sprintf(`INSERT INTO ask VALUES(%d, 'Key%d')`, k, j),
				fmt.Sprintf(`INSERT INTO ask VALUES(%d, 'k'), (%d, 'k'), (%d, 'k')`, k, j, k+1),
				fmt.Sprintf(`UPDATE tally SET n = n + 100 WHERE k = %d AND (SELECT state FROM w WHERE k = %s) = 'draft'`, k%90, as(k)),
				fmt.Sprintf(`DELETE FROM two WHERE a = %d AND a IN (SELECT k FROM w WHERE k = %d AND state = 'gone')`, k, k),
				fmt.Sprintf(`INSERT INTO seen SELECT 'direct', k, s, any, state, (SELECT state FROM w WHERE w.k = r.k) FROM r WHERE s = 'KEY%d'`, k),
				fmt.Sprintf(`INSERT INTO tally VALUES(%d, 1) ON CONFLICT(k) DO UPDATE SET n = n + (SELECT count(*) FROM w WHERE k = %d) RETURNING n, (SELECT state FROM w WHERE w.k = tally.k)`, k%90, k),
				fmt.Sprintf(`SELECT state FROM w WHERE k = %s`, as(k)),
				`BEGIN`, `BEGIN IMMEDIATE`, `COMMIT`, `ROLLBACK`, `SAVEPOINT a`, `SAVEPOINT b`, `ROLLBACK TO a`, `ROLLBACK TO b`, `RELEASE a`,
				`INSERT INTO w SELECT k + 1000, state FROM w WHERE k > ` + fmt.Sprint(rows+20) + ` AND k < 1000`,
			}[r.IntN(31)])
		}
		cfaDiffer(t, fmt.Sprintf("random key lookups/%d", seed), append(stmts, writeKeyLookupDump...))
	}
}
