package compat

import "testing"

// TestForeignKeyCheckOfALargeIntegerMatchesOracle: 9007199254740993 is no REAL,
// and the nearest one is not its parent.
func TestForeignKeyCheckOfALargeIntegerMatchesOracle(t *testing.T) {
	vals := []string{"9007199254740993", "9007199254740992", "9007199254740992.0", "'9007199254740993'", "-9007199254740993", "5", "5.0", "'5.0'", "5.5", "'abc'", "9e999", "NULL"}
	for _, pt := range []string{"REAL", "NUMERIC", "INTEGER", "TEXT", ""} {
		for _, ct := range []string{"REAL", "NUMERIC", "INTEGER", "TEXT", ""} {
			for _, parent := range vals {
				stmts := []string{"CREATE TABLE p(k " + pt + " UNIQUE)", "CREATE TABLE c(k " + ct + " REFERENCES p(k))", "INSERT INTO p VALUES(" + parent + ")"}
				for _, v := range vals {
					stmts = append(stmts, "INSERT INTO c VALUES("+v+")")
				}
				cfaDiffer(t, "parent "+pt+" "+parent+", child "+ct, append(stmts, "SELECT * FROM pragma_foreign_key_check('c')"))
			}
		}
	}
}
