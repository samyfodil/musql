package compat

import (
	"testing"
)

// The rows an ORDER BY ... LIMIT hands to an IN list, a FROM item C runs as a
// co-routine, CREATE TABLE AS or an INSERT that moves its columns are loaded
// past the LIMIT test as well; a scalar subquery's, a materialized FROM
// item's and a DISTINCT's are not. #700.
func TestOrderLimitDeferredDestinations(t *testing.T) {
	queries := []string{
		"SELECT count(*) FROM (SELECT id, x FROM h)",
		"SELECT count(*) FROM (SELECT id, x AS y FROM h)",
		"SELECT max(x) FROM (SELECT id, x FROM h ORDER BY u LIMIT 2)",
		"SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 2)",
		"SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 2) WHERE id > 0",
		"SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 2 OFFSET 1) WHERE id > 0",
		"SELECT * FROM (SELECT id, x FROM h ORDER BY u DESC LIMIT 2) WHERE id > 0",
		"SELECT * FROM (SELECT DISTINCT id, x FROM h ORDER BY u LIMIT 2) WHERE id > 0",
		"SELECT * FROM h AS a JOIN (SELECT id, x FROM h ORDER BY u LIMIT 2) AS b ON a.id = b.id ORDER BY a.id",
		"SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 2) AS b JOIN h AS a ON a.id = b.id ORDER BY a.id",
		"SELECT * FROM h AS a LEFT JOIN (SELECT id, x FROM h ORDER BY u LIMIT 2) AS b ON a.id = b.id ORDER BY a.id",
		"SELECT * FROM (SELECT 1 AS k) AS z, (SELECT id, x FROM h ORDER BY u LIMIT 2) AS s ORDER BY s.id",
		"SELECT * FROM (SELECT 1 AS k) AS z, (SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 2)) AS s ORDER BY s.id",
		"SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 2) AS a, (SELECT id, x FROM h ORDER BY u LIMIT 2) AS b ORDER BY 1, 3",
		"SELECT (SELECT x FROM (SELECT id, x FROM h ORDER BY u LIMIT 1))",
		"SELECT (SELECT max(x) FROM (SELECT id, x FROM h ORDER BY u LIMIT 2))",
		"SELECT (SELECT x FROM h ORDER BY u LIMIT 1)",
		"SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u LIMIT 1)",
		"SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u LIMIT 2)",
		"SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u LIMIT 2 OFFSET 1)",
		"SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY u DESC LIMIT 2)",
		"SELECT id FROM h WHERE id NOT IN (SELECT x FROM h ORDER BY u LIMIT 1)",
		"SELECT id, id IN (SELECT x FROM h ORDER BY u LIMIT 1) FROM h",
		"SELECT id FROM h WHERE id IN (SELECT DISTINCT x FROM h ORDER BY u LIMIT 1)",
		"SELECT id FROM h WHERE id IN (SELECT x FROM (SELECT id, x FROM h ORDER BY u LIMIT 2))",
		"SELECT id FROM h WHERE id IN (SELECT x FROM h UNION ALL SELECT 9 ORDER BY 1 LIMIT 1)",
		"CREATE TABLE t2 AS SELECT id, x FROM h ORDER BY u LIMIT 2",
		"SELECT * FROM t2",
		"CREATE TABLE t3 AS SELECT * FROM (SELECT id, x FROM h ORDER BY u LIMIT 2) WHERE id > 0",
		"SELECT * FROM t3",
		"CREATE TABLE t5 AS SELECT DISTINCT x FROM h ORDER BY u LIMIT 1",
		"SELECT * FROM t5",
		"CREATE TABLE t4(a, b)",
		"INSERT INTO t4(b, a) SELECT id, x FROM h ORDER BY u LIMIT 2",
		"INSERT INTO t4 SELECT id, x FROM h ORDER BY u LIMIT 2",
		"INSERT INTO t4(a, b) SELECT id, x FROM h ORDER BY u LIMIT 2",
		"SELECT * FROM t4",
		"CREATE TABLE t6(a, b, c AS (a + 1) STORED)",
		"INSERT INTO t6 SELECT id, x FROM h ORDER BY u LIMIT 2",
		"SELECT * FROM t6",
		"CREATE VIEW v2 AS SELECT id, x FROM h ORDER BY u LIMIT 2",
		"SELECT * FROM v2 ORDER BY id",
		"SELECT * FROM v2 AS a, v2 AS b ORDER BY 1, 3",
	}
	for name, stmts := range orderLimitCases(queries, "ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL") {
		differ(t, "order-limit-700-dest "+name, stmts)
	}
}
