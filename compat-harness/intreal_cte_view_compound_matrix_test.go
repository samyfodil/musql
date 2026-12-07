package compat

import "testing"

// TestIntRealCTEViewCompoundMatrix holds a CTE over a view of a REAL VIRTUAL
// generated column's integral value (MEM_IntReal), read in the arms of a
// compound, to C's answers (#601). A CTE named twice fills one table that
// each arm reads the integer from, unless C flattens it into an arm: a
// subquery around it is flattened first, so the arm's own result list decides
// (SF_ComplexResult); a compound subquery is flattened into its parent, whose
// result list then decides for each arm; and the planner picks each arm's
// loop order on its own.
func TestIntRealCTEViewCompoundMatrix(t *testing.T) {
	bodies := []string{
		`SELECT * FROM v ORDER BY k DESC`,
		`SELECT k, b x, coalesce(b,0) y, p FROM g ORDER BY k DESC`,
		`SELECT * FROM v`,
		`SELECT * FROM v ORDER BY k DESC LIMIT 10`,
		`SELECT DISTINCT * FROM v ORDER BY k DESC`,
	}
	lists := []string{`quote(y)`, `y`, `typeof(y), quote(x)`, `y, x`}
	var queries []string
	for _, hint := range []string{``, `MATERIALIZED `, `NOT MATERIALIZED `} {
		for _, body := range bodies {
			with := `WITH c AS ` + hint + `(` + body + `) `
			for _, l := range lists {
				arm := `SELECT ` + l + ` FROM c`
				sub := `SELECT ` + l + ` FROM (SELECT * FROM c)`
				for _, op := range []string{` UNION ALL `, ` UNION `} {
					queries = append(queries,
						with+sub+op+arm,
						with+arm+op+sub,
						with+sub+op+sub,
						`SELECT * FROM (`+with+arm+op+arm+`)`,
						with+`SELECT * FROM (`+arm+op+arm+`)`,
						`SELECT * FROM (`+with+sub+op+arm+`)`,
						`SELECT * FROM (SELECT * FROM (`+with+arm+op+arm+`))`,
					)
				}
				queries = append(queries,
					with+sub,
					with+arm,
					`SELECT * FROM (`+with+arm+`)`,
					with+`SELECT * FROM (`+arm+`)`,
					with+`SELECT `+l+` FROM (SELECT * FROM c) s`,
					with+sub+` UNION ALL SELECT `+l+` FROM v`,
				)
			}
			const ql = `quote(c.y), g.k`
			for _, j := range []string{
				`FROM c, g WHERE g.k=c.k`,
				`FROM g, c WHERE g.k=c.k`,
				`FROM g JOIN c ON g.k=c.k`,
				`FROM c JOIN g USING (k)`,
				`FROM g CROSS JOIN c WHERE g.k=c.k`,
			} {
				queries = append(queries, with+`SELECT `+ql+` `+j)
				for _, j2 := range []string{`FROM c, g WHERE g.k=c.k`, `FROM g, c WHERE g.k=c.k`} {
					queries = append(queries,
						with+`SELECT `+ql+` `+j+` UNION ALL SELECT `+ql+` `+j2,
						`SELECT * FROM (`+with+`SELECT `+ql+` `+j+` UNION ALL SELECT `+ql+` `+j2+`)`,
					)
				}
			}
		}
	}
	intRealMatrix(t, "cte-view-compound", intRealMatrixDDL, queries)
}
