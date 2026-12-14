package compat

// Which rows an UPDATE changes can depend on the order it visits them: under
// OR IGNORE the first row to claim a UNIQUE key keeps it, and under OR FAIL the
// rows visited before the failing one stay changed. C visits in its one-pass
// plan's order where it runs one pass, and in rowid order where it does not
// (triggers, foreign keys, a changed rowid, a REPLACE handler, RETURNING).
// cfaDiffer, not differ: the shared worker runs a failing statement twice.

import "testing"

func TestUpdateConflictOrderMatchesOracle(t *testing.T) {
	base := []string{
		`CREATE TABLE t(a INTEGER, b, c TEXT, d TEXT COLLATE NOCASE, e REAL NOT NULL ON CONFLICT FAIL, f CHECK(f IS NOT 'bad'))`,
		`CREATE UNIQUE INDEX tc ON t(c) WHERE c IS NOT NULL`,
		`CREATE INDEX td ON t(d, a)`,
		`INSERT INTO t(rowid,a,b,c,d,e,f) VALUES(1,1,'p',NULL,'b',1,1),(2,2,'q',NULL,'c',2,2),(3,3,'r',NULL,'B',3,3),(4,2.5,'s',NULL,'',4,4),(5,5,'u',NULL,'z',5,5),(6,-1,'v',NULL,'',6,6),(7,2,'w',NULL,'',7,7)`,
	}
	dump := `SELECT rowid, a, b, quote(c), d, e, f FROM t ORDER BY rowid`
	with := func(extra ...string) []string {
		out := append([]string(nil), base...)
		out = append(out, extra...)
		return append(out, dump)
	}
	cases := []struct {
		name  string
		stmts []string
	}{
		{"or-ignore-unique", with(`UPDATE OR IGNORE t SET c=d, b='x' WHERE d < 'A'`)},
		{"or-fail-unique", with(`UPDATE OR FAIL t SET c=d, b='x' WHERE d < 'A'`)},
		{"or-replace-unique", with(`UPDATE OR REPLACE t SET c=d, b='x' WHERE d < 'A'`)},
		{"or-abort-unique", with(`UPDATE OR ABORT t SET c=d, b='x' WHERE d < 'A'`)},
		{"or-fail-not-null", with(`UPDATE OR FAIL t SET e=CASE WHEN a=2 THEN NULL ELSE e+10 END, b='x' WHERE d < 'A'`)},
		{"column-not-null-on-conflict-fail", with(`UPDATE t SET e=CASE WHEN a=2 THEN NULL ELSE e+10 END, b='x' WHERE d < 'A'`)},
		{"or-fail-check", with(`UPDATE OR FAIL t SET f=CASE WHEN a=2 THEN 'bad' ELSE f+10 END WHERE d < 'A'`)},
		{"or-ignore-check", with(`UPDATE OR IGNORE t SET f=CASE WHEN a=2 THEN 'bad' ELSE f+10 END WHERE d < 'A'`)},
		{"or-ignore-unique-descending", with(`DROP INDEX td`, `CREATE INDEX td ON t(d DESC, a DESC)`, `UPDATE OR IGNORE t SET c=d, b='x' WHERE d < 'A'`)},
		{"or-ignore-scan-index-assigned", with(`UPDATE OR IGNORE t SET c='k', d=d||'' WHERE d < 'A'`)},
		{"or-ignore-with-trigger", with(`CREATE TABLE lg(r)`, `CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO lg VALUES(new.rowid); END`,
			`UPDATE OR IGNORE t SET c=d, b='x' WHERE d < 'A'`, `SELECT * FROM lg`)},
		{"or-ignore-with-foreign-key", []string{
			`PRAGMA foreign_keys=ON`,
			`CREATE TABLE u(k INTEGER PRIMARY KEY, x UNIQUE, y INT, p REFERENCES u(k))`, `CREATE INDEX uy ON u(y)`,
			`INSERT INTO u VALUES(1,1,30,NULL),(2,2,10,1),(3,3,20,1)`,
			`UPDATE OR IGNORE u SET x=9, p=1 WHERE y > 5`,
			`SELECT * FROM u ORDER BY k`,
			`UPDATE OR IGNORE u SET x=8 WHERE y > 5`,
			`SELECT * FROM u ORDER BY k`,
		}},
		{"or-ignore-rowid-change", with(`UPDATE OR IGNORE t SET rowid=100, b='x' WHERE d < 'A'`)},
		{"or-ignore-returning", with(`UPDATE OR IGNORE t SET c=d, b='x' WHERE d < 'A' RETURNING rowid, c`)},
		{"or-ignore-after-analyze", with(`ANALYZE`, `UPDATE OR IGNORE t SET c=d, b='x' WHERE d < 'A'`)},
		{"or-ignore-rowid-range", with(`UPDATE OR IGNORE t SET c='k' WHERE rowid BETWEEN 2 AND 6`)},
		{"or-ignore-in-list", with(`UPDATE OR IGNORE t SET c='k' WHERE d IN ('z','c','b')`)},
		{"constraint-ignore-no-or", []string{
			`CREATE TABLE u(x UNIQUE ON CONFLICT IGNORE, y INT)`, `CREATE INDEX uy ON u(y)`,
			`INSERT INTO u VALUES(1,30),(2,10),(3,20)`, `UPDATE u SET x=9 WHERE y > 5`,
			`SELECT rowid, * FROM u ORDER BY rowid`,
		}},
		{"constraint-fail-no-or", []string{
			`CREATE TABLE u(x UNIQUE ON CONFLICT FAIL, y INT, z)`, `CREATE INDEX uy ON u(y)`,
			`INSERT INTO u VALUES(1,30,0),(2,10,0),(3,20,0)`, `UPDATE u SET x=9, z=1 WHERE y > 5`,
			`SELECT rowid, * FROM u ORDER BY rowid`,
		}},
	}
	// An equality on every key column visits its rows in rowid order, which
	// needs no sorting; an equality on a prefix, an IN list or a range does.
	// The row at rowid -9 is first in rowid order and last in index order.
	u := func(index, upd string, extra ...string) []string {
		return append(append([]string{
			`CREATE TABLE u(x UNIQUE, p INT, q INT, r)`, index,
			`INSERT INTO u(rowid,x,p,q,r) VALUES(5,1,1,1,'a'),(-3,2,1,1,'b'),(2,3,1,0,'c'),(9,4,1,1,'d'),(1,5,2,1,'e'),(-9,6,1,2,'f')`,
		}, extra...), upd, `SELECT rowid, * FROM u ORDER BY rowid`)
	}
	pq := `CREATE INDEX upq ON u(p, q)`
	cases = append(cases, []struct {
		name  string
		stmts []string
	}{
		{"eq-every-key-column", u(pq, `UPDATE OR IGNORE u SET x=90, r='z' WHERE p=1 AND q=1`)},
		{"eq-key-prefix", u(pq, `UPDATE OR IGNORE u SET x=90, r='z' WHERE p=1`)},
		{"eq-then-in", u(pq, `UPDATE OR IGNORE u SET x=90, r='z' WHERE p=1 AND q IN (2,1)`)},
		{"eq-then-range", u(pq, `UPDATE OR IGNORE u SET x=90, r='z' WHERE p=1 AND q>0`)},
		{"in-leading", u(pq, `UPDATE OR IGNORE u SET x=90, r='z' WHERE p IN (2,1) AND q>=1`)},
		{"eq-then-in-desc", u(`CREATE INDEX upq ON u(p, q DESC)`, `UPDATE OR IGNORE u SET x=90, r='z' WHERE p=1 AND q IN (0,1)`,
			`INSERT INTO u(rowid,x,p,q,r) VALUES(-20,7,1,0,'g')`)},
		{"eq-every-key-column-or-fail", u(pq, `UPDATE OR FAIL u SET x=90, r='z' WHERE p=1 AND q=1`)},
		{"eq-every-key-column-reversed", u(pq, `UPDATE OR IGNORE u SET x=90, r='z' WHERE p=1 AND q=1`, `PRAGMA reverse_unordered_selects=ON`)},
		{"eq-every-key-column-nocase", with(`DROP INDEX td`, `CREATE INDEX td ON t(d)`,
			`UPDATE OR IGNORE t SET c='k', b='x' WHERE d=''`, `UPDATE OR IGNORE t SET c='m', b='y' WHERE d='B'`)},
		{"eq-key-prefix-nocase", with(`UPDATE OR IGNORE t SET c='k', b='x' WHERE d=''`)},
		{"in-real-and-ipk-key", []string{
			`CREATE TABLE w(id INTEGER PRIMARY KEY, x UNIQUE, e REAL, f)`, `CREATE INDEX we ON w(e, id)`,
			`INSERT INTO w VALUES(4,1,2,'a'),(10,2,1.5,'b'),(8,3,2.0,'c'),(1,4,3,'d')`,
			`UPDATE OR IGNORE w SET x=9, f='z' WHERE e IN (2, 1.5)`,
			`SELECT * FROM w ORDER BY id`,
		}},
	}...)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfaDiffer(t, "updconflictorder/"+c.name, c.stmts)
		})
	}
}
