package compat

import "testing"

// TestWindowIntRealColumnParity holds a window query's reads of a VIRTUAL
// generated column of REAL affinity, whose integral values are MEM_IntReal, to
// C's answers. The projection reads a column through the window sub-select's
// result column, with that column's affinity, so a REAL column is a REAL there
// (b/4 is 0.25, not 0), while a derived table's column that is not REAL (a
// coalesce() or "+" of it) reads back as the integer a record holds.
func TestWindowIntRealColumnParity(t *testing.T) {
	driverParity(t, "window-intreal", []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2)`,
		`CREATE VIEW v AS SELECT k, coalesce(b, 0) x, b y FROM g`,
		`SELECT b, b/4, typeof(b), count(*) OVER () FROM g ORDER BY k`,
		`SELECT k, typeof(b), quote(b), row_number() OVER (ORDER BY k) FROM g ORDER BY k`,
		`SELECT quote(coalesce(b, 0)), quote(+b), quote(b + 0), count(*) OVER () FROM g ORDER BY k`,
		`SELECT quote(b), row_number() OVER (ORDER BY k) FROM g ORDER BY b DESC`,
		`SELECT quote(b), quote(sum(a) OVER (PARTITION BY p ORDER BY k)) FROM g ORDER BY k`,
		`SELECT quote(b), (SELECT quote(b)), count(*) OVER () FROM g ORDER BY k`,
		`SELECT quote(x) FROM (SELECT k, b x, count(*) OVER () FROM g) ORDER BY k`,
		`SELECT quote(x), count(*) OVER () FROM (SELECT k, coalesce(b, 0) x FROM g) ORDER BY k`,
		`SELECT quote(x), count(*) OVER () FROM (SELECT k, b x FROM g) ORDER BY k`,
		`SELECT quote(x), count(*) OVER () FROM (SELECT k, +b x FROM g) ORDER BY k`,
		`SELECT quote(x), quote(y), count(*) OVER () FROM v ORDER BY k`,
		`WITH c AS (SELECT k, coalesce(b, 0) x FROM g) SELECT quote(x), count(*) OVER () FROM c ORDER BY k`,
		`WITH c AS MATERIALIZED (SELECT k, coalesce(b, 0) x FROM g) SELECT quote(x), count(*) OVER () FROM c ORDER BY k`,
		`SELECT quote(b), count(*) OVER () FROM g UNION ALL SELECT 9, 9`,
		`SELECT quote(sum(b)), count(*) OVER () FROM g`,
	})
}

// TestWindowIntRealOperandParity holds a window function's operands over such
// a column to C's answers: an operand reads as the integer the innermost
// window sub-select's buffer holds and as a REAL in any other, so lag(b) alone
// is 1 while max(b) OVER (ORDER BY k) beside a min(b) OVER () is 1.0
// (engine.TestWindowIntRealOperands).
func TestWindowIntRealOperandParity(t *testing.T) {
	driverParity(t, "window-intreal-operand", []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER ()) FROM g`,
		`SELECT quote(min(b) OVER ()), quote(max(b) OVER (ORDER BY k)) FROM g`,
		`SELECT quote(lead(b) OVER (ORDER BY k)), quote(lag(b + 0) OVER (ORDER BY k)) FROM g`,
		`SELECT group_concat(b) OVER (ORDER BY k), group_concat(b, '|') OVER (ORDER BY k ROWS 1 PRECEDING) FROM g`,
		`SELECT quote(b), quote(lag(b) OVER (ORDER BY k)) FROM g`,
		`SELECT quote(b), quote(row_number() OVER (PARTITION BY b)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER (ORDER BY g.k)), quote(sum(b) OVER (ORDER BY rowid)) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER (ORDER BY k ROWS UNBOUNDED PRECEDING)) FROM g`,
		`SELECT quote(lag(a, 1, b) OVER (ORDER BY k)), quote(first_value(b) OVER (PARTITION BY p)) FROM g`,
		`SELECT quote(max(coalesce(b, a)) OVER (ORDER BY k)), quote(min(ifnull(b, 0)) OVER ()) FROM g`,
		`SELECT quote(max(b) OVER (ORDER BY k)), json_group_array(b) OVER () FROM g`,
		`SELECT CASE WHEN quote(max(b) OVER (ORDER BY k)) LIKE quote(min(b) OVER ()) THEN 'eq' ELSE quote(max(b) OVER (ORDER BY k)) || '/' || quote(min(b) OVER ()) END FROM g`,
		`SELECT quote(max(y/2) OVER (ORDER BY k)) FROM v`,
	})
}
