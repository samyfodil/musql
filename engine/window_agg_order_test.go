package engine

import "testing"

// TestWindowAggregateOrder: a bare column beside min()/max() follows the last
// one in the order sqlite3WindowRewrite lists them (#558). Every answer is C
// SQLite 3.53.3's.
func TestWindowAggregateOrder(t *testing.T) {
	p := newSegPair(t,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, e TEXT COLLATE NOCASE)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'P'),(4,1,'r'),(5,2,'Q'),(6,NULL,'p')`)
	for _, c := range []struct{ q, want string }{
		{`SELECT e, group_concat(max(id)) OVER (PARTITION BY min(e)) FROM u GROUP BY e`, `p 6|Q 5|r 4`},
		{`SELECT e, json_group_array(max(id)) OVER (PARTITION BY min(e)) FROM u GROUP BY e`, `p [6]|Q [5]|r [4]`},
		// Windows of one class give their arguments last written first.
		{`SELECT e, count(min(e)) OVER (), count(max(id)) OVER () FROM u GROUP BY e`, `p 3 3|q 3 3|r 3 3`},
		{`SELECT e, count(max(id)) OVER (), count(min(e)) OVER () FROM u GROUP BY e`, `p 3 3|Q 3 3|r 3 3`},
		{`SELECT e, count(max(id)) OVER (), count(min(e)) OVER (), count(max(a)) OVER () FROM u GROUP BY e`, `p 3 3 3|Q 3 3 3|r 3 3 3`},
		// Two classes: the first written is the outer one, listed first.
		{`SELECT e, count(min(e)) OVER (ORDER BY 1), count(max(id)) OVER (PARTITION BY 1) FROM u GROUP BY e`, `p 3 3|Q 3 3|r 3 3`},
		{`SELECT e, count(max(id)) OVER (ORDER BY 1), count(min(e)) OVER (PARTITION BY 1) FROM u GROUP BY e`, `p 3 3|q 3 3|r 3 3`},
		{`SELECT e, count(*) OVER (ORDER BY max(id)), count(*) OVER (PARTITION BY min(e)) FROM u GROUP BY e`, `r 1 1|q 2 1|p 3 1`},
		{`SELECT e, count(*) OVER (PARTITION BY min(e)), count(*) OVER (ORDER BY max(id)) FROM u GROUP BY e`, `p 1 3|Q 1 2|r 1 1`},
		// A window's keys come before its arguments, and its FILTER after.
		{`SELECT e, count(min(e)) OVER (ORDER BY max(id)) FROM u GROUP BY e`, `r 1|q 2|p 3`},
		{`SELECT e, count(max(id)) OVER (ORDER BY min(e)) FROM u GROUP BY e`, `p 1|Q 2|r 3`},
		{`SELECT e, count(*) OVER (PARTITION BY max(id) ORDER BY min(e)) FROM u GROUP BY e`, `r 1|q 1|p 1`},
		{`SELECT e, count(*) OVER (PARTITION BY min(e) ORDER BY max(id)) FROM u GROUP BY e`, `p 1|Q 1|r 1`},
		{`SELECT e, count(max(id)) FILTER (WHERE min(e)>'') OVER () FROM u GROUP BY e`, `p 3|q 3|r 3`},
		{`SELECT e, count(min(e)) FILTER (WHERE max(id)>0) OVER () FROM u GROUP BY e`, `p 3|Q 3|r 3`},
		// The select list and ORDER BY come before every window, HAVING after.
		{`SELECT e, count(*) OVER (ORDER BY min(e)), max(id) FROM u GROUP BY e`, `p 1 6|q 2 5|r 3 4`},
		{`SELECT e, count(*) OVER (PARTITION BY min(e)) FROM u GROUP BY e ORDER BY max(id)`, `r 1|q 1|p 1`},
		{`SELECT e, count(max(id)) OVER () FROM u GROUP BY e ORDER BY min(e)`, `p 3|Q 3|r 3`},
		{`SELECT e, count(*) OVER (ORDER BY min(e)) FROM u GROUP BY e HAVING max(id)>0`, `p 1|Q 2|r 3`},
		{`SELECT e, count(*) OVER (ORDER BY max(id)) FROM u GROUP BY e HAVING min(e)>''`, `r 1|q 2|p 3`},
	} {
		_, rows, err := p.fast(c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got := renderPlain(rows); got != c.want {
			t.Errorf("%s:\n got  %s\n want %s", c.q, got, c.want)
		}
	}
}
