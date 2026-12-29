package engine

import "testing"

// A trigger body's CTE that reads the firing row is flattened as C flattens it
// (flattenSubquery): each reference's copy of random() is a call of its own,
// while NEW and OLD still read the firing row.
func TestTriggerFiringCTEFlattened(t *testing.T) {
	for _, c := range []struct {
		trigger, fire, want string
	}{
		{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=new.a) SELECT count(*) FROM c a JOIN c b ON a.v=b.v AND a.r=b.r; END`,
			`INSERT INTO t VALUES(5)`, "0"},
		{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=new.a) SELECT count(*) FROM c WHERE r=r; END`,
			`INSERT INTO t VALUES(5)`, "0"},
		{`CREATE TRIGGER tr AFTER UPDATE ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=old.a) SELECT count(*) FROM c a JOIN c b ON a.v=b.v AND a.r<>b.r; END`,
			`UPDATE t SET a=0`, "2"},
		{`CREATE TRIGGER tr AFTER DELETE ON t BEGIN INSERT INTO log WITH c AS (SELECT v, random() AS r FROM w WHERE v<=old.a) SELECT count(*) FROM c WHERE r=r; END`,
			`DELETE FROM t`, "0"},
		// A firing-row column the body names is not the base table's column
		// of the same name.
		{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, new.a AS k, random() AS r FROM w) SELECT sum(a.k) || '/' || sum(a.r=b.r) FROM c a JOIN c b ON a.v=b.v; END`,
			`INSERT INTO t VALUES(5)`, "15/0"},
		// Not flattened (an aggregate body): one run read by both references.
		{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT max(v) AS m, random() AS r FROM w WHERE v<=new.a) SELECT count(*) FROM c a JOIN c b ON a.r=b.r; END`,
			`INSERT INTO t VALUES(5)`, "1"},
		{`CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO log WITH c AS (SELECT v, v*new.a AS r FROM w WHERE v<=new.a) SELECT sum(a.r+b.r) FROM c a JOIN c b ON a.v=b.v; END`,
			`INSERT INTO t VALUES(5)`, "60"},
	} {
		db := trigger754DB(t, `CREATE TABLE t(a)`, `CREATE TABLE w(v, a)`, `CREATE TABLE log(x)`,
			`INSERT INTO w VALUES(1,100),(2,200),(3,300)`, `INSERT INTO t VALUES(2)`, c.trigger)
		if err := db.Exec(c.fire); err != nil {
			t.Errorf("%s: %v", c.trigger, err)
			continue
		}
		rows := trigger754Rows(t, db, `SELECT group_concat(x) FROM log`)
		if got := string(rows[0][0].S); got != c.want {
			t.Errorf("%s\n  got %s, want %s", c.trigger, got, c.want)
		}
	}
}
