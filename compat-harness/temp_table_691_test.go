package compat

import (
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/samyfodil/musql/driver"
)

// TestTempTableFastPaths691 runs a TEMP table through the paths a main table
// takes (#691) -- a CREATE TABLE AS and an INSERT into an empty table that
// build segments directly, the columnar reads over the temp file, appends to
// its delta, a delta big enough to compact, a rewrite of main underneath, and
// a table dropped and made again under the same name -- and compares every
// answer with C SQLite on an in-memory database, as the shell opens one. The
// oracle build has no generate_series, so C reads the same values from a
// recursive CTE.
func TestTempTableFastPaths691(t *testing.T) {
	const n = 200_000
	mu, err := sql.Open(driver.DriverName, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer mu.Close()
	c, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// TEMP belongs to the connection: one each, so every statement sees it.
	mu.SetMaxOpenConns(1)
	c.SetMaxOpenConns(1)

	// A statement's "%[1]s" is the WITH clause C needs and "%[2]s" the series.
	run := func(db *sql.DB, q string, oracle bool) ([][]any, error) {
		with, src := "", fmt.Sprintf("generate_series(1, %d)", n)
		if oracle {
			with, src = seriesOracleCTE(1, n, 1)+" ", "s"
		}
		if strings.Contains(q, "%[") {
			q = fmt.Sprintf(q, with, src)
		}
		if strings.HasPrefix(q, "SELECT") {
			return queryRows634(db, q)
		}
		_, err := db.Exec(q)
		return nil, err
	}
	step := func(q string) {
		t.Helper()
		got, gerr := run(mu, q, false)
		want, werr := run(c, q, true)
		// Every statement here succeeds on C; two errors would hide the rest.
		if gerr != nil || werr != nil {
			t.Fatalf("%q: musql err %v, C err %v", q, gerr, werr)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q: musql %d rows, C %d rows; first difference %s", q, len(got), len(want), firstDiff634(got, want))
		}
	}
	check := func(tbl string) {
		t.Helper()
		for _, q := range []string{
			"SELECT count(*), sum(value), min(value), max(value) FROM " + tbl,
			"SELECT count(DISTINCT value) FROM " + tbl,
			"SELECT count(value), sum(value) FROM (SELECT DISTINCT value FROM " + tbl + ")",
			"SELECT count(value), sum(value) FROM (SELECT value FROM " + tbl + " GROUP BY value)",
			"SELECT g, count(*), sum(value), min(value), max(value) FROM " + tbl + " GROUP BY g ORDER BY g",
			"SELECT value, count(*) FROM " + tbl + " GROUP BY value ORDER BY value LIMIT 5 OFFSET 1000",
			"SELECT count(*), sum(value) FROM " + tbl + " WHERE value < 1000 OR g = 5",
			"SELECT * FROM " + tbl + " WHERE rowid IN (1, 2, 777, 150000, 250000) ORDER BY rowid",
		} {
			step(q)
		}
	}

	// Scrambled, as "ORDER BY random()" would leave it, but the same on both.
	step("CREATE TEMP TABLE t AS %[1]sSELECT value * 7919 %% 200003 AS value, value %% 97 AS g FROM %[2]s")
	check("t")
	check("temp.t")

	step("INSERT INTO t VALUES (5, 5), (-1, 3), (NULL, 4)")
	step("UPDATE t SET value = value + 1 WHERE g = 3")
	step("DELETE FROM t WHERE g = 4")
	check("t")

	// Twice the table's rows: past the temp delta's compaction threshold.
	step("INSERT INTO t %[1]sSELECT value %% 1000, value %% 13 FROM %[2]s")
	step("INSERT INTO t %[1]sSELECT value * 3, value %% 13 FROM %[2]s")
	check("t")

	// A rewrite of main, with the temp table's rows in the temp file.
	step("CREATE TABLE m(x)")
	step("INSERT INTO t VALUES (424242, 1)")
	step("DROP TABLE m")
	check("t")

	step("ALTER TABLE t ADD COLUMN h DEFAULT 7")
	step("SELECT count(*), sum(h), sum(value) FROM t")
	check("t")

	// An INSERT into an empty temp table, and an index on it.
	step("CREATE TEMP TABLE u(value INT, g)")
	step("INSERT INTO u %[1]sSELECT value * 31 %% 50021, value %% 7 FROM %[2]s")
	check("u")
	step("CREATE INDEX temp.ug ON u(g)")
	step("SELECT count(*), sum(value) FROM u WHERE g = 5")
	check("u")

	// Dropped and made again under its name, the old rows still in the file
	// until the commit.
	step("BEGIN")
	step("DROP TABLE t")
	step("CREATE TEMP TABLE t(value, g)")
	step("INSERT INTO t VALUES (1, 1), (2, 2), (2, 3)")
	check("t")
	step("COMMIT")
	check("t")
	step("DROP TABLE t")
	step("CREATE TEMP TABLE t(value, g)")
	check("t")
}
