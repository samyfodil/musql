package compat

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/samyfodil/musql/driver"
	"github.com/samyfodil/musql/engine"
)

var pragmaTVFSchemaNames = []string{"auto_vacuum", "cache_size", "cache_spill", "journal_mode",
	"journal_size_limit", "locking_mode", "page_count", "page_size", "synchronous"}

var pragmaTVFPlainNames = []string{"analysis_limit", "application_id", "automatic_index", "busy_timeout",
	"cell_size_check", "checkpoint_fullfsync", "count_changes", "defer_foreign_keys",
	"empty_result_callbacks", "encoding", "foreign_keys", "freelist_count", "full_column_names",
	"fullfsync", "hard_heap_limit", "ignore_check_constraints", "legacy_alter_table", "query_only",
	"read_uncommitted", "recursive_triggers", "reverse_unordered_selects", "schema_version",
	"secure_delete", "short_column_names", "soft_heap_limit", "temp_store", "threads",
	"trusted_schema", "user_version", "writable_schema"}

// pragmaTVFDeclines are the queries C answers and musql refuses, each because
// the plain PRAGMA is refused too.
var pragmaTVFDeclines = []string{
	"pragma_max_page_count", "pragma_compile_options", "pragma_optimize",
	"pragma_page_count('aux')", "pragma_page_count WHERE schema='aux'",
	"pragma_page_count('temp')", "pragma_auto_vacuum('temp')", "pragma_page_size('temp')",
	"pragma_cache_spill('temp')",
	// temp_store=MEMORY has been set by then.
	"pragma_journal_mode('temp')",
}

// pragmaTVFSettings moves each setting off its default.
var pragmaTVFSettings = []string{
	"PRAGMA analysis_limit=77", "PRAGMA application_id=12", "PRAGMA automatic_index=0",
	"PRAGMA busy_timeout=1234", "PRAGMA cell_size_check=1", "PRAGMA checkpoint_fullfsync=1",
	"PRAGMA defer_foreign_keys=0", "PRAGMA empty_result_callbacks=1", "PRAGMA foreign_keys=1",
	"PRAGMA fullfsync=1", "PRAGMA ignore_check_constraints=1", "PRAGMA legacy_alter_table=1",
	"PRAGMA read_uncommitted=1", "PRAGMA recursive_triggers=1", "PRAGMA reverse_unordered_selects=1",
	"PRAGMA secure_delete=1", "PRAGMA soft_heap_limit=1000000", "PRAGMA temp_store=2",
	"PRAGMA threads=3", "PRAGMA trusted_schema=0", "PRAGMA user_version=42",
	"PRAGMA cache_size=123", "PRAGMA aux.cache_size=456", "PRAGMA cache_spill=999",
	"PRAGMA journal_size_limit=4096", "PRAGMA aux.journal_size_limit=8192",
	"PRAGMA synchronous=3", "PRAGMA aux.synchronous=0",
	"PRAGMA journal_mode=truncate", "PRAGMA aux.journal_mode=persist",
	"PRAGMA full_column_names=1", "PRAGMA short_column_names=0",
	"PRAGMA count_changes=1", "PRAGMA writable_schema=1", "PRAGMA query_only=1",
}

func pragmaTVFQueries() []string {
	var out []string
	for _, n := range pragmaTVFSchemaNames {
		v := "pragma_" + n
		out = append(out, "SELECT * FROM "+v)
		for _, s := range []string{"main", "aux", "temp", "nope"} {
			out = append(out, "SELECT * FROM "+v+"('"+s+"')")
		}
		out = append(out, "SELECT schema FROM "+v+"('main')", "SELECT * FROM "+v+" WHERE schema='aux'",
			"SELECT * FROM "+v+"('main','aux')")
	}
	for _, n := range pragmaTVFPlainNames {
		out = append(out, "SELECT * FROM pragma_"+n, "SELECT * FROM pragma_"+n+"('main')")
	}
	return append(out, "SELECT * FROM pragma_max_page_count", "SELECT * FROM pragma_max_page_count('aux')",
		"SELECT * FROM pragma_compile_options", "SELECT * FROM pragma_optimize")
}

type pragmaTVFQuery func(string) ([]string, [][]string, error)

func comparePragmaTVF(t *testing.T, stage, q string, mine, c pragmaTVFQuery) {
	t.Helper()
	mc, mr, merr := mine(q)
	cc, cr, cerr := c(q)
	if merr != nil && cerr == nil && slices.ContainsFunc(pragmaTVFDeclines, func(d string) bool {
		return strings.Contains(q, d)
	}) {
		return
	}
	if merr != nil || cerr != nil {
		if merr == nil || cerr == nil || !strings.HasSuffix(merr.Error(), cerr.Error()) {
			t.Errorf("%s: %s\n musql: %v %v\n     c: %v %v", stage, q, mr, merr, cr, cerr)
		}
		return
	}
	// page_count counts this format's own pages.
	if strings.Contains(q, "page_count") && !strings.Contains(q, "max_") && !strings.Contains(q, "schema FROM") {
		if !slices.Equal(mc, cc) || len(mr) != len(cr) {
			t.Errorf("%s: %s: shape %v %v, c %v %v", stage, q, mc, mr, cc, cr)
		}
		return
	}
	if !slices.Equal(mc, cc) || !slices.EqualFunc(mr, cr, slices.Equal) {
		t.Errorf("%s: %s\n musql: %v %v\n     c: %v %v", stage, q, mc, mr, cc, cr)
	}
}

func settingTVFSetup(dir string) []string {
	return []string{"ATTACH '" + filepath.Join(dir, "aux.db") + "' AS aux",
		"CREATE TABLE t(a)", "CREATE TABLE aux.u(a)", "CREATE TEMP TABLE v(a)"}
}

func TestPragmaSettingTableValuedMatchesCSQLite(t *testing.T) {
	var runs []func(string) error
	var queries []pragmaTVFQuery
	for _, name := range []string{driver.DriverName, "sqlite3"} {
		dir := t.TempDir()
		db, err := sql.Open(name, filepath.Join(dir, "main.db"))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		run := func(q string) error { _, err := db.Exec(q); return err }
		for _, q := range settingTVFSetup(dir) {
			if err := run(q); err != nil {
				t.Fatalf("%s: %s: %v", name, q, err)
			}
		}
		runs = append(runs, run)
		queries = append(queries, func(q string) ([]string, [][]string, error) { return queryAll(db, q) })
	}
	all := pragmaTVFQueries()
	for _, q := range all {
		comparePragmaTVF(t, "default", q, queries[0], queries[1])
	}
	for _, s := range pragmaTVFSettings {
		merr, cerr := runs[0](s), runs[1](s)
		if (merr == nil) != (cerr == nil) {
			t.Fatalf("%s: musql %v, c %v", s, merr, cerr)
		}
	}
	for _, q := range all {
		comparePragmaTVF(t, "set", q, queries[0], queries[1])
	}
	for _, s := range []string{"PRAGMA query_only=0", "BEGIN", "PRAGMA defer_foreign_keys=1"} {
		for _, run := range runs {
			if err := run(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	for _, q := range all {
		// PRAGMA temp.cache_size itself differs here: C's temp database takes
		// the default size once its schema is read.
		if !strings.Contains(q, "pragma_cache_size('temp')") {
			comparePragmaTVF(t, "in transaction", q, queries[0], queries[1])
		}
	}
}

// TestPragmaSettingTableValuedEngineMatchesCSQLite is the same on a write
// session, without the driver's connection state in between.
func TestPragmaSettingTableValuedEngineMatchesCSQLite(t *testing.T) {
	dir := t.TempDir()
	n, err := engine.Create(filepath.Join(dir, "main.musq"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	cdir := t.TempDir()
	cdb, err := sql.Open("sqlite3", filepath.Join(cdir, "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	cdb.SetMaxOpenConns(1)
	t.Cleanup(func() { cdb.Close() })
	for i, q := range settingTVFSetup(dir) {
		if err := n.Exec(q); err != nil {
			t.Fatalf("engine: %s: %v", q, err)
		}
		if _, err := cdb.Exec(settingTVFSetup(cdir)[i]); err != nil {
			t.Fatalf("c: %s: %v", q, err)
		}
	}
	mine := func(q string) ([]string, [][]string, error) {
		cols, rows, err := n.Query(q, nil)
		var out [][]string
		for _, r := range rows {
			s := make([]string, len(r))
			for i, v := range r {
				switch v.Typ {
				case engine.Null:
					s[i] = "<nil>"
				case engine.Int:
					s[i] = strconv.FormatInt(v.I, 10)
				default:
					s[i] = string(v.S)
				}
			}
			out = append(out, s)
		}
		return cols, out, err
	}
	c := func(q string) ([]string, [][]string, error) { return queryAll(cdb, q) }
	for _, s := range pragmaTVFSettings {
		// The session refuses what only the driver serves.
		if err := n.Exec(s); err != nil {
			t.Logf("engine: %s: %v", s, err)
			continue
		}
		if _, err := cdb.Exec(s); err != nil {
			t.Fatalf("c: %s: %v", s, err)
		}
	}
	for _, q := range pragmaTVFQueries() {
		comparePragmaTVF(t, "engine", q, mine, c)
	}
}
