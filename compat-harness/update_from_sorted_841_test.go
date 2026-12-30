package compat

// UPDATE ... FROM where a target row matches several FROM rows of a sorted
// subquery or an outer join (#841): C keeps the last match in its plan's
// order, so the engine writes that row or declines, never another.

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func upd841Schema(extra ...string) []string {
	return append([]string{
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a, b)",
		"INSERT INTO t(id) VALUES(1),(2),(3)",
		"CREATE TABLE s(k INT, x INT, y TEXT)",
		"INSERT INTO s VALUES(3,2,'c'),(1,2,'a'),(3,4,'d'),(1,7,'e'),(2,5,'q'),(2,1,'b'),(3,9,'z'),(1,4,'m')",
		"CREATE TABLE w(k INT, z TEXT)",
		"INSERT INTO w VALUES(3,'w3'),(1,'w1'),(2,'w2'),(1,'w0')",
		"CREATE TABLE u(v INT)",
		"INSERT INTO u VALUES(1),(3),(1)",
		"CREATE VIEW vo AS SELECT k,x,y FROM s ORDER BY y DESC",
	}, extra...)
}

// upd841AnswerOrDecline lets the engine decline stmts[at], and otherwise wants
// C's answer to every statement.
func upd841AnswerOrDecline(t *testing.T, name string, stmts []string, at int) {
	t.Helper()
	got, want := run(t, "musql", stmts), run(t, "cgo", stmts)
	if got[at]["kind"] == "error" {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: musql answers %v, C SQLite %v", name, got[at:], want[at:])
	}
}

var upd841Indexes = map[string][]string{
	"none": nil,
	"k":    {"CREATE INDEX s_k ON s(k)"},
	"kx":   {"CREATE INDEX s_kx ON s(k, x DESC)"},
	"both": {"CREATE INDEX s_k ON s(k)", "CREATE INDEX s_kx ON s(k, x DESC)"},
	"wk":   {"CREATE INDEX s_k ON s(k)", "CREATE INDEX s_kx ON s(k, x DESC)", "CREATE INDEX w_k ON w(k)"},
	"y":    {"CREATE INDEX s_y ON s(y DESC)", "CREATE INDEX s_kx ON s(k, x DESC)"},
}

func TestUpdateFrom841Issue(t *testing.T) {
	leftJoin := []string{
		"CREATE TABLE s(k INT, x INT, y TEXT)", "INSERT INTO s VALUES(3,2,'c'),(3,4,'d')",
		"CREATE TABLE w(k INT)", "INSERT INTO w VALUES(3)",
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a)", "INSERT INTO t(id) VALUES(3)",
		"CREATE INDEX s_k ON s(k)", "CREATE INDEX s_kx ON s(k, x DESC)",
	}
	nested := []string{
		"CREATE TABLE s(k INT, x INT, y TEXT)", "INSERT INTO s VALUES(1,2,'a'),(1,7,'e')",
		"CREATE TABLE t(id INTEGER PRIMARY KEY, a)", "INSERT INTO t(id) VALUES(1)",
	}
	upd820Both(t, func(t *testing.T) {
		for _, ret := range []string{"", " RETURNING *"} {
			// C flattens the subquery, an inner join once s.x>1 rejects its
			// NULL row, and scans s by s_k: a=4.
			differ(t, "left"+ret, append(slices.Clone(leftJoin),
				"UPDATE t SET a=s.x FROM w LEFT JOIN (SELECT k,x FROM s ORDER BY k) AS s ON w.k=s.k WHERE t.id=s.k AND s.x>1"+ret,
				"SELECT * FROM t"))
			// C keeps both ORDER BYs: the ties on k come in y DESC order, a='a'.
			for i, u := range []string{
				"UPDATE t SET a=s.y FROM (SELECT k,y FROM (SELECT k,y FROM s ORDER BY y DESC) ORDER BY k) AS s WHERE t.id=s.k",
				"WITH cm AS NOT MATERIALIZED (SELECT k,y FROM (SELECT k,y FROM s ORDER BY y DESC) ORDER BY k) UPDATE t SET a=s.y FROM cm AS s WHERE t.id=s.k",
			} {
				stmts := append(slices.Clone(nested), u+ret, "SELECT * FROM t")
				upd841AnswerOrDecline(t, fmt.Sprint("nested", i, ret), stmts, len(stmts)-2)
			}
		}
	})
}

// A LEFT JOIN the WHERE reduces, in front of a sorted subquery: the engine
// answers as C does.
func TestUpdateFrom841Reduced(t *testing.T) {
	upd820Both(t, func(t *testing.T) {
		for cn, ix := range upd841Indexes {
			for _, u := range []string{
				"UPDATE t SET a=s.x, b=s.y FROM w LEFT JOIN (SELECT k,x,y FROM s ORDER BY k) AS s ON w.k=s.k WHERE t.id=s.k AND s.x>1",
				"UPDATE t SET a=s.x, b=w.z FROM w LEFT JOIN (SELECT k,x,y FROM s ORDER BY k) AS s ON w.k=s.k WHERE t.id=s.k AND s.x>1",
				"UPDATE t SET a=s.x, b=s.y FROM w LEFT JOIN (SELECT k,x,y FROM s ORDER BY x) AS s ON w.k=s.k WHERE t.id=s.k",
				"UPDATE t SET a=s.x, b=s.y FROM w LEFT JOIN s ON w.k=s.k WHERE t.id=s.k AND s.x>1",
				"UPDATE t SET a=s.x, b=w.z FROM w LEFT JOIN s ON w.k=s.k WHERE s.y IS NOT NULL AND t.id=w.k",
			} {
				name := cn + "/" + u
				t.Run(name, func(t *testing.T) {
					differ(t, name, append(upd841Schema(ix...), u+" RETURNING id, a, b", "SELECT * FROM t ORDER BY id"))
				})
			}
		}
	})
}

// Sorted subqueries, nested ones, views and outer joins in every place, over
// each set of indexes: the engine may decline, never answer otherwise.
func TestUpdateFrom841Shapes(t *testing.T) {
	subs := []string{
		"s",
		"(SELECT k,x,y FROM s ORDER BY k) AS s",
		"(SELECT k,x,y FROM s ORDER BY y DESC) AS s",
		"(SELECT k,x,y FROM s WHERE x>1 ORDER BY k DESC) AS s",
		"(SELECT k,x,y FROM (SELECT k,x,y FROM s ORDER BY y DESC) ORDER BY k) AS s",
		"(SELECT k,x,y FROM (SELECT k,x,y FROM (SELECT k,x,y FROM s ORDER BY x)) ORDER BY k) AS s",
		"(SELECT k,x,y FROM (SELECT k,x,y FROM (SELECT k,x,y FROM s ORDER BY x) ORDER BY y)) AS s",
		"(SELECT k,x,y FROM vo ORDER BY k) AS s",
	}
	froms := []string{
		"%s WHERE t.id=s.k",
		"w JOIN %s ON w.k=s.k WHERE t.id=s.k",
		"w LEFT JOIN %s ON w.k=s.k WHERE t.id=s.k AND s.x>1",
		"w LEFT JOIN %s ON w.k=s.k WHERE t.id=w.k",
		"w LEFT JOIN %s ON w.k=s.k AND s.x>1 WHERE t.id=w.k",
		"w LEFT JOIN %s ON w.k=s.k WHERE t.id=w.k AND s.y IS NOT NULL",
		"u LEFT JOIN w ON w.k=u.v LEFT JOIN %s ON w.k=s.k WHERE t.id=s.k",
		"%s LEFT JOIN w ON w.k=s.k WHERE t.id=s.k AND w.z>'w0'",
		"u, %s WHERE u.v=s.k AND t.id=s.k",
	}
	upd820Both(t, func(t *testing.T) {
		for cn, ix := range upd841Indexes {
			for _, sub := range subs {
				for _, f := range froms {
					set := "a=s.x, b=s.y"
					if strings.HasPrefix(f, "w ") {
						set = "a=s.x, b=w.z"
					}
					u := "UPDATE t SET " + set + " FROM " + fmt.Sprintf(f, sub) + " RETURNING id, a, b"
					name := cn + "/" + u
					t.Run(name, func(t *testing.T) {
						stmts := append(upd841Schema(ix...), u, "SELECT * FROM t ORDER BY id")
						upd841AnswerOrDecline(t, name, stmts, len(stmts)-2)
					})
				}
			}
		}
	})
}

// sqlite3ExprImpliesNonNullRow strips "IS NOT NULL" only from a WHERE's
// leftmost term, so C keeps the LEFT JOIN below outer and loops over w first.
func TestOuterJoinNotNullReduction841(t *testing.T) {
	upd820Both(t, func(t *testing.T) {
		for cn, ix := range map[string][]string{
			"none": nil,
			"sk":   {"CREATE INDEX s_k ON s(k)"},
			"both": {"CREATE INDEX s_k ON s(k)", "CREATE INDEX w_k ON w(k)"},
		} {
			for i, q := range []string{
				"SELECT group_concat(s.y||w.z) FROM w LEFT JOIN s ON w.k=s.k WHERE w.k>0 AND s.y IS NOT NULL",
				"SELECT group_concat(s.y||w.z) FROM w LEFT JOIN s ON w.k=s.k WHERE s.y IS NOT NULL AND w.k>0",
				"SELECT s.y, w.z, row_number() OVER () FROM w LEFT JOIN s ON w.k=s.k WHERE w.k>0 AND s.y IS NOT NULL",
				"UPDATE t SET a=s.y, b=w.z FROM w LEFT JOIN s ON w.k=s.k WHERE t.id=w.k AND s.y IS NOT NULL RETURNING *",
			} {
				name := fmt.Sprint(cn, "/", i)
				stmts := append(upd841Schema(ix...), q, "SELECT * FROM t ORDER BY id")
				if strings.HasPrefix(q, "UPDATE") {
					upd841AnswerOrDecline(t, name, stmts, len(stmts)-2)
					continue
				}
				differ(t, name, stmts)
			}
		}
	})
}
