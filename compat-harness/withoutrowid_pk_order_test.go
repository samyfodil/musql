package compat

import "testing"

// wrPKOrderSetup is WITHOUT ROWID tables whose rows are written out of key
// order: an INTEGER key, one with a secondary index, a composite key with a
// DESC column, a DESC key, a NOCASE key, a TEXT DESC and INTEGER key with
// indexes, a key of every storage class, a REAL key and a small table.
var wrPKOrderSetup = []string{
	`CREATE TABLE wa(k INT PRIMARY KEY, a INT, p INT) WITHOUT ROWID`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 3000) INSERT INTO wa(k,a,p) SELECT (value*7919)%3001, value, value%20 FROM g`,
	`CREATE TABLE wb(k INT PRIMARY KEY, a INT, p INT) WITHOUT ROWID`,
	`CREATE INDEX wbp ON wb(p)`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 3000) INSERT INTO wb(k,a,p) SELECT (value*7919)%3001, value, value%20 FROM g`,
	`CREATE TABLE wc(p INT, k INT, a INT, PRIMARY KEY (p, k DESC)) WITHOUT ROWID`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 3000) INSERT INTO wc(k,a,p) SELECT (value*7919)%3001, value, value%20 FROM g`,
	`CREATE TABLE wd(k INTEGER PRIMARY KEY DESC, v TEXT) WITHOUT ROWID`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 1499) INSERT INTO wd SELECT (value*31)%1500, 'v' || value FROM g`,
	`CREATE TABLE wt(name TEXT COLLATE NOCASE PRIMARY KEY, v INT, g INT) WITHOUT ROWID`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 1300) INSERT INTO wt SELECT CASE value%3 WHEN 0 THEN 'N' WHEN 1 THEN 'n' ELSE 'M' END || printf('%04d', (value*7)%1301), value, value%7 FROM g`,
	`CREATE TABLE wm(a TEXT, b INT, c REAL, v INT, PRIMARY KEY (a DESC, b)) WITHOUT ROWID`,
	`CREATE INDEX wmv ON wm(v)`,
	`CREATE INDEX wmcb ON wm(c DESC, b)`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 1200) INSERT INTO wm SELECT char(97 + value%5) || char(65 + value%3), (value*13)%1201, (value%11)/2.0, value%9 FROM g`,
	`CREATE TABLE wx(k PRIMARY KEY, v) WITHOUT ROWID`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 400) INSERT INTO wx SELECT CASE value%4 WHEN 0 THEN value WHEN 1 THEN 't' || value WHEN 2 THEN value + 0.5 ELSE CAST('b' || value AS BLOB) END, value FROM g`,
	`CREATE TABLE wr(k REAL PRIMARY KEY, n INT, s TEXT) WITHOUT ROWID`,
	`WITH RECURSIVE g(value) AS (SELECT 1 UNION ALL SELECT value + 1 FROM g WHERE value < 1100) INSERT INTO wr SELECT (value*37)%1103, value, 's' || (value%13) FROM g`,
	`CREATE TABLE small(k INT PRIMARY KEY, v TEXT) WITHOUT ROWID`,
	`INSERT INTO small VALUES (5,'e'),(3,'c'),(9,'i'),(1,'a'),(7,'g')`,
}

// wrPKOrderWrites changes each of them: rows whose keys fall before, between
// and after those there, rows deleted, and rows whose key moves.
var wrPKOrderWrites = []string{
	`INSERT INTO wa VALUES (5000, 5000, 7), (-3, 5001, 7), (3001, 5002, 21)`,
	`DELETE FROM wa WHERE k IN (12, 13, 2999)`,
	`UPDATE wa SET a = -a WHERE k BETWEEN 100 AND 104`,
	`UPDATE wa SET k = k + 10000 WHERE k BETWEEN 200 AND 202`,
	`INSERT INTO wb VALUES (5000, 5000, 7), (-3, 5001, 7), (3001, 5002, 21)`,
	`DELETE FROM wb WHERE p = 7 AND k < 300`,
	`UPDATE wb SET p = 7 WHERE k IN (1, 2, 3)`,
	`INSERT INTO wc VALUES (7, 9000, 1), (7, -9000, 2), (0, 4000, 3), (25, 1, 4)`,
	`DELETE FROM wc WHERE p = 3 AND k > 1500`,
	`INSERT INTO wd VALUES (9000, 'top'), (-1, 'bottom')`,
	`DELETE FROM wd WHERE k IN (700, 701)`,
	`INSERT INTO wt VALUES ('a0000', -1, 1), ('Z9999', -2, 2), ('m0500x', -3, 3)`,
	`DELETE FROM wt WHERE name = 'N0021'`,
	`INSERT INTO wm VALUES ('zz', 1, 0.25, 4), ('aA', -5, 9.5, 4), ('cB', 5000, NULL, NULL)`,
	`DELETE FROM wm WHERE v = 3 AND b < 300`,
	`INSERT INTO wx VALUES (-0.25, -1), (0, -2), ('', -3), (x'', -4), (1e300, -5)`,
	`INSERT INTO wr VALUES (0.5, -1, 'h'), (-7, -2, 'n'), (1e10, -3, 'b')`,
	`INSERT INTO small VALUES (4,'d'),(10,'j'),(0,'z')`,
	`DELETE FROM small WHERE k = 3`,
	`INSERT INTO small VALUES (6, 'f')`,
}

// wrPKOrderQueries reads them by the PRIMARY KEY (equalities, IN lists and
// ranges), through a secondary index, in scans a WHERE filters, and in
// aggregates whose answer depends on the order of the rows: a bare column
// and group_concat, with and without GROUP BY.
var wrPKOrderQueries = []string{
	// PRIMARY KEY equality, hits and misses.
	`SELECT * FROM wa WHERE k = 1234`,
	`SELECT * FROM wa WHERE k = 12`,
	`SELECT * FROM wa WHERE k = 5000`,
	`SELECT * FROM wa WHERE k = -3`,
	`SELECT * FROM wa WHERE k = 999999`,
	`SELECT * FROM wa WHERE k = '77'`,
	`SELECT * FROM wa WHERE k = 77.0`,
	`SELECT * FROM wa WHERE k = 'x'`,
	`SELECT * FROM wa WHERE k IS 77`,
	`SELECT * FROM wa WHERE k IS NULL`,
	`SELECT * FROM wa WHERE k IN (5, 3, 4, 3, 99999, 5000)`,
	`SELECT a FROM wa WHERE 77 = k`,
	`SELECT a, p FROM wa WHERE k = 77 AND p = 0`,
	`SELECT a, p FROM wa WHERE k = 77 AND p = 17`,
	`SELECT * FROM wa WHERE k = 100`,
	`SELECT * FROM wa WHERE k = 200`,
	`SELECT * FROM wa WHERE k = 10200`,
	// PRIMARY KEY ranges.
	`SELECT * FROM wa WHERE k > 2990`,
	`SELECT * FROM wa WHERE k >= 2990 AND k < 2995`,
	`SELECT k FROM wa WHERE k BETWEEN 10 AND 20`,
	`SELECT k FROM wa WHERE k < 5`,
	`SELECT k FROM wa WHERE k <= 5 ORDER BY k DESC`,
	`SELECT k FROM wa WHERE k > 10 AND k < 12`,
	`SELECT k FROM wa WHERE k > 2.5 AND k < 6.5`,
	`SELECT k FROM wa WHERE k > '2995'`,
	`SELECT count(*) FROM wa WHERE k > 1000 AND k <= 2000`,
	`SELECT k, a FROM wa WHERE k > 2000 AND p = 3 LIMIT 5`,
	// Scans and filters on other columns.
	`SELECT * FROM wa WHERE p = 7 LIMIT 8`,
	`SELECT k FROM wa WHERE p = 7 AND a < 200`,
	`SELECT * FROM wa WHERE a > 2990`,
	`SELECT * FROM wa WHERE a < 0`,
	`SELECT k FROM wa LIMIT 7`,
	`SELECT k, a FROM wa LIMIT 5 OFFSET 2990`,
	`SELECT k FROM wa WHERE a % 500 = 0`,
	`SELECT k FROM wa WHERE p = 21`,
	`SELECT k FROM wa ORDER BY k DESC LIMIT 5`,
	`SELECT k, a FROM wa ORDER BY p, k LIMIT 6`,
	`SELECT k, a FROM wa ORDER BY p DESC, k DESC LIMIT 6`,
	`SELECT count(*), sum(a), min(k), max(k) FROM wa`,
	// The secondary index, its PRIMARY KEY suffix ordering the rows.
	`SELECT * FROM wb WHERE p = 7 AND a < 500`,
	`SELECT k FROM wb WHERE p = 7 AND k < 400`,
	`SELECT k FROM wb WHERE p = 21`,
	`SELECT k FROM wb WHERE p = 7 ORDER BY k DESC LIMIT 4`,
	`SELECT k, a FROM wb WHERE p IN (7, 3) AND k < 60 ORDER BY k`,
	`SELECT k FROM wb WHERE p = 7 AND k = 5000`,
	`SELECT k FROM wb WHERE p > 18 AND k < 100`,
	`SELECT p, k FROM wb WHERE p BETWEEN 6 AND 7 AND a % 97 = 0`,
	`SELECT count(p), min(p) FROM wb`,
	`SELECT p, k FROM wb ORDER BY p, k LIMIT 5`,
	`SELECT k FROM wb INDEXED BY wbp WHERE p = 3 AND k < 100`,
	`SELECT k FROM wb NOT INDEXED WHERE p = 3 AND k < 100`,
	`SELECT count(*) FROM wb WHERE p = 7`,
	// A composite key with a DESC column.
	`SELECT * FROM wc WHERE p = 7 LIMIT 6`,
	`SELECT k FROM wc WHERE p = 7 AND k > 2900`,
	`SELECT k FROM wc WHERE p = 7 AND k = 9000`,
	`SELECT k FROM wc WHERE p = 7 AND k = -9000`,
	`SELECT p, k FROM wc WHERE k = 1500`,
	`SELECT p, k FROM wc WHERE p IN (0, 25) AND k > 2950`,
	`SELECT p, k FROM wc WHERE p >= 19 AND k > 2950`,
	`SELECT p, k FROM wc WHERE p < 1 AND k < 60`,
	`SELECT p, k FROM wc LIMIT 4`,
	`SELECT p, k FROM wc ORDER BY p DESC, k LIMIT 4`,
	`SELECT p, k FROM wc WHERE p = 3 ORDER BY k LIMIT 4`,
	`SELECT p, k FROM wc WHERE p = 25`,
	// A DESC key.
	`SELECT * FROM wd WHERE k = 31`,
	`SELECT * FROM wd WHERE k = 9000`,
	`SELECT * FROM wd WHERE k = 700`,
	`SELECT k FROM wd LIMIT 5`,
	`SELECT k FROM wd WHERE k < 3`,
	`SELECT k FROM wd WHERE k >= 1497`,
	`SELECT k, v FROM wd WHERE k BETWEEN 698 AND 703`,
	`SELECT k FROM wd ORDER BY k LIMIT 3`,
	`SELECT k FROM wd WHERE v > 'v99' LIMIT 4`,
	`SELECT k FROM wd WHERE k IN (5, 1499, 31, 9000, -1, 700)`,
	`SELECT p, k FROM wc WHERE p = 7 AND k IN (9000, 14, -9000, 2954, 27)`,
	`SELECT p, k FROM wc WHERE p IN (19, 3, 7) AND k IN (14, 2954, 3, 2983, 19)`,
	`SELECT a, b FROM wm WHERE a IN ('aA', 'zz', 'eC') AND b < 20`,
	// A NOCASE key.
	`SELECT * FROM wt WHERE name = 'n0007'`,
	`SELECT * FROM wt WHERE name = 'N0007'`,
	`SELECT * FROM wt WHERE name = 'a0000'`,
	`SELECT * FROM wt WHERE name = 'A0000 '`,
	`SELECT * FROM wt WHERE name = 'n0021'`,
	`SELECT * FROM wt WHERE name = 'm0500X'`,
	`SELECT * FROM wt WHERE name = 'n0007' COLLATE BINARY`,
	`SELECT name FROM wt WHERE name IN ('z9999', 'M0002', 'nope')`,
	`SELECT name FROM wt LIMIT 6`,
	`SELECT name FROM wt WHERE name > 'n1290'`,
	`SELECT name FROM wt WHERE name < 'm0010'`,
	`SELECT name FROM wt WHERE name BETWEEN 'M0500' AND 'm0510'`,
	`SELECT name FROM wt WHERE g = 3 LIMIT 5`,
	`SELECT name FROM wt ORDER BY name DESC LIMIT 3`,
	`SELECT name FROM wt ORDER BY name COLLATE BINARY LIMIT 3`,
	`SELECT name FROM wt WHERE name LIKE 'n000%'`,
	`SELECT g, name, count(*) FROM wt GROUP BY g`,
	`SELECT g, group_concat(name) FROM wt WHERE v < 30 GROUP BY g`,
	// A TEXT DESC, INT key with indexes.
	`SELECT * FROM wm WHERE a = 'aA' AND b = -5`,
	`SELECT b FROM wm WHERE a = 'zz'`,
	`SELECT a, b FROM wm WHERE a = 'bB' AND b < 100`,
	`SELECT a, b FROM wm WHERE a > 'e' AND b < 200`,
	`SELECT a, b FROM wm WHERE a >= 'eA' AND b > 1150`,
	`SELECT a, b FROM wm WHERE b < 40 ORDER BY a DESC, b`,
	`SELECT a, b FROM wm WHERE b = 13`,
	`SELECT a, b FROM wm WHERE v = 4 AND b < 200`,
	`SELECT a, b FROM wm WHERE v = 4 AND a = 'zz'`,
	`SELECT a, b FROM wm WHERE v IS NULL`,
	`SELECT a, b, c FROM wm WHERE c = 2.5 AND b < 150 ORDER BY b`,
	`SELECT a, b, c FROM wm WHERE c > 4.5 AND b < 80 ORDER BY a, b`,
	`SELECT a, b, c FROM wm WHERE c IS NULL`,
	`SELECT a, b FROM wm WHERE v = 3 AND b < 320`,
	`SELECT v, a, b, count(*) FROM wm GROUP BY v`,
	`SELECT c, max(b), a FROM wm GROUP BY c`,
	`SELECT a, min(b), v FROM wm GROUP BY a`,
	`SELECT a, length(group_concat(b)), substr(group_concat(b), 1, 24) FROM wm GROUP BY a`,
	// A key of every storage class.
	`SELECT typeof(k), k FROM wx LIMIT 6`,
	`SELECT typeof(k), v FROM wx WHERE k = 8`,
	`SELECT typeof(k), v FROM wx WHERE k = 8.0`,
	`SELECT typeof(k), v FROM wx WHERE k = '8'`,
	`SELECT typeof(k), v FROM wx WHERE k = 't5'`,
	`SELECT typeof(k), v FROM wx WHERE k = 6.5`,
	`SELECT typeof(k), v FROM wx WHERE k = CAST('b7' AS BLOB)`,
	`SELECT typeof(k), v FROM wx WHERE k = ''`,
	`SELECT typeof(k), v FROM wx WHERE k = x''`,
	`SELECT typeof(k), v FROM wx WHERE k = 0`,
	`SELECT v FROM wx WHERE k > 398`,
	`SELECT v FROM wx WHERE k < 3`,
	`SELECT v FROM wx WHERE k >= 't97'`,
	`SELECT v FROM wx WHERE k < 't101' AND k >= 't1'`,
	`SELECT typeof(k), count(*), min(v), max(v) FROM wx GROUP BY typeof(k)`,
	`SELECT v FROM wx ORDER BY k DESC LIMIT 4`,
	// A REAL key.
	`SELECT * FROM wr WHERE k = 37`,
	`SELECT * FROM wr WHERE k = 37.0`,
	`SELECT * FROM wr WHERE k = 0.5`,
	`SELECT * FROM wr WHERE k = '74'`,
	`SELECT typeof(k), k, n FROM wr LIMIT 4`,
	`SELECT k FROM wr WHERE k < 3`,
	`SELECT k FROM wr WHERE k > 1100`,
	`SELECT k FROM wr WHERE k BETWEEN 10.5 AND 14`,
	`SELECT s, k, count(*) FROM wr GROUP BY s`,
	// A small table.
	`SELECT * FROM small`,
	`SELECT * FROM small WHERE k = 7`,
	`SELECT * FROM small WHERE k = 3`,
	`SELECT * FROM small WHERE k > 4`,
	`SELECT group_concat(v) FROM small`,
	`SELECT count(*), v FROM small`,
	// Aggregates with a bare column, and group_concat.
	`SELECT count(*), a FROM wa`,
	`SELECT count(*), a FROM wa WHERE p = 7`,
	`SELECT count(*), a, k FROM wa WHERE k > 2500`,
	`SELECT max(a), k FROM wa`,
	`SELECT min(a), k FROM wa`,
	`SELECT sum(a), k, p FROM wa WHERE p = 19`,
	`SELECT p, a, count(*) FROM wa GROUP BY p`,
	`SELECT p, a, count(*) FROM wa GROUP BY p ORDER BY p DESC`,
	`SELECT p, max(k), a FROM wa GROUP BY p`,
	`SELECT p, min(k), a FROM wa GROUP BY p`,
	`SELECT p, k, sum(a) FROM wa WHERE a > 1500 GROUP BY p`,
	`SELECT p, k, count(*) FROM wa WHERE k < 40 GROUP BY p`,
	`SELECT p, length(group_concat(k)), substr(group_concat(k), 1, 30) FROM wa GROUP BY p`,
	`SELECT p, group_concat(k) FROM wa WHERE k < 60 GROUP BY p`,
	`SELECT p, group_concat(k, '-') FROM wa WHERE a > 2950 GROUP BY p`,
	`SELECT a % 3, k, count(*) FROM wa GROUP BY a % 3`,
	`SELECT p, a, count(*) FROM wb GROUP BY p`,
	`SELECT p, max(k), a FROM wb GROUP BY p`,
	`SELECT p, length(group_concat(k)), substr(group_concat(k), 1, 30) FROM wb GROUP BY p`,
	`SELECT p, group_concat(a) FROM wb WHERE k < 50 GROUP BY p`,
	`SELECT count(*), a FROM wb`,
	`SELECT count(*), a FROM wb WHERE p = 7`,
	`SELECT p, a, count(*) FROM wc GROUP BY p`,
	`SELECT p, a, count(*) FROM wc GROUP BY p ORDER BY p DESC`,
	`SELECT p, max(k), a FROM wc GROUP BY p`,
	`SELECT p, length(group_concat(k)), substr(group_concat(k), 1, 30) FROM wc GROUP BY p`,
	`SELECT p, group_concat(k) FROM wc WHERE k > 2950 GROUP BY p`,
	`SELECT count(*), a FROM wc`,
	`SELECT count(*), a, k FROM wc WHERE p = 7`,
	`SELECT k % 2, p, a, count(*) FROM wc GROUP BY k % 2`,
	`SELECT count(*), v FROM wd`,
	`SELECT k % 3, v, count(*) FROM wd GROUP BY k % 3`,
	`SELECT k % 3, group_concat(k) FROM wd WHERE k < 20 GROUP BY k % 3`,
	`SELECT group_concat(k) FROM wd WHERE k > 1480`,
	// Joins on the key.
	`SELECT small.k, wa.a FROM small JOIN wa ON wa.k = small.k`,
	`SELECT small.k, wd.v FROM small LEFT JOIN wd ON wd.k = small.k * 100`,
	`SELECT wa.k, wb.a FROM wa JOIN wb ON wb.k = wa.k WHERE wa.k < 6`,
	`SELECT small.k, (SELECT a FROM wa WHERE wa.k = small.k) FROM small`,
	`SELECT small.k, (SELECT count(*) FROM wc WHERE wc.p = small.k) FROM small`,
	`SELECT k FROM small WHERE EXISTS (SELECT 1 FROM wb WHERE wb.p = small.k AND wb.k < 30)`,
	`SELECT k FROM wa WHERE k IN (SELECT k FROM small)`,
	`SELECT small.k, wa.a FROM small, wa WHERE wa.k = 77 AND small.k < 6 ORDER BY small.k`,
	`SELECT small.k, wb.k FROM small, wb WHERE wb.p = 7 AND wb.k < 30 AND small.k > 6 ORDER BY 1, 2`,
	`SELECT wd.k, wc.k FROM wd JOIN wc ON wc.p = 3 AND wc.k = wd.k WHERE wd.k < 40 ORDER BY 1`,
	`SELECT count(*) FROM wa JOIN wc ON wc.k = wa.k AND wc.p = wa.p WHERE wa.k > 2900`,
	`SELECT small.k, (SELECT group_concat(k) FROM wc WHERE wc.p = small.k AND wc.k > 2900) FROM small`,
	`SELECT name FROM wt WHERE name IN (SELECT 'N' || printf('%04d', k) FROM small)`,
	`SELECT * FROM small WHERE k = (SELECT min(k) FROM wa WHERE k > 4)`,
	`SELECT k, a FROM wa WHERE k = (SELECT max(k) FROM small) OR k = 2`,
	// The same reads again, of other columns.
	`SELECT * FROM small ORDER BY k DESC`,
	`SELECT v, count(*) FROM small GROUP BY v`,
}

// TestWithoutRowidPKOrder: #535's reads of a WITHOUT ROWID table, which musql
// answers from the table's PRIMARY KEY order and seeks on it, answer as C
// does, before and after writes over the rows first stored.
func TestWithoutRowidPKOrder(t *testing.T) {
	var stmts []string
	stmts = append(stmts, wrPKOrderSetup...)
	stmts = append(stmts, wrPKOrderQueries...)
	stmts = append(stmts, wrPKOrderWrites...)
	stmts = append(stmts, wrPKOrderQueries...)
	differ(t, "withoutrowid-pk-order", stmts)
}

// TestWithoutRowidPKOrderEngineDirect is the same statements replayed as the
// corpus replays a segment, engine-direct.
func TestWithoutRowidPKOrderEngineDirect(t *testing.T) {
	var stmts []string
	stmts = append(stmts, wrPKOrderSetup...)
	stmts = append(stmts, wrPKOrderQueries...)
	stmts = append(stmts, wrPKOrderWrites...)
	stmts = append(stmts, wrPKOrderQueries...)
	tally := runTCLSegment(t, "withoutrowid-pk-order", stmts, map[string]int{})
	if tally.unsupported != 0 || tally.wrong != 0 || tally.panics != 0 {
		t.Fatalf("tally %+v: want no declines, wrong answers or panics", tally)
	}
}
