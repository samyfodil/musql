package engine

import (
	"fmt"
	"strings"
	"testing"
)

// TestStreamBatchMeetsErrorsWhereTheReaderDoes: a FROM subquery streamed in
// batches hands its reader the rows a row-at-a-time co-routine would, and an
// error on a row past the last one the reader asks for is never raised, while
// one the reader reaches is, as C SQLite's co-routine meets it.
func TestStreamBatchMeetsErrorsWhereTheReaderDoes(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE u(a, b)`,
		`INSERT INTO u SELECT value % 7, value FROM generate_series(1, 200000)`)
	boom := `abs(-9223372036854775808)`
	for _, jitOn := range []bool{true, false} {
		old := vmJITEnabled
		vmJITEnabled = jitOn
		for _, c := range []struct {
			q, want string
		}{
			{fmt.Sprintf(`SELECT count(*), sum(v) FROM (SELECT CASE WHEN b = 150 THEN %s ELSE b END v FROM u LIMIT 140)`, boom), "140 9870"},
			{fmt.Sprintf(`SELECT v FROM (SELECT CASE WHEN b = 50 THEN %s ELSE b END v FROM u) LIMIT 40`, boom), ""},
			{fmt.Sprintf(`SELECT v FROM (SELECT CASE WHEN b = 50 THEN %s ELSE b END v FROM u) LIMIT 60`, boom), "integer overflow"},
			{fmt.Sprintf(`SELECT sum(v) FROM (SELECT CASE WHEN b = 199999 THEN %s ELSE b END v FROM u)`, boom), "integer overflow"},
			{fmt.Sprintf(`SELECT v FROM (SELECT value v FROM generate_series(1, 30) UNION ALL SELECT CASE WHEN value = 20 THEN %s ELSE value END FROM generate_series(1, 100)) LIMIT 45`, boom), ""},
			{fmt.Sprintf(`SELECT v FROM (SELECT value v FROM generate_series(1, 30) UNION ALL SELECT CASE WHEN value = 20 THEN %s ELSE value END FROM generate_series(1, 100)) LIMIT 55`, boom), "integer overflow"},
			{`SELECT count(*), sum(b), min(b), max(b) FROM (SELECT b FROM u LIMIT 150000)`, "150000 11250075000 1 150000"},
			{`SELECT count(*), sum(a) FROM (SELECT a FROM u WHERE b % 3 = 0 LIMIT 50000)`, "50000 150003"},
		} {
			_, rows, err := p.fast(c.q)
			switch {
			case strings.Contains(c.want, "overflow"):
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Errorf("jit=%v %s: err %v, want %s", jitOn, c.q, err, c.want)
				}
			case err != nil:
				t.Errorf("jit=%v %s: %v", jitOn, c.q, err)
			case c.want == "":
				if len(rows) == 0 {
					t.Errorf("jit=%v %s: no rows", jitOn, c.q)
				}
			default:
				if got := renderPlain(rows); got != c.want {
					t.Errorf("jit=%v %s: %s, want %s", jitOn, c.q, got, c.want)
				}
			}
		}
		vmJITEnabled = old
	}
}

// TestStreamBatchRowsOutliveNoBatch: a batch's rows are carved from memory
// the next batch reuses, so whatever its reader keeps -- a sorter's records,
// a group's bare columns, an inner loop's matches, a concatenation -- must be
// its own copy. Each streamed query answers as the same query over the table.
func TestStreamBatchRowsOutliveNoBatch(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE u(a, b)`,
		`INSERT INTO u SELECT value % 7, value FROM generate_series(1, 20000)`,
		`CREATE TABLE w(k INTEGER PRIMARY KEY, n TEXT)`,
		`INSERT INTO w SELECT value, 'w' || value FROM generate_series(0, 4)`)
	for _, jitOn := range []bool{true, false} {
		old := vmJITEnabled
		vmJITEnabled = jitOn
		for _, c := range [][2]string{
			{`SELECT x, y FROM (SELECT b x, 'r' || b y FROM u LIMIT 3000) ORDER BY y DESC LIMIT 5`,
				`SELECT b, 'r' || b FROM u WHERE b <= 3000 ORDER BY 'r' || b DESC LIMIT 5`},
			{`SELECT a, b, max(c), count(*) FROM (SELECT a, 't' || b b, b * 2 c FROM u LIMIT 5000) GROUP BY a`,
				`SELECT a, 't' || b, max(b * 2), count(*) FROM u WHERE b <= 5000 GROUP BY a`},
			{`SELECT count(*), sum(s.b), max(w.n) FROM (SELECT b FROM u LIMIT 2000) s JOIN w ON w.k = s.b % 5`,
				`SELECT count(*), sum(u.b), max(w.n) FROM u JOIN w ON w.k = u.b % 5 WHERE u.b <= 2000`},
			{`SELECT length(group_concat(y, ',')), min(y), max(y) FROM (SELECT 'v' || b y FROM u LIMIT 4000)`,
				`SELECT length(group_concat('v' || b, ',')), min('v' || b), max('v' || b) FROM u WHERE b <= 4000`},
		} {
			_, got, err := p.fast(c[0])
			if err != nil {
				t.Fatalf("jit=%v %s: %v", jitOn, c[0], err)
			}
			_, want, err := p.fast(c[1])
			if err != nil {
				t.Fatalf("jit=%v %s: %v", jitOn, c[1], err)
			}
			if g, w := renderPlain(got), renderPlain(want); g != w {
				t.Errorf("jit=%v %s:\n%s\nwant\n%s", jitOn, c[0], g, w)
			}
		}
		vmJITEnabled = old
	}
}
