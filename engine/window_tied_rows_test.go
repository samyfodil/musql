package engine

import "testing"

// TestWindowTiedRows holds window queries whose rows tie to C's answers,
// measured against C SQLite 3.53.2 (#542).
//
// A: no index. A join in a subquery is flattened into the window query
// (windowFlattenJoin) and run by C's plan of the sub-select the window makes
// of its FROM clause (windowFollowJoinPlan), an automatic index ordering a
// probe's rows by the columns the statement names. The levels are C's window
// classes (windowBatchLevels): two windows of the same keys whose frames
// differ in an offset are two, and an ORDER BY term standing for a window's
// result column computes it a second time one sub-select down.
//
// B: the same tables with indexes. One table is scanned through the index
// C's plan of the sub-select walks (windowFollowScanPlan), a subquery of it
// taken into the statement first (windowFlattenScan). A LIMIT under a window
// with no keys counts the rows of that scan.
//
// C: a REAL generated column. A UNION ALL subquery is flattened under a
// window with keys, all but an integer one, and the window reads the column's
// integer value as the arms hold it.
//
// N: the same keys under frames of different offsets, another window between.
//
// J: a window with no keys over a subquery joining tables under an ORDER BY,
// whose join arrives as C's plan of it delivers (windowJoinBodyPlanned), and
// over a LEFT JOIN whose right operand has one row for each row of the left
// (windowItemPinned) or one column (windowItemOneColumn).
//
// O: tied rows of those joins, and the ORDER BY C's flattener moves from a
// subquery beside another item onto the window's sub-select, which sorts the
// whole join (windowMovedOrder). A term that is a column the item does not
// hand out is read past the item's own columns; a third item and a probe an
// automatic index may reorder decline.
//
// L: a subquery that is the right operand of a LEFT JOIN, which C flattens
// into the window's sub-select, so the innermost window reads a REAL
// generated column's integer value as the expression made it. Under a
// window with keys a subquery with an ORDER BY is not flattened
// (restriction (11)), nor is one with a LIMIT beside another item, and the
// column is read back from a table as a REAL.
func TestWindowTiedRows(t *testing.T) {
	t.Run("A", func(t *testing.T) {
		intRealAnswers(t, []string{
			`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
			`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
			`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
			`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		}, []intRealCase{
			{`SELECT k, z, q, row_number() OVER (ORDER BY q DESC) AS c2 FROM (SELECT t.id k, t.a w, u.a v, t.c s, t.b z, u.id q FROM t JOIN u ON u.a=t.a)`, `2|2|4|1 5|2|4|2 8|2|4|3 3|6|4|4 9|7|4|5 4|9|4|6 7|9|4|7 1|3|3|8 13|9|3|9 10|1|2|10 14|2|2|11 11|5|2|12 12|9|2|13 2|2|1|14 5|2|1|15 8|2|1|16 3|6|1|17 9|7|1|18 4|9|1|19 7|9|1|20`},
			{`SELECT t.id, t.b, u.id, row_number() OVER (ORDER BY u.id DESC) AS c2 FROM t JOIN u ON u.a=t.a`, `2|2|4|1 5|2|4|2 8|2|4|3 3|6|4|4 9|7|4|5 4|9|4|6 7|9|4|7 1|3|3|8 13|9|3|9 10|1|2|10 14|2|2|11 11|5|2|12 12|9|2|13 2|2|1|14 5|2|1|15 8|2|1|16 3|6|1|17 9|7|1|18 4|9|1|19 7|9|1|20`},
			{`SELECT k, z, q, row_number() OVER () AS c2 FROM (SELECT t.id k, t.a w, u.a v, t.c s, t.b z, u.id q FROM t JOIN u ON u.a=t.a)`, `1|3|3|1 2|2|1|2 2|2|4|3 3|6|1|4 3|6|4|5 4|9|1|6 4|9|4|7 5|2|1|8 5|2|4|9 7|9|1|10 7|9|4|11 8|2|1|12 8|2|4|13 9|7|1|14 9|7|4|15 10|1|2|16 11|5|2|17 12|9|2|18 13|9|3|19 14|2|2|20`},
			{`SELECT k, s, q, row_number() OVER (ORDER BY q DESC) AS c2 FROM (SELECT t.id k, t.a w, u.a v, t.c s, t.b z, u.id q FROM t JOIN u ON u.a=t.a)`, `2|X|4|1 3|X|4|2 5|w|4|3 7|w|4|4 9|x|4|5 4|y|4|6 8|y|4|7 13||3|8 1|w|3|9 10|X|2|10 14|X|2|11 11|w|2|12 12|x|2|13 2|X|1|14 3|X|1|15 5|w|1|16 7|w|1|17 9|x|1|18 4|y|1|19 8|y|1|20`},
			{`SELECT k, q, lead(k) OVER (), row_number() OVER (ORDER BY q) FROM (SELECT t.id k, t.b z, u.id q FROM u JOIN t ON u.a=t.a) ORDER BY k`, `1|3|13|12 2|1|3|1 2|4|3|14 3|1|4|2 3|4|4|15 4|1|5|3 4|4|5|16 5|1|7|4 5|4|7|17 7|1|8|5 7|4|8|18 8|1|9|6 8|4|9|19 9|1|10|7 9|4||20 10|2|11|8 11|2|12|9 12|2|14|10 13|3|2|13 14|2|1|11`},
			{`SELECT k, q, row_number() OVER (ORDER BY q DESC) FROM (SELECT t.id k, u.id q FROM t JOIN u ON u.a=t.a LIMIT 9)`, `2|4|1 3|4|2 4|4|3 5|4|4 7|4|5 8|4|6 9|4|7 1|3|8 13|3|9`},
			{`SELECT a AS c0, group_concat(id) OVER (ORDER BY a ROWS 2 PRECEDING) AS c1, b AS c2, last_value(a) OVER (ORDER BY b DESC ROWS 1 PRECEDING) AS c3 FROM t ORDER BY c1 DESC`, `2|9,10,11|5|2 2|8,9,10|1|2 1|7,8,9|7|1 1|5,7,8|2|1 1|4,5,7|9|1 1|3,4,5|2|1 1|2,3,4|9|1 1|2,3|6|1 1|2|2|1 3|14,1,13|9|3 3|12,14,1|3|3 2|11,12,14|2|2 2|10,11,12|9|2 4|1,13,6|2|4`},
			{`SELECT a, group_concat(id) OVER (ORDER BY a ROWS 2 PRECEDING) AS c1, last_value(a) OVER (ORDER BY b DESC ROWS 1 PRECEDING) FROM t`, `1|4|1 1|4,7|1 1|4,7,9|1 1|7,9,3|1 1|9,3,2|1 1|3,2,5|1 1|2,5,8|1 2|5,8,12|2 2|8,12,11|2 2|12,11,14|2 2|11,14,10|2 3|14,10,13|3 3|10,13,1|3 4|13,1,6|4`},
			{`SELECT id, sum(id) OVER (ORDER BY a ROWS 1 PRECEDING), sum(id) OVER (ORDER BY b), sum(id) OVER (ORDER BY a ROWS 2 PRECEDING) FROM t WHERE id<8`, `2|2|13|2 5|7|13|12 3|8|17|5 4|7|28|9 7|11|28|16 1|8|14|13 6|7|13|14`},
			{`SELECT k, row_number() OVER (), count(*) OVER () FROM (SELECT t.id k, u.id q FROM t JOIN u ON u.a=t.a LIMIT 5)`, `1|1|5 2|2|5 2|3|5 3|4|5 3|5|5`},
			{`SELECT k, row_number() OVER w1 FROM (SELECT t.id k, u.id q FROM t JOIN u ON u.a=t.a) WINDOW w1 AS (ORDER BY q DESC)`, `2|1 3|2 4|3 5|4 7|5 8|6 9|7 1|8 13|9 10|10 11|11 12|12 14|13 2|14 3|15 4|16 5|17 7|18 8|19 9|20`},
		}, []string{
			`SELECT DISTINCT a, group_concat(id) OVER (ORDER BY a ROWS 2 PRECEDING) AS c1, last_value(a) OVER (ORDER BY b DESC ROWS 1 PRECEDING) FROM t ORDER BY c1 DESC`,
		})
	})
	t.Run("B", func(t *testing.T) {
		intRealAnswers(t, []string{
			`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
			`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
			`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
			`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
			`CREATE INDEX ta ON t(a)`,
			`CREATE INDEX tcb ON t(c,b)`,
			`CREATE INDEX ub ON u(a)`,
		}, []intRealCase{
			{`SELECT b AS c1, c AS c2, row_number() OVER () AS c3 FROM t`, `9||1 1|X|2 2|X|3 2|X|4 6|X|5 2|w|6 3|w|7 5|w|8 9|w|9 7|x|10 9|x|11 2|y|12 2|y|13 9|y|14`},
			{`SELECT a, id, row_number() OVER () FROM t`, `1|2|1 1|3|2 1|4|3 1|5|4 1|7|5 1|8|6 1|9|7 2|10|8 2|11|9 2|12|10 2|14|11 3|1|12 3|13|13 4|6|14`},
			{`SELECT a, row_number() OVER (ORDER BY a) FROM t`, `1|1 1|2 1|3 1|4 1|5 1|6 1|7 2|8 2|9 2|10 2|11 3|12 3|13 4|14`},
			{`SELECT w, row_number() OVER (ORDER BY w) FROM (SELECT id k, a w, b v, c s, b*2 z, a q FROM t LIMIT 2)`, `1|1 1|2`},
			{`SELECT k, z, q, row_number() OVER (ORDER BY q DESC) AS c2 FROM (SELECT t.id k, t.a w, u.a v, t.c s, t.b z, u.id q FROM t JOIN u ON u.a=t.a)`, `2|2|4|1 3|6|4|2 4|9|4|3 5|2|4|4 7|9|4|5 8|2|4|6 9|7|4|7 1|3|3|8 13|9|3|9 10|1|2|10 11|5|2|11 12|9|2|12 14|2|2|13 2|2|1|14 3|6|1|15 4|9|1|16 5|2|1|17 7|9|1|18 8|2|1|19 9|7|1|20`},
			{`SELECT u.id, t.a, row_number() OVER (ORDER BY t.c DESC), first_value(u.id) OVER () FROM u JOIN t ON u.a=t.a`, `1|1|1|3 4|1|2|3 1|1|3|3 4|1|4|3 1|1|5|3 4|1|6|3 2|2|7|3 3|3|8|3 1|1|9|3 4|1|10|3 1|1|11|3 4|1|12|3 2|2|13|3 1|1|14|3 4|1|15|3 1|1|16|3 4|1|17|3 2|2|18|3 2|2|19|3 3|3|20|3`},
			{`SELECT c, b, count(*) OVER (PARTITION BY c ROWS 1 PRECEDING), sum(b) OVER () FROM t`, `|9|1|68 X|1|1|68 X|2|2|68 X|2|2|68 X|6|2|68 w|2|1|68 w|3|2|68 w|5|2|68 w|9|2|68 x|7|1|68 x|9|2|68 y|2|1|68 y|2|2|68 y|9|2|68`},
			{`SELECT rank() OVER () AS c0, v AS c1, s AS c2, count(*) OVER () AS c3 FROM (SELECT id k, a w, b v, c s, b*2 z, a q FROM t LIMIT 2)`, `1|9||2 1|1|X|2`},
			{`SELECT v, s, row_number() OVER () FROM (SELECT id k, a w, b v, c s, b*2 z, a q FROM t LIMIT 3)`, `9||1 1|X|2 2|X|3`},
			{`SELECT k, row_number() OVER (ORDER BY v), row_number() OVER (ORDER BY v ROWS 1 PRECEDING) FROM (SELECT id k, b v FROM t)`, `10|1|1 2|2|2 14|3|3 5|4|4 6|5|5 8|6|6 1|7|7 11|8|8 3|9|9 9|10|10 13|11|11 7|12|12 12|13|13 4|14|14`},
			{`SELECT k, row_number() OVER () FROM (SELECT * FROM (SELECT id k, b v FROM t LIMIT 3))`, `2|1 3|2 4|3`},
		}, nil)
	})
	t.Run("C", func(t *testing.T) {
		intRealAnswers(t, []string{
			`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT, r REAL GENERATED ALWAYS AS (a) VIRTUAL)`,
			`INSERT INTO t(id,a,b,c) VALUES (1,3,2,'x'),(2,3,7,'w'),(3,NULL,6,'y'),(4,2,5,'w'),(5,1,4,'X'),(6,5,1,'x'),(7,1,8,'w'),(8,1,9,NULL),(9,4,6,'x'),(10,2,1,'X'),(11,3,3,'X'),(12,2,6,'X'),(13,3,5,NULL),(14,3,2,'w')`,
			`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
			`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
			`CREATE INDEX ta ON t(a)`,
			`CREATE INDEX tcb ON t(c,b)`,
			`CREATE INDEX ub ON u(a)`,
			`CREATE INDEX tr ON t(r)`,
		}, []intRealCase{
			{`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`, `1| 1|3 2|3 2|3`},
			{`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t)`, `1| 1|3 2|3 2|3 3|3 3| 4| 4|2 5|2 5|1 6|1 6|5 7|5 7|1 8|1 8|1 9|1 9|4 10|4 10|2 11|2 11|3 12|3 12|2 13|2 13|3 14|3 14|3`},
			{`SELECT k, q, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`, `1|3.0| 1|3.0|3 2|3.0|3 2|3.0|3`},
			{`SELECT k, q, max(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`, `1|3.0|3 1|3.0|3 2|3.0|3 2|3.0|3`},
			{`SELECT k, q, max(q) OVER (ORDER BY q) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`, `1|3.0|3 2|3.0|3 1|3.0|3 2|3.0|3`},
			{`SELECT k, q, max(q) OVER (PARTITION BY q) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`, `1|3.0|3 2|3.0|3 1|3.0|3 2|3.0|3`},
			{`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, a q FROM t) WHERE k<3`, `1| 1|3.0 2|3.0 2|3.0`},
			{`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION SELECT id k, r q FROM t) WHERE k<3`, `1| 2|3.0`},
			{`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t WHERE id<3)`, `1| 2|3`},
			{`SELECT k, lag(q) OVER (ORDER BY k), max(q) OVER () FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`, `1||3 1|3.0|3 2|3.0|3 2|3.0|3`},
			{`SELECT k, lag(q) OVER (ORDER BY k+1) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`, `1| 1|3 2|3 2|3`},
			{`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t LIMIT 5)`, `1| 1|3 2|3 2|3 3|3`},
			{`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) ORDER BY k`, `1| 1|3 2|3 2|3 3|3 3| 4| 4|2 5|2 5|1 6|1 6|5 7|5 7|1 8|1 8|1 9|1 9|4 10|4 10|2 11|2 11|3 12|3 12|2 13|2 13|3 14|3 14|3`},
			{`SELECT k, lag(q) OVER (ORDER BY k) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) ORDER BY 2`, `1| 3| 4| 5|1 6|1 7|1 8|1 8|1 9|1 4|2 5|2 10|2 11|2 12|2 13|2 1|3 2|3 2|3 3|3 11|3 12|3 13|3 14|3 14|3 9|4 10|4 6|5 7|5`},
		}, []string{
			`SELECT k, lag(q) OVER () FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`,
			`SELECT k, lag(q) OVER (ORDER BY 1) FROM (SELECT id k, r q FROM t UNION ALL SELECT id k, r q FROM t) WHERE k<3`,
		})
	})
	t.Run("N", func(t *testing.T) {
		intRealAnswers(t, []string{
			`CREATE TABLE n(id INTEGER PRIMARY KEY, a INT, b INT)`,
			`INSERT INTO n VALUES (1,3,9),(2,1,8),(3,3,1),(4,2,7),(5,1,2),(6,2,3),(7,5,4)`,
		}, []intRealCase{
			{`SELECT id, sum(id) OVER (ORDER BY a ROWS 1 PRECEDING), sum(id) OVER (ORDER BY b), sum(id) OVER (ORDER BY a ROWS 2 PRECEDING) FROM n WHERE id<5`, `2|2|9|2 4|6|7|6 3|7|3|8 1|4|10|7`},
			{`SELECT id, sum(id) OVER (ORDER BY a ROWS 1 PRECEDING), sum(id) OVER (ORDER BY b), sum(id) OVER (ORDER BY a ROWS 2 PRECEDING) FROM n`, `5|5|8|7 2|7|27|2 6|8|14|15 4|10|25|11 3|7|3|10 1|4|28|11 7|8|21|11`},
			{`SELECT id, sum(id) OVER (ORDER BY a ROWS 2 PRECEDING), sum(id) OVER (ORDER BY b), sum(id) OVER (ORDER BY a ROWS 1 PRECEDING) FROM n`, `5|5|8|7 2|7|27|2 6|13|14|10 4|12|25|9 3|13|3|4 1|8|28|7 7|11|21|10`},
			{`SELECT id, sum(id) OVER (ORDER BY a ROWS 1 PRECEDING), sum(id) OVER (ORDER BY a ROWS 2 PRECEDING) FROM n`, `2|2|2 5|7|7 4|9|11 6|10|15 1|7|11 3|4|10 7|10|11`},
			{`SELECT id, group_concat(id) OVER (ORDER BY a ROWS 1+1 PRECEDING), count(*) OVER (ORDER BY b), group_concat(id) OVER (ORDER BY a ROWS 2 PRECEDING) FROM n`, `5|5|2|2,5 2|5,2|6|2 6|5,2,6|3|5,4,6 4|2,6,4|5|2,5,4 3|6,4,3|1|6,1,3 1|4,3,1|7|4,6,1 7|3,1,7|4|1,3,7`},
		}, []string{})
	})
	t.Run("J", func(t *testing.T) {
		intRealAnswers(t, []string{
			`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
			`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
			`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
			`CREATE TABLE s(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) STORED, p INT)`,
			`INSERT INTO s(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
			`CREATE TABLE t(a)`,
			`INSERT INTO t VALUES (1),(2),(3)`,
		}, []intRealCase{
			{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT v.k, y, x z FROM v JOIN t ON t.a = v.k ORDER BY v.k+10)`, `NULL|NULL 0.5|1 1.0|2`},
			{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT v.k, y, x z FROM t JOIN v ON t.a = v.k ORDER BY v.k+10)`, `NULL|NULL 0.5|1 1.0|2`},
			{`WITH c AS (SELECT g.k, coalesce(b,0) y, b z FROM g JOIN t ON t.a = g.k ORDER BY g.k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c`, `NULL|NULL 0.5|1 1.0|2`},
			{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT v.k, y, x z FROM t JOIN v ON t.a = v.k ORDER BY v.k DESC)`, `NULL|NULL 1.5|3 1.0|2`},
			{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT v.k, y, x z FROM t LEFT JOIN v ON t.a = v.k+1 ORDER BY v.k DESC)`, `NULL|NULL 1.0|2 0.5|1`},
			{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM (SELECT g.k, coalesce(g.b,0) y, s.b z FROM g JOIN (SELECT * FROM s) s USING (k) ORDER BY g.k DESC)`, `NULL|NULL 2.0|4.0 1.25|2.5 0|NULL 1.5|3.0 1.0|2.0`},
			{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM (g JOIN t ON t.a = g.k) ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c`, `NULL|NULL 0.5|1 1.0|2`},
			{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM t LEFT JOIN c ON t.a = c.k`, `NULL|NULL 0.5|1 1.0|2`},
			{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(c.y/2) OVER ()), quote(lag(d.z) OVER ()) FROM c LEFT JOIN c d ON c.k = d.k`, `NULL|NULL 0.5|1.0 1.0|2.0 1.5|3.0 0|NULL 1.25|2.5`},
			{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM c LEFT JOIN (SELECT a FROM t) q ON q.a = c.k`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|NULL 1.25|2.5`},
			{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()) FROM t LEFT JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k+10) c ON t.a = c.k`, `NULL|NULL 0.5|1 1.0|2`},
		}, []string{})
	})
	t.Run("O", func(t *testing.T) {
		intRealAnswers(t, []string{
			`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
			`INSERT INTO g(k,a,p) VALUES (1,1,2),(2,2,1),(3,3,2),(4,NULL,1),(5,2.5,2),(6,4,3),(9223372036854775800,7,3),(9223372036854775801,8,1),(9223372036854775805,9,2)`,
			`CREATE TABLE t(a)`,
			`INSERT INTO t VALUES (2),(1),(3),(2),(1),(NULL),(9),(9223372036854775805),(9223372036854775800),(2.0),('2'),(9223372036854775801),(9223372036854775800)`,
			`CREATE TABLE u(a, w)`,
			`INSERT INTO u VALUES (1,'z'),(2,'y'),(1,'a'),(2,'b'),(3,'c'),(1,'m'),(2.0,'a'),(NULL,'q'),(1.0,'b')`,
			`CREATE TABLE h(k INTEGER PRIMARY KEY, a, p)`,
			`INSERT INTO h VALUES (1,'x',2),(2,'w',1),(3,'v',2),(4,'u',1),(5,'t',2)`,
			`CREATE VIEW vo AS SELECT k, a, p FROM g ORDER BY p DESC`,
			`CREATE TABLE n(k INTEGER PRIMARY KEY, s TEXT COLLATE NOCASE, p)`,
			`INSERT INTO n VALUES (1,'b',1),(2,'A',2),(3,'a',1),(4,'B',2),(5,NULL,1)`,
		}, []intRealCase{
			{`SELECT r, lag(r) OVER () FROM (SELECT g.k, t.rowid r, g.p FROM g JOIN t ON t.a = g.k ORDER BY g.p)`, `1| 4|1 10|4 11|10 12|11 2|12 3|2 5|3 8|5 9|8 13|9`},
			{`SELECT r, lag(r) OVER () FROM (SELECT g.k, t.rowid r, g.p FROM t JOIN g ON t.a = g.k ORDER BY g.p DESC)`, `9| 13|9 2|13 3|2 5|3 8|5 1|8 4|1 10|4 11|10 12|11`},
			{`SELECT r, k, lag(r) OVER () FROM (SELECT g.k, t.rowid r FROM t LEFT JOIN g ON t.a = g.k ORDER BY g.p)`, `6|| 7||6 1|2|7 4|2|1 10|2|4 11|2|10 12|9223372036854775801|11 2|1|12 3|3|2 5|1|3 8|9223372036854775805|5 9|9223372036854775800|8 13|9223372036854775800|9`},
			{`SELECT r, k, lag(k) OVER () FROM (SELECT t.rowid r, a FROM t) t LEFT JOIN (SELECT k, a, p FROM g ORDER BY k DESC) c ON t.a = c.k`, `8|9223372036854775805| 12|9223372036854775801|9223372036854775805 9|9223372036854775800|9223372036854775801 13|9223372036854775800|9223372036854775800 3|3|9223372036854775800 1|2|3 4|2|2 10|2|2 11|2|2 2|1|2 5|1|1 6||1 7||`},
			{`SELECT r, k, lag(k) OVER () FROM (SELECT rowid r, a FROM t) t LEFT JOIN (SELECT k, a, p FROM g ORDER BY p) c ON t.a = c.k`, `6|| 7|| 1|2| 4|2|2 10|2|2 11|2|2 12|9223372036854775801|2 2|1|9223372036854775801 3|3|1 5|1|3 8|9223372036854775805|1 9|9223372036854775800|9223372036854775805 13|9223372036854775800|9223372036854775800`},
			{`SELECT r, k, lag(k) OVER () FROM (SELECT rowid r, a FROM t) t LEFT JOIN (SELECT k, a, p FROM g ORDER BY 3 DESC) c ON t.a = c.k`, `9|9223372036854775800| 13|9223372036854775800|9223372036854775800 2|1|9223372036854775800 3|3|1 5|1|3 8|9223372036854775805|1 1|2|9223372036854775805 4|2|2 10|2|2 11|2|2 12|9223372036854775801|2 6||9223372036854775801 7||`},
			{`SELECT r, k, lag(k) OVER () FROM (SELECT rowid r, a FROM t) t LEFT JOIN (SELECT k, p AS k2, a AS p FROM g ORDER BY p) c ON t.a = c.k`, `6|| 7|| 2|1| 5|1|1 1|2|1 4|2|2 10|2|2 11|2|2 3|3|2 9|9223372036854775800|3 13|9223372036854775800|9223372036854775800 12|9223372036854775801|9223372036854775800 8|9223372036854775805|9223372036854775801`},
			{`SELECT r, k, lag(k) OVER () FROM (SELECT rowid r, a FROM t) t LEFT JOIN (SELECT k, a, p FROM g ORDER BY abs(k-3), -p) c ON t.a = c.k`, `6|| 7|| 3|3| 1|2|3 4|2|2 10|2|2 11|2|2 2|1|2 5|1|1 9|9223372036854775800|1 13|9223372036854775800|9223372036854775800 12|9223372036854775801|9223372036854775800 8|9223372036854775805|9223372036854775801`},
			{`SELECT k, w, lag(w) OVER () FROM h c LEFT JOIN (SELECT w FROM u ORDER BY w) q ON q.w > 'b' AND c.k < 3`, `3|| 4|| 5|| 1|c| 2|c|c 1|m|c 2|m|m 1|q|m 2|q|q 1|y|q 2|y|y 1|z|y 2|z|z`},
			{`SELECT r, c.k, lag(c.k) OVER () FROM (SELECT k, a, p FROM g ORDER BY p DESC) c RIGHT JOIN (SELECT rowid r, a FROM t) t ON t.a = c.k`, `9|9223372036854775800| 13|9223372036854775800|9223372036854775800 2|1|9223372036854775800 5|1|1 3|3|1 8|9223372036854775805|3 1|2|9223372036854775805 4|2|2 10|2|2 11|2|2 12|9223372036854775801|2 6||9223372036854775801 7||`},
			{`WITH c AS (SELECT k, a, p FROM g ORDER BY p DESC) SELECT r, k, lag(k) OVER () FROM (SELECT rowid r, a FROM t) t LEFT JOIN c ON t.a = c.k`, `9|9223372036854775800| 13|9223372036854775800|9223372036854775800 2|1|9223372036854775800 3|3|1 5|1|3 8|9223372036854775805|1 1|2|9223372036854775805 4|2|2 10|2|2 11|2|2 12|9223372036854775801|2 6||9223372036854775801 7||`},
			{`SELECT r, k, lag(k) OVER () FROM (SELECT rowid r, a FROM t) t LEFT JOIN vo ON t.a = vo.k`, `9|9223372036854775800| 13|9223372036854775800|9223372036854775800 2|1|9223372036854775800 3|3|1 5|1|3 8|9223372036854775805|1 1|2|9223372036854775805 4|2|2 10|2|2 11|2|2 12|9223372036854775801|2 6||9223372036854775801 7||`},
			{`SELECT h.k, s, lag(s) OVER () FROM h LEFT JOIN (SELECT k, s FROM n ORDER BY s) c ON c.k = h.k`, `5|| 2|A| 3|a|A 1|b|a 4|B|b`},
			{`SELECT k, a, lag(k) OVER () FROM (SELECT k, p FROM g ORDER BY k DESC) c LEFT JOIN (SELECT a FROM t) q ON q.a = c.k`, `9223372036854775805|9223372036854775805| 9223372036854775801|9223372036854775801|9223372036854775805 9223372036854775800|9223372036854775800|9223372036854775801 9223372036854775800|9223372036854775800|9223372036854775800 6||9223372036854775800 5||6 4||5 3|3|4 2|2|3 2|2|2 2|2.0|2 2|2|2 1|1|2 1|1|1`},
			{`SELECT r, k, lag(k) OVER (), sum(r) OVER (ORDER BY r) FROM (SELECT rowid r, a FROM t) t LEFT JOIN (SELECT k, a, p FROM g ORDER BY p DESC) c ON t.a = c.k`, `1|2||1 2|1|2|3 3|3|1|6 4|2|3|10 5|1|2|15 6||1|21 7|||28 8|9223372036854775805||36 9|9223372036854775800|9223372036854775805|45 10|2|9223372036854775800|55 11|2|2|66 12|9223372036854775801|2|78 13|9223372036854775800|9223372036854775801|91`},
			{`SELECT k, w, lag(w) OVER () FROM h LEFT JOIN (SELECT a, w FROM u ORDER BY w DESC) q ON q.a = h.k`, `1|z| 2|y|z 1|m|y 3|c|m 1|b|c 2|b|b 1|a|b 2|a|a 4||a 5||`},
			{`SELECT r, k, lag(k) OVER () FROM (SELECT rowid r, a FROM t) t LEFT JOIN (SELECT k, a FROM g ORDER BY p) c ON t.a = c.k`,
				`6|| 7|| 1|2| 4|2|2 10|2|2 11|2|2 12|9223372036854775801|2 2|1|9223372036854775801 3|3|1 5|1|3 8|9223372036854775805|1 9|9223372036854775800|9223372036854775805 13|9223372036854775800|9223372036854775800`},
			{`SELECT r, k, lag(k) OVER () FROM (SELECT rowid r, a FROM t) t LEFT JOIN (SELECT k, a FROM g ORDER BY p DESC) c ON t.a = c.k`,
				`9|9223372036854775800| 13|9223372036854775800|9223372036854775800 2|1|9223372036854775800 3|3|1 5|1|3 8|9223372036854775805|1 1|2|9223372036854775805 4|2|2 10|2|2 11|2|2 12|9223372036854775801|2 6||9223372036854775801 7||`},
			{`SELECT h.k, c.k, lag(c.k) OVER () FROM h LEFT JOIN (SELECT k, p FROM n ORDER BY s) c ON c.p = h.p`,
				`2|5| 4|5|5 1|2|5 2|3|2 3|2|3 4|3|2 5|2|3 1|4|2 2|1|4 3|4|1 4|1|4 5|4|1`},
			{`SELECT h.k, c.k, lag(c.k) OVER () FROM h LEFT JOIN (SELECT k, p FROM n ORDER BY s COLLATE BINARY) c ON c.p = h.p`,
				`2|5| 4|5|5 1|2|5 3|2|2 5|2|2 1|4|2 3|4|4 5|4|4 2|3|4 4|3|3 2|1|3 4|1|1`},
		}, []string{
			`SELECT w, lag(w) OVER () FROM (SELECT g.k, u.w FROM g JOIN u ON u.a = g.k ORDER BY g.p)`,
			`SELECT r, c.k, lag(c.k) OVER () FROM (SELECT rowid r, a FROM t) t LEFT JOIN (SELECT k, a, p FROM g ORDER BY p DESC) c ON t.a = c.k LEFT JOIN h ON h.k = c.p`,
		})
	})
	t.Run("L", func(t *testing.T) {
		intRealAnswers(t, []string{
			`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
			`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
			`CREATE TABLE t(a INT)`,
			`INSERT INTO t VALUES (1),(2),(3),(4),(5)`,
		}, []intRealCase{
			{`SELECT quote(z), quote(lag(z) OVER ()) FROM t LEFT JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k) c ON t.a = c.k+0`, `1.0|NULL 2.0|1 3.0|2 NULL|3 2.5|NULL`},
			{`SELECT quote(z), quote(lag(z) OVER ()) FROM t LEFT JOIN (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k) c ON t.a = c.k`, `1.0|NULL 2.0|1 3.0|2 NULL|3 2.5|NULL`},
			{`SELECT quote(z), quote(lag(z) OVER ()) FROM t LEFT JOIN (SELECT k, b z FROM g) c ON t.a = c.k`, `1.0|NULL 2.0|1 3.0|2 NULL|3 2.5|NULL`},
			{`SELECT quote(z), quote(lag(z) OVER ()) FROM t LEFT JOIN (SELECT k, b z FROM g) c ON t.a = c.k+0`, `1.0|NULL 2.0|1 3.0|2 NULL|3 2.5|NULL`},
			{`SELECT quote(z), quote(lag(z) OVER ()) FROM t LEFT JOIN (SELECT k, b z FROM g ORDER BY k DESC) c ON t.a = c.k`, `2.5|NULL NULL|2.5 3.0|NULL 2.0|3 1.0|2`},
			{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g) SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()), quote(y/2) FROM t LEFT JOIN c ON t.a = c.k`, `NULL|NULL|0 0.5|1|1 1.0|2|1 1.5|3|0 0|NULL|1.25`},
			{`SELECT quote(lag(y/2) OVER ()), typeof(lag(z) OVER ()), typeof(max(z+0) OVER ()) FROM t LEFT JOIN (SELECT k, coalesce(b,0) y, b z FROM g) c ON t.a = c.k`, `NULL|null|real 0|real|real 1|real|real 1|real|real 0|null|real`},
			{`SELECT quote(z), quote(lag(z) OVER (ORDER BY t.a)) FROM t LEFT JOIN (SELECT k, b z FROM g) c ON t.a = c.k`, `1.0|NULL 2.0|1 3.0|2 NULL|3 2.5|NULL`},
			{`SELECT quote(z), quote(lag(z) OVER (ORDER BY t.a)) FROM t LEFT JOIN (SELECT k, b z FROM g ORDER BY k) c ON t.a = c.k`, `1.0|NULL 2.0|1.0 3.0|2.0 NULL|3.0 2.5|NULL`},
			{`SELECT quote(z), quote(lag(z) OVER ()) FROM t LEFT JOIN (SELECT k, b z FROM g ORDER BY k LIMIT 4) c ON t.a = c.k+0`, `1.0|NULL 2.0|1.0 3.0|2.0 NULL|3.0 NULL|NULL`},
			{`SELECT quote(lag(max(y,z)) OVER (ORDER BY c.k)), quote(lag(min(y,z)) OVER (ORDER BY c.k)) FROM t LEFT JOIN (SELECT k, b z, b+0 y FROM g) c ON t.a = c.k`, `NULL|NULL 1.0|1 2.0|2 3.0|3 NULL|NULL`},
		}, []string{})
	})
}
