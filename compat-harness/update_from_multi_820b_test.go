package compat

// UPDATE ... FROM where a target row matches several rows of a FROM that C
// does not flatten: C materializes it and keeps the last matching row in that
// plan's order, and so must the engine.

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

type upd820bShape struct {
	with, from, set string
}

var upd820bShapes = []upd820bShape{
	{"", "(SELECT * FROM s ORDER BY x LIMIT 100) AS s", ""},
	{"", "(SELECT * FROM s ORDER BY x DESC LIMIT 6) AS s", ""},
	{"", "(SELECT * FROM s ORDER BY y LIMIT 5 OFFSET 1) AS s", ""},
	{"", "(SELECT * FROM s ORDER BY k, y DESC LIMIT 7) AS s", ""},
	{"", "(SELECT * FROM s LIMIT 6) AS s", ""},
	{"", "(SELECT * FROM s LIMIT -1 OFFSET 2) AS s", ""},
	{"", "(SELECT * FROM s WHERE x>1 LIMIT 5) AS s", ""},
	{"", "(SELECT DISTINCT k, x, y FROM s) AS s", ""},
	{"", "(SELECT DISTINCT k, x%3 AS x, upper(y) AS y FROM s) AS s", ""},
	{"", "(SELECT k, x, max(y) AS y FROM s GROUP BY k, x) AS s", ""},
	{"", "(SELECT k, sum(x) AS x, group_concat(y) AS y FROM s GROUP BY k, x%2) AS s", ""},
	{"", "(SELECT k, x, y FROM s UNION ALL SELECT k, x+100, y FROM s) AS s", ""},
	{"", "(SELECT * FROM s UNION ALL SELECT k, x+100, y FROM s) AS s", ""},
	{"", "(SELECT k, x, y FROM s UNION SELECT k, x, y FROM s) AS s", ""},
	{"", "(SELECT k, x, y FROM s UNION SELECT k, x+1, y||'+' FROM s WHERE x>3) AS s", ""},
	{"WITH cm AS MATERIALIZED (SELECT * FROM s) ", "cm AS s", ""},
	{"WITH cm AS MATERIALIZED (SELECT * FROM s ORDER BY x DESC) ", "cm AS s", ""},
	{"", "vd AS s", ""},
	{"", "vl AS s", ""},
	{"", "vg AS s", ""},
	{"", "(s JOIN w ON w.k=s.k)", "a=s.x, b=w.z, c=s.y"},
	{"", "(w JOIN s ON w.k=s.k)", "a=s.x, b=w.z, c=s.y"},
	{"", "(s JOIN w ON w.k=s.k) JOIN u ON u.v=s.x%2", "a=s.x, b=w.z, c=u.v"},
	{"", "(SELECT * FROM s LIMIT 6) AS s JOIN w ON w.k=s.k", "a=s.x, b=w.z, c=s.y"},
	{"", "w JOIN (SELECT DISTINCT k, x, y FROM s) AS s ON w.k=s.k", "a=s.x, b=w.z, c=s.y"},
}

func upd820bSchema(extra ...string) []string {
	return append([]string{
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a, b, c)",
		"INSERT INTO t VALUES(1,0,0,0),(2,0,0,0),(3,0,0,0),(4,0,0,0)",
		"CREATE TABLE s(k INT, x INT, y TEXT)",
		"INSERT INTO s VALUES(2,5,'e'),(1,2,'b'),(3,9,'z'),(1,7,'g'),(2,1,'a'),(1,4,'d'),(3,3,'c'),(2,8,'h'),(1,7,'f'),(2,8,'i'),(3,9,'y')",
		"CREATE TABLE w(k INT, z TEXT)",
		"INSERT INTO w VALUES(3,'w3'),(1,'w1'),(2,'w2'),(1,'w0')",
		"CREATE TABLE u(v INT)",
		"INSERT INTO u VALUES(1),(0),(1)",
		"CREATE VIEW vd AS SELECT DISTINCT * FROM s",
		"CREATE VIEW vl AS SELECT * FROM s ORDER BY y DESC LIMIT 8",
		"CREATE VIEW vg AS SELECT k, x, min(y) AS y FROM s GROUP BY k, x",
	}, extra...)
}

func (sh upd820bShape) update(tail string) string {
	set := sh.set
	if set == "" {
		set = "a=s.x, b=s.y, c=s.x||s.y"
	}
	return sh.with + "UPDATE t SET " + set + " FROM " + sh.from + " WHERE t.id=s.k" + tail
}

// upd820bIndexed are the shapes that still answer with an index on s: a body
// C never pushes a term into, whose plan the planner decides, or no subquery.
var upd820bIndexed = map[string]bool{
	"(SELECT * FROM s LIMIT 6) AS s":           true,
	"(SELECT * FROM s LIMIT -1 OFFSET 2) AS s": true,
	"(SELECT * FROM s WHERE x>1 LIMIT 5) AS s": true,
	"cm AS s":               true,
	"(s JOIN w ON w.k=s.k)": true,
	"(w JOIN s ON w.k=s.k)": true,
	"(s JOIN w ON w.k=s.k) JOIN u ON u.v=s.x%2":        true,
	"(SELECT * FROM s LIMIT 6) AS s JOIN w ON w.k=s.k": true,
}

func TestUpdateFromMulti820bShapes(t *testing.T) {
	configs := map[string][]string{
		"noidx": nil,
		"w":     {"CREATE INDEX w_k ON w(k, z DESC)"},
		"wstat": {"CREATE INDEX w_k ON w(k)", "ANALYZE"},
	}
	upd820Both(t, func(t *testing.T) {
		for cn, extra := range configs {
			for _, sh := range upd820bShapes {
				name := cn + "/" + sh.with + sh.from
				t.Run(name, func(t *testing.T) {
					differ(t, name, append(upd820bSchema(extra...),
						sh.update(""), "SELECT changes()", "SELECT * FROM t ORDER BY id"))
				})
			}
		}
	})
}

// With an index on s, C may read a body through it, push a WHERE term into it
// or sort its ties otherwise: the engine answers where it follows that, and
// may decline the rest, never answer otherwise.
func TestUpdateFromMulti820bIndexed(t *testing.T) {
	configs := map[string][]string{
		"k":      {"CREATE INDEX s_k ON s(k)"},
		"kx":     {"CREATE INDEX s_kx ON s(k, x DESC)"},
		"x":      {"CREATE INDEX s_x ON s(x)"},
		"y":      {"CREATE INDEX s_y ON s(y DESC)"},
		"analyz": {"CREATE INDEX s_k ON s(k)", "CREATE INDEX w_k ON w(k)", "ANALYZE"},
	}
	upd820Both(t, func(t *testing.T) {
		for cn, extra := range configs {
			for _, sh := range upd820bShapes {
				name := cn + "/" + sh.with + sh.from
				stmts := append(upd820bSchema(extra...),
					sh.update(""), "SELECT changes()", "SELECT * FROM t ORDER BY id")
				t.Run(name, func(t *testing.T) {
					if upd820bIndexed[sh.from] && (sh.from != "cm AS s" || !strings.Contains(sh.with, "ORDER BY")) {
						differ(t, name, stmts)
						return
					}
					got, want := run(t, "musql", stmts), run(t, "cgo", stmts)
					if got[len(got)-3]["kind"] != "error" && !reflect.DeepEqual(got, want) {
						t.Errorf("%s: musql answers %v, C SQLite %v", name, got[len(got)-1], want[len(want)-1])
					}
				})
			}
		}
	})
}

func TestUpdateFromMulti820bWrites(t *testing.T) {
	trigger := []string{
		"CREATE TABLE log(n INTEGER PRIMARY KEY, id, oa, na, nb, nc)",
		"CREATE TRIGGER au AFTER UPDATE ON t BEGIN INSERT INTO log(id,oa,na,nb,nc) VALUES(new.id, old.a, new.a, new.b, new.c); END",
	}
	upd820Both(t, func(t *testing.T) {
		for _, sh := range upd820bShapes {
			t.Run("returning/"+sh.from, func(t *testing.T) {
				differ(t, sh.from, append(upd820bSchema(),
					sh.update(" RETURNING *"), "SELECT changes()", "SELECT * FROM t ORDER BY id"))
			})
			t.Run("trigger/"+sh.from, func(t *testing.T) {
				differ(t, sh.from, append(upd820bSchema(trigger...),
					sh.update(" RETURNING id, a, b"), "SELECT * FROM log ORDER BY n", "SELECT * FROM t ORDER BY id"))
			})
		}
	})
}

// The same join, run as a trigger body statement.
func TestUpdateFromMulti820bTriggerBody(t *testing.T) {
	log := []string{
		"CREATE TABLE log(n INTEGER PRIMARY KEY, id, na, nb, nc)",
		"CREATE TRIGGER au AFTER UPDATE ON t BEGIN INSERT INTO log(id,na,nb,nc) VALUES(new.id, new.a, new.b, new.c); END",
		"CREATE TABLE go(g)",
	}
	froms := []upd820bShape{
		{"", "s JOIN w ON w.k=s.k", "a=s.x, b=w.z, c=s.y"},
		{"", "w JOIN s ON w.k=s.k", "a=s.x, b=w.z, c=s.y"},
		{"", "s, w", "a=s.x, b=w.z, c=s.y"},
		{"", "(s JOIN w ON w.k=s.k)", "a=s.x, b=w.z, c=s.y"},
		{"", "s LEFT JOIN w ON w.k=s.k AND w.z<>'w1'", "a=s.x, b=w.z, c=s.y"},
		{"", "s", ""},
		{"", "(SELECT * FROM s LIMIT 6) AS s", ""},
		{"", "(SELECT DISTINCT k, x, y FROM s) AS s", ""},
		{"", "(SELECT * FROM s ORDER BY x DESC LIMIT 6) AS s", ""},
		{"", "vg AS s", ""},
	}
	extra := map[string][]string{
		"noidx": nil,
		"idx":   {"CREATE INDEX s_k ON s(k)", "CREATE INDEX w_k ON w(k, z DESC)"},
	}
	upd820Both(t, func(t *testing.T) {
		for cn, ex := range extra {
			for _, sh := range froms {
				cfg := ex
				// An index on s leaves only the LIMIT body's order followed.
				if cn == "idx" && (strings.HasPrefix(sh.from, "(SELECT") || sh.from == "vg AS s") && sh.from != "(SELECT * FROM s LIMIT 6) AS s" {
					cfg = ex[1:]
				}
				for _, ev := range []string{"AFTER INSERT ON go", "BEFORE INSERT ON go"} {
					name := cn + "/" + ev + "/" + sh.from
					where := " WHERE t.id=s.k"
					if strings.HasPrefix(sh.from, "s, w") {
						where = " WHERE w.k=s.k AND t.id=s.k"
					}
					set := sh.set
					if set == "" {
						set = "a=s.x, b=s.y, c=s.x||s.y"
					}
					t.Run(name, func(t *testing.T) {
						differ(t, name, append(upd820bSchema(append(cfg, log...)...),
							"CREATE TRIGGER g "+ev+" BEGIN UPDATE t SET "+set+" FROM "+sh.from+where+"; END",
							"INSERT INTO go VALUES(7)", "SELECT * FROM log ORDER BY n", "SELECT * FROM t ORDER BY id"))
					})
				}
			}
		}
	})
}

// A multi-row VALUES clause is a co-routine C codes at parse time.
func TestUpdateFromMulti820bValues(t *testing.T) {
	vals := "(VALUES(1,5,'p'),(1,3,'q'),(2,4,'r'),(2,6,'s'),(1,9,'u'))"
	upd820Both(t, func(t *testing.T) {
		for i, u := range []string{
			"UPDATE t SET a=v.column2, b=v.column3 FROM " + vals + " AS v WHERE t.id=v.column1",
			"UPDATE t SET a=v.column2, b=v.column3 FROM " + vals + " AS v WHERE t.id=v.column1 RETURNING *",
			"UPDATE t SET a=s.x, b=v.column3, c=s.y FROM " + vals + " AS v, s ON v.column1=s.k WHERE t.id=s.k",
			"UPDATE t SET a=s.x, b=v.column3, c=s.y FROM s, " + vals + " AS v WHERE v.column1=s.k AND t.id=s.k",
			"UPDATE t SET a=s.x, b=s.y FROM (SELECT k, x, y FROM s INTERSECT SELECT k, x, y FROM s WHERE x>2) AS s WHERE t.id=s.k",
			"UPDATE t SET a=s.x, b=s.y FROM (SELECT k, x, y FROM s EXCEPT SELECT k, x, y FROM s WHERE x=5) AS s WHERE t.id=s.k",
		} {
			differ(t, fmt.Sprint(i), append(upd820bSchema(
				"CREATE TABLE log(n INTEGER PRIMARY KEY, id, na, nb)",
				"CREATE TRIGGER au AFTER UPDATE ON t BEGIN INSERT INTO log(id,na,nb) VALUES(new.id, new.a, new.b); END"),
				u, "SELECT changes()", "SELECT * FROM log ORDER BY n", "SELECT * FROM t ORDER BY id"))
		}
	})
}

// A UNION whose arms read "*": C's estimate of it is not followed, so it may
// decline, never answer otherwise.
func TestUpdateFromMulti820bDeclined(t *testing.T) {
	upd820Both(t, func(t *testing.T) {
		for i, u := range []string{
			"UPDATE t SET a=s.x, b=s.y FROM (SELECT * FROM s UNION SELECT * FROM s) AS s WHERE t.id=s.k",
			"UPDATE t SET a=s.x, b=s.y FROM (SELECT * FROM s UNION ALL SELECT * FROM s ORDER BY x DESC) AS s WHERE t.id=s.k",
		} {
			stmts := append(upd820bSchema(), u, "SELECT * FROM t ORDER BY id")
			got, want := run(t, "musql", stmts), run(t, "cgo", stmts)
			if got[len(got)-2]["kind"] != "error" && !reflect.DeepEqual(got, want) {
				t.Errorf("%d: musql answers %v, C SQLite %v", i, got[len(got)-1], want[len(want)-1])
			}
		}
	})
}
