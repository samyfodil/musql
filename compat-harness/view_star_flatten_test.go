package compat

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestViewWithAStarIsFlattened: a view, or a FROM subquery, whose result list
// has a "*" or a "t.*" is read as the same body with its columns written out.
// The rows, their order and the column names are C's, and it is made whole only
// where the written one is, or where C makes it whole.
func TestViewWithAStarIsFlattened(t *testing.T) {
	setup := []string{
		`CREATE TABLE doc(id INTEGER PRIMARY KEY, Kind TEXT COLLATE NOCASE, n INT, g AS (n * 2))`,
		`CREATE TABLE kind(code TEXT PRIMARY KEY, "Side of" TEXT, w REAL) WITHOUT ROWID`,
		`CREATE TABLE line(id INTEGER PRIMARY KEY, doc INT, n INT, "true" INT)`,
		`CREATE INDEX line_doc ON line(doc)`,
		`INSERT INTO kind VALUES('F', 'C', 1), ('A', 'S', 2.5), ('X', NULL, NULL)`,
		`WITH RECURSIVE i(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM i WHERE i < 60) INSERT INTO doc(id, Kind, n) SELECT i, substr('FfAZ', i % 4 + 1, 1), i % 7 FROM i`,
		`WITH RECURSIVE i(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM i WHERE i < 150) INSERT INTO line SELECT i, i % 70, i % 5, i % 2 FROM i`,
	}
	bodies := []string{
		`SELECT d.* FROM doc d`,
		`SELECT d.*, d.n + 1 AS m FROM doc d`,
		`SELECT *, id AS again FROM doc`,
		`SELECT d.*, k.w FROM doc d JOIN kind k ON k.code = d.Kind`,
		`SELECT k.w, d.* FROM doc d JOIN kind k ON k.code = d.Kind COLLATE BINARY WHERE d.n > 1`,
		`SELECT * FROM doc d JOIN kind k ON k.code = d.Kind`,
		`SELECT * FROM doc, kind WHERE code = Kind`,
		`SELECT d.*, k.* FROM kind k CROSS JOIN doc d ON k.code = d.Kind`,
		`SELECT d.*, k.w FROM doc d LEFT JOIN kind k ON k.code = d.Kind`,
		`SELECT d.*, l.* FROM doc d JOIN line l ON l.doc = d.id`,
		`SELECT d.*, l.doc FROM line l JOIN doc d ON l.doc = d.id JOIN kind k ON k.code = d.Kind`,
		`SELECT a.*, b.n AS bn FROM doc a JOIN doc b ON b.id = a.id + 1`,
		`SELECT d.*, d.* FROM doc d`,
		`SELECT * FROM doc JOIN line USING(id)`,
		`SELECT * FROM doc NATURAL JOIN line`,
		`SELECT s.*, k.w FROM (SELECT id, Kind, n FROM doc) s JOIN kind k ON k.code = s.Kind`,
		`SELECT v.*, k.w FROM inner1 v JOIN kind k ON k.code = v.Kind`,
		`SELECT v.*, k.w FROM inner2 v JOIN kind k ON k.code = v.Kind`,
		`WITH kind(code, id, n, w) AS (VALUES('F', 1, 2, 3)) SELECT k.*, d.g FROM kind k JOIN doc d ON d.id = k.id`,
		`WITH kind AS (SELECT id, n AS m, doc FROM line) SELECT k.*, d.n FROM kind k JOIN doc d ON d.id = k.doc`,
		`WITH kind AS (SELECT id, n FROM line) SELECT k.*, 1 AS one FROM kind k`,
		`SELECT *, doc.g + 1 AS m FROM doc JOIN line USING(id, n)`,
		`WITH c AS (SELECT * FROM doc) SELECT c.*, k.w FROM c JOIN kind k ON k.code = c.Kind`,
		`SELECT d.*, count(*) AS c FROM doc d JOIN line l ON l.doc = d.id GROUP BY d.id`,
		`SELECT DISTINCT k.* FROM doc d JOIN kind k ON k.code = d.Kind`,
		`SELECT d.*, k.w FROM doc d JOIN kind k ON k.code = d.Kind ORDER BY d.n, d.id LIMIT 9`,
		`SELECT x.*, k.w FROM doc d JOIN kind k ON k.code = d.Kind`, // no such table: x
	}
	// The columns some of them write out.
	written := map[string]string{
		"d.*, k.w":          "d.id, d.Kind, d.n, d.g, k.w",
		"k.w, d.*":          "k.w, d.id, d.Kind, d.n, d.g",
		"d.*, d.n + 1 AS m": "d.id, d.Kind, d.n, d.g, d.n + 1 AS m",
		"d.*, k.*":          `d.id, d.Kind, d.n, d.g, k.code, k."Side of", k.w`,
		"d.*, l.doc":        "d.id, d.Kind, d.n, d.g, l.doc",
		"a.*, b.n AS bn":    "a.id, a.Kind, a.n, a.g, b.n AS bn",
	}
	parents := []string{
		`SELECT * FROM %s WHERE id = 17`,
		`SELECT * FROM %s v ORDER BY id DESC, n LIMIT 5`,
		`SELECT id, n FROM %s WHERE n BETWEEN 2 AND 3 ORDER BY n, id`,
		`SELECT Kind, count(*), sum(n) FROM %s WHERE Kind = 'f' GROUP BY Kind`,
		`SELECT v.*, x.n FROM line x JOIN %s v ON v.id = x.doc WHERE x.id = 21`,
		`SELECT x.id, v.id, v.n FROM line x LEFT JOIN %s v ON v.id = x.doc WHERE x.id > 140 ORDER BY 1, 2`,
		`SELECT (SELECT max(n) FROM %s v WHERE v.id = x.doc) FROM line x WHERE x.id < 9`,
		`SELECT id FROM %s WHERE id = (SELECT 17)`,
		`SELECT id FROM %s WHERE id = 17 UNION ALL SELECT n FROM %s WHERE id = 18`,
		`WITH kind AS (SELECT 1 AS code), doc AS (SELECT 2 AS id) SELECT v.id, v.n, kind.code, doc.id FROM %s v, kind, doc WHERE v.id = 17`,
		`SELECT typeof(id), typeof(n), "Side of" FROM %s WHERE id < 5 ORDER BY id`,
		`SELECT rowid FROM %s WHERE id = 17`,
	}
	setup = append(setup, `CREATE VIEW inner1 AS SELECT * FROM doc`, `CREATE VIEW inner2 AS SELECT d.*, 1 AS one FROM doc d`)
	for i, b := range bodies {
		setup = append(setup, fmt.Sprintf(`CREATE VIEW v%d AS %s`, i, b), fmt.Sprintf(`CREATE TEMP VIEW t%d AS %s`, i, b))
	}
	cdb, mdb := boundPair(t, setup)
	ctx := context.Background()
	c, err := cdb.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m, err := mdb.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ask := func(db *sql.Conn, q string) string {
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			return "error"
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		out := strings.Join(cols, ",")
		for rows.Next() {
			v, p := make([]any, len(cols)), make([]any, len(cols))
			for i := range v {
				p[i] = &v[i]
			}
			if err := rows.Scan(p...); err != nil {
				t.Fatal(err)
			}
			out += fmt.Sprintf("\n%v", v)
		}
		if rows.Err() != nil {
			return "error"
		}
		return out
	}
	whole := func(db *sql.Conn, q string) bool {
		return slices.ContainsFunc(planDetails(t, db, q), func(s string) bool { return strings.HasPrefix(s, "MATERIALIZE") || strings.HasPrefix(s, "CO-ROUTINE") })
	}
	answered, flat := 0, 0
	for i, b := range bodies {
		cols, rest, _ := strings.Cut(strings.TrimPrefix(b, "SELECT "), " FROM ")
		for _, from := range []string{fmt.Sprint("v", i), fmt.Sprint("t", i), "(" + b + ")"} {
			for _, p := range parents {
				q := strings.ReplaceAll(p, "%s", from)
				want, got := ask(c, q), ask(m, q)
				if want != got {
					t.Errorf("%s\n  C:     %.300s\n  musql: %.300s", q, want, got)
				}
				if want == "error" || got == "error" {
					continue
				}
				answered++
				if written[cols] == "" || strings.Contains(rest, "ORDER BY") || strings.HasPrefix(p, "WITH") {
					continue
				}
				out := strings.ReplaceAll(p, "%s", "(SELECT "+written[cols]+" FROM "+rest+")")
				switch isWhole := whole(m, q); {
				case !isWhole:
					flat++
				case !whole(m, out) && !whole(c, q):
					t.Errorf("made whole, and not by C nor with its columns written out: %s", q)
				}
			}
		}
	}
	if answered < 600 || flat < 150 {
		t.Errorf("only %d queries had an answer, and %d of those a flat plan", answered, flat)
	}
}

// TestViewsWithAStarNest: each view of a long chain is read once, and one that
// names itself is refused as C refuses it.
func TestViewsWithAStarNest(t *testing.T) {
	stmts := []string{`CREATE TABLE v0(a, b)`, `INSERT INTO v0 VALUES(1, 2), (3, 4)`}
	for i := range 40 {
		stmts = append(stmts, fmt.Sprintf(`CREATE VIEW v%d AS SELECT x.*, %d AS c%d FROM v%d x`, i+1, i, i, i))
	}
	stmts = append(stmts, `SELECT * FROM v40 WHERE a = 3`, `SELECT count(*) FROM v40 x JOIN v40 y ON x.a = y.a`,
		`CREATE VIEW r AS SELECT s.*, 1 AS one FROM s`, `CREATE VIEW s AS SELECT r.*, 2 AS two FROM r`, `SELECT * FROM r`)
	start := time.Now()
	cfaDiffer(t, "nested", stmts)
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("40 nested views took %v", d)
	}
}
