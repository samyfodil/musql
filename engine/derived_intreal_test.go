package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestDerivedIntRealRecord holds a subquery's, view's or CTE's reads of a REAL
// VIRTUAL generated column's integral values (MEM_IntReal) to C's answers,
// measured against C SQLite 3.53.2. A body C fills a table of its own with
// (AS MATERIALIZED, or one it neither flattens nor runs as a co-routine)
// stores such a value as an integer, which a column without REAL affinity
// reads back as one: coalesce(b, 0)/2 is 0 there and 0.5 anywhere else.
// Each query runs on the file and in a session over it.
func TestDerivedIntRealRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.musq")
	buildDB(t, path,
		`CREATE TABLE g(k INTEGER PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL)`,
		`INSERT INTO g(k,a) VALUES (1,1),(2,3),(3,NULL),(4,2.5)`,
		`CREATE VIEW v AS SELECT k, coalesce(b, 0) y FROM g`)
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
	query := map[string]func(string) ([][]Value, error){
		"file": func(q string) ([][]Value, error) {
			_, rows, err := p.Query(q)
			return rows, err
		},
		"session": func(q string) ([][]Value, error) {
			_, rows, err := n.Query(q, nil)
			return rows, err
		},
	}
	for _, tc := range []struct{ q, want string }{
		{`WITH c AS MATERIALIZED (SELECT k, coalesce(b, 0) y FROM g) SELECT quote(y), quote(y/2) FROM c ORDER BY k`, `1|0 3|1 0|0 2.5|1.25`},
		{`WITH c AS MATERIALIZED (SELECT k, +b y, b z, b + 0 w FROM g) SELECT quote(y), quote(z), quote(w) FROM c ORDER BY k`, `1|1.0|1.0 3|3.0|3.0 NULL|NULL|NULL 2.5|2.5|2.5`},
		{`WITH c AS MATERIALIZED (SELECT k, ifnull(b, 0) y, CASE WHEN a > 0 THEN b END z, max(b, 0) w FROM g) SELECT quote(y), quote(z), quote(w) FROM c ORDER BY k`, `1|1|1 3|3|3 0|NULL|NULL 2.5|2.5|2.5`},
		{`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT quote(sum(y/2)), quote(total(y)) FROM c`, `2.25|6.5`},
		{`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT quote(y/2), count(*) FROM c GROUP BY y ORDER BY y`, `0|1 0|1 1.25|1 1|1`},
		{`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT DISTINCT quote(y/2) FROM c ORDER BY 1`, `0 1 1.25`},
		{`WITH c AS MATERIALIZED (SELECT k, coalesce(b, 0) y FROM g) SELECT quote(c.y/2) FROM g JOIN c USING (k) ORDER BY k`, `0 1 0 1.25`},
		{`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT g.k, quote(c.y) FROM g LEFT JOIN c ON g.a = c.y ORDER BY g.k`, `1|1 2|3 3|NULL 4|2.5`},
		{`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT quote((SELECT y/2 FROM c WHERE y = 3))`, `1`},
		{`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT k FROM g WHERE a/2 IN (SELECT y/2 FROM c) ORDER BY k`, `1 2 4`},
		{`WITH c AS MATERIALIZED (SELECT coalesce(b, 0) y FROM g) SELECT quote(y/2) FROM c UNION ALL SELECT 9`, `0 1 0 1.25 9`},
		{`SELECT g.k, quote(t.y) FROM g LEFT JOIN (SELECT coalesce(b, 0) y FROM g ORDER BY k LIMIT 9) t ON 1 WHERE g.k = 1`, `1|1 1|3 1|0 1|2.5`},
		{`SELECT quote(y/2) FROM (SELECT k, coalesce(b, 0) y FROM g) ORDER BY k`, `0.5 1.5 0 1.25`},
		{`SELECT quote(y/2) FROM (SELECT k, coalesce(b, 0) y FROM g ORDER BY k LIMIT 9)`, `0.5 1.5 0 1.25`},
		{`SELECT y/2 FROM (SELECT coalesce(b, 0) y FROM g ORDER BY k LIMIT 9)`, `0.5 1.5 0 1.25`},
		{`SELECT quote(t.y/2) FROM g, (SELECT DISTINCT k, coalesce(b, 0) y FROM g) t WHERE g.k = t.k ORDER BY t.k`, `0.5 1.5 0 1.25`},
		{`SELECT quote(y/2) FROM (SELECT coalesce(b, 0) y FROM g UNION SELECT 7) ORDER BY 1`, `0 0 1 1.25 3`},
		{`WITH c AS (SELECT k, coalesce(b, 0) y FROM g) SELECT quote(x.y/2) FROM c x, c z WHERE x.k = z.k ORDER BY x.k`, `0.5 1.5 0 1.25`},
		{`SELECT quote(v.y/2) FROM v ORDER BY k`, `0.5 1.5 0 1.25`},
		{`SELECT quote(v.y/2) FROM v, v AS w WHERE v.k = w.k ORDER BY v.k`, `0.5 1.5 0 1.25`},
	} {
		for how, run := range query {
			rows, err := run(tc.q)
			if err != nil {
				t.Errorf("%s %s: %v", how, tc.q, err)
				continue
			}
			got := make([]string, len(rows))
			for i, r := range rows {
				cells := make([]string, len(r))
				for j, v := range r {
					switch v.Typ {
					case Int:
						cells[j] = fmt.Sprint(v.I)
					case Float:
						cells[j] = fmt.Sprint(v.F)
					case Null:
						cells[j] = "NULL"
					default:
						cells[j] = string(v.S)
					}
				}
				got[i] = strings.Join(cells, "|")
			}
			if g := strings.Join(got, " "); g != tc.want {
				t.Errorf("%s %s:\n got  %s\n want %s", how, tc.q, g, tc.want)
			}
		}
	}
}
