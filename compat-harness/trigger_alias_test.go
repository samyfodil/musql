package compat

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestTriggerTableNamedNewOrOld: in a trigger, "new.v" is the column of a FROM
// item named new when that item has one, and the firing row's only when no item of
// the SELECT does (resolve.c, lookupName: "cnt==0 && zDb==0"). "new.rowid" is
// the firing row's all the same, a rowid being tried last. Every body is compared
// with the C library: one refuses the statement when the other does, or both
// leave the same rows.
func TestTriggerTableNamedNewOrOld(t *testing.T) {
	m, c := openJournalModePair(t, true)
	setup := []string{
		`CREATE TABLE doc(id INTEGER PRIMARY KEY, kind INT, v TEXT)`, `CREATE INDEX doc_kind ON doc(kind)`,
		`CREATE TABLE kind(code INTEGER PRIMARY KEY, side TEXT COLLATE NOCASE)`,
		`CREATE TABLE new(id INTEGER PRIMARY KEY, a)`,
		`CREATE TABLE ask(id INTEGER PRIMARY KEY, kind TEXT, v, z, lim)`,
		`CREATE TABLE askw(id INTEGER PRIMARY KEY, kind TEXT, v, z, lim) WITHOUT ROWID`,
		`CREATE TABLE seen(a)`,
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
		`INSERT INTO seen SELECT new.v FROM doc new`,
		`INSERT INTO seen SELECT NEW.v || new.z FROM doc AS New WHERE new.kind = 7`,
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE new.kind = NEW.kind`,
		`INSERT INTO seen SELECT new.side FROM kind new WHERE new.side = 'S'`,
		`INSERT INTO seen SELECT new.a FROM new`,
		`INSERT INTO seen SELECT new.a || new.v FROM new`,
		`INSERT INTO seen SELECT d.id FROM doc d JOIN doc new ON d.id = new.id WHERE new.kind = 7`,
		`INSERT INTO seen SELECT d.id FROM doc d JOIN kind new ON d.kind = new.code AND new.side = d.v`,
		`INSERT INTO seen SELECT a.id FROM doc a JOIN (doc new JOIN kind k ON new.kind = k.code) ON a.id = new.id`,
		`INSERT INTO seen SELECT (SELECT new.v FROM kind WHERE code = 7) FROM doc new`,
		`INSERT INTO seen SELECT (SELECT new.side FROM doc WHERE id = 1) FROM kind new`,
		`INSERT INTO seen SELECT (SELECT max(new.v) FROM doc new)`,
		`INSERT INTO seen SELECT new.v FROM (SELECT id, 'q' AS v FROM doc) new`,
		`INSERT INTO seen SELECT x.w || new.v FROM (SELECT NEW.v AS w, d.id FROM doc d) x JOIN doc new ON x.id = new.id`,
		`INSERT INTO seen WITH new AS (SELECT id, 'q' AS v FROM doc) SELECT new.v FROM new`,
		`INSERT INTO seen SELECT new.v FROM doc new UNION SELECT new.z`,
		`INSERT INTO seen SELECT new.v FROM doc new ORDER BY new.id DESC LIMIT new.lim`,
		`INSERT INTO seen SELECT new.kind FROM doc new GROUP BY new.kind HAVING count(*) = new.lim`,
		`INSERT INTO seen SELECT sum(new.kind) OVER (ORDER BY new.id) FROM doc new`,
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE new.kind IN (SELECT new.kind FROM kind k)`,
		`INSERT INTO seen SELECT new.nope FROM doc new`,
		`INSERT INTO seen SELECT main.new.v FROM doc new`,
		`INSERT INTO seen SELECT new.rowid FROM doc new`,
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE new.rowid = 3`,
		`INSERT INTO seen SELECT count(*) FROM doc new WHERE new.rowid = 40`,
		`INSERT INTO seen SELECT max(new.rowid) FROM doc new`,
		`INSERT INTO seen SELECT DISTINCT new.oid FROM doc new`,
		`INSERT INTO seen SELECT new.rowid FROM doc new GROUP BY new.rowid`,
		`INSERT INTO seen SELECT max(new.kind) FROM doc new GROUP BY new.rowid HAVING new.rowid = 40`,
		`INSERT INTO seen SELECT new.rowid + row_number() OVER () FROM doc new`,
		`INSERT INTO seen SELECT d.id FROM kind d JOIN doc new ON new._rowid_ = d.code + 32`,
		`INSERT INTO seen SELECT new.rowid FROM doc a JOIN (doc new JOIN kind k ON new.kind = k.code) ON a.id = new.id`,
		`UPDATE new SET a = new.a || new.v`,
		`UPDATE new SET a = 'u' WHERE new.id = 1`,
		`UPDATE new SET a = 'u' WHERE new.rowid = 1`,
		`UPDATE new SET a = 'u' WHERE new.rowid = 40`,
		`UPDATE new SET a = new.v FROM doc d WHERE d.id = new.id`,
		`UPDATE new SET a = (SELECT new.a || new.z FROM kind WHERE code = 7)`,
		`UPDATE doc SET v = new.a FROM new WHERE new.id = doc.id`,
		`UPDATE doc SET v = new.v FROM kind AS new WHERE new.code = doc.kind`,
		`DELETE FROM new WHERE new.a = 'x' AND new.kind = 8`,
		`DELETE FROM new WHERE new.rowid = 40`,
		`DELETE FROM new WHERE new.id IN (SELECT new.id FROM doc new WHERE new.kind = 7)`,
		`INSERT INTO new VALUES(2, 'dup') ON CONFLICT(id) DO UPDATE SET a = new.a || excluded.a || new.z`,
		`INSERT INTO new VALUES(2, 'dup') ON CONFLICT(id) DO UPDATE SET a = new.id`,
		`INSERT INTO new VALUES(2, 'dup') ON CONFLICT(id) DO UPDATE SET a = new.rowid`,
	} {
		old := strings.NewReplacer("doc new", "doc old", "kind new", "kind old", "kind AS new", "kind AS old", ") new", ") old",
			"new.", "old.", "NEW.", "OLD.", "New", "Old", "WITH new", "WITH old", "FROM new", "FROM old", "UPDATE new", "UPDATE new AS old")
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
