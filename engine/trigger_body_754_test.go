package engine

import (
	"errors"
	"strings"
	"testing"
)

func trigger754DB(t *testing.T, stmts ...string) *Session {
	t.Helper()
	db, err := Create(t.TempDir() + "/x.musq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Discard() })
	for _, s := range stmts {
		if err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return db
}

func trigger754Rows(t *testing.T, db *Session, q string) [][]Value {
	t.Helper()
	p, err := db.SnapshotPager()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	_, rows, err := p.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return rows
}

// A CTE body that reads the firing row and calls random() is run once per
// firing: both references read that run's row, and the next firing runs it
// again.
func TestTriggerFiringCTERunsOncePerFiring(t *testing.T) {
	db := trigger754DB(t,
		`CREATE TABLE t(a)`,
		`CREATE TABLE r2(x, y)`,
		`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO r2 WITH c AS (SELECT random() AS r, new.a AS k) SELECT a.r, b.r FROM c a, c b; END`,
	)
	for _, s := range []string{`INSERT INTO t VALUES(1),(2)`, `INSERT INTO t VALUES(3)`} {
		if err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	rows := trigger754Rows(t, db, `SELECT count(*), sum(x = y), count(DISTINCT x) FROM r2`)
	if len(rows) != 1 || rows[0][0].I != 3 || rows[0][1].I != 3 || rows[0][2].I != 3 {
		t.Errorf("got %v, want three firings, each reading one row through both references, no two alike", rows)
	}
}

// Where C flattens such a body into each reference, every copy calls random()
// on its own; one run cannot answer that, so it is refused, never answered.
func TestTriggerFiringCTEFlattenedIsRefused(t *testing.T) {
	db := trigger754DB(t,
		`CREATE TABLE t(a)`,
		`CREATE TABLE w(v)`,
		`CREATE TABLE log(x)`,
		`INSERT INTO w VALUES(1),(2),(3)`,
		`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=new.a) SELECT count(*) FROM c a JOIN c b ON a.v=b.v AND a.r=b.r; END`,
	)
	err := db.Exec(`INSERT INTO t VALUES(5)`)
	if !errors.Is(err, errVDBEUnsupported) {
		t.Fatalf("got %v, want a decline", err)
	}
	if rows := trigger754Rows(t, db, `SELECT count(*) FROM t`); rows[0][0].I != 0 {
		t.Errorf("the refused statement left %v rows in t", rows[0][0].I)
	}
}

// OLD in an INSERT trigger and NEW in a DELETE trigger are names lookupName
// cannot resolve: "no such column", not a decline.
func TestTriggerMissingPseudoRowIsNoSuchColumn(t *testing.T) {
	for _, c := range []struct{ trigger, fire, want string }{
		{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log VALUES(old.a); END`, `INSERT INTO t VALUES(1)`, "no such column: old.a"},
		{`CREATE TRIGGER tr BEFORE DELETE ON t BEGIN INSERT INTO log SELECT new.a; END`, `DELETE FROM t`, "no such column: new.a"},
		{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log SELECT (SELECT OLD.A); END`, `INSERT INTO t VALUES(1)`, "no such column: OLD.A"},
	} {
		db := trigger754DB(t, `CREATE TABLE t(a)`, `CREATE TABLE log(x)`, `INSERT INTO t VALUES(0)`, c.trigger)
		err := db.Exec(c.fire)
		if err == nil || errors.Is(err, errVDBEUnsupported) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.trigger, err, c.want)
		}
	}
}
