package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// intRealMatrix runs each query on both engines over ddl. A query this engine
// declines where C answers is counted; one it answers otherwise than C, rows
// in order, fails.
func intRealMatrix(t *testing.T, name string, ddl, queries []string) {
	t.Helper()
	open := func(drv, dsn string) *sql.DB {
		db, err := sql.Open(drv, dsn)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		for _, s := range ddl {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s: %s: %v", drv, s, err)
			}
		}
		return db
	}
	edb := open("sqlite", filepath.Join(t.TempDir(), "e.sqlite"))
	defer edb.Close()
	cdb := open("sqlite3", ":memory:")
	defer cdb.Close()
	run := func(db *sql.DB, q string) (string, error) {
		rows, err := db.Query(q)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		var out strings.Builder
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return "", err
			}
			fmt.Fprintf(&out, " %v", vals)
		}
		return out.String(), rows.Err()
	}
	same, declined := 0, 0
	for _, q := range queries {
		want, cerr := run(cdb, q)
		got, err := run(edb, q)
		switch {
		case cerr != nil && err != nil:
			same++
		case cerr != nil:
			t.Errorf("[%s] %s\n  engine: %s\n  cgo:    %v", name, q, got, cerr)
		case err != nil && strings.Contains(err.Error(), "unsupported"):
			declined++
		case err != nil:
			t.Errorf("[%s] %s\n  engine: %v\n  cgo:    %s", name, q, err, want)
		case got != want:
			t.Errorf("[%s] %s\n  engine: %s\n  cgo:    %s", name, q, got, want)
		default:
			same++
		}
	}
	t.Logf("[%s] %d queries: %d as C, %d declined", name, len(queries), same, declined)
}

var intRealMatrixDDL = []string{
	`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
	`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
	`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
	`CREATE VIEW vd AS SELECT DISTINCT k, b x, coalesce(b,0) y, p FROM g`,
	`CREATE VIEW vl AS SELECT k, b x, coalesce(b,0) y, p FROM g LIMIT 10`,
	`CREATE VIEW w1 AS SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb`,
	`CREATE TABLE t2(a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, c)`,
	`INSERT INTO t2(a,c) VALUES (7,1),(8,'x')`,
	`CREATE VIEW vb AS SELECT b x, c y FROM t2`,
	`CREATE VIEW vc AS SELECT b x, CAST(c AS BLOB) y FROM t2`,
}

// TestWindowIntRealCompoundMatrix holds a window over a UNION ALL subquery to
// C's answers where an operand holds a REAL VIRTUAL generated column's
// integral value (MEM_IntReal). C flattens the compound into the window's
// sub-select when its arms' affinities agree, and each arm then reads its own
// FROM clause: a view C flattens in turn as the scan holds it, a subquery the
// arm keeps (DISTINCT, a LIMIT under restriction (15), a GROUP BY) through
// OP_RealAffinity. The last queries are compounds whose arms differ only in
// SQLITE_AFF_NONE against BLOB, and arms with a LIMIT subquery read alone.
func TestWindowIntRealCompoundMatrix(t *testing.T) {
	arms := map[byte]string{
		'A': "SELECT k, y, x FROM v",
		'B': "SELECT k, y, x FROM vd",
		'C': "SELECT k, y, x FROM vl",
		'D': "SELECT k, y, x FROM (SELECT * FROM v)",
		'E': "SELECT k, y, x FROM (SELECT DISTINCT * FROM v)",
		'F': "SELECT k, y, x FROM (SELECT * FROM v LIMIT 4)",
		'G': "SELECT k, coalesce(b,0) y, b x FROM g",
		'H': "SELECT k+10 k, y, x FROM v",
		'I': "SELECT k, y, x FROM v WHERE k > 2",
		'J': "SELECT k, y, x FROM vd WHERE k > 2",
		'K': "SELECT k, y, x FROM (SELECT * FROM vd)",
		'L': "SELECT k, y, x FROM (SELECT k, x, y, p FROM v ORDER BY k DESC)",
		'M': "SELECT g.k, v.y, v.x FROM g LEFT JOIN v USING (k)",
		'N': "SELECT g.k, vd.y, vd.x FROM g LEFT JOIN vd USING (k)",
		'O': "SELECT k, y, x FROM (SELECT k, y, x FROM v GROUP BY k)",
		'P': "SELECT k, y, x FROM (SELECT k, y, x FROM vd UNION ALL SELECT k, y, x FROM v)",
		'Q': "SELECT k, b y, b x FROM g",
		'R': "SELECT k, y, x FROM vd, (SELECT 1) one",
	}
	lists := []string{
		"quote(lag(y/2) OVER ()), quote(lag(x) OVER ()), quote(x), quote(y)",
		"typeof(max(x) OVER (ORDER BY k)), quote(sum(y) OVER (ORDER BY k)), x+1",
		"quote(first_value(x) OVER (PARTITION BY y ORDER BY k)), quote(min(y) OVER ())",
		"quote(lag(x) OVER (ORDER BY x)), typeof(y)",
		"quote(max(x) OVER ()), quote(nth_value(y,2) OVER (ORDER BY k ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING))",
	}
	var queries []string
	for _, pr := range strings.Fields("AA AB BA BB CC AC CA DE ED DD EE FA AF GA GB BG HA AH HE IJ JI KA KK LA AL MA NA AN OA AO ABC BAG PA AP QQ QA QB BQ RA AR") {
		var parts []string
		for i := range pr {
			parts = append(parts, arms[pr[i]])
		}
		from := strings.Join(parts, " UNION ALL ")
		for _, sel := range lists {
			q := "SELECT " + sel + " FROM (" + from + ")"
			queries = append(queries, q,
				"SELECT DISTINCT "+sel+" FROM ("+from+")",
				q+" LIMIT 5",
				q+" WHERE k > 1",
				"SELECT * FROM ("+q+")",
				"WITH c AS ("+from+") SELECT "+sel+" FROM c",
				q+" ORDER BY 1")
		}
	}
	queries = append(queries,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM v UNION ALL SELECT b, c FROM t2)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM vb UNION ALL SELECT b, c FROM t2)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM v UNION ALL SELECT x, y FROM vb)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM vc UNION ALL SELECT b, c FROM t2)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM vc UNION ALL SELECT x, y FROM vb)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM vc UNION ALL SELECT x, y FROM v)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM v UNION ALL SELECT b, coalesce(c, 0) FROM t2)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT b x, coalesce(b, 0) y FROM g UNION ALL SELECT b, c FROM t2)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT b x, coalesce(b, 0) y FROM g UNION ALL SELECT x, y FROM v)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM (SELECT b x, c y FROM t2) UNION ALL SELECT b, c FROM t2)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM (SELECT b x, coalesce(c, 0) y FROM t2) UNION ALL SELECT b, c FROM t2)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM (SELECT b x, coalesce(c, 0) y FROM t2) UNION ALL SELECT x, y FROM v)`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM (SELECT b x, coalesce(c, 0) y FROM t2) UNION ALL SELECT b, coalesce(c, 0) FROM t2)`,
		`SELECT 'x' UNION ALL SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g LIMIT 10) w`,
		`WITH RECURSIVE r(x, n) AS (SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1), 1 FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g LIMIT 10) w UNION ALL SELECT x, n+1 FROM r WHERE n < 1) SELECT x FROM r`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g LIMIT 10) w`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g LIMIT 10) w UNION ALL SELECT 'x'`,
		`SELECT 'x' UNION ALL SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s/2) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, coalesce(b, 0) s FROM g LIMIT 10) w`,
		`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s/2) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, coalesce(b, 0) s FROM g LIMIT 10) w`,
		`SELECT 'x' UNION ALL SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s/2) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, coalesce(b, 0) s FROM g) w`,
		`SELECT 'x' UNION ALL SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s/2) OVER (ORDER BY k)) FROM g LIMIT 1) FROM vl w(k, x, s, p)`,
		`SELECT 'x' UNION ALL SELECT quote(y/2) || quote(x) FROM vl`,
		`SELECT quote(y/2) || quote(x) FROM vl UNION ALL SELECT 'x'`,
		`SELECT quote(y/2) || quote(x) FROM (SELECT * FROM v LIMIT 3) UNION SELECT 'x'`,
		`SELECT 'x', 1 UNION ALL SELECT quote(y/2) || quote(x), count(*) FROM (SELECT * FROM v LIMIT 3) GROUP BY k`,
		`SELECT 'x' EXCEPT SELECT quote(y/2) || quote(x) FROM (SELECT * FROM v LIMIT 3)`,
		`SELECT 'x', 0.5 UNION ALL SELECT x, y FROM (SELECT * FROM v LIMIT 3) ORDER BY 2`,
		`SELECT * FROM (SELECT 'x', 0.5 UNION ALL SELECT x, y FROM (SELECT * FROM v LIMIT 3)) ORDER BY 2`,
		`SELECT quote(a), quote(b) FROM (SELECT 'x' a, 0.5 b UNION ALL SELECT x, y/2 FROM (SELECT * FROM v LIMIT 3))`,
		`SELECT quote(a), quote(b) FROM (SELECT x a, y/2 b FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT x, y/2 FROM vl)`,
		`SELECT sum(b), typeof(sum(b)), group_concat(a) FROM (SELECT x a, y/2 b FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT x, y/2 FROM vl)`,
		`SELECT quote(lag(x) OVER (ORDER BY k)), quote(y/2) FROM vl UNION ALL SELECT 'a', 'b'`,
		`SELECT quote(lag(x) OVER ()), quote(lag(y/2) OVER ()) FROM (SELECT * FROM v LIMIT 4) UNION ALL SELECT quote(lag(x) OVER ()), quote(lag(y/2) OVER ()) FROM vl`,
		`SELECT quote(max(x) OVER (ORDER BY k)), quote(min(y) OVER ()) FROM vl UNION ALL SELECT 1, 2`,
		`SELECT 1, 2 UNION ALL SELECT quote(max(x) OVER (ORDER BY k)), quote(min(y/2) OVER ()) FROM (SELECT * FROM v LIMIT 3)`,
		`SELECT k, quote(sum(y) OVER (ORDER BY y DESC)) FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT 1, 2`,
		`SELECT * FROM (SELECT k, quote(lag(x) OVER (ORDER BY y DESC)) FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT 1, 2)`,
		`SELECT k, quote(lag(x) OVER (ORDER BY y DESC)), quote(lag(y/2) OVER (ORDER BY y DESC)) FROM (SELECT * FROM v LIMIT 3) UNION SELECT 1, 2, 3`,
		`SELECT k, quote(x), quote(y/2) FROM (SELECT * FROM v LIMIT 3) UNION SELECT 1, 2, 3`,
		`SELECT k, quote(x), quote(y/2) FROM (SELECT * FROM v LIMIT 3) EXCEPT SELECT 1, 2, 3`,
		`SELECT k, quote(x), quote(y/2) FROM (SELECT * FROM v LIMIT 3) INTERSECT SELECT k, quote(x), quote(y/2) FROM vl`,
		`SELECT quote(x), quote(y/2) FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT quote(x), quote(y/2) FROM (SELECT * FROM v LIMIT 2 OFFSET 1)`,
		`SELECT quote(x), quote(y/2) FROM (SELECT * FROM v ORDER BY k DESC LIMIT 3) UNION ALL SELECT quote(x), quote(y/2) FROM vl`,
		`SELECT (SELECT quote(x) || quote(y/2) FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT 'z' LIMIT 1)`,
		`SELECT k IN (SELECT y FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT x FROM vl) FROM g`,
		`SELECT count(*), quote(sum(y)), quote(max(x)) FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT 1, 2, 3`,
		`SELECT quote(x), quote(y/2) FROM (SELECT * FROM v LIMIT 3), (SELECT 1) UNION ALL SELECT 1, 2`,
		`SELECT quote(x), quote(y/2) FROM (SELECT * FROM v LIMIT 3) WHERE k > 1 UNION ALL SELECT 1, 2`,
		`SELECT DISTINCT quote(x), quote(y/2) FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT 1, 2`,
		`WITH c AS (SELECT * FROM v LIMIT 3) SELECT quote(x), quote(y/2) FROM c UNION ALL SELECT quote(x), quote(y/2) FROM c`,
		`WITH c AS (SELECT * FROM v LIMIT 3) SELECT quote(x), quote(y/2) FROM c UNION ALL SELECT 1, 2`,
		`SELECT a, b FROM (SELECT quote(x) a, quote(y/2) b FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT 1, 2) ORDER BY 1`,
		`SELECT quote(x), quote(y/2) FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT 1, 2 ORDER BY 1`,
		`SELECT quote(x), quote(y/2) FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT 1, 2 LIMIT 2`,
		`SELECT x, y, typeof(x), typeof(y) FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT 1, 2, 3, 4`,
		`SELECT typeof(x), typeof(y), quote(x), quote(y) FROM (SELECT x, y FROM (SELECT * FROM v LIMIT 3) UNION ALL SELECT 1, 2)`,
		`SELECT typeof(x), typeof(y), quote(x), quote(y) FROM (SELECT x, y FROM (SELECT * FROM v LIMIT 3) UNION SELECT 1, 2)`,
		`SELECT typeof(x), typeof(y), quote(x), quote(y) FROM (SELECT x, y FROM vl UNION ALL SELECT x, y FROM vd) ORDER BY 3`,
		`SELECT sum(x), typeof(sum(y)), quote(max(y)) FROM (SELECT x, y FROM vl UNION ALL SELECT x, y FROM vd)`,
		`WITH c AS (SELECT DISTINCT * FROM v) SELECT quote(lag(y/2) OVER ()), quote(lag(x) OVER ()) FROM (SELECT k, y, x FROM c UNION ALL SELECT k, y, x FROM c)`,
		`WITH c AS (SELECT DISTINCT * FROM v) SELECT quote(lag(y/2) OVER ()), quote(lag(x) OVER ()) FROM (SELECT k, y, x FROM c UNION ALL SELECT k, y, x FROM v)`,
		`WITH c AS (SELECT * FROM v LIMIT 5) SELECT quote(lag(y/2) OVER ()), quote(lag(x) OVER ()) FROM (SELECT k, y, x FROM c UNION ALL SELECT k, y, x FROM c)`,
		`WITH c AS (SELECT * FROM v LIMIT 5) SELECT quote(lag(y/2) OVER ()), quote(lag(x) OVER ()) FROM (SELECT k, y, x FROM v UNION ALL SELECT k, y, x FROM c)`,
		`WITH c AS (SELECT * FROM v) SELECT quote(lag(y/2) OVER ()), quote(lag(x) OVER ()) FROM (SELECT k, y, x FROM c UNION ALL SELECT k, y, x FROM c)`,
		`WITH c AS MATERIALIZED (SELECT * FROM v) SELECT quote(lag(y/2) OVER ()), quote(lag(x) OVER ()) FROM (SELECT k, y, x FROM c UNION ALL SELECT k, y, x FROM v)`,
		`WITH c AS (SELECT * FROM v LIMIT 3) SELECT quote(x), quote(y/2) FROM c UNION ALL SELECT quote(x), quote(y/2) FROM c UNION ALL SELECT quote(x), quote(y/2) FROM c`,
		`WITH c AS (SELECT * FROM v LIMIT 3) SELECT quote(x), quote(y/2) FROM v UNION ALL SELECT quote(x), quote(y/2) FROM c`,
		`WITH c AS (SELECT * FROM v LIMIT 3) SELECT quote(x), quote(y/2) FROM c UNION ALL SELECT (SELECT quote(x) FROM c), 1`,
	)
	intRealMatrix(t, "compound", intRealMatrixDDL, queries)
}

// TestWindowIntRealOuterColumnMatrix holds a window query nested in another to
// C's answers where an operand names the enclosing query's column: C lifts it
// into the buffer of the sub-select below (selectWindowRewriteExprCb), a REAL
// column read back as a REAL and any other as the integer the record holds.
// An outer join's side is lifted whole whether C flattened it or not.
func TestWindowIntRealOuterColumnMatrix(t *testing.T) {
	outers := [][2]string{
		{"g g0 LEFT JOIN v USING (k)", ""},
		{"g g0 LEFT JOIN vd v USING (k)", ""},
		{"g g0 LEFT JOIN vl v USING (k)", ""},
		{"g g0 JOIN v USING (k)", ""},
		{"g g0 JOIN vd v USING (k)", ""},
		{"v", ""},
		{"vd v", ""},
		{"g g0 LEFT JOIN (SELECT k, b x, coalesce(b,0) y FROM g) v USING (k)", ""},
		{"v LEFT JOIN g g0 USING (k)", ""},
		{"g g0 LEFT JOIN v ON v.k = g0.k + 1", ""},
		{"(SELECT * FROM v) v", ""},
		{"g g0, v", " WHERE v.k = g0.k"},
		{"g g0 LEFT JOIN (SELECT k, b x, coalesce(b,0) y FROM g UNION ALL SELECT k+10, b, coalesce(b,0) FROM g) v USING (k)", ""},
		{"v g0 LEFT JOIN v USING (k)", ""},
	}
	subs := []string{
		"(SELECT quote(lag(v.x) OVER ()) || '/' || quote(lag(v.y) OVER (ORDER BY g2.p)) || count(*) FROM g g2 GROUP BY g2.p, g2.k LIMIT 1 OFFSET 1)",
		"(SELECT quote(max(v.x) OVER ()) || typeof(min(v.y) OVER ()) FROM g g2 GROUP BY g2.p LIMIT 1)",
		"(SELECT quote(sum(v.y) OVER (ORDER BY g2.p)) || '/' || quote(v.x) || '/' || quote(v.y) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1)",
		"(SELECT quote(first_value(v.y/2) OVER (ORDER BY count(*))) || quote(lag(v.x + 1) OVER ()) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 2)",
		"(SELECT typeof(lag(v.x) OVER (PARTITION BY v.y)) || quote(max(v.y) OVER (PARTITION BY g2.p)) FROM g g2 GROUP BY g2.p, g2.k LIMIT 1 OFFSET 1)",
		"(SELECT quote(lag(v.x) OVER ()) || quote(lag(v.y) OVER (ORDER BY g2.k)) FROM g g2 LIMIT 1 OFFSET 1)",
		"(SELECT quote(lag(v.x) OVER ()) || quote(max(g2.b)) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1)",
		"(SELECT quote(lag(v.y) OVER ()) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1)",
		"(SELECT quote(lag(v.x) OVER ()) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1)",
		"(SELECT quote(lag(v.x) OVER (ORDER BY g2.p)) || quote(lag(v.x) OVER ()) || quote(lag(v.y) OVER ()) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1)",
	}
	var queries []string
	for _, o := range outers {
		for _, s := range subs {
			q := "SELECT " + s + " FROM " + o[0] + o[1]
			queries = append(queries, q,
				"SELECT DISTINCT "+s+" FROM "+o[0]+o[1],
				q+" LIMIT 3",
				q+" ORDER BY 1",
				"SELECT * FROM ("+q+")")
		}
	}
	intRealMatrix(t, "outer-column", intRealMatrixDDL, queries)
}

// TestWindowIntRealOrderTermMatrix holds a window subquery whose ORDER BY
// term stands for a result column to C's answers: the term is a copy whose
// window C computes a second time one sub-select further in, and a co-routine
// hands the result column back from it (SQLITE_ECEL_OMITREF), as a subquery,
// a CTE read once or a view alike.
func TestWindowIntRealOrderTermMatrix(t *testing.T) {
	intRealMatrix(t, "order-term", intRealMatrixDDL, []string{
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY 1`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mn`,
		`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY quote(max(b) OVER (ORDER BY k))`,
		`SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb)`,
		`SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) LIMIT 4`,
		`SELECT mn, mb FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb)`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT mn, mb FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mn) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY 1) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY 2) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb DESC) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb, mn) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mn, mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY k) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb LIMIT 4) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c LIMIT 4`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT DISTINCT * FROM c`,
		`WITH c AS (SELECT DISTINCT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c ORDER BY mn`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c WHERE mb <> '2'`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c UNION ALL SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c, c c2 WHERE c.mb = c2.mb`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT count(*), mb FROM c GROUP BY mb`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT g.k, c.* FROM g LEFT JOIN c ON c.mb = g.k`,
		`WITH c AS (SELECT max(b) OVER (ORDER BY k) mb, min(b) OVER () mn FROM g ORDER BY mb) SELECT quote(mb), quote(mn), typeof(mb), typeof(mn), mb + 1 FROM c`,
		`WITH c AS (SELECT max(b) OVER (ORDER BY k) mb, min(b) OVER () mn FROM g ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT typeof(max(b) OVER (ORDER BY k)) mb, typeof(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(lag(b) OVER (ORDER BY k)) mb, quote(sum(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn, quote(lag(b) OVER (PARTITION BY p)) lg FROM g ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn, quote(lag(b) OVER (PARTITION BY p)) lg FROM g ORDER BY mn) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn, quote(lag(b) OVER (PARTITION BY p)) lg FROM g ORDER BY lg) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn, quote(lag(b) OVER (PARTITION BY p)) lg FROM g ORDER BY lg, mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(x) OVER (ORDER BY k)) mb, quote(min(y) OVER ()) mn FROM v ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(y) OVER (ORDER BY k)) mb, quote(min(y/2) OVER ()) mn FROM v ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(y) OVER (ORDER BY k)) mb, quote(min(y/2) OVER ()) mn FROM vd ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(y) OVER (ORDER BY k)) mb, quote(min(y/2) OVER ()) mn FROM vl ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(v.x) OVER (ORDER BY g.k)) mb, quote(min(v.y) OVER ()) mn FROM g LEFT JOIN v USING (k) ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY p)) mb, quote(min(b) OVER ()) mn, count(*) n FROM g GROUP BY p, k ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb), d AS (SELECT * FROM c) SELECT * FROM d`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM (SELECT * FROM c)`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT (SELECT mb || mn FROM c LIMIT 1 OFFSET 2)`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT mb IN (SELECT mb FROM c), mn FROM c`,
		`SELECT * FROM w1`,
		`SELECT mn, mb FROM w1 LIMIT 3`,
		`WITH c AS MATERIALIZED (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c`,
		`WITH c AS NOT MATERIALIZED (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c`,
		`WITH c(m1, m2) AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(min(b) OVER ()) mn, quote(max(b) OVER (ORDER BY k)) mb FROM g ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(min(b) OVER ()) mn, quote(max(b) OVER (ORDER BY k)) mb FROM g ORDER BY mn) SELECT * FROM c`,
		`SELECT quote(min(b) OVER ()) mn, quote(max(b) OVER (ORDER BY k)) mb FROM g ORDER BY mn`,
		`SELECT quote(min(b) OVER ()) mn, quote(max(b) OVER (ORDER BY k)) mb FROM g ORDER BY mb`,
		`SELECT * FROM w1 WHERE mb <> '2'`,
		`SELECT DISTINCT * FROM w1`,
		`SELECT * FROM w1 ORDER BY mn`,
		`SELECT * FROM w1 ORDER BY mb DESC`,
		`SELECT * FROM w1, g WHERE g.k = w1.mb`,
		`SELECT * FROM w1 UNION ALL SELECT * FROM w1`,
		`SELECT count(*), mb FROM w1 GROUP BY mb`,
		`SELECT * FROM (SELECT * FROM w1)`,
		`SELECT g.k, w1.* FROM g LEFT JOIN w1 ON w1.mb = g.k`,
		`SELECT (SELECT mb || mn FROM w1 LIMIT 1 OFFSET 2)`,
		`SELECT typeof(mb), mb + 1, mn || 'x' FROM w1`,
		`WITH c AS (SELECT * FROM w1) SELECT * FROM c`,
		`SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) WHERE mb <> '2'`,
		`SELECT DISTINCT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb)`,
		`SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) UNION ALL SELECT 1, 2`,
		`SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) ORDER BY mn`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT *, (SELECT count(*) FROM c) FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c WHERE mb IN (SELECT mb FROM c)`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c WHERE EXISTS (SELECT 1 FROM c c2 WHERE c2.mn = c.mn)`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c UNION ALL SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c UNION ALL SELECT 1, 2`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT 1, 2 UNION ALL SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb), d AS (SELECT * FROM c) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c LIMIT (SELECT count(*) FROM c) - 2`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT (SELECT mb FROM c LIMIT 1), * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT (SELECT mb FROM c c2 WHERE c2.mb = c.mb LIMIT 1), * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM (SELECT * FROM c) UNION ALL SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c WHERE mb NOT IN (SELECT mb FROM c WHERE mb = '9')`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c GROUP BY mb, mn HAVING count(*) < (SELECT count(*) FROM c)`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c EXCEPT SELECT 1, 2`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c UNION SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT (SELECT group_concat(mb || mn) FROM c), (SELECT group_concat(mn || mb) FROM c)`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT (SELECT group_concat(mb || mn) FROM c)`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT g.k, (SELECT group_concat(mb || mn) FROM c WHERE mb >= g.k) FROM g`,
		`SELECT *, (SELECT count(*) FROM w1) FROM w1`,
		`SELECT * FROM w1 WHERE mb IN (SELECT mb FROM w1)`,
		`SELECT (SELECT group_concat(mb || mn) FROM w1)`,
		`SELECT g.k, (SELECT group_concat(mb || mn) FROM w1 WHERE mb >= g.k) FROM g`,
		`SELECT * FROM w1 UNION SELECT * FROM w1`,
		`SELECT * FROM w1 EXCEPT SELECT 1, 2`,
		`SELECT k FROM g WHERE k IN (SELECT mb FROM w1)`,
		`SELECT k, k IN (SELECT mb FROM w1), k IN (SELECT mn FROM w1), CAST(k AS TEXT) IN (SELECT mb FROM w1) FROM g`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT k, CAST(k AS TEXT) IN (SELECT mb FROM c) FROM g`,
		`SELECT k, CAST(k AS TEXT) IN (SELECT mb FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb)) FROM g`,
		`SELECT k, EXISTS (SELECT 1 FROM w1 WHERE mb = CAST(g.k AS TEXT)) FROM g`,
		`SELECT k, (SELECT mb FROM w1 WHERE mb = CAST(g.k AS TEXT)) FROM g`,
		`SELECT k, CAST(k AS TEXT) IN (SELECT mb FROM w1 LIMIT 100) FROM g`,
		`SELECT k, CAST(k AS TEXT) NOT IN (SELECT mb FROM w1) FROM g`,
		`SELECT k, (CAST(k AS TEXT), '1.0') IN (SELECT mb, mn FROM w1) FROM g`,
		`SELECT k, CAST(k AS TEXT) IN (SELECT mb FROM w1 UNION ALL SELECT mb FROM w1) FROM g`,
	})
}

// TestWindowIntRealCastNameMatrix holds two windows whose keys are CASTs to
// C's answers: sqlite3WindowCompare compares the type names as
// sqlite3ExprAlloc kept them, dequoted (sqlite3Dequote), so an empty quoted
// name is the name left out and the two are one window.
func TestWindowIntRealCastNameMatrix(t *testing.T) {
	intRealMatrix(t, "cast-name", intRealMatrixDDL, []string{
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS ''))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS ""))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS []))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`,
		"SELECT quote(max(b) OVER (ORDER BY CAST(k AS ``))), quote(min(b) OVER (ORDER BY CAST(k AS \"\"))) FROM g",
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS " "))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS INT))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS "INT"))), quote(min(b) OVER (ORDER BY CAST(k AS INT))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS "int"))), quote(min(b) OVER (ORDER BY CAST(k AS INT))) FROM g`,
		"SELECT quote(max(b) OVER (ORDER BY CAST(k AS [INT]))), quote(min(b) OVER (ORDER BY CAST(k AS `INT`))) FROM g",
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS "" ""))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS """"))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS "") DESC)), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`,
		`SELECT quote(max(b) OVER (PARTITION BY CAST(p AS ""))), quote(min(b) OVER (PARTITION BY CAST(p AS))) FROM g`,
		`SELECT quote(max(b) OVER (PARTITION BY CAST(p AS "") ORDER BY k)), quote(min(b) OVER (PARTITION BY CAST(p AS) ORDER BY k)), typeof(lag(b) OVER (PARTITION BY CAST(p AS '') ORDER BY k)) FROM g`,
		`SELECT quote(sum(b) OVER (ORDER BY CAST(k AS ""))), typeof(first_value(b) OVER (ORDER BY CAST(k AS))), quote(lag(b) OVER (ORDER BY CAST(k AS '')) + 1) FROM g`,
		`SELECT quote(max(x) OVER (ORDER BY CAST(k AS ""))), quote(min(y) OVER (ORDER BY CAST(k AS))) FROM v`,
		`SELECT quote(max(x) OVER (ORDER BY CAST(k AS ""))), quote(min(y) OVER (ORDER BY CAST(k AS))) FROM vd`,
		`SELECT quote(max(x) OVER (ORDER BY CAST(k AS ""))), quote(min(y) OVER (ORDER BY CAST(k AS))) FROM vl`,
		`SELECT quote(max(y) OVER (ORDER BY CAST(k AS ""))), quote(min(y/2) OVER (ORDER BY CAST(k AS))) FROM v`,
		`SELECT quote(max(y) OVER (ORDER BY CAST(k AS ""))), quote(min(y/2) OVER (ORDER BY CAST(k AS " "))) FROM v`,
		`SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))) m, quote(min(b) OVER (ORDER BY CAST(k AS))) n FROM g)`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))) m, quote(min(b) OVER (ORDER BY CAST(k AS))) n FROM g) SELECT * FROM c`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g UNION ALL SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS ''))) FROM g`,
		`SELECT DISTINCT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g LIMIT 3`,
		`SELECT quote(max(v.x) OVER (ORDER BY CAST(g.k AS ""))), quote(min(v.y) OVER (ORDER BY CAST(g.k AS))) FROM g LEFT JOIN v USING (k)`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(p AS ""))), quote(min(b) OVER (ORDER BY CAST(p AS))), count(*) FROM g GROUP BY p, k`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g ORDER BY k DESC`,
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS "") ROWS 1 PRECEDING)), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`,
	})
}
