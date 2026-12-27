package compat

import (
	"database/sql"
	"strings"
	"testing"
)

// TestTriggerCTELimitFiringRow is #726: in a trigger body, a CTE's LIMIT and
// OFFSET read NEW and OLD like the rest of the body.
func TestTriggerCTELimitFiringRow(t *testing.T) {
	const rec = `WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n<9 `
	ins := []string{
		`INSERT INTO t VALUES(3,1)`,
		`INSERT INTO t VALUES(2,0),(5,2)`,
		`INSERT INTO t VALUES(0,1)`,
		`INSERT INTO t VALUES(-1,2)`,
		`INSERT INTO t VALUES(2,-1)`,
		`INSERT INTO t VALUES('2',1.0)`,
		`INSERT INTO t VALUES('x',0)`,
		`INSERT INTO t VALUES(1,'y')`,
		`INSERT INTO t VALUES(NULL,0)`,
		`INSERT INTO t VALUES(4,1)`,
	}
	upd := []string{
		`UPDATE t SET b=b+1 WHERE a=3`,
		`UPDATE t SET a=a+1, b=0 WHERE a<3`,
		`UPDATE t SET b=-1 WHERE a=4`,
		`UPDATE t SET a='x' WHERE a=1`,
		`UPDATE t SET a=2, b=1`,
	}
	del := []string{
		`DELETE FROM t WHERE a=3`,
		`DELETE FROM t WHERE a<=2`,
		`DELETE FROM t`,
	}
	for _, tc := range []struct {
		ddl  []string
		fire []string
	}{
		// Recursive.
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT new.a) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr BEFORE INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT new.a OFFSET new.b) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT new.b, new.a) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT 3 OFFSET new.b) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT new.a OFFSET 1) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT new.a+new.b) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT new.a+(SELECT count(*) FROM w WHERE v>0) OFFSET (SELECT new.b)) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 LIMIT new.a+(SELECT count(*) FROM w WHERE v>0) OFFSET (SELECT new.b)) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH RECURSIVE r(n) AS (SELECT 1 UNION SELECT n%5+1 FROM r ORDER BY 1 DESC LIMIT new.a OFFSET new.b) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r LIMIT new.a) SELECT n FROM r; END`},
			[]string{`INSERT INTO t VALUES(3,1)`, `INSERT INTO t VALUES(2,0),(4,2)`, `INSERT INTO t VALUES(0,0)`, `INSERT INTO t VALUES('x',0)`}},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT (` + rec + `LIMIT new.a OFFSET new.b) SELECT total(n) FROM r); END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT x FROM u WHERE x IN (WITH RECURSIVE r(n) AS (SELECT 2 UNION ALL SELECT n+2 FROM r WHERE n<9 LIMIT new.a) SELECT n FROM r); END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH q(m) AS (` + rec + `LIMIT new.a) SELECT n*10 FROM r LIMIT new.b+1) SELECT m FROM q; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `AND n<new.a+4 LIMIT 9 OFFSET new.b) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT (WITH RECURSIVE r(n) AS (SELECT u2.x UNION ALL SELECT n+1 FROM r WHERE n<9 LIMIT new.a) SELECT group_concat(n) FROM r) FROM u u2; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT RAISE(ABORT,'hit') FROM (` + rec + `LIMIT new.a OFFSET new.b) SELECT n FROM r) WHERE n=3; END`}, ins},
		// Not recursive.
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 LIMIT new.a) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr BEFORE INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT 3 UNION SELECT 1 UNION SELECT 2 UNION SELECT 5 ORDER BY 1 DESC LIMIT new.a OFFSET new.b) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT x FROM u ORDER BY x DESC LIMIT new.a OFFSET new.b) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT x*10+new.b FROM u WHERE x<=new.a) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT x FROM u LIMIT new.a) SELECT a.n*10+b.n FROM r a, r b WHERE a.n<=b.n ORDER BY 1; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (WITH s(m) AS (SELECT x FROM u LIMIT new.a) SELECT m FROM s LIMIT 9 OFFSET new.b) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH s(m) AS (SELECT x FROM u LIMIT new.a), r(n) AS (SELECT m*2 FROM s LIMIT new.b) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS MATERIALIZED (SELECT x FROM u LIMIT new.a) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT x FROM u LIMIT new.a OFFSET new.b) SELECT sum(n) FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT x FROM u LIMIT new.a) SELECT count(*) FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT x FROM u LIMIT new.a) SELECT x FROM u WHERE x IN r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT x FROM u LIMIT new.a OFFSET new.b) SELECT (SELECT max(n) FROM r); END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT new.a) SELECT count(*) FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT new.a) SELECT x FROM u WHERE x IN r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT x+(random()&0) FROM u LIMIT new.a) SELECT n FROM r; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT (WITH r(n) AS (SELECT x FROM u LIMIT new.a) SELECT count(*) FROM r WHERE n<=u2.x) FROM u u2; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT RAISE(ABORT,'hit') FROM (WITH r(n) AS (SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 LIMIT new.a OFFSET new.b) SELECT n FROM r) WHERE n=3; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT * FROM (SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 LIMIT new.a OFFSET new.b); END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT (SELECT group_concat(n) FROM (SELECT x AS n FROM u WHERE x>=u2.x UNION ALL SELECT 9 LIMIT new.a OFFSET new.b)) FROM u u2; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 LIMIT new.a; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT x FROM u UNION SELECT 9 LIMIT new.a OFFSET new.b; END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT 7 WHERE EXISTS (SELECT 1 UNION SELECT 2 LIMIT new.a); END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT x FROM u WHERE x IN (SELECT 1 UNION SELECT 2 UNION SELECT 3 LIMIT new.a OFFSET new.b); END`}, ins},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT (SELECT 5 UNION SELECT 6 ORDER BY 1 DESC LIMIT new.a OFFSET new.b); END`}, ins},
		// OLD, and the CTE under UPDATE ... FROM and DELETE ... WHERE IN.
		{[]string{`CREATE TRIGGER tr BEFORE UPDATE ON t BEGIN UPDATE w SET v=v+1 WHERE k IN (` + rec + `LIMIT old.a OFFSET new.b) SELECT n FROM r); END`}, upd},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN UPDATE w SET v=(` + rec + `LIMIT new.a OFFSET old.b) SELECT total(n) FROM r) WHERE k=old.a; END`}, upd},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN UPDATE w SET v=v+1 FROM (WITH r(n) AS (SELECT x FROM u LIMIT old.a) SELECT n FROM r) AS q WHERE w.k=q.n; END`}, upd},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN UPDATE w SET v=v+10 WHERE k IN (WITH r(n) AS (SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 LIMIT new.a OFFSET old.b) SELECT n FROM r); END`}, upd},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE OF b ON t BEGIN UPDATE w SET v=v+1 WHERE k IN (WITH r(n) AS (SELECT x FROM u ORDER BY x DESC LIMIT old.a OFFSET old.b) SELECT n FROM r); END`}, upd},
		{[]string{`CREATE TRIGGER tr BEFORE DELETE ON t BEGIN DELETE FROM w WHERE k IN (` + rec + `LIMIT old.a OFFSET old.b) SELECT n FROM r); END`}, del},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN UPDATE w SET v=(WITH r(n) AS (SELECT 1 UNION SELECT 3 UNION SELECT 2 ORDER BY 1 LIMIT old.a OFFSET old.b) SELECT group_concat(n) FROM r) WHERE k=old.b+1; END`}, del},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN UPDATE w SET v=v-1 FROM (` + rec + `LIMIT old.a) SELECT n FROM r) AS q WHERE w.k=q.n; END`}, del},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN DELETE FROM w WHERE k IN (WITH r(n) AS (SELECT x FROM u LIMIT old.a OFFSET old.b) SELECT n FROM r); END`}, del},
		// An INSTEAD OF trigger, and a WHEN clause.
		{[]string{`CREATE VIEW v AS SELECT a, b FROM t`, `CREATE TRIGGER tr INSTEAD OF INSERT ON v BEGIN INSERT INTO log ` + rec + `LIMIT new.a OFFSET new.b) SELECT n FROM r; END`},
			[]string{`INSERT INTO v VALUES(3,1)`, `INSERT INTO v VALUES(2,0),(5,2)`, `INSERT INTO v VALUES(0,1)`, `INSERT INTO v VALUES('x',0)`}},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t WHEN 2 IN (` + rec + `LIMIT new.a) SELECT n FROM r) BEGIN INSERT INTO log VALUES(new.a); END`}, ins},
		// What C rejects, with C's message.
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT new.zz) SELECT n FROM r; END`}, ins[:1]},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT a) SELECT n FROM r; END`}, ins[:1]},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT n) SELECT n FROM r; END`}, ins[:1]},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT count(*)) SELECT n FROM r; END`}, ins[:1]},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log ` + rec + `LIMIT main.new.a) SELECT n FROM r; END`}, ins[:1]},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT 1 UNION ALL SELECT 2 LIMIT new.zz) SELECT n FROM r; END`}, ins[:1]},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH r(n) AS (SELECT x FROM u LIMIT x) SELECT n FROM r; END`}, ins[:1]},
	} {
		withAndWithoutJIT(t, func(t *testing.T) {
			c, m := boundPair(t, []string{
				`CREATE TABLE t(a, b)`,
				`INSERT INTO t VALUES(3,1),(2,0),(4,2),(0,1),(1,3)`,
				`CREATE TABLE log(n)`,
				`CREATE TABLE u(x)`,
				`INSERT INTO u VALUES(1),(2),(3),(4),(5),(6)`,
				`CREATE TABLE w(k INTEGER PRIMARY KEY, v)`,
				`INSERT INTO w SELECT x, 0 FROM u`,
			})
			for _, s := range tc.ddl {
				for _, db := range []*sql.DB{c, m} {
					if _, err := db.Exec(s); err != nil {
						t.Fatalf("%s: %v", s, err)
					}
				}
			}
			for _, s := range tc.fire {
				var got [2]string
				for i, db := range []*sql.DB{c, m} {
					if _, err := db.Exec(s); err != nil {
						got[i] = "ERR:" + boundErrShort(err)
					}
					got[i] += boundRows(db, `SELECT n FROM log ORDER BY rowid`) + boundRows(db, `SELECT k, v FROM w ORDER BY k`)
				}
				if got[0] != got[1] {
					t.Errorf("%s\n%s\n  cgo:    %s\n  musql: %s", tc.ddl[len(tc.ddl)-1], s, got[0], got[1])
				}
			}
		})
	}
}

// TestCompoundSubqueryParameterLimit: a bound parameter in a compound
// subquery's LIMIT or OFFSET is read on each run, as #726's NEW/OLD are.
func TestCompoundSubqueryParameterLimit(t *testing.T) {
	withAndWithoutJIT(t, func(t *testing.T) {
		c, m := boundPair(t, []string{`CREATE TABLE u(x)`, `INSERT INTO u VALUES(3),(1),(2),(5)`})
		for _, q := range []string{
			`SELECT * FROM (SELECT x FROM u UNION SELECT 9 LIMIT ?1 OFFSET ?2)`,
			`SELECT (SELECT x FROM u UNION ALL SELECT 9 ORDER BY 1 DESC LIMIT ?1 OFFSET ?2)`,
			`SELECT x FROM u WHERE x IN (SELECT 1 UNION SELECT 2 UNION SELECT 3 LIMIT ?1 OFFSET ?2) ORDER BY x`,
			`SELECT EXISTS (SELECT 1 UNION SELECT 2 LIMIT ?1 OFFSET ?2)`,
			`WITH r(n) AS (SELECT x FROM u UNION SELECT 9 ORDER BY 1 LIMIT ?1 OFFSET ?2) SELECT group_concat(n) FROM r`,
			`SELECT x, (SELECT 7 UNION ALL SELECT x LIMIT 1 OFFSET ?1) FROM u ORDER BY x`,
		} {
			cs, cerr := c.Prepare(q)
			ms, merr := m.Prepare(q)
			if cerr != nil || merr != nil {
				t.Fatalf("prepare %s\n  cgo:    %v\n  musql: %v", q, cerr, merr)
			}
			n := 2
			if !strings.Contains(q, "?2") {
				n = 1
			}
			for _, a := range [][]any{{2, 1}, {0, 1}, {-1, 2}, {3, -1}, {"x", 0}, {1, "y"}, {nil, 0}, {"2", 1.0}, {9, 0}} {
				if cv, mv := preparedRows(cs, a[:n]...), preparedRows(ms, a[:n]...); cv != mv {
					t.Errorf("%s with %#v\n  cgo:    %s\n  musql: %s", q, a[:n], cv, mv)
				}
			}
			cs.Close()
			ms.Close()
		}
	})
}

// TestRecursiveCTELimitSubquerySlots: a subquery in a recursive CTE's LIMIT or
// OFFSET has a cache slot of the queue program's own, apart from those of an
// arm inlined into it.
func TestRecursiveCTELimitSubquerySlots(t *testing.T) {
	withAndWithoutJIT(t, func(t *testing.T) {
		c, m := boundPair(t, []string{`CREATE TABLE h(id INTEGER PRIMARY KEY)`, `INSERT INTO h VALUES(1),(2),(3)`})
		for _, q := range []string{
			`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+(SELECT count(*) FROM h) FROM r WHERE n<20 LIMIT (SELECT 9) OFFSET (SELECT 1)) SELECT group_concat(n) FROM r`,
			`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM r WHERE n<9 LIMIT (SELECT 3) OFFSET (SELECT 1)) SELECT group_concat(n) FROM r`,
			`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n+(SELECT max(id) FROM h) FROM r WHERE n<20 LIMIT (SELECT count(*) FROM h)) SELECT group_concat(n) FROM r`,
		} {
			if cv, mv := boundRows(c, q), boundRows(m, q); cv != mv {
				t.Errorf("%s\n  cgo:    %s\n  musql: %s", q, cv, mv)
			}
		}
	})
}
