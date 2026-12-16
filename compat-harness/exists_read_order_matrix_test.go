package compat

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// existsReadOrderDeclines is how many queries of TestExistsReadOrderMatrix the
// engine declines where C answers, and existsReadOrderOrderOnly how many it
// answers with C's rows in another order. Both may only go down. The rows in
// another order are each an EXISTS naming the right table of a LEFT JOIN,
// whose plan is not followed.
const (
	existsReadOrderDeclines  = 0
	existsReadOrderOrderOnly = 15
)

// TestExistsReadOrderMatrix holds a statement with an EXISTS or IN in its
// WHERE to C's rows in C's order. C 3.53 turns such an EXISTS into a join
// (existsToJoin, select.c) whose loop where.c places by its row estimate,
// keeping the EXISTS table to the right of the tables it names, so the EXISTS
// decides where the other loops go too.
func TestExistsReadOrderMatrix(t *testing.T) {
	base := []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, a INT, b INT, c TEXT)`,
		`INSERT INTO t(id,a,b,c) VALUES (1,3,3,'w'),(2,1,2,'X'),(3,1,6,'X'),(4,1,9,'y'),(5,1,2,'w'),(6,4,2,'y'),(7,1,9,'w'),(8,1,2,'y'),(9,1,7,'x'),(10,2,1,'X'),(11,2,5,'w'),(12,2,9,'x'),(13,3,9,NULL),(14,2,2,'X')`,
		`CREATE TABLE u(id INTEGER PRIMARY KEY, a INT, d TEXT)`,
		`INSERT INTO u VALUES (1,1,'p'),(2,2,'q'),(3,3,'p'),(4,1,'r')`,
		`CREATE TABLE w(id INTEGER PRIMARY KEY, x INT, y INT)`,
		`INSERT INTO w VALUES (1,1,2),(2,2,9),(3,3,3),(4,9,1)`,
	}
	configs := []struct {
		name  string
		extra []string
	}{
		{"none", nil},
		{"issue", []string{`CREATE INDEX ta ON t(a)`, `CREATE INDEX tcb ON t(c,b)`, `CREATE INDEX ub ON u(a)`}},
		{"wx", []string{`CREATE INDEX wx ON w(x)`, `CREATE INDEX tb ON t(b)`}},
	}
	froms := []string{
		`SELECT t.id FROM t`,
		`SELECT t.id, u.id FROM t JOIN u ON u.a=t.b`,
		`SELECT t.id, u.id FROM t LEFT JOIN u ON u.a=t.b`,
		`SELECT u.id, t.id FROM u JOIN t ON t.b=u.a`,
		`SELECT u.id, t.id FROM u LEFT JOIN t ON t.b=u.a`,
	}
	preds := []string{
		`EXISTS (SELECT 1 FROM w WHERE w.x=t.a)`,
		`EXISTS (SELECT 1 FROM w WHERE w.y=t.a AND w.x>1)`,
		`EXISTS (SELECT 1 FROM w WHERE w.x=t.a AND t.c='X')`,
		`EXISTS (SELECT 1 FROM w WHERE w.x=2)`,
		`NOT EXISTS (SELECT 1 FROM w WHERE w.x=t.a)`,
		`t.a IN (SELECT x FROM w)`,
		`t.a IN (SELECT x FROM w) AND EXISTS (SELECT 1 FROM w WHERE w.y=t.b)`,
		`EXISTS (SELECT 1 FROM w WHERE w.x=t.a) AND t.c > 'a'`,
	}
	var queries []string
	for _, f := range froms {
		for _, p := range preds {
			queries = append(queries, f+` WHERE `+p)
		}
	}

	verbose := os.Getenv("WNB_VERBOSE") != ""
	declined, orderOnly := 0, 0
	for _, reverse := range []bool{false, true} {
		for _, cfg := range configs {
			name := cfg.name
			pre := append(append([]string(nil), base...), cfg.extra...)
			if reverse {
				name += "/reverse"
				pre = append(pre, `PRAGMA reverse_unordered_selects=1`)
			}
			var got [2][]string
			for e, drv := range []string{"sqlite", "sqlite3"} {
				dsn := ":memory:"
				if drv == "sqlite" {
					dsn = filepath.Join(t.TempDir(), "e.sqlite")
				}
				db, err := sql.Open(drv, dsn)
				if err != nil {
					t.Fatal(err)
				}
				db.SetMaxOpenConns(1)
				for _, q := range pre {
					if _, err := db.Exec(q); err != nil {
						t.Fatalf("%s: %v", q, err)
					}
				}
				got[e] = make([]string, len(queries))
				for i, q := range queries {
					got[e][i] = queryString(t, db, q)
				}
				db.Close()
			}
			for i, q := range queries {
				switch {
				case got[0][i] == got[1][i]:
				case got[0][i] == "ERR":
					declined++
					if verbose {
						t.Logf("[%s] declined: %s", name, q)
					}
				case multiset(got[0][i]) == multiset(got[1][i]):
					orderOnly++
					if verbose {
						t.Logf("[%s] order only: %s\n  engine: %s\n  cgo:    %s", name, q, got[0][i], got[1][i])
					}
				default:
					t.Errorf("[%s] %s\n  engine: %s\n  cgo:    %s", name, q, got[0][i], got[1][i])
				}
			}
		}
	}
	if declined != existsReadOrderDeclines {
		t.Errorf("declined %d queries, recorded %d", declined, existsReadOrderDeclines)
	}
	if orderOnly != existsReadOrderOrderOnly {
		t.Errorf("%d queries answered in another order, recorded %d", orderOnly, existsReadOrderOrderOnly)
	}
}
