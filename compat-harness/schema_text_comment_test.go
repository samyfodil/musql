package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samyfodil/musql/engine"
)

// schemaTexts is the stored SQL of every schema object, in every catalog.
func schemaTexts(t *testing.T, db *sql.DB, schemas ...string) string {
	t.Helper()
	var out strings.Builder
	for _, s := range schemas {
		rows, err := db.Query("SELECT sql FROM " + s + ".sqlite_schema WHERE name NOT LIKE 'x\\_%' ESCAPE '\\' ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var v sql.NullString
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%q ", v.String)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return out.String()
}

// runSchemaText runs setup then script through both drivers and compares whether
// the script failed and what every catalog stored.
func runSchemaText(t *testing.T, setup []string, script string, schemas ...string) string {
	t.Helper()
	pure, mattn, _, _ := openPair(t, "s")
	var got [2]string
	var failed [2]error
	for i, db := range []*sql.DB{pure, mattn} {
		db.SetMaxOpenConns(1)
		for _, q := range setup {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		_, failed[i] = db.Exec(script)
		got[i] = schemaTexts(t, db, schemas...)
	}
	if got[0] != got[1] || (failed[0] == nil) != (failed[1] == nil) {
		t.Errorf("%q\n  musql %s %v\n  c     %s %v", script, got[0], failed[0], got[1], failed[1])
	}
	return got[1]
}

// Issue 866: comments and whitespace around the end of a schema statement.
func TestSchemaTextTrailingComment866(t *testing.T) {
	stmts := []string{
		"CREATE TABLE x(y)",
		"CREATE TABLE x(y INTEGER PRIMARY KEY) WITHOUT ROWID",
		"CREATE TABLE x AS SELECT 1 a",
		"CREATE INDEX x ON n(y)",
		"CREATE INDEX x ON n(y) WHERE y>0",
		"CREATE VIEW x AS SELECT 1",
		"CREATE TRIGGER x AFTER INSERT ON n BEGIN SELECT 1; END",
		"CREATE VIRTUAL TABLE x USING fts4(a)",
		"CREATE VIRTUAL TABLE x USING fts4",
		"ALTER TABLE n ADD z INT",
		"ALTER TABLE n ADD CHECK(y>0)",
		"ALTER TABLE n ALTER y SET NOT NULL",
	}
	suffixes := []string{"", ";", " /* c */", " /* c */;", " /* c */ ;", "/* c */;", " -- c\n", " -- c\n;",
		"  ", "  ;", " \n ;", " -- c;", " -- c", " /* c; */", " /* c", " /* c */;\n", " ;;", " -- c\n ; SELECT 1"}
	setup := []string{"CREATE TABLE n(y)"}
	for _, stmt := range stmts {
		for _, suffix := range suffixes {
			q := stmt + suffix
			runSchemaText(t, setup, "SELECT 1; "+q, "main")
			want := runSchemaText(t, setup, q, "main")

			// The engine takes one statement at a time.
			if strings.HasSuffix(suffix, ";;") || strings.HasSuffix(suffix, "SELECT 1") {
				continue
			}
			s, err := engine.Create(filepath.Join(t.TempDir(), "e.musq"))
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Exec(setup[0]); err != nil {
				t.Fatal(err)
			}
			xerr := s.Exec(q) // some suffixes are errors; the stored text says which
			_, rows, err := s.Query("SELECT sql FROM sqlite_schema WHERE name NOT LIKE 'x\\_%' ESCAPE '\\' ORDER BY rowid", nil)
			if err != nil {
				t.Fatal(err)
			}
			var got strings.Builder
			for _, r := range rows {
				fmt.Fprintf(&got, "%q ", r[0].S)
			}
			if got.String() != want {
				t.Errorf("engine %q\n  musql %s %v\n  c     %s", q, got.String(), xerr, want)
			}
			s.Close()
		}
	}
}

func TestSchemaTextCommentCatalogsAndRename866(t *testing.T) {
	setup := []string{"ATTACH ':memory:' AS aux", "CREATE TABLE aux.m(y)", "CREATE TABLE n(y)"}
	for _, script := range []string{
		"CREATE TABLE aux.x(y) STRICT /* c */ ",
		"CREATE INDEX aux.x ON m(y) /* c */ ;",
		"CREATE VIEW aux.x AS SELECT 1 /* c */;",
		"CREATE VIRTUAL TABLE aux.x USING fts4(a) /* c */;",
		"CREATE TEMP TABLE x(y INT) STRICT /* c */",
		"CREATE INDEX temp.x ON m(y) /* c */",
		"CREATE TEMP VIEW x AS SELECT 1 /* c */",
		"CREATE TEMP TRIGGER x AFTER INSERT ON n BEGIN SELECT 1; END /* c */;",
		"CREATE VIRTUAL TABLE temp.x USING fts4(a) /* c */ ;",
		"CREATE VIRTUAL TABLE main.x USING rtree(a,b,c) -- c",
		"ALTER TABLE n ADD z INT /* c */; ALTER TABLE n ADD w INT DEFAULT 1 /* d */ ; ALTER TABLE n RENAME y TO yy; ALTER TABLE n RENAME TO x",
		"CREATE VIEW x AS SELECT y FROM n -- c\n; ALTER TABLE n RENAME y TO yy; ALTER TABLE n RENAME TO x2",
		"CREATE INDEX x ON n(y) -- c\n; ALTER TABLE n RENAME y TO yy; ALTER TABLE n RENAME TO x2; ALTER TABLE x2 ADD q",
		"CREATE TABLE x(a INT, b INT) STRICT -- c\n; ALTER TABLE x ADD q INT; ALTER TABLE x DROP b; ALTER TABLE x RENAME TO n2",
		"CREATE INDEX x ON n(y) -- c\n; VACUUM; REINDEX",
	} {
		runSchemaText(t, setup, script, "main", "aux", "temp")
	}
}
