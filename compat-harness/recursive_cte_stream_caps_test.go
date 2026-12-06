package compat

import (
	"encoding/json"
	"testing"
)

// TestRecursiveCTEStreamedPastTheRowCap: recursions of more rows than the
// engine's in-memory row cap, streamed into consumers that keep few of them,
// answer as C does (#70), past any count of rows streamed (#577).
func TestRecursiveCTEStreamedPastTheRowCap(t *testing.T) {
	for _, q := range []string{
		"WITH RECURSIVE c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c WHERE x < 400000) SELECT x FROM c WHERE x % 100000 = 0",
		"SELECT * FROM (WITH RECURSIVE c(x) AS (VALUES(1) UNION SELECT x+1 FROM c WHERE x < 350000) SELECT x FROM c WHERE x = 350000)",
		"SELECT * FROM (WITH RECURSIVE d(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM d WHERE n < 1), " +
			"x(v, i) AS (SELECT 0, 0 UNION ALL SELECT v*2+n, i+1 FROM x, d WHERE i < 18) " +
			"SELECT v FROM x WHERE i = 18 AND v % 65536 = 0)",
		"WITH RECURSIVE c(x, s) AS (VALUES(1, 'a') UNION ALL SELECT x+1, substr(s || x, -6) FROM c WHERE x < 320000) " +
			"SELECT x, s FROM c WHERE x > 319998",
		"SELECT * FROM (SELECT 0 AS x UNION ALL SELECT x FROM (WITH RECURSIVE c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c WHERE x < 400000) " +
			"SELECT x FROM c WHERE x % 100000 = 0))",
		"WITH RECURSIVE c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c WHERE x < 3500000) SELECT count(*) FROM c WHERE x % 7 = 0",
		"WITH RECURSIVE c(x, y) AS (VALUES(1, zeroblob(100000)) UNION ALL SELECT x+1, y FROM c WHERE x < 6000) " +
			"SELECT max(x) + sum(length(y)) FROM c",
		"WITH RECURSIVE c(x, y) AS (VALUES(1, zeroblob(100000)) UNION ALL SELECT x+1, y FROM c WHERE x < 6000), " +
			"k(n) AS (VALUES(6000)), r(m) AS (SELECT min(x) FROM c, k WHERE x * 2 > n) SELECT m FROM r",
	} {
		m, c := run(t, "musql", []string{q}), run(t, "cgo", []string{q})
		mb, _ := json.Marshal(m)
		cb, _ := json.Marshal(c)
		if c[0]["kind"] == "error" || string(mb) != string(cb) {
			t.Errorf("%s\n  cgo:   %s\n  musql: %s", q, cb, mb)
		}
	}
}

// TestRecursiveCTEReadFromAnotherCTE: a recursion another CTE's body reads
// runs once for the statement however that CTE is joined (#578), and length()
// counts malformed text as C does.
func TestRecursiveCTEReadFromAnotherCTE(t *testing.T) {
	const with = "WITH RECURSIVE t(n) AS (VALUES(1),(2),(3)), r(x) AS (SELECT random() UNION ALL SELECT x FROM r WHERE 0), "
	for _, q := range []string{
		with + "q(y) AS (SELECT max(x) FROM r) SELECT count(DISTINCT y), count(*) FROM t, q",
		with + "q(y) AS (SELECT max(x) FROM r) SELECT count(DISTINCT y), count(*) FROM t CROSS JOIN q",
		with + "q(y) AS (SELECT max(x) FROM r) SELECT count(DISTINCT y), count(*) FROM t LEFT JOIN q ON n > 0",
		with + "q(y) AS (SELECT max(x) FROM r) SELECT count(DISTINCT v) FROM (SELECT (SELECT y FROM q WHERE t.n = t.n) AS v FROM t)",
		with + "q(y) AS (SELECT max(x) FROM r), q2(z) AS (SELECT max(y) FROM q) SELECT count(DISTINCT z), count(*) FROM t, q2",
		with + "q(y) AS (SELECT max(x) FROM t, r) SELECT count(DISTINCT y), count(*) FROM t, q",
		with + "q(y) AS (SELECT x FROM r LIMIT 5) SELECT count(DISTINCT y), count(*) FROM t, q",
		"WITH RECURSIVE s(v) AS (VALUES('ab?c?a?bca??')), n(p) AS (SELECT 1 UNION ALL SELECT p+1 FROM n, s WHERE p < length(v)), " +
			"step(p, i, ok) AS (SELECT p, 0, 1 FROM n UNION ALL " +
			"SELECT p, i+1, substr(v, i+1, 1) = '?' OR substr(v, i%p+1, 1) IN ('?', substr(v, i+1, 1)) FROM step, s WHERE ok AND i < length(v)), " +
			"result(p) AS (SELECT min(p) FROM step, s WHERE i = length(v) AND ok) SELECT p FROM result",
		"SELECT length(cast(x'61c3a962e282ac80c0c080f09f9280e282' AS TEXT)), length(cast(x'6162636465666768c3a9' AS TEXT)), " +
			"length(cast(x'80808080808080808080' AS TEXT)), length(cast(x'e28080808080808080806162' AS TEXT)), length(cast(x'6162630064c3a9' AS TEXT))",
	} {
		m, c := run(t, "musql", []string{q}), run(t, "cgo", []string{q})
		mb, _ := json.Marshal(m)
		cb, _ := json.Marshal(c)
		if c[0]["kind"] == "error" || string(mb) != string(cb) {
			t.Errorf("%s\n  cgo:   %s\n  musql: %s", q, cb, mb)
		}
	}
}
