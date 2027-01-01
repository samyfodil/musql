package compat

import (
	"fmt"
	"testing"
)

// C's selectExpander reports a "t.*" miss as written, even inside a view body,
// where a missing table is "main."-qualified (#859).
func TestViewStarMissingTable859(t *testing.T) {
	pureDB, mattnDB, _, _ := openPair(t, "star859")
	body := "SELECT j.* FROM x JOIN (u JOIN t ON u.a=t.v) AS j"
	for _, q := range []string{
		"CREATE TABLE t(v,w)", "CREATE TABLE u(a)", "CREATE TABLE x(b)", "CREATE TABLE gone(g)",
		"CREATE VIEW vw AS " + body,
		"CREATE VIEW vw2 AS SELECT * FROM vw",
		"CREATE VIEW vz AS SELECT zz.* FROM t",
		"ALTER TABLE x RENAME TO x2",
		"CREATE VIEW vg AS SELECT * FROM gone",
		"CREATE VIEW vg2 AS SELECT * FROM vg",
		"DROP TABLE gone",
		body,
		"SELECT * FROM vw",
		"SELECT * FROM vw2",
		"SELECT * FROM x, vw",
		"SELECT * FROM x WHERE b IN (SELECT * FROM vw)",
		"SELECT (SELECT 1 FROM vw)",
		"SELECT * FROM vz",
		"SELECT count(*) FROM vz",
		"SELECT * FROM vg",
		"SELECT * FROM vg2",
		"SELECT * FROM x, vg",
	} {
		_, perr := pureDB.Exec(q)
		_, merr := mattnDB.Exec(q)
		var p, m string
		if perr != nil {
			p = perr.Error()
		}
		if merr != nil {
			m = merr.Error()
		}
		if p != m {
			t.Errorf("%s:\n musql %q\n     C %q", q, p, m)
		}
	}
	// "main.j.*" is not in C's grammar; the two parsers word that differently.
	q := "SELECT main.j.* FROM x JOIN (u JOIN t ON u.a=t.v) AS j"
	_, perr := pureDB.Exec(q)
	_, merr := mattnDB.Exec(q)
	if perr == nil || merr == nil {
		t.Errorf("%s: musql %v, C %v", q, perr, merr)
	}

	pureDB, mattnDB, _, _ = openPair(t, "star859trg")
	pureDB.SetMaxOpenConns(1)
	mattnDB.SetMaxOpenConns(1)
	for _, q := range []string{
		"CREATE TABLE t(v)", "CREATE TABLE x(b)",
		"CREATE TEMP TRIGGER tr AFTER INSERT ON t BEGIN SELECT zz.* FROM t; END",
		"INSERT INTO t VALUES(1)",
		"ALTER TABLE x RENAME TO x2",
		"DROP TRIGGER tr",
		"CREATE TRIGGER tr2 AFTER INSERT ON t BEGIN SELECT zz.* FROM t; END",
		"INSERT INTO t VALUES(1)",
		"ALTER TABLE x RENAME TO x3",
	} {
		_, perr := pureDB.Exec(q)
		_, merr := mattnDB.Exec(q)
		if fmt.Sprint(perr) != fmt.Sprint(merr) {
			t.Errorf("%s:\n musql %v\n     C %v", q, perr, merr)
		}
	}
}
