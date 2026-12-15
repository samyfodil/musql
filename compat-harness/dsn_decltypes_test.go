package compat

// With "_decltypes=1" in the DSN, sql.ColumnType.DatabaseTypeName answers what
// mattn/go-sqlite3 answers: sqlite3_column_decltype, upper-cased.

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/samyfodil/musql/driver"
)

func TestDSNDeclTypesMatchMattn(t *testing.T) {
	dir := t.TempDir()
	c, err := sql.Open("sqlite3", filepath.Join(dir, "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetMaxOpenConns(1)
	m, err := sql.Open(driver.DriverName, filepath.Join(dir, "m.musq")+"?_decltypes=1")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.SetMaxOpenConns(1)
	for _, s := range []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, n text, ts DateTime, v varchar(9), d DECIMAL(10,2), u, b blob, g AS (id*2))`,
		`CREATE TABLE o(tid int REFERENCES t(id), w "weird type")`,
		`CREATE VIEW vw AS SELECT id, n AS name, ts, id+1 AS e FROM t`,
		`INSERT INTO t(id,n,ts,v,d,u,b) VALUES(1,'a','2024-01-01','v',1.5,NULL,x'00')`,
		`INSERT INTO o VALUES(1,'x')`,
	} {
		for _, db := range []*sql.DB{c, m} {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	types := func(db *sql.DB, q string) ([]string, error) {
		rows, err := db.Query(q)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		cts, err := rows.ColumnTypes()
		if err != nil {
			return nil, err
		}
		var out []string
		for _, ct := range cts {
			out = append(out, ct.DatabaseTypeName())
		}
		return out, nil
	}
	for _, q := range []string{
		`SELECT * FROM t`,
		`SELECT id, n, ts, 1+1, 'lit', NULL, count(*) OVER () FROM t`,
		`SELECT t.id AS x, o.w, o.tid FROM t JOIN o ON o.tid=t.id`,
		`SELECT * FROM vw`,
		`SELECT n FROM (SELECT n FROM t) AS s`,
		`SELECT n, w, s.ts FROM (SELECT n, ts FROM t) AS s, (SELECT w FROM o) AS q`,
		`SELECT n, w FROM (SELECT n FROM t), (SELECT w FROM o)`,
		`SELECT w, n, ts FROM (SELECT n FROM t), (SELECT w FROM o), t`,
		`SELECT name, e FROM vw AS v`,
		`WITH c(k) AS (SELECT v FROM t) SELECT k FROM c`,
		`SELECT CAST(id AS TEXT), (SELECT ts FROM t), rowid, g FROM t`,
		`SELECT max(ts), n FROM t GROUP BY n`,
		`SELECT id FROM t UNION SELECT tid FROM o`,
		`SELECT * FROM pragma_table_info('t')`,
		`SELECT u FROM t WHERE 0`,
	} {
		ct, cerr := types(c, q)
		mt, merr := types(m, q)
		if (cerr == nil) != (merr == nil) {
			t.Fatalf("%s\n  mattn: %v\n  musql: %v", q, cerr, merr)
		}
		if fmt.Sprintf("%q", ct) != fmt.Sprintf("%q", mt) {
			t.Errorf("%s\n  mattn: %q\n  musql: %q", q, ct, mt)
		}
	}
}
