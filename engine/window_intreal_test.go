package engine

import (
	"errors"
	"strings"
	"testing"
)

// TestWindowIntRealOperands holds a window function's operands over a REAL
// VIRTUAL generated column's integral values (MEM_IntReal) to C's answers,
// measured against C SQLite 3.53.3. Such an operand reads as the integer the
// innermost window sub-select's buffer holds, and as a REAL in any other
// (windowIntRealPlan): lag(b) alone is 1, while max(b) OVER (ORDER BY k)
// beside a min(b) OVER () is 1.0.
func TestWindowIntRealOperands(t *testing.T) {
	p := openWindowFixture(t, []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
	})
	for _, tc := range []struct{ q, want string }{
		{`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER ()) FROM g`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`SELECT quote(min(b) OVER ()), quote(max(b) OVER (ORDER BY k)) FROM g`, `1.0|1 1.0|2 1.0|3 1.0|3 1.0|3 1.0|4`},
		{`SELECT quote(lead(b) OVER (ORDER BY k)), quote(lag(b + 0) OVER (ORDER BY k)) FROM g`, `2.0|NULL 3.0|1.0 NULL|2.0 2.5|3.0 4.0|NULL NULL|2.5`},
		{`SELECT group_concat(b) OVER (ORDER BY k), group_concat(b, '|') OVER (ORDER BY k ROWS 1 PRECEDING) FROM g`, `1.0|1 1.0,2.0|1|2 1.0,2.0,3.0|2|3 1.0,2.0,3.0|3 1.0,2.0,3.0,2.5|2.5 1.0,2.0,3.0,2.5,4.0|2.5|4`},
		{`SELECT quote(b), quote(lag(b) OVER (ORDER BY k)) FROM g`, `1.0|NULL 2.0|1 3.0|2 NULL|3 2.5|NULL 4.0|2.5`},
		{`SELECT quote(b), quote(row_number() OVER (PARTITION BY b)) FROM g`, `NULL|1 1.0|1 2.0|1 2.5|1 3.0|1 4.0|1`},
		{`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER (ORDER BY g.k)), quote(sum(b) OVER (ORDER BY rowid)) FROM g`, `1|1|1 2|1|3 3|1|6 3|1|6 3|1|8.5 4|1|12.5`},
		{`SELECT quote(max(b) OVER (ORDER BY k)), quote(min(b) OVER (ORDER BY k ROWS UNBOUNDED PRECEDING)) FROM g`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`SELECT quote(lag(a, 1, b) OVER (ORDER BY k)), quote(first_value(b) OVER (PARTITION BY p)) FROM g`, `1.0|1 1|1 2|3 3|3 NULL|3 2.5|4`},
		{`SELECT quote(max(coalesce(b, a)) OVER (ORDER BY k)), quote(min(ifnull(b, 0)) OVER ()) FROM g`, `1.0|0 2.0|0 3.0|0 3.0|0 3.0|0 4.0|0`},
		{`SELECT quote(max(b) OVER (ORDER BY k)), json_group_array(b) OVER () FROM g`, `1.0|[1.0,2.0,3.0,null,2.5,4.0] 2.0|[1.0,2.0,3.0,null,2.5,4.0] 3.0|[1.0,2.0,3.0,null,2.5,4.0] 3.0|[1.0,2.0,3.0,null,2.5,4.0] 3.0|[1.0,2.0,3.0,null,2.5,4.0] 4.0|[1.0,2.0,3.0,null,2.5,4.0]`},
		// like(pattern, x): the pattern's window is resolved first, so it is
		// the outer one.
		{`SELECT CASE WHEN quote(max(b) OVER (ORDER BY k)) LIKE quote(min(b) OVER ()) THEN 'eq' ELSE quote(max(b) OVER (ORDER BY k)) || '/' || quote(min(b) OVER ()) END FROM g`, `1/1.0 2/1.0 3/1.0 3/1.0 3/1.0 4/1.0`},
		{`SELECT quote(max(y/2) OVER (ORDER BY k)) FROM v`, `0.5 1.0 1.5 1.5 1.5 2.0`},
		// The GROUP BY sorts, so its min(b) reads as a REAL, as C's sorter
		// reads it.
		{`SELECT quote(min(min(b)) OVER ()) FROM g GROUP BY p`, `1.0 1.0 1.0`},
	} {
		_, rows, err := p.Query(tc.q)
		if err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		got := make([]string, len(rows))
		for i, r := range rows {
			cells := make([]string, len(r))
			for j, v := range r {
				cells[j] = string(v.S)
				if v.Typ == Null {
					cells[j] = "NULL"
				}
			}
			got[i] = strings.Join(cells, "|")
		}
		if g := strings.Join(got, " "); g != tc.want {
			t.Errorf("%s:\n got  %s\n want %s", tc.q, g, tc.want)
		}
	}
	// What C reads there is not known: y is not REAL, so outside the innermost
	// sub-select y/2 computes over the integer the buffer holds (0, not 0.5);
	// a subquery's value does not come through a buffer column of this query.
	for _, q := range []string{
		`SELECT quote(max(y/2) OVER (ORDER BY k)), quote(min(y) OVER ()) FROM v`,
		`SELECT quote(max(y/2) OVER (ORDER BY k)), count(*) OVER () FROM v`,
		`SELECT quote(lag((SELECT b FROM g g2 WHERE g2.k=g.k)) OVER (ORDER BY k)), quote(min(b) OVER ()) FROM g`,
	} {
		if _, rows, err := p.Query(q); !errors.Is(err, errVDBEUnsupported) {
			t.Errorf("%s: got %v, %v; want a decline", q, rows, err)
		}
	}
}
