// ANALYZE and REINDEX naming an attached database or an object in one, against
// C SQLite (#838, #851).
package compat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var analyzeAttachedSetup = []string{
	"ATTACH '{d}/a.db' AS aux",
	"ATTACH '{d}/b.db' AS aux2",
	"CREATE TABLE m(x)", "CREATE INDEX mi ON m(x)", "INSERT INTO m VALUES(1),(1),(3)",
	"CREATE TABLE aux.n(v)", "CREATE INDEX aux.ni ON n(v)", "INSERT INTO aux.n VALUES(1),(2)",
	"CREATE TABLE both1(a)", "CREATE INDEX bi ON both1(a)", "INSERT INTO both1 VALUES(1)",
	"CREATE TABLE aux.both1(a)", "CREATE INDEX aux.bi ON both1(a)", "INSERT INTO aux.both1 VALUES(1),(2),(3),(4)",
	"CREATE TABLE aux2.n(v)", "CREATE INDEX aux2.ni2 ON n(v)", "INSERT INTO aux2.n VALUES(1),(2),(3),(4),(5)",
	"CREATE TABLE aux2.far(v)", "CREATE INDEX aux2.fari ON far(v)", "INSERT INTO aux2.far VALUES(7)",
	// a table in one database, an index of the same name in a later one
	"CREATE TABLE clash(a)", "INSERT INTO clash VALUES(1)",
	"CREATE TABLE aux.c2(a)", "CREATE INDEX aux.clash ON c2(a)", "INSERT INTO aux.c2 VALUES(1),(2)",
	"CREATE TABLE aux.nocase(a)", "CREATE INDEX aux.nci ON nocase(a)", "INSERT INTO aux.nocase VALUES('a')",
	"CREATE TABLE aux.wr(a PRIMARY KEY, b) WITHOUT ROWID", "INSERT INTO aux.wr VALUES(1,2),(3,4)",
	"CREATE VIEW aux.av AS SELECT v FROM n",
	"CREATE VIEW mv AS SELECT x FROM m",
	"CREATE TEMP TABLE tt(a)", "CREATE INDEX temp.tti ON tt(a)", "INSERT INTO tt VALUES(1),(2)",
}

var analyzeAttachedStatements = []string{
	"ANALYZE", "analyze;", "/* c */ ANALYZE", "ANALYZE main", "ANALYZE aux", "ANALYZE AUX", "ANALYZE 'aux'", `ANALYZE "aux2"`, "ANALYZE temp",
	"ANALYZE n", "ANALYZE N", "ANALYZE ni", "ANALYZE NI", "ANALYZE far", "ANALYZE fari", "ANALYZE ni2",
	"ANALYZE both1", "ANALYZE bi", "ANALYZE m", "ANALYZE M", "ANALYZE clash", "ANALYZE c2", "ANALYZE nocase",
	"ANALYZE wr", "ANALYZE av", "ANALYZE mv", "ANALYZE sqlite_schema", "ANALYZE sqlite_master", "ANALYZE sqlite_stat1",
	"ANALYZE aux.n", "ANALYZE Aux.N", "ANALYZE aux.ni", "ANALYZE aux.both1", "ANALYZE aux.bi", "ANALYZE main.both1",
	"ANALYZE aux.clash", "ANALYZE main.clash", "ANALYZE aux.av", "ANALYZE aux.wr", "ANALYZE aux2.n",
	"ANALYZE aux.sqlite_master", "ANALYZE aux.sqlite_schema", "ANALYZE aux.sqlite_temp_master",
	"ANALYZE aux.m", "ANALYZE main.n", "ANALYZE temp.n", "ANALYZE aux.tt", "ANALYZE aux.nosuch", "ANALYZE Aux.NoSuch",
	"ANALYZE main.nosuch", "ANALYZE nosuch", "ANALYZE nodb.n", "ANALYZE NoDb.n", `ANALYZE "no db".n`,
	"ANALYZE aux.sqlite_autoindex_wr_1", "ANALYZE 'n'", "ANALYZE aux.'n'",
	"ANALYZE tt", "ANALYZE tti", "ANALYZE temp.tt", "ANALYZE temp.tti", "ANALYZE sqlite_temp_master",
	"REINDEX", "REINDEX n", "REINDEX ni", "REINDEX far", "REINDEX fari", "REINDEX both1", "REINDEX clash",
	"REINDEX av", "REINDEX mv", "REINDEX wr", "REINDEX tt", "REINDEX tti",
	"REINDEX aux.n", "REINDEX aux.ni", "REINDEX AUX.NI", "REINDEX aux2.ni2", "REINDEX aux.av", "REINDEX temp.tt", "REINDEX temp.tti",
	"REINDEX binary", "REINDEX NOCASE", "REINDEX rtrim", "REINDEX nocase", "REINDEX aux.nocase", "REINDEX aux.binary",
	"REINDEX expressions", "REINDEX aux.expressions", "REINDEX sqlite_master", "REINDEX aux.sqlite_master",
	"REINDEX aux", "REINDEX main", "REINDEX temp", "REINDEX nosuch", "REINDEX aux.nosuch", "REINDEX nodb.n",
	"REINDEX NoDb.n", "REINDEX main.n", "REINDEX aux.m", "REINDEX aux.tt",
	"ANALYZE sqlite_autoindex_wr_1", "ANALYZE SQLITE_AUTOINDEX_WR_1", "ANALYZE sqlite_autoindex_wr_2", "ANALYZE sqlite_autoindex_n_1",
	"REINDEX sqlite_autoindex_wr_1", "REINDEX sqlite_autoindex_wr_2", "DROP INDEX sqlite_autoindex_wr_1",
	"ANALYZE aux.n extra", "ANALYZE n extra", "ANALYZE nosuch extra", "ANALYZE nodb.n extra", "REINDEX n extra",
	"REINDEX aux.n extra", "REINDEX nosuch extra", "ANALYZE 5", "REINDEX 5", "ANALYZE ,", "ANALYZE +", "ANALYZE n 'x'",
	`ANALYZE n "x"`, "ANALYZE n [x]", "ANALYZE n x'00'", "ANALYZE n 1.5", "ANALYZE 'n' n", "REINDEX n n;",
	"ANALYZE n select", "ANALYZE n (", "ANALYZE aux.n.x", "ANALYZE aux . n extra", "ANALYZE aux.select",
	"REINDEX aux.select", "ANALYZE aux.(", "ANALYZE aux.5", "ANALYZE aux.", "REINDEX aux.",
	// empty statements
	"ANALYZE;;", "ANALYZE; ;", ";;ANALYZE", "ANALYZE n;;", "ANALYZE aux.ni ; ;", "REINDEX;;", "REINDEX n;;", "ANALYZE nosuch;;", "ANALYZE n extra;;",
}

// analyzeAttachedRun runs stmt on a fresh main+aux+aux2 and returns what it
// answered and what every database holds afterwards.
func analyzeAttachedRun(t *testing.T, driverName, stmt string, before []string) []string {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open(driverName, filepath.Join(dir, "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	message := func(err error) string {
		msg := err.Error()
		for _, prefix := range []string{"engine: ", "sqlite: ", "driver: "} {
			msg = strings.TrimPrefix(msg, prefix)
		}
		return strings.ReplaceAll(msg, dir, "{d}")
	}
	for _, q := range slices.Concat(analyzeAttachedSetup, before) {
		if _, err := c.ExecContext(ctx, strings.ReplaceAll(q, "{d}", dir)); err != nil {
			t.Fatalf("%s: %s: %v", driverName, q, err)
		}
	}
	answer := "ok"
	if _, err := c.ExecContext(ctx, stmt); err != nil {
		answer = "error: " + message(err)
	}
	out := []string{answer}
	dump := func(label, q string) {
		rows, err := c.QueryContext(ctx, q)
		if err != nil {
			out = append(out, label+": "+message(err))
			return
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var a, b, s any
			if err := rows.Scan(&a, &b, &s); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("%s|%s|%s", a, b, s))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		out = append(out, label+": "+strings.Join(got, " "))
	}
	dump("temp.schema", "SELECT type, name, sql FROM sqlite_temp_master WHERE name LIKE 'sqlite_stat%'")
	for _, s := range []string{"main", "aux", "aux2", "temp"} {
		dump(s+".stat1", "SELECT tbl, idx, stat FROM "+s+".sqlite_stat1 ORDER BY 1,2,3")
	}
	return out
}

func TestDriverAnalyzeReindexAttached(t *testing.T) {
	withAndWithoutJIT(t, func(t *testing.T) {
		for name, before := range map[string][]string{
			"autocommit": nil,
			"txn":        {"BEGIN"},
			// every database already holds stats, some of them stale
			"restat": {"ANALYZE main", "ANALYZE aux", "ANALYZE aux2", "INSERT INTO m VALUES(9),(10)", "INSERT INTO aux.n VALUES(9),(10)", "INSERT INTO aux2.n VALUES(9)"},
		} {
			t.Run(name, func(t *testing.T) {
				for _, stmt := range analyzeAttachedStatements {
					want := analyzeAttachedRun(t, "sqlite3", stmt, before)
					got := analyzeAttachedRun(t, "sqlite", stmt, before)
					if !slices.Equal(got, want) {
						t.Errorf("%s:\n got %q\nwant %q", stmt, got, want)
					}
				}
			})
		}
	})
}

func TestDriverAnalyzeReindexSequences(t *testing.T) {
	stats := []string{
		"a SELECT tbl, idx, stat FROM main.sqlite_stat1 ORDER BY 1,2,3",
		"a SELECT tbl, idx, stat FROM temp.sqlite_stat1 ORDER BY 1,2,3",
		"a SELECT type, name, sql FROM sqlite_temp_master ORDER BY 1,2",
	}
	aux := "a SELECT tbl, idx, stat FROM aux.sqlite_stat1 ORDER BY 1,2,3"
	sameNames := []string{
		"a CREATE TABLE t(x)", "a CREATE INDEX i ON t(x)", "a INSERT INTO t VALUES(1),(2)",
		"a CREATE TEMP TABLE t(x)", "a CREATE INDEX temp.i ON t(x)", "a INSERT INTO temp.t VALUES(5),(5),(5)",
		"a CREATE TABLE u(x)", "a INSERT INTO u VALUES(1)", "a CREATE TEMP TABLE s(x)", "a CREATE INDEX temp.u ON s(x)",
		"a INSERT INTO s VALUES(1),(2),(3),(4)",
	}
	attach := []string{"a ATTACH '{d}/a.db' AS Aux", "a CREATE TABLE aux.n(v)", "a CREATE INDEX aux.ni ON n(v)", "a INSERT INTO aux.n VALUES(1),(2)"}
	scripts := map[string][]string{
		"no temp objects": {"a CREATE TABLE m(x)", "a ANALYZE temp", "a ANALYZE temp", "a REINDEX temp"},
		"temp catalog":    {"a ANALYZE sqlite_temp_master", "a ANALYZE temp.sqlite_master"},
		"same names": slices.Concat(sameNames, []string{"a ANALYZE t", "a ANALYZE i", "a ANALYZE u", "a ANALYZE main"}, stats,
			[]string{"a ANALYZE temp", "a ANALYZE T"}, stats,
			[]string{"a DROP INDEX temp.i"}, stats,
			[]string{"a DROP TABLE temp.t"}, stats,
			[]string{"a DROP TABLE T"}, stats),
		"rollback": slices.Concat(sameNames, attach, []string{"a BEGIN", "a ANALYZE temp", "a ANALYZE aux", "a ANALYZE t", "a ROLLBACK"}, stats, []string{aux},
			[]string{"a BEGIN", "a ANALYZE ni", "a COMMIT", aux, "a SAVEPOINT s", "a ANALYZE aux", "a REINDEX n", "a ROLLBACK TO s", "a RELEASE s", aux}),
		"spellings": slices.Concat(attach, []string{"a ANALYZE aux", "a ANALYZE NI", "a ANALYZE N", aux,
			"a ANALYZE AUX.nope", "a ANALYZE MAIN.nope", "a ANALYZE Temp.nope", `a ANALYZE "x y".n`, "a REINDEX [x y].n",
			"a ANALYZE select", "a REINDEX select", `a REINDEX "NI"`, "a DROP INDEX aux.ni", aux, "a DETACH aux",
			"a ANALYZE aux", "a ANALYZE n", "a ANALYZE aux.n", "a REINDEX n", "a REINDEX aux.n"}),
		"without rowid": {
			"a CREATE TABLE w(a PRIMARY KEY, b) WITHOUT ROWID", "a INSERT INTO w VALUES(1,1),(2,2)",
			"a ANALYZE", "a ANALYZE sqlite_autoindex_w_1", stats[0],
		},
		"main under another name": {"a CREATE TABLE m(x)", "a CREATE INDEX mi ON m(x)", "a INSERT INTO m VALUES(1)",
			"a ATTACH '{d}/main.db' AS self", "a ANALYZE self.m", stats[0], "a REINDEX self.mi", "a ANALYZE self", stats[0]},
		"locked": slices.Concat(attach, []string{
			"b ATTACH '{d}/a.db' AS aux", "b BEGIN", "b INSERT INTO aux.n VALUES(3)",
			"a ANALYZE aux", "a ANALYZE n", "a ANALYZE aux.ni", "b COMMIT", "a ANALYZE aux", aux,
		}),
	}
	both := slices.Concat(attach, []string{
		"a ATTACH '{d}/b.db' AS aux2", "a CREATE TABLE aux2.p(v)", "a INSERT INTO aux2.p VALUES(1),(2),(3)",
		"a CREATE TABLE m(x)", "a CREATE INDEX mi ON m(x)", "a INSERT INTO m VALUES(1)",
	})
	aux2 := "a SELECT tbl, idx, stat FROM aux2.sqlite_stat1 ORDER BY 1,2,3"
	all := []string{stats[0], aux, aux2}
	scripts["bare rollback"] = slices.Concat(both,
		[]string{"a BEGIN", "a ANALYZE", "a ROLLBACK"}, all,
		[]string{"a BEGIN IMMEDIATE", "a ANALYZE"}, all, []string{"a DETACH aux", "a COMMIT"}, all,
		[]string{"a INSERT INTO aux.n VALUES(9)", "a SAVEPOINT s", "a ANALYZE", "a ROLLBACK TO s"}, all,
		[]string{"a DETACH aux2", "a RELEASE s"}, all,
		[]string{"a SAVEPOINT musql_analyze", "a ANALYZE", "a ROLLBACK"}, all,
		[]string{"a BEGIN", "a INSERT INTO aux2.p VALUES(4)", "a SELECT * FROM aux.n", "a ANALYZE", "a COMMIT", "a SELECT last_insert_rowid(), changes(), total_changes()"}, all)
	other := []string{"b ATTACH '{d}/b.db' AS aux2"}
	scripts["bare locked by a writer"] = slices.Concat(both, other,
		[]string{"b BEGIN", "b INSERT INTO aux2.p VALUES(7)", "a ANALYZE"}, all,
		[]string{"a BEGIN", "a ANALYZE"}, all,
		[]string{"a INSERT INTO m VALUES(2)", "a COMMIT", "b COMMIT", "a ANALYZE"}, all)
	scripts["bare locked by a reader"] = slices.Concat(both, other,
		[]string{"b BEGIN", "b SELECT * FROM aux2.p", "a ANALYZE"}, all,
		[]string{"a BEGIN", "a ANALYZE", "a COMMIT", "b COMMIT", "a COMMIT"}, all)
	scripts["bare holds write locks"] = slices.Concat(both, other,
		[]string{"a BEGIN", "a ANALYZE", "b INSERT INTO aux2.p VALUES(7)", "a ROLLBACK", "b INSERT INTO aux2.p VALUES(8)", "a SELECT * FROM aux2.p"}, all)
	scripts["bare main under another name"] = slices.Concat(both, []string{"a ATTACH '{d}/main.db' AS self", "a ANALYZE", stats[0], aux,
		"a BEGIN", "a ANALYZE", "a ROLLBACK", stats[0], aux})
	scripts["bare one file twice"] = slices.Concat(both, []string{"a ATTACH '{d}/a.db' AS again", "a ANALYZE", stats[0], aux,
		"a DETACH again", "a ANALYZE", stats[0], aux})
	scripts["bare query only"] = slices.Concat(both, []string{"a PRAGMA query_only=1", "a ANALYZE", "a BEGIN", "a ANALYZE", "a COMMIT", "a PRAGMA query_only=0", stats[0], aux})
	scripts["bare memory and wal"] = slices.Concat(both, []string{"a ATTACH ':memory:' AS mem", "a CREATE TABLE mem.q(v)", "a INSERT INTO mem.q VALUES(1)",
		"a PRAGMA journal_mode=wal", "a ANALYZE", "a SELECT * FROM mem.sqlite_stat1"}, all)
	for name, steps := range reindexLockScripts() {
		scripts[name] = steps
	}
	withAndWithoutJIT(t, func(t *testing.T) {
		for name, steps := range scripts {
			t.Run(name, func(t *testing.T) {
				want := vacuumScript(t, "sqlite3", steps)
				got := vacuumScript(t, "sqlite", steps)
				for i := range want {
					if got[i] != want[i] {
						t.Errorf("step %d:\n got %s\nwant %s", i, got[i], want[i])
					}
				}
			})
		}
	})
}

// TestDriverEmptyStatements runs statements followed or preceded by empty ones,
// which C skips. The oracle's driver runs them through Exec only: its Query does
// not step a statement that has a tail.
func TestDriverEmptyStatements(t *testing.T) {
	run := func(driverName, stmt string, query bool) (out []string) {
		db, err := sql.Open(driverName, filepath.Join(t.TempDir(), "main.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		for _, q := range []string{
			"CREATE TABLE t(x,y,z)", "CREATE INDEX i ON t(x)", "CREATE VIEW v AS SELECT 1",
			"CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT 1; END", "INSERT INTO t VALUES(1,1,1)",
		} {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %s: %v", driverName, q, err)
			}
		}
		if query {
			rows, err := db.Query(stmt)
			if err == nil {
				for rows.Next() {
				}
				err = errors.Join(rows.Err(), rows.Close())
			}
			if err != nil {
				out = append(out, "error: "+err.Error())
			}
		} else if _, err := db.Exec(stmt); err != nil {
			out = append(out, "error: "+err.Error())
		}
		for _, q := range []string{
			"SELECT group_concat(sql, ';') FROM sqlite_master", "SELECT user_version FROM pragma_user_version",
			"SELECT group_concat(name) FROM pragma_database_list", "SELECT group_concat(x) FROM t",
		} {
			var got sql.NullString
			if err := db.QueryRow(q).Scan(&got); err != nil {
				got.String = err.Error()
			}
			out = append(out, got.String)
		}
		return out
	}
	withAndWithoutJIT(t, func(t *testing.T) {
		for _, stmt := range []string{
			"SELECT 1;;", "INSERT INTO t VALUES(1,2,3);;", "UPDATE t SET x=2;;", "DELETE FROM t;;",
			"CREATE TABLE q(a);;", "CREATE INDEX j ON t(x);;", "CREATE VIEW w AS SELECT 1;;",
			"DROP TABLE t;;", "DROP INDEX i; ;", "DROP VIEW v;;", "DROP TRIGGER tr;;", ";;DROP TABLE t",
			"ALTER TABLE t ADD c;;", "ALTER TABLE t RENAME TO u;;", "ALTER TABLE t RENAME x TO k;;", "ALTER TABLE t DROP COLUMN z;;",
			"VACUUM;;", "VACUUM; ;", "ANALYZE t;;", "REINDEX t;;", "PRAGMA user_version=3;;",
			"BEGIN;;", "SAVEPOINT s;;", "ATTACH ':memory:' AS z;;", ";;", ";", " ; ; ",
		} {
			want := run("sqlite3", stmt, false)
			for _, query := range []bool{false, true} {
				if got := run("sqlite", stmt, query); !slices.Equal(got, want) {
					t.Errorf("%q query=%t:\n got %q\nwant %q", stmt, query, got, want)
				}
			}
		}
	})
}

// reindexLockScripts has a second connection write, read or be written while
// REINDEX runs: it locks each database holding an index it rebuilds, and no
// other (#851).
func reindexLockScripts() map[string][]string {
	setup := []string{
		"a ATTACH '{d}/a.db' AS aux", "a ATTACH '{d}/b.db' AS aux2",
		"a CREATE TABLE m(x)", "a CREATE TABLE aux.n(v)", "a CREATE TABLE aux2.p(v)",
		"b ATTACH '{d}/a.db' AS aux", "b ATTACH '{d}/b.db' AS aux2",
	}
	auxIndex := []string{"a CREATE INDEX aux.ni ON n(v COLLATE nocase)", "a INSERT INTO aux.n VALUES('a'),('b')"}
	mainIndex := []string{"a CREATE INDEX mi ON m(x)", "a INSERT INTO m VALUES(1),(2)"}
	indexes := map[string][]string{
		"none": nil, "aux": auxIndex, "main": mainIndex, "both": slices.Concat(auxIndex, mainIndex),
		"temp":       {"a CREATE TEMP TABLE tt(a)", "a CREATE INDEX temp.tti ON tt(a)"},
		"expression": {"a CREATE INDEX aux2.pe ON p(v+1)"},
		"rowidless":  {"a CREATE TABLE aux.wr(a PRIMARY KEY) WITHOUT ROWID"},
	}
	scripts := map[string][]string{}
	for label, ix := range indexes {
		for _, stmt := range []string{"REINDEX", "REINDEX nocase", "REINDEX expressions"} {
			for _, table := range []string{"main.m", "aux.n", "aux2.p"} {
				write := "b INSERT INTO " + table + " VALUES(9)"
				name := "reindex " + stmt + " " + label + " " + table
				scripts[name+" writer"] = slices.Concat(setup, ix, []string{"b BEGIN", write,
					"a " + stmt, "a BEGIN", "a " + stmt, "a COMMIT", "b COMMIT", "a " + stmt, write})
				scripts[name+" reader"] = slices.Concat(setup, ix, []string{"b BEGIN", "b SELECT count(*) FROM " + table,
					"a " + stmt, "a BEGIN", "a " + stmt, "a COMMIT", "b COMMIT", "a COMMIT", "a " + stmt, write})
				scripts[name+" held"] = slices.Concat(setup, ix, []string{"a BEGIN", "a " + stmt, write,
					"b SELECT count(*) FROM " + table, "a ROLLBACK", write, "a SAVEPOINT s", "a " + stmt, "a RELEASE s", write})
			}
			scripts["reindex "+stmt+" "+label+" query only"] = slices.Concat(setup, ix, []string{"a PRAGMA query_only=1",
				"a " + stmt, "a BEGIN", "a " + stmt, "a COMMIT", "a PRAGMA query_only=0", "a " + stmt})
		}
	}
	for label, stmt := range map[string]string{"table": "REINDEX n", "index": "REINDEX ni", "qualified": "REINDEX aux.ni"} {
		for name, ix := range map[string][]string{"indexed": auxIndex, "bare table": nil} {
			scripts["reindex named "+label+" "+name] = slices.Concat(setup, ix, []string{"b BEGIN", "b INSERT INTO aux.n VALUES(9)",
				"a " + stmt, "a BEGIN", "a " + stmt, "a COMMIT", "b COMMIT", "b BEGIN", "b SELECT count(*) FROM aux.n",
				"a " + stmt, "b COMMIT", "a BEGIN", "a " + stmt, "b INSERT INTO aux.n VALUES(9)", "a COMMIT"})
		}
	}
	scripts["reindex main under another name"] = slices.Concat(setup, mainIndex, []string{"a ATTACH '{d}/main.db' AS self",
		"a REINDEX", "a REINDEX self.mi", "a REINDEX mi", "a BEGIN", "a REINDEX", "a COMMIT"})
	// one name, indexes in several databases
	named := slices.Concat(setup, []string{"a CREATE TABLE x1(a)", "a CREATE TABLE aux.x2(a)", "a CREATE TABLE aux2.x3(a)"})
	for label, ix := range map[string][]string{
		"index in main and aux":     {"a CREATE INDEX x ON x1(a)", "a CREATE INDEX aux.x ON x2(a)"},
		"index in aux and aux2":     {"a CREATE INDEX aux.x ON x2(a)", "a CREATE INDEX aux2.x ON x3(a)"},
		"table main, index aux":     {"a CREATE TABLE x(a)", "a CREATE INDEX xm ON x(a)", "a CREATE INDEX aux.x ON x2(a)"},
		"table aux, index main":     {"a CREATE TABLE aux.x(a)", "a CREATE INDEX aux.xa ON x(a)", "a CREATE INDEX x ON x1(a)"},
		"table aux, index aux2":     {"a CREATE TABLE aux.x(a)", "a CREATE INDEX aux.xa ON x(a)", "a CREATE INDEX aux2.x ON x3(a)"},
		"table aux2, index aux":     {"a CREATE TABLE aux2.x(a)", "a CREATE INDEX aux2.xa ON x(a)", "a CREATE INDEX aux.x ON x2(a)"},
		"table temp, index main":    {"a CREATE TEMP TABLE x(a)", "a CREATE INDEX temp.xt ON x(a)", "a CREATE INDEX x ON x1(a)"},
		"table temp, index aux":     {"a CREATE TEMP TABLE x(a)", "a CREATE INDEX temp.xt ON x(a)", "a CREATE INDEX aux.x ON x2(a)"},
		"table main, index temp":    {"a CREATE TABLE x(a)", "a CREATE INDEX xm ON x(a)", "a CREATE TEMP TABLE tt(a)", "a CREATE INDEX temp.x ON tt(a)"},
		"bare table, index aux":     {"a CREATE TABLE x(a)", "a CREATE INDEX aux.x ON x2(a)"},
		"view main, index aux":      {"a CREATE VIEW x AS SELECT 1", "a CREATE INDEX aux.x ON x2(a)"},
		"tables in main and aux":    {"a CREATE TABLE x(a)", "a CREATE INDEX xm ON x(a)", "a CREATE TABLE aux.x(a)", "a CREATE INDEX aux.xa ON x(a)"},
		"collation name two places": {"a CREATE INDEX rtrim ON x1(a)", "a CREATE INDEX aux.rtrim ON x2(a COLLATE rtrim)"},
	} {
		name := "x"
		if label == "collation name two places" {
			name = "rtrim"
		}
		for _, table := range []string{"main.x1", "aux.x2", "aux2.x3"} {
			write := "b INSERT INTO " + table + " VALUES(9)"
			scripts["reindex name "+label+" "+table] = slices.Concat(named, ix, []string{"b BEGIN", write,
				"a REINDEX " + name, "a BEGIN", "a REINDEX " + name, "a COMMIT", "b COMMIT",
				"b BEGIN", "b SELECT count(*) FROM " + table, "a REINDEX " + name, "b COMMIT",
				"a BEGIN", "a REINDEX " + name, write, "a ROLLBACK", write,
				"a PRAGMA query_only=1", "a REINDEX " + name})
		}
	}
	scripts["reindex one file twice"] = slices.Concat(setup, auxIndex, []string{"a ATTACH '{d}/a.db' AS again", "a REINDEX", "a REINDEX again.ni"})
	scripts["reindex wal and memory"] = slices.Concat(setup, auxIndex, mainIndex, []string{"a ATTACH ':memory:' AS mem",
		"a CREATE TABLE mem.q(v UNIQUE)", "a PRAGMA journal_mode=wal", "b BEGIN", "b SELECT count(*) FROM aux.n", "a REINDEX",
		"a BEGIN", "a REINDEX", "a COMMIT", "b COMMIT", "b BEGIN", "b INSERT INTO aux.n VALUES(9)", "a REINDEX", "b COMMIT", "a REINDEX"})
	return scripts
}
