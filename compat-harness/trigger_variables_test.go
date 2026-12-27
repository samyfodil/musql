package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	sqliteconv "github.com/samyfodil/musql/convert/sqlite"
	_ "github.com/samyfodil/musql/driver"
)

func TestTriggerVariables(t *testing.T) {
	setup := []string{
		`CREATE TABLE t(a)`,
		`CREATE TABLE log(x)`,
		`CREATE VIEW v AS SELECT a FROM t`,
	}
	on := "CREATE TRIGGER tr AFTER INSERT ON t "
	body := func(s string) string { return on + "BEGIN " + s + "; END" }
	cases := []string{
		body(`INSERT INTO log VALUES(@p)`),
		body(`INSERT INTO log VALUES(?)`),
		body(`INSERT INTO log VALUES(?7)`),
		body(`INSERT INTO log VALUES(:a)`),
		body(`INSERT INTO log VALUES($a)`),
		body(`SELECT ?`),
		body(`SELECT ?0`),
		body(`INSERT INTO log SELECT ?`),
		body(`INSERT INTO log SELECT a FROM t LIMIT ?`),
		body(`INSERT INTO log VALUES((SELECT max(a) FROM t WHERE a=?))`),
		body(`WITH c AS (SELECT ?) SELECT 1`),
		body(`INSERT INTO log SELECT 1 FROM t WHERE true ON CONFLICT DO UPDATE SET x=?`),
		body(`UPDATE log SET x=?`),
		body(`UPDATE log SET x=1 WHERE x=?`),
		body(`UPDATE log SET x=1 FROM (SELECT ? AS y)`),
		body(`DELETE FROM log WHERE x IN (?)`),
		body(`SELECT count(*) FILTER (WHERE ?) FROM t`),
		body(`SELECT sum(a) OVER (ORDER BY ?) FROM t`),
		body(`SELECT a FROM t WINDOW w AS (ORDER BY ?)`),
		body(`SELECT CASE a WHEN ? THEN 1 END FROM t`),
		body(`SELECT a FROM t ORDER BY ?`),
		body(`SELECT raise(ABORT, ?)`),
		on + `WHEN ? BEGIN SELECT 1; END`,
		on + `WHEN new.a=@p BEGIN SELECT 1; END`,
		`CREATE TEMP TRIGGER tr AFTER INSERT ON t BEGIN SELECT ?; END`,
		`CREATE TRIGGER tr AFTER INSERT ON nope BEGIN SELECT ?; END`,
		`CREATE TRIGGER tr AFTER INSERT ON v BEGIN SELECT ?; END`,
		`CREATE TRIGGER tr INSTEAD OF INSERT ON v BEGIN SELECT ?; END`,
		`CREATE TRIGGER sqlite_x AFTER INSERT ON t BEGIN SELECT ?; END`,

		// The operands C's parser drops take their parameters with them.
		body(`SELECT ? IN ()`),
		body(`SELECT ? NOT IN ()`),
		body(`SELECT abs(?) IN ()`),
		body(`SELECT 0 AND ?`),
		body(`SELECT ? AND (0)`),
		body(`SELECT 0x0 AND ?`),
		body(`SELECT 1 AND 0 AND ?`),
		body(`SELECT (1 AND 0) AND ?`),
		body(`SELECT 0 AND 1 AND abs(?)`),
		body(`SELECT 0 AND (SELECT ?)`),
		body(`SELECT 0 AND abs(?)`),
		body(`SELECT -0 AND ?`),
		body(`SELECT 0.0 AND ?`),
		body(`SELECT false AND ?`),
		body(`SELECT NOT 1 AND ?`),
		body(`SELECT 0 OR ?`),
		`CREATE VIEW w AS SELECT ? IN ()`,
		`CREATE VIEW w AS SELECT 0 AND ?`,
		`CREATE VIEW IF NOT EXISTS v AS SELECT ?`,
		`CREATE VIEW sqlite_v AS SELECT ?`,
	}
	run := func(driver string, stmts []string) string {
		db := openDB(t, driver, filepath.Join(t.TempDir(), driver+".db"))
		defer db.Close()
		var out strings.Builder
		// Exec, not the worker: C counts a parameter its parser dropped, so
		// Query and Exec answer such a CREATE differently there.
		for _, s := range stmts {
			_, err := db.Exec(s)
			fmt.Fprintf(&out, "%s => %s\n", s, errorText(err))
		}
		out.WriteString(queryText(db, []string{
			`SELECT count(*) || ',' || quote(min(x)) FROM log`,
			`SELECT name FROM sqlite_schema WHERE type IN ('trigger','view') ORDER BY name`,
		}))
		return out.String()
	}
	check := func(stmts ...string) {
		all := append(append([]string{}, setup...), stmts...)
		all = append(all, `INSERT INTO t VALUES(1)`, `INSERT INTO t VALUES(2)`)
		if got, want := run("sqlite", all), run("sqlite3", all); got != want {
			t.Errorf("got:\n%s\nwant:\n%s", got, want)
		}
	}
	for _, c := range cases {
		check(c)
	}

	// IF NOT EXISTS over an existing trigger returns before the body is checked.
	check(body(`SELECT 1`),
		`CREATE TRIGGER IF NOT EXISTS tr AFTER INSERT ON t BEGIN SELECT ?; END`,
		`CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT ?; END`)
}

func openDB(t *testing.T, driver, path string) *sql.DB {
	db, err := sql.Open(driver, path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	return db
}

func errorText(err error) string {
	if err == nil {
		return "ok"
	}
	return strings.TrimPrefix(err.Error(), "engine: ")
}

func queryText(db *sql.DB, stmts []string) string {
	var out strings.Builder
	for _, s := range stmts {
		fmt.Fprintf(&out, "%s => ", s)
		rows, err := db.Query(s)
		if err == nil {
			for rows.Next() {
				var v string
				if err = rows.Scan(&v); err != nil {
					break
				}
				fmt.Fprintf(&out, "[%s]", v)
			}
			if err == nil {
				err = rows.Err()
			}
			rows.Close()
		}
		out.WriteString(errorText(err) + "\n")
	}
	return out.String()
}

// A stored trigger with a parameter, which only writable_schema can make, runs
// with NULL there, and ALTER refuses it.
func TestTriggerStoredVariables(t *testing.T) {
	create := []string{
		`CREATE TABLE t(a)`,
		`CREATE TABLE log(x)`,
		`CREATE TABLE u(a,b)`,
		`CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT 1; END`,
		`PRAGMA writable_schema=ON`,
		`UPDATE sqlite_schema SET sql='CREATE TRIGGER tr AFTER INSERT ON t WHEN ?1 IS NULL BEGIN ` +
			`INSERT INTO log VALUES(quote(@p)); INSERT INTO log SELECT quote($q) WHERE :r IS NULL; END' WHERE name='tr'`,
	}
	use := []string{
		`INSERT INTO t VALUES(1)`,
		`SELECT x FROM log`,
		`ALTER TABLE u RENAME COLUMN a TO c`,
		`ALTER TABLE u DROP COLUMN b`,
		`ALTER TABLE u RENAME TO u2`,
		`ALTER TABLE t RENAME TO t2`,
		`ALTER TABLE u ADD COLUMN z`,
		`SELECT sql FROM sqlite_schema ORDER BY name`,
		`DROP TRIGGER tr`,
		`ALTER TABLE u RENAME TO u2`,
	}
	build := func(driver string) string {
		path := filepath.Join(t.TempDir(), driver+".db")
		db := openDB(t, driver, path)
		defer db.Close()
		for _, s := range create {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s: %s: %v", driver, s, err)
			}
		}
		return path
	}
	answer := func(driver, path string) string {
		db := openDB(t, driver, path)
		defer db.Close()
		return queryText(db, use)
	}

	cgoPath := build("sqlite3")
	imported := filepath.Join(t.TempDir(), "imported.musq")
	if err := sqliteconv.Import(cgoPath, imported, sqliteconv.ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	want := answer("sqlite3", cgoPath)
	for name, path := range map[string]string{"imported": imported, "native": build("sqlite")} {
		if got := answer("sqlite", path); got != want {
			t.Errorf("%s:\n got:\n%s\nwant:\n%s", name, got, want)
		}
	}
}
