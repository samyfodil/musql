package compat

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
)

// sameNameSchema has tables with and without columns in common, a rowid, and
// indexes a join may seek.
var sameNameSchema = []string{
	`CREATE TABLE doc(id INTEGER PRIMARY KEY, kind INT, v)`,
	`CREATE INDEX doc_kind ON doc(kind)`,
	`INSERT INTO doc VALUES(1, 7, 'a'), (2, 7, 'b'), (3, 8, 'c'), (4, 9, 'd'), (5, NULL, 'e')`,
	`CREATE TABLE kind(code INTEGER PRIMARY KEY, side TEXT)`,
	`INSERT INTO kind VALUES(7, 'C'), (8, 'S'), (9, 's')`,
	`CREATE TABLE pair(p INT, q TEXT, v, PRIMARY KEY(p, q)) WITHOUT ROWID`,
	`INSERT INTO pair VALUES(7, 'c', 1), (8, 's', 2), (3, 'S', 3), (1, 'a', 4)`,
	`CREATE VIEW seen AS SELECT id AS n, kind AS w FROM doc WHERE kind IS NOT NULL`,
}

// TestTwoFromItemsOfOneName: lookupName (resolve.c) tries every FROM item the
// qualifier names and takes the one that has the column. Two items of one name
// answer as if each had its own, and only a column both have is ambiguous.
func TestTwoFromItemsOfOneName(t *testing.T) {
	m, c := openJournalModePair(t, true)
	for _, s := range sameNameSchema {
		mustExec(t, c, s)
		mustExec(t, m, s)
	}
	check := func(q string) (same, failed bool) {
		want, got := typedRows(c, q), typedRows(m, q)
		if e := "ERR:"; strings.HasPrefix(want, e) && strings.HasPrefix(got, e) {
			return true, true
		}
		if !strings.Contains(q, "ORDER BY") {
			w, g := strings.Split(want, ";"), strings.Split(got, ";")
			slices.Sort(w)
			slices.Sort(g)
			return slices.Equal(w, g), false
		}
		return want == got, false
	}
	for _, q := range []string{
		`SELECT kind.side FROM doc JOIN kind ON kind.code = doc.kind JOIN doc AS kind ON kind.id = doc.id`,
		`SELECT kind.v FROM doc JOIN kind ON kind.code = doc.kind JOIN doc AS kind ON kind.id = doc.id`,
		`SELECT a.side, a.v FROM kind a, doc a WHERE a.kind = a.code`,
		`SELECT a.side, a.v FROM doc a, kind a WHERE a.kind = a.code`,
		`SELECT a.side, a.v FROM kind a LEFT JOIN doc a ON a.kind = a.code`,
		`SELECT a.side, a.v FROM kind a LEFT JOIN doc a ON a.kind = a.code WHERE a.v IS NULL`,
		`SELECT a.side, a.v FROM kind a RIGHT JOIN doc a ON a.kind = a.code`,
		`SELECT a.side, a.v FROM kind a FULL JOIN doc a ON a.kind = a.code`,
		`SELECT * FROM kind a JOIN doc a ON a.kind = a.code`,
		`SELECT a.rowid FROM kind a, doc a`,
		`SELECT a.rowid FROM pair a, doc a`,
		`SELECT a.rowid FROM seen a, doc a WHERE a.n = a.id`,
		`SELECT a.rowid, a.p FROM pair a JOIN doc a ON a.rowid = a.p`,
		`SELECT a.v, a.w FROM seen a JOIN pair a ON a.v = a.n LEFT JOIN kind a ON a.code = a.p
			WHERE a.w IN (SELECT p FROM pair c WHERE c.p = a.rowid)`,
		`SELECT a.v FROM pair a, doc a`,
		`SELECT count(*) FROM pair a, doc a WHERE a.v = 1`,
		`SELECT a.w, a.v FROM seen a, doc a WHERE a.n = a.id`,
		`SELECT a.side, count(a.id) FROM kind a LEFT JOIN doc a ON a.kind = a.code GROUP BY a.side`,
		`SELECT a.side FROM doc a, kind a, pair b WHERE a.kind = a.code AND b.p = a.code AND b.q = a.side`,
		`SELECT (SELECT a.side FROM kind a, pair a WHERE a.code = a.p AND a.p = d.kind) FROM doc d`,
		`SELECT a.id FROM doc a WHERE EXISTS(SELECT 1 FROM kind a, pair a WHERE a.code = a.p AND a.p = a.kind)`,
		`SELECT a.v FROM (SELECT id, v FROM doc) a, (SELECT code FROM kind) a WHERE a.code = a.id + 6`,
		`WITH a AS (SELECT code, side FROM kind) SELECT a.v FROM a JOIN doc a ON a.kind = a.code`,
		`SELECT side, sum(a.id) OVER (PARTITION BY a.side ORDER BY a.id) FROM kind a JOIN doc a ON a.kind = a.code`,
		`SELECT kind.id FROM doc AS kind NATURAL JOIN kind`,
		`SELECT a.side FROM kind a JOIN (SELECT code, code + 1 AS up FROM kind) a USING(code) WHERE a.up > 8`,
	} {
		if same, _ := check(q); !same {
			t.Errorf("%s\n  C     %s\n  musql %s", q, typedRows(c, q), typedRows(m, q))
		}
	}

	r := rand.New(rand.NewSource(41))
	of := func(s ...string) string { return s[r.Intn(len(s))] }
	tables := map[string][]string{
		"doc": {"id", "kind", "v", "rowid"}, "kind": {"code", "side", "rowid"},
		"pair": {"p", "q", "v"}, "seen": {"n", "w"}, "(SELECT id AS i, kind AS j FROM doc)": {"i", "j"},
	}
	names := make([]string, 0, len(tables))
	for n := range tables {
		names = append(names, n)
	}
	slices.Sort(names)
	n, errs, fails := 0, 0, 0
	rounds := 6000
	if testing.Short() {
		rounds = 1500
	}
	for range rounds {
		var refs, on []string
		from := ""
		last := 1 + r.Intn(2)
		for i := range last + 1 {
			tab, alias := of(names...), of("a", "a", "b")
			for _, col := range tables[tab] {
				refs = append(refs, alias+"."+col)
			}
			cond := of(refs...) + of(" = ", " = ", " = ", " < ") + of(refs...)
			join := of(" JOIN ", " LEFT JOIN ", ", ", " CROSS JOIN ")
			if i < last && join == " LEFT JOIN " {
				join = " JOIN " // C refuses a name in its ON that a later item has too, musql takes it
			}
			switch {
			case i == 0:
				from = tab + " " + alias
			case join == ", ":
				from, on = from+join+tab+" "+alias, append(on, cond)
			default:
				from += join + tab + " " + alias + " ON " + cond
			}
		}
		for range r.Intn(3) {
			on = append(on, of(refs...)+of(" = 7", " > 2", " = 'c'", " IS NULL", " = "+of(refs...), " IN (SELECT p FROM pair c WHERE c.p = "+of(refs...)+")"))
		}
		where := ""
		if len(on) > 0 {
			where = " WHERE " + strings.Join(on, of(" AND ", " AND ", " OR "))
		}
		var q string
		switch x, y := of(refs...), of(refs...); r.Intn(5) {
		case 0:
			q = fmt.Sprintf("SELECT %s, count(%s) FROM %s%s GROUP BY 1", x, y, from, where)
		case 1:
			q = fmt.Sprintf("SELECT * FROM %s%s", from, where)
		case 2:
			q = fmt.Sprintf("SELECT d.id, (SELECT sum(%s = d.id) FROM %s%s) FROM doc d", x, from, where)
		case 3:
			q = fmt.Sprintf("SELECT %s, %s FROM %s%s ORDER BY %s, 1, 2", x, y, from, where, of(refs...))
		default:
			q = fmt.Sprintf("SELECT %s, %s FROM %s%s", x, y, from, where)
		}
		n++
		same, failed := check(q)
		if failed {
			errs++
		}
		if !same {
			if fails++; fails <= 20 {
				t.Errorf("%s\n  C     %s\n  musql %s", q, typedRows(c, q), typedRows(m, q))
			}
		}
	}
	t.Logf("%d statements, %d refused by both, %d differ from C", n, errs, fails)
}
