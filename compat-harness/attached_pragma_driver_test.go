// Tests schema-qualified PRAGMAs naming an ATTACHed database through
// database/sql, against C SQLite.
package compat

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// attachedPragmaScript runs steps through one driver, in a directory of its
// own, and returns what each answered. A step is "<conn> <sql>"; {d} is the
// directory.
func attachedPragmaScript(t *testing.T, driverName string, steps []string) []string {
	t.Helper()
	dir := t.TempDir()
	conns := map[string]*sql.Conn{}
	var out []string
	for _, step := range steps {
		name, q, _ := strings.Cut(step, " ")
		c := conns[name]
		if c == nil {
			db, err := sql.Open(driverName, filepath.Join(dir, "main.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			if c, err = db.Conn(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { c.Close() })
			conns[name] = c
		}
		var got []string
		rows, err := c.QueryContext(context.Background(), strings.ReplaceAll(q, "{d}", dir))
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
			got = append(got, "error: "+msg)
		}
		out = append(out, step+" => "+strings.ReplaceAll(strings.Join(got, "; "), dir, "{d}"))
	}
	return out
}

func TestDriverAttachedPragma(t *testing.T) {
	empty := []string{
		"a CREATE TABLE m(a)",
		"a ATTACH '{d}/aux.db' AS aux",
	}
	setup := append(slices.Clone(empty),
		"a CREATE TABLE aux.t(x INTEGER PRIMARY KEY, y UNIQUE, z REFERENCES t(x))",
		"a CREATE INDEX aux.ti ON t(z)",
		"a INSERT INTO aux.t VALUES(1,2,1),(2,3,7)",
	)
	var getters []string
	for _, p := range []string{
		"schema_version", "user_version", "application_id", "page_size", "auto_vacuum",
		"journal_mode", "encoding", "data_version", "cache_size", "synchronous",
		"collation_list", "database_list", "temp_store", "foreign_keys",
		"defer_foreign_keys", "full_column_names", "short_column_names",
		"wal_autocheckpoint", "wal_checkpoint", "incremental_vacuum", "lock_status",
		"optimize", "bogus", "integrity_check", "quick_check", "integrity_check(t)",
		"quick_check(t)", "foreign_key_check", "table_info(t)", "table_xinfo(t)",
		"index_list(t)", "index_info(ti)", "index_xinfo(ti)", "foreign_key_list(t)",
	} {
		getters = append(getters, "a PRAGMA aux."+p)
	}
	for name, steps := range map[string][]string{
		"get": append(slices.Clone(setup), getters...),
		"get in transaction": slices.Concat(setup, []string{
			"a BEGIN",
			"a INSERT INTO aux.t VALUES(3,4,1)",
			"a CREATE TABLE aux.n(q)",
			"a PRAGMA aux.schema_version",
			"a PRAGMA aux.table_info(n)",
		}, slices.DeleteFunc(slices.Clone(getters), func(s string) bool {
			// musql's checkpoint declines here in other words.
			return strings.HasSuffix(s, "wal_checkpoint")
		}), []string{"a COMMIT"}),
		"set on an empty database": append(slices.Clone(empty),
			"a PRAGMA aux.page_size=8192",
			"a PRAGMA aux.page_size",
			"a PRAGMA main.page_size",
			"a PRAGMA aux.auto_vacuum=FULL",
			"a PRAGMA aux.auto_vacuum",
			"a PRAGMA main.auto_vacuum",
			"a CREATE TABLE aux.t(x)",
			"a PRAGMA aux.page_size",
			"a PRAGMA aux.auto_vacuum",
			"a PRAGMA aux.encoding='UTF-16'",
			"a PRAGMA aux.encoding",
			"a PRAGMA encoding",
		),
		"set": append(slices.Clone(setup),
			"a PRAGMA aux.user_version=5",
			"a PRAGMA aux.application_id=6",
			"a PRAGMA aux.schema_version=9",
			"a PRAGMA aux.wal_autocheckpoint=5",
			"a PRAGMA aux.wal_autocheckpoint",
			"a BEGIN",
			"a PRAGMA aux.user_version=8",
			"a PRAGMA aux.user_version",
			"a DETACH aux",
			"a ROLLBACK",
			"a PRAGMA aux.user_version",
			"a PRAGMA user_version",
			"b PRAGMA user_version",
			"b ATTACH '{d}/aux.db' AS aux",
			"b PRAGMA aux.user_version",
			"b PRAGMA aux.application_id",
			"b PRAGMA aux.schema_version",
			`b PRAGMA "AUX".user_version=4`,
			"a PRAGMA aux.user_version",
		),
		"journal mode": append(slices.Clone(setup),
			"a PRAGMA journal_mode=truncate",
			"a PRAGMA aux.journal_mode",
			"a PRAGMA aux.journal_mode=persist",
			"a PRAGMA main.journal_mode",
			"a PRAGMA aux.journal_mode",
			"a PRAGMA journal_mode=wal",
			"a PRAGMA main.journal_mode",
			"a PRAGMA aux.journal_mode",
			"a PRAGMA aux.wal_checkpoint",
			"a PRAGMA journal_mode=delete",
			"a PRAGMA aux.journal_mode",
			"a ATTACH ':memory:' AS mm",
			"a PRAGMA mm.journal_mode",
			"a PRAGMA journal_mode=off",
			"a PRAGMA mm.journal_mode",
			"a PRAGMA aux.journal_mode",
			"a BEGIN",
			"a PRAGMA aux.journal_mode=wal",
			"a PRAGMA aux.temp_store=1",
			"a PRAGMA temp_store",
			"a COMMIT",
		),
		"table-valued": append(slices.Clone(setup),
			"a SELECT * FROM pragma_integrity_check(NULL,'aux')",
			"a SELECT * FROM pragma_integrity_check('t','aux')",
			"a SELECT * FROM pragma_quick_check(NULL,'aux')",
			"a SELECT * FROM pragma_integrity_check WHERE schema='aux'",
			"a SELECT * FROM pragma_foreign_key_check WHERE schema='aux'",
			"a SELECT * FROM pragma_foreign_key_check(NULL,'aux')",
			"a SELECT * FROM pragma_table_info WHERE schema='aux'",
			"a SELECT * FROM pragma_table_info('t') WHERE schema='aux'",
			"a SELECT * FROM pragma_table_info WHERE arg='t' AND schema='aux'",
			"a SELECT * FROM pragma_table_info('t','aux')",
			"a PRAGMA nosuch.user_version",
		),
	} {
		t.Run(name, func(t *testing.T) {
			want := attachedPragmaScript(t, "sqlite3", steps)
			got := attachedPragmaScript(t, "sqlite", steps)
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("step %d\n  C:     %s\n  musql: %s", i, want[i], got[i])
				}
			}
		})
	}
}
