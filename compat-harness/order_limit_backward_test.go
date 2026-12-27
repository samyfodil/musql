package compat

import (
	"testing"
)

// ORDER BY the rowid DESC walks the rowid backward in C, with no sorter:
// whatever the rows' destination, a row's result columns are computed only
// when the row is past the OFFSET and within the LIMIT, and an ORDER BY term
// after the rowid is never computed. #700.
func TestOrderLimitBackwardRowid(t *testing.T) {
	queries := []string{
		"SELECT id, x FROM h ORDER BY id DESC LIMIT 1",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT 2",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT 3",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT 4",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT 5",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT 0",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT -1",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT 2 OFFSET 1",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT 2 OFFSET 2",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT 1 OFFSET 4",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT 1+1",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT (SELECT 2)",
		"SELECT id, x FROM h ORDER BY id DESC LIMIT 2 OFFSET (SELECT 1)",
		"SELECT id, x FROM h ORDER BY rowid DESC LIMIT 2",
		"SELECT id, x FROM h ORDER BY h.id DESC LIMIT 2",
		"SELECT id, x FROM h ORDER BY 1 DESC LIMIT 2",
		"SELECT x, id FROM h ORDER BY 2 DESC LIMIT 2",
		"SELECT id AS k, x FROM h ORDER BY k DESC LIMIT 2",
		"SELECT id, x FROM h ORDER BY id DESC, u LIMIT 2",
		"SELECT id, x FROM h ORDER BY id DESC, x LIMIT 2",
		"SELECT id, x FROM h ORDER BY id DESC, x DESC LIMIT 4 OFFSET 1",
		"SELECT id, x FROM h ORDER BY id DESC, u + 1 LIMIT 2",
		"SELECT id, x FROM h WHERE u > 0 ORDER BY id DESC LIMIT 2",
		"SELECT id, x FROM h WHERE id < 5 ORDER BY id DESC LIMIT 2",
		"SELECT id, x FROM h WHERE id < 3 ORDER BY id DESC LIMIT 2",
		"SELECT id, x FROM h WHERE id > 1 ORDER BY id DESC LIMIT 10",
		"SELECT id, x FROM h WHERE id IN (5, 1) ORDER BY id DESC LIMIT 1",
		"SELECT * FROM h ORDER BY id DESC LIMIT 2",
		"SELECT *, rowid FROM h ORDER BY id DESC LIMIT 3",
		"SELECT id, w -> 1, v FROM h ORDER BY id DESC LIMIT 3",
		"SELECT id, 7, x, x + 0 FROM h ORDER BY id DESC LIMIT 2",
		"SELECT id, (SELECT x FROM h AS q WHERE q.id = h.id) FROM h ORDER BY id DESC LIMIT 2",
		"SELECT id, (SELECT x FROM h AS q WHERE q.id < h.id ORDER BY q.id DESC LIMIT 1) FROM h ORDER BY id DESC LIMIT 3",
		"SELECT id, id IN (SELECT x FROM h ORDER BY id DESC LIMIT 2), x FROM h ORDER BY id DESC LIMIT 2",
		"SELECT (SELECT x FROM h ORDER BY id DESC LIMIT 1)",
		"SELECT (SELECT x FROM h ORDER BY id DESC LIMIT 1 OFFSET 3)",
		"SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY id DESC LIMIT 2) ORDER BY id",
		"SELECT id FROM h WHERE id IN (SELECT x FROM h ORDER BY id DESC LIMIT 3) ORDER BY id",
		"SELECT id FROM h WHERE id NOT IN (SELECT x FROM h ORDER BY id DESC LIMIT 2) ORDER BY id",
		"SELECT * FROM (SELECT id, x FROM h ORDER BY id DESC LIMIT 2)",
		"SELECT id, x FROM h ORDER BY id DESC",
		"CREATE TABLE t2 AS SELECT id, x FROM h ORDER BY id DESC LIMIT 2",
		"SELECT * FROM t2",
		"CREATE TABLE t4(a, b)",
		"INSERT INTO t4(a, b) SELECT id, x FROM h ORDER BY id DESC LIMIT 2",
		"INSERT INTO t4(b, a) SELECT id, x FROM h ORDER BY id DESC LIMIT 2",
		"SELECT * FROM t4",
		"INSERT INTO h(id, w, u) SELECT id + 100, x, u FROM h ORDER BY id DESC LIMIT 2",
		"SELECT id, w FROM h WHERE id > 100 ORDER BY id",
		"UPDATE h SET u = u + 1 WHERE id IN (SELECT x FROM h ORDER BY id DESC LIMIT 2)",
		"SELECT id, u FROM h ORDER BY id",
	}
	for name, stmts := range orderLimitCases(queries, "ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL") {
		differ(t, "order-limit-backward-700 "+name, stmts)
	}
}
