package engine

import "testing"

// TestWindowTiedRowsKnownOrder holds window queries over tied rows whose
// order is known, or is read by nothing, measured against C SQLite 3.53.2
// (#542).
//
// R: a recursive CTE is never flattened, and its rows come as its queue
// made them: the reference to itself in its own arm is no join below the
// window (windowJoinBelow).
//
// G: the groups of a GROUP BY that no index delivers are sorted by its terms
// in C as here (windowGroupsArriveAsC), so the statement's LIMIT shows C's
// rows of a tie. Where the innermost window's keys are as many as the GROUP
// BY's terms, C sorts a term by the direction of the key at its position
// (windowGroupSortDesc), and so do the groups here (#553).
//
// D: the same over more shapes: several windows, of which the innermost
// gives the directions, with HAVING and LIMIT, over an index that could
// deliver the grouping and over a rowid the scan delivers it by.
//
// P: a window query in a FROM clause of which the enclosing query reads only
// row_number() columns gives it the same rows whichever order the tie has
// (windowReadByPosition).
//
// S: sqlite_stat1 changes nothing of it. The answers are those of a C SQLite
// built without SQLITE_ENABLE_STAT4, as the compat harness's is: it walks the
// covering index where a STAT4 build prices the table scan lower.
func TestWindowTiedRowsKnownOrder(t *testing.T) {
	t.Run("R", func(t *testing.T) {
		intRealAnswers(t, []string{
			`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT)`,
			`INSERT INTO t VALUES (1,3),(2,1),(3,1)`,
		}, []intRealCase{
			{`WITH c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c WHERE x<10) SELECT x, sum(x) OVER () FROM c LIMIT 3`, `1|55 2|55 3|55`},
			{`WITH c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c WHERE x<10) SELECT x, count(*) OVER () FROM c LIMIT 3`, `1|10 2|10 3|10`},
			{`WITH c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c WHERE x<10) SELECT 1 + sum(x) OVER () FROM c LIMIT 3`, `56 56 56`},
			{`WITH c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c WHERE x<10) SELECT x, row_number() OVER () FROM c LIMIT 3`, `1|1 2|2 3|3`},
			{`WITH c(x) AS (VALUES(5) UNION ALL SELECT x-1 FROM c WHERE x>0) SELECT x, row_number() OVER (), first_value(x) OVER (ORDER BY x%2) FROM c LIMIT 4 OFFSET 1`, `2|2|4 0|3|4 5|4|4 3|5|4`},
		}, nil)
	})
	t.Run("G", func(t *testing.T) {
		intRealAnswers(t, []string{
			`CREATE TABLE users (id INTEGER PRIMARY KEY, first_name TEXT, last_name TEXT, zipcode TEXT, age INTEGER)`,
			`CREATE INDEX age_idx ON users (age)`,
			`INSERT INTO users VALUES (1,'Ann','Lee','900',30),(2,'Bob','Lee','100',41),(3,'Ann','Roy','300',30),(4,'Cy','Roy','100',19),(5,'Bob','Kim','500',41),(6,'Dee','Kim','200',77),(7,'Ann','Lee','200',52),(8,'Eve','Lee','100',30),(9,'Cy','Kim','700',19),(10,'Dee','Roy','800',8),(11,'Fay','Lee','100',30),(12,'Gus','Roy','100',19),(13,'Ann','Kim','100',7),(14,'Bob','Roy','100',3)`,
			`CREATE TABLE g(a,b,x)`,
			`INSERT INTO g VALUES(1,1,5),(2,1,5),(3,2,5),(1,2,6),(2,3,7),(4,1,5),(3,1,2)`,
		}, []intRealCase{
			{`SELECT first_name, max(age) OVER (PARTITION BY last_name) FROM users GROUP BY first_name ORDER BY zipcode LIMIT 4`, `Bob|41 Eve|41 Fay|41 Cy|19`},
			{`SELECT first_name, count(*), max(age) OVER (PARTITION BY first_name) FROM users GROUP BY first_name, age ORDER BY first_name LIMIT 4`, `Ann|1|52 Ann|2|52 Ann|1|52 Bob|1|41`},
			{`SELECT first_name, count(*), max(age) OVER (PARTITION BY first_name) FROM users GROUP BY first_name, age HAVING count(*) > 1 ORDER BY first_name LIMIT 2`, `Ann|2|30 Bob|2|41`},
			{`SELECT a, b, count(*) OVER (PARTITION BY b) FROM g GROUP BY a, b LIMIT 3`, `1|1|4 2|1|4 3|1|4`},
			{`SELECT a, b, count(*) OVER () FROM g GROUP BY a, b LIMIT 3`, `1|1|7 1|2|7 2|1|7`},
			{`SELECT a, b, row_number() OVER (ORDER BY max(x)>0 DESC) FROM g GROUP BY a, b`, `1|1|1 1|2|2 2|1|3 2|3|4 3|1|5 3|2|6 4|1|7`},
			{`SELECT a, b, row_number() OVER (ORDER BY b, max(x)>0 DESC) FROM g GROUP BY a, b`, `1|1|1 2|1|2 3|1|3 4|1|4 1|2|5 3|2|6 2|3|7`},
			{`SELECT a, row_number() OVER (ORDER BY max(x)>0 DESC) FROM g GROUP BY a`, `4|1 3|2 2|3 1|4`},
			{`SELECT a, b, row_number() OVER (PARTITION BY 1 ORDER BY max(x)>0 DESC) FROM g GROUP BY a, b`, `1|2|1 1|1|2 2|3|3 2|1|4 3|2|5 3|1|6 4|1|7`},
			{`SELECT a, count(*) OVER (ORDER BY max(x)>0 DESC) FROM g GROUP BY a LIMIT 2`, `4|4 3|4`},
			{`SELECT a, b, count(*) OVER (PARTITION BY 1 ORDER BY max(x)>0 DESC) FROM g GROUP BY a, b LIMIT 3`, `1|2|7 1|1|7 2|3|7`},
		}, nil)
	})
	t.Run("D", func(t *testing.T) {
		intRealAnswers(t, []string{
			`CREATE TABLE g(a,b,x)`,
			`INSERT INTO g VALUES(1,1,5),(2,1,5),(3,2,5),(1,2,6),(2,3,7),(4,1,5),(3,1,2),(5,NULL,1),(NULL,2,3),(4,3,-1),(2,1,9)`,
			`CREATE TABLE h(a,b,x)`,
			`CREATE INDEX ha ON h(a)`,
			`CREATE INDEX hab ON h(a,b)`,
			`INSERT INTO h SELECT * FROM g`,
			`CREATE TABLE k(a INTEGER PRIMARY KEY, b TEXT, x REAL)`,
			`INSERT INTO k VALUES(1,'p',5),(2,'q',5),(3,'p',2.5),(4,'r',5),(5,'q',1),(6,'p',7),(7,NULL,5)`,
		}, []intRealCase{
			{`SELECT a%2, b, sum(max(x)) OVER (PARTITION BY a%2 ORDER BY b IS NULL ASC), sum(max(x)) OVER (PARTITION BY 1 ORDER BY a%2) FROM h GROUP BY a%2, b LIMIT 3`, `|2|3|3 0|1|16|19 0|3|16|19`},
			{`SELECT a, b, dense_rank() OVER (ORDER BY b IS NULL DESC, a%2 ASC, min(x) DESC), min(count(*)) OVER (PARTITION BY 1), lead(b) OVER (ORDER BY 1 DESC, count(*)>5) FROM g GROUP BY a, b HAVING a IS NOT NULL`, `5||1|1|1 2|3|2|1|1 4|1|3|1|3 2|1|3|1|3 4|3|4|1|1 1|2|5|1| 3|2|6|1|1 1|1|6|1|2 3|1|7|1|2`},
			{`SELECT a, b, last_value(b) OVER (ORDER BY count(*)>5 DESC, count(*)>5 DESC, count(*) DESC), last_value(b) OVER (ORDER BY max(x)>0 DESC, b IS NULL DESC) FROM k GROUP BY a, b LIMIT 3 OFFSET 1`, `1|p|p|p 2|q|p|p 3|p|p|p`},
			{`SELECT a, b, last_value(b) OVER (ORDER BY count(*) DESC, count(*) DESC) FROM g GROUP BY a, b ORDER BY max(x) LIMIT 3 OFFSET 1`, `5||2 3|1|2 |2|2`},
			{`SELECT a, b, lead(b) OVER (ORDER BY sum(x)%2), last_value(b) OVER (PARTITION BY a ORDER BY max(x)>0 DESC) FROM g GROUP BY a, b HAVING max(x)>2 LIMIT 5`, `1|2|1|1 2|1|2|1 |2|1|2 1|1|3|1 2|3|2|1`},
			{`SELECT a, b, min(count(*)) OVER (PARTITION BY a%2 ORDER BY 1 ASC, min(x) DESC, b IS NULL DESC), dense_rank() OVER (PARTITION BY count(*)>1 ORDER BY sum(x)%2 DESC) FROM k GROUP BY a, b HAVING max(x)>2 LIMIT 5`, `6|p|1|1 2|q|1|1 4|r|1|1 7||1|1 1|p|1|1`},
			{`SELECT a, b, row_number() OVER (PARTITION BY count(*)>1 ORDER BY 1 ASC, b ASC, 1 ASC), ntile(2) OVER (ORDER BY min(x) DESC), ntile(2) OVER (PARTITION BY count(*)>1 ORDER BY a%2 DESC) FROM k GROUP BY a, b ORDER BY max(x)`, `5|q|6|2|1 3|p|4|2|1 7||1|1|1 1|p|3|1|1 2|q|5|1|2 4|r|7|2|2 6|p|2|1|2`},
			{`SELECT a, b, sum(max(x)) OVER (ORDER BY b), min(count(*)) OVER (ORDER BY a%2, count(*) DESC) FROM g GROUP BY a, b LIMIT 2`, `5||1|1 2|1|22|1`},
			{`SELECT a, b, x, count(*) OVER (ORDER BY 1 DESC), lead(b) OVER (PARTITION BY a ORDER BY count(*), b IS NULL DESC), count(*) OVER (ORDER BY b IS NULL ASC, 1 DESC, a DESC) FROM g GROUP BY a, b, x HAVING max(x)>2 ORDER BY max(x) LIMIT 5`, `|2|3|8||8 1|1|5|8||7 2|1|5|8||5 3|2|5|8||2 4|1|5|8||1`},
			{`SELECT a, b, x, min(count(*)) OVER (PARTITION BY count(*)>1 ORDER BY sum(x)%2 DESC, count(*)) FROM h GROUP BY a, b, x HAVING a IS NOT NULL LIMIT 2`, `1|1|5|1 2|3|7|1`},
			{`SELECT a, b, x, row_number() OVER (ORDER BY b DESC, count(*)>5 DESC), group_concat(a) OVER (PARTITION BY 1 ORDER BY count(*) DESC), first_value(a) OVER (ORDER BY a, a ASC, b IS NULL DESC) FROM g GROUP BY a, b, x HAVING count(*)>0 LIMIT 3`, `2|3|7|1|1,1,2,2,2,3,3,4,4,5| 4|3|-1|2|1,1,2,2,2,3,3,4,4,5| |2|3|3|1,1,2,2,2,3,3,4,4,5|`},
			{`SELECT a, lead(b) OVER (ORDER BY b DESC) FROM g GROUP BY a HAVING a IS NOT NULL`, `3|1 4|1 2|1 1| 5|`},
			{`SELECT b, a, first_value(a) OVER (PARTITION BY 1 ORDER BY a DESC), count(*) OVER (PARTITION BY b ORDER BY b IS NULL DESC) FROM g GROUP BY b, a HAVING a IS NOT NULL ORDER BY max(x) LIMIT 3`, `3|4|5|2 |5|5|1 1|3|5|4`},
			{`SELECT b, rank() OVER (ORDER BY max(x)>0 DESC, a) FROM h GROUP BY b HAVING a IS NOT NULL LIMIT 2`, `2|1 1|2`},
			{`SELECT a%2, b, sum(max(x)) OVER (PARTITION BY 1 ORDER BY count(*)>5 DESC) FROM h GROUP BY a%2, b HAVING count(*)>0`, `|2|31 0|3|31 0|1|31 1|2|31 1|1|31 1||31`},
			{`SELECT a, b, count(*) OVER (PARTITION BY a%2 ORDER BY 1 DESC) FROM g GROUP BY a, b ORDER BY a DESC`, `5||5 4|3|4 4|1|4 3|2|5 3|1|5 2|3|4 2|1|4 1|2|5 1|1|5 |2|1`},
			{`SELECT a, b, x, sum(max(x)) OVER (PARTITION BY count(*)>1 ORDER BY count(*)>5 DESC, b DESC) FROM h GROUP BY a, b, x`, `2|3|7|6 4|3|-1|6 |2|3|20 1|2|6|20 3|2|5|20 1|1|5|46 2|1|9|46 2|1|5|46 3|1|2|46 4|1|5|46 5||1|47`},
			{`SELECT b, a, count(*) OVER (PARTITION BY a ORDER BY a DESC, a%2 DESC), rank() OVER (ORDER BY 1 DESC, max(x)>0 DESC) FROM g GROUP BY b, a HAVING max(x)>2`, `2||1|1 2|1|2|1 1|1|2|1 3|2|2|1 1|2|2|1 2|3|1|1 1|4|1|1`},
		}, nil)
	})
	nested := []string{
		`CREATE TABLE t1(a INTEGER PRIMARY KEY, b INTEGER, g INTEGER, c)`,
		`CREATE TABLE t2(x INTEGER PRIMARY KEY, y INTEGER, z, w)`,
		`WITH RECURSIVE s(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM s WHERE n<40) INSERT INTO t1 SELECT n, n % 7, n % 3, n % 5 FROM s`,
		`WITH RECURSIVE s(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM s WHERE n<60) INSERT INTO t2 SELECT n, n % 9, (n * 7) % 11, n % 5 FROM s`,
		`ANALYZE`,
	}
	t.Run("P", func(t *testing.T) {
		intRealAnswers(t, nested, []intRealCase{
			{`SELECT (SELECT max(r) FROM (SELECT row_number() OVER () AS r, (SELECT z FROM t2 WHERE w = t1.c LIMIT 1) AS q FROM t1 WHERE t1.g = o.y)) FROM t2 AS o WHERE o.x < 5`, `14 13  `},
			{`SELECT sum(r), count(*) FROM (SELECT row_number() OVER (PARTITION BY g) AS r, (SELECT z FROM t2 WHERE w = t1.c LIMIT 1) AS q FROM t1 WHERE t1.g = 1)`, `105|14`},
			{`SELECT o.x, (SELECT group_concat(r) FROM (SELECT row_number() OVER (ORDER BY b) AS r, c AS q FROM t1 WHERE t1.g = o.y) WHERE r < 4) FROM t2 AS o WHERE o.x < 4`, `1|1,2,3 2|1,2,3 3|`},
			// The enclosing query reads q, which follows the order of the tie:
			// the window's sub-select is planned under the enclosing loop's
			// nQueryLoop, which is known.
			{`SELECT (SELECT group_concat(r||':'||q) FROM (SELECT row_number() OVER () AS r, c AS q FROM t1 WHERE t1.g = o.y)) FROM t2 AS o WHERE o.x < 5`, `1:1,2:4,3:2,4:0,5:3,6:1,7:4,8:2,9:0,10:3,11:1,12:4,13:2,14:0 1:2,2:0,3:3,4:1,5:4,6:2,7:0,8:3,9:1,10:4,11:2,12:0,13:3  `},
			{`SELECT (SELECT max(r) FROM (SELECT row_number() OVER () AS r, c AS q FROM t1 WHERE t1.g = o.y) WHERE q > 1) FROM t2 AS o WHERE o.x < 5`, `13 13  `},
		}, nil)
	})
	t.Run("S", func(t *testing.T) {
		intRealAnswers(t, []string{
			`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
			`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
			`CREATE INDEX ta ON t(a)`,
			`CREATE INDEX tcb ON t(c,b)`,
			`ANALYZE`,
		}, []intRealCase{
			{`SELECT b AS c1, c AS c2, row_number() OVER () AS c3 FROM t`, `9||1 1|X|2 2|X|3 2|X|4 6|X|5 2|w|6 3|w|7 5|w|8 9|w|9 7|x|10 9|x|11 2|y|12 2|y|13 9|y|14`},
			{`SELECT c, b, count(*) OVER (PARTITION BY c ROWS 1 PRECEDING), sum(b) OVER () FROM t`, `|9|1|68 X|1|1|68 X|2|2|68 X|2|2|68 X|6|2|68 w|2|1|68 w|3|2|68 w|5|2|68 w|9|2|68 x|7|1|68 x|9|2|68 y|2|1|68 y|2|2|68 y|9|2|68`},
			{`SELECT a, id, row_number() OVER () FROM t`, `1|2|1 1|3|2 1|4|3 1|5|4 1|7|5 1|8|6 1|9|7 2|10|8 2|11|9 2|12|10 2|14|11 3|1|12 3|13|13 4|6|14`},
		}, nil)
	})
}
