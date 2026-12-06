package engine

import (
	"errors"
	"path/filepath"
	"testing"
)

// TestIntRealReachesWindow holds the places a REAL VIRTUAL generated column's
// integral value (MEM_IntReal) reaches a window operand, and the queries
// beside them, to C's answers, measured against C SQLite 3.53.2:
//
//   - a compound C merges (UNION, EXCEPT, INTERSECT, or UNION ALL under an
//     ORDER BY) codes each arm under the merge's ORDER BY, and only an arm
//     that needs a sorter stores the value as an integer: over
//     "SELECT k, coalesce(b,0) FROM g UNION SELECT k+10, coalesce(b,0) FROM g"
//     the first arm walks the rowid and stays REAL, the second sorts;
//   - a subquery C flattens into the innermost window sub-select brings its
//     ORDER BY along, and the operands are evaluated ahead of that sorter;
//   - an aggregate query whose loop delivers its groups reads each row off the
//     cursor, and a subquery of it reads the columns where they are;
//   - a column holding a subquery, in a subquery C flattened, is that
//     expression to a window query nested in the enclosing SELECT, and no
//     column to lift;
//   - the subqueries and views a flattened subquery's own FROM clause names
//     are flattened in their turn, and a CTE like a subquery;
//   - an enclosing aggregate query's column is a TK_AGG_COLUMN, which no
//     window sub-select lifts into its buffer;
//   - a "*" arm is coded under the merge's ORDER BY with its columns'
//     collating sequences.
//   - an expression column of a LEFT JOIN's flattened right operand is a
//     column of a GROUP BY query (TK_IF_NULL_ROW), read back from its sorter;
//   - a CTE the statement names twice fills one table, whichever reference
//     is coded first.
//
// Each query runs on the file and in a session over it, with the JIT and
// without.
func TestIntRealReachesWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.musq")
	buildDB(t, path,
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`CREATE VIEW v2 AS SELECT k, y, x z FROM v`,
		`CREATE TABLE gc(k INTEGER PRIMARY KEY, t TEXT COLLATE NOCASE, b REAL GENERATED ALWAYS AS (k) VIRTUAL)`,
		`INSERT INTO gc(k,t) VALUES (1,'a'),(2,'B')`,
		`CREATE TABLE gn(k INTEGER PRIMARY KEY, t TEXT COLLATE NOCASE, u TEXT COLLATE RTRIM, b REAL GENERATED ALWAYS AS (k) VIRTUAL)`,
		`INSERT INTO gn(k,t,u) VALUES (1,'a','x '),(2,'B','x'),(3,'b','y')`,
		`CREATE TABLE t(a)`, `INSERT INTO t VALUES (1),(2),(3),(4),(5)`,
		`CREATE TABLE u(b)`, `INSERT INTO u VALUES (10),(20)`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	query := map[string]func(string) ([][]Value, error){
		"file": func(q string) ([][]Value, error) {
			_, rows, err := p.Query(q)
			return rows, err
		},
		"session": func(q string) ([][]Value, error) {
			_, rows, err := n.Query(q, nil)
			return rows, err
		},
	}
	answers := []struct{ q, want string }{
		// A merged arm is still part of a compound: its subquery's LIMIT does
		// not move onto it (restriction (15)).
		{`SELECT * FROM (SELECT a FROM t LIMIT 2) UNION ALL SELECT b FROM u ORDER BY 1 DESC`, `20 10 2 1`},
		{`SELECT b FROM u UNION ALL SELECT * FROM (SELECT a FROM t LIMIT 2) ORDER BY 1 DESC`, `20 10 2 1`},
		{`SELECT * FROM (SELECT a FROM t LIMIT 2) UNION SELECT b FROM u`, `1 2 10 20`},
		{`SELECT * FROM (SELECT a FROM t LIMIT 2) UNION SELECT b FROM u ORDER BY 1 DESC`, `20 10 2 1`},
		{`SELECT * FROM (SELECT a FROM t LIMIT 3) EXCEPT SELECT b FROM u ORDER BY 1 DESC`, `3 2 1`},
		{`SELECT * FROM (SELECT a FROM t LIMIT 3) INTERSECT SELECT a FROM t ORDER BY 1 DESC`, `3 2 1`},
		{`SELECT a FROM (SELECT a FROM t LIMIT 2) UNION ALL SELECT a FROM (SELECT a FROM t LIMIT 1) ORDER BY 1 DESC`, `2 1 1`},
		{`SELECT * FROM (SELECT * FROM (SELECT a FROM t LIMIT 2) UNION ALL SELECT b FROM u ORDER BY 1 DESC)`, `20 10 2 1`},
		{`SELECT x FROM (SELECT a x FROM t LIMIT 2) UNION ALL SELECT b FROM u ORDER BY 1 DESC LIMIT 3`, `20 10 2`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY k)) FROM (SELECT k, coalesce(b,0) y FROM g UNION SELECT k+10, coalesce(b,0) FROM g)`, `NULL 0.5 1.0 1.5 0 1.25 2.0 0 1 1 0 1.25`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY k)) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g ORDER BY 1)`, `NULL 0.5 1.0 1.5 0 1.25 2.0 0 1 1 0 1.25`},
		{`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `NULL|NULL|NULL 1|1|0.5 2|2|1.0 3|3|1.5 0|NULL|0 2.5|2.5|1.25`},
		{`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM v GROUP BY k`, `0.5/6 1.0/6 1.5/6 0/6 1.25/6 2.0/6`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4`},
		{`SELECT (SELECT quote(lag(v.y) OVER ()) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1), count(*) FROM g g0 LEFT JOIN v USING (k) GROUP BY v.k`, `1|1 2|1 3|1 0|1 2.5|1 4|1`},
		{`SELECT quote(v.y), quote(sum(v.y)), quote(v.x) FROM g g0 LEFT JOIN v USING (k) GROUP BY v.k`, `1|1|1.0 2|2|2.0 3|3|3.0 0|0|NULL 2.5|2.5|2.5 4|4|4.0`},
		{`WITH c AS (SELECT DISTINCT * FROM v) SELECT quote(y/2), quote(x) FROM c UNION ALL SELECT quote(y/2), quote(x) FROM c`, `0|1.0 1|2.0 1|3.0 0|NULL 1.25|2.5 2|4.0 0|1.0 1|2.0 1|3.0 0|NULL 1.25|2.5 2|4.0`},
		{`WITH c AS (SELECT DISTINCT * FROM v) SELECT quote(y/2), quote(x) FROM c`, `0.5|1.0 1.0|2.0 1.5|3.0 0|NULL 1.25|2.5 2.0|4.0`},
		{`SELECT k, b FROM g UNION SELECT k, b FROM g`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT * FROM g UNION SELECT * FROM g`, `1|1|1.0|1 2|2|2.0|1 3|3|3.0|2 4|||2 5|2.5|2.5|2 6|4|4.0|3`},
		{`SELECT k, b FROM g INTERSECT SELECT k, b FROM g`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0`},
		{`SELECT k, coalesce(b,0) FROM g EXCEPT SELECT 1, 1`, `2|2.0 3|3.0 4|0 5|2.5 6|4.0`},
		{`SELECT k, b FROM g UNION ALL SELECT k+10, b FROM g ORDER BY 1 DESC`, `16|4 15|2.5 14| 13|3 12|2 11|1 6|4.0 5|2.5 4| 3|3.0 2|2.0 1|1.0`},
		{`SELECT k, b FROM g UNION ALL SELECT k+10, b FROM g ORDER BY 2, 1`, `4| 14| 1|1 11|1 2|2 12|2 5|2.5 15|2.5 3|3 13|3 6|4 16|4`},
		{`SELECT k, a FROM g UNION SELECT k, coalesce(b,0) FROM g`, `1|1.0 2|2.0 3|3.0 4| 4|0 5|2.5 6|4.0`},
		{`SELECT k, coalesce(b,0) FROM g UNION SELECT k, a FROM g`, `1|1 2|2 3|3 4| 4|0 5|2.5 6|4`},
		{`SELECT k, coalesce(b,0) FROM g INTERSECT SELECT k, a FROM g`, `1|1.0 2|2.0 3|3.0 5|2.5 6|4.0`},
		{`SELECT k, a FROM g INTERSECT SELECT k, coalesce(b,0) FROM g`, `1|1 2|2 3|3 5|2.5 6|4`},
		{`SELECT k, b FROM g UNION SELECT k+10, b FROM g UNION ALL SELECT k+20, b FROM g`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0 11|1 12|2 13|3 14| 15|2.5 16|4 21|1.0 22|2.0 23|3.0 24| 25|2.5 26|4.0`},
		{`SELECT k, b FROM g UNION ALL SELECT k+10, b FROM g UNION SELECT k+20, b FROM g`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0 11|1 12|2 13|3 14| 15|2.5 16|4 21|1 22|2 23|3 24| 25|2.5 26|4`},
		{`SELECT k, b FROM g UNION SELECT k+10, b FROM g UNION ALL SELECT k+20, b FROM g ORDER BY 1`, `1|1.0 2|2.0 3|3.0 4| 5|2.5 6|4.0 11|1 12|2 13|3 14| 15|2.5 16|4 21|1 22|2 23|3 24| 25|2.5 26|4`},
		{`SELECT k, b FROM g UNION ALL SELECT k, b FROM g UNION ALL SELECT k, b FROM g UNION ALL SELECT k, b FROM g ORDER BY 1 LIMIT 5`, `1|1.0 1|1.0 1|1.0 1|1.0 2|2.0`},
		{`SELECT b FROM g UNION SELECT b FROM g`, ` 1 2 2.5 3 4`},
		{`SELECT 1 UNION SELECT 1.0`, `1.0`},
		{`SELECT quote(y), quote(y/2) FROM (SELECT k, coalesce(b,0) y FROM g UNION SELECT k+10, coalesce(b,0) FROM g) ORDER BY k`, `1.0|0.5 2.0|1.0 3.0|1.5 0|0 2.5|1.25 4.0|2.0 1|0 2|1 3|1 0|0 2.5|1.25 4|2`},
		{`SELECT quote(y), quote(y/2) FROM (SELECT k, coalesce(b,0) y FROM g EXCEPT SELECT k+10, coalesce(b,0) FROM g)`, `1.0|0.5 2.0|1.0 3.0|1.5 0|0 2.5|1.25 4.0|2.0`},
		{`SELECT quote(y), quote(y/2) FROM (SELECT k, coalesce(b,0) y FROM g INTERSECT SELECT k, coalesce(b,0) FROM g)`, `1.0|0.5 2.0|1.0 3.0|1.5 0|0 2.5|1.25 4.0|2.0`},
		{`SELECT quote(y), quote(y/2) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g ORDER BY 1 LIMIT 8)`, `1.0|0.5 2.0|1.0 3.0|1.5 0|0 2.5|1.25 4.0|2.0 1|0 2|1`},
		{`SELECT quote(y), quote(y/2) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g ORDER BY 2, 1)`, `0|0 0|0 1|0 1|0 2|1 2|1 2.5|1.25 2.5|1.25 3|1 3|1 4|2 4|2`},
		{`SELECT quote(y), quote(y/2) FROM g g0 JOIN (SELECT k, coalesce(b,0) y FROM g UNION SELECT k+10, coalesce(b,0) FROM g) c USING (k)`, `1.0|0.5 2.0|1.0 3.0|1.5 0|0 2.5|1.25 4.0|2.0`},
		{`WITH c AS (SELECT k, coalesce(b,0) y FROM g UNION SELECT k+10, coalesce(b,0) FROM g) SELECT quote(a.y/2), quote(z.y/2) FROM c a JOIN c z USING (k)`, `0|0 1|1 1|1 0|0 1.25|1.25 2|2 0|0 1|1 1|1 0|0 1.25|1.25 2|2`},
		{`SELECT k IN (SELECT coalesce(b,0) FROM g UNION SELECT 7), (SELECT quote(y/2) FROM (SELECT k, coalesce(b,0) y FROM g g2 WHERE g2.k = g.k UNION SELECT 99, 99) LIMIT 1) FROM g`, `1|0.5 1|1.0 1|1.5 1|0 0|1.25 0|2.0`},
		{`SELECT quote(y/2) FROM (SELECT coalesce(b, 0) y FROM g UNION SELECT 7) ORDER BY 1`, `0 0 1 1 1.25 2 3`},
		{`SELECT quote(lag(y) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g ORDER BY 1 DESC)`, `NULL|NULL 1|0.5 2|1.0 3|1.5 0|0 2.5|1.25 4|2.0 1|0 2|1 3|1 0|0 2.5|1.25`},
		{`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k DESC)`, `NULL|NULL|NULL 4|4|2.0 2.5|2.5|1.25 0|NULL|0 3|3|1.5 2|2|1.0`},
		{`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10 LIMIT 4)`, `NULL|NULL|NULL 1|1|0.5 2|2|1.0 3|3|1.5`},
		{`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY 2, 1)`, `NULL|NULL|NULL 0|NULL|0 1|1|0.5 2|2|1.0 2.5|2.5|1.25 3|3|1.5`},
		{`SELECT quote(lag(y) OVER (ORDER BY k)), quote(lag(z) OVER (ORDER BY k)), quote(lag(y/2) OVER (ORDER BY k)) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `NULL|NULL|NULL 1|1.0|0 2|2.0|1 3|3.0|1 0|NULL|0 2.5|2.5|1.25`},
		{`SELECT quote(y), quote(z), quote(y/2), quote(lag(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `1|1.0|0|NULL 2|2.0|1|0.5 3|3.0|1|1.0 0|NULL|0|1.5 2.5|2.5|1.25|0 4|4.0|2|1.25`},
		{`SELECT quote(max(y/2) OVER ()), quote(min(y) OVER (ORDER BY k)), quote(max(z) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `2|1|4.0 2|1|4.0 2|1|4.0 2|0|4.0 2|0|4.0 2|0|4.0`},
		{`SELECT quote(max(y/2) OVER (ORDER BY k)), quote(min(y/2) OVER ()), quote(max(z) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `0|0|4 1|0|4 1|0|4 1|0|4 1.25|0|4 2|0|4`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) WHERE k > 1`, `NULL|NULL 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) ORDER BY k DESC`, `1.25|2.5 0|NULL 1.5|3 1.0|2 0.5|1 NULL|NULL`},
		{`SELECT quote(sum(y/2) OVER ()), quote(group_concat(z) OVER ()), quote(first_value(y) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `6.25|'1,2,3,2.5,4'|1 6.25|'1,2,3,2.5,4'|1 6.25|'1,2,3,2.5,4'|1 6.25|'1,2,3,2.5,4'|1 6.25|'1,2,3,2.5,4'|1 6.25|'1,2,3,2.5,4'|1`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()), count(*) OVER () FROM (SELECT k, y, x z FROM v ORDER BY k+10)`, `NULL|NULL|6 0|1.0|6 1|2.0|6 1|3.0|6 0|NULL|6 1.25|2.5|6`},
		{`WITH c AS MATERIALIZED (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c`, `NULL|NULL 0|1.0 1|2.0 1|3.0 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT DISTINCT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `NULL|NULL 0|1.0 1|2.0 1|3.0 0|NULL 1.25|2.5`},
		{`SELECT quote(y), quote(z), quote(y/2) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `1|1.0|0 2|2.0|1 3|3.0|1 0|NULL|0 2.5|2.5|1.25 4|4.0|2`},
		{`SELECT y/2, z FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10 LIMIT 3)`, `0.5|1 1.0|2 1.5|3`},
		{`SELECT count(*), sum(y/2), max(z) FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10)`, `6|5.25|4.0`},
		{`SELECT (SELECT quote(v.y/2) FROM g LIMIT 1) FROM v GROUP BY k`, `0.5 1.0 1.5 0 1.25 2.0`},
		{`SELECT quote(v.y/2), (SELECT quote(v.y/2) FROM g LIMIT 1) FROM v GROUP BY k`, `0.5|0.5 1.0|1.0 1.5|1.5 0|0 1.25|1.25 2.0|2.0`},
		{`SELECT (SELECT quote(v.y) || '/' || quote(v.x) || '/' || quote(v.x/2) FROM g LIMIT 1) FROM v GROUP BY k`, `1.0/1.0/0.5 2.0/2.0/1.0 3.0/3.0/1.5 0/NULL/NULL 2.5/2.5/1.25 4.0/4.0/2.0`},
		{`SELECT (SELECT quote(coalesce(g.b,0)/2) || '/' || quote(g.b) FROM g g2 LIMIT 1) FROM g GROUP BY k`, `0.5/1.0 1.0/2.0 1.5/3.0 0/NULL 1.25/2.5 2.0/4.0`},
		{`SELECT (SELECT quote(coalesce(g.b,0)/2) || '/' || quote(g.b) FROM g g2 LIMIT 1) FROM g GROUP BY p`, `0.5/1.0 1.5/3.0 2.0/4.0`},
		{`SELECT (SELECT quote(v.y/2) || '/' || quote(v.y) || '/' || quote(v.x) FROM g LIMIT 1) FROM v GROUP BY k HAVING count(*) > 0`, `0.5/1.0/1.0 1.0/2.0/2.0 1.5/3.0/3.0 0/0/NULL 1.25/2.5/2.5 2.0/4.0/4.0`},
		{`SELECT (SELECT quote(v.y/2) || '/' || quote(v.y) || '/' || quote(v.x) FROM g LIMIT 1) FROM v GROUP BY k ORDER BY k DESC`, `2.0/4.0/4.0 1.25/2.5/2.5 0/0/NULL 1.5/3.0/3.0 1.0/2.0/2.0 0.5/1.0/1.0`},
		{`SELECT (SELECT quote(v.y/2) || '/' || quote(v.y) || '/' || quote(v.x) FROM g LIMIT 1), count(*) FROM v`, `0.5/1.0/1.0|6`},
		{`SELECT (SELECT quote(v.y/2) || '/' || quote(v.x) || '/' || count(*) OVER () FROM g LIMIT 1) FROM v GROUP BY k`, `0.5/1.0/6 1.0/2.0/6 1.5/3.0/6 0/NULL/6 1.25/2.5/6 2.0/4.0/6`},
		{`SELECT (SELECT quote(v.y/2) || '/' || quote(v.x) || '/' || count(*) OVER () FROM g LIMIT 1) FROM v GROUP BY p`, `0.5/1.0/6 1.5/3.0/6 2.0/4.0/6`},
		{`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1), count(*) FROM v`, `0.5/6|6`},
		{`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM v GROUP BY k HAVING count(*) > 0`, `0.5/6 1.0/6 1.5/6 0/6 1.25/6 2.0/6`},
		{`SELECT (SELECT quote(max(v.y/2) OVER ()) || '/' || quote(min(v.y) OVER (ORDER BY k)) || '/' || quote(max(v.x) OVER ()) FROM g LIMIT 1) FROM v GROUP BY p`, `0.5/1.0/1.0 1.5/3.0/3.0 2.0/4.0/4.0`},
		{`SELECT (SELECT quote(g.b) || '/' || count(*) OVER () FROM g g2 LIMIT 1) FROM g GROUP BY k`, `1.0/6 2.0/6 3.0/6 NULL/6 2.5/6 4.0/6`},
		{`SELECT (SELECT quote(coalesce(g.b,0)/2) || '/' || count(*) OVER () FROM g g2 LIMIT 1) FROM g GROUP BY p`, `0.5/6 1.5/6 2.0/6`},
		{`SELECT (SELECT quote(max(g.b) OVER ()) || '/' || quote(max(coalesce(g.b,0)/2) OVER ()) FROM g g2 LIMIT 1) FROM g GROUP BY k`, `1/0.5 2/1.0 3/1.5 NULL/0 2.5/1.25 4/2.0`},
		{`SELECT (SELECT quote(max(g.b) OVER ()) || '/' || quote(max(coalesce(g.b,0)/2) OVER ()) FROM g g2 LIMIT 1), count(*) FROM g`, `1/0.5|6`},
		{`SELECT (SELECT quote(max(g.b) OVER ()) || '/' || quote(min(g.b) OVER (ORDER BY k)) || '/' || quote(g.b) FROM g g2 LIMIT 1) FROM g GROUP BY p`, `1.0/1.0/1.0 3.0/3.0/3.0 4.0/4.0/4.0`},
		{`SELECT quote(b), quote(max(b)), quote(coalesce(b,0)/2) FROM g GROUP BY k`, `1.0|1.0|0.5 2.0|2.0|1.0 3.0|3.0|1.5 NULL|NULL|0 2.5|2.5|1.25 4.0|4.0|2.0`},
		{`SELECT quote(b), quote(max(b)), quote(coalesce(b,0)/2) FROM g GROUP BY p`, `2.0|2.0|1.0 3.0|3.0|1.5 4.0|4.0|2.0`},
		{`SELECT typeof(m) FROM (SELECT max(b) m FROM g GROUP BY k ORDER BY 1)`, `null integer integer real integer integer`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) || '/' || quote(w.s) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `1/1/1.0 2/2/2.0 3/3/3.0 NULL/NULL/NULL 2.5/2.5/2.5 4/4/4.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) || '/' || quote(w.s) FROM g LIMIT 1) FROM (SELECT DISTINCT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `1.0/1.0/1.0 2.0/2.0/2.0 3.0/3.0/3.0 NULL/NULL/NULL 2.5/2.5/2.5 4.0/4.0/4.0`},
		{`SELECT (SELECT quote(max(w.s/2) OVER ()) || '/' || quote(min(w.s/2) OVER (ORDER BY k)) || '/' || quote(w.s/2) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `0.5/0.5/0.5 1.0/1.0/1.0 1.5/1.5/1.5 NULL/NULL/NULL 1.25/1.25/1.25 2.0/2.0/2.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.t) OVER (ORDER BY k)) || '/' || quote(max(w.t) OVER ()) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s, b t FROM g) w`, `1/1/1.0 2/2/2.0 3/3/3.0 NULL/NULL/NULL 2.5/2.5/2.5 4/4/4.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM g g0 JOIN (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w USING (k)`, `1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4`},
		{`SELECT (SELECT quote(max(w.s) OVER (PARTITION BY w.s)) || '/' || quote(first_value(w.s) OVER (ORDER BY w.s, k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4`},
		{`WITH w AS (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM w`, `1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4`},
		{`SELECT quote(max(s) OVER ()), quote(min(s) OVER (ORDER BY k)), quote(s) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `4.0|1|1.0 4.0|1|2.0 4.0|1|3.0 4.0|1|NULL 4.0|1|2.5 4.0|1|4.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) || '/' || quote(w.s) FROM g LIMIT 1) FROM g g0 LEFT JOIN (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w USING (k)`, `1.0/1/1.0 2.0/2/2.0 3.0/3/3.0 NULL/NULL/NULL 2.5/2.5/2.5 4.0/4/4.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) || '/' || quote(w.s) FROM g LIMIT 1) FROM g g0 LEFT JOIN (SELECT k, b s FROM g) w USING (k)`, `1.0/1/1.0 2.0/2/2.0 3.0/3/3.0 NULL/NULL/NULL 2.5/2.5/2.5 4.0/4/4.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) || '/' || quote(w.s) FROM g LIMIT 1) FROM g g0 LEFT JOIN (SELECT DISTINCT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w USING (k)`, `1.0/1.0/1.0 2.0/2.0/2.0 3.0/3.0/3.0 NULL/NULL/NULL 2.5/2.5/2.5 4.0/4.0/4.0`},
		{`SELECT k, t, b FROM gc UNION SELECT k, t, b FROM gc`, `1|a|1.0 2|B|2.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, y, x z FROM v ORDER BY k+10)`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10))`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g) ORDER BY k+10)`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g LIMIT 10) w`, `1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1), count(*) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `1/1|6`},
		{`SELECT * FROM gc UNION SELECT * FROM gc`, `1|a|1.0 2|B|2.0`},
		{`SELECT (SELECT quote(max(v.y/2) OVER ()) || '/' || quote(min(v.y) OVER (ORDER BY k)) || '/' || quote(max(v.x) OVER ()) FROM g LIMIT 1) FROM v GROUP BY k`, `0.5/1/1 1.0/2/2 1.5/3/3 0/0/NULL 1.25/2.5/2.5 2.0/4/4`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM v2 ORDER BY k DESC)`, `NULL|NULL 2.0|4 1.25|2.5 0|NULL 1.5|3 1.0|2`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10 LIMIT 4))`, `NULL|NULL 0.5|1 1.0|2 1.5|3`},
		{`SELECT quote(y), quote(z), quote(y/2), quote(lag(y/2) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10))`, `1|1.0|0|NULL 2|2.0|1|0.5 3|3.0|1|1.0 0|NULL|0|1.5 2.5|2.5|1.25|0 4|4.0|2|1.25`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY k)), quote(lag(z) OVER (ORDER BY k)) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g) ORDER BY k+10)`, `NULL|NULL 0|1.0 1|2.0 1|3.0 0|NULL 1.25|2.5`},
		{`WITH c(kk, yy, zz) AS (SELECT k, coalesce(b,0), b FROM g ORDER BY k+10) SELECT quote(max(yy/2) OVER ()), quote(min(yy) OVER (ORDER BY kk)), quote(max(zz) OVER ()) FROM c`, `2|1|4.0 2|1|4.0 2|1|4.0 2|0|4.0 2|0|4.0 2|0|4.0`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER (ORDER BY k)), quote(lag(z) OVER (ORDER BY k)) FROM c`, `NULL|NULL 0|1.0 1|2.0 1|3.0 0|NULL 1.25|2.5`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()), (SELECT count(*) FROM c) FROM c`, `NULL|NULL|6 0.5|1|6 1.0|2|6 1.5|3|6 0|NULL|6 1.25|2.5|6`},
		{`SELECT (SELECT quote(max(w.y/2) OVER ()) || '/' || quote(min(w.y) OVER (ORDER BY k)) || '/' || quote(max(w.z) OVER ()) FROM g LIMIT 1) FROM (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 3) w`, `0.5/1/1.0 1.0/2/2.0 1.5/3/3.0`},
		{`SELECT * FROM (SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g LIMIT 10) w)`, `1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4`},
		{`SELECT (SELECT quote(max(v.y/2) OVER ()) || '/' || quote(min(v.y) OVER (ORDER BY k)) || '/' || quote(max(v.x) OVER ()) FROM g LIMIT 1), count(*) FROM v`, `0.5/1/1|6`},
		{`SELECT (SELECT quote(max(g.b) OVER ()) || '/' || quote(min(g.b) OVER (ORDER BY k)) || '/' || quote(max(coalesce(g.b,0)/2) OVER ()) FROM g g2 LIMIT 1) FROM g GROUP BY k`, `1/1/0.5 2/2/1.0 3/3/1.5 NULL/NULL/0 2.5/2.5/1.25 4/4/2.0`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) || '/' || quote(w.s) FROM g LIMIT 1), max(k) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `4/4/4.0|6`},
		{`SELECT * FROM gn UNION SELECT * FROM gn`, `1|a|x |1.0 2|B|x|2.0 3|b|y|3.0`},
		{`SELECT * FROM gn INTERSECT SELECT * FROM gn`, `1|a|x |1.0 2|B|x|2.0 3|b|y|3.0`},
		{`SELECT * FROM gn UNION SELECT k+10, t, u, b FROM gn`, `1|a|x |1.0 2|B|x|2.0 3|b|y|3.0 11|a|x |1 12|B|x|2 13|b|y|3`},
		{`SELECT u, * FROM gn UNION SELECT t, * FROM gn`, `B|2|B|x|2 a|1|a|x |1 b|3|b|y|3 x |1|a|x |1 x|2|B|x|2 y|3|b|y|3`},
		{`SELECT * FROM gn UNION ALL SELECT * FROM gn ORDER BY 3, 2 DESC, 1`, `2|B|x|2 2|B|x|2 1|a|x |1 1|a|x |1 3|b|y|3 3|b|y|3`},
		{`SELECT quote(b), quote(b/2), t FROM (SELECT * FROM gn UNION SELECT * FROM gn ORDER BY 2, 1)`, `1.0|0.5|a 2.0|1.0|B 3.0|1.5|b`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c LEFT JOIN t ON t.a = c.k`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		// The ORDER BY moves onto the window sub-select, which sorts the join by
		// it (windowMovedOrder): no two rows tie.
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, y, z FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) q JOIN t ON t.a = q.k)`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c JOIN t ON t.a = c.k`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL`},
		{`SELECT (SELECT quote(max(g.b) OVER ()) || '/' || quote(min(coalesce(g.b,0)/2) OVER (ORDER BY g.b, k)) FROM g g2 LIMIT 1) FROM g GROUP BY k`, `1/0.5 2/1.0 3/1.5 NULL/0 2.5/1.25 4/2.0`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z, (SELECT 1) o FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT * FROM gc a JOIN gn b USING (k) UNION SELECT * FROM gc a JOIN gn b USING (k)`, `1|a|1.0|a|x |1.0 2|B|2.0|B|x|2.0`},
		{`SELECT * FROM gn JOIN gc USING (k) UNION ALL SELECT * FROM gn JOIN gc USING (k) ORDER BY 2 DESC, 1`, `2|B|x|2|B|2 2|B|x|2|B|2 1|a|x |1|a|1 1|a|x |1|a|1`},
		{`WITH c AS (SELECT k, y, x z FROM v ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1), count(*) FROM (SELECT DISTINCT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g) w`, `1.0/1.0|6`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1), count(*) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g LIMIT 10) w`, `1.0/1.0|6`},
		{`SELECT * FROM gn UNION SELECT * FROM gn ORDER BY t COLLATE BINARY`, `2|B|x|2.0 1|a|x |1.0 3|b|y|3.0`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()), quote(lag(y) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k DESC)))`, `NULL|NULL|NULL 2.0|4|4 1.25|2.5|2.5 0|NULL|0 1.5|3|3 1.0|2|2`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT DISTINCT k, coalesce(b,0) y, b z FROM g) ORDER BY k+10)`, `NULL|NULL 0.5|1.0 1.0|2.0 1.5|3.0 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY k)), quote(lag(z) OVER (ORDER BY k)) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10))`, `NULL|NULL 0|1.0 1|2.0 1|3.0 0|NULL 1.25|2.5`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 5) LIMIT 4)`, `NULL|NULL 0.5|1.0 1.0|2.0 1.5|3.0`},
		// Restriction (15) keeps a subquery's LIMIT in an arm of a compound
		// the parser read (SF_Compound): the arm reads the subquery's
		// registers, a REAL column as a REAL.
		{`SELECT 'x' UNION ALL SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g LIMIT 10) w`, `x 1.0/1.0 2.0/2.0 3.0/3.0 NULL/NULL 2.5/2.5 4.0/4.0`},
		{`SELECT 'x', 0.5 UNION ALL SELECT x, y FROM (SELECT * FROM v LIMIT 3) ORDER BY 2`, `x|0.5 1.0|1 2.0|2 3.0|3`},
	}
	// What C reads there is not followed, so a row holding a MEM_IntReal
	// declines:
	//   - a subquery under a keyless window whose ORDER BY or LIMIT and its
	//     own FROM clause's cannot both move onto the window sub-select, or
	//     whose ORDER BY from below is not the one its own sorter took;
	//   - an enclosing subquery's LIMIT in the setup arm of a recursive CTE,
	//     which restriction (15) keeps where it is;
	//   - a "*" arm under a collating sequence over a subquery, or a view in
	//     a join.
	declines := []string{
		`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k DESC LIMIT 4) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()), quote(lag(y) OVER ()) FROM c`,
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) ORDER BY k DESC)`,
		`WITH RECURSIVE r(x, n) AS (SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1), 1 FROM (SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) s FROM g LIMIT 10) w UNION ALL SELECT x, n+1 FROM r WHERE n < 1) SELECT x FROM r`,
		`SELECT * FROM (SELECT * FROM gn) UNION SELECT * FROM gn`,
		`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT * FROM (SELECT * FROM (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k DESC) ORDER BY k+10))`,
		`SELECT * FROM v JOIN gc USING (k) UNION SELECT * FROM v JOIN gc USING (k)`,
	}
	saved := vmJITEnabled
	defer func() { vmJITEnabled = saved }()
	for _, jit := range []bool{true, false} {
		vmJITEnabled = jit
		for how, run := range query {
			for _, tc := range answers {
				rows, err := run(tc.q)
				if err != nil {
					t.Errorf("jit=%v %s %s: %v", jit, how, tc.q, err)
					continue
				}
				if got := renderShell(rows); got != tc.want {
					t.Errorf("jit=%v %s %s:\n got  %s\n want %s", jit, how, tc.q, got, tc.want)
				}
			}
			for _, q := range declines {
				if rows, err := run(q); !errors.Is(err, errVDBEUnsupported) {
					t.Errorf("jit=%v %s %s: got %v, %v; want a decline", jit, how, q, renderShell(rows), err)
				}
			}
		}
	}
}
