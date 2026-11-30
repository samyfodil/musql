package compat

import "testing"

// The window batch stores only the columns and rowids its readers read. Each
// statement reads a different subset of a join's columns, through the select
// list, a key, a frame, a subquery or a USING column.
func TestWindowStoredSlotsParity(t *testing.T) {
	driverParity(t, "window-stored-slots", []string{
		`CREATE TABLE w(a INTEGER, b TEXT, c REAL, d, e INTEGER)`,
		`INSERT INTO w VALUES (1,'x',1.5,NULL,7),(2,'y',2.5,x'01',7),(3,'z',1.5,'t',8),(4,'x',NULL,4,8),(5,'q',2.5,5.5,9)`,
		`CREATE TABLE s(x, y TEXT, e INTEGER)`,
		`INSERT INTO s VALUES (10,'p',7),(20,'q',8),(30,NULL,10)`,
		`CREATE TABLE u(value INTEGER)`,
		`INSERT INTO u WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 300) SELECT x FROM c`,
		`SELECT max(i), min(i), count(*) FROM (SELECT sum(a.value) OVER () i FROM u a, u b)`,
		`SELECT max(i), min(i), count(*) FROM (SELECT sum(a.value) OVER () i FROM u a, u b, (SELECT 1 UNION ALL SELECT 2) c)`,
		`SELECT w.b, s.y, sum(w.a) OVER (PARTITION BY s.x) FROM w, s ORDER BY 1, 2, 3`,
		`SELECT w.rowid, s.rowid, count(*) OVER (ORDER BY w.c, s.x) FROM w, s ORDER BY 1, 2`,
		`SELECT quote(w.d), sum(s.x) OVER (ORDER BY w.a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM w JOIN s ON s.e = w.e ORDER BY w.a, s.x`,
		`SELECT w.a, s.x, max(w.c) OVER (PARTITION BY w.e ORDER BY s.x) FROM w LEFT JOIN s ON s.e = w.e ORDER BY 1, 2`,
		`SELECT e, w.a, s.x, count(*) OVER (PARTITION BY e) FROM w FULL JOIN s USING (e) ORDER BY 1, 2, 3`,
		`SELECT e, sum(x) OVER (ORDER BY e) FROM w RIGHT JOIN s USING (e) ORDER BY 1, 2`,
		`SELECT w.a, (SELECT group_concat(y) FROM s WHERE s.e = w.e), rank() OVER (ORDER BY w.c) FROM w ORDER BY 1`,
		`SELECT DISTINCT w.e, count(*) OVER (PARTITION BY w.e) FROM w, s ORDER BY 1`,
		`SELECT w.a + s.x, first_value(w.b) OVER (PARTITION BY s.x ORDER BY w.a DESC) FROM w, s ORDER BY 1 LIMIT 5 OFFSET 2`,
		`SELECT sum(w.a) OVER (), row_number() OVER (ORDER BY w.a, s.x) FROM w, s ORDER BY 2 LIMIT 4`,
		`SELECT json_group_array(w.b) OVER (ORDER BY w.a, s.x ROWS 1 PRECEDING) FROM w, s ORDER BY 1`,
		`CREATE TABLE sep(x TEXT)`,
		`INSERT INTO sep VALUES (',a,'), (',bc,')`,
		`CREATE TABLE val(y)`,
		`INSERT INTO val VALUES (1), (x'5585')`,
		`SELECT group_concat(y, x) OVER (ORDER BY x ROWS BETWEEN 1 PRECEDING AND 1 PRECEDING) FROM sep, val`,
	})
}
