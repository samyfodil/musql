package compat

import "testing"

// An aggregate computes a VIRTUAL generated column only where the statement
// reads it, as C does: x raises for row 2 (its w is not JSON), and a query
// that reads only y, or only other columns, answers. A GROUP BY C sorts reads
// its columns on every row; a whole-table aggregate, or a GROUP BY whose
// loop delivers the groups, reads a bare column only on the row that becomes
// the anchor. The rows sit in the log, in segments, or both (#698). The JIT
// is set for the process (jit_env_test.go), so MUSQL_JIT=0 runs these
// without it.
func TestGeneratedVirtualGroupReads(t *testing.T) {
	const (
		create = "CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, u INT)"
		fill   = "INSERT INTO h VALUES(1,'[1,2]',1),(2,'x',2),(3,'[3]',1)"
		more   = "INSERT INTO h VALUES(4,'[4,5]',3)"
		addX   = "ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL"
		addY   = "ALTER TABLE h ADD COLUMN y AS (u * 10) VIRTUAL"
		other  = "CREATE TABLE o(k INT, v TEXT)"
		fillO  = "INSERT INTO o VALUES(10,'a'),(20,'b'),(30,'c')"
		view   = "CREATE VIEW vh AS SELECT * FROM h"
	)
	answers := []string{
		"SELECT y FROM h GROUP BY y",
		"SELECT y, count(*) FROM h GROUP BY y",
		"SELECT y, sum(u), min(id), max(id) FROM h GROUP BY y",
		"SELECT y, count(*) FROM h GROUP BY y HAVING count(*) > 1",
		"SELECT y FROM h GROUP BY y HAVING y > 10",
		"SELECT y FROM h GROUP BY y ORDER BY y DESC",
		"SELECT y, count(*) FROM h GROUP BY 1 ORDER BY count(*) DESC, y",
		"SELECT y, count(*) FROM h GROUP BY y LIMIT 1 OFFSET 1",
		"SELECT u, sum(y) FROM h GROUP BY u",
		"SELECT sum(y), min(y), max(y), count(y), total(y) FROM h",
		"SELECT count(*) FROM h WHERE y > 10",
		"SELECT count(*), sum(u) FROM h WHERE u = 1",
		"SELECT y, count(*) FROM h WHERE u > 0 GROUP BY y",
		"SELECT y, total(u) FROM h WHERE y IN (10, 20) GROUP BY y",
		"SELECT y FROM h WHERE id IN (1, 3) GROUP BY y",
		"SELECT y % 3, count(*) FROM h GROUP BY y % 3",
		"SELECT y, count(*) FROM h GROUP BY y, u",
		"SELECT h.y, o.v FROM h JOIN o ON o.k = h.y GROUP BY h.y",
		"SELECT h.y, count(o.v) FROM h LEFT JOIN o ON o.k = h.y GROUP BY h.y",
		"SELECT o.k, count(h.y), max(h.id) FROM o LEFT JOIN h ON h.y = o.k GROUP BY o.k",
		"SELECT o.k, h.y, h.id FROM o LEFT JOIN h ON h.y = o.k GROUP BY o.k",
		"SELECT * FROM (SELECT y, count(*) c FROM h GROUP BY y)",
		"SELECT y, count(*) FROM (SELECT * FROM h) GROUP BY y",
		"WITH c AS (SELECT * FROM h) SELECT y, count(*) FROM c GROUP BY y",
		"SELECT y, count(*) FROM vh GROUP BY y",
		"SELECT (SELECT max(y) FROM h), (SELECT count(*) FROM h GROUP BY y ORDER BY 1 LIMIT 1)",
		"SELECT y, row_number() OVER (ORDER BY y) FROM h GROUP BY y",
		"SELECT y, sum(count(*)) OVER () FROM h GROUP BY y",
		"SELECT y, group_concat(id) FROM h GROUP BY y",
		"SELECT y, id FROM h GROUP BY y",
		"SELECT y, max(id), id FROM h GROUP BY y",
		"SELECT y, id, w FROM h GROUP BY y HAVING max(id) > 0",
		"SELECT y, max(id), group_concat(w) FROM h GROUP BY y",
		"SELECT count(DISTINCT y) FROM h",
		"SELECT y, count(DISTINCT u) FROM h GROUP BY y",
		"SELECT y, u * 2, typeof(y) FROM h GROUP BY y",
		"SELECT y, max(x) FROM h WHERE id <> 2 GROUP BY y",
		"SELECT count(*), x FROM h",
		"SELECT min(id), x FROM h",
		"SELECT min(u), x FROM h",
		"SELECT max(y), id FROM h",
		"SELECT min(y), id, w FROM h",
	}
	raises := []string{
		"SELECT x FROM h GROUP BY x",
		"SELECT count(*) FROM h GROUP BY x",
		"SELECT y, count(x) FROM h GROUP BY y",
		"SELECT y, x FROM h GROUP BY y",
		"SELECT * FROM h GROUP BY y",
		"SELECT y FROM h GROUP BY y HAVING max(x) IS NULL",
		"SELECT count(*) FROM h GROUP BY y HAVING x IS NULL",
		"SELECT y, max(id) FROM h GROUP BY y ORDER BY x",
		"SELECT y, count(*) FILTER (WHERE x IS NULL) FROM h GROUP BY y",
		"SELECT y, json_group_array(x) FROM h GROUP BY y",
		"SELECT count(*) FROM h WHERE x IS NULL",
		"SELECT max(u), x FROM h",
		"SELECT max(y), x FROM h",
	}
	base := []string{other, fillO}
	setups := map[string][]string{
		"log":                {create, fill, addX, addY, view},
		"segments":           {create, fill, "VACUUM", addX, addY, view},
		"segments-after-add": {create, fill, addX, addY, view, "VACUUM"},
		"segments-and-log":   {create, fill, "VACUUM", more, addX, addY, view},
	}
	for name, setup := range setups {
		stmts := append(append(append(append([]string{}, base...), setup...), answers...), raises...)
		differ(t, "gencol-group "+name, stmts)
	}
	// An index on u delivers the GROUP BY u groups, so C reads a bare column
	// only on each group's anchor row. A query that raises there answers
	// the groups before it in C, so only answering queries are compared.
	indexed := append(append(append([]string{}, base...), create, fill, addX, addY, view, "CREATE INDEX hu ON h(u)", "VACUUM"), answers...)
	differ(t, "gencol-group indexed", indexed)

	// y declared at CREATE, x and a column reading it added after the rows.
	differ(t, "gencol-group declared", []string{
		"CREATE TABLE g(id INTEGER PRIMARY KEY, w TEXT, u INT, y AS (u * 10) VIRTUAL)",
		"INSERT INTO g(id, w, u) VALUES(1,'[1,2]',1),(2,'x',2),(3,'[3]',1)",
		"ALTER TABLE g ADD COLUMN x AS (w -> 1) VIRTUAL",
		"ALTER TABLE g ADD COLUMN z AS (x || '') VIRTUAL",
		"ALTER TABLE g ADD COLUMN y2 AS (y + 1) VIRTUAL",
		"VACUUM",
		"SELECT y FROM g GROUP BY y",
		"SELECT y, count(*) FROM g GROUP BY y",
		"SELECT u, sum(y) FROM g GROUP BY u",
		"SELECT y, max(id) FROM g GROUP BY y HAVING max(id) > 1 ORDER BY y",
		"SELECT y2, count(*) FROM g GROUP BY y2",
		"SELECT y, sum(y2) FROM g GROUP BY y ORDER BY 2",
		"SELECT z FROM g GROUP BY z",
		"SELECT y, max(z) FROM g GROUP BY y",
	})
}
