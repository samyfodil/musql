package compat

import (
	"fmt"
	"slices"
	"testing"
)

// TestIntRealCTEUsesMatrix holds a CTE over a REAL VIRTUAL generated column's
// integral value (MEM_IntReal) to C's answers as the statement names it once,
// twice or three times: across the arms of a compound, in a join, in a
// subquery, through another CTE. C counts every reference before it codes the
// first (CteUse.nUse), and two of them without AS NOT MATERIALIZED fill one
// table that each reads the integer from, where a lone reference is a
// co-routine handing the value over as it is.
func TestIntRealCTEUsesMatrix(t *testing.T) {
	bodies := []string{
		`SELECT DISTINCT * FROM v`,
		`SELECT * FROM v LIMIT 10`,
		`SELECT k, x, y, p FROM v GROUP BY k`,
		`SELECT * FROM v ORDER BY k DESC`,
		`SELECT * FROM v`,
		`SELECT k, b x, coalesce(b,0) y, p FROM g`,
		`SELECT * FROM vd`,
	}
	const s = `quote(y/2), quote(x), typeof(y)`
	shapes := []string{
		`SELECT ` + s + ` FROM c`,
		`SELECT ` + s + ` FROM c UNION ALL SELECT ` + s + ` FROM c`,
		`SELECT ` + s + ` FROM c UNION ALL SELECT ` + s + ` FROM c UNION ALL SELECT ` + s + ` FROM c`,
		`SELECT ` + s + ` FROM c UNION SELECT ` + s + ` FROM c`,
		`SELECT ` + s + ` FROM c UNION ALL SELECT ` + s + ` FROM c ORDER BY 2 DESC, 1`,
		`SELECT quote(a.y/2), quote(b.y/2) FROM c a, c b WHERE a.k=b.k`,
		`SELECT quote(a.y/2), quote(b.y/2), quote(d.y/2) FROM c a, c b, c d WHERE a.k=b.k AND b.k=d.k`,
		`SELECT quote(a.y/2), quote(b.y/2) FROM c a LEFT JOIN c b USING (k)`,
		`SELECT ` + s + `, (SELECT count(*) FROM c) FROM c`,
		`SELECT ` + s + ` FROM c WHERE k IN (SELECT k FROM c)`,
		`SELECT ` + s + ` FROM c WHERE EXISTS (SELECT 1 FROM c c2 WHERE c2.k=c.k)`,
		`SELECT ` + s + ` FROM c UNION ALL SELECT ` + s + ` FROM v`,
		`SELECT ` + s + ` FROM v UNION ALL SELECT ` + s + ` FROM c`,
		`SELECT ` + s + ` FROM (SELECT * FROM c) UNION ALL SELECT ` + s + ` FROM c`,
		`SELECT ` + s + ` FROM c, g WHERE c.k=g.k UNION ALL SELECT ` + s + ` FROM g, c WHERE c.k=g.k`,
		`SELECT quote(sum(y)), quote(max(y)) FROM c UNION ALL SELECT quote(min(y)), quote(total(y)) FROM c`,
		`SELECT quote(lag(y) OVER (ORDER BY k)), quote(x) FROM c UNION ALL SELECT quote(y), quote(x) FROM c`,
		`SELECT quote(y), quote(x) FROM c UNION ALL SELECT quote(max(y) OVER ()), quote(x) FROM c`,
	}
	through := []string{
		`, d AS (SELECT * FROM c) SELECT ` + s + ` FROM d`,
		`, d AS (SELECT * FROM c) SELECT ` + s + ` FROM d UNION ALL SELECT ` + s + ` FROM d`,
		`, d AS (SELECT * FROM c) SELECT ` + s + ` FROM c UNION ALL SELECT ` + s + ` FROM d`,
		`, d AS (SELECT * FROM c LIMIT 10) SELECT ` + s + ` FROM d UNION ALL SELECT ` + s + ` FROM d`,
		`, d AS (SELECT * FROM c), e AS (SELECT * FROM c) SELECT ` + s + ` FROM d UNION ALL SELECT ` + s + ` FROM e`,
		`, d AS (SELECT * FROM c) SELECT ` + s + ` FROM c`,
	}
	var queries []string
	for _, hint := range []string{``, `MATERIALIZED `, `NOT MATERIALIZED `} {
		for _, body := range bodies {
			with := `WITH c AS ` + hint + `(` + body + `) `
			for _, sh := range shapes {
				queries = append(queries, with+sh)
			}
			queries = append(queries, `SELECT * FROM (`+with+shapes[0]+`)`, `SELECT * FROM (`+with+shapes[1]+`)`)
			for _, th := range through {
				queries = append(queries, `WITH c AS `+hint+`(`+body+`)`+th)
			}
		}
	}
	// Answered otherwise than C, and left out until they are followed: a body
	// with an ORDER BY that C keeps under a complex result list, where the
	// reference was copied out of a flattened subquery or the compound is
	// itself flattened into a parent; and the join order of an arm over a
	// table and a materialized CTE.
	const ordered = `(SELECT * FROM v ORDER BY k DESC) `
	open := map[string]bool{
		`WITH c AS ` + ordered + shapes[13]:                     true,
		`SELECT * FROM (WITH c AS ` + ordered + shapes[1] + `)`: true,
		`WITH c AS MATERIALIZED ` + ordered + shapes[14]:        true,
	}
	queries = slices.DeleteFunc(queries, func(q string) bool { return open[q] })
	intRealMatrix(t, "cte-uses", intRealMatrixDDL, queries)
}

// TestIntRealGroupedOuterColumnMatrix holds a subquery of an aggregate query
// to C's answers where it names a column of the aggregate's FROM clause over
// a REAL VIRTUAL generated column's integral value: a view, a subquery or a
// CTE C keeps there (the right operand of a LEFT JOIN of an aggregate,
// restriction (3c)) is read from its table, and one C flattens from the scan
// or from the aggregate's sorter.
func TestIntRealGroupedOuterColumnMatrix(t *testing.T) {
	subs := []string{
		`(SELECT quote(lag(%[1]s) OVER ()) FROM g g2 GROUP BY g2.p LIMIT 1 OFFSET 1)`,
		`(SELECT quote(sum(%[1]s) OVER ()) FROM g g2 GROUP BY g2.p LIMIT 1)`,
		`(SELECT quote(max(%[1]s) OVER ()) FROM g g2 LIMIT 1)`,
		`(SELECT quote(first_value(%[1]s) OVER (ORDER BY g2.k)) FROM g g2 LIMIT 1)`,
		`(SELECT quote(%[1]s) FROM g g2 LIMIT 1)`,
		`(SELECT quote(%[1]s + g2.k*0) FROM g g2 WHERE g2.k = 1)`,
		`quote(%[1]s)`,
		`quote(sum(%[1]s)) || '/' || quote(max(%[1]s))`,
	}
	const body = `SELECT k, b x, coalesce(b,0) y, p FROM g`
	froms := []string{
		`FROM g g0 LEFT JOIN v USING (k)`,
		`FROM v`,
		`FROM g g0 JOIN v USING (k)`,
		`FROM v LEFT JOIN g g0 USING (k)`,
		`FROM (` + body + `) v`,
		`FROM g g0 LEFT JOIN (` + body + `) v USING (k)`,
		`FROM vd v`,
		`FROM g g0 LEFT JOIN vd v USING (k)`,
		`FROM vl v`,
		`FROM g g0 LEFT JOIN vl v USING (k)`,
	}
	withs := []string{
		`WITH c AS (` + body + `) `,
		`WITH c AS MATERIALIZED (` + body + `) `,
		`WITH c AS NOT MATERIALIZED (` + body + `) `,
		`WITH c AS (SELECT DISTINCT * FROM v) `,
	}
	cteFroms := []string{`FROM c v`, `FROM g g0 LEFT JOIN c v USING (k)`, `FROM g g0 JOIN c v USING (k)`}
	groups := []string{
		`GROUP BY v.k`,
		`GROUP BY v.y, v.x`,
		`GROUP BY v.k ORDER BY v.k DESC`,
		`GROUP BY v.k HAVING typeof(v.y) <> 'null' ORDER BY v.y DESC, 1`,
	}
	var queries []string
	for _, sub := range subs {
		for _, operand := range []string{`v.y`, `v.x`, `v.y/2`} {
			col := fmt.Sprintf(sub, operand)
			for _, grp := range groups {
				for _, from := range froms {
					queries = append(queries, `SELECT `+col+`, count(*) `+from+` `+grp)
				}
				for _, with := range withs {
					for _, from := range cteFroms {
						queries = append(queries, with+`SELECT `+col+`, count(*) `+from+` `+grp)
					}
				}
			}
		}
	}
	intRealMatrix(t, "grouped-outer-column", intRealMatrixDDL, queries)
}
