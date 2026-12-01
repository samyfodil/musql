package engine

import (
	"fmt"
	"testing"
)

// TestSegServiceCallAnswersAsTheLoop checks that a service block opening
// with a scalar call over columns and constants (segSvcCall) answers as the
// VDBE's loop does: under an aggregate, before a compare, with NULL cells
// and NULL constants, with the call's arguments in either order, and when
// the call raises an error.
func TestSegServiceCallAnswersAsTheLoop(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE a(value INTEGER, r REAL, s TEXT)`,
		`INSERT INTO a SELECT value, value * 0.5, 'x' || value FROM generate_series(1, 200000)`,
		`CREATE TABLE b(value INTEGER, s TEXT)`,
		`INSERT INTO b SELECT value, CASE WHEN value % 7 = 0 THEN NULL WHEN value % 11 = 0 THEN 'ä€' || value ELSE 'y' || value END FROM generate_series(1, 200000)`,
	)
	queries := []string{
		`SELECT sum(instr(s, '7')) FROM a`,
		`SELECT sum(instr('x123456789', substr(s, 3, 1))) FROM a`,
		`SELECT sum(unicode(s)) FROM a`,
		`SELECT count(*) FROM a WHERE trim(s, 'x') = '5'`,
		`SELECT count(*) FROM a WHERE replace(s, 'x', 'y') = 'y5'`,
		`SELECT count(*) FROM a WHERE instr(s, '99') > 3`,
		`SELECT sum(instr(s, value % 10)) FROM a`,
		`SELECT sum(coalesce(instr(s, NULL), 1)) FROM a`,
		`SELECT max(length(substr(s, 2, 3))) FROM a`,
		`SELECT sum(instr(s, '9')), count(*) FROM b`,
		`SELECT sum(unicode(s)) FROM b`,
		`SELECT count(*) FROM b WHERE instr(s, '€') = 2`,
		`SELECT count(*) FROM b WHERE hex(s) = '7935'`,
		`SELECT count(*) FROM a WHERE json(s) IS NOT NULL`,
	}
	for _, q := range queries {
		_, prow, perr := p.plain(q)
		_, frow, ferr := p.fast(q)
		want, got := fmt.Sprint(typedRows(prow), perr), fmt.Sprint(typedRows(frow), ferr)
		if got != want {
			t.Errorf("%s:\n fast  %s\n plain %s", q, got, want)
		}
	}
}
