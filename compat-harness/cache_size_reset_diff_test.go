package compat

import "testing"

// A cache_size of 0 goes back to the default when its schema is read again.
func TestCacheSizeAfterSchemaResets(t *testing.T) {
	const (
		size  = "PRAGMA cache_size"
		tsize = "PRAGMA temp.cache_size"
		rows  = "CREATE TABLE m(x); INSERT INTO m VALUES(1); "
		temp  = "CREATE TEMP TABLE tt(a); "
		aux   = "ATTACH 'DIR/aux.db' AS aux; CREATE TABLE aux.n(x); "
		zero  = "PRAGMA cache_size=0; "
		fail  = "ALTER TABLE m ADD COLUMN b CHECK(b>0) DEFAULT 0; "
		stale = "CREATE TABLE m(x); " + temp + "PRAGMA main.schema_version=9; "
		other = "CREATE TABLE m(x); " + temp + "B: CREATE TABLE q(a); "
	)
	cases := []string{
		// ADD COLUMN reloads the schema before it checks the rows.
		rows + temp + fail + tsize + "; " + size,
		rows + zero + fail + size,
		rows + temp + zero + "ALTER TABLE m ADD COLUMN b CHECK(b>0) DEFAULT 1; " + tsize + "; " + size,
		"CREATE TABLE m(x INT) STRICT; INSERT INTO m VALUES(1); " + temp + zero + "ALTER TABLE m ADD COLUMN b INT DEFAULT 'abc'; " + tsize + "; " + size,
		rows + temp + zero + "ALTER TABLE m ADD COLUMN b AS (NULL) NOT NULL; " + tsize + "; " + size,
		rows + temp + zero + "ALTER TABLE m ADD COLUMN b DEFAULT (random()); " + tsize + "; " + size,
		rows + temp + zero + "ALTER TABLE m ADD COLUMN b NOT NULL; " + tsize + "; " + size,
		rows + temp + zero + "ALTER TABLE m ADD COLUMN x; " + tsize + "; " + size,
		rows + temp + "PRAGMA temp.cache_size=55; " + fail + tsize,
		rows + fail + tsize + "; " + temp + tsize,
		rows + fail + "PRAGMA temp.user_version; " + tsize,
		rows + fail + "SELECT * FROM m; PRAGMA temp.user_version; " + tsize,
		rows + temp + fail + "PRAGMA temp.cache_size=0; SELECT * FROM m; " + tsize,
		rows + temp + zero + "BEGIN; " + fail + tsize + "; " + size + "; COMMIT; " + tsize + "; " + size,
		"CREATE TABLE m(x); " + temp + "INSERT INTO tt VALUES(1); " + zero + "ALTER TABLE tt ADD COLUMN b CHECK(b>0) DEFAULT 0; " + tsize + "; " + size,
		aux + "INSERT INTO aux.n VALUES(1); " + temp + zero + "PRAGMA aux.cache_size=0; ALTER TABLE aux.n ADD COLUMN b CHECK(b>0) DEFAULT 0; " + size + "; " + tsize + "; PRAGMA aux.cache_size",
		aux + "INSERT INTO aux.n VALUES(1); " + temp + zero + "PRAGMA aux.cache_size=0; BEGIN; ALTER TABLE aux.n ADD COLUMN b CHECK(b>0) DEFAULT 0; " + size + "; " + tsize + "; PRAGMA aux.cache_size; COMMIT",

		// Every ALTER reloads the database it altered, and temp.
		"CREATE TABLE m(x); " + zero + "ALTER TABLE m RENAME TO m2; " + size,
		"CREATE TABLE m(x); " + zero + "ALTER TABLE m RENAME x TO y; " + size,
		"CREATE TABLE m(x, y); " + zero + "ALTER TABLE m DROP COLUMN y; " + size,
		"CREATE TABLE m(x); " + temp + zero + "ALTER TABLE tt RENAME TO t3; " + size,
		aux + zero + "PRAGMA aux.cache_size=0; ALTER TABLE aux.n RENAME TO n2; " + size + "; PRAGMA aux.cache_size",
		aux + zero + "PRAGMA aux.cache_size=0; ALTER TABLE aux.n ADD COLUMN b; " + size + "; PRAGMA aux.cache_size",

		// A statement that verifies main's stale schema cookie.
		stale + "SELECT * FROM m; " + tsize,
		stale + tsize + "; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + temp + "PRAGMA schema_version; PRAGMA schema_version=1; SELECT * FROM m; " + tsize,
		"CREATE TABLE m(x); PRAGMA schema_version=9; SELECT * FROM m; " + tsize + "; CREATE TEMP TABLE y(a); " + tsize,
		stale + "SELECT 1; " + tsize,
		stale + "SELECT * FROM tt; " + tsize,
		stale + "INSERT INTO m VALUES(1); " + tsize,
		stale + "UPDATE m SET x=1; " + tsize,
		stale + "DELETE FROM m; " + tsize,
		stale + "REPLACE INTO m VALUES(1); " + tsize,
		stale + "CREATE TABLE q(a); " + tsize,
		stale + "CREATE TABLE IF NOT EXISTS m(x); " + tsize,
		stale + "CREATE TEMP TABLE t2(a); " + tsize,
		stale + "SELECT * FROM sqlite_master; " + tsize,
		stale + "SELECT count(*) FROM m; " + tsize,
		stale + "SELECT * FROM m WHERE 0; " + tsize,
		stale + "SELECT * FROM main.m; " + tsize,
		stale + "SELECT * FROM m, tt; " + tsize,
		stale + "PRAGMA cache_size; PRAGMA schema_version; PRAGMA user_version; PRAGMA application_id; PRAGMA data_version; " + tsize + "; SELECT * FROM m; " + tsize,
		stale + "BEGIN; SAVEPOINT s; RELEASE s; COMMIT; BEGIN IMMEDIATE; COMMIT; " + tsize + "; SELECT * FROM m; " + tsize,
		stale + "SELECT (SELECT 1); VALUES(2); SELECT 1 WHERE EXISTS(SELECT 1); " + tsize + "; SELECT * FROM m; " + tsize,
		stale + "PRAGMA foreign_keys; PRAGMA journal_mode; " + tsize + "; INSERT INTO m VALUES(1); " + tsize,
		stale + "ATTACH 'DIR/aux.db' AS aux; " + tsize + "; SELECT * FROM m; " + tsize,
		stale + "SELECT * FROM m; PRAGMA temp.cache_size=0; PRAGMA schema_version=10; SELECT * FROM m; " + tsize,
		stale + "SELECT * FROM m; PRAGMA temp.cache_size=0; SELECT * FROM m; " + tsize,
		stale + "VACUUM; PRAGMA temp.cache_size=0; SELECT * FROM m; " + tsize,
		stale + "PRAGMA writable_schema=RESET; PRAGMA temp.cache_size=0; SELECT * FROM m; " + tsize,
		"CREATE TABLE m(x); CREATE TEMP TABLE m(y); PRAGMA schema_version=9; SELECT * FROM m; " + tsize,
		"CREATE TABLE m(x); CREATE TEMP TABLE m(y); PRAGMA schema_version=9; SELECT * FROM main.m; " + tsize,
		"CREATE TABLE m(x); CREATE VIEW v AS SELECT 1; " + temp + "PRAGMA schema_version=9; SELECT * FROM v; " + tsize,
		"CREATE TABLE m(x); " + temp + "BEGIN; PRAGMA schema_version=9; SELECT * FROM m; " + tsize + "; COMMIT; " + tsize,
		"CREATE TABLE m(x); " + temp + "BEGIN; PRAGMA schema_version=9; COMMIT; " + tsize + "; SELECT * FROM m; " + tsize,
		"CREATE TABLE m(x); " + temp + "BEGIN; PRAGMA schema_version=9; ROLLBACK; PRAGMA temp.cache_size=0; SELECT * FROM m; " + tsize,
		other + "SELECT * FROM m; " + tsize,
		other + tsize,
		"CREATE TABLE m(x); " + zero + "B: CREATE TABLE q(a); SELECT * FROM m; " + size,
		other + "SELECT 1; " + size + "; " + tsize + "; SELECT * FROM m; " + tsize,
		other + "SELECT * FROM q; " + tsize,
		other + "BEGIN; SELECT * FROM m; " + tsize + "; COMMIT",
		"CREATE TABLE m(x); " + zero + "CREATE TABLE q(a); SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "BEGIN; CREATE TABLE q(a); COMMIT; SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "INSERT INTO m VALUES(1); SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "CREATE INDEX i ON m(x); DROP INDEX i; SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "DROP TABLE m; CREATE TABLE m(y); SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "BEGIN; PRAGMA schema_version=9; ROLLBACK; " + size,
		"CREATE TABLE m(x); " + zero + "BEGIN; PRAGMA schema_version=9; ROLLBACK; SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + temp + zero + "BEGIN; PRAGMA schema_version=9; ROLLBACK; " + tsize,
		"CREATE TABLE m(x); " + zero + "PRAGMA user_version=5; SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; PRAGMA schema_version; SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA main.schema_version=9; SELECT * FROM m; SELECT * FROM m; " + size + "; PRAGMA cache_size=0; SELECT * FROM m; " + size,
		"ATTACH 'DIR/aux.db' AS aux; CREATE TABLE aux.n(x); CREATE TABLE m(x); " + zero + "PRAGMA aux.schema_version=9; SELECT * FROM aux.n; " + size + "; SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; SELECT max(x) FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; SELECT * FROM m LIMIT 0; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; SELECT * FROM m WHERE x IN (1,2); " + size,
		"CREATE TABLE m(x); CREATE TABLE m2(y); " + zero + "PRAGMA schema_version=9; SELECT * FROM m LEFT JOIN m2 ON 0; " + size,
		"CREATE TABLE m(x) WITHOUT ROWID; " + zero + "PRAGMA schema_version=9; SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; CREATE VIEW v AS SELECT 1; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; CREATE UNIQUE INDEX IF NOT EXISTS i ON m(x); " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; CREATE INDEX main.i ON m(x); " + size,
		"CREATE TABLE m(x); " + temp + zero + "PRAGMA schema_version=9; CREATE INDEX i ON tt(a); " + size + "; SELECT * FROM m; " + size,

		// A statement that fails to prepare checks the cookies only for an
		// error a stale schema may explain.
		"CREATE TABLE m(x); " + temp + "PRAGMA schema_version=9; SELECT * FROM nosuch; " + tsize,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; SELECT nosuch FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; SELECT count(*) FROM m GROUP BY nosuch; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; UPDATE m SET nosuch=1; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; INSERT INTO m(nosuch) VALUES(1); " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; DROP INDEX nosuch; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; ALTER TABLE nosuch RENAME TO z; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; CREATE TABLE m(y); " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; CREATE VIEW m AS SELECT 1; " + size,
		"CREATE TABLE m(x); " + temp + zero + "PRAGMA schema_version=9; CREATE TEMP TABLE tt(a); " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; INSERT INTO m VALUES(1,2); " + size + "; SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; SELECT nosuchfn(x) FROM m; " + size + "; SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA schema_version=9; SELECT * FROM m WHERE; " + size + "; SELECT * FROM m; " + size,

		// Another connection's schema change.
		"CREATE TABLE m(x); " + zero + "B: INSERT INTO m VALUES(1); SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "B: CREATE TABLE q(a); B: DROP TABLE q; SELECT * FROM m; " + size,
		"CREATE TABLE m(x); " + zero + "B: CREATE TABLE q(a); SELECT * FROM q; " + size,
		"CREATE TABLE m(x); " + zero + "B: PRAGMA cache_size=0; B: CREATE TABLE q(a); SELECT * FROM m; " + size + "; B: SELECT * FROM m; B: " + size,
		"CREATE TABLE m(x); " + temp + "B: PRAGMA schema_version=20; SELECT * FROM m; " + tsize,
		"CREATE TABLE m(x); " + temp + "B: VACUUM; SELECT * FROM m; " + tsize,
		"CREATE TABLE m(x); " + temp + "B: INSERT INTO m VALUES(1); SELECT * FROM m; " + tsize,

		// RESET resets while it is prepared.
		"CREATE TABLE m(x); " + temp + "EXPLAIN PRAGMA writable_schema=RESET; " + tsize,
		"CREATE TABLE m(x); " + zero + "EXPLAIN PRAGMA writable_schema=RESET; " + size,
		"CREATE TABLE m(x); " + temp + "EXPLAIN QUERY PLAN PRAGMA writable_schema=RESET; " + tsize,
		"CREATE TABLE m(x); " + temp + "EXPLAIN PRAGMA main.writable_schema=reset; " + tsize,
		"CREATE TABLE m(x); " + temp + "PRAGMA writable_schema=ON; EXPLAIN PRAGMA writable_schema=RESET; PRAGMA writable_schema; " + tsize,
		"CREATE TABLE m(x); " + temp + "EXPLAIN PRAGMA writable_schema=ON; PRAGMA writable_schema; " + tsize,
		"CREATE TABLE m(x); " + temp + "PRAGMA writable_schema=ON; EXPLAIN PRAGMA writable_schema=OFF; PRAGMA writable_schema",
		"CREATE TABLE m(x); " + temp + "EXPLAIN PRAGMA writable_schema; " + tsize,

		// VACUUM, and the other resets of every schema, reach main too.
		"CREATE TABLE m(x); " + zero + "VACUUM; " + size,
		"CREATE TABLE m(x); PRAGMA cache_size=100; VACUUM; " + size,
		"CREATE TABLE m(x); " + zero + "VACUUM temp; " + size,
		"CREATE TABLE m(x); " + zero + "VACUUM main; " + size,
		"CREATE TABLE m(x); " + zero + "BEGIN; VACUUM; COMMIT; " + size,
		"CREATE TABLE m(x); " + zero + "VACUUM INTO 'DIR/c.db'; " + size,
		"ATTACH 'DIR/aux.db' AS aux; PRAGMA aux.cache_size=0; VACUUM; PRAGMA aux.cache_size",
		"ATTACH 'DIR/aux.db' AS aux; " + zero + "PRAGMA aux.cache_size=0; VACUUM aux; " + size + "; PRAGMA aux.cache_size",
		"CREATE TABLE m(x); " + zero + "VACUUM; SELECT 1; PRAGMA cache_spill; " + size,
		"CREATE TABLE m(x); " + zero + "VACUUM; SELECT * FROM pragma_cache_size; " + size,
		"CREATE TABLE m(x); " + zero + "VACUUM; PRAGMA cache_size=0; " + size,
		"CREATE TABLE m(x); " + zero + "VACUUM; PRAGMA user_version; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA writable_schema=RESET; " + size,
		"CREATE TABLE m(x); " + zero + "BEGIN; CREATE TABLE q(a); ROLLBACK; " + size,
		"CREATE TABLE m(x); " + zero + "SAVEPOINT s; CREATE TABLE q(a); ROLLBACK TO s; RELEASE s; " + size,
		"CREATE TABLE m(x); " + zero + "BEGIN; INSERT INTO m VALUES(1); ROLLBACK; " + size,
		"CREATE TABLE m(x); " + zero + "CREATE TABLE q(a); " + size,
		"CREATE TABLE m(x); " + zero + temp + "PRAGMA temp_store=2; " + size,
		"CREATE TABLE m(x); " + zero + "PRAGMA temp_store=2; " + size,
		"CREATE TABLE m(x); " + zero + "ATTACH 'DIR/no/such.db' AS z; " + size,
	}
	diffStatements(t, cases)
}
