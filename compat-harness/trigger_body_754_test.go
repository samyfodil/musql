package compat

import (
	"database/sql"
	"strings"
	"testing"
)

// trigger754Case is one trigger (or view and trigger) and the statements that
// fire it. After each statement the error, log and t are compared.
type trigger754Case struct {
	ddl  []string
	fire []string
}

var (
	ins754 = []string{`INSERT INTO t VALUES(3,0)`, `INSERT INTO t VALUES(2,1),(4,2)`, `INSERT INTO t VALUES(7,0)`, `INSERT INTO t VALUES('x',NULL)`}
	upd754 = []string{`UPDATE t SET a=a+1`, `UPDATE t SET a=2, b=0 WHERE a=2`, `UPDATE t SET b=5 WHERE 0`, `UPDATE t SET a=0`}
	del754 = []string{`DELETE FROM t WHERE 0`, `DELETE FROM t WHERE a=1`, `DELETE FROM t`}
)

func runTrigger754(t *testing.T, cases []trigger754Case) {
	t.Helper()
	runTrigger754Declining(t, cases, false)
}

// runTrigger754Declining is runTrigger754 where, with mayDecline, a case
// passes once musql refuses a firing as unsupported, and stops there: it must
// never answer differently.
func runTrigger754Declining(t *testing.T, cases []trigger754Case, mayDecline bool) {
	t.Helper()
	for _, tc := range cases {
		withAndWithoutJIT(t, func(t *testing.T) {
			c, m := boundPair(t, []string{
				`CREATE TABLE t(a, b)`,
				`CREATE TABLE log(x)`,
				`CREATE TABLE w(v)`,
				`CREATE TABLE u(k INTEGER PRIMARY KEY, y)`,
				`INSERT INTO w VALUES(1),(2),(3)`,
				`INSERT INTO t VALUES(1,1),(2,2)`,
				`INSERT INTO u VALUES(1,0),(3,0)`,
			})
			for _, s := range tc.ddl {
				var got [2]string
				for i, db := range []*sql.DB{c, m} {
					if _, err := db.Exec(s); err != nil {
						got[i] = "ERR:" + boundErrShort(err)
					}
				}
				if got[0] != got[1] {
					t.Fatalf("%s\n  cgo:    %s\n  musql: %s", s, got[0], got[1])
				}
			}
			for _, s := range tc.fire {
				var got [2]string
				for i, db := range []*sql.DB{c, m} {
					if _, err := db.Exec(s); err != nil {
						got[i] = "ERR:" + boundErrShort(err)
					}
					if i == 1 && mayDecline && strings.Contains(got[1], "unsupported") {
						return
					}
					got[i] += boundRows(db, `SELECT x FROM log ORDER BY rowid`) + boundRows(db, `SELECT a, b FROM t ORDER BY rowid`) +
						boundRows(db, `SELECT k, y FROM u ORDER BY k`) + boundRows(db, `SELECT sql FROM sqlite_master WHERE type='trigger'`)
				}
				if got[0] != got[1] {
					t.Errorf("%s\n%s\n  cgo:    %s\n  musql: %s", tc.ddl[len(tc.ddl)-1], s, got[0], got[1])
				}
			}
		})
	}
}

// TestTriggerInsertSelectCTEEveryEvent is #754's first item: an INSERT ...
// SELECT of any shape is a body statement of an UPDATE or DELETE trigger as
// of an INSERT one; C resolves it when the firing statement is prepared.
func TestTriggerInsertSelectCTEEveryEvent(t *testing.T) {
	runTrigger754(t, []trigger754Case{
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT v FROM w) SELECT v FROM c LIMIT new.a; END`}, upd754},
		{[]string{`CREATE TRIGGER tr BEFORE UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT v FROM w WHERE v > old.a) SELECT v*10+new.a FROM c; END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE OF a ON t BEGIN INSERT INTO log WITH c(n) AS (SELECT v+old.b FROM w) SELECT group_concat(n) FROM c; END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log WITH c AS (SELECT v FROM w) SELECT v FROM c LIMIT old.a; END`}, del754},
		{[]string{`CREATE TRIGGER tr BEFORE DELETE ON t BEGIN INSERT INTO log WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n<old.a) SELECT n FROM r; END`}, del754},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log WITH c AS MATERIALIZED (SELECT v FROM w ORDER BY v DESC) SELECT v FROM c WHERE v<>old.b; END`}, del754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v FROM w) SELECT v FROM c LIMIT new.a; END`}, ins754},
		{[]string{`CREATE TRIGGER tr BEFORE INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v FROM w WHERE v<>new.a) SELECT sum(v) FROM c; END`}, ins754},
		// Other shapes the CREATE TRIGGER gate refused.
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log SELECT DISTINCT v%2 FROM w; END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log VALUES(old.a),(new.a); END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log SELECT v FROM w UNION SELECT old.a ORDER BY 1 DESC; END`}, del754},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log SELECT row_number() OVER (ORDER BY v DESC) FROM w; END`}, del754},
		{[]string{`CREATE TRIGGER tr BEFORE UPDATE ON t BEGIN INSERT INTO log SELECT q.v FROM (SELECT v FROM w WHERE v>=new.a) AS q; END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log SELECT v FROM w WHERE v IN (WITH c AS (SELECT old.a AS k) SELECT k FROM c); END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log SELECT count(*) FROM w GROUP BY v>1; END`}, del754},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO u WITH c AS (SELECT v FROM w) SELECT v, new.a FROM c WHERE true ON CONFLICT(k) DO UPDATE SET y=excluded.y+old.b; END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO u SELECT v, new.a FROM w WHERE true ON CONFLICT(k) DO UPDATE SET y=excluded.y*10+new.b WHERE new.a<>3; END`}, ins754},
		{[]string{`CREATE TRIGGER tr BEFORE DELETE ON t BEGIN INSERT INTO u SELECT v, old.a FROM w WHERE true ON CONFLICT(k) DO UPDATE SET y=(SELECT old.b+excluded.y); END`}, del754},
		// What C rejects, when the firing statement is prepared: an UPDATE or
		// DELETE that matches no row fails too.
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT zz FROM w) SELECT * FROM c; END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log WITH c AS (SELECT v FROM nosuch) SELECT v FROM c; END`}, del754},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log WITH c AS (SELECT v FROM w) SELECT new.a FROM c; END`}, del754},
		{[]string{`CREATE TRIGGER tr BEFORE UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT v FROM w) SELECT v, v FROM c; END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log WITH c(p, q) AS (SELECT v FROM w) SELECT p FROM c; END`}, upd754},
		// ALTER TABLE re-resolves and rewrites the body.
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT v AS q FROM w) SELECT q FROM c; END`,
			`ALTER TABLE w RENAME COLUMN v TO vv`}, upd754[:1]},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log WITH c AS (SELECT v FROM w) SELECT v FROM c; END`,
			`ALTER TABLE w RENAME TO w2`}, del754[2:]},
		{[]string{`ALTER TABLE w ADD COLUMN z`, `CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT v, z FROM w) SELECT v FROM c; END`,
			`ALTER TABLE w DROP COLUMN z`}, upd754[:1]},
	})
}

// TestTriggerWrongPseudoRowNoSuchColumn is #754's second item: OLD in an
// INSERT trigger and NEW in a DELETE trigger are names that resolve nowhere
// (lookupName, resolve.c:525-543), so "no such column: old.a" wherever they
// are written.
func TestTriggerWrongPseudoRowNoSuchColumn(t *testing.T) {
	var cases []trigger754Case
	for _, ev := range []struct {
		event, ref string
		fire       []string
	}{
		{"INSERT", "old", ins754[:2]},
		{"DELETE", "new", del754[1:]},
	} {
		for _, timing := range []string{"BEFORE", "AFTER"} {
			for _, body := range []string{
				`INSERT INTO log VALUES(%s.a)`,
				`INSERT INTO log SELECT %s.a`,
				`INSERT INTO log SELECT v FROM w WHERE v=%s.b`,
				`INSERT INTO log SELECT v FROM w ORDER BY %s.a`,
				`INSERT INTO log SELECT v FROM w LIMIT %s.a`,
				`INSERT INTO log SELECT (SELECT %s.a)`,
				`INSERT INTO log WITH c AS (SELECT %s.a AS k) SELECT k FROM c`,
				`INSERT INTO log SELECT count(*) FROM w GROUP BY v HAVING max(v)>%s.a`,
				`INSERT INTO u VALUES(1,2) ON CONFLICT(k) DO UPDATE SET y=%s.a`,
				`UPDATE log SET x=%s.a`,
				`UPDATE log SET x=1 WHERE x=%s.a`,
				`DELETE FROM log WHERE x=%s.rowid`,
				`SELECT %s.a`,
				`SELECT v FROM w WHERE v=%s.a`,
				`SELECT RAISE(ABORT, %s.a)`,
			} {
				b := strings.ReplaceAll(body, "%s", ev.ref)
				cases = append(cases, trigger754Case{[]string{`CREATE TRIGGER tr ` + timing + ` ` + ev.event + ` ON t BEGIN ` + b + `; END`}, ev.fire})
			}
			cases = append(cases,
				trigger754Case{[]string{`CREATE TRIGGER tr ` + timing + ` ` + ev.event + ` ON t WHEN ` + ev.ref + `.a>0 BEGIN INSERT INTO log VALUES(1); END`}, ev.fire},
				trigger754Case{[]string{`CREATE TRIGGER tr ` + timing + ` ` + ev.event + ` ON t WHEN (SELECT ` + ev.ref + `.a)>0 BEGIN INSERT INTO log VALUES(1); END`}, ev.fire},
				// The case is kept as written.
				trigger754Case{[]string{`CREATE TRIGGER tr ` + timing + ` ` + ev.event + ` ON t BEGIN INSERT INTO log VALUES(` + strings.ToUpper(ev.ref) + `.A); END`}, ev.fire},
				// A FROM item named like the missing pseudo-row is found first.
				trigger754Case{[]string{`CREATE TRIGGER tr ` + timing + ` ` + ev.event + ` ON t BEGIN INSERT INTO log SELECT ` + ev.ref + `.v FROM w AS ` + ev.ref + `; END`}, ev.fire},
			)
		}
	}
	cases = append(cases, trigger754Case{[]string{`CREATE VIEW vw AS SELECT a, b FROM t`,
		`CREATE TRIGGER tr INSTEAD OF INSERT ON vw BEGIN INSERT INTO log VALUES(old.a); END`}, []string{`INSERT INTO vw VALUES(5,5)`}})
	cases = append(cases, trigger754Case{[]string{`CREATE VIEW vw AS SELECT a, b FROM t`,
		`CREATE TRIGGER tr INSTEAD OF DELETE ON vw BEGIN INSERT INTO log VALUES(new.b); END`}, []string{`DELETE FROM vw`}})
	runTrigger754(t, cases)
}

// TestTriggerFromItemBeforePseudoRow: lookupName tries a level's FROM items
// before the trigger pseudo-row (resolve.c:516), so a table or alias named
// "new" or "old" keeps its columns, and only its rowid comes after the
// pseudo-row's; LIMIT and OFFSET see no FROM item at all.
func TestTriggerFromItemBeforePseudoRow(t *testing.T) {
	var cases []trigger754Case
	for _, ev := range []struct {
		event, ref string
		fire       []string
	}{
		{"INSERT", "new", ins754},
		{"UPDATE", "old", upd754},
		{"UPDATE", "new", upd754},
		{"DELETE", "old", del754},
	} {
		for _, body := range []string{
			`INSERT INTO log SELECT %s.a FROM t AS %s`,
			`INSERT INTO log SELECT %s.a FROM t AS %s WHERE %s.b=2`,
			`INSERT INTO log SELECT (SELECT %s.a FROM w) FROM t AS %s`,
			`INSERT INTO log SELECT (SELECT %s.v FROM w AS %s LIMIT 1) FROM t`,
			`INSERT INTO log SELECT (SELECT %s.v) FROM w AS %s`,
			`INSERT INTO log SELECT %s.a FROM (SELECT v AS zz FROM w) AS %s`,
			`INSERT INTO log SELECT %s.a FROM (SELECT v AS a FROM w) AS %s`,
			`INSERT INTO log SELECT %s.rowid FROM w AS %s`,
			`INSERT INTO log SELECT count(%s.a) FROM t AS %s`,
			`INSERT INTO log SELECT %s.a FROM t AS %s GROUP BY %s.a ORDER BY %s.a`,
			`INSERT INTO log SELECT %s.a FROM t AS %s ORDER BY 1 LIMIT %s.a`,
			`INSERT INTO log SELECT %s.zz FROM w AS %s`,
			`UPDATE u SET y=%s.a FROM (SELECT 3 AS a) AS %s WHERE k=%s.a`,
		} {
			cases = append(cases, trigger754Case{[]string{`CREATE TRIGGER tr AFTER ` + ev.event + ` ON t BEGIN ` + strings.ReplaceAll(body, "%s", ev.ref) + `; END`}, ev.fire})
		}
		cases = append(cases, trigger754Case{[]string{`CREATE TRIGGER tr AFTER ` + ev.event + ` ON t WHEN EXISTS (SELECT 1 FROM t AS ` + ev.ref + ` WHERE ` + ev.ref + `.a=2) BEGIN INSERT INTO log VALUES(1); END`}, ev.fire})
	}
	cases = append(cases,
		trigger754Case{[]string{`CREATE TABLE new(a, b)`, `INSERT INTO new VALUES(50,60)`, `CREATE TRIGGER tr AFTER UPDATE ON t BEGIN UPDATE new SET b=new.a+1; INSERT INTO log SELECT b FROM new; END`}, upd754},
		trigger754Case{[]string{`CREATE TABLE old(a, b)`, `INSERT INTO old VALUES(50,60),(1,1)`, `CREATE TRIGGER tr AFTER DELETE ON t BEGIN DELETE FROM old WHERE old.a=50; INSERT INTO log SELECT count(*) FROM old; END`}, del754},
		trigger754Case{[]string{`CREATE VIEW vw AS SELECT a, b FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON vw BEGIN INSERT INTO log SELECT new.rowid FROM w AS new; END`}, []string{`INSERT INTO vw VALUES(5,5)`}},
		trigger754Case{[]string{`CREATE VIEW vw AS SELECT a, b FROM t`, `CREATE TRIGGER tr INSTEAD OF DELETE ON vw BEGIN INSERT INTO log SELECT old.rowid FROM (SELECT 1 AS q) AS old; END`}, []string{`DELETE FROM vw`}},
		trigger754Case{[]string{`CREATE TABLE wr(a PRIMARY KEY, b) WITHOUT ROWID`, `CREATE TRIGGER tr AFTER INSERT ON wr BEGIN INSERT INTO log SELECT new.rowid FROM w AS new; END`}, []string{`INSERT INTO wr VALUES(5,5)`}},
		trigger754Case{[]string{`CREATE TABLE wr(a PRIMARY KEY, b) WITHOUT ROWID`, `CREATE TRIGGER tr AFTER INSERT ON wr BEGIN INSERT INTO log SELECT (SELECT new.rowid FROM w WHERE v=1) FROM w AS new; END`}, []string{`INSERT INTO wr VALUES(5,5)`}},
	)
	runTrigger754(t, cases)
}

// TestTriggerVolatileCTEMaterializedOnce is #754's third item: a CTE body that
// reads the firing row and is referenced twice is materialized once per
// firing (sqlite3Select's CteUse.addrM9e under OP_Once, select.c), so both
// references read the same rows, and the next firing runs it afresh.
func TestTriggerVolatileCTEMaterializedOnce(t *testing.T) {
	runTrigger754(t, []trigger754Case{
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT new.a + (random() & 0) AS k) SELECT a.k + b.k FROM c a, c b; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT new.a*0 + random() AS k) SELECT a.k = b.k FROM c a, c b; END`}, ins754},
		{[]string{`CREATE TRIGGER tr BEFORE INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT random() AS r, new.a AS k) SELECT (SELECT r FROM c) = (SELECT r FROM c); END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT random() AS r WHERE new.a>0) SELECT count(*) FROM c a WHERE a.r IN (SELECT r FROM c); END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=new.a ORDER BY v LIMIT 2) SELECT count(*) FROM c a JOIN c b ON a.v=b.v AND a.r=b.r; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT DISTINCT v, random() AS r FROM w WHERE v<=new.a) SELECT count(*) FROM c a JOIN c b ON a.v=b.v AND a.r=b.r; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT count(*) AS n, random() AS r FROM w WHERE v<=new.a) SELECT a.r=b.r FROM c a, c b; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT (WITH c AS (SELECT w.v + new.a + random() AS k) SELECT a.k=b.k FROM c a, c b) FROM w; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS MATERIALIZED (SELECT new.a + random() AS k) SELECT a.k = b.k FROM c a, c b; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT old.a - new.a + random() AS k) SELECT a.k = b.k FROM c a, c b; END`}, upd754},
		{[]string{`CREATE TRIGGER tr BEFORE UPDATE ON t BEGIN UPDATE u SET y=(WITH c AS (SELECT random()+old.a AS k) SELECT a.k - b.k FROM c a, c b) WHERE k=1; END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log WITH c AS (SELECT old.b + random() AS k) SELECT (SELECT k FROM c) - (SELECT k FROM c); END`}, del754},
		{[]string{`CREATE TRIGGER tr BEFORE DELETE ON t BEGIN DELETE FROM u WHERE k=old.a-1+(WITH c AS (SELECT random() AS r) SELECT count(*) FROM c a, c b WHERE a.r=b.r); END`}, del754},
		// Each firing runs the body again: two rows, two values.
		{[]string{`CREATE TABLE r2(x)`, `CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO r2 WITH c AS (SELECT random() AS r, new.a AS k) SELECT a.r FROM c a, c b; END`},
			[]string{`INSERT INTO t VALUES(1,0),(2,0)`, `INSERT INTO log SELECT count(DISTINCT x) || '/' || count(*) FROM r2`}},
		// AS NOT MATERIALIZED: C's co-routines run it per reference.
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS NOT MATERIALIZED (SELECT new.a + (random() & 0) AS k) SELECT a.k + b.k FROM c a, c b; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS NOT MATERIALIZED (SELECT new.a + random() AS k) SELECT (SELECT k FROM c) = (SELECT k FROM c); END`}, ins754},
		// A deterministic body, and a body read once.
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v+new.a AS k FROM w) SELECT a.k*10+b.k FROM c a, c b ORDER BY 1; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT new.a + (random() & 0) AS k) SELECT k FROM c; END`}, ins754},
		// Flattened into its one reference, each random() call is copied
		// once: the same answer as one run.
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=old.a) SELECT count(*) FROM c; END`}, del754},
		{[]string{`CREATE TRIGGER tr BEFORE UPDATE ON t BEGIN INSERT INTO log WITH c(n) AS (SELECT v+(random()&0) FROM w WHERE v<=new.a LIMIT 2) SELECT n FROM c; END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random()&0 AS r FROM w LIMIT new.a) SELECT v+r FROM c; END`}, ins754},
	})
	// A body with a FROM clause C flattens into each reference
	// (flattenSubquery), every one with its own random() calls: refused
	// rather than run once.
	runTrigger754Declining(t, []trigger754Case{
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=new.a) SELECT count(*) FROM c a JOIN c b ON a.v=b.v AND a.r=b.r; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=new.a) SELECT count(*) FROM c WHERE r=r; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=old.a) SELECT (SELECT r FROM c WHERE v=1) = (SELECT r FROM c WHERE v=1); END`}, upd754},
	}, true)
}

// TestTriggerRaiseInAggregate is #754's fourth item: RAISE in an aggregate
// query's result, HAVING or argument, coded like any other expression
// (sqlite3ExprCodeTarget's TK_RAISE, expr.c).
func TestTriggerRaiseInAggregate(t *testing.T) {
	var cases []trigger754Case
	for _, ev := range []struct {
		event, ref string
		fire       []string
	}{
		{"INSERT", "new", ins754},
		{"UPDATE", "old", upd754},
		{"DELETE", "old", del754},
	} {
		for _, timing := range []string{"BEFORE", "AFTER"} {
			on := `CREATE TRIGGER tr ` + timing + ` ` + ev.event + ` ON t BEGIN `
			for _, body := range []string{
				`SELECT CASE WHEN count(*) > 5 THEN RAISE(ABORT, 'many') END FROM w; INSERT INTO log VALUES(%s.a)`,
				`SELECT CASE WHEN max(v) >= %s.a THEN RAISE(ABORT, 'big') END FROM w; INSERT INTO log VALUES(%s.a)`,
				`SELECT CASE WHEN count(*) > %s.a THEN RAISE(IGNORE) END FROM w; INSERT INTO log VALUES(%s.a)`,
				`SELECT CASE WHEN sum(v) = 6 AND %s.a = 2 THEN RAISE(FAIL, 'six') END FROM w; INSERT INTO log VALUES(%s.a)`,
				`SELECT CASE WHEN count(*) > 1 THEN RAISE(ABORT, 'grp') END FROM w GROUP BY v > %s.a`,
				`SELECT 1 FROM w GROUP BY v HAVING CASE WHEN v = %s.a THEN RAISE(ABORT, 'having') END`,
				`SELECT CASE WHEN count(*) > %s.a THEN RAISE(ABORT, 'n=' || count(*)) END FROM w`,
				`SELECT sum(CASE WHEN v > %s.a THEN RAISE(ABORT, 'arg') ELSE v END) FROM w`,
				`INSERT INTO log SELECT CASE WHEN count(*) > %s.a THEN RAISE(ABORT, 'ins') ELSE count(*) END FROM w`,
				`INSERT INTO log SELECT CASE WHEN row_number() OVER (ORDER BY v) > %s.a THEN RAISE(ABORT, 'win') ELSE v END FROM w`,
				`UPDATE log SET x=(SELECT CASE WHEN count(*) > %s.a THEN RAISE(ABORT, 'set') END FROM w)`,
			} {
				cases = append(cases, trigger754Case{[]string{on + strings.ReplaceAll(body, "%s", ev.ref) + `; END`}, ev.fire})
			}
		}
	}
	cases = append(cases, trigger754Case{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT CASE WHEN count(*) > 2 THEN RAISE(ROLLBACK, 'rb') END FROM w; END`},
		[]string{`BEGIN`, `INSERT INTO log VALUES(9)`, `INSERT INTO t VALUES(1,1)`, `COMMIT`}})
	cases = append(cases, trigger754Case{[]string{`CREATE TABLE z(q)`}, []string{`SELECT CASE WHEN count(*) > 2 THEN RAISE(ABORT, 'x') END FROM w`}})
	runTrigger754(t, cases)
}
