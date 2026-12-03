package engine

import "testing"

// TestScalarMinMaxTies holds the argument min() and max() return among tied
// ones, measured against C SQLite 3.53.2: min() the last, max() the first.
func TestScalarMinMaxTies(t *testing.T) {
	intRealAnswers(t, []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
	}, []intRealCase{
		{`SELECT quote(max(1.0,1)), quote(max(1,1.0)), quote(min(1.0,1)), quote(min(1,1.0)), quote(max(1,1.0,1)), quote(min(1,1.0,1)), quote(max('a','b','b')), quote(max(2,1.0,2.0))`, `1.0|1|1|1.0|1|1|'b'|2`},
		{`SELECT quote(max(a,b)), quote(max(b,a)), quote(min(a,b)), quote(min(b,a)) FROM g WHERE k < 3`, `1|1.0|1.0|1 2|2.0|2.0|2`},
	}, []string{})
}
