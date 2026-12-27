package compat

import (
	"fmt"
	"strings"
	"testing"
)

// TestWithoutRowidKeyOfAnotherType: a subquery finds the rows of a WITHOUT
// ROWID table whose PRIMARY KEY, or a column of it after the first, equals a
// column of the query around it, of any type: the number 2 equals the texts '2'
// and '02' of a TEXT key, which are compared as numbers then.
func TestWithoutRowidKeyOfAnotherType(t *testing.T) {
	types := []string{"INT", "TEXT", "TEXT COLLATE NOCASE", "REAL", "NUMERIC", "BLOB", ""}
	setup := []string{
		`CREATE TABLE raw(k, v)`,
		`INSERT INTO raw VALUES('1', 1), ('01', 2), (2, 3), ('2.0', 4), (2.5, 5), ('a', 6), ('A', 7), (x'31', 8), (x'61', 9), ('b ', 10), (30, 11)`,
	}
	for i, typ := range types {
		setup = append(setup,
			fmt.Sprintf(`CREATE TABLE o%d(id INTEGER PRIMARY KEY, k %s)`, i, typ),
			fmt.Sprintf(`INSERT INTO o%d(k) SELECT k FROM raw UNION ALL SELECT NULL UNION ALL SELECT k FROM raw`, i),
			fmt.Sprintf(`CREATE TABLE w%d(k %s PRIMARY KEY, v INT) WITHOUT ROWID`, i, typ),
			fmt.Sprintf(`INSERT OR IGNORE INTO w%d SELECT k, v FROM raw`, i),
			fmt.Sprintf(`CREATE TABLE p%d(k %s, g INT, v INT, PRIMARY KEY(k, g DESC)) WITHOUT ROWID`, i, typ),
			fmt.Sprintf(`INSERT OR IGNORE INTO p%d SELECT k, v %% 3, v FROM raw UNION ALL SELECT k, 5, -v FROM raw`, i),
			fmt.Sprintf(`CREATE TABLE q%d(g INT, k %s, h INT, v INT, PRIMARY KEY(g, k DESC, h)) WITHOUT ROWID`, i, typ),
			fmt.Sprintf(`INSERT OR IGNORE INTO q%d SELECT v %% 2, k, 1, v FROM raw UNION ALL SELECT 1, k, 2, -v FROM raw`, i))
	}
	c, m := boundPair(t, setup)
	matched := 0
	for _, when := range []string{"in the log", "merged"} {
		for i := range types {
			for j := range types {
				for _, q := range []string{
					`SELECT id, (SELECT group_concat(v) FROM w%d AS w WHERE w.k = o.k) FROM o%d AS o`,
					`SELECT id, (SELECT v FROM w%d AS w WHERE o.k = w.k) FROM o%d AS o`,
					`SELECT id FROM o%[2]d AS o WHERE EXISTS (SELECT 1 FROM w%[1]d AS w WHERE w.k = o.k)`,
					`SELECT id FROM o%[2]d AS o WHERE o.k IN (SELECT w.k FROM w%[1]d AS w)`,
					`SELECT id, (SELECT group_concat(v) FROM w%d AS w WHERE w.k IN (o.k, 30)) FROM o%d AS o`,
					`SELECT id, (SELECT group_concat(v) FROM w%d AS w WHERE w.k BETWEEN o.k AND o.k) FROM o%d AS o`,
					`SELECT id, (SELECT group_concat(v) FROM w%d AS w WHERE w.k >= o.k AND w.k <= 30) FROM o%d AS o`,
					`SELECT id, (SELECT sum(v) FROM p%d AS w WHERE w.k = o.k) FROM o%d AS o`,
					`SELECT id, (SELECT v FROM p%d AS w WHERE w.k = o.k AND w.g = 5) FROM o%d AS o`,
					`SELECT id, (SELECT group_concat(v) FROM p%d AS w WHERE w.k = o.k AND w.g BETWEEN 1 AND 5) FROM o%d AS o`,
					`SELECT id, (SELECT group_concat(v) FROM p%d AS w WHERE w.k = o.k AND w.g IN (0, 1, 5)) FROM o%d AS o`,
					`SELECT id, (SELECT group_concat(v) FROM q%d AS w WHERE w.g = 1 AND w.k = o.k) FROM o%d AS o`,
					`SELECT id, (SELECT v FROM q%d AS w WHERE w.g = 1 AND w.h = 2 AND w.k = o.k) FROM o%d AS o`,
					`SELECT id, (SELECT group_concat(v) FROM q%d AS w WHERE w.g = 1 AND w.k BETWEEN o.k AND o.k) FROM o%d AS o`,
					`SELECT id FROM o%[2]d AS o WHERE EXISTS (SELECT 1 FROM q%[1]d AS w WHERE w.k = o.k AND w.g = 0 AND w.h > 0)`,
				} {
					q = fmt.Sprintf(q, i, j)
					want, got := r39aQueryString(t, c, q), r39aQueryString(t, m, q)
					if want != got {
						t.Errorf("%s: key %q, column %q: %s\n  C:     %s\n  musql: %s", when, types[i], types[j], q, want, got)
					}
					matched += strings.Count(want, "] [") - strings.Count(want, "<nil>")
				}
			}
		}
		if _, err := m.Exec(`VACUUM`); err != nil {
			t.Fatal(err)
		}
	}
	if matched < 10000 {
		t.Errorf("only %d rows found a match", matched)
	}
}
