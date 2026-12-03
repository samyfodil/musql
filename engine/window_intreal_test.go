package engine

import (
	"errors"
	"strings"
	"testing"
)

// TestWindowIntRealOperands holds a window function's operands over a REAL
// VIRTUAL generated column's integral values (MEM_IntReal) to C's answers,
// measured against C SQLite 3.53.3. An operand reads the FROM clause as it is
// in the innermost window sub-select, and through a buffer in any other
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
		// A subquery's LIMIT moves onto a SELECT that is no arm of a compound
		// (restriction (15)), which flattens it.
		{`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM (SELECT k, coalesce(b,0) y FROM g LIMIT 10) v`, `0.5/6 1.0/6 1.5/6 0/6 1.25/6 2.0/6`},
		// like(pattern, x): the pattern's window is resolved first, so it is
		// the outer one.
		{`SELECT CASE WHEN quote(max(b) OVER (ORDER BY k)) LIKE quote(min(b) OVER ()) THEN 'eq' ELSE quote(max(b) OVER (ORDER BY k)) || '/' || quote(min(b) OVER ()) END FROM g`, `1/1.0 2/1.0 3/1.0 3/1.0 3/1.0 4/1.0`},
		// Two windows are told apart by what C's parser makes of their terms.
		{`SELECT quote(max(b) OVER (ORDER BY abs(k))), quote(min(b) OVER (ORDER BY abs(k))) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(max(b) OVER (ORDER BY abs(k))), quote(min(b) OVER (ORDER BY abs(p))) FROM g`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		// An ORDER BY term standing for a result column is a copy of it,
		// whose window C computes a second time, one sub-select further in,
		// and the sorter hands back as that column.
		{`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb`, `1|1.0 2|1.0 3|1.0 3|1.0 3|1.0 4|1.0`},
		{`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY 1`, `1|1.0 2|1.0 3|1.0 3|1.0 3|1.0 4|1.0`},
		{`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY quote(max(b) OVER (ORDER BY k))`, `1|1.0 2|1.0 3|1.0 3|1.0 3|1.0 4|1.0`},
		{`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY quote(max(b) OVER (ORDER BY k)) || ''`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(max(b) OVER (ORDER BY k)) || '' x, quote(min(b) OVER ()) FROM g ORDER BY mb`, `1|1.0|1.0 2|2.0|1.0 3|3.0|1.0 3|3.0|1.0 3|3.0|1.0 4|4.0|1.0`},
		{`SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn, quote(lag(b) OVER (ORDER BY k)) lb FROM g ORDER BY min(b) OVER (ORDER BY k DESC), mb`, `1|1.0|NULL 2|1.0|1.0 3|1.0|2.0 3|1.0|3.0 3|1.0|NULL 4|1.0|2.5`},
		{`SELECT quote(max(y/2) OVER (ORDER BY k)) mb, quote(min(y) OVER ()) FROM v ORDER BY mb`, `0.5|0 1.0|0 1.5|0 1.5|0 1.5|0 2.0|0`},
		// A view C flattens into the innermost sub-select reads as its
		// expressions do there, and through the buffer anywhere else: y, not
		// REAL, comes back the integer its record holds, so y/2 is 0.
		{`SELECT quote(max(y/2) OVER (ORDER BY k)) FROM v`, `0.5 1.0 1.5 1.5 1.5 2.0`},
		{`SELECT quote(max(y/2) OVER (ORDER BY k)), quote(min(y) OVER ()) FROM v`, `0|0 1|0 1|0 1|0 1.25|0 2|0`},
		{`SELECT quote(max(y/2) OVER (ORDER BY k)), quote(count(*) OVER ()) FROM v`, `0|6 1|6 1|6 1|6 1.25|6 2|6`},
		{`SELECT quote(max(x) OVER (ORDER BY k)), quote(min(x) OVER ()) FROM v`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`SELECT quote(min(y) OVER ()), quote(max(y) OVER (ORDER BY k)), quote(max(x/2) OVER (ORDER BY k)), quote(max(y/2) OVER (ORDER BY k)) FROM v`, `0|1|0.5|0.5 0|2|1.0|1.0 0|3|1.5|1.5 0|3|1.5|1.5 0|3|1.5|1.5 0|4|2.0|2.0`},
		{`SELECT quote(lag(y) OVER (ORDER BY k)), quote(x), quote(y) FROM v`, `NULL|1.0|1 1|2.0|2 2|3.0|3 3|NULL|0 0|2.5|2.5 2.5|4.0|4`},
		// A subquery C runs as a co-routine keeps the OP_RealAffinity after
		// a REAL column's read; a materialized one is read out of a record.
		{`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(y/2) OVER ()) FROM (SELECT DISTINCT k, coalesce(b,0) y, b z FROM g)`, `NULL|NULL|NULL 1|1.0|0.5 2|2.0|1.0 3|3.0|1.5 0|NULL|0 2.5|2.5|1.25`},
		{`WITH c AS MATERIALIZED (SELECT k, coalesce(b, 0) y, b z FROM g) SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(y/2) OVER ()) FROM c`, `NULL|NULL|NULL 1|1.0|0 2|2.0|1 3|3.0|1 0|NULL|0 2.5|2.5|1.25`},
		{`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()) FROM (SELECT k, coalesce(b,0) y, b z FROM g LIMIT 10)`, `NULL|NULL 1|1 2|2 3|3 0|NULL 2.5|2.5`},
		// A subquery's value is not a column of the buffer below; the column
		// of this query it names is.
		{`SELECT quote(lag((SELECT b FROM g g2 WHERE g2.k=g.k)) OVER (ORDER BY k)), quote(min(b) OVER ()) FROM g`, `NULL|1 1|1 2|1 3|1 NULL|1 2.5|1`},
		{`SELECT quote(lag((SELECT g.b)) OVER (ORDER BY k)), quote(min(b) OVER ()) FROM g`, `NULL|1 1.0|1 2.0|1 3.0|1 NULL|1 2.5|1`},
		{`SELECT quote(lag((SELECT g.b)) OVER (ORDER BY k)) FROM g`, `NULL 1 2 3 NULL 2.5`},
		// An enclosing query's column is lifted too.
		{`SELECT (SELECT quote(max(g.b) OVER ()) || quote(min(g.b) OVER (ORDER BY k)) FROM g g2 LIMIT 1) FROM g`, `1.01 2.02 3.03 NULLNULL 2.52.5 4.04`},
		// The select list reads an enclosing query's column, and a join's
		// merged one, through the buffer; a subquery of it reads the
		// enclosing query's column where it is.
		{`SELECT (SELECT quote(g.b) || '/' || quote(count(*) OVER ()) FROM g g2 LIMIT 1) FROM g`, `1.0/6 2.0/6 3.0/6 NULL/6 2.5/6 4.0/6`},
		{`SELECT (SELECT quote((SELECT g.b)) || '/' || quote(g.b) || '/' || quote(count(*) OVER ()) FROM g g2 LIMIT 1) FROM g`, `1.0/1.0/6 2.0/2.0/6 3.0/3.0/6 NULL/NULL/6 2.5/2.5/6 4.0/4.0/6`},
		{`SELECT quote(b), quote(count(*) OVER ()) FROM g JOIN g g2 USING(k, b)`, `1.0|5 2.0|5 3.0|5 2.5|5 4.0|5`},
		// The GROUP BY sorts, so its min(b) reads as a REAL, as C's sorter
		// reads it; one that does not sort hands the window the value itself.
		{`SELECT quote(min(min(b)) OVER ()) FROM g GROUP BY p`, `1.0 1.0 1.0`},
		{`SELECT quote(lag(b) OVER (ORDER BY k)), quote(b), quote(max(b)) FROM g GROUP BY k`, `NULL|1.0|1 1|2.0|2 2|3.0|3 3|NULL|NULL NULL|2.5|2.5 2.5|4.0|4`},
		{`SELECT quote(lag(max(b)) OVER (ORDER BY k)), quote(first_value(b) OVER ()), quote(first_value(max(b)) OVER (ORDER BY k DESC)) FROM g GROUP BY k`, `NULL|4.0|4 1|4.0|4 2|4.0|4 3|4.0|4 NULL|4.0|4 2.5|4.0|4`},
		// Two windows are one where every token C compares by its spelling
		// is the same: a REAL literal's, an integer's past 32 bits, a CAST's
		// type name as written (a quoted one unquoted, a digit separator
		// dropped).
		{`SELECT quote(max(b) OVER (ORDER BY k+0.5)), quote(min(b) OVER (ORDER BY k+0.5)) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(max(b) OVER (ORDER BY k+0.5)), quote(min(b) OVER (ORDER BY k+.5)) FROM g`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`SELECT quote(max(b) OVER (ORDER BY k+1e0)), quote(min(b) OVER (ORDER BY k+1E0)) FROM g`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`SELECT quote(max(b) OVER (ORDER BY k+1_6.5)), quote(min(b) OVER (ORDER BY k+16.5)) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(max(b) OVER (ORDER BY k+4294967296)), quote(min(b) OVER (ORDER BY k+4294967296)) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(max(b) OVER (ORDER BY k+4294967296)), quote(min(b) OVER (ORDER BY k+0x100000000)) FROM g`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`SELECT quote(max(b) OVER (ORDER BY k RANGE BETWEEN 1.5 PRECEDING AND CURRENT ROW)), quote(min(b) OVER (ORDER BY k RANGE BETWEEN 1.5 PRECEDING AND CURRENT ROW)) FROM g`, `1|1 2|1 3|2 3|3 2.5|2.5 4|2.5`},
		{`SELECT quote(max(b) OVER (ORDER BY k RANGE BETWEEN 1.5 PRECEDING AND CURRENT ROW)), quote(min(b) OVER (ORDER BY k RANGE BETWEEN 1.50 PRECEDING AND CURRENT ROW)) FROM g`, `1.0|1 2.0|1 3.0|2 3.0|3 2.5|2.5 4.0|2.5`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS INT))), quote(min(b) OVER (ORDER BY CAST(k AS INT))) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS INT))), quote(min(b) OVER (ORDER BY CAST(k AS int))) FROM g`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS INT))), quote(min(b) OVER (ORDER BY CAST(k AS "INT"))) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS BIG INT))), quote(min(b) OVER (ORDER BY CAST(k AS BIG  INT))) FROM g`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS VARCHAR(10)))), quote(min(b) OVER (ORDER BY CAST(k AS VARCHAR(10)))) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS VARCHAR(10)))), quote(min(b) OVER (ORDER BY CAST(k AS VARCHAR (10)))) FROM g`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		// An enclosing query's view C flattened is its expressions by the
		// time the window query is coded, and their columns are lifted: y is
		// coalesce(b, 0) over a REAL b.
		{`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM v`, `0.5/6 1.0/6 1.5/6 0/6 1.25/6 2.0/6`},
		{`SELECT (SELECT quote(max(v.y/2) OVER ()) || min(k) OVER (ORDER BY k) FROM g LIMIT 1) FROM v`, `0.51 1.01 1.51 01 1.251 2.01`},
		{`SELECT (SELECT quote(max(v.y) OVER ()) || '/' || quote(min(v.y) OVER (ORDER BY k)) || '/' || quote(v.y) FROM g LIMIT 1) FROM v`, `1.0/1/1.0 2.0/2/2.0 3.0/3/3.0 0/0/0 2.5/2.5/2.5 4.0/4/4.0`},
		{`SELECT (SELECT quote(max(v.y) OVER (PARTITION BY v.y)) || '/' || quote(min(v.y) OVER (ORDER BY v.y, k)) || '/' || quote(v.x) FROM g LIMIT 1) FROM v`, `1.0/1/1.0 2.0/2/2.0 3.0/3/3.0 0/0/NULL 2.5/2.5/2.5 4.0/4/4.0`},
		{`WITH c AS (SELECT k, ifnull(b, a) y FROM g WHERE k < 5) SELECT (SELECT quote(max(c.y) OVER ()) || '/' || quote(min(c.y) OVER (ORDER BY k)) || '/' || quote(c.y/2) FROM g LIMIT 1) FROM c`, `1.0/1/0.5 2.0/2/1.0 3.0/3/1.5 NULL/NULL/NULL`},
		{`SELECT (SELECT quote(max(w.y) OVER ()) || '/' || quote(min(w.y) OVER (ORDER BY k)) || '/' || quote(w.y/2) FROM g LIMIT 1) FROM g g0 JOIN (SELECT k, coalesce(b,0) y FROM g) w USING (k)`, `1.0/1/0.5 2.0/2/1.0 3.0/3/1.5 0/0/0 2.5/2.5/1.25 4.0/4/2.0`},
		// A UNION ALL under a window with keys is not flattened (the
		// sub-select's ORDER BY terms are no result columns), and its arms
		// run one after the other.
		{`SELECT quote(lag(y/2) OVER (ORDER BY k)) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g)`, `NULL 0.5 1.0 1.5 0 1.25 2.0 0.5 1.0 1.5 0 1.25`},
		{`SELECT quote(lag(y) OVER (ORDER BY k)), quote(lag(z) OVER (ORDER BY k)), quote(lag(z/2) OVER (PARTITION BY k)) FROM (SELECT k, coalesce(b,0) y, b z FROM g UNION ALL SELECT k+10, coalesce(b,0), b FROM g)`, `NULL|NULL|NULL 1|1.0|NULL 2|2.0|NULL 3|3.0|NULL 0|NULL|NULL 2.5|2.5|NULL 4|4.0|NULL 1|1.0|NULL 2|2.0|NULL 3|3.0|NULL 0|NULL|NULL 2.5|2.5|NULL`},
		{`SELECT quote(lag(z) OVER (ORDER BY k)), quote(lag(z/2) OVER (ORDER BY k)) FROM (SELECT k, a z FROM g UNION ALL SELECT k+10, b FROM g)`, `NULL|NULL 1|0 2|1 3|1 NULL|NULL 2.5|1.25 4|2 1|0.5 2|1.0 3|1.5 NULL|NULL 2.5|1.25`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY k)), quote(lag(y) OVER (ORDER BY k)) FROM (SELECT k, y FROM v UNION ALL SELECT DISTINCT k+10, y FROM v UNION ALL VALUES (30, 1))`, `NULL|NULL 0.5|1 1.0|2 1.5|3 0|0 1.25|2.5 2.0|4 0.5|1 1.0|2 1.5|3 0|0 1.25|2.5 2.0|4`},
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
	// What C reads there is not known, so a MEM_IntReal reaching the operand
	// declines the row:
	//   - two windows that differ, if at all, in a type name C made of no
	//     token (an empty one);
	//   - a window whose rows C leaves in the order the window below sorted
	//     them, by a key that computes differently there;
	//   - an enclosing query's subquery column that is not REAL, where C
	//     does not flatten that subquery, or is not known to;
	//   - a compound subquery C may flatten (no window key stands in the
	//     way), or one beside another FROM item;
	//   - a result column an ORDER BY term stands for, where the sorter does
	//     not hand its copy back (DISTINCT, or rows that go to a table);
	//   - windows over the groups of a GROUP BY of several terms, whose
	//     order is not known to be C's (windowGroupOrderOpen).
	for _, q := range []string{
		`SELECT quote(max(b) OVER (ORDER BY CAST(k AS))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`,
		`SELECT quote(max(y) OVER (PARTITION BY y/2 > 1 ORDER BY k)), quote(lag(y) OVER (PARTITION BY y/2 > 1 ORDER BY k, p)) FROM v`,
		`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM (SELECT DISTINCT k, coalesce(b,0) y FROM g) v`,
		`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM g g0 LEFT JOIN v ON v.k=g0.k`,
		`SELECT (SELECT quote(max(w.y) OVER ()) || '/' || quote(min(w.y) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, y FROM v) w`,
		`SELECT quote(lag(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g)`,
		`SELECT quote(lag(y/2) OVER (ORDER BY c.k)) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c USING (k)`,
		`SELECT DISTINCT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb`,
		`SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb)`,
		`SELECT quote(lag(coalesce(b,0)) OVER (ORDER BY k)), quote(first_value(coalesce(b,0)/2) OVER ()), quote(coalesce(b,0)) FROM g GROUP BY coalesce(b,0), k`,
		`SELECT quote(first_value(b) OVER ()), quote(b) FROM g GROUP BY coalesce(b,0), k`,
		`SELECT quote(first_value(max(b)) OVER ()), quote(lag(b) OVER ()) FROM g GROUP BY p, k`,
		`SELECT quote(max(b) OVER (PARTITION BY p)), quote(max(max(b)) OVER (PARTITION BY p ORDER BY k)), quote(min(max(b)/2) OVER (PARTITION BY p ORDER BY k)) FROM g GROUP BY k, p`,
	} {
		if _, rows, err := p.Query(q); !errors.Is(err, errWindowIntReal) {
			t.Errorf("%s: got %v, %v; want a decline", q, rows, err)
		}
	}
}
