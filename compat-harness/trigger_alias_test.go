package compat

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestTriggerTableNamedNewOrOld: beside a FROM item named "new", what is read
// before a column is compiled (a seek, a join order, min/max, DISTINCT, GROUP BY,
// an affinity, a flattened subquery) takes "new.x" for the row compileColumn
// takes it for: the item's when it has a column x, else the firing row's, whose
// rowid comes before the item's (lookupName, resolve.c:516-620). Every body is
// compared with the C library: one refuses the statement when the other does, or
// both leave the same rows. TestTriggerFromItemBeforePseudoRow has the columns.
func TestTriggerTableNamedNewOrOld(t *testing.T) {
	m, c := openJournalModePair(t, true)
	setup := []string{
		`CREATE TABLE doc(id INTEGER PRIMARY KEY, kind INT, v TEXT)`, `CREATE INDEX doc_kind ON doc(kind)`,
		`CREATE TABLE kind(code INTEGER PRIMARY KEY, side TEXT COLLATE NOCASE)`,
		`CREATE TABLE new(id INTEGER PRIMARY KEY, a)`,
		`CREATE TABLE ask(id INTEGER PRIMARY KEY, kind TEXT, v, z, lim)`,
		`CREATE TABLE askw(id INTEGER PRIMARY KEY, kind TEXT, v, z, lim) WITHOUT ROWID`,
		`CREATE TABLE seen(a)`, `CREATE TABLE named(rowid)`, `INSERT INTO named VALUES('col')`,
		`INSERT INTO doc VALUES(1, 7, 'a'), (2, 7, 'b'), (3, 8, 'c'), (4, 9, 'S')`,
		`INSERT INTO kind VALUES(7, 'c'), (8, 's'), (9, 'a')`,
	}
	for _, s := range setup {
		mustExec(t, c, s)
		mustExec(t, m, s)
	}
	n, fails, declined, refused := 0, 0, 0, 0
	// run fires body from each event that has row (NEW, OLD), and one that does not.
	run := func(table, on, body string) {
		t.Helper()
		reset := []string{`DROP TRIGGER IF EXISTS g`, `DELETE FROM seen`, `DELETE FROM ask`, `DELETE FROM askw`, `DELETE FROM new`,
			`UPDATE doc SET v = substr('abcS', id, 1)`, `INSERT INTO new VALUES(1, 'x'), (2, 'y')`}
		fire := `INSERT INTO ` + table + ` VALUES(40, '8', 's', 'zed', 1)`
		if on != "INSERT" {
			reset = append(reset, fire)
			fire = `DELETE FROM ` + table
			if on == "UPDATE" {
				fire = `UPDATE ` + table + ` SET kind = '7', v = 'C'`
			}
		}
		for _, s := range reset {
			mustExec(t, c, s)
			mustExec(t, m, s)
		}
		do := func(s string) (cerr, merr error) {
			_, cerr = c.Exec(s)
			_, merr = m.Exec(s)
			return
		}
		cerr, merr := do(`CREATE TRIGGER g AFTER ` + on + ` ON ` + table + ` BEGIN ` + body + `; END`)
		if cerr == nil && merr == nil {
			cerr, merr = do(fire)
		}
		n++
		switch {
		case merr != nil && strings.Contains(merr.Error(), "support"):
			declined++
			return
		case cerr != nil && merr != nil:
			refused++
			return
		}
		const q = `SELECT 'seen', a, 0 FROM seen UNION ALL SELECT 'doc', v, id FROM doc UNION ALL SELECT 'new', a, id FROM new ORDER BY 1, 2, 3`
		if want, got := typedRows(c, q), typedRows(m, q); want != got || (cerr == nil) != (merr == nil) {
			if fails++; fails <= 20 {
				t.Errorf("%s ON %s: %s\n  C     %v %s\n  musql %v %s", on, table, body, cerr, want, merr, got)
			}
		}
	}

	for _, body := range []string{
		// new.rowid is the firing row's, though the item has a rowid too.
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE new.rowid = 40`,
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE main.new.rowid = 3`,
		`INSERT INTO seen SELECT rowid FROM doc new WHERE rowid = 3`,
		`INSERT INTO seen SELECT new.v FROM doc new WHERE new.rowid IN (1, 2, 40)`,
		`INSERT INTO seen SELECT max(new.rowid) FROM doc new`,
		`INSERT INTO seen SELECT DISTINCT new.oid FROM doc new`,
		`INSERT INTO seen SELECT new.rowid FROM doc new GROUP BY new.rowid`,
		`INSERT INTO seen SELECT max(new.kind) FROM doc new GROUP BY new.rowid HAVING new.rowid = 40`,
		`INSERT INTO seen SELECT new.id FROM doc new ORDER BY new.rowid DESC, new.v DESC LIMIT 2`,
		`INSERT INTO seen SELECT new.rowid + row_number() OVER () FROM doc new`,
		`INSERT INTO seen SELECT rowid + row_number() OVER () FROM doc new`,
		`INSERT INTO seen SELECT (SELECT new.rowid FROM kind LIMIT 1) FROM doc new`,
		`INSERT INTO seen SELECT (SELECT d.id FROM doc d WHERE d.rowid = new.rowid - 38) FROM doc new`,
		`INSERT INTO seen SELECT (SELECT new.rowid FROM kind WHERE code = 7) FROM named new`,
		`INSERT INTO seen SELECT k.code FROM kind k WHERE EXISTS(SELECT 1 FROM doc new WHERE new.rowid = 40 AND new.kind = k.code)`,
		`INSERT INTO seen SELECT d.id FROM kind d JOIN doc new ON new._rowid_ = d.code + 32`,
		// ... in a parenthesized join, a subquery and a CTE.
		`INSERT INTO seen SELECT new.rowid FROM doc a JOIN (doc new JOIN kind k ON new.kind = k.code) ON a.id = new.id`,
		`INSERT INTO seen SELECT a.id FROM doc a JOIN (doc new JOIN kind k ON new.kind = k.code) ON a.id = new.id WHERE new.rowid = 40`,
		`INSERT INTO seen SELECT a.id FROM doc a RIGHT JOIN (doc new LEFT JOIN kind k ON new.kind = k.code) ON a.id = new.id WHERE new.rowid = 40 ORDER BY new.rowid, a.id`,
		`INSERT INTO seen SELECT new.rowid FROM doc a RIGHT JOIN (doc new LEFT JOIN kind k ON new.kind = k.code) ON a.id = new.id GROUP BY new.rowid`,
		`INSERT INTO seen SELECT new.rowid + row_number() OVER () FROM doc a RIGHT JOIN (doc new LEFT JOIN kind k ON new.kind = k.code) ON a.id = new.id`,
		`INSERT INTO seen SELECT d.v FROM doc a RIGHT JOIN (doc new LEFT JOIN kind k ON new.kind = k.code) ON a.id = new.id LEFT JOIN doc d ON d.kind = new.rowid - 33`,
		`INSERT INTO seen SELECT count(*) FROM (SELECT * FROM doc) d LEFT JOIN doc new ON d.kind = d.v WHERE new.rowid = 40`,
		`INSERT INTO seen SELECT x.r FROM (SELECT new.id, new.rowid AS r FROM doc new) x WHERE x.r = 40`,
		`INSERT INTO seen SELECT x.r FROM (SELECT new.id AS r FROM doc new WHERE new.rowid = 40) x`,
		`INSERT INTO seen SELECT x.r FROM (SELECT main.new.rowid AS r FROM doc new) x WHERE x.r = 3`,
		`INSERT INTO seen WITH x AS (SELECT new.id, new.rowid AS r FROM doc new) SELECT x.r FROM x WHERE x.r = 40`,
		`INSERT INTO seen SELECT new.r FROM (SELECT d.id, d.rowid AS r FROM doc d) new WHERE new.r = 3`,
		`INSERT INTO seen WITH new AS (SELECT id, rowid AS r FROM doc) SELECT new.r FROM new WHERE new.r = 3`,
		`INSERT INTO seen SELECT count(*) FROM (SELECT id, kind AS v FROM doc) new WHERE 's' IN (SELECT new.v FROM kind k)`,
		`INSERT INTO seen SELECT count(*) FROM (SELECT d.kind AS v FROM doc d JOIN kind k ON d.kind = k.code) new WHERE EXISTS(SELECT 1 FROM named WHERE new.v = 's')`,
		`INSERT INTO seen SELECT new.r + row_number() OVER (ORDER BY new.r) FROM (SELECT rowid AS r FROM doc) new`,
		// ... and where the item is the table written.
		`UPDATE new SET a = 'u' WHERE new.rowid = 40`,
		`UPDATE new SET a = (SELECT new.rowid FROM kind WHERE code = 7)`,
		`UPDATE new SET a = new.v FROM doc d WHERE d.id = new.id`,
		`UPDATE new SET a = new.rowid || d.v FROM doc d WHERE d.id = new.id`,
		`DELETE FROM new WHERE new.rowid = 40`,
		`DELETE FROM new WHERE main.new.rowid = 2`,
		`DELETE FROM new WHERE new.id IN (SELECT new.rowid - 39 FROM kind)`,
		`INSERT INTO new VALUES(2, 'dup') ON CONFLICT(id) DO UPDATE SET a = new.rowid`,
		`INSERT INTO new VALUES(2, 'dup') ON CONFLICT(id) DO UPDATE SET a = 'w' WHERE new.rowid = 40`,
		// The column compared is the item's, with its type and collation; in a
		// subquery that has no such item, the firing row's.
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE new.kind = '8'`,
		`INSERT INTO seen SELECT count(*) FROM kind new WHERE new.side = 'S'`,
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE new.kind IN (SELECT new.kind FROM kind k)`,
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE (new.kind, 1) = (SELECT new.kind, 1 FROM kind k)`,
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE (SELECT new.kind, 1) = (new.kind, 1)`,
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE (SELECT new.kind, 1) = ('8.0', 1)`,
		`INSERT INTO seen SELECT count(*) FROM (SELECT side AS v FROM kind) new WHERE (SELECT new.v, 1) = ('S', 1)`,
		`INSERT INTO seen SELECT count(*) FROM (SELECT side AS v FROM kind) new WHERE ('S', 1) = (SELECT new.v, 1)`,
		`INSERT INTO seen SELECT count(*) FROM (SELECT side AS v FROM kind) new WHERE 'S' IN (SELECT new.v FROM doc d)`,
		`INSERT INTO seen SELECT (SELECT new.v, 1) = ('S', 1) FROM (SELECT side AS v FROM kind) new`,
		`INSERT INTO seen SELECT count(*) FROM (SELECT side AS v FROM kind) new WHERE (SELECT new.v, 1) IN (SELECT 'S', 1 FROM kind k)`,
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE (SELECT new.kind, 1) IN (SELECT '8.0', 1 FROM kind k)`,
	} {
		old := strings.NewReplacer("doc new", "doc old", "kind new", "kind old", "named new", "named old", "new.", "old.")
		run("ask", "INSERT", body)
		run("askw", "INSERT", body)
		run("ask", "UPDATE", body)
		run("ask", "DELETE", body)
		if !strings.Contains(body, " new SET") && !strings.Contains(body, "INTO new") && !strings.Contains(body, "FROM new") {
			run("ask", "UPDATE", old.Replace(body))
			run("ask", "DELETE", old.Replace(body))
		}
	}
	fixed := n

	// Random bodies: a FROM of one or two items, each named new, old or d, naming
	// mostly columns in view: those of the items and of the firing row.
	r := rand.New(rand.NewSource(43))
	pick := func(s ...string) string { return s[r.Intn(len(s))] }
	var view []string
	col := func() string {
		if len(view) > 0 && r.Intn(8) > 0 {
			return pick(view...)
		}
		return pick("new.", "new.", "old.") + pick("id", "kind", "v", "z", "rowid")
	}
	var from, cond func(depth int) string
	from = func(depth int) string {
		names := []string{"new", "old", "d"}
		r.Shuffle(3, func(i, j int) { names[i], names[j] = names[j], names[i] })
		item := func(name string) string {
			tab := pick("doc", "doc", "kind", "kind", "(SELECT * FROM doc)", "(SELECT id, "+pick("new.", "old.")+pick("kind", "v", "z")+" AS v FROM doc)")
			cols := []string{"id", "v"}
			switch tab {
			case "doc":
				cols = []string{"id", "kind", "v", "rowid"}
			case "kind":
				cols = []string{"code", "side", "rowid"}
			}
			for _, c := range cols {
				view = append(view, name+"."+c)
			}
			return tab + " " + name
		}
		first := item(names[0])
		if depth > 0 || r.Intn(2) == 0 {
			return first
		}
		if r.Intn(3) == 0 {
			return first + ", " + item(names[1])
		}
		return first + pick(" JOIN ", " LEFT JOIN ") + item(names[1]) + " ON " + cond(1)
	}
	cond = func(depth int) string {
		in := len(view)
		defer func() { view = view[:in] }()
		switch k := r.Intn(8); {
		case k == 0 && depth < 2:
			f := from(depth + 1)
			return `EXISTS(SELECT 1 FROM ` + f + ` WHERE ` + cond(depth+1) + `)`
		case k == 1 && depth < 2:
			x, f := col(), from(depth+1)
			return x + ` IN (SELECT ` + col() + ` FROM ` + f + `)`
		case k == 2 && depth < 2:
			return cond(depth+1) + pick(" AND ", " OR ") + cond(depth+1)
		case k < 5:
			return col() + pick(" = ", " = ", " < ") + pick("7", "'8'", "'S'", "40", "3")
		}
		return col() + " = " + col()
	}
	count := 6000
	if testing.Short() {
		count = 1000
	}
	for i := 0; i < count; i++ {
		view = view[:0]
		f := from(0)
		sel := fmt.Sprintf("SELECT %s FROM %s", col(), f)
		if r.Intn(4) == 0 {
			sel = "SELECT count(*) FROM " + f
		}
		if r.Intn(3) > 0 {
			sel += " WHERE " + cond(0)
		}
		body := "INSERT INTO seen " + sel
		if strings.HasPrefix(sel, "SELECT count") {
			body = "INSERT INTO seen VALUES((" + sel + "))"
		}
		run(pick("ask", "ask", "ask", "askw"), pick("INSERT", "INSERT", "UPDATE", "DELETE"), body)
	}
	t.Logf("%d fixed and %d random bodies: %d differ from C, %d refused by both, %d declined", fixed, n-fixed, fails, refused, declined)
}
