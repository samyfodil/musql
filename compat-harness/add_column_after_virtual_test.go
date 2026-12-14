package compat

// ADD COLUMN ... DEFAULT on a table with a VIRTUAL generated column: rows
// written before the ALTER read the default, as C's short records do
// (sqlite3ColumnDefault). Checked in one session and with every statement in a
// fresh connection, so the committed form is what is read back. Statements
// run through Exec (cfaDiffer): C's ADD COLUMN with a CHECK or NOT NULL reports
// its internal quick_check's column through Query.

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/samyfodil/musql/driver"
)

var addColumnAfterVirtualCases = []struct {
	name  string
	stmts []string
	dump  string
}{
	{"added-virtual-then-defaults", []string{
		`CREATE TABLE q(id INTEGER PRIMARY KEY, a INT)`,
		`INSERT INTO q(a) VALUES (1),(2)`,
		`ALTER TABLE q ADD COLUMN gv INT AS (a*2)`,
		`ALTER TABLE q ADD COLUMN t TEXT DEFAULT 'x'`,
		`INSERT INTO q(a) VALUES (3)`,
		`ALTER TABLE q ADD COLUMN gw INT AS (a+10)`,
		`ALTER TABLE q ADD COLUMN u INT DEFAULT 7`,
		`ALTER TABLE q ADD COLUMN n DEFAULT NULL`,
		`ALTER TABLE q ADD COLUMN r REAL DEFAULT -1.5`,
		`ALTER TABLE q ADD COLUMN bl DEFAULT x'0102'`,
		`INSERT INTO q(a,t) VALUES (4,'y')`,
		`UPDATE q SET a=a+1 WHERE id=1`,
		`UPDATE q SET t='z' WHERE id=2`,
		`DELETE FROM q WHERE id=3`,
	}, `SELECT * FROM q ORDER BY id`},
	{"declared-virtual-in-the-middle", []string{
		`CREATE TABLE m(a, g AS (a||'!'), b, h AS (b*3) VIRTUAL, c)`,
		`INSERT INTO m(a,b,c) VALUES('p',1,'c1'),('q',2,'c2')`,
		`CREATE INDEX m_g ON m(g)`,
		`ALTER TABLE m ADD COLUMN d INT DEFAULT 42`,
		`INSERT INTO m(a,b,c) VALUES('r',3,'c3')`,
		`ALTER TABLE m ADD COLUMN e TEXT NOT NULL DEFAULT 'e' CHECK(e<>'')`,
		`UPDATE m SET b=b+1 WHERE a='q'`,
		`ALTER TABLE m DROP COLUMN c`,
		`ALTER TABLE m ADD COLUMN f DEFAULT 'f'`,
	}, `SELECT rowid,* FROM m ORDER BY rowid`},
	{"stored-and-virtual", []string{
		`CREATE TABLE s(a, st AS (a+100) STORED, b, v AS (a-1))`,
		`INSERT INTO s(a,b) VALUES(1,'b1'),(2,'b2')`,
		`ALTER TABLE s ADD COLUMN c DEFAULT 'cc'`,
		`ALTER TABLE s ADD COLUMN w AS (b||c)`,
		`ALTER TABLE s ADD COLUMN x DEFAULT 9`,
		`ALTER TABLE s ADD COLUMN y AS (a) STORED`,
		`INSERT INTO s(a,b,c) VALUES(3,'b3','c3')`,
	}, `SELECT rowid,* FROM s ORDER BY rowid`},
	{"without-rowid", []string{
		`CREATE TABLE w(k PRIMARY KEY, a, g AS (a*a)) WITHOUT ROWID`,
		`INSERT INTO w(k,a) VALUES('k1',2),('k2',3)`,
		`ALTER TABLE w ADD COLUMN d DEFAULT 'dw'`,
		`INSERT INTO w(k,a) VALUES('k3',4)`,
		`ALTER TABLE w ADD COLUMN e DEFAULT 5`,
		`UPDATE w SET a=10 WHERE k='k1'`,
	}, `SELECT * FROM w ORDER BY k`},
}

func TestAddColumnAfterVirtualMatchesOracle(t *testing.T) {
	for _, c := range addColumnAfterVirtualCases {
		t.Run(c.name, func(t *testing.T) {
			var stmts []string
			for _, s := range c.stmts {
				stmts = append(stmts, s, c.dump)
			}
			cfaDiffer(t, "addcolvirt/"+c.name, stmts)
		})
	}
}

func TestAddColumnAfterVirtualReopenMatchesOracle(t *testing.T) {
	for _, c := range addColumnAfterVirtualCases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			paths := map[string]string{"sqlite3": filepath.Join(dir, "c.db"), driver.DriverName: filepath.Join(dir, "m.musq")}
			step := func(drv, s string) (string, error) {
				db, err := sql.Open(drv, paths[drv])
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.Exec(s); err != nil {
					return "", err
				}
				rows, err := db.Query(c.dump)
				if err != nil {
					return "", err
				}
				defer rows.Close()
				_, out := collectRows(t, rows)
				return fmt.Sprint(out), nil
			}
			for _, s := range c.stmts {
				co, cerr := step("sqlite3", s)
				mo, merr := step(driver.DriverName, s)
				if (cerr == nil) != (merr == nil) {
					t.Fatalf("%s\n  C:     %v\n  musql: %v", s, cerr, merr)
				}
				if co != mo {
					t.Fatalf("after %s\n  C:     %s\n  musql: %s", s, co, mo)
				}
			}
		})
	}
}
