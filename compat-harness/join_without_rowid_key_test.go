package compat

import (
	"database/sql"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestJoinSeeksAWithoutRowidKey: a join on the PRIMARY KEY of a WITHOUT ROWID
// table, whole or a prefix of it, reads the rows C's seek of that key does, in
// the key's order: keys of one to three columns, DESC and with a collation, of
// every affinity, joined to keys of every type, inner, LEFT, CROSS and in a
// subquery, over rows still in the log and after they are merged.
func TestJoinSeeksAWithoutRowidKey(t *testing.T) {
	types := []string{"INT", "TEXT", "TEXT COLLATE NOCASE", "TEXT COLLATE RTRIM", "REAL", "NUMERIC", "BLOB", "ANY"}
	values := []string{"1", "2", "3", "4", "'1'", "'2'", "2.0", "2.5", "'a'", "'A'", "'a '", "'b'", "x'61'", "'02'", "9007199254740993", "9007199254740992.0"}
	queries := []string{
		`SELECT o.id, w.* FROM o JOIN w ON %s`,
		`SELECT o.id, w.* FROM o LEFT JOIN w ON %s`,
		`SELECT o.id, w.* FROM o CROSS JOIN w ON %s WHERE o.id > 5`,
		`SELECT o.id, w.v FROM o LEFT JOIN w ON %s AND w.v % 2 = 0`,
		`SELECT o.id, w.v FROM o LEFT JOIN w ON %s WHERE w.v IS NULL`,
		`SELECT DISTINCT o.id FROM o JOIN w ON %s`,
		`SELECT o.id, w.* FROM o LEFT JOIN w ON %s AND w.v = o.n`,
		`SELECT o.id, w.v, w2.v FROM o CROSS JOIN w ON %s LEFT JOIN w AS w2 ON w2.p = w.p AND w2.q = w.q`,
		`SELECT o.id, (SELECT w.v FROM o AS i CROSS JOIN w ON %s WHERE i.id = o.id) FROM o`,
		`SELECT count(*), sum(w.v), group_concat(w.v) FROM o CROSS JOIN w ON %s`,
		`SELECT o.id, count(w.v), max(w.v) FROM o LEFT JOIN w ON %s GROUP BY o.id`,
		`SELECT o.id, w.v FROM o CROSS JOIN w ON %s ORDER BY w.v DESC, o.id LIMIT 7`,
		`SELECT o.id, w.v FROM o CROSS JOIN w ON %s WHERE o.id = 9`,
	}
	matched := 0
	for seed := range int64(40) {
		r := rand.New(rand.NewSource(seed))
		pick := func(from []string) string { return from[r.Intn(len(from))] }
		key := []string{"p", "q", "s"}
		r.Shuffle(len(key), func(i, j int) { key[i], key[j] = key[j], key[i] })
		key = key[:1+r.Intn(3)]
		declared := make([]string, len(key))
		for i, k := range key {
			declared[i] = k + pick([]string{"", "", " DESC", " COLLATE NOCASE", " COLLATE BINARY DESC"})
		}
		rows := func(table, format string, n int) string {
			var b strings.Builder
			for range n {
				fmt.Fprintf(&b, format, table, pick(values), pick(values), pick(values), r.Intn(100))
			}
			return b.String()
		}
		setup := []string{
			fmt.Sprintf(`CREATE TABLE w(p %s, q %s, s %s, v INT, PRIMARY KEY(%s)) WITHOUT ROWID`,
				pick(types), pick(types), pick(types), strings.Join(declared, ", ")),
			fmt.Sprintf(`CREATE TABLE o(a %s, b %s, c %s, n INT, id INTEGER PRIMARY KEY)`, pick(types), pick(types), pick(types)),
			rows("w", "INSERT OR IGNORE INTO %s VALUES(%s, %s, %s, %d);", []int{0, 3, 60, 300}[r.Intn(4)]),
			rows("o", "INSERT INTO %s(a, b, c, n) VALUES(%s, %s, %s, %d);", 12),
			`INSERT INTO o(a, b, c) VALUES(NULL, 1, 'a'), (1, NULL, NULL)`,
		}
		if r.Intn(3) == 0 {
			setup = append(setup, `CREATE INDEX wi ON w(`+pick([]string{"p", "q", "v", "q, p"})+`)`)
		}
		cdb, mdb := boundPair(t, setup)
		ask := func(when string) {
			var on []string
			for i, k := range key[:1+r.Intn(len(key))] {
				rhs := "o." + string("abc"[(i+r.Intn(2))%3])
				switch r.Intn(8) {
				case 0:
					rhs = "+" + rhs
				case 1:
					rhs = "(" + rhs + " || '')"
				case 2:
					rhs += " COLLATE " + pick([]string{"BINARY", "NOCASE", "RTRIM"})
				case 3:
					rhs = pick(values)
				}
				on = append(on, pick([]string{"w." + k + " = " + rhs, rhs + " = w." + k}))
			}
			r.Shuffle(len(on), func(i, j int) { on[i], on[j] = on[j], on[i] })
			for _, q := range queries {
				q = strings.ReplaceAll(q, "%s", strings.Join(on, " AND "))
				want, got := joinKeyRows(t, cdb, q), joinKeyRows(t, mdb, q)
				if want != got {
					t.Errorf("seed %d, %s: %s\n  %s\n  C:     %.400s\n  musql: %.400s", seed, when, q, setup[0], want, got)
				}
				matched += strings.Count(want, "\n")
			}
		}
		exec := func(s string) {
			for _, db := range []*sql.DB{cdb, mdb} {
				if _, err := db.Exec(s); err != nil {
					t.Fatalf("%s: %v", s, err)
				}
			}
		}
		ask("in the log")
		exec(`VACUUM`)
		ask("merged")
		ask("merged, again")
		exec(rows("w", "INSERT OR IGNORE INTO %s VALUES(%s, %s, %s, %d);", 6))
		exec(`UPDATE w SET v = v + 1 WHERE v % 5 = 0`)
		exec(`DELETE FROM w WHERE v % 7 = 0`)
		ask("changed since")
	}
	if matched < 20000 {
		t.Errorf("only %d rows were compared", matched)
	}
}

func joinKeyRows(t *testing.T, db *sql.DB, q string) string {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	out := ""
	for rows.Next() {
		v, p := make([]any, len(cols)), make([]any, len(cols))
		for i := range v {
			p[i] = &v[i]
		}
		if err := rows.Scan(p...); err != nil {
			t.Fatal(err)
		}
		for _, x := range v {
			out += fmt.Sprintf("%T:%v ", x, x)
		}
		out += "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}
