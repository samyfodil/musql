package engine

import (
	"strings"
	"testing"
)

// TestCircularViewStatements pins what C SQLite 3.53.3 answers for a schema
// holding a view that reads itself, directly or through other views.
func TestCircularViewStatements(t *testing.T) {
	self := []string{
		`CREATE TABLE t (a, b)`,
		`CREATE VIEW v AS SELECT * FROM v`,
	}
	mutual := []string{
		`CREATE TABLE t (a, b)`,
		`CREATE VIEW v1 AS SELECT * FROM t`,
		`CREATE VIEW v2 AS SELECT * FROM v1`,
		`DROP VIEW v1`,
		`CREATE VIEW v1 AS SELECT * FROM v2`,
	}
	// A cycle through a WHERE subquery, and a sound view that reads it.
	nested := []string{
		`CREATE TABLE t (a, b)`,
		`CREATE VIEW w AS SELECT a FROM t WHERE a IN (SELECT a FROM w)`,
		`CREATE VIEW r AS SELECT a FROM t WHERE a IN (SELECT a FROM w)`,
	}
	temp := []string{
		`CREATE TABLE t (a, b)`,
		`CREATE TEMP TABLE tt (a, b)`,
		`CREATE TEMP VIEW tv AS SELECT * FROM tv`,
		`CREATE VIEW v AS SELECT * FROM v`,
	}
	for _, tc := range []struct {
		name    string
		setup   []string
		sql     string
		wantErr string
	}{
		{"self select", self, `SELECT * FROM v`, "view v is circularly defined"},
		{"self select in subquery", self, `SELECT * FROM (SELECT * FROM v)`, "view v is circularly defined"},
		{"self table_info", self, `PRAGMA table_info(v)`, "view v is circularly defined"},
		{"self rename column", self, `ALTER TABLE t RENAME COLUMN b TO c`, "error in view v: view v is circularly defined"},
		{"self rename table", self, `ALTER TABLE t RENAME TO t2`, "error in view v: view v is circularly defined"},
		{"self drop column", self, `ALTER TABLE t DROP COLUMN b`, "error in view v: view v is circularly defined"},
		{"self add column", self, `ALTER TABLE t ADD COLUMN d`, ""},

		{"mutual select", mutual, `SELECT * FROM v1`, "view v1 is circularly defined"},
		{"mutual select other", mutual, `SELECT * FROM v2`, "view v2 is circularly defined"},
		{"mutual select in subquery", mutual, `SELECT * FROM (SELECT * FROM (SELECT * FROM v2))`, "view v2 is circularly defined"},
		{"mutual table_info", mutual, `PRAGMA table_info(v1)`, "view v1 is circularly defined"},
		{"mutual table_xinfo", mutual, `PRAGMA table_xinfo(v2)`, "view v2 is circularly defined"},
		{"mutual rename column", mutual, `ALTER TABLE t RENAME COLUMN b TO c`, "error in view v2: view v1 is circularly defined"},
		{"mutual rename table", mutual, `ALTER TABLE t RENAME TO t2`, "error in view v2: view v1 is circularly defined"},
		{"mutual drop column", mutual, `ALTER TABLE t DROP COLUMN b`, "error in view v2: view v1 is circularly defined"},
		{"mutual add column", mutual, `ALTER TABLE t ADD COLUMN d`, ""},

		{"nested select", nested, `SELECT * FROM w`, "view w is circularly defined"},
		{"nested select in subquery", nested, `SELECT * FROM (SELECT * FROM w)`, "view w is circularly defined"},
		{"nested select through a sound view", nested, `SELECT * FROM r`, "view w is circularly defined"},
		{"nested table_info", nested, `PRAGMA table_info(w)`, "view w is circularly defined"},
		{"nested rename column", nested, `ALTER TABLE t RENAME COLUMN b TO c`, "error in view w: view w is circularly defined"},

		{"main is tested before temp", temp, `ALTER TABLE t RENAME COLUMN b TO c`, "error in view v: view v is circularly defined"},
		{"a temp table tests temp alone", temp, `ALTER TABLE tt RENAME COLUMN b TO c`, "error in view tv: view tv is circularly defined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := Create(t.TempDir() + "/x.musq")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, s := range tc.setup {
				if err := db.Exec(s); err != nil {
					t.Fatalf("setup %q: %v", s, err)
				}
			}
			if strings.HasPrefix(tc.sql, "ALTER") {
				err = db.Exec(tc.sql)
			} else {
				p, perr := db.SnapshotPager()
				if perr != nil {
					t.Fatal(perr)
				}
				_, _, err = p.Query(tc.sql)
			}
			got := ""
			if err != nil {
				// A query's error carries the pager's own framing around it.
				got = strings.TrimSuffix(err.Error(), " (no fallback)")
				got = got[strings.LastIndex(got, "engine: ")+len("engine: "):]
			}
			if got != tc.wantErr {
				t.Errorf("%q: error %q, want %q", tc.sql, got, tc.wantErr)
			}
		})
	}
}

// TestCircularViewFollowsSchema checks that what is remembered about a view's
// cycles ends with the schema it was read from: one connection asks before and
// after each change.
func TestCircularViewFollowsSchema(t *testing.T) {
	db, err := Create(t.TempDir() + "/x.musq")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ask := func(want string) {
		t.Helper()
		p, err := db.SnapshotPager()
		if err != nil {
			t.Fatal(err)
		}
		// Twice: the second answer comes from what the first remembered.
		for range 2 {
			_, rows, err := p.Query(`SELECT * FROM (SELECT * FROM v2)`)
			got := ""
			if err != nil {
				got = strings.TrimSuffix(err.Error(), " (no fallback)")
				got = got[strings.LastIndex(got, "engine: ")+len("engine: "):]
			} else if len(rows) != 1 {
				t.Fatalf("%d rows, want 1", len(rows))
			}
			if got != want {
				t.Fatalf("error %q, want %q", got, want)
			}
		}
	}
	for _, s := range []string{
		`CREATE TABLE t (a, b)`,
		`INSERT INTO t VALUES (1, 2)`,
		`CREATE VIEW v1 AS SELECT * FROM t`,
		`CREATE VIEW v2 AS SELECT * FROM v1`,
	} {
		if err := db.Exec(s); err != nil {
			t.Fatalf("%q: %v", s, err)
		}
	}
	ask("")
	for _, step := range []struct{ drop, create, want string }{
		{`DROP VIEW v1`, `CREATE VIEW v1 AS SELECT * FROM v2`, "view v2 is circularly defined"},
		{`DROP VIEW v1`, `CREATE VIEW v1 AS SELECT * FROM t`, ""},
		{`DROP VIEW v1`, `CREATE TEMP VIEW v1 AS SELECT * FROM v2`, "no such table: main.v1"},
		{`DROP VIEW v1`, `CREATE VIEW v1 AS SELECT * FROM t`, ""},
	} {
		for _, s := range []string{step.drop, step.create} {
			if err := db.Exec(s); err != nil {
				t.Fatalf("%q: %v", s, err)
			}
		}
		ask(step.want)
	}
}
