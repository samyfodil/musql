package engine

import (
	"errors"
	"path/filepath"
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
		// What C reads in the shapes that declined until #430 was closed:
		// an empty type name; a window whose sort C dropped, which takes its
		// partitions from the rows as the window below sorted them; an
		// enclosing query's subquery column C lifts whole (a subquery it
		// kept, an outer join's side) or through a chain of flattened ones;
		// a UNION ALL C does not flatten, read from its co-routine; an ORDER
		// BY term standing for a result column under DISTINCT, and in a lone
		// subquery whose rows C yields from a co-routine; and windows over
		// the groups of a GROUP BY of several terms that the rowid scan
		// delivers.
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(max(y) OVER (PARTITION BY y/2 > 1 ORDER BY k)), quote(lag(y) OVER (PARTITION BY y/2 > 1 ORDER BY k, p)) FROM v`, `1|NULL 2|1 2|2 3|NULL 2.5|3 4|2.5`},
		{`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM (SELECT DISTINCT k, coalesce(b,0) y FROM g) v`, `0/6 1/6 1/6 0/6 1.25/6 2/6`},
		{`SELECT (SELECT quote(v.y/2) || '/' || count(*) OVER () FROM g LIMIT 1) FROM g g0 LEFT JOIN v ON v.k=g0.k`, `0/6 1/6 1/6 0/6 1.25/6 2/6`},
		{`SELECT (SELECT quote(max(w.y) OVER ()) || '/' || quote(min(w.y) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, y FROM v) w`, `1.0/1 2.0/2 3.0/3 0/0 2.5/2.5 4.0/4`},
		{`SELECT quote(lag(y/2) OVER ()) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g)`, `NULL 0.5 1.0 1.5 0 1.25 2.0 0.5 1.0 1.5 0 1.25`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k)) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c USING (k)`, `NULL 0.5 1.0 1.5 0 1.25`},
		{`SELECT DISTINCT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb`, `1.0|1.0 2.0|1.0 3.0|1.0 4.0|1.0`},
		{`SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb)`, `1|1.0 2|1.0 3|1.0 3|1.0 3|1.0 4|1.0`},
		{`SELECT quote(lag(coalesce(b,0)) OVER (ORDER BY k)), quote(first_value(coalesce(b,0)/2) OVER ()), quote(coalesce(b,0)) FROM g GROUP BY coalesce(b,0), k`, `NULL|0.5|1.0 1.0|0.5|2.0 2.0|0.5|3.0 3.0|0.5|0 0|0.5|2.5 2.5|0.5|4.0`},
		{`SELECT quote(first_value(b) OVER ()), quote(b) FROM g GROUP BY coalesce(b,0), k`, `1|1.0 1|2.0 1|3.0 1|NULL 1|2.5 1|4.0`},
		{`SELECT quote(first_value(max(b)) OVER ()), quote(lag(b) OVER ()) FROM g GROUP BY p, k`, `1|NULL 1|1 1|2 1|3 1|NULL 1|2.5`},
		{`SELECT quote(max(b) OVER (PARTITION BY p)), quote(max(max(b)) OVER (PARTITION BY p ORDER BY k)), quote(min(max(b)/2) OVER (PARTITION BY p ORDER BY k)) FROM g GROUP BY k, p`, `2.0|1|0.5 2.0|2|0.5 3.0|3|1.5 3.0|3|1.5 3.0|3|1.25 4.0|4|2.0`},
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
}

// TestWindowIntRealSubSelects holds more of what C's nest of window
// sub-selects makes of such a value, measured against C SQLite 3.53: on the
// file and in a session.
//
// Some of it shows on any table. Two windows of the same keys and different
// frames are two sub-selects (sqlite3WindowCompare), so a window written
// between lag() and first_value() over one ORDER BY sees the rows as the
// inner one sorted them. A GROUP BY of several terms holding the rowid is
// delivered by the rowid scan, in its order. A GROUP BY ordinal names the
// statement's own result column. An ORDER BY that begins the first window's
// keys is dropped, and the rows leave as that window left them.
func TestWindowIntRealSubSelects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.musq")
	buildDB(t, path,
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE VIEW v AS SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`CREATE VIEW vd AS SELECT DISTINCT k, b x, coalesce(b,0) y, p FROM g`,
		`CREATE VIEW vl AS SELECT k, b x, coalesce(b,0) y, p FROM g LIMIT 10`,
		`CREATE VIEW vv AS SELECT k, x, y, p FROM v`,
		`CREATE VIEW w1 AS SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb`,
		`CREATE TABLE t2(a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, c)`,
		`INSERT INTO t2(a,c) VALUES (7,1),(8,'x')`,
		`CREATE VIEW vb AS SELECT b x, c y FROM t2`,
		`CREATE VIEW vc AS SELECT b x, CAST(c AS BLOB) y FROM t2`,
		`CREATE TABLE h(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO h(k,a,p) VALUES (1,3,2),(2,1,1),(3,7,1),(4,2,3),(5,NULL,1),(6,1.5,2)`,
	)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	for _, tc := range []struct{ q, want string }{
		{`SELECT (SELECT quote(max(v.y/2) OVER ()) || '/' || quote(min(v.y) OVER (ORDER BY k)) || '/' || quote(v.y) || '/' || quote(v.x)  FROM g LIMIT 1) FROM (SELECT DISTINCT k, coalesce(b,0) y, b x FROM g) v`, `0/1/1/1.0 1/2/2/2.0 1/3/3/3.0 0/0/0/NULL 1.25/2.5/2.5/2.5 2/4/4/4.0`},
		{`SELECT (SELECT quote(max(v.y/2) OVER ()) || '/' || quote(min(v.y) OVER (ORDER BY k)) || '/' || quote(v.y) || '/' || quote(v.x)  FROM g LIMIT 1) FROM g g0 LEFT JOIN (SELECT DISTINCT k, coalesce(b,0) y, b x FROM g) v USING (k)`, `0/1/1/1.0 1/2/2/2.0 1/3/3/3.0 0/0/0/NULL 1.25/2.5/2.5/2.5 2/4/4/4.0`},
		{`SELECT (SELECT quote(lag(v.y/2) OVER ()) || '/' || quote(v.y)  FROM g LIMIT 1 OFFSET 1) FROM g g0 LEFT JOIN v ON v.k=g0.k`, `0.5/1 1.0/2 1.5/3 0/0 1.25/2.5 2.0/4`},
		{`SELECT (SELECT quote((SELECT v.y/2)) || '/' || count(*) OVER () FROM g LIMIT 1) FROM (SELECT DISTINCT k, coalesce(b,0) y FROM g) v`, `0.5/6 1.0/6 1.5/6 0/6 1.25/6 2.0/6`},
		{`SELECT (SELECT quote(max(w.y) OVER ()) || '/' || quote(min(w.y) OVER (ORDER BY k)) || '/' || quote(w.y/2) FROM g LIMIT 1) FROM (SELECT * FROM v) w`, `1.0/1/0.5 2.0/2/1.0 3.0/3/1.5 0/0/0 2.5/2.5/1.25 4.0/4/2.0`},
		{`SELECT (SELECT quote(max(w.z) OVER ()) || '/' || quote(min(w.z) OVER (ORDER BY k)) || '/' || quote(w.z/2) FROM g LIMIT 1) FROM (SELECT k, y z FROM (SELECT k, y FROM v)) w`, `1.0/1/0.5 2.0/2/1.0 3.0/3/1.5 0/0/0 2.5/2.5/1.25 4.0/4/2.0`},
		{`SELECT (SELECT quote(max(w.z) OVER ()) || '/' || quote(min(w.z) OVER (ORDER BY k)) || '/' || quote(w.z/2) FROM g LIMIT 1) FROM (SELECT k, y z FROM (SELECT k, y FROM v) ORDER BY k DESC) w`, `4/4/2 2.5/2.5/1.25 0/0/0 3/3/1 2/2/1 1/1/0`},
		{`SELECT (SELECT quote(max(w.y) OVER ()) || '/' || quote(min(w.y) OVER (ORDER BY k)) FROM g LIMIT 1), count(*) FROM (SELECT k, y FROM v) w`, `1/1|6`},
		{`SELECT (SELECT quote(max(w.y) OVER ()) || '/' || quote(min(w.y) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, y FROM v) w GROUP BY k`, `1/1 2/2 3/3 0/0 2.5/2.5 4/4`},
		{`SELECT DISTINCT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY 1 DESC`, `4.0|1.0 3.0|1.0 2.0|1.0 1.0|1.0`},
		{`SELECT DISTINCT quote(max(b) OVER (ORDER BY k)) mb, quote(lag(b) OVER (ORDER BY k)) FROM g ORDER BY mb`, `1.0|NULL 2.0|1.0 3.0|2.0 3.0|3.0 3.0|NULL 4.0|2.5`},
		{`SELECT DISTINCT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()), quote(lag(b) OVER (ORDER BY k DESC)) FROM g ORDER BY 3, 1`, `1.0|1.0|2.0 3.0|1.0|2.5 2.0|1.0|3.0 3.0|1.0|4.0 3.0|1.0|NULL 4.0|1.0|NULL`},
		{`SELECT DISTINCT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb DESC LIMIT 3`, `4.0|1.0 3.0|1.0 2.0|1.0`},
		{`SELECT count(*), group_concat(mb) FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb)`, `6|1,2,3,3,3,4`},
		{`SELECT quote(mb/2), quote(mn/2) FROM (SELECT max(b) OVER (ORDER BY k) mb, min(b) OVER () mn FROM g ORDER BY mb)`, `0|0.5 1|0.5 1|0.5 1|0.5 1|0.5 2|0.5`},
		{`SELECT * FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) FROM g ORDER BY mb) UNION ALL SELECT 1, 2`, `1|1.0 2|1.0 3|1.0 3|1.0 3|1.0 4|1.0 1|2`},
		{`SELECT quote(lag(b) OVER ()), quote(lag(-p) OVER ()), quote(first_value(max(b)) OVER (ORDER BY -p)), k, p FROM g GROUP BY -p, k`, `NULL|NULL|4|6|3 4.0|-3|4|3|2 3.0|-2|4|4|2 NULL|-2|4|5|2 2.5|-2|4|1|1 1.0|-1|4|2|1`},
		{`SELECT quote(lag(coalesce(b,0)) OVER ()), quote(lag(coalesce(b,0)) OVER (ORDER BY p)), quote(coalesce(b,0)), quote(coalesce(b,0)/2), k, p FROM g GROUP BY k, coalesce(b,0)`, `NULL|NULL|1.0|0.5|1|1 1.0|1|2.0|1.0|2|1 2.0|2|3.0|1.5|3|2 3.0|3|0|0|4|2 0|0|2.5|1.25|5|2 2.5|2.5|4.0|2.0|6|3`},
		{`SELECT quote(lag(b) OVER ()), quote(b), quote(max(b)), k, p FROM g GROUP BY p, k HAVING count(*) > 0`, `NULL|1.0|1|1|1 1|2.0|2|2|1 2|3.0|3|3|2 3|NULL|NULL|4|2 NULL|2.5|2.5|5|2 2.5|4.0|4|6|3`},
		{`SELECT quote(first_value(max(b)) OVER ()), quote(lag(b) OVER ()), k, p FROM g GROUP BY b, p`, `NULL|NULL|4|2 NULL|NULL|1|1 NULL|1.0|2|1 NULL|2.0|5|2 NULL|2.5|3|2 NULL|3.0|6|3`},
		{`SELECT quote(lag(b) OVER ()), quote(b), quote(sum(b)), p FROM g GROUP BY b > 2, p`, `NULL|NULL|NULL|2 NULL|1.0|3.0|1 1.0|3.0|5.5|2 3.0|4.0|4.0|3`},
		{`SELECT (SELECT quote(lag(g.b) OVER ()) || '/' || quote(g.b) || quote(lag(max(g2.b)) OVER (ORDER BY g2.k)) FROM g g2 GROUP BY g2.k LIMIT 1 OFFSET 1) FROM g`, `1.0/1.01 2.0/2.01 3.0/3.01 NULL/NULL1 2.5/2.51 4.0/4.01`},
		{`SELECT (SELECT quote(lag(g.b) OVER ()) || '/' || quote(g.b) FROM g g2 GROUP BY g2.p, g2.k LIMIT 1 OFFSET 1) FROM g`, `1/1.0 2/2.0 3/3.0 NULL/NULL 2.5/2.5 4/4.0`},
		{`SELECT (SELECT quote(lag(g.b) OVER ()) || '/' || quote(lag(max(g2.b)) OVER (ORDER BY g2.k)) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1) FROM g`, `1.0/2.0 2.0/2.0 3.0/2.0 NULL/2.0 2.5/2.0 4.0/2.0`},
		{`SELECT (SELECT quote(lag(g.b) OVER ()) || '/' || quote(g.b) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1) FROM g`, `1/1.0 2/2.0 3/3.0 NULL/NULL 2.5/2.5 4/4.0`},
		{`SELECT (SELECT quote(v.y) || '/' || quote(lag(v.y) OVER ()) || '/' || quote(lag(v.x) OVER (ORDER BY g2.p)) || count(*) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1) FROM v`, `1.0/1.0/13 2.0/2.0/23 3.0/3.0/33 0/0/NULL3 2.5/2.5/2.53 4.0/4.0/43`},
		{`SELECT (SELECT quote(v.y) || '/' || quote(lag(v.y) OVER ()) || '/' || quote(lag(v.x) OVER (ORDER BY g2.p)) || count(*) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1) FROM (SELECT DISTINCT * FROM v) v`, `1/1/1.03 2/2/2.03 3/3/3.03 0/0/NULL3 2.5/2.5/2.53 4/4/4.03`},
		{`SELECT (SELECT quote(g.b) || '/' || quote(lag(g.b) OVER ()) || '/' || quote(lag(g.b) OVER (ORDER BY g2.p)) || count(*) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1) FROM g LEFT JOIN g g3 USING (k)`, `1.0/1.0/13 2.0/2.0/23 3.0/3.0/33 NULL/NULL/NULL3 2.5/2.5/2.53 4.0/4.0/43`},
		{`SELECT (SELECT quote(lag(v.x) OVER ()) || '/' || quote(v.x) || count(*) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1) FROM (SELECT DISTINCT * FROM v) v`, `1.0/1.03 2.0/2.03 3.0/3.03 NULL/NULL3 2.5/2.53 4.0/4.03`},
		{`SELECT (SELECT quote(lag(v.x) OVER ()) || '/' || quote(lag(v.x) OVER (ORDER BY g2.p)) || count(*) FROM g g2 GROUP BY g2.p, g2.k LIMIT 1 OFFSET 1) FROM (SELECT DISTINCT * FROM v) v`, `1.0/1.01 2.0/2.01 3.0/3.01 NULL/NULL1 2.5/2.51 4.0/4.01`},
		{`SELECT quote(lag(y) OVER ()), quote(lag(z) OVER ()), quote(lag(z/2) OVER ()), quote(y), quote(z) FROM (SELECT k, coalesce(b,0) y, b z FROM g UNION ALL SELECT k+10, coalesce(b,0), b FROM g)`, `NULL|NULL|NULL|1|1.0 1|1.0|0.5|2|2.0 2|2.0|1.0|3|3.0 3|3.0|1.5|0|NULL 0|NULL|NULL|2.5|2.5 2.5|2.5|1.25|4|4.0 4|4.0|2.0|1|1.0 1|1.0|0.5|2|2.0 2|2.0|1.0|3|3.0 3|3.0|1.5|0|NULL 0|NULL|NULL|2.5|2.5 2.5|2.5|1.25|4|4.0`},
		{`SELECT quote(lag(z) OVER ()), quote(z), quote(z/2) FROM (SELECT k, a z FROM g UNION ALL SELECT k+10, b FROM g)`, `NULL|1|0 1|2|1 2|3|1 3|NULL|NULL NULL|2.5|1.25 2.5|4|2 4|1|0 1|2|1 2|3|1 3|NULL|NULL NULL|2.5|1.25 2.5|4|2`},
		{`SELECT quote(lag(y/2) OVER ()), quote(y) FROM (SELECT k, y FROM v UNION ALL SELECT k+10, y FROM v) WHERE k > 2`, `NULL|3 1.5|0 0|2.5 1.25|4 2.0|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4`},
		{`SELECT quote(lag(y/2) OVER ()), quote(y), count(*) OVER () FROM (SELECT k, y FROM v UNION ALL SELECT k+10, y FROM v UNION ALL SELECT k+20, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g)`, `NULL|1|18 0|2|18 1|3|18 1|0|18 0|2.5|18 1.25|4|18 2|1|18 0|2|18 1|3|18 1|0|18 0|2.5|18 1.25|4|18 2|1|18 0|2|18 1|3|18 1|NULL|18 NULL|2.5|18 1.25|4|18`},
		{`SELECT quote(lag(y/2) OVER ()), quote(y) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, a FROM g)`, `NULL|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4 2.0|1 0|2 1|3 1|NULL NULL|2.5 1.25|4`},
		{`SELECT quote(lag(y/2) OVER ()), quote(y) FROM (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, 5 FROM g)`, `NULL|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4 2.0|5 2|5 2|5 2|5 2|5 2|5`},
		{`SELECT quote(lag(coalesce(z,0)) OVER ()), quote(lag(z) OVER ()), quote(first_value(z) OVER ()), quote(sum(z) OVER ()), quote(max(z) OVER ()), quote(z), quote(z/2) FROM (SELECT k, b z FROM g UNION ALL SELECT k, b FROM g)`, `NULL|NULL|1|25.0|4|1.0|0.5 1.0|1.0|1|25.0|4|2.0|1.0 2.0|2.0|1|25.0|4|3.0|1.5 3.0|3.0|1|25.0|4|NULL|NULL 0|NULL|1|25.0|4|2.5|1.25 2.5|2.5|1|25.0|4|4.0|2.0 4.0|4.0|1|25.0|4|1.0|0.5 1.0|1.0|1|25.0|4|2.0|1.0 2.0|2.0|1|25.0|4|3.0|1.5 3.0|3.0|1|25.0|4|NULL|NULL 0|NULL|1|25.0|4|2.5|1.25 2.5|2.5|1|25.0|4|4.0|2.0`},
		{`SELECT quote(lag((SELECT z)) OVER ()), quote(lag(z+0) OVER ()), quote((SELECT z)), quote(z), quote(lag(y) OVER ()), quote(y) FROM (SELECT k, a, b z, coalesce(b, 0) y FROM g UNION ALL SELECT k, a, b, ifnull(b, 1) FROM g WHERE k < 4)`, `NULL|NULL|1.0|1.0|NULL|1 1|1.0|2.0|2.0|1|2 2|2.0|3.0|3.0|2|3 3|3.0|NULL|NULL|3|0 NULL|NULL|2.5|2.5|0|2.5 2.5|2.5|4.0|4.0|2.5|4 4|4.0|1.0|1.0|4|1 1|1.0|2.0|2.0|1|2 2|2.0|3.0|3.0|2|3`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()), quote(z), quote(y) FROM (SELECT k, y, x z FROM v UNION ALL SELECT k, y, x FROM v)`, `NULL|NULL|1.0|1 0.5|1|2.0|2 1.0|2|3.0|3 1.5|3|NULL|0 0|NULL|2.5|2.5 1.25|2.5|4.0|4 2.0|4|1.0|1 0.5|1|2.0|2 1.0|2|3.0|3 1.5|3|NULL|0 0|NULL|2.5|2.5 1.25|2.5|4.0|4`},
		{`SELECT quote(lag(y/2) OVER (ORDER BY c.k)) FROM g JOIN (SELECT k, coalesce(b,0) y FROM g UNION ALL SELECT k+10, coalesce(b,0) FROM g) c USING (k)`, `NULL 0.5 1.0 1.5 0 1.25`},
		{`SELECT (SELECT quote(max(w.s) OVER ()) || '/' || quote(min(w.s) OVER (ORDER BY k)) FROM g LIMIT 1) FROM (SELECT k, b s FROM g UNION ALL SELECT k, (SELECT b FROM g g2 WHERE g2.k=g.k) FROM g) w`, `1.0/1 2.0/2 3.0/3 NULL/NULL 2.5/2.5 4.0/4 1/1 2/2 3/3 NULL/NULL 2.5/2.5 4/4`},
		{`SELECT quote(lag(y/2) OVER ()), quote(y) FROM (SELECT k, y FROM v UNION ALL SELECT k+10, y FROM v), g g2 WHERE g2.k = 1`, `NULL|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4 2.0|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4`},
		{`SELECT quote(sum(y) OVER (ORDER BY y/2)), quote(lag(y) OVER (ORDER BY y/2, k DESC)), k, quote(y) FROM v`, `1|NULL|4|0 1|0|1|1 3|1|2|2 5.5|2|5|2.5 8.5|2.5|3|3 12.5|3|6|4`},
		{`SELECT quote(sum(y) OVER (ORDER BY y/2 DESC)), quote(lag(y) OVER (ORDER BY y/2 DESC, k DESC)), k, quote(y) FROM v`, `4|NULL|6|4 7|4|3|3 9.5|3|5|2.5 11.5|2.5|2|2 12.5|2|1|1 12.5|1|4|0`},
		{`SELECT quote(sum(y) OVER (ORDER BY y/2 > 1)), quote(lag(y) OVER (ORDER BY y/2 > 1, k DESC)), quote(first_value(y/2) OVER (ORDER BY y/2 > 1, k DESC, p)), k, quote(y) FROM v`, `3|NULL|0|4|0 3|0|0|2|2 3|2|0|1|1 9.5|1|0|6|4 9.5|4|0|5|2.5 12.5|2.5|0|3|3`},
		{`SELECT quote(sum(y) OVER (PARTITION BY y/2 > 1)), quote(lag(y) OVER (PARTITION BY y/2 > 1 ORDER BY k DESC)), count(*) OVER (), k, quote(y) FROM v`, `6|NULL|6|4|0 6|0|6|3|3 6|3|6|2|2 6|2|6|1|1 6.5|NULL|6|6|4 6.5|4|6|5|2.5`},
		{`SELECT count(*) OVER (), quote(sum(y) OVER (PARTITION BY y/2 > 1)), quote(lag(y) OVER (PARTITION BY y/2 > 1 ORDER BY k DESC)), k, quote(y) FROM v`, `6|3|NULL|4|0 6|3|0|2|2 6|3|2|1|1 6|6.5|NULL|6|4 6|6.5|4|5|2.5 6|3|2.5|3|3`},
		{`SELECT quote(sum(y) OVER (PARTITION BY y/2 > 1)), quote(lag(y) OVER (PARTITION BY y/2 > 1 ORDER BY k DESC)), k, quote(y) FROM v ORDER BY y/2 > 1`, `3|NULL|4|0 3|0|2|2 3|2|1|1 6.5|NULL|6|4 6.5|4|5|2.5 3|2.5|3|3`},
		{`SELECT quote(sum(b) OVER (PARTITION BY b/2 > 1)), quote(lag(b) OVER (PARTITION BY b/2 > 1 ORDER BY k DESC)), k, quote(b) FROM g`, `NULL|NULL|4|NULL 3.0|NULL|2|2.0 3.0|2|1|1.0 9.5|NULL|6|4.0 9.5|4|5|2.5 9.5|2.5|3|3.0`},
		{`SELECT quote(sum(y) OVER (PARTITION BY p ORDER BY y/2)), quote(lag(y) OVER (PARTITION BY p ORDER BY y/2, k)), quote(first_value(y) OVER (PARTITION BY p ORDER BY y/2, k, a)), k, quote(y) FROM v JOIN g USING (k, p)`, `1|NULL|1|1|1 3|1|1|2|2 0|NULL|0|4|0 2.5|0|0|5|2.5 5.5|2.5|0|3|3 4|NULL|4|6|4`},
		{`SELECT quote(sum(y) OVER (ORDER BY y/2 > 1 DESC)), k FROM v ORDER BY y/2 > 1 DESC`, `9.5|3 9.5|5 9.5|6 12.5|1 12.5|2 12.5|4`},
		{`SELECT quote(sum(y) OVER (ORDER BY y/2 > 1 DESC)), k, quote(y) FROM v ORDER BY y/2 > 1 DESC, k DESC`, `9.5|6|4 9.5|5|2.5 12.5|4|0 9.5|3|3 12.5|2|2 12.5|1|1`},
		{`SELECT quote(sum(y) OVER (ORDER BY y/2 > 1 DESC, k)), k, quote(y) FROM v ORDER BY y/2 > 1 DESC`, `3|3|3 5.5|5|2.5 9.5|6|4 10.5|1|1 12.5|2|2 12.5|4|0`},
		{`SELECT DISTINCT quote(sum(y) OVER (ORDER BY y/2 > 1 DESC, k)), k, quote(y) FROM v ORDER BY y/2 > 1 DESC`, `3|3|3 5.5|5|2.5 9.5|6|4 10.5|1|1 12.5|2|2 12.5|4|0`},
		{`SELECT quote(sum(y) OVER (PARTITION BY y/2 > 1)), quote(lag(y) OVER (PARTITION BY y/2 > 1 ORDER BY k DESC)), k, quote(y) FROM v ORDER BY y/2 > 1 LIMIT 3 OFFSET 2`, `3|2|1|1 6.5|NULL|6|4 6.5|4|5|2.5`},
		{`SELECT * FROM (SELECT quote(sum(y) OVER (ORDER BY y/2 > 1 DESC, k)), k, quote(y) FROM v ORDER BY y/2 > 1 DESC)`, `3|3|3 5.5|5|2.5 9.5|6|4 10.5|1|1 12.5|2|2 12.5|4|0`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS))), quote(min(b) OVER (ORDER BY CAST(k AS ))) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS))), quote(min(b) OVER (ORDER BY CAST(k AS INT))) FROM g`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS ''))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(CAST(b AS)), typeof(CAST(k AS)), quote(lag(CAST(b AS)) OVER ()) FROM g`, `1.0|integer|NULL 2.0|integer|1 3.0|integer|2 NULL|integer|3 2.5|integer|NULL 4.0|integer|2.5`},
		{`SELECT quote(lag(b) OVER ()), quote(lag(-p) OVER ()), quote(first_value(max(b)) OVER (ORDER BY -p)), k, p FROM h GROUP BY -p, k`, `NULL|NULL|2|4|3 2.0|-3|2|1|2 3.0|-2|2|6|2 1.5|-2|2|2|1 1.0|-1|2|3|1 7.0|-1|2|5|1`},
		{`SELECT quote(lag(b) OVER ()), quote(lag(-p) OVER ()), quote(first_value(max(b)) OVER (ORDER BY -p)), k, p FROM h GROUP BY p, k`, `NULL|NULL|2|4|3 2.0|-3|2|1|2 3.0|-2|2|6|2 1.5|-2|2|2|1 1.0|-1|2|3|1 7.0|-1|2|5|1`},
		{`SELECT quote(lag(b) OVER ()), quote(lag(coalesce(b,0)) OVER (ORDER BY p)), quote(max(b)), k, p FROM h GROUP BY coalesce(b,0), k`, `NULL|NULL|1|2|1 1.0|1|7|3|1 7.0|7|NULL|5|1 NULL|0|3|1|2 3.0|3|1.5|6|2 1.5|1.5|2|4|3`},
		{`SELECT quote(first_value(b) OVER ()), quote(b), quote(lag(b) OVER (ORDER BY p)), p FROM h GROUP BY p, k`, `1.0|1.0|NULL|1 1.0|7.0|1|1 1.0|NULL|7|1 1.0|3.0|NULL|2 1.0|1.5|3|2 1.0|2.0|1.5|3`},
		{`SELECT lag(1) OVER (ORDER BY p DESC), lag(k) OVER (), first_value(1) OVER (ORDER BY p DESC), max(k) OVER (ORDER BY p), last_value(k) OVER (ORDER BY p DESC), k FROM h`, `||1|6|4|4 1|4|1|6|6|1 1|1|1|6|6|6 1|6|1|5|5|2 1|2|1|5|5|3 1|3|1|5|5|5`},
		{`SELECT lag(1) OVER (ORDER BY p DESC), lag(k) OVER (), sum(k) OVER (ORDER BY p DESC), sum(k) OVER (ORDER BY p DESC ROWS 1 PRECEDING), lead(k) OVER (), k FROM h`, `||4|4|5|4 1|4|11|5|2|1 1|1|11|7||6 1|6|21|8|3|2 1|2|21|5|4|3 1|3|21|8|6|5`},
		{`SELECT row_number() OVER (ORDER BY p), rank() OVER (ORDER BY p), lag(k) OVER (), dense_rank() OVER (ORDER BY p), ntile(2) OVER (ORDER BY p), k FROM h`, `1|1||1|1|2 2|1|2|1|1|3 3|1|3|1|1|5 4|4|5|2|2|1 5|4|1|2|2|6 6|6|6|3|2|4`},
		{`SELECT max(k) OVER (PARTITION BY p), lag(k) OVER (ORDER BY a), row_number() OVER (PARTITION BY p), first_value(k) OVER (ORDER BY a), k FROM h`, `5||1|5|5 5|5|2|5|2 5|1|3|5|3 6|2|1|5|6 6|4|2|5|1 4|6|1|5|4`},
		{`SELECT quote(lag(1) OVER (ORDER BY p DESC)), quote(lag(p) OVER ()), quote(first_value(max(b)) OVER (ORDER BY p DESC)), k, p FROM g GROUP BY p`, `NULL|NULL|4.0|6|3 1|3|4.0|3|2 1|2|4.0|2|1`},
		{`SELECT lag(1) OVER (ORDER BY p DESC), lag(p) OVER (), first_value(max(a)) OVER (ORDER BY p DESC), p FROM (SELECT k, a, p FROM g LIMIT 10) GROUP BY p`, `||4|3 1|3|4|2 1|2|4|1`},
		{`SELECT lag(a) OVER (), a, k, p FROM g GROUP BY 3, 4`, `|1|1|1 1|2|2|1 2|3|3|2 3||4|2 |2.5|5|2 2.5|4|6|3`},
		{`SELECT lag(p) OVER (), p + 1, count(*) FROM g GROUP BY 2`, `|2|2 1|3|3 2|4|1`},
		{`SELECT p+k, lag(a) OVER (), p FROM g GROUP BY 3`, `2||1 5|1|2 9|3|3`},
		{`SELECT p+k, lag(a) OVER (), p, count(*) FROM g GROUP BY 3 ORDER BY 3 DESC`, `9|3|3|1 5|1|2|3 2||1|2`},
		{`SELECT lag(p) OVER (), p COLLATE nocase, count(*) FROM g GROUP BY 2 COLLATE binary`, `|1|2 1|2|3 2|3|1`},
		{`SELECT quote(b), quote(coalesce(b,0)), quote(coalesce(b,0)/2), k FROM g GROUP BY coalesce(b,0), k`, `1.0|1.0|0.5|1 2.0|2.0|1.0|2 3.0|3.0|1.5|3 NULL|0|0|4 2.5|2.5|1.25|5 4.0|4.0|2.0|6`},
		{`SELECT quote(b), quote(max(b)), k, p FROM g GROUP BY -p, k`, `1.0|1.0|1|1 2.0|2.0|2|1 3.0|3.0|3|2 NULL|NULL|4|2 2.5|2.5|5|2 4.0|4.0|6|3`},
		{`SELECT quote(b), quote(max(b)), k, p FROM g GROUP BY -p, k LIMIT 3`, `1.0|1.0|1|1 2.0|2.0|2|1 3.0|3.0|3|2`},
		// A window function's argument that is one of the GROUP BY's terms
		// is, in the innermost sub-select, the term's key.
		{`SELECT quote(lag(coalesce(b,0)) OVER (ORDER BY p)), quote(coalesce(b,0)), k, p FROM g GROUP BY coalesce(b,0)`, `NULL|1.0|1|1 1|2.0|2|1 2|0|4|2 0|2.5|5|2 2.5|3.0|3|2 3|4.0|6|3`},
		{`SELECT quote(lag(coalesce(b,0)) OVER (ORDER BY p)), quote(coalesce(b,0)), k, p FROM g GROUP BY p, coalesce(b,0)`, `NULL|1.0|1|1 1|2.0|2|1 2|0|4|2 0|2.5|5|2 2.5|3.0|3|2 3|4.0|6|3`},
		{`SELECT quote(lag(coalesce(b,0)) OVER ()), quote(coalesce(b,0)), k, p FROM g GROUP BY coalesce(b,0), p`, `NULL|0|4|2 0|1.0|1|1 1|2.0|2|1 2|2.5|5|2 2.5|3.0|3|2 3|4.0|6|3`},
		{`SELECT quote(lag(coalesce(b,0)) OVER (ORDER BY p)), quote(sum(coalesce(b,0)) OVER (ORDER BY p)), quote(coalesce(b,0)), k, p FROM g GROUP BY coalesce(b,0)`, `NULL|3|1.0|1|1 1.0|3|2.0|2|1 2.0|8.5|0|4|2 0|8.5|2.5|5|2 2.5|8.5|3.0|3|2 3.0|12.5|4.0|6|3`},
		{`SELECT quote(lag(coalesce(b,0)) OVER (ORDER BY p)), quote(first_value(coalesce(b,0)) OVER ()), quote(coalesce(b,0)), k, p FROM g GROUP BY coalesce(b,0)`, `NULL|0|1.0|1|1 1.0|0|2.0|2|1 2.0|0|0|4|2 0|0|2.5|5|2 2.5|0|3.0|3|2 3.0|0|4.0|6|3`},
		{`SELECT quote(lag(coalesce(b,0)) OVER ()), quote(lag(coalesce(b,0)/2) OVER ()), k FROM g GROUP BY coalesce(b,0), k`, `NULL|NULL|1 1|0.5|2 2|1.0|3 3|1.5|4 0|0|5 2.5|1.25|6`},
		{`SELECT quote(lag(coalesce(b,0)) OVER ()), quote(lag(coalesce(b,0)/2) OVER ()), k FROM g GROUP BY k, coalesce(b,0)`, `NULL|NULL|1 1|0.5|2 2|1.0|3 3|1.5|4 0|0|5 2.5|1.25|6`},
		{`SELECT quote(sum(coalesce(b,0)) OVER (ORDER BY p)), quote(lag(coalesce(b,0)) OVER (ORDER BY p)), quote(coalesce(b,0)), k, p FROM g GROUP BY coalesce(b,0)`, `3.0|NULL|1.0|1|1 3.0|1|2.0|2|1 8.5|2|0|4|2 8.5|0|2.5|5|2 8.5|2.5|3.0|3|2 12.5|3|4.0|6|3`},
		{`SELECT quote(sum(coalesce(b,0)) OVER ()), quote(lag(coalesce(b,0)) OVER (ORDER BY p)), quote(max(coalesce(b,0)) OVER ()), k, p FROM g GROUP BY coalesce(b,0)`, `12.5|NULL|4.0|1|1 12.5|1|4.0|2|1 12.5|2|4.0|4|2 12.5|0|4.0|5|2 12.5|2.5|4.0|3|2 12.5|3|4.0|6|3`},
		{`SELECT quote(lag(coalesce(b,0)) OVER w), quote(lead(coalesce(b,0)) OVER w), quote(first_value(coalesce(b,0)) OVER w), k, p FROM g GROUP BY coalesce(b,0), p WINDOW w AS (ORDER BY k)`, `NULL|2.0|1|1|1 1.0|3.0|1|2|1 2.0|0|1|3|2 3.0|2.5|1|4|2 0|4.0|1|5|2 2.5|NULL|1|6|3`},
		{`SELECT quote(lag(coalesce(b,0)) OVER (ORDER BY p)) x, k FROM g GROUP BY coalesce(b,0) ORDER BY quote(lag(coalesce(b,0)) OVER (ORDER BY p)) DESC, k`, `NULL|1 3|6 2.5|3 2|4 1|2 0|5`},
	} {
		_, rows, err := p.Query(tc.q)
		if err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		if got := renderShell(rows); got != tc.want {
			t.Errorf("%s:\n got  %s\n want %s", tc.q, got, tc.want)
		}
		_, rows, err = n.Query(tc.q, nil)
		if err != nil {
			t.Errorf("session: %s: %v", tc.q, err)
			continue
		}
		if got := renderShell(rows); got != tc.want {
			t.Errorf("session: %s:\n got  %s\n want %s", tc.q, got, tc.want)
		}
	}
	// What declined until #594, C answering each:
	//   - a compound C flattens over a subquery an arm keeps, read there
	//     through OP_RealAffinity, and one whose arms' affinities differ
	//     (SQLITE_AFF_NONE is a subquery's column of no affinity, not BLOB),
	//     which C keeps;
	//   - a window subquery's ORDER BY term standing for a result column,
	//     in a CTE or a view read alone;
	//   - an enclosing outer join's REAL column under windows over groups;
	//   - a type name that is an empty quoted identifier.
	for _, tc := range []struct{ q, want string }{
		{`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c`, `1|1.0 2|1.0 3|1.0 3|1.0 3|1.0 4|1.0`},
		{`SELECT (SELECT quote(lag(v.x) OVER ()) || '/' || quote(lag(v.y) OVER (ORDER BY g2.p)) || count(*) FROM g g2 GROUP BY g2.p, g2.k LIMIT 1 OFFSET 1) FROM g g0 LEFT JOIN v USING (k)`, `1.0/11 2.0/21 3.0/31 NULL/01 2.5/2.51 4.0/41`},
		{`SELECT quote(lag(y/2) OVER ()), quote(y) FROM (SELECT k, y FROM (SELECT * FROM v) UNION ALL SELECT k+10, y FROM (SELECT DISTINCT * FROM v))`, `NULL|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4 2.0|1 0.5|2 1.0|3 1.5|0 0|2.5 1.25|4`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS))) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()), quote(z), quote(y) FROM (SELECT k, y, x z FROM vd UNION ALL SELECT k, y, x FROM vd)`, `NULL|NULL|1.0|1 0.5|1.0|2.0|2 1.0|2.0|3.0|3 1.5|3.0|NULL|0 0|NULL|2.5|2.5 1.25|2.5|4.0|4 2.0|4.0|1.0|1 0.5|1.0|2.0|2 1.0|2.0|3.0|3 1.5|3.0|NULL|0 0|NULL|2.5|2.5 1.25|2.5|4.0|4`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()), quote(z), quote(y) FROM (SELECT k, y, x z FROM vl UNION ALL SELECT k, y, x FROM vl)`, `NULL|NULL|1.0|1 0.5|1.0|2.0|2 1.0|2.0|3.0|3 1.5|3.0|NULL|0 0|NULL|2.5|2.5 1.25|2.5|4.0|4 2.0|4.0|1.0|1 0.5|1.0|2.0|2 1.0|2.0|3.0|3 1.5|3.0|NULL|0 0|NULL|2.5|2.5 1.25|2.5|4.0|4`},
		{`SELECT quote(lag(y/2) OVER ()), quote(lag(z) OVER ()), quote(z), quote(y) FROM (SELECT k, y, x z FROM v UNION ALL SELECT k, y, x FROM vd)`, `NULL|NULL|1.0|1 0.5|1|2.0|2 1.0|2|3.0|3 1.5|3|NULL|0 0|NULL|2.5|2.5 1.25|2.5|4.0|4 2.0|4|1.0|1 0.5|1.0|2.0|2 1.0|2.0|3.0|3 1.5|3.0|NULL|0 0|NULL|2.5|2.5 1.25|2.5|4.0|4`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS "" ""))), quote(min(b) OVER (ORDER BY CAST(k AS ''))) FROM g`, `1|1 2|1 3|1 3|1 3|1 4|1`},
		{`SELECT quote(max(b) OVER (ORDER BY CAST(k AS ""))), quote(min(b) OVER (ORDER BY CAST(k AS " "))) FROM g`, `1.0|1 2.0|1 3.0|1 3.0|1 3.0|1 4.0|1`},
		{`SELECT mn, mb FROM w1 LIMIT 3`, `1.0|1 1.0|2 1.0|3`},
		{`WITH c AS (SELECT DISTINCT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c`, `1.0|1.0 2.0|1.0 3.0|1.0 4.0|1.0`},
		{`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM v UNION ALL SELECT b, c FROM t2)`, `NULL|NULL 1.0|1 2.0|2 3.0|3 NULL|0 2.5|2.5 4.0|4 7.0|1`},
		{`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM vb UNION ALL SELECT b, c FROM t2)`, `NULL|NULL 7|1 8|'x' 7|1`},
		{`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM vc UNION ALL SELECT x, y FROM v)`, `NULL|NULL 7.0|X'31' 8.0|X'78' 1.0|1 2.0|2 3.0|3 NULL|0 2.5|2.5`},
		{`SELECT quote(lag(x) OVER ()), quote(lag(y) OVER ()) FROM (SELECT x, y FROM (SELECT b x, coalesce(c, 0) y FROM t2) UNION ALL SELECT x, y FROM v)`, `NULL|NULL 7|1 8|'x' 1|1 2|2 3|3 NULL|0 2.5|2.5`},
	} {
		_, rows, err := p.Query(tc.q)
		if err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		if got := renderShell(rows); got != tc.want {
			t.Errorf("%s:\n got  %s\n want %s", tc.q, got, tc.want)
		}
		_, rows, err = n.Query(tc.q, nil)
		if err != nil {
			t.Errorf("session: %s: %v", tc.q, err)
			continue
		}
		if got := renderShell(rows); got != tc.want {
			t.Errorf("session: %s:\n got  %s\n want %s", tc.q, got, tc.want)
		}
	}
	// Still declined where a MEM_IntReal reaches it, C answering each:
	//   - the same ORDER BY term in a CTE C fills a table with, or reads
	//     twice, or in the right-hand side of an IN, which C codes from a
	//     copy whose windows are linked anew (it answered there as the
	//     statement does, where C finds no match);
	//   - a compound that is a CTE, or an arm that is a join over a subquery
	//     it keeps, or over a body with an ORDER BY.
	for _, q := range []string{
		`WITH c AS MATERIALIZED (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c`,
		`WITH c AS (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb) SELECT * FROM c UNION ALL SELECT * FROM c`,
		`SELECT k, CAST(k AS TEXT) IN (SELECT mb FROM (SELECT quote(max(b) OVER (ORDER BY k)) mb, quote(min(b) OVER ()) mn FROM g ORDER BY mb)) FROM g`,
		`WITH c AS (SELECT k, y, x FROM v UNION ALL SELECT k, y, x FROM vd) SELECT quote(lag(y/2) OVER ()), quote(lag(x) OVER ()) FROM c`,
		`SELECT quote(lag(x) OVER (ORDER BY x)), typeof(y) FROM (SELECT k, y, x FROM (SELECT k, x, y, p FROM v ORDER BY k DESC) UNION ALL SELECT k, y, x FROM v)`,
		`SELECT quote(lag(y/2) OVER ()), quote(lag(x) OVER ()) FROM (SELECT g.k, vd.y, vd.x FROM g LEFT JOIN vd USING (k) UNION ALL SELECT k, y, x FROM v)`,
	} {
		if _, rows, err := p.Query(q); !errors.Is(err, errWindowIntReal) {
			t.Errorf("%s: got %v, %v; want a decline", q, rows, err)
		}
		if _, rows, err := n.Query(q, nil); !errors.Is(err, errWindowIntReal) {
			t.Errorf("session: %s: got %v, %v; want a decline", q, rows, err)
		}
	}
}

// TestWindowIntRealJoinOrdered holds a window query over a join with a
// subquery C keeps, under an ORDER BY of the statement's own, to C's answers,
// measured against C SQLite 3.53.3. The ORDER BY's columns join the innermost
// sub-select's, whose plan says whether an automatic index stands between the
// subquery and the operands: none here, so y/2 is 0.5 inside the window, and
// y is the integer its record holds in the select list.
func TestWindowIntRealJoinOrdered(t *testing.T) {
	p := openWindowFixture(t, []string{
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT)`,
		`INSERT INTO g(k,a,p) VALUES (1,1,1),(2,2,1),(3,3,2),(4,NULL,2),(5,2.5,2),(6,4,3)`,
		`CREATE TABLE t(a INT)`,
		`INSERT INTO t VALUES (1),(2),(3),(4),(5)`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		`CREATE INDEX ua ON u(a)`,
	})
	const c = `(SELECT k, coalesce(b,0) y, b z, p FROM g ORDER BY k LIMIT 10) c`
	for _, tc := range []struct{ q, want string }{
		{`SELECT quote(z+0), quote(min(y/2) OVER (ORDER BY y/2)/2) FROM (SELECT a FROM t) t JOIN ` + c + ` ON t.a = c.y ORDER BY z`, `1.0|0.25 2.0|0.25 3.0|0.25 4.0|0.25`},
		{`SELECT quote(z+0), quote(min(y/2) OVER (ORDER BY y/2)/2) FROM t JOIN ` + c + ` ON t.a = c.k ORDER BY z DESC, y`, `3.0|0 2.5|0 2.0|0 1.0|0 NULL|0`},
		{`SELECT quote(first_value(y/2) OVER (PARTITION BY y ORDER BY z)), typeof(y) FROM (SELECT a FROM t) t JOIN ` + c + ` ON t.a = c.y ORDER BY p, z`, `0.5|integer 1.0|integer 1.5|integer 2.0|integer`},
		{`SELECT quote(first_value(y/2) OVER (PARTITION BY y ORDER BY z)), typeof(y) FROM ` + c + ` JOIN t ON t.a = c.y ORDER BY 2 DESC, k`, `0.5|integer 1.0|integer 1.5|integer 2.0|integer`},
		{`SELECT quote(first_value(y/2) OVER (PARTITION BY y ORDER BY z)), typeof(y) FROM t, ` + c + ` WHERE t.a = c.z ORDER BY y/2, k`, `0.5|integer 1.0|integer 1.5|integer 2.0|integer`},
		{`SELECT quote(row_number() OVER (PARTITION BY y/2 ORDER BY z DESC)), quote(y/2), typeof(z) FROM t JOIN ` + c + ` ON t.a = c.y ORDER BY z DESC, y`, `1|2|real 1|1|real 1|1|real 1|0|real`},
		{`SELECT quote(row_number() OVER (PARTITION BY y/2 ORDER BY z DESC)), quote(y/2), typeof(z) FROM t JOIN ` + c + ` ON t.a = c.k ORDER BY t.a, k`, `1|0|real 1|1|real 1|1|real 1|0|null 1|1.25|real`},
		{`SELECT quote(max(z) OVER ()), quote(min(y/2) OVER (ORDER BY y/2)) FROM (SELECT a FROM t) t JOIN ` + c + ` ON t.a = c.y ORDER BY coalesce(z,y), k`, `4.0|0.5 4.0|0.5 4.0|0.5 4.0|0.5`},
		{`SELECT quote(min(y/2) OVER (ORDER BY y/2)), typeof(y), u.d FROM t JOIN ` + c + ` ON t.a=c.y JOIN u ON u.a=c.k ORDER BY z DESC, u.id`, `0.5|integer|p 0.5|integer|q 0.5|integer|p 0.5|integer|r`},
		{`WITH c AS (SELECT k, coalesce(b,0) y, b z FROM g ORDER BY k LIMIT 10) SELECT quote(min(y/2) OVER (ORDER BY y/2)), typeof(y) FROM t JOIN c ON t.a=c.y ORDER BY z DESC`, `0.5|integer 0.5|integer 0.5|integer 0.5|integer`},
		{`SELECT quote(min(y/2) OVER (ORDER BY y/2)), typeof(y) FROM t JOIN ` + c + ` ON t.a=c.y ORDER BY z DESC LIMIT 2`, `0.5|integer 0.5|integer`},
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
			}
			got[i] = strings.Join(cells, "|")
		}
		if g := strings.Join(got, " "); g != tc.want {
			t.Errorf("%s:\n got  %s\n want %s", tc.q, g, tc.want)
		}
	}
}
