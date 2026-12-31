package compat

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// nested869Outcome is a statement's rows, or its error.
func nested869Outcome(db *sql.DB, q string) string {
	rows, err := db.Query(q)
	if err != nil {
		return "error: " + err.Error()
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "error: " + err.Error()
	}
	var out []string
	for rows.Next() {
		v := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range v {
			ptrs[i] = &v[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return "error: " + err.Error()
		}
		out = append(out, fmt.Sprint(v...))
	}
	if err := rows.Err(); err != nil {
		return "error: " + err.Error()
	}
	return strings.Join(cols, ",") + ": " + strings.Join(out, "; ")
}

// An aliased group nested in another group is visible only in the FROM list
// it is an item of: C wraps the outer group into an SF_NestedFrom subquery,
// whose columns carry the members' names, not the inner group's alias. An
// UPDATE's FROM of two or more items is wrapped the same way, and a trigger
// step's always (#869).
func TestNestedGroup869(t *testing.T) {
	pureDB, mattnDB, _, _ := openPair(t, "nested869")
	pureDB.SetMaxOpenConns(1)
	mattnDB.SetMaxOpenConns(1)
	inner := "x JOIN (y JOIN (u JOIN t ON u.a=t.v) AS k ON y.e=k.a) AS j"
	hidden := "x JOIN ((u JOIN t ON u.a=t.v) AS k JOIN y ON y.e=k.a)"
	for _, q := range []string{
		"CREATE TABLE t(v,w)", "CREATE TABLE u(a)", "CREATE TABLE x(b)", "CREATE TABLE y(e)",
		"CREATE TABLE log(z)", "CREATE TABLE src(s)",
		"INSERT INTO t VALUES(1,10),(2,20)", "INSERT INTO u VALUES(1),(2)",
		"INSERT INTO x VALUES(7)", "INSERT INTO y VALUES(1),(2)",

		"SELECT j.e, j.w, u.a, t.w FROM " + inner,
		"SELECT k.a FROM " + inner,
		"SELECT k.w FROM " + hidden,
		"SELECT t.w FROM " + hidden,
		"SELECT * FROM (SELECT k.w FROM " + hidden + ")",
		"SELECT (SELECT k.w FROM " + hidden + ")",
		"SELECT * FROM x WHERE b IN (SELECT k.w FROM " + hidden + ")",
		"WITH c AS (SELECT k.w FROM " + hidden + ") SELECT * FROM c",
		"SELECT * FROM " + hidden + " WHERE EXISTS (SELECT k.w)",
		"SELECT (SELECT k.w FROM " + hidden + ") FROM t AS k",
		"SELECT (SELECT k.w FROM " + hidden + " WHERE k.w=o.w) FROM t AS o",
		"SELECT x.b, (SELECT k.w FROM t AS k WHERE k.v=2) FROM " + hidden,

		"CREATE VIEW vh AS SELECT k.w FROM " + hidden,
		"CREATE VIEW vk AS SELECT k.w FROM " + inner,
		"CREATE VIEW vj AS SELECT j.w FROM " + inner,
		"SELECT * FROM vh",
		"SELECT count(*) FROM vh",
		"SELECT * FROM x, vh",
		"SELECT (SELECT w FROM vh)",
		"SELECT * FROM vk",
		"SELECT * FROM vj",

		"INSERT INTO log SELECT j.e FROM " + inner,
		"INSERT INTO log SELECT k.w FROM " + hidden,
		"SELECT * FROM log",
		"CREATE TRIGGER tr1 AFTER INSERT ON src BEGIN INSERT INTO log SELECT j.e FROM " + inner + "; END",
		"INSERT INTO src VALUES(1)",
		"SELECT * FROM log",
		"DROP TRIGGER tr1",
		"CREATE TRIGGER tr2 AFTER INSERT ON src BEGIN INSERT INTO log SELECT k.w FROM " + hidden + "; END",
		"INSERT INTO src VALUES(2)",
		"DROP TRIGGER tr2",

		"DELETE FROM log",
		"INSERT INTO log VALUES(0)",
		"UPDATE log SET z=j.w FROM y JOIN (u JOIN t ON u.a=t.v) AS j WHERE j.a=1",
		"UPDATE log SET z=j.w+1 FROM (u JOIN t ON u.a=t.v) AS j JOIN y ON y.e=j.a WHERE j.a=1",
		"UPDATE log SET z=(SELECT j.w) FROM y JOIN (u JOIN t ON u.a=t.v) AS j ON y.e=j.a WHERE a=2",
		"UPDATE log SET z=j.w FROM (u JOIN t ON u.a=t.v) AS j WHERE j.a=1",
		"SELECT * FROM log",
		"UPDATE log SET z=t.w+2 FROM y JOIN (u JOIN t ON u.a=t.v) AS j ON y.e=j.a WHERE u.a=1",
		"SELECT * FROM log",
		"UPDATE log SET z=w+3 FROM y JOIN (u JOIN t ON u.a=t.v) AS j ON y.e=j.a WHERE a=2",
		"SELECT * FROM log",
		"UPDATE log SET z=(SELECT j.w FROM t AS j WHERE j.v=1) FROM y JOIN (u JOIN t ON u.a=t.v) AS j ON y.e=j.a WHERE a=2",
		"SELECT * FROM log",
		"UPDATE log AS q SET z=q.z+100 FROM y JOIN (u JOIN t ON u.a=t.v) AS j ON y.e=j.a WHERE u.a=2",
		"SELECT * FROM log",

		"CREATE TRIGGER tr3 AFTER INSERT ON src BEGIN UPDATE log SET z=j.w FROM y JOIN (u JOIN t ON u.a=t.v) AS j WHERE j.a=1; END",
		"INSERT INTO src VALUES(3)",
		"DROP TRIGGER tr3",
		"CREATE TRIGGER tr4 AFTER INSERT ON src BEGIN UPDATE log SET z=j.w FROM (u JOIN t ON u.a=t.v) AS j WHERE j.a=1; END",
		"INSERT INTO src VALUES(4)",
		"DROP TRIGGER tr4",
		"CREATE TRIGGER tr5 AFTER INSERT ON src BEGIN UPDATE log SET z=t.w FROM (u JOIN t ON u.a=t.v) AS j WHERE u.a=new.s; END",
		"INSERT INTO src VALUES(2)",
		"SELECT * FROM log",
		"DROP TRIGGER tr5",
		"CREATE TRIGGER tr6 AFTER INSERT ON src BEGIN UPDATE log SET z=q.w FROM t AS q WHERE q.v=new.s; END",
		"INSERT INTO src VALUES(1)",
		"SELECT * FROM log",
		"DROP TRIGGER tr6",

		"CREATE TABLE wr(k INTEGER PRIMARY KEY, z) WITHOUT ROWID",
		"INSERT INTO wr VALUES(1,0)",
		"UPDATE wr SET z=j.w FROM y JOIN (u JOIN t ON u.a=t.v) AS j WHERE j.a=1",
		"UPDATE wr SET z=t.w FROM y JOIN (u JOIN t ON u.a=t.v) AS j ON y.e=j.a WHERE u.a=2",
		"SELECT * FROM wr",

		"CREATE VIEW vl AS SELECT z FROM log",
		"CREATE TABLE vlog(z)",
		"CREATE TRIGGER vtr INSTEAD OF UPDATE ON vl BEGIN INSERT INTO vlog VALUES(new.z); END",
		"UPDATE vl SET z=j.w FROM y JOIN (u JOIN t ON u.a=t.v) AS j WHERE j.a=1",
		"UPDATE vl SET z=t.w FROM y JOIN (u JOIN t ON u.a=t.v) AS j ON y.e=j.a WHERE u.a=1",
		"SELECT * FROM vlog",
	} {
		p, m := nested869Outcome(pureDB, q), nested869Outcome(mattnDB, q)
		if p != m {
			t.Errorf("%s:\n musql %s\n     C %s", q, p, m)
		}
	}
}
