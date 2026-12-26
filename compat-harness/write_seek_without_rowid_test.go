package compat

import (
	"fmt"
	"testing"
)

// TestWriteSeekWithoutRowidMatchesOracle: an UPDATE or DELETE of a WITHOUT ROWID
// table whose WHERE pins a column visits the rows C SQLite does, in its order: a
// trigger's log, RETURNING and an OR IGNORE collision each show it. The rows are
// written out of key order, so the order they were written in shows too.
func TestWriteSeekWithoutRowidMatchesOracle(t *testing.T) {
	const raise30 = `abs(p - 30 - 9223372036854775807 - 1) > 0`
	base := []string{
		`CREATE TABLE s(co INT, loc INT, p INT, q INT NOT NULL, u INT UNIQUE, PRIMARY KEY(co, loc DESC, p)) WITHOUT ROWID`,
		`CREATE TABLE n(k TEXT COLLATE NOCASE PRIMARY KEY, g INT, r REAL) WITHOUT ROWID`,
		`CREATE TABLE lg(i INTEGER PRIMARY KEY, w)`,
		`CREATE TRIGGER su AFTER UPDATE OF q ON s BEGIN INSERT INTO lg(w) VALUES('u' || new.co || '/' || new.loc || '/' || new.p); END`,
		`CREATE TRIGGER sd BEFORE DELETE ON s BEGIN INSERT INTO lg(w) VALUES('d' || old.co || '/' || old.loc || '/' || old.p); END`,
	}
	for i := range 90 {
		j := (i * 37) % 90
		base = append(base,
			fmt.Sprintf(`INSERT INTO s VALUES(%d, %d, %d, %d, %d)`, 1+j%2, j%3, j, j%11, 1000-j),
			fmt.Sprintf(`INSERT INTO n VALUES('Key%d', %d, %d)`, j, j%5, j%9))
	}
	for _, c := range []struct {
		name  string
		stmts []string
	}{
		{"update-whole-key", []string{`UPDATE s SET q = q - 1 WHERE co = 2 AND loc = 1 AND p = 7 RETURNING co, loc, p, q`}},
		{"update-key-prefix", []string{`UPDATE s SET q = q + 1 WHERE co = 1 AND loc = 2 RETURNING p, q`}},
		{"update-other-column", []string{`UPDATE s SET q = 0 WHERE q = 4 RETURNING co, loc, p`}},
		{"update-other-column-indexed", []string{`CREATE INDEX sq ON s(q, p DESC)`, `UPDATE s SET q = 0 WHERE q = 4 RETURNING co, loc, p`}},
		{"update-in-list", []string{`UPDATE s SET q = q + 20 WHERE q IN (7, 2, 5) RETURNING co, loc, p`}},
		{"update-moves-the-key", []string{`UPDATE s SET p = p + 100 WHERE loc = 1 RETURNING co, loc, p`}},
		{"update-subquery-key", []string{`UPDATE s SET q = 50 WHERE p = (SELECT max(p) FROM s) RETURNING co, loc, p`}},
		{"update-or-ignore-unique", []string{`UPDATE OR IGNORE s SET u = 5 WHERE loc = 0`}},
		{"update-or-ignore-unique-indexed", []string{`CREATE INDEX sq ON s(q, p DESC)`, `UPDATE OR IGNORE s SET u = 5 WHERE q IN (6, 3)`}},
		{"update-or-replace-unique", []string{`UPDATE OR REPLACE s SET u = 5 WHERE loc = 0`}},
		{"update-collated-key", []string{`UPDATE n SET g = 9 WHERE k = 'kEY41' RETURNING k, g, r`}},
		{"update-binary-term-on-collated-key", []string{`UPDATE n SET g = 9 WHERE k = 'kEY41' COLLATE BINARY RETURNING k`}},
		{"update-text-for-a-number", []string{`UPDATE n SET g = 9 WHERE r = '4' RETURNING k, r`}},
		{"update-no-row", []string{`UPDATE s SET q = 1 WHERE co = 9 AND loc = 1 RETURNING p`}},
		{"update-null", []string{`UPDATE s SET q = 1 WHERE q = NULL RETURNING p`}},
		// abs() overflows on the row p = 30 alone (q = 8, co = 1): an error only
		// where C's plan tests the term on that row.
		{"update-raising-term-on-a-row-sought", []string{`UPDATE s SET q = 1 WHERE co = 1 AND ` + raise30}},
		{"update-raising-term-on-a-row-not-sought", []string{`UPDATE s SET q = 1 WHERE ` + raise30 + ` AND co = 2`}},
		{"update-raising-term-indexed", []string{`CREATE INDEX sq ON s(q)`, `UPDATE s SET q = 1 WHERE ` + raise30 + ` AND q IN (1, 7)`}},
		{"update-raising-term-no-index", []string{`UPDATE s SET q = 1 WHERE ` + raise30 + ` AND q = 7`}},
		{"delete-raising-term-indexed", []string{`CREATE INDEX sq ON s(q)`, `DELETE FROM s WHERE ` + raise30 + ` AND q IN (1, 7)`}},
		// Undone, a row the transaction had already written is what it wrote.
		{"update-rolled-back-to-a-savepoint", []string{`BEGIN`, `UPDATE n SET g = 3 WHERE k IN ('key41', 'key7', 'key60')`,
			`SAVEPOINT a`, `UPDATE n SET g = 50 WHERE g = 3`, `ROLLBACK TO a`, `SELECT * FROM n ORDER BY k`, `COMMIT`,
			`UPDATE n SET g = 51 WHERE g = 3`}},
		// A UNIQUE key the write leaves as it was is not looked up again; one it
		// respells or moves is.
		{"update-respells-the-key", []string{`UPDATE n SET k = upper(k), g = 9 WHERE g = 2 RETURNING k`}},
		{"update-takes-another-row's-key", []string{`UPDATE n SET k = 'KEY7' WHERE k = 'key41'`}},
		{"update-takes-another-row's-unique", []string{`UPDATE s SET u = 993 WHERE co = 1 AND loc = 0 AND p = 12`}},
		{"upsert-other-column", []string{`INSERT INTO n VALUES('kEY41', 1, 1), ('new', 2, 2) ON CONFLICT(k) DO UPDATE SET g = 99 RETURNING k, g, r`}},
		{"upsert-moves-the-key", []string{`INSERT INTO n VALUES('kEY41', 1, 1) ON CONFLICT(k) DO UPDATE SET k = 'key7' RETURNING k, g, r`}},
		{"delete-whole-key", []string{`DELETE FROM s WHERE co = 1 AND loc = 0 AND p = 12 RETURNING q`}},
		{"delete-key-prefix", []string{`DELETE FROM s WHERE co = 1 AND loc = 0 RETURNING p`}},
		{"delete-other-column", []string{`DELETE FROM n WHERE g = '3' AND k < 'key5' RETURNING k`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			stmts := append(append([]string(nil), base...), c.stmts...)
			// Again, over what the first run wrote.
			stmts = append(stmts, c.stmts[len(c.stmts)-1],
				`SELECT * FROM lg`, `SELECT * FROM s ORDER BY co, loc DESC, p`, `SELECT * FROM n ORDER BY k`)
			cfaDiffer(t, "writeseekwr/"+c.name, stmts)
		})
	}
}
