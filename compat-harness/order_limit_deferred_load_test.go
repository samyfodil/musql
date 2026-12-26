package compat

import (
	"os"
	"testing"
)

// ORDER BY ... LIMIT tests a row's sort key against the sorter's limit before
// it computes the row's result columns (C's deferred row load,
// selectInnerLoop and makeSorterRecord), so a result column that raises on a
// row that never enters the top N does not raise. A row that does enter
// raises, as in C. Which rows enter depends on the scan order, which both
// engines share here. #700.

const orderLimitTable = "CREATE TABLE h(id INTEGER PRIMARY KEY, w TEXT, u INT, v TEXT)"

// Row 3's w is not JSON: its u ties row 1's and sorts after row 2's.
const orderLimitRowsLate = "INSERT INTO h VALUES(1,'[1,1]',1,'a'),(2,'[0,2]',0,'b'),(3,'x',1,'c'),(4,'[4,4]',5,'d'),(5,'[5,5]',2,'e')"

// Row 1's w is not JSON: it enters every top N below.
const orderLimitRowsEarly = "INSERT INTO h VALUES(1,'x',1,'a'),(2,'[0,2]',0,'b'),(3,'[1,1]',1,'c'),(4,'[4,4]',5,'d'),(5,'[5,5]',2,'e')"

var orderLimitQueries = []string{
	"SELECT id, w -> 1 FROM h ORDER BY u LIMIT 1",
	"SELECT id, w -> 1 FROM h ORDER BY u LIMIT 2",
	"SELECT id, w -> 1 FROM h ORDER BY u LIMIT 3",
	"SELECT id, w -> 1 FROM h ORDER BY u LIMIT 10",
	"SELECT id, w -> 1 FROM h ORDER BY u LIMIT -1",
	"SELECT id, w -> 1 FROM h ORDER BY u LIMIT 0",
	"SELECT id, w -> 1 FROM h ORDER BY u LIMIT 1 OFFSET 1",
	"SELECT id, w -> 1 FROM h ORDER BY u LIMIT 2 OFFSET 1",
	"SELECT id, w -> 1 FROM h ORDER BY u LIMIT 1+1",
	"SELECT id, w -> 1 FROM h ORDER BY u LIMIT (SELECT 1)",
	"SELECT id, w -> 1 FROM h ORDER BY u LIMIT 1 OFFSET (SELECT 0)",
	"SELECT id, w -> 1 FROM h ORDER BY u DESC LIMIT 1",
	"SELECT id, w -> 1 FROM h ORDER BY u DESC LIMIT 2",
	"SELECT id, w -> 1 FROM h ORDER BY u, id LIMIT 2",
	"SELECT id, w -> 1 FROM h ORDER BY u, id DESC LIMIT 2",
	"SELECT id, w -> 1 FROM h ORDER BY u, v DESC LIMIT 3",
	"SELECT id, w -> 1 FROM h ORDER BY u + id LIMIT 2",
	"SELECT id, w -> 1 FROM h ORDER BY -u LIMIT 2",
	"SELECT id, w -> 1 FROM h ORDER BY w -> 1 LIMIT 1",
	"SELECT id, w -> 1 AS j FROM h ORDER BY u, j LIMIT 1",
	"SELECT id, w -> 1, u AS k FROM h ORDER BY k LIMIT 1",
	"SELECT id, w -> 1, u FROM h ORDER BY 3 LIMIT 1",
	"SELECT id, json_extract(w, '$[1]') FROM h ORDER BY u LIMIT 2",
	"SELECT id, upper(w -> 1) FROM h ORDER BY u LIMIT 2",
	"SELECT id, (SELECT b.w -> 1 FROM h AS b WHERE b.id = h.id) FROM h ORDER BY u LIMIT 2",
	"SELECT id, w -> 1 FROM h WHERE v > 'a' ORDER BY u LIMIT 1",
	"SELECT DISTINCT id, w -> 1 FROM h ORDER BY u LIMIT 1",
	"SELECT h.id, g.w -> 1 FROM h JOIN h AS g ON g.id = h.id ORDER BY h.u LIMIT 2",
	"SELECT h.id, h.w -> 1 FROM h LEFT JOIN h AS g ON g.id = h.id + 100 ORDER BY h.u LIMIT 2",
	"SELECT id, w -> 1 FROM (SELECT * FROM h ORDER BY u LIMIT 1)",
	"WITH c AS (SELECT id, w -> 1 FROM h ORDER BY u LIMIT 2) SELECT * FROM c",
}

func orderLimitCases(queries []string, schema ...string) map[string][]string {
	cases := map[string][]string{}
	for _, rows := range []struct{ name, insert string }{{"late", orderLimitRowsLate}, {"early", orderLimitRowsEarly}} {
		for _, store := range []struct {
			name  string
			stmts []string
		}{
			{"delta", nil},
			{"segment", []string{"VACUUM"}},
			{"index", []string{"CREATE INDEX hu ON h(u)"}},
			{"index-segment", []string{"CREATE INDEX hu ON h(u)", "VACUUM"}},
		} {
			stmts := append([]string{orderLimitTable, rows.insert}, schema...)
			stmts = append(append(stmts, store.stmts...), queries...)
			cases[rows.name+"/"+store.name] = stmts
		}
	}
	return cases
}

func TestOrderLimitDeferredRowLoad(t *testing.T) {
	for name, stmts := range orderLimitCases(orderLimitQueries) {
		differ(t, "order-limit-700 "+name, stmts)
	}
}

// The same over a VIRTUAL column, the shape #700 was found with. With the JIT
// on, the columnar ORDER BY ... LIMIT reads a VIRTUAL column as NULL until
// #696 lands, so this runs with MUSQL_JIT=0.
func TestOrderLimitDeferredRowLoadVirtual(t *testing.T) {
	if os.Getenv("MUSQL_JIT") != "0" {
		t.Skip("needs #696 with the JIT on; run with MUSQL_JIT=0")
	}
	queries := []string{
		"SELECT id, x FROM h ORDER BY u LIMIT 1",
		"SELECT * FROM h ORDER BY u LIMIT 1",
		"SELECT id, x FROM h ORDER BY u LIMIT 2",
		"SELECT id, x FROM h ORDER BY u LIMIT 3",
		"SELECT id, x FROM h ORDER BY u LIMIT 1 OFFSET 1",
		"SELECT id, x FROM h ORDER BY u DESC LIMIT 1",
		"SELECT id, x FROM h ORDER BY u, id LIMIT 2",
		"SELECT id, x FROM h ORDER BY x LIMIT 1",
		"SELECT id, x, u AS k FROM h ORDER BY k LIMIT 1",
	}
	for name, stmts := range orderLimitCases(queries, "ALTER TABLE h ADD COLUMN x AS (w -> 1) VIRTUAL") {
		differ(t, "order-limit-700-virtual "+name, stmts)
	}
}
