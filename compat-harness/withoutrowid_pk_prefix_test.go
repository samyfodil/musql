package compat

import "testing"

// wrPKPrefixSetup is WITHOUT ROWID tables with a composite PRIMARY KEY, read
// by a prefix of it: one with a DESC column, one whose first column is TEXT,
// one NOCASE, a partition whose sum() overflows in the key's order and not in
// the order its rows were written, and a rowid table with an index on the
// column and one covering the read.
var wrPKPrefixSetup = []string{
	`CREATE TABLE wp(p INT, k INT, a INT, PRIMARY KEY (p, k DESC)) WITHOUT ROWID`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 3000) INSERT INTO wp(k,a,p) SELECT (value*7919)%3001, value, value%200 FROM g`,
	`INSERT INTO wp VALUES (300, 3, -5), (300, 2, 1), (300, 1, 9223372036854775807), (301, 1, -5), (301, 2, 1), (301, 3, 9223372036854775807)`,
	`CREATE TABLE wq(g TEXT, p INT, k INT, a INT, PRIMARY KEY (g, p DESC, k)) WITHOUT ROWID`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 3000) INSERT INTO wq SELECT char(97 + value%4), value%150, (value*7919)%3001, value FROM g`,
	`CREATE TABLE wn(name TEXT COLLATE NOCASE, k INT, a INT, PRIMARY KEY (name, k)) WITHOUT ROWID`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 2000) INSERT INTO wn SELECT CASE value%2 WHEN 0 THEN 'N' ELSE 'n' END || printf('%03d', value%125), (value*7919)%2003, value FROM g`,
	`CREATE TABLE rp(p INT, k INT, a INT)`,
	`CREATE INDEX rpp ON rp(p)`,
	`CREATE INDEX rpc ON rp(p, k DESC, a)`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 3000) INSERT INTO rp(k,a,p) SELECT (value*7919)%3001, value, value%200 FROM g`,
	`CREATE TABLE sm(k INT PRIMARY KEY, v TEXT) WITHOUT ROWID`,
	`INSERT INTO sm VALUES (5,'e'),(3,'c'),(9,'i'),(1,'a'),(7,'g'),(300,'x')`,
}

// wrPKPrefixWrites changes them: rows before, within and after a partition,
// rows deleted, and rows moved into one.
var wrPKPrefixWrites = []string{
	`INSERT INTO wp VALUES (7, 9000, 1), (7, -9000, 2), (7, 3500, 3), (250, 1, 4), (0, 4000, 5)`,
	`DELETE FROM wp WHERE p = 9 AND k > 1500`,
	`UPDATE wp SET a = -a WHERE p = 11`,
	`UPDATE wp SET p = 7 WHERE p = 13 AND k < 600`,
	`DELETE FROM wp WHERE p = 301 AND k = 2`,
	`INSERT INTO wq VALUES ('b', 7, -1, 1), ('b', 7, 9999, 2), ('zz', 1, 1, 3), ('B', 7, 5, 4)`,
	`DELETE FROM wq WHERE g = 'c' AND p = 8 AND k < 1500`,
	`INSERT INTO wn VALUES ('N007', -1, 1), ('n007', 99999, 2), ('zzz', 1, 3)`,
	`DELETE FROM wn WHERE name = 'n008' AND k < 1000`,
	`INSERT INTO rp VALUES (7, 9000, 1), (7, -9000, 2), (250, 1, 4)`,
	`DELETE FROM rp WHERE p = 9 AND k > 1500`,
	`INSERT INTO sm VALUES (11, 'k'), (250, 'w')`,
}

var wrPKPrefixQueries = []string{
	// An equality on the key's first column: its rows, in the key's order.
	`SELECT * FROM wp WHERE p = 7`,
	`SELECT k, a FROM wp WHERE p = 9`,
	`SELECT k, a FROM wp WHERE p = 11 LIMIT 4`,
	`SELECT * FROM wp WHERE p = 250`,
	`SELECT * FROM wp WHERE p = 999`,
	`SELECT k FROM wp WHERE p = '7'`,
	`SELECT k FROM wp WHERE p = 7.0`,
	`SELECT k FROM wp WHERE p = 7.5`,
	`SELECT k FROM wp WHERE p = 'x'`,
	`SELECT k FROM wp WHERE p IS 7 AND a > 1500`,
	`SELECT k FROM wp WHERE 7 = p AND k % 2 = 0`,
	`SELECT k FROM wp WHERE p = 7 LIMIT 3 OFFSET 2`,
	// ORDER BY with the key and against it.
	`SELECT k FROM wp WHERE p = 7 ORDER BY k DESC`,
	`SELECT k FROM wp WHERE p = 7 ORDER BY k`,
	`SELECT p, k FROM wp WHERE p = 7 ORDER BY p DESC, k LIMIT 5`,
	`SELECT p, k FROM wp WHERE p = 7 ORDER BY p, k DESC LIMIT 5`,
	`SELECT k, a FROM wp WHERE p = 7 ORDER BY a LIMIT 5`,
	// More of the key.
	`SELECT a FROM wp WHERE p = 7 AND k = 9000`,
	`SELECT a FROM wp WHERE p = 7 AND k = -9000`,
	`SELECT a FROM wp WHERE k = 14 AND p = 7`,
	`SELECT k FROM wp WHERE p = 7 AND k < 1000`,
	`SELECT k FROM wp WHERE p = 7 AND k >= 1000 AND a % 2 = 1`,
	`SELECT k FROM wp WHERE p = 7 AND k IN (9000, 14, -9000, 3500)`,
	`SELECT k FROM wp WHERE p = 7 AND p = 8`,
	`SELECT k FROM wp WHERE p = 7 AND p > 3 AND k > 2500`,
	// A range on the key's first column.
	`SELECT p, k FROM wp WHERE p > 197 AND p < 250`,
	`SELECT p, k FROM wp WHERE p >= 198 AND p < 200 AND a % 2 = 0`,
	`SELECT p, k FROM wp WHERE p < 1`,
	`SELECT p, k FROM wp WHERE p <= 0 ORDER BY p DESC, k`,
	`SELECT p, k FROM wp WHERE p BETWEEN 3 AND 4 AND k > 2000`,
	`SELECT p, k FROM wp WHERE p > 249`,
	`SELECT p, k FROM wp WHERE p > 6.5 AND p < 7.5 AND k < 500`,
	`SELECT p, k FROM wp WHERE p > 300.5`,
	`SELECT p, k FROM wp WHERE p IN (7, 250, 9) AND k < 400`,
	// Aggregates over the rows a seek lists.
	`SELECT sum(a), sum(k), count(*) FROM (SELECT * FROM wp WHERE p = 7)`,
	`SELECT sum(a), count(*), min(k), max(k) FROM wp WHERE p = 7`,
	`SELECT sum(a) FROM wp WHERE p = 9`,
	`SELECT sum(a), count(a) FROM wp WHERE p = 11`,
	`SELECT count(*), sum(a) FROM wp WHERE p = 250`,
	`SELECT count(*), sum(a), min(a), total(a) FROM wp WHERE p = 999`,
	`SELECT total(a), count(*) FROM wp WHERE p = 12 AND k > 1000`,
	`SELECT sum(a), count(*) FROM wp WHERE p = 7 AND k = -9000`,
	`SELECT sum(a), count(*) FROM wp WHERE p = 7 AND k >= 1000`,
	`SELECT sum(k), count(*) FROM wp WHERE p BETWEEN 3 AND 4`,
	`SELECT sum(k), count(*) FROM wp WHERE p > 198`,
	`SELECT sum(a + k), max(a - k) FROM wp WHERE p = 7 AND a % 2 = 0`,
	`SELECT count(DISTINCT a % 5), sum(DISTINCT k % 7) FROM wp WHERE p = 7`,
	`SELECT group_concat(k) FROM wp WHERE p = 7`,
	`SELECT count(*), a, k FROM wp WHERE p = 7`,
	`SELECT max(a), k FROM wp WHERE p = 7`,
	`SELECT sum(a) FROM wp WHERE p = 300`,
	`SELECT total(a) > 9e18, count(*), min(a) FROM wp WHERE p = 301`,
	`SELECT sum(a) FROM wp WHERE p = 7 AND k > 1000`,
	`SELECT count(*) FROM wp WHERE p = 7`,
	`SELECT max(k) FROM wp WHERE p = 7`,
	`SELECT sum(a) FROM wp WHERE p > 198 AND p < 250`,
	`SELECT total(a) FROM wp WHERE p = 7 AND a > 100`,
	`SELECT sum(a) FROM wp WHERE p IN (300, 250)`,
	// A key of three columns, the first TEXT, the second DESC.
	`SELECT * FROM wq WHERE g = 'b' AND p = 7`,
	`SELECT sum(a), count(*) FROM wq WHERE g = 'b' AND p = 7`,
	`SELECT k FROM wq WHERE g = 'b' AND p = 7 AND k > 1500`,
	`SELECT a FROM wq WHERE g = 'b' AND p = 7 AND k = 9999`,
	`SELECT p, k FROM wq WHERE g = 'c' AND p > 147`,
	`SELECT sum(k), count(*) FROM wq WHERE g = 'c' AND p >= 148`,
	`SELECT p, k FROM wq WHERE g = 'c' AND p < 2 ORDER BY p, k DESC`,
	`SELECT p, k FROM wq WHERE g = 'c' AND p = 8`,
	`SELECT * FROM wq WHERE g = 'zz'`,
	`SELECT count(*), sum(a) FROM wq WHERE g = 'zz'`,
	`SELECT p, k FROM wq WHERE p = 8 AND k < 300`,
	`SELECT k FROM wq WHERE g = 'B' AND p = 7`,
	`SELECT k FROM wq WHERE g = 'b' COLLATE NOCASE AND p = 7 AND k < 400`,
	`SELECT g, p, k FROM wq WHERE g > 'c' AND p = 149 AND k < 1000`,
	`SELECT g, count(*), sum(a) FROM wq WHERE g >= 'd' AND p = 3`,
	// A NOCASE key.
	`SELECT * FROM wn WHERE name = 'n007'`,
	`SELECT * FROM wn WHERE name = 'N007' AND k > 1000`,
	`SELECT sum(a), count(*) FROM wn WHERE name = 'n007'`,
	`SELECT k FROM wn WHERE name = 'n007' COLLATE BINARY`,
	`SELECT sum(a), count(*) FROM wn WHERE name = 'n007' COLLATE BINARY`,
	`SELECT name, k FROM wn WHERE name = 'n008'`,
	`SELECT name, k FROM wn WHERE name = 'ZZZ'`,
	`SELECT name, k FROM wn WHERE name = 'n007' AND k = 99999`,
	`SELECT name, k FROM wn WHERE name > 'n123' AND k < 300`,
	// Seeks a row of another table sets.
	`SELECT sm.k, (SELECT sum(a) FROM wp WHERE wp.p = sm.k) FROM sm`,
	`SELECT sm.k, (SELECT count(*) FROM wp WHERE wp.p = sm.k AND wp.k > 2000) FROM sm`,
	`SELECT sm.k, (SELECT group_concat(k) FROM wp WHERE wp.p = sm.k AND wp.k > 2500) FROM sm`,
	`SELECT sm.k, wp.k FROM sm JOIN wp ON wp.p = sm.k WHERE wp.a % 3 = 0`,
	`SELECT sm.k, wp.k, wp.a FROM sm LEFT JOIN wp ON wp.p = sm.k AND wp.k = 14`,
	`SELECT k FROM sm WHERE EXISTS (SELECT 1 FROM wp WHERE wp.p = sm.k AND wp.k < 30)`,
	`SELECT a.k, b.k FROM wp a JOIN wp b ON b.p = a.p AND b.k = a.k WHERE a.p = 7 AND a.k > 2000`,
	// A rowid table with an index on the column and one that covers the read.
	`SELECT * FROM rp WHERE p = 7`,
	`SELECT k, a FROM rp WHERE p = 9`,
	`SELECT k FROM rp WHERE p = 7 ORDER BY k`,
	`SELECT k FROM rp WHERE p = 7 ORDER BY k DESC`,
	`SELECT sum(a), sum(k), count(*) FROM (SELECT * FROM rp WHERE p = 7)`,
	`SELECT sum(a), count(*) FROM rp WHERE p = 250`,
	`SELECT p, k FROM rp WHERE p > 197 AND k > 2000`,
	`SELECT sum(a) FROM rp WHERE p = 7 AND k > 1000`,
}

// TestWithoutRowidPKPrefix: #535's reads of a WITHOUT ROWID table by a prefix
// of its PRIMARY KEY, which musql answers from the run of the key's order the
// prefix names, rows and aggregates both, answer as C does, before and after
// writes over the rows first stored.
func TestWithoutRowidPKPrefix(t *testing.T) {
	var stmts []string
	stmts = append(stmts, wrPKPrefixSetup...)
	stmts = append(stmts, wrPKPrefixQueries...)
	stmts = append(stmts, wrPKPrefixQueries...)
	stmts = append(stmts, wrPKPrefixWrites...)
	stmts = append(stmts, wrPKPrefixQueries...)
	differ(t, "withoutrowid-pk-prefix", stmts)
}

// TestWithoutRowidPKPrefixEngineDirect is the same statements replayed as the
// corpus replays a segment, engine-direct.
func TestWithoutRowidPKPrefixEngineDirect(t *testing.T) {
	var stmts []string
	stmts = append(stmts, wrPKPrefixSetup...)
	stmts = append(stmts, wrPKPrefixQueries...)
	stmts = append(stmts, wrPKPrefixQueries...)
	stmts = append(stmts, wrPKPrefixWrites...)
	stmts = append(stmts, wrPKPrefixQueries...)
	tally := runTCLSegment(t, "withoutrowid-pk-prefix", stmts, map[string]int{})
	if tally.unsupported != 0 || tally.wrong != 0 || tally.panics != 0 {
		t.Fatalf("tally %+v: want no declines, wrong answers or panics", tally)
	}
}
