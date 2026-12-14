package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// tempShadowScript runs a TEMP table and an ATTACHed table of the same name
// through every statement kind that resolves a table: an unqualified name is
// temp, then main, then each attachment in order; a qualified one names that
// database alone (sqlite3FindTable).
var tempShadowScript = []string{
	`CREATE TABLE p(id INTEGER PRIMARY KEY, sku TEXT)`,
	`INSERT INTO p(sku) VALUES('a'),('b'),('c')`,
	`ATTACH {aux} AS m2`,
	`CREATE TABLE m2.q(x, y)`,
	`INSERT INTO m2.q VALUES(1,'a'),(2,'b'),(3,'c')`,
	`SELECT x, y FROM q ORDER BY x`,
	`INSERT INTO q VALUES(4,'d')`,

	`CREATE TEMP TABLE q(x)`,
	`INSERT INTO q VALUES(10)`,
	`INSERT INTO q VALUES(11,'z')`,
	`SELECT * FROM q ORDER BY x`,
	`SELECT * FROM temp.q ORDER BY x`,
	`SELECT x, y FROM m2.q ORDER BY x`,
	`SELECT * FROM main.q`,
	`INSERT INTO main.q VALUES(1)`,
	`INSERT INTO m2.q VALUES(5,'e')`,
	`INSERT INTO m2.q SELECT id+100, sku FROM p`,
	`INSERT INTO q SELECT id+20 FROM p`,
	`UPDATE q SET x = x + 1 WHERE x < 20`,
	`UPDATE m2.q SET y = upper(y) WHERE x = 1`,
	`DELETE FROM m2.q WHERE x = 2`,
	`DELETE FROM q WHERE x = 21`,
	`REPLACE INTO q(rowid, x) VALUES(1, 99)`,
	`SELECT rowid, * FROM q ORDER BY rowid`,
	`SELECT rowid, x, y FROM m2.q ORDER BY rowid`,
	`SELECT count(*) FROM m2.q a JOIN q b ON a.x = b.x - 100`,
	`SELECT (SELECT count(*) FROM q), (SELECT count(*) FROM m2.q)`,

	`PRAGMA table_info(q)`,
	`PRAGMA temp.table_info(q)`,
	`PRAGMA m2.table_info(q)`,
	`PRAGMA main.table_info(q)`,
	`SELECT name FROM pragma_table_info('q') ORDER BY cid`,

	`CREATE INDEX qi ON q(x)`,
	`CREATE INDEX m2.qi2 ON q(y)`,
	`CREATE INDEX main.qi3 ON q(x)`,
	`SELECT type, name, tbl_name FROM temp.sqlite_master ORDER BY name`,
	`SELECT type, name, tbl_name FROM m2.sqlite_master ORDER BY name`,
	`PRAGMA index_list(q)`,
	`SELECT x FROM q WHERE x = 99`,
	`SELECT x, y FROM m2.q WHERE y = 'A'`,

	`CREATE TEMP VIEW tv AS SELECT x FROM q`,
	`SELECT * FROM tv ORDER BY x`,
	`CREATE VIEW m2.mv AS SELECT x FROM q`,
	`SELECT * FROM m2.mv ORDER BY x`,
	`SELECT * FROM mv ORDER BY x`,

	`CREATE TABLE log(a)`,
	`CREATE TABLE m2.log(a)`,
	`CREATE TRIGGER tr1 AFTER INSERT ON q BEGIN INSERT INTO log VALUES('t1:' || new.x); END`,
	`CREATE TRIGGER m2.tr2 AFTER INSERT ON q BEGIN INSERT INTO log VALUES('t2:' || new.x); END`,
	`INSERT INTO q VALUES(30)`,
	`INSERT INTO m2.q VALUES(31, 't')`,
	`SELECT a FROM main.log ORDER BY rowid`,
	`SELECT a FROM m2.log ORDER BY rowid`,
	`SELECT type, name, tbl_name FROM temp.sqlite_master WHERE type = 'trigger'`,

	`CREATE TABLE m2.tv(a)`,
	`INSERT INTO tv VALUES(1)`,
	`SELECT count(*) FROM m2.tv`,
	`CREATE TEMP TRIGGER tvi INSTEAD OF INSERT ON tv BEGIN INSERT INTO log VALUES('tv:' || new.x); END`,
	`INSERT INTO tv VALUES(2)`,
	`UPDATE tv SET x = 0`,
	`DELETE FROM tv`,
	`SELECT count(*) FROM m2.tv`,
	`CREATE VIEW mvv AS SELECT 1 AS a`,
	`CREATE TABLE m2.mvv(a)`,
	`INSERT INTO mvv VALUES(1)`,
	`DELETE FROM mvv`,
	`SELECT count(*) FROM m2.mvv`,
	`SELECT a FROM main.log ORDER BY rowid`,

	`BEGIN`,
	`INSERT INTO q VALUES(40)`,
	`SELECT count(*) FROM q`,
	`ROLLBACK`,
	`BEGIN`,
	`INSERT INTO m2.q VALUES(41, 'u')`,
	`SELECT count(*) FROM q`,
	`SELECT count(*) FROM m2.q`,
	`ROLLBACK`,
	`SELECT count(*) FROM q`,
	`SELECT count(*) FROM m2.q`,
	`BEGIN`,
	`UPDATE q SET x = x + 1000`,
	`UPDATE m2.q SET x = x + 1000 WHERE x = 31`,
	`COMMIT`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT x FROM m2.q ORDER BY x`,

	`ALTER TABLE q ADD COLUMN z DEFAULT 7`,
	`PRAGMA table_info(q)`,
	`PRAGMA m2.table_info(q)`,
	`ALTER TABLE m2.q ADD COLUMN w DEFAULT 8`,
	`SELECT * FROM q ORDER BY x`,
	`SELECT * FROM m2.q ORDER BY x`,

	`CREATE TABLE q(k, l, m)`,
	`INSERT INTO q VALUES(1, 2, 3)`,
	`INSERT INTO main.q VALUES(1, 2, 3)`,
	`SELECT * FROM q ORDER BY x`,
	`SELECT * FROM main.q`,
	`DROP TABLE q`,
	`SELECT * FROM q`,
	`INSERT INTO q VALUES(4, 5, 6)`,
	`PRAGMA table_info(q)`,
	`DROP TABLE q`,
	`SELECT x, y FROM q ORDER BY x`,
	`INSERT INTO q(x, y) VALUES(50, 'v')`,
	`UPDATE q SET y = 'w' WHERE x = 50`,
	`DELETE FROM q WHERE x = 3`,
	`SELECT x, y FROM q ORDER BY x`,

	`BEGIN`,
	`CREATE TEMP TABLE q(x)`,
	`INSERT INTO q VALUES(60)`,
	`SELECT * FROM q`,
	`SELECT count(*) FROM m2.q`,
	`COMMIT`,
	`SELECT * FROM q`,
	`ALTER TABLE q RENAME TO q_old`,
	`SELECT x, y FROM q ORDER BY x`,
	`SELECT * FROM q_old`,
	`ALTER TABLE m2.q RENAME TO q2`,
	`SELECT name FROM m2.sqlite_master WHERE type = 'table' ORDER BY name`,
	`DROP TABLE m2.q2`,
	`SELECT * FROM q`,
	`CREATE TEMP TABLE q(z)`,
	`CREATE TABLE m2.q(a, b)`,
	`CREATE INDEX m2.qa ON q(b)`,
	`CREATE TRIGGER m2.qt AFTER INSERT ON q BEGIN INSERT INTO log VALUES('qt:' || new.a); END`,
	`ALTER TABLE m2.q ADD COLUMN c`,
	`INSERT INTO m2.q VALUES(1, 2, 3)`,
	`SELECT type, name, tbl_name FROM m2.sqlite_master ORDER BY name`,
	`SELECT type, name, tbl_name FROM temp.sqlite_master ORDER BY name`,
	`SELECT a FROM m2.log ORDER BY rowid`,
	`DROP TRIGGER m2.qt`,
	`DROP INDEX m2.qa`,
	`DROP TABLE m2.q`,
	`SELECT * FROM q`,
	`SELECT type, name FROM temp.sqlite_master ORDER BY name`,

	`CREATE TABLE m2.u(x)`,
	`CREATE INDEX m2.ui ON u(x)`,
	`CREATE TRIGGER m2.ut AFTER INSERT ON u BEGIN SELECT 1; END`,
	`CREATE VIEW m2.uv AS SELECT 1`,
	`CREATE INDEX ui2 ON u(x)`,
	`ALTER TABLE u ADD COLUMN y`,
	`PRAGMA m2.table_info(u)`,
	`DROP INDEX ui`,
	`DROP TRIGGER ut`,
	`DROP VIEW uv`,
	`SELECT type, name FROM m2.sqlite_master ORDER BY name`,
	`  DROP TABLE u`,
	`DROP TABLE nosuch`,
	`SELECT type, name FROM m2.sqlite_master ORDER BY name`,
}

// tempFirstScript creates the TEMP database and then writes an attachment
// twice before main runs again: the attachment's session must not publish a
// TEMP database of its own over the connection's.
var tempFirstScript = []string{
	`ATTACH {aux} AS m2`,
	`CREATE TABLE m2.z(a)`,
	`CREATE TEMP TABLE r(x)`,
	`INSERT INTO m2.z VALUES(1)`,
	`INSERT INTO m2.z VALUES(2)`,
	`SELECT * FROM r`,
	`INSERT INTO r VALUES(3)`,
	`CREATE INDEX m2.zi ON z(a)`,
	`SELECT * FROM r`,
	`DROP TABLE temp.r`,
	`SELECT name FROM temp.sqlite_master`,
	`SELECT a FROM z ORDER BY a`,

	`CREATE TABLE m2.q(x, y)`,
	`INSERT INTO m2.q VALUES(1, 2)`,
	`CREATE TEMP TABLE q(x, z)`,
	`INSERT INTO q VALUES(5, 6)`,
	`INSERT INTO m2.q VALUES(3, 4)`,
	`DROP TABLE q`,
	`SELECT x, y FROM q ORDER BY x`,
	`CREATE TEMP TABLE q(x, z)`,
	`SELECT * FROM q`,
}

// TestAttachTempShadowDriver replays tempShadowScript and tempFirstScript
// through the driver and C SQLite, with the attachment in memory and on disk.
// Each statement must agree on acceptance and every query on its rows.
func TestAttachTempShadowDriver(t *testing.T) {
	for name, script := range map[string][]string{"shadow": tempShadowScript, "first": tempFirstScript} {
		for _, onDisk := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/disk=%v", name, onDisk), func(t *testing.T) {
				pureDB, mattnDB, purePath, mattnPath := openPair(t, name)
				pureDB.SetMaxOpenConns(1)
				mattnDB.SetMaxOpenConns(1)
				pureAux, mattnAux := "':memory:'", "':memory:'"
				if onDisk {
					pureAux = "'" + filepath.Join(filepath.Dir(purePath), "aux.pure") + "'"
					mattnAux = "'" + filepath.Join(filepath.Dir(mattnPath), "aux.mattn") + "'"
				}
				for _, s := range script {
					replayBoth(t, pureDB, mattnDB, strings.ReplaceAll(s, "{aux}", pureAux), strings.ReplaceAll(s, "{aux}", mattnAux))
				}
			})
		}
	}
}

func replayBoth(t *testing.T, pureDB, mattnDB *sql.DB, pureSQL, mattnSQL string) {
	t.Helper()
	head := strings.ToUpper(strings.Fields(pureSQL)[0])
	if head != "SELECT" && head != "PRAGMA" {
		_, pErr := pureDB.Exec(pureSQL)
		_, mErr := mattnDB.Exec(mattnSQL)
		if (pErr == nil) != (mErr == nil) {
			t.Errorf("%s\n  pure:  %v\n  mattn: %v", pureSQL, pErr, mErr)
		}
		return
	}
	pCols, pRows, pErr := queryTyped(pureDB, pureSQL)
	mCols, mRows, mErr := queryTyped(mattnDB, mattnSQL)
	switch {
	case pErr != nil || mErr != nil:
		if (pErr == nil) != (mErr == nil) {
			t.Errorf("%s\n  pure:  %v rows=%v\n  mattn: %v rows=%v", pureSQL, pErr, pRows, mErr, mRows)
		}
	default:
		if ok, reason := queryResultsMatch(pCols, pRows, mCols, mRows, true); !ok {
			t.Errorf("%s: %s\n  pure:  cols=%v rows=%v\n  mattn: cols=%v rows=%v", pureSQL, reason, pCols, pRows, mCols, mRows)
		}
	}
}

func queryTyped(db *sql.DB, q string) (cols []string, out [][]string, err error) {
	rows, err := db.Query(q)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	if cols, err = rows.Columns(); err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, err
		}
		row := make([]string, len(cols))
		for i, v := range vals {
			row[i] = normalizeAny(v)
		}
		out = append(out, row)
	}
	return cols, out, rows.Err()
}
