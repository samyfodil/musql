package compat

// UPDATE ... FROM where a target row matches several rows of a subquery, CTE,
// view or join: C keeps the last one in its plan order, and so must the engine.

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The worker runs the engine, so the JIT-off pass is set in its environment.
func upd820Both(t *testing.T, f func(t *testing.T)) {
	withAndWithoutJIT(t, func(t *testing.T) {
		if strings.HasSuffix(t.Name(), "/nojit") {
			t.Setenv("MUSQL_JIT", "0")
		}
		f(t)
	})
}

func TestUpdateFromMulti820Issue(t *testing.T) {
	upd820Both(t, func(t *testing.T) {
		for i, u := range []string{
			"UPDATE log SET x = u.v FROM u",
			"UPDATE log SET x = v FROM (SELECT v FROM u)",
			"UPDATE log SET x = s.v FROM (SELECT v FROM u) s WHERE s.v > 0",
			"WITH c AS (SELECT v FROM u) UPDATE log SET x = c.v FROM c",
			"UPDATE log SET x = vu.v FROM vu",
			"UPDATE log SET x = u.v FROM u JOIN w ON w.k=1",
		} {
			differ(t, fmt.Sprint(i), []string{
				"CREATE TABLE u(v)", "INSERT INTO u VALUES(1),(2)",
				"CREATE VIEW vu AS SELECT v FROM u",
				"CREATE TABLE w(k)", "INSERT INTO w VALUES(1),(1)",
				"CREATE TABLE log(x)", "INSERT INTO log VALUES(0)",
				u, "SELECT x, changes() FROM log",
			})
		}
	})
}

var upd820Setup = []string{
	"CREATE TABLE t(id INTEGER PRIMARY KEY, a, b, c)",
	"INSERT INTO t VALUES(1,0,0,0),(2,0,0,0),(3,0,0,0),(4,0,0,0)",
	"CREATE TABLE s(k INT, x INT, y TEXT)",
	"INSERT INTO s VALUES(2,5,'e'),(1,2,'b'),(3,9,'z'),(1,7,'g'),(2,1,'a'),(1,4,'d'),(3,3,'c'),(2,8,'h')",
	"CREATE TABLE w(k INT, z TEXT)",
	"INSERT INTO w VALUES(3,'w3'),(1,'w1'),(2,'w2'),(1,'w0')",
}

var upd820Froms = []string{
	"s",
	"(SELECT * FROM s) AS s",
	"(SELECT * FROM s ORDER BY x) AS s",
	"(SELECT * FROM s ORDER BY x DESC) AS s",
	"(SELECT * FROM s ORDER BY k DESC, y) AS s",
	"(SELECT * FROM s ORDER BY k) AS s",
	"(SELECT k, x, y FROM s WHERE x>1) AS s",
	"(SELECT k, x+0 AS x, upper(y) AS y FROM s) AS s",
	"(SELECT * FROM (SELECT * FROM s ORDER BY y DESC)) AS s",
	"c AS s",
	"co AS s",
	"vs AS s",
	"vo AS s",
	"s JOIN w ON w.k=s.k",
	"w JOIN s ON w.k=s.k",
	"s JOIN w USING(k)",
	"s NATURAL JOIN w",
	"s, w",
	"s CROSS JOIN w",
	"w CROSS JOIN s",
	"w LEFT JOIN s ON w.k=s.k",
	"s LEFT JOIN w ON w.k=s.k AND w.z<>'w1'",
	"s JOIN (SELECT * FROM w ORDER BY z) AS w ON w.k=s.k",
	"(SELECT s.k, s.x, s.y FROM s JOIN w ON w.k=s.k) AS s",
}

// C runs these bodies on their own instead of flattening them, over a plan
// the engine does not follow: it may decline them, never answer otherwise.
var upd820Unflattened = []string{
	"(SELECT * FROM s ORDER BY x LIMIT 100) AS s",
	"(SELECT * FROM s LIMIT 6) AS s",
	"(SELECT DISTINCT k, x, y FROM s) AS s",
	"(SELECT k, x, max(y) AS y FROM s GROUP BY k, x) AS s",
	"(SELECT * FROM s UNION ALL SELECT k, x+100, y FROM s) AS s",
	"(SELECT * FROM s UNION SELECT * FROM s) AS s",
	"(VALUES(1,5,'p'),(1,3,'q'),(2,4,'r'),(2,6,'s')) AS v, s ON v.column1=s.k",
	"cm AS s",
	"vd AS s",
	"(s JOIN w ON w.k=s.k)",
}

func upd820With(from string) string {
	switch {
	case strings.HasPrefix(from, "c AS"):
		return "WITH c AS (SELECT * FROM s) "
	case strings.HasPrefix(from, "cm AS"):
		return "WITH cm AS MATERIALIZED (SELECT * FROM s) "
	case strings.HasPrefix(from, "co AS"):
		return "WITH co AS (SELECT * FROM s ORDER BY x DESC) "
	}
	return ""
}

func upd820Schema(extra ...string) []string {
	stmts := append([]string{}, upd820Setup...)
	stmts = append(stmts,
		"CREATE VIEW vs AS SELECT * FROM s",
		"CREATE VIEW vo AS SELECT * FROM s ORDER BY x",
		"CREATE VIEW vd AS SELECT DISTINCT * FROM s")
	return append(stmts, extra...)
}

func TestUpdateFromMulti820Shapes(t *testing.T) {
	configs := map[string][]string{
		"noidx":  nil,
		"k":      {"CREATE INDEX s_k ON s(k)"},
		"kx":     {"CREATE INDEX s_kx ON s(k, x DESC)"},
		"x":      {"CREATE INDEX s_x ON s(x)"},
		"w":      {"CREATE INDEX w_k ON w(k, z DESC)"},
		"analyz": {"CREATE INDEX s_k ON s(k)", "CREATE INDEX w_k ON w(k)", "ANALYZE"},
	}
	upd820Both(t, func(t *testing.T) {
		for cn, extra := range configs {
			for _, from := range upd820Froms {
				name := cn + "/" + from
				t.Run(name, func(t *testing.T) {
					differ(t, name, append(upd820Schema(extra...),
						upd820With(from)+"UPDATE t SET a=s.x, b=s.y, c=s.x||s.y FROM "+from+" WHERE t.id=s.k",
						"SELECT changes()", "SELECT * FROM t ORDER BY id"))
				})
			}
		}
	})
}

func TestUpdateFromMulti820Writes(t *testing.T) {
	froms := []string{
		"s",
		"(SELECT * FROM s) AS s",
		"(SELECT * FROM s ORDER BY x DESC) AS s",
		"c AS s",
		"vs AS s",
		"s JOIN w ON w.k=s.k",
	}
	trigger := []string{
		"CREATE TABLE log(n INTEGER PRIMARY KEY, id, oa, na, nb)",
		"CREATE TRIGGER au AFTER UPDATE ON t BEGIN INSERT INTO log(id,oa,na,nb) VALUES(new.id, old.a, new.a, new.b); END",
	}
	unique := []string{"CREATE UNIQUE INDEX t_a ON t(a) WHERE a<>0"}
	uniqueAll := []string{"UPDATE t SET a=-id", "CREATE UNIQUE INDEX t_a ON t(a)"}
	cases := []struct {
		name, update string
		extra        []string
	}{
		{"returning", "UPDATE t SET a=s.x, b=s.y FROM %s WHERE t.id=s.k RETURNING *", nil},
		{"trigger", "UPDATE t SET a=s.x, b=s.y FROM %s WHERE t.id=s.k", trigger},
		{"selfref", "UPDATE t SET a=t.a+s.x, b=t.b||s.y FROM %s WHERE t.id=s.k", trigger},
		{"unique", "UPDATE t SET a=s.x*10+t.id FROM %s WHERE t.id=s.k", uniqueAll},
		// the first match of a row would collide, the last need not
		{"unique-first", "UPDATE t SET a=s.x FROM %s WHERE t.id=s.k", unique},
		{"unique-clash", "UPDATE t SET a=s.k%%2+1 FROM %s WHERE t.id=s.k", unique},
		{"ignore", "UPDATE OR IGNORE t SET a=s.k%%2+1, b=s.y FROM %s WHERE t.id=s.k", append(unique, trigger...)},
		{"replace", "UPDATE OR REPLACE t SET a=s.k%%2+1, b=s.y FROM %s WHERE t.id=s.k", append(unique, trigger...)},
	}
	upd820Both(t, func(t *testing.T) {
		for _, c := range cases {
			for _, from := range froms {
				name := c.name + "/" + from
				t.Run(name, func(t *testing.T) {
					differ(t, name, append(upd820Schema(c.extra...),
						upd820With(from)+fmt.Sprintf(c.update, from),
						"SELECT changes()", "SELECT * FROM t ORDER BY id",
						map[bool]string{true: "SELECT * FROM log ORDER BY n", false: "SELECT 1"}[strings.Contains(strings.Join(c.extra, " "), "TRIGGER")]))
				})
			}
		}
	})
}

func TestUpdateFromMulti820Unflattened(t *testing.T) {
	upd820Both(t, func(t *testing.T) {
		for _, from := range upd820Unflattened {
			stmts := append(upd820Schema(),
				upd820With(from)+"UPDATE t SET a=s.x, b=s.y, c=s.x||s.y FROM "+from+" WHERE t.id=s.k",
				"SELECT * FROM t ORDER BY id")
			got, want := run(t, "musql", stmts), run(t, "cgo", stmts)
			if got[len(got)-2]["kind"] != "error" && !reflect.DeepEqual(got, want) {
				t.Errorf("%s: musql answers %v, C SQLite %v", from, got[len(got)-1], want[len(want)-1])
			}
		}
	})
}

// An ON term naming a target column C cannot see, and the shapes inside a
// trigger body.
func TestUpdateFromMulti820Scopes(t *testing.T) {
	upd820Both(t, func(t *testing.T) {
		for i, u := range []string{
			"UPDATE t SET a=s.x FROM s JOIN w ON w.k=t.id WHERE t.id=s.k",
			"UPDATE t SET a=s.x FROM s JOIN w ON w.k=s.k AND \"a\"='a' WHERE t.id=s.k",
			"UPDATE t SET a=s.x FROM s JOIN w ON w.k=s.k AND id>0 WHERE t.id=s.k",
			"UPDATE t SET a=s.x FROM s JOIN w USING(k) WHERE t.id=k",
		} {
			stmts := append(upd820Schema(), u, "SELECT * FROM t ORDER BY id")
			got, want := run(t, "musql", stmts), run(t, "cgo", stmts)
			if got[len(got)-2]["kind"] != "error" && !reflect.DeepEqual(got, want) {
				t.Errorf("%d: musql answers %v, C SQLite %v", i, got[len(got)-2:], want[len(want)-2:])
			}
		}
		for i, from := range []string{"(SELECT * FROM s ORDER BY x DESC) AS s", "vs AS s"} {
			differ(t, fmt.Sprint("trigger-body", i), append(upd820Schema(),
				"CREATE TABLE go(x)",
				"CREATE TRIGGER g AFTER INSERT ON go BEGIN UPDATE t SET a=s.x, b=s.y FROM "+from+" WHERE t.id=s.k; END",
				"INSERT INTO go VALUES(1)", "SELECT * FROM t ORDER BY id"))
		}
	})
}
