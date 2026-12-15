package compat

// The WITHOUT ROWID counterpart of the rowid UPDATE conflict-order cases: which
// rows an UPDATE OR IGNORE keeps, or an UPDATE OR FAIL changes before it stops,
// depends on the order it visits them. Under a one-pass plan C visits in the
// WHERE scan's order (an index when one drives it); under two passes it walks
// an ephemeral index keyed by the PRIMARY KEY.
// cfaDiffer, not differ: the shared worker runs a failing statement twice.

import "testing"

func TestUpdateConflictOrderWithoutRowidMatchesOracle(t *testing.T) {
	base := []string{
		`CREATE TABLE t(k INTEGER PRIMARY KEY, a INTEGER, b, c TEXT, d TEXT COLLATE NOCASE, e REAL NOT NULL ON CONFLICT FAIL, f CHECK(f IS NOT 'bad')) WITHOUT ROWID`,
		`CREATE UNIQUE INDEX tc ON t(c) WHERE c IS NOT NULL`,
		`CREATE INDEX td ON t(d, a)`,
		`INSERT INTO t(k,a,b,c,d,e,f) VALUES(1,1,'p',NULL,'b',1,1),(2,2,'q',NULL,'c',2,2),(3,3,'r',NULL,'B',3,3),(4,2.5,'s',NULL,'',4,4),(5,5,'u',NULL,'z',5,5),(6,-1,'v',NULL,'',6,6),(7,2,'w',NULL,'',7,7)`,
	}
	dump := `SELECT k, a, b, quote(c), d, e, f FROM t ORDER BY k`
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
		{"or-ignore-no-where", with(`UPDATE OR IGNORE t SET c=d, b='x'`)},
		{"or-ignore-pk-range", with(`UPDATE OR IGNORE t SET c='k' WHERE k BETWEEN 2 AND 6`)},
		{"or-ignore-in-list", with(`UPDATE OR IGNORE t SET c='k' WHERE d IN ('z','c','b')`)},
		{"or-ignore-pk-change", with(`UPDATE OR IGNORE t SET k=k+100, c=d WHERE d < 'A'`)},
		{"or-ignore-with-trigger", with(`CREATE TABLE lg(r)`, `CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO lg VALUES(new.k); END`,
			`UPDATE OR IGNORE t SET c=d, b='x' WHERE d < 'A'`, `SELECT * FROM lg`)},
		{"or-ignore-returning", with(`UPDATE OR IGNORE t SET c=d, b='x' WHERE d < 'A' RETURNING k, c`)},
		{"or-ignore-after-analyze", with(`ANALYZE`, `UPDATE OR IGNORE t SET c=d, b='x' WHERE d < 'A'`)},
		{"or-ignore-not-indexed", with(`UPDATE OR IGNORE t NOT INDEXED SET c=d, b='x'`)},
		{"select-partial-index-order", with(`SELECT group_concat(k) FROM t WHERE c IS NOT NULL OR d < 'A'`,
			`UPDATE t SET c=k WHERE k > 4`, `SELECT group_concat(k) FROM t WHERE c IS NOT NULL AND c > 0`)},
		{"unique-before-pk", []string{
			`CREATE TABLE u(a, x UNIQUE, y INT, PRIMARY KEY(a)) WITHOUT ROWID`, `CREATE INDEX uy ON u(y)`,
			`INSERT INTO u VALUES('a',1,30),('b',2,10),('c',3,20)`,
			`UPDATE OR IGNORE u SET x=9 WHERE y > 5`, `SELECT * FROM u ORDER BY a`,
			`UPDATE OR IGNORE u SET x=x+10 WHERE x > 0`, `SELECT * FROM u ORDER BY a`,
		}},
		{"two-uniques-integer-pk", []string{
			`CREATE TABLE u(k INTEGER PRIMARY KEY, x UNIQUE, w UNIQUE, y INT) WITHOUT ROWID`,
			`INSERT INTO u VALUES(1,1,30,0),(2,2,10,0),(3,3,20,0)`,
			`UPDATE OR IGNORE u SET x=9, y=1 WHERE w > 5`, `SELECT * FROM u ORDER BY k`,
			`UPDATE OR FAIL u SET x=8, y=2 WHERE w > 5`, `SELECT * FROM u ORDER BY k`,
		}},
		{"text-pk", []string{
			`CREATE TABLE u(k TEXT PRIMARY KEY, x UNIQUE, y INT) WITHOUT ROWID`, `CREATE INDEX uy ON u(y)`,
			`INSERT INTO u VALUES('a',1,30),('b',2,10),('c',3,20)`,
			`UPDATE OR IGNORE u SET x=9 WHERE y > 5`, `SELECT * FROM u ORDER BY k`,
			`UPDATE OR FAIL u SET x=8 WHERE y > 5`, `SELECT * FROM u ORDER BY k`,
		}},
		{"composite-pk", []string{
			`CREATE TABLE u(p, q, x UNIQUE ON CONFLICT IGNORE, y INT, PRIMARY KEY(q DESC, p)) WITHOUT ROWID`, `CREATE INDEX uy ON u(y)`,
			`INSERT INTO u VALUES(1,1,1,30),(2,1,2,10),(1,2,3,20),(2,2,4,15)`,
			`UPDATE u SET x=9 WHERE y > 5`, `SELECT * FROM u ORDER BY p, q`,
		}},
		{"constraint-fail-no-or", []string{
			`CREATE TABLE u(k INTEGER PRIMARY KEY, x UNIQUE ON CONFLICT FAIL, y INT, z) WITHOUT ROWID`, `CREATE INDEX uy ON u(y)`,
			`INSERT INTO u VALUES(1,1,30,0),(2,2,10,0),(3,3,20,0)`, `UPDATE u SET x=9, z=1 WHERE y > 5`,
			`SELECT * FROM u ORDER BY k`,
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfaDiffer(t, "updconflictorderwr/"+c.name, c.stmts)
		})
	}
}
