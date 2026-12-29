package compat

// Parameters outside DML and queries (#720): ATTACH, DETACH and VACUUM INTO
// bind them, and the statements that refuse them refuse them as C does.

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	_ "github.com/samyfodil/musql/driver"
)

// paramState is what a statement left behind: the attached databases, the
// schema, and the database files.
func paramState(t *testing.T, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT name FROM pragma_database_list WHERE name<>'temp'`,
		`SELECT sql FROM sqlite_master WHERE sql IS NOT NULL`,
	} {
		b.WriteString(ctasDump(t, db, q))
	}
	es, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if n := e.Name(); !strings.HasSuffix(n, ".lock") && !strings.HasSuffix(n, ".delta") {
			fmt.Fprintf(&b, "%s ", n)
		}
	}
	return b.String()
}

// paramRun runs script against driver in a directory of its own and returns its
// transcript.
func paramRun(t *testing.T, driver string, script func(db *sql.DB, note func(...any))) string {
	t.Helper()
	var out strings.Builder
	t.Run(driver, func(t *testing.T) {
		t.Chdir(t.TempDir())
		db, err := sql.Open(driver, "main.db")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		for _, s := range []string{`CREATE TABLE t(a, b)`, `INSERT INTO t VALUES(1,2)`} {
			if _, err := db.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
		script(db, func(v ...any) {
			fmt.Fprintln(&out, v...)
			fmt.Fprintln(&out, paramState(t, db))
		})
	})
	return out.String()
}

func paramCompare(t *testing.T, script func(db *sql.DB, note func(...any))) {
	t.Helper()
	c, m := paramRun(t, "sqlite3", script), paramRun(t, "sqlite", script)
	if c != m {
		t.Errorf("C:\n%s\nmusql:\n%s", c, m)
	}
}

func TestAttachDetachVacuumParameters(t *testing.T) {
	n := sql.Named
	for _, st := range []struct {
		q    string
		runs [][]any // one prepared statement runs once per entry
	}{
		{`ATTACH ? AS aux`, [][]any{{"a.db"}, {"b.db"}, {nil}, {5}, {2.5}, {[]byte("blob.db")}, {""}, {":memory:"}, {"file:u.db?mode=rwc"}, {"no/such/x.db"}, {"nul.db\x00tail"}}},
		{`ATTACH ? AS ?`, [][]any{{"a.db", "x"}, {"b.db", nil}, {"c.db", "main"}, {"d.db", "temp"}, {"e.db", 7}, {"f.db", "seeded"}}},
		{`ATTACH ?2 AS ?1`, [][]any{{"y", "a.db"}}},
		{`ATTACH DATABASE :p AS @n KEY $k`, [][]any{{n("p", "a.db"), n("n", "q"), n("k", "zz")}, {"b.db", "r", nil}}},
		{`ATTACH ? || '.db' AS lower(?)`, [][]any{{"a", "QQ"}}},
		{`ATTACH 'a.db' AS aux KEY ?`, [][]any{{"k"}}},
		{`ATTACH (SELECT ?) AS aux`, [][]any{{"a.db"}}},
		{`ATTACH CASE WHEN ? THEN 'a.db' ELSE 'b.db' END AS aux`, [][]any{{0}, {1}}},
		{`ATTACH ? AS aux;`, [][]any{{"a.db"}}},
		{`ATTACH ? AS aux junk`, [][]any{{"a.db"}}},
		{`ATTACH max(?) AS aux`, [][]any{{"a.db"}}},
		{`ATTACH ? AS count(*)`, [][]any{{"a.db"}}},
		{`DETACH ?`, [][]any{{"seeded"}, {"seeded"}, {nil}, {"main"}, {"temp"}, {"nope"}}},
		{`DETACH DATABASE :n`, [][]any{{n("n", "SEEDED")}}},
		{`DETACH lower(?)`, [][]any{{"SeeDed"}}},
		{`DETACH x || ?`, [][]any{{"seeded"}}},
		{`VACUUM INTO ?`, [][]any{{"c1.db"}, {"c2.db"}, {"c1.db"}, {nil}, {5}, {[]byte("c3.db")}, {""}}},
		{`VACUUM main INTO :f`, [][]any{{n("f", "c1.db")}}},
		{`VACUUM INTO ?2 || ?1`, [][]any{{".db", "c"}}},
		{`VACUUM INTO (SELECT ?)`, [][]any{{"c1.db"}}},
		{`VACUUM INTO (SELECT ? || b FROM t WHERE a = ?)`, [][]any{{"c", 1}}},
		{`VACUUM nope INTO ?`, [][]any{{"c1.db"}}},
		{`VACUUM ?`, [][]any{{"c1.db"}}},
		{`EXPLAIN ATTACH ? AS aux`, [][]any{{"a.db"}}},
	} {
		for _, prepared := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/prepared=%v", st.q, prepared), func(t *testing.T) {
				paramCompare(t, func(db *sql.DB, note func(...any)) {
					if _, err := db.Exec(`ATTACH 'seed.db' AS seeded`); err != nil {
						t.Fatal(err)
					}
					exec := func(args ...any) (sql.Result, error) { return db.Exec(st.q, args...) }
					if prepared {
						p, err := db.Prepare(st.q)
						if err != nil {
							note("run:", err)
							return
						}
						defer p.Close()
						exec = p.Exec
					}
					for _, args := range st.runs {
						_, err := exec(args...)
						note("run:", err)
						// What the database holds after an ATTACH or a copy.
						for _, name := range []string{"c1.db", "c2.db", "c.db", "c3.db", "c2"} {
							if _, serr := os.Stat(name); serr == nil {
								note("copy:", ctasDump(t, db, `SELECT 1`))
								if _, err := db.Exec(`ATTACH '` + name + `' AS copy`); err != nil {
									note("copy:", err)
									continue
								}
								note("copy:", ctasDump(t, db, `SELECT * FROM copy.t`))
								db.Exec(`DETACH copy`)
							}
						}
					}
				})
			})
		}
	}
}

// TestRefusedParameters: the same error text, with the arguments bound and, for
// CREATE, ALTER and the statements whose grammar has no expression, without.
func TestRefusedParameters(t *testing.T) {
	for _, q := range []string{
		`CREATE INDEX i ON t(a) WHERE a > ?`,
		`CREATE INDEX i ON t(a+?)`,
		`CREATE INDEX i ON t(?)`,
		`CREATE UNIQUE INDEX i ON t(a, b+:x) WHERE a > :y`,
		`CREATE INDEX i ON t(nocol) WHERE a > ?`,
		`CREATE INDEX i ON t(a) WHERE nocol > ?`,
		`CREATE INDEX i ON t(a) WHERE ? > nocol`,
		`CREATE INDEX i ON nope(a) WHERE a > ?`,
		`CREATE TABLE w(a CHECK (a > ?))`,
		`CREATE TABLE w(a, CHECK (a > :v))`,
		`CREATE TEMP TABLE w(a CHECK (a IN (SELECT ?)))`,
		`CREATE TABLE w(a CHECK (a > ?), b AS (a+?))`,
		`CREATE TABLE w(a, b AS (a+?))`,
		`CREATE TABLE w(a, b AS (a+?) STORED)`,
		`CREATE TABLE w(a DEFAULT ?)`,
		`CREATE TABLE w(a DEFAULT -?)`,
		`CREATE TABLE w(a DEFAULT (?+1))`,
		`CREATE TABLE w(a DEFAULT :d CHECK (a > ?))`,
		`CREATE TABLE w(a, UNIQUE(a+?))`,
		`CREATE TABLE w(a, PRIMARY KEY(?))`,
		`CREATE TABLE t(a CHECK (a > ?))`,
		`CREATE VIEW w AS SELECT ?`,
		`CREATE TRIGGER g AFTER INSERT ON t BEGIN SELECT ?; END`,
		`ALTER TABLE t ADD COLUMN c CHECK (c > ?)`,
		`ALTER TABLE t ADD COLUMN c CHECK (c > 0 OR ?)`,
		`ALTER TABLE t ADD COLUMN c DEFAULT 1 CHECK (c > ?)`,
		`ALTER TABLE t ADD COLUMN c DEFAULT ?`,
		`ALTER TABLE t ADD COLUMN c DEFAULT -?`,
		`ALTER TABLE t ADD COLUMN c DEFAULT (?)`,
		`ALTER TABLE t ADD COLUMN c AS (a+?)`,
		`ALTER TABLE t ADD CHECK (a > ?)`,
		`ALTER TABLE t ADD CONSTRAINT k CHECK (a > ?)`,
		`ALTER TABLE t RENAME TO ?`,
		`ALTER TABLE t DROP COLUMN ?`,
		`PRAGMA user_version = ?`,
		`PRAGMA user_version(?)`,
		`PRAGMA user_version = :v`,
		`PRAGMA user_version = ?3`,
		`PRAGMA user_version = -?`,
		`PRAGMA user_version = +?`,
		`PRAGMA user_version ?`,
		`PRAGMA main.user_version = $a`,
		`PRAGMA table_info(?)`,
		`PRAGMA foreign_keys = ?`,
		`PRAGMA journal_mode = ?`,
		`PRAGMA busy_timeout = ?`,
		`PRAGMA locking_mode = ?`,
		`PRAGMA secure_delete = @x`,
		`PRAGMA max_page_count = ?`,
		`PRAGMA ?`,
		`ANALYZE ?`,
		`REINDEX ?`,
		`DROP TABLE ?`,
		`SAVEPOINT ?`,

		// Parameters C's parser drops are refused by nothing.
		`CREATE TABLE w(a CHECK (0 AND ?))`,
		`CREATE TABLE w(a CHECK (? AND a AND 0))`,
		`CREATE TABLE w(a CHECK (a IN () OR ? IN ()))`,
		`CREATE TABLE w(a, b AS (0 AND ?))`,
		`CREATE INDEX i ON t(a) WHERE 0 AND ?`,
		`CREATE INDEX i ON t(0 AND ?)`,
		`ALTER TABLE t ADD COLUMN c CHECK (0 AND ?)`,
		`CREATE TRIGGER g AFTER INSERT ON t WHEN 0 AND ? BEGIN SELECT 1; END`,
		`CREATE TABLE IF NOT EXISTS t(a CHECK (a > ?))`,
		`CREATE TABLE w AS SELECT ? AS v`,
		`CREATE VIRTUAL TABLE w USING fts4(a, ?)`,
	} {
		// As many arguments as the statement has parameters.
		args := []any{}
		switch {
		case strings.Contains(q, "VIRTUAL"):
		case strings.Contains(q, "?3"):
			args = []any{1, 2, 3}
		default:
			for range strings.Count(q, "?") + strings.Count(q, ":") + strings.Count(q, "@") + strings.Count(q, "$") {
				args = append(args, 1)
			}
		}
		for _, how := range []string{"prepared", "exec", "unbound"} {
			// A CREATE TABLE AS needs its arguments, and db.Exec's arity
			// message is not the subject.
			if how == "unbound" && strings.Contains(q, " AS SELECT ?") {
				continue
			}
			t.Run(q+"/"+how, func(t *testing.T) {
				paramCompare(t, func(db *sql.DB, note func(...any)) {
					var err error
					switch how {
					case "prepared":
						var p *sql.Stmt
						if p, err = db.Prepare(q); err == nil {
							_, err = p.Exec(args...)
							p.Close()
						}
					case "exec":
						_, err = db.Exec(q, args...)
					default:
						_, err = db.Exec(q)
					}
					note("run:", err)
					_, err = db.Exec(`INSERT INTO t(a, b) VALUES(3, 4)`)
					note("insert:", err)
				})
			})
		}
	}
}
