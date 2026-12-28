package compat

import "testing"

// A trigger body's LIMIT naming the firing row, over a join with no ORDER BY,
// is known only when the trigger fires, as a bound "?" is: C plans the join
// as it would for any LIMIT and keeps the rows its loops reach first.
func TestTriggerLimitFiringRowOverJoin(t *testing.T) {
	setup := []string{
		`CREATE TABLE t(a)`,
		`CREATE TABLE w(v)`,
		`CREATE TABLE log(x)`,
		`INSERT INTO w VALUES(1),(2),(3)`,
	}
	for _, body := range []string{
		`INSERT INTO log SELECT a.v FROM w a, w b LIMIT new.a`,
		`INSERT INTO log SELECT a.v FROM w a, w b LIMIT 1 OFFSET new.a`,
		`INSERT INTO log SELECT a.v FROM w a JOIN w b ON a.v<b.v LIMIT new.a`,
		`INSERT INTO log SELECT (SELECT a.v FROM w a, w b WHERE b.v>a.v LIMIT 1 OFFSET new.a)`,
	} {
		withAndWithoutJIT(t, func(t *testing.T) {
			stmts := append(append([]string{}, setup...),
				`CREATE TRIGGER tr AFTER INSERT ON t BEGIN `+body+`; END`,
				`INSERT INTO t VALUES(2)`,
				`INSERT INTO t VALUES(0)`,
				`SELECT rowid, x FROM log`)
			differ(t, body, stmts)
		})
	}
}
