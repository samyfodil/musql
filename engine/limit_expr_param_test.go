package engine

import (
	"fmt"
	"testing"
)

// TestLimitExpressionParamParses is #714: a parameter does not end a LIMIT or
// OFFSET term, and it keeps its number.
func TestLimitExpressionParamParses(t *testing.T) {
	for _, c := range []struct {
		sql string
		n   int
	}{
		{`SELECT 1 LIMIT ? + 0`, 1},
		{`SELECT 1 LIMIT ?1 + ?1`, 1},
		{`SELECT 1 LIMIT ? * 2 OFFSET ? + 1`, 2},
		{`SELECT 1 LIMIT ? + 0, ? + 0`, 2},
		{`SELECT (SELECT 1 LIMIT ? + 0)`, 1},
		{`VALUES(1) LIMIT ? + 0`, 1},
	} {
		info, err := ParseParamInfo(c.sql)
		if err != nil || info.NumParams != c.n {
			t.Errorf("%s: %s, want %d parameters", c.sql, fmt.Sprint(info.NumParams, err), c.n)
		}
	}
}
