package compat

import (
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// THE NAMES A FLATTENED JOIN BRINGS WITH IT.
//
// C binds every name to a cursor before flattenSubquery moves a body's tables
// into the select that reads it; this engine moves them by name and binds
// after. A view joining "doc d" and "kind k" put its d in the subquery that
// read it, and that subquery's reference to the d of the query around it then
// read the view's: a row was compared with itself, and nothing said so.

// enclosingNameDocs is what ends the definition of doc: a subquery that reads
// one table is flattened only where that is a rowid table.
var enclosingNameDocs = []string{"", " WITHOUT ROWID"}

// enclosingNameSchema is what every query of these tests reads.
func enclosingNameSchema(doc string) []string {
	return []string{
		`CREATE TABLE doc(id INTEGER PRIMARY KEY, kind TEXT NOT NULL, n INT)` + doc,
		`CREATE TABLE kind(code TEXT PRIMARY KEY, side TEXT NOT NULL)`,
		`CREATE TABLE line(id INTEGER PRIMARY KEY, doc INT, qty INT)`,
		`CREATE INDEX line_doc ON line(doc)`,
		`INSERT INTO doc VALUES(1,'F',2),(2,'F',2),(3,'A',1),(4,'A',9),(5,'Q',5),(7,'F',NULL)`,
		`INSERT INTO kind VALUES('F','C'),('A','S'),('X','C')`,
		`INSERT INTO line VALUES(1,1,5),(2,1,7),(3,3,1),(4,5,2),(5,9,9)`,
	}
}

// enclosingNameRows is what a query answers, a row a line.
func enclosingNameRows(db *sql.DB, q string) (string, error) {
	rows, err := db.Query(q)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	v, p := make([]any, len(cols)), make([]any, len(cols))
	for i := range v {
		p[i] = &v[i]
	}
	var b strings.Builder
	for rows.Next() {
		if err := rows.Scan(p...); err != nil {
			return "", err
		}
		fmt.Fprintln(&b, v...)
	}
	return b.String(), rows.Err()
}

// sameRows fails unless q answers the same on both engines.
func sameRows(t *testing.T, c, m *sql.DB, what, q string) {
	t.Helper()
	want, err := enclosingNameRows(c, q)
	if err != nil {
		t.Fatalf("cgo %s: %v", q, err)
	}
	if got, err := enclosingNameRows(m, q); err != nil || got != want {
		t.Errorf("%s\n  cgo:   %q\n  musql: %q %v", what, want, got, err)
	}
}

// TestEnclosingNameForms: every way to read a view, CTE or FROM subquery from
// a correlated subquery, the enclosing table under an alias of the body's own,
// under the name of the body's table, in another case and quoted.
func TestEnclosingNameForms(t *testing.T) {
	bodies := []struct{ name, sql string }{
		{"join", "SELECT d.id, d.kind, k.side FROM doc d JOIN kind k ON k.code = d.kind"},
		{"left join", "SELECT d.id, d.kind, k.side FROM doc d LEFT JOIN kind k ON k.code = d.kind"},
		{"where", "SELECT d.id, d.kind, k.side FROM doc d, kind k WHERE k.code = d.kind AND d.id > 1"},
		{"expressions", "SELECT d.id + 1 AS id, d.kind AS kind, lower(k.side) AS side FROM doc d JOIN kind k ON k.code = d.kind"},
		{"distinct", "SELECT DISTINCT d.id, d.kind, k.side FROM doc d JOIN kind k ON k.code = d.kind"},
		{"group by", "SELECT d.id, d.kind, max(k.side) AS side FROM doc d JOIN kind k ON k.code = d.kind GROUP BY d.id, d.kind"},
		{"union all", "SELECT d.id, d.kind, k.side FROM doc d JOIN kind k ON k.code = d.kind UNION ALL SELECT d.id, d.kind, 'z' FROM doc d"},
		{"one table", "SELECT d.id, d.kind, d.kind AS side FROM doc d WHERE d.id <> 4"},
		{"subquery", "SELECT d.id, d.kind, k.side FROM (SELECT * FROM doc) d JOIN kind k ON k.code = d.kind"},
	}
	// %[1]s is the enclosing FROM item, %[2]s how a reference spells it, and
	// {col|cond} a select of col from the body, as t, where cond holds.
	forms := []string{
		"SELECT count(*) FROM %[1]s WHERE EXISTS ({1|t.id <> %[2]s.id})",
		"SELECT %[2]s.id FROM %[1]s WHERE NOT EXISTS ({1|t.id < %[2]s.id AND t.kind = %[2]s.kind}) ORDER BY 1",
		"SELECT %[2]s.id FROM %[1]s WHERE %[2]s.n IN ({t.id|t.id <> %[2]s.id}) ORDER BY 1",
		"SELECT %[2]s.id FROM %[1]s WHERE %[2]s.id > ({min(t.id)|t.kind = %[2]s.kind}) ORDER BY 1",
		"SELECT %[2]s.id, ({count(*)|t.id <> %[2]s.id AND side <> %[2]s.kind}) FROM %[1]s ORDER BY 1",
		"SELECT %[2]s.id FROM %[1]s ORDER BY ({count(*)|t.id < %[2]s.id}) DESC, 1",
		"SELECT %[2]s.id, x.id FROM %[1]s JOIN line x ON x.doc = %[2]s.id AND EXISTS ({1|t.id > %[2]s.id}) ORDER BY 1, 2",
		"SELECT %[2]s.id FROM %[1]s WHERE EXISTS ({1|t.id < %[2]s.id AND EXISTS (SELECT 1 FROM v u WHERE u.id > t.id AND u.id < %[2]s.id)}) ORDER BY 1",
		"SELECT %[2]s.id FROM %[1]s WHERE EXISTS ({1|t.id <> %[2]s.id}) AND %[2]s.id IN ({t.id|t.kind = %[2]s.kind}) ORDER BY 1",
		// n is a column of the enclosing table that the body leaves out.
		"SELECT %[2]s.id FROM %[1]s WHERE EXISTS ({1|t.id = n}) ORDER BY 1",
		"UPDATE %[1]s SET n = ({count(*)|t.id < %[2]s.id}) WHERE EXISTS ({1|t.id <> %[2]s.id AND t.kind = %[2]s.kind})",
		"DELETE FROM %[1]s WHERE NOT EXISTS ({1|t.id > %[2]s.id AND t.kind = %[2]s.kind})",
	}
	// fill writes the body's select in place of each {col|cond}.
	fill := func(form, with, item string) string {
		for {
			before, rest, found := strings.Cut(form, "{")
			if !found {
				return form
			}
			sel, after, _ := strings.Cut(rest, "}")
			col, cond, _ := strings.Cut(sel, "|")
			form = before + with + "SELECT " + col + " FROM " + item + " WHERE " + cond + after
		}
	}
	c, m := boundPair(t, enclosingNameSchema(""))
	both := func(s string) {
		t.Helper()
		if _, err := c.Exec(s); err != nil {
			t.Fatalf("cgo %s: %v", s, err)
		}
		if _, err := m.Exec(s); err != nil {
			t.Errorf("musql %s: %v", s, err)
		}
	}
	bare := strings.NewReplacer("doc d", "doc", "kind k", "kind", ") d", ") doc", "d.", "doc.", "k.", "kind.")
	for _, b := range bodies {
		for _, own := range []struct {
			body    string
			outer   [][2]string // the enclosing FROM item and a reference to it
			through string      // a view on the view, with the same alias again
		}{
			{b.sql, [][2]string{{"doc AS d", "d"}, {"doc AS D", `"d"`}, {`doc AS "d"`, "[D]"}, {"doc AS k", "K"}},
				"SELECT d.id, d.kind, k.side FROM v d JOIN kind k ON k.side = d.side"},
			{bare.Replace(b.sql), [][2]string{{"doc", "doc"}, {"doc", `"Doc"`}, {"doc AS kind", "KIND"}},
				"SELECT doc.id, doc.kind, kind.side FROM v doc JOIN kind ON kind.side = doc.side"},
		} {
			both("CREATE VIEW v AS " + own.body)
			both("CREATE VIEW w AS " + own.through)
			for _, src := range []struct{ name, with, item string }{
				{"view", "", "v t"},
				{"view on a view", "", "w t"},
				{"CTE", "WITH c AS (" + own.body + ") ", "c t"},
				{"subquery", "", "(" + own.body + ") t"},
			} {
				for _, o := range own.outer {
					for _, f := range forms {
						q := fill(fmt.Sprintf(strings.ReplaceAll(f, "%[2]s", o[1]), o[0]), src.with, src.item)
						what := b.name + " through a " + src.name + ": " + q
						if strings.HasPrefix(q, "SELECT") {
							sameRows(t, c, m, what, q)
							continue
						}
						both("BEGIN")
						both(q)
						sameRows(t, c, m, what, "SELECT * FROM doc ORDER BY 1")
						both("ROLLBACK")
					}
				}
			}
			both("DROP VIEW w")
			both("DROP VIEW v")
		}
	}
}

// TestEnclosingNameStatements: names from outside the subquery that are no
// alias of an enclosing SELECT (a trigger's NEW and OLD, an upsert's target
// and excluded, an UPDATE's FROM), names the flattener made up itself, and a
// copy of a body's column landing in a subquery that has the name already.
func TestEnclosingNameStatements(t *testing.T) {
	schema := []string{
		`CREATE VIEW v AS SELECT d.id, d.kind, k.side FROM doc d JOIN kind k ON k.code = d.kind`,
		`CREATE VIEW vnew AS SELECT new.id, new.kind, k.side FROM doc new JOIN kind k ON k.code = new.kind`,
		`CREATE VIEW vrnd AS SELECT d.id, d.kind, k.side, random() AS r FROM doc d JOIN kind k ON k.code = d.kind`,
		`CREATE TABLE log(what, n)`,
	}
	for _, group := range []struct{ setup, queries []string }{
		{[]string{
			`CREATE TRIGGER a AFTER UPDATE ON doc BEGIN
			   INSERT INTO log SELECT 'new', count(*) FROM vnew t WHERE t.id <> NEW.id;
			   INSERT INTO log SELECT 'both', count(*) FROM v t WHERE t.id < NEW.id AND t.kind <> OLD.kind;
			   INSERT INTO log SELECT 'deep', count(*) FROM doc d WHERE EXISTS (SELECT 1 FROM v t WHERE t.id <> d.id AND t.id <> NEW.id);
			 END`,
			`UPDATE doc SET n = 0 WHERE id > 2`,
		}, []string{`SELECT what, n FROM log ORDER BY rowid`}},
		{[]string{
			`CREATE TRIGGER a AFTER DELETE ON line WHEN EXISTS (SELECT 1 FROM v t WHERE t.id <> OLD.doc AND t.side = 'S') BEGIN
			   INSERT INTO log VALUES ('gone', OLD.id);
			 END`,
			`DELETE FROM line`,
		}, []string{`SELECT what, n FROM log ORDER BY rowid`}},
		{[]string{
			`INSERT INTO doc AS d VALUES (1, 'F', 3), (4, 'A', 3) ON CONFLICT DO UPDATE SET n = (SELECT count(*) FROM v t WHERE t.id <> d.id AND t.id < excluded.id + 3)`,
		}, []string{`SELECT * FROM doc ORDER BY 1`}},
		{[]string{
			`UPDATE doc AS d SET n = (SELECT count(*) FROM v t WHERE t.id < d.id) FROM kind k
			 WHERE k.code = d.kind AND EXISTS (SELECT 1 FROM v t WHERE t.id <> d.id AND t.side = k.side AND t.id > 3)`,
		}, []string{`SELECT * FROM doc ORDER BY 1`}},
		{nil, []string{
			`SELECT i FROM (SELECT id AS i, kind FROM doc) WHERE EXISTS (SELECT 1 FROM (SELECT id AS j FROM line) WHERE j <> i AND j < 2) ORDER BY 1`,
			`SELECT i FROM (SELECT d.id AS i, k.side FROM doc d JOIN kind k ON k.code = d.kind) WHERE EXISTS (SELECT 1 FROM (SELECT d.id AS j FROM doc d JOIN kind k ON k.code = d.kind) WHERE j > i) ORDER BY 1`,
			`SELECT i, (SELECT count(*) FROM (SELECT j, l FROM (SELECT id AS j FROM line), (SELECT id AS l, kind FROM doc) JOIN kind ON code = kind WHERE j < l) WHERE l <> i) FROM (SELECT id AS i, n FROM doc) ORDER BY 1`,
			// "FROM c, c" leaves neither c a name, in a subquery of a query whose own
			// item has none.
			`WITH c AS (SELECT id FROM doc WHERE id > 2) SELECT i, x.id FROM line x JOIN (SELECT id AS i, n FROM doc) ON i = x.doc AND EXISTS (SELECT 1 FROM c, c WHERE i > 1) ORDER BY 1, 2`,
			`SELECT t.id, (SELECT count(*) FROM doc d WHERE d.id < t.id) FROM vrnd t ORDER BY 1`,
			`SELECT t.id, (SELECT t.id FROM doc d WHERE d.id = 7) FROM vrnd t ORDER BY 1`,
			`SELECT x.id, t.id FROM line x JOIN v t ON t.id = x.doc AND EXISTS (SELECT 1 FROM doc d WHERE d.id > t.id AND d.kind = t.kind) ORDER BY 1, 2`,
			`SELECT x.id, t.id FROM line x JOIN v t ON t.id = x.doc AND EXISTS (SELECT 1 FROM doc d WHERE n = 9 AND kind = t.kind) ORDER BY 1, 2`,
			// No t inside has an n, so t.n is the enclosing t's: an id, which the
			// table under it calls n for something else.
			`SELECT t.id FROM (SELECT d.id, d.id AS n FROM doc d) t WHERE EXISTS (SELECT 1 FROM line t WHERE t.id = t.n) ORDER BY 1`,
			`SELECT t.id, (SELECT count(*) FROM (SELECT DISTINCT id FROM line) t WHERE t.id = t.n) FROM (SELECT d.id, d.id AS n FROM doc d) t ORDER BY 1`,
			`SELECT x.id, t.id FROM line x JOIN (SELECT d.id, d.id AS n, k.side FROM doc d JOIN kind k ON k.code = d.kind) t ON t.id = x.doc AND EXISTS (SELECT 1 FROM line t WHERE t.id = t.n) ORDER BY 1, 2`,
			`SELECT d.id FROM doc d WHERE EXISTS (SELECT 1 FROM (SELECT s.id, d.side FROM (SELECT * FROM doc WHERE n = d.n) s JOIN kind d ON d.code = s.kind) t WHERE t.id <> d.id) ORDER BY 1`,
			`SELECT d.id, (SELECT count(*) FROM v t LEFT JOIN v u ON u.id = d.id WHERE t.id <> d.id) FROM doc d ORDER BY 1`,
			`SELECT d.id, k.side FROM v d JOIN kind k ON k.side = d.side WHERE EXISTS (SELECT 1 FROM v t WHERE t.id <> d.id AND t.side = k.side) ORDER BY 1, 2`,
			`SELECT d.id, (SELECT sum(t.id + d.id) OVER (ORDER BY t.id) FROM v t WHERE t.id <> d.id ORDER BY t.id LIMIT 1) FROM doc d ORDER BY 1`,
			`SELECT d.id FROM doc d WHERE (d.id, d.kind) IN (SELECT t.id, t.kind FROM v t WHERE d.id > 1) ORDER BY 1`,
			`SELECT d.id FROM line d WHERE EXISTS (SELECT 1 FROM v t WHERE t.id = rowid) ORDER BY 1`,
		}},
	} {
		for _, doc := range enclosingNameDocs {
			c, m := boundPair(t, slices.Concat(enclosingNameSchema(doc), schema, group.setup))
			for _, q := range group.queries {
				sameRows(t, c, m, strings.Join(slices.Concat(group.setup, []string{q}), ";\n"), q)
			}
		}
	}
}

// nameGen writes queries whose subquery reads a view, a CTE or a FROM-clause
// subquery and names a table of an enclosing query, every alias drawn from
// one short list, so an alias inside the body is often the enclosing one's.
type nameGen struct {
	*rand.Rand
	views int // v0 .. v<views-1> exist
}

func (g *nameGen) of(s ...string) string { return s[g.Intn(len(s))] }

// alias is a name that is none of not.
func (g *nameGen) alias(not ...string) string {
	for {
		a := g.of("d", "k", "o", "t", "doc", "kind")
		if !strings.Contains(" "+strings.Join(not, " ")+" ", " "+a+" ") {
			return a
		}
	}
}

// ref is a reference to the alias a, in another case or quoted at times.
func (g *nameGen) ref(a string) string {
	switch g.Intn(6) {
	case 0:
		return strings.ToUpper(a)
	case 1:
		return `"` + a + `"`
	}
	return a
}

// item is table under alias a, without AS where a is the table's own name.
func (g *nameGen) item(table, a string) string {
	if table == a {
		return table
	}
	return table + g.of(" ", " AS ") + g.ref(a)
}

// body is a select with the columns id, kind and side, and at times an n that
// is not the n of doc. One written inside a query names its item o at times.
func (g *nameGen) body(o string) string {
	d := g.alias("kind")
	k := g.alias(d, "doc")
	l := g.alias(d, k)
	doc, kind := g.item("doc", d), g.item("kind", k)
	if g.views > 0 && g.Intn(5) == 0 {
		doc = g.item(fmt.Sprintf("v%d", g.Intn(g.views)), d)
	}
	cols := fmt.Sprintf("%s.id, %s.kind, %s.side", g.ref(d), g.ref(d), g.ref(k))
	on := fmt.Sprintf("%s.code = %s.kind", g.ref(k), g.ref(d))
	if o != "" && g.Intn(4) == 0 {
		if g.Intn(2) == 0 {
			return fmt.Sprintf("SELECT %s.id, %s.kind, %s.kind AS side FROM %s WHERE %s.id <> %s.id", d, d, d, doc, d, g.ref(o))
		}
		return fmt.Sprintf("SELECT %s FROM %s JOIN %s ON %s WHERE %s.id <= %s.id", cols, doc, kind, on, d, g.ref(o))
	}
	switch g.Intn(20) {
	case 0:
		return fmt.Sprintf("SELECT %s FROM %s LEFT JOIN %s ON %s", cols, doc, kind, on)
	case 1:
		return fmt.Sprintf("SELECT %s FROM %s, %s WHERE %s AND %s.id < 6", cols, doc, kind, on, d)
	case 2:
		return fmt.Sprintf("SELECT DISTINCT %s FROM %s JOIN %s ON %s", cols, doc, kind, on)
	case 3:
		return fmt.Sprintf("SELECT %s FROM %s JOIN %s ON %s GROUP BY %s.id, %s.kind, %s.side", cols, doc, kind, on, d, d, k)
	case 4:
		return fmt.Sprintf("SELECT %s FROM %s JOIN %s ON %s UNION ALL SELECT %s.id, %s.kind, 'z' FROM %s", cols, doc, kind, on, d, d, doc)
	case 5:
		return fmt.Sprintf("SELECT %s.id, %s.kind, upper(%s.kind) AS side FROM %s", d, d, d, doc)
	case 6:
		return fmt.Sprintf("SELECT %s.id + 1 AS id, %s.kind, %s.kind AS side FROM %s WHERE %s.id > 1", d, d, d, doc, d)
	case 7:
		return fmt.Sprintf("SELECT %s FROM %s JOIN %s ON %s JOIN %s ON %s.doc = %s.id", cols, doc, kind, on, g.item("line", l), l, d)
	case 8:
		return fmt.Sprintf("SELECT %s FROM (SELECT * FROM doc) %s JOIN %s ON %s", cols, d, kind, on)
	case 9:
		return fmt.Sprintf("SELECT %s, random() AS r FROM %s JOIN %s ON %s", cols, doc, kind, on)
	case 10:
		return fmt.Sprintf("SELECT %s FROM %s JOIN %s ON %s ORDER BY %s.id DESC, %s.kind LIMIT 3", cols, doc, kind, on, d, d)
	case 11:
		return fmt.Sprintf("SELECT %s.id + 1 AS id, %s.kind AS kind, lower(%s.side) AS side FROM %s JOIN %s ON %s", d, d, k, doc, kind, on)
	case 12:
		return fmt.Sprintf("SELECT %s.id, %s.kind, (SELECT %s.side FROM %s WHERE %s) AS side FROM %s", d, d, k, kind, on, doc)
	case 13:
		return fmt.Sprintf("SELECT %s.id, %s.kind, %s.kind AS side FROM %s UNION ALL SELECT id, kind, 'z' FROM doc", d, d, d, doc)
	case 14:
		return fmt.Sprintf("SELECT %s FROM %s JOIN %s ON %s WHERE EXISTS (SELECT 1 FROM line WHERE line.doc = %s.id)", cols, doc, kind, on, d)
	case 15:
		return fmt.Sprintf("SELECT %s, %s.id AS n FROM %s JOIN %s ON %s", cols, d, doc, kind, on)
	case 16:
		return fmt.Sprintf("SELECT %s.id, %s.kind, %s.kind AS side, %s.id AS n FROM %s", d, d, d, d, doc)
	}
	return fmt.Sprintf("SELECT %s FROM %s JOIN %s ON %s", cols, doc, kind, on)
}

// source is a FROM item with a body's columns, its alias, and the WITH it
// needs in front of the select that reads it. In a subquery of a query with
// the item o it is at times a table that has none of them but id, so that a
// name qualified by its alias reaches past it.
func (g *nameGen) source(o string) (with, item, alias string) {
	alias = g.alias()
	if o != "" && g.Intn(8) == 0 {
		return "", g.item("line", alias), alias
	}
	switch g.Intn(5) {
	case 4:
		in := g.alias()
		x := g.alias(in)
		return "", fmt.Sprintf("(SELECT %s.id, %s.kind, %s.side FROM (%s) %s JOIN %s ON %s.doc = %s.id) %s",
			in, in, in, g.body(o), in, g.item("line", x), x, in, g.ref(alias)), alias
	case 0:
		return "", "(" + g.body(o) + ") " + g.ref(alias), alias
	case 1:
		return "WITH c AS (" + g.body(o) + ") ", "c " + g.ref(alias), alias
	}
	v := fmt.Sprintf("v%d", g.Intn(g.views))
	if g.Intn(4) == 0 {
		return "", v, v
	}
	return "", v + " " + g.ref(alias), alias
}

// where relates the item t to the enclosing item o.
func (g *nameGen) where(t, o string) string {
	switch g.Intn(8) {
	case 7:
		return fmt.Sprintf("%s.id >= %s.n", g.ref(o), g.ref(t))
	case 0:
		return fmt.Sprintf("%s.id = %s.id", g.ref(t), g.ref(o))
	case 1:
		return fmt.Sprintf("%s.kind = %s.kind AND %s.id < %s.id", g.ref(t), g.ref(o), g.ref(t), g.ref(o))
	case 2:
		return fmt.Sprintf("%s.side > %s.kind", g.ref(t), g.ref(o))
	case 3:
		return fmt.Sprintf("%s.id = %s.n", g.ref(t), g.ref(o))
	case 4:
		return fmt.Sprintf("side <> %s.kind", g.ref(o))
	case 5:
		if g.Intn(2) == 0 {
			// n is a column of doc alone, which the bodies leave out.
			return fmt.Sprintf("%s.id = n", g.ref(t))
		}
	}
	return fmt.Sprintf("%s.id <> %s.id", g.ref(t), g.ref(o))
}

// sub is a subquery selecting col of a source, correlated to o, and at times
// one more level down.
func (g *nameGen) sub(col, o string, depth int) string {
	with, item, t := g.source(o)
	w := g.where(t, o)
	if g.Intn(4) == 0 {
		x := g.alias(t)
		item += g.of(" JOIN ", " LEFT JOIN ") + g.item("line", x) + fmt.Sprintf(" ON %s.doc = %s.%s", x, g.of(t, o), "id")
	}
	if depth > 0 {
		in := g.of(t, o)
		w += g.of(" AND ", " OR ") + g.of("", "NOT ") + "EXISTS (" + g.sub("1", in, depth-1) + ")"
	}
	c := col
	if c != "1" {
		c = fmt.Sprintf("%s(%s.%s)", g.of("max", "min", "count", "sum"), g.ref(g.of(t, t, t, t, t, t, t, o)), col)
		if g.Intn(6) == 0 {
			c += fmt.Sprintf(" + %s.id", g.ref(o))
		}
	}
	return fmt.Sprintf("%sSELECT %s FROM %s WHERE %s", with, c, item, w)
}

// cond is a condition on the enclosing item o that reads a subquery.
func (g *nameGen) cond(o string) string {
	depth := 0
	if g.Intn(4) == 0 {
		depth = 1
	}
	switch g.Intn(4) {
	case 0:
		return "NOT EXISTS (" + g.sub("1", o, depth) + ")"
	case 1:
		with, item, t := g.source(o)
		return fmt.Sprintf("%s.id %sIN (%sSELECT %s.id FROM %s WHERE %s)", g.ref(o), g.of("", "NOT "), with, g.ref(t), item, g.where(t, o))
	case 2:
		return fmt.Sprintf("%s.id > (%s)", g.ref(o), g.sub("id", o, depth))
	}
	return "EXISTS (" + g.sub("1", o, depth) + ")"
}

// query is a statement and, where it writes, the select that shows what it did.
func (g *nameGen) query() []string {
	o := g.alias("kind")
	from := g.item("doc", o)
	if g.Intn(6) == 0 {
		from = "(SELECT * FROM doc) " + g.ref(o)
	}
	if g.Intn(5) == 0 {
		// The enclosing item is a view, CTE or subquery itself.
		with, item, a := g.source("")
		q := g.cond(a)
		q = strings.ReplaceAll(q, ".n", ".side")
		if strings.Contains(q, "WITH c") {
			with = strings.Replace(with, "WITH c ", "WITH c2 ", 1)
			item = strings.Replace(item, "c ", "c2 ", 1)
		}
		switch g.Intn(4) {
		case 0:
			return []string{fmt.Sprintf("%sSELECT count(*) FROM %s WHERE %s", with, item, q)}
		case 1:
			return []string{fmt.Sprintf("%sSELECT %s.side, count(*) FROM %s WHERE %s GROUP BY %s.side ORDER BY 1", with, a, item, q, a)}
		case 2:
			x := g.alias(a, "kind")
			return []string{fmt.Sprintf("%sSELECT %s.id, %s.id FROM %s JOIN %s ON %s.kind = %s.kind WHERE %s ORDER BY 1, 2, %s.side",
				with, a, x, item, g.item("doc", x), x, a, q, a)}
		}
		return []string{fmt.Sprintf("%sSELECT %s.id, %s.side FROM %s WHERE %s ORDER BY 1, 2", with, a, a, item, q)}
	}
	if g.Intn(12) == 0 {
		return []string{fmt.Sprintf("SELECT count(*) FROM %s WHERE %s", from, g.cond(o))}
	}
	switch g.Intn(8) {
	case 0:
		return []string{fmt.Sprintf("SELECT %s.id, (%s) FROM %s ORDER BY 1", o, g.sub("id", o, g.Intn(2)), from)}
	case 1:
		return []string{fmt.Sprintf("SELECT %s.id FROM %s ORDER BY (%s), %s.id", o, from, g.sub("id", o, g.Intn(2)), o)}
	case 2:
		p := g.alias(o, "doc")
		return []string{fmt.Sprintf("SELECT %s.id, %s.code FROM %s %sJOIN %s ON %s.code = %s.kind AND %s ORDER BY 1, 2",
			o, p, from, g.of("", "LEFT "), g.item("kind", p), p, o, g.cond(o))}
	case 3:
		return []string{fmt.Sprintf("UPDATE %s SET n = (%s) WHERE %s", g.item("doc", o), g.sub("id", o, 0), g.cond(o)),
			"SELECT id, kind, n FROM doc ORDER BY 1"}
	case 4:
		return []string{fmt.Sprintf("DELETE FROM %s WHERE %s", g.item("doc", o), g.cond(o)),
			"SELECT id, kind, n FROM doc ORDER BY 1"}
	}
	return []string{fmt.Sprintf("SELECT %s.id FROM %s WHERE %s ORDER BY 1", o, from, g.cond(o))}
}

// TestEnclosingNameRandom compares generated queries with C SQLite. One this
// engine refuses to run is no divergence: only an answer can be wrong.
func TestEnclosingNameRandom(t *testing.T) {
	n, seed := 30, int64(fuzzSeed)
	if v, err := strconv.Atoi(os.Getenv("COMPAT_FUZZ_N")); err == nil && v > 0 {
		n = v
	}
	if v, err := strconv.ParseInt(os.Getenv("COMPAT_FUZZ_SEED"), 10, 64); err == nil {
		seed = v
	}
	for _, doc := range enclosingNameDocs {
		t.Run("doc"+doc, func(t *testing.T) { enclosingNameRandom(t, doc, n, seed) })
	}
}

func enclosingNameRandom(t *testing.T, doc string, n int, seed int64) {
	c, m := boundPair(t, enclosingNameSchema(doc))
	both := func(s string) {
		t.Helper()
		if _, err := c.Exec(s); err != nil {
			t.Fatalf("cgo %s: %v", s, err)
		}
		if _, err := m.Exec(s); err != nil {
			t.Fatalf("musql %s: %v", s, err)
		}
	}
	answer := func(db *sql.DB, qs []string) (string, error) {
		if len(qs) == 2 {
			if _, err := db.Exec(qs[0]); err != nil {
				return "", err
			}
		}
		return enclosingNameRows(db, qs[len(qs)-1])
	}
	g := &nameGen{Rand: rand.New(rand.NewSource(seed))}
	same, refused, declined := 0, 0, 0
	for range n {
		var views []string
		for g.views = 0; g.views < 4; g.views++ {
			views = append(views, fmt.Sprintf("CREATE VIEW v%d AS %s", g.views, g.body("")))
			both(views[g.views])
		}
		for range 10 {
			qs := g.query()
			both("BEGIN")
			want, ce := answer(c, qs)
			got, me := answer(m, qs)
			both("ROLLBACK")
			switch {
			case ce != nil && me != nil:
				refused++
			case ce == nil && me != nil:
				declined++
				t.Logf("declined: %v\n%s", me, qs[0])
			case ce != nil || got != want:
				t.Errorf("seed %d\n%s;\n%s\n  cgo:   %q %v\n  musql: %q", seed, strings.Join(views, ";\n"), qs[0], want, ce, got)
			default:
				same++
			}
		}
		for i := range views {
			both(fmt.Sprintf("DROP VIEW v%d", len(views)-1-i))
		}
	}
	t.Logf("seed %d: %d the same, %d refused by both, %d declined here", seed, same, refused, declined)
	if same < n*5 {
		t.Errorf("only %d of %d queries were compared", same, n*10)
	}
}
