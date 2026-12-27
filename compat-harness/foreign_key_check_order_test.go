package compat

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samyfodil/musql/engine"
)

// TestForeignKeyCheckVisitsTablesInOracleOrder: the check of a whole database
// goes through the tables as C's hash table of the schema does. A connection
// that creates sqlite_sequence has it in another place than one that loads it,
// so the check of a database with an AUTOINCREMENT table is after VACUUM, which
// loads the schema again.
func TestForeignKeyCheckVisitsTablesInOracleOrder(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for _, in := range []string{"main", "temp", "aux"} {
		check := `SELECT * FROM pragma_foreign_key_check(NULL, '` + in + `')`
		for _, n := range []int{1, 2, 3, 4, 5, 6, 9, 12, 20, 60} {
			for _, autoinc := range []bool{false, true} {
				stmts := []string{`ATTACH ':memory:' AS aux`}
				for i := range n {
					name := fmt.Sprintf("%c%c_%d", 'A'+r.IntN(26), 'a'+r.IntN(26), r.IntN(1000))
					if autoinc && i == n/2 {
						stmts = append(stmts, `CREATE TABLE `+in+`.a`+name+`(x INTEGER PRIMARY KEY AUTOINCREMENT)`)
					}
					stmts = append(stmts, `CREATE TABLE `+in+`.`+name+`(x INTEGER PRIMARY KEY, y REFERENCES nowhere, z UNIQUE)`, `INSERT INTO `+name+` VALUES(1, 1, 1), (2, 2, 2)`)
					switch i % 5 {
					case 1:
						stmts = append(stmts, `CREATE VIEW `+in+`.v`+name+` AS SELECT 1`)
					case 3:
						stmts = append(stmts, `CREATE VIRTUAL TABLE `+in+`.f`+name+` USING fts4(x)`)
					}
					if !autoinc {
						stmts = append(stmts, check)
					}
				}
				cfaDiffer(t, fmt.Sprintf("%d tables of %s, AUTOINCREMENT %v", n, in, autoinc), append(stmts, `VACUUM`, check, `SELECT * FROM pragma_foreign_key_check`))
			}
		}
	}
}

// TestForeignKeyCheckReportsTheMismatchTheOracleMeets: of two tables whose
// foreign keys mismatch, the error is that of the one C visits first: the last
// created while the schema is small, either one once it is hashed into buckets.
func TestForeignKeyCheckReportsTheMismatchTheOracleMeets(t *testing.T) {
	first := map[bool]bool{}
	for i := range 24 {
		names := []string{fmt.Sprint("t", i), fmt.Sprint("u", i*7)}
		db, err := sql.Open("sqlite3", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		e, err := engine.Create(filepath.Join(t.TempDir(), "m.musq"))
		if err != nil {
			t.Fatal(err)
		}
		stmts := []string{`CREATE TABLE p(x)`}
		for j := range i {
			stmts = append(stmts, fmt.Sprintf(`CREATE VIEW v%d AS SELECT 1`, j))
		}
		for _, n := range names {
			stmts = append(stmts, `CREATE TABLE `+n+`(x REFERENCES p(x))`)
		}
		for _, s := range stmts {
			if err := e.Exec(s); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
		got := e.Exec(`PRAGMA foreign_key_check`)
		_, want := db.Exec(`PRAGMA foreign_key_check`)
		if got == nil || want == nil || !strings.HasSuffix(got.Error(), want.Error()) {
			t.Errorf("%v: got %v, C %v", names, got, want)
		} else {
			first[strings.Contains(want.Error(), `"`+names[0]+`"`)] = true
		}
		e.Close()
		db.Close()
	}
	if len(first) != 2 {
		t.Error("C met the same one of the two each time: these names prove no order")
	}
}
