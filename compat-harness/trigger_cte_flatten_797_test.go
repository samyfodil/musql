package compat

import "testing"

// TestTriggerFiringCTEFlattened is #797: a trigger body's CTE that reads the
// firing row and calls random() is flattened into each reference as C
// flattens it (flattenSubquery), every copy with its own calls, NEW and OLD
// still reading the firing row. A body C does not flatten is one run read by
// every reference.
func TestTriggerFiringCTEFlattened(t *testing.T) {
	w2 := []string{`CREATE TABLE w2(v, a)`, `INSERT INTO w2 VALUES(1,100),(2,200),(3,300)`}
	runTrigger754(t, []trigger754Case{
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=old.a) SELECT count(*) FROM c a JOIN c b ON a.v=b.v AND a.r=b.r; END`}, upd754},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=old.a) SELECT count(*) FROM c WHERE r=r; END`}, del754},
		{[]string{`CREATE TRIGGER tr BEFORE UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v BETWEEN old.a AND new.a+1) SELECT count(*) FROM c a, c b WHERE a.v=b.v AND a.r<>b.r; END`}, upd754},
		{[]string{`CREATE TRIGGER tr BEFORE DELETE ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=old.a) SELECT count(*) FROM c a JOIN c b ON a.v=b.v WHERE a.r<>b.r; END`}, del754},
		{append(w2, `CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, new.a AS k, random() AS r FROM w2) SELECT sum(a.k) || '/' || count(*) || '/' || sum(a.r=b.r) FROM c a JOIN c b ON a.v=b.v; END`), ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, new.rowid AS k, random() AS r FROM w) SELECT a.k || '/' || count(*) FROM c a JOIN c b ON a.v=b.v AND a.r<>b.r; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT new.v AS v, random() AS r FROM w AS new) SELECT count(*) FROM c a JOIN c b ON a.v=b.v AND a.r=b.r; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=new.a) SELECT (SELECT count(*) FROM c a JOIN c b ON a.v=b.v AND a.r=b.r); END`}, ins754},
		// Not flattened: an aggregate body, a LIMIT in a join or under a WHERE.
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT max(v) AS m, random() AS r FROM w WHERE v<=new.a) SELECT count(*) FROM c a JOIN c b ON a.r=b.r; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=new.a LIMIT 2) SELECT count(*) FROM c a JOIN c b ON a.v=b.v AND a.r=b.r; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=old.a+1 LIMIT 2) SELECT count(*) FROM c WHERE r=r; END`}, upd754},
		// Deterministic.
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, v*new.a AS r FROM w WHERE v<=new.a) SELECT sum(a.r+b.r) FROM c a JOIN c b ON a.v=b.v; END`}, ins754},
		{[]string{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log WITH c AS (SELECT v, old.b AS k FROM w WHERE v>=old.a) SELECT a.v*10+b.k FROM c a, c b ORDER BY 1; END`}, del754},
	})
	// A FROM item of the outer query named "new" keeps the body from being
	// flattened here: refused, never answered differently.
	runTrigger754Declining(t, []trigger754Case{
		{[]string{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=new.a) SELECT count(*) FROM c, u AS new WHERE c.r=c.r; END`}, ins754},
	}, true)
}
