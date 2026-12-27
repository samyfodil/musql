package engine

import (
	"path/filepath"
	"testing"
)

// TestSeriesTakesItsInputsFromWhereTheyAreWritten: generate_series, which the
// comparison harness's C SQLite does not have, runs once for each value of an IN
// on START, STOP or STEP, reads them from a join's ON, and is joined in the
// order C's planner chooses. The answers are C 3.53's.
func TestSeriesTakesItsInputsFromWhereTheyAreWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.musq")
	buildDB(t, path,
		`CREATE TABLE s(id INTEGER PRIMARY KEY, lo INT, hi INT)`,
		`INSERT INTO s VALUES(1,3,5),(2,1,2),(3,7,6)`,
		`CREATE INDEX si ON s(lo)`)
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	text := func(s string) Value { return Value{Typ: Text, S: []byte(s)} }
	for _, tc := range []struct {
		q, want string
		args    []Value
	}{
		{q: `SELECT s.id||':'||g.value x FROM s JOIN generate_series g ON g.start=s.lo AND g.stop=s.hi`, want: "1:3 1:4 1:5 2:1 2:2"},
		{q: `SELECT s.id||':'||g.value x FROM s JOIN generate_series g ON g.start IN (s.lo,s.id) AND g.stop=4`, want: "2:1 2:2 2:3 2:4 2:2 2:3 2:4 1:1 1:2 1:3 1:4 1:3 1:4 3:3 3:4"},
		{q: `SELECT s.lo||':'||g.value x FROM s, generate_series g WHERE g.start=3 AND g.stop=4`, want: "1:3 1:4 3:3 3:4 7:3 7:4"},
		{q: `SELECT s.id||':'||g.value x FROM s, generate_series(s.lo,s.hi) g`, want: "1:3 1:4 1:5 2:1 2:2"},
		{q: `SELECT s.id||':'||coalesce(g.value,'-') x FROM s LEFT JOIN generate_series g ON g.start=s.lo AND g.stop=s.hi`, want: "1:3 1:4 1:5 2:1 2:2 3:-"},
		{q: `SELECT s.id||':'||coalesce(g.value,'-') x FROM s LEFT JOIN generate_series g ON g.start IN (1,3) AND g.stop=4 AND g.value=s.id`, want: "2:2 1:1 3:3 3:3"},
		{q: `SELECT s.id||':'||g.value x FROM s, generate_series g WHERE g.start=1 AND g.stop IN (4,2) AND g.value=s.id`, want: "2:2 2:2 1:1 1:1 3:3"},
		{q: `SELECT s.id||':'||g.value x FROM s, generate_series g WHERE g.start=s.lo AND g.stop=s.hi AND g.step=2`, want: "1:3 1:5 2:1"},
		{q: `SELECT value x FROM generate_series WHERE start=1 AND stop=5 AND step IN (2,3)`, want: "1 3 5 1 4"},
		{q: `SELECT value x FROM generate_series WHERE (start,stop) IN (VALUES(1,2),(4,5))`, want: "1 2 4 5"},
		{q: `SELECT s.id||':'||g.value x FROM s JOIN generate_series g ON (g.start,g.stop) IN (SELECT s.lo,s.hi)`, want: "1:3 1:4 1:5 2:1 2:2"},
		{q: `SELECT s.id||':'||(SELECT group_concat(value) FROM generate_series WHERE start IN (s.id,s.lo) AND stop=4) x FROM s WHERE s.id<3`, want: "1:1,2,3,4,3,4 2:1,2,3,4,2,3,4"},
		// Values bound to the statement.
		{q: `SELECT value x FROM json_each WHERE json IN (?,?)`, args: []Value{text("[3]"), text("[1,2]")}, want: "1 2 3"},
		{q: `SELECT value x FROM json_each WHERE json=? OR json=?`, args: []Value{text("[3]"), text("[1,2]")}, want: "1 2 3"},
	} {
		_, rows, err := n.Query(`SELECT group_concat(x,' ') FROM (`+tc.q+`)`, tc.args)
		if err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		if got := string(rows[0][0].S); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.q, got, tc.want)
		}
	}
	// C has no START for these, and refuses them; without it the series has no end.
	for _, on := range []string{`ON g.start=1 AND g.stop=3`, `ON 1 WHERE g.start=1 AND g.stop=3`} {
		if _, _, err := n.Query(`SELECT g.value FROM generate_series g RIGHT JOIN s `+on+` LIMIT 1`, nil); err == nil {
			t.Errorf("generate_series g RIGHT JOIN s %s: answered", on)
		}
	}
}
