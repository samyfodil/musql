package compat

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestJoinCarriesAConstant: "a.x = b.y AND a.x = 5" may seek b by y = 5 and
// gives C's rows, in C's order, for x and y of every two types and collations,
// written on either side, in the ON or in the WHERE, through one equality or
// two, with indexes and without, in the log and merged. An INT against a TEXT
// column is compared as numbers: '05' equals 5 there.
func TestJoinCarriesAConstant(t *testing.T) {
	types := []string{"INT", "TEXT", "TEXT COLLATE NOCASE", "TEXT COLLATE RTRIM", "REAL", "NUMERIC", "BLOB", "", "INTEGER PRIMARY KEY"}
	values := []string{"5", "5", "'5'", "'05'", "5.0", "'5.0'", "5.5", "'a'", "'A'", "'a '", "x'61'", "NULL", "9007199254740993", "9007199254740992.0", "6"}
	two := []string{
		`SELECT a.n, b.n FROM b CROSS JOIN a WHERE %[1]s AND a.x = %[2]s`,
		`SELECT a.n, b.n FROM b CROSS JOIN a ON %[1]s AND %[2]s = a.x`,
		`SELECT a.n, b.n FROM b CROSS JOIN a ON %[1]s WHERE a.x = %[2]s ORDER BY a.n + b.n DESC, a.n`,
		`SELECT count(*), sum(b.n), group_concat(a.n) FROM b CROSS JOIN a ON %[1]s WHERE a.x = %[2]s`,
	}
	three := []string{
		`SELECT c.n, a.n, b.n FROM c CROSS JOIN b ON c.z = b.y CROSS JOIN a ON %[1]s WHERE a.x = %[2]s`,
		`SELECT c.n, a.n, b.n FROM c CROSS JOIN b ON b.y = c.z CROSS JOIN a ON %[1]s WHERE a.x = %[2]s`,
	}
	others := []string{
		`SELECT a.n, b.n FROM a JOIN b ON %[1]s WHERE a.x = %[2]s ORDER BY b.n, a.n`,
		`SELECT a.n, b.n FROM b LEFT JOIN a ON %[1]s WHERE a.x = %[2]s ORDER BY b.n, a.n`,
		`SELECT a.n, b.n FROM b LEFT JOIN a ON %[1]s AND a.x = %[2]s`,
		`SELECT b.n, count(*) FROM b CROSS JOIN a ON %[1]s WHERE a.x = %[2]s GROUP BY b.n`,
		`SELECT b.n, a.n FROM b CROSS JOIN a ON %[1]s AND a.x COLLATE NOCASE = %[2]s`,
		`SELECT b.n FROM b CROSS JOIN a ON %[1]s AND a.x = %[2]s AND a.x = 'A'`,
		`SELECT a.n, b.n FROM b RIGHT JOIN a ON %[1]s WHERE a.x = %[2]s ORDER BY b.n, a.n`,
		`SELECT a.n, b.n FROM b FULL JOIN a ON %[1]s AND a.x = %[2]s`,
		`SELECT c.n, b.n FROM c JOIN b USING(n) JOIN a ON %[1]s WHERE a.x = %[2]s AND n = 7 ORDER BY a.n`,
	}
	ons := []string{"a.x = b.y", "b.y = a.x"}
	matched := 0
	for seed := range int64(81) {
		r := rand.New(rand.NewSource(seed))
		pick := func(from []string) string { return from[r.Intn(len(from))] }
		tx, ty := types[seed/9], types[seed%9]
		// Without a collation: C loses rows of "c.z = b.y AND b.y = a.x" where
		// the two compare under different ones.
		tz, _, _ := strings.Cut(pick([]string{tx, ty, pick(types)}), " ")
		fill := func(table, col, typ string, n int) string {
			var b strings.Builder
			if strings.HasSuffix(typ, "KEY") {
				fmt.Fprintf(&b, "INSERT INTO %s(%s, n) VALUES(5, 1), (6, 2), (9007199254740993, 3), (-5, 4);", table, col)
				return b.String()
			}
			for i := range n {
				fmt.Fprintf(&b, "INSERT INTO %s(%s, n) VALUES(%s, %d);", table, col, pick(values), i)
			}
			return b.String()
		}
		setup := []string{
			`CREATE TABLE a(x ` + tx + `, n INT)`, `CREATE TABLE b(y ` + ty + `, n INT)`, `CREATE TABLE c(z ` + tz + `, n INT)`,
			fill("a", "x", tx, 30), fill("b", "y", ty, 60), fill("c", "z", tz, 20),
		}
		if r.Intn(2) == 0 {
			setup = append(setup, `CREATE INDEX bi ON b(y`+pick([]string{"", " DESC", ", n"})+`)`)
		}
		if r.Intn(3) == 0 {
			setup = append(setup, `CREATE INDEX ai ON a(x)`)
		}
		// Rows no question asks for: a seek that lists much of its table is
		// left to the scan.
		for _, col := range []string{"b(y, n)", "c(z, n)"} {
			setup = append(setup, `WITH RECURSIVE i(i) AS (SELECT 1000 UNION ALL SELECT i + 1 FROM i WHERE i < 1200) INSERT INTO `+col+` SELECT i, i FROM i`)
		}
		c, m := boundPair(t, setup)
		for _, when := range []string{"in the log", "merged"} {
			ask := func(q, on, k string) {
				q = fmt.Sprintf(q, on, k)
				want, got := r39aQueryString(t, c, q), r39aQueryString(t, m, q)
				if want != got {
					t.Errorf("seed %d, x %q, y %q, %s: %s\n  C:     %.400s\n  musql: %.400s", seed, tx, ty, when, q, want, got)
				}
				matched += strings.Count(want, "] [")
			}
			for _, k := range values[1:] {
				for _, on := range ons {
					ask(pick(two), on, k)
					ask(pick(three), on, k)
				}
				ask(pick(others), pick(ons), k)
				ask(pick(two), pick([]string{"b.y = a.x COLLATE NOCASE", "a.x = b.y COLLATE BINARY", "+b.y = a.x"}), k)
			}
			if _, err := m.Exec(`VACUUM`); err != nil {
				t.Fatal(err)
			}
		}
	}
	if matched < 10000 {
		t.Errorf("only %d rows were compared", matched)
	}
}

// TestJoinCarriesAConstantBetweenCollations: a constant goes no further than
// an equality compared under NOCASE. There b.y = a.x and a.x = 'A' leave b.y
// an 'a' too, and c.z the 'a' that equals it.
func TestJoinCarriesAConstantBetweenCollations(t *testing.T) {
	var stmts []string
	for _, table := range []string{"a(x TEXT", "b(y TEXT COLLATE NOCASE", "c(z TEXT"} {
		name := table[:1]
		stmts = append(stmts, `CREATE TABLE `+table+`, n INT)`, `INSERT INTO `+name+` VALUES('a', 1), ('A', 2), ('b', 3)`,
			`WITH RECURSIVE i(i) AS (SELECT 1000 UNION ALL SELECT i + 1 FROM i WHERE i < 2000) INSERT INTO `+name+` SELECT i, i FROM i`)
	}
	ask := []string{
		`SELECT c.n, b.n, a.n FROM c CROSS JOIN b ON c.z = b.y CROSS JOIN a ON b.y = a.x WHERE a.x = 'A'`,
		`SELECT c.n, b.n, a.n FROM c CROSS JOIN b ON b.y = c.z CROSS JOIN a ON a.x = b.y WHERE a.x = 'A'`,
	}
	cfaDiffer(t, "collations", append(append(append(stmts, ask...), "VACUUM"), ask...))
}
