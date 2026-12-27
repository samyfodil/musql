// Tests VACUUM <attached> through database/sql, against C SQLite.
package compat

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// vacuumScript runs steps through one driver, in a directory of its own, and
// returns what each answered. A step is "<conn> <sql>"; {d} is the directory.
func vacuumScript(t *testing.T, driverName string, steps []string) []string {
	t.Helper()
	dir := t.TempDir()
	conns := map[string]*sql.Conn{}
	open := func(name string) *sql.Conn {
		if c := conns[name]; c != nil {
			return c
		}
		db, err := sql.Open(driverName, filepath.Join(dir, "main.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if _, err := c.ExecContext(context.Background(), "PRAGMA busy_timeout=50"); err != nil {
			t.Fatal(err)
		}
		conns[name] = c
		return c
	}
	var out []string
	for _, step := range steps {
		name, q, _ := strings.Cut(step, " ")
		if q == "close" {
			conns[name].Close()
			delete(conns, name)
			continue
		}
		q = strings.ReplaceAll(q, "{d}", dir)
		rows, err := open(name).QueryContext(context.Background(), q)
		var got []string
		if err == nil {
			cols, _ := rows.Columns()
			for rows.Next() {
				vals := make([]any, len(cols))
				for i := range vals {
					vals[i] = new(any)
				}
				if err = rows.Scan(vals...); err != nil {
					break
				}
				for i := range vals {
					vals[i] = *vals[i].(*any)
				}
				got = append(got, fmt.Sprint(vals...))
			}
			if err == nil {
				err = rows.Err()
			}
			rows.Close()
		}
		if err != nil {
			msg := err.Error()
			for _, prefix := range []string{"engine: ", "sqlite: ", "driver: "} {
				msg = strings.TrimPrefix(msg, prefix)
			}
			// musql says more after "database is locked".
			if strings.Contains(msg, "database is locked") {
				msg = "database is locked"
			}
			got = append(got, "error: "+strings.ReplaceAll(msg, dir, "{d}"))
		}
		out = append(out, step+" => "+strings.Join(got, "; "))
	}
	return out
}

func TestDriverVacuumAttached(t *testing.T) {
	setup := []string{
		"a CREATE TABLE m(a)",
		"a INSERT INTO m VALUES(1),(2),(3)",
		"a DELETE FROM m WHERE a=2",
		"a ATTACH '{d}/aux.db' AS aux",
		"a CREATE TABLE aux.t(a)",
		"a CREATE TABLE aux.k(x INTEGER PRIMARY KEY, y UNIQUE)",
		"a CREATE VIEW aux.v AS SELECT a FROM t",
		"a INSERT INTO aux.t VALUES(10),(20),(30),(40)",
		"a INSERT INTO aux.k VALUES(5,'five'),(9,'nine')",
		"a DELETE FROM aux.t WHERE a=20",
	}
	read := []string{
		"a SELECT rowid, a FROM aux.t ORDER BY rowid",
		"a SELECT x, y FROM aux.k ORDER BY y",
		"a SELECT a FROM aux.v ORDER BY a",
		"a SELECT type, name FROM aux.sqlite_master ORDER BY name",
		"a SELECT rowid, a FROM m ORDER BY rowid",
		"a PRAGMA main.schema_version",
	}
	reopen := []string{"a close", "a ATTACH '{d}/aux.db' AS aux"}
	for name, steps := range map[string][]string{
		"bare":   {"a VACUUM aux"},
		"quoted": {`a VACUUM "aux"`, "a VACUUM 'AUX'", "a VACUUM [aux];"},
		"unknown": {
			"a VACUUM nosuch",
			"a BEGIN",
			"a VACUUM nosuch",
			"a COMMIT",
		},
		"transaction": {
			"a BEGIN",
			"a VACUUM aux",
			"a VACUUM aux INTO '{d}/no.db'",
			"a DETACH aux",
			"a ATTACH '{d}/aux.db' AS aux",
			"a INSERT INTO aux.t VALUES(50)",
			"a VACUUM aux",
			"a COMMIT",
			"a SAVEPOINT s",
			"a VACUUM aux",
			"a RELEASE s",
		},
		"into": {
			"a CREATE TABLE names(n)",
			"a INSERT INTO names VALUES('{d}/frommain.db')",
			"a CREATE TABLE aux.names(n)",
			"a INSERT INTO aux.names VALUES('{d}/fromaux.db')",
			// The target resolves on the connection: main's names wins.
			"a VACUUM aux INTO (SELECT n FROM names)",
			"a VACUUM aux INTO '{d}/frommain.db'",
			"a VACUUM aux INTO 5",
			"a VACUUM nosuch INTO '{d}/no.db'",
			"a ATTACH '{d}/frommain.db' AS copy",
			"a SELECT rowid, a FROM copy.t ORDER BY rowid",
			"a SELECT type, name FROM copy.sqlite_master ORDER BY name",
		},
		"temp": {
			"a CREATE TEMP TABLE tt(a)",
			"a INSERT INTO tt VALUES(1),(2),(3)",
			"a DELETE FROM tt WHERE a=2",
			"a VACUUM aux",
			"a SELECT rowid, a FROM tt",
			"a VACUUM",
			"a SELECT rowid, a FROM tt",
		},
		"same file as main": {
			"a ATTACH '{d}/main.db' AS again",
			"a VACUUM again",
			"a SELECT rowid, a FROM again.m ORDER BY rowid",
			"a INSERT INTO m VALUES(7)",
			"a SELECT rowid, a FROM again.m ORDER BY rowid",
		},
		// The requested page size is the connection's (db->nextPagesize),
		// whichever database a PRAGMA page_size names.
		"page size": {
			"a PRAGMA page_size=4096",
			"a PRAGMA aux.page_size=8192",
			"a VACUUM aux",
			"a PRAGMA aux.page_size",
			"a PRAGMA main.page_size",
			"a VACUUM",
			"a PRAGMA main.page_size",
		},
		"page size named for an attachment": {
			"a PRAGMA aux.page_size=16384",
			"a VACUUM",
			"a PRAGMA main.page_size",
			"a PRAGMA aux.page_size",
			"a VACUUM aux",
			"a PRAGMA aux.page_size",
		},
		"page size in a transaction": {
			"a BEGIN",
			"a INSERT INTO aux.t VALUES(60)",
			"a PRAGMA aux.page_size=8192",
			"a INSERT INTO m VALUES(8)",
			"a COMMIT",
			"a VACUUM",
			"a PRAGMA main.page_size",
			"a PRAGMA page_size=16384",
			"a VACUUM aux",
			"a PRAGMA aux.page_size",
		},
		"page size and a WAL vacuum": {
			"a PRAGMA aux.journal_mode=wal",
			"a PRAGMA page_size=8192",
			"a VACUUM aux",
			"a PRAGMA aux.page_size",
			"a VACUUM",
			"a PRAGMA main.page_size",
		},
		// So is the auto_vacuum request (db->nextAutovac), which no VACUUM
		// clears.
		"auto_vacuum named for an attachment": {
			"a PRAGMA aux.auto_vacuum=full",
			"a PRAGMA aux.auto_vacuum",
			"a VACUUM",
			"a PRAGMA main.auto_vacuum",
			"a PRAGMA aux.auto_vacuum",
			"a VACUUM aux",
			"a PRAGMA aux.auto_vacuum",
		},
		"auto_vacuum for main, then an attachment's vacuum": {
			"a PRAGMA auto_vacuum=incremental",
			"a VACUUM aux",
			"a PRAGMA aux.auto_vacuum",
			"a PRAGMA main.auto_vacuum",
			"a PRAGMA aux.auto_vacuum=none",
			"a VACUUM",
			"a PRAGMA main.auto_vacuum",
			"a VACUUM aux",
			"a PRAGMA aux.auto_vacuum",
		},
		"auto_vacuum in a transaction": {
			"a BEGIN",
			"a INSERT INTO aux.t VALUES(60)",
			"a PRAGMA aux.auto_vacuum=full",
			"a INSERT INTO m VALUES(8)",
			"a COMMIT",
			"a VACUUM",
			"a PRAGMA main.auto_vacuum",
		},
		"two connections": {
			"b ATTACH '{d}/aux.db' AS aux",
			"b SELECT rowid, a FROM aux.t ORDER BY rowid",
			"a VACUUM aux",
			"b SELECT rowid, a FROM aux.t ORDER BY rowid",
			"b INSERT INTO aux.t VALUES(50)",
			"a VACUUM aux",
			"b SELECT rowid, a FROM aux.t ORDER BY rowid",
			"b BEGIN",
			"b SELECT count(*) FROM aux.t",
			"b COMMIT",
			"a VACUUM aux",
			"b INSERT INTO aux.t VALUES(70)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var all []string
			all = append(all, setup...)
			all = append(all, steps...)
			all = append(all, read...)
			all = append(all, reopen...)
			all = append(all, read...)
			want := vacuumScript(t, "sqlite3", all)
			got := vacuumScript(t, "sqlite", all)
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("step %d\n  C:     %s\n  musql: %s", i, want[i], got[i])
				}
			}
		})
	}
}
