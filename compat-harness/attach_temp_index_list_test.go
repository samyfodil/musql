package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samyfodil/musql/driver"
)

// tempIndexListScript lists the indexes of an ATTACHed table that a TEMP table
// of the same name shadows, with indexes created on both sides before and
// after the TEMP table, inside a transaction too. Statements marked "!" must
// fail with C's error text.
var tempIndexListScript = []string{
	`ATTACH {aux} AS m2`,
	`CREATE TABLE m2.q(x, y UNIQUE)`,
	`CREATE INDEX m2.qx ON q(x)`,
	`CREATE TEMP TABLE q(z PRIMARY KEY)`,
	`CREATE INDEX tz ON q(z)`,
	`CREATE INDEX m2.qxy ON q(x, y)`,
	`CREATE INDEX temp.tz2 ON q(z DESC)`,
	`CREATE TABLE q(k)`,
	`CREATE INDEX main.qk ON q(k)`,
	`PRAGMA m2.index_list(q)`,
	`PRAGMA index_list(q)`,
	`PRAGMA temp.index_list(q)`,
	`PRAGMA main.index_list(q)`,
	`SELECT * FROM pragma_index_list('q', 'm2')`,
	`SELECT * FROM pragma_index_list('q', 'temp')`,
	`SELECT * FROM pragma_index_list('q', 'main')`,
	`PRAGMA m2.index_info(qxy)`,
	`PRAGMA m2.index_xinfo(sqlite_autoindex_q_1)`,
	`PRAGMA temp.index_xinfo(sqlite_autoindex_q_1)`,
	`BEGIN`,
	`CREATE INDEX m2.qy2 ON q(y, x)`,
	`DROP INDEX tz`,
	`PRAGMA m2.index_list(q)`,
	`PRAGMA temp.index_list(q)`,
	`ROLLBACK`,
	`PRAGMA m2.index_list(q)`,
	`PRAGMA temp.index_list(q)`,

	`CREATE TABLE m2.u(a)`,
	`CREATE TABLE m3(a)`,
	`CREATE VIEW vv AS SELECT 1 AS a`,
	`! CREATE INDEX ui ON u(a)`,
	`! CREATE INDEX main.ui ON u(a)`,
	`! CREATE INDEX temp.ui ON u(a)`,
	`! CREATE INDEX temp.ui ON m3(a)`,
	`! CREATE INDEX temp.ui ON "M3"(a)`,
	`! CREATE INDEX temp.ui ON vv(a)`,
	`! CREATE INDEX temp.ui ON nosuch(a)`,
	`! CREATE INDEX nosuch.ui ON u(a)`,
	`! CREATE INDEX m2.e1 ON nosuch(a)`,
	`! CREATE INDEX M2.e1 ON m3(a)`,
	`! CREATE INDEX "m2".e1 ON m3(a)`,
	`! CREATE INDEX m2.qx ON q(x)`,
	`! CREATE INDEX m2.e2 ON u(nosuch)`,
	`! DROP INDEX m2.nosuch`,
	`! DROP INDEX M2.nosuch`,
	`! DROP TABLE m2.nosuch`,
	`! DROP TABLE "m2".nosuch`,
	`! DROP VIEW M2.nosuch`,
	`! DROP TRIGGER m2.nosuch`,
	`! ALTER TABLE M2.nosuch ADD COLUMN c`,
	`! ALTER TABLE m2.nosuch RENAME TO c`,
	`! CREATE TRIGGER m2.tr AFTER INSERT ON nosuch BEGIN SELECT 1; END`,
	`! CREATE TRIGGER M2.tr AFTER INSERT ON M2.nosuch BEGIN SELECT 1; END`,
	`CREATE INDEX m2.ui ON u(a)`,
	`PRAGMA m2.index_list(u)`,
	`BEGIN`,
	`! DROP INDEX m2.nosuch`,
	`! CREATE INDEX m2.e3 ON nosuch(a)`,
	`COMMIT`,
}

// TestAttachTempIndexList replays tempIndexListScript through the driver and C
// SQLite, with the attachment in memory and on disk, then reopens the disk one.
func TestAttachTempIndexList(t *testing.T) {
	for _, onDisk := range []bool{false, true} {
		t.Run(fmt.Sprintf("disk=%v", onDisk), func(t *testing.T) {
			pureDB, mattnDB, purePath, mattnPath := openPair(t, "il")
			pureDB.SetMaxOpenConns(1)
			mattnDB.SetMaxOpenConns(1)
			pureAux, mattnAux := "':memory:'", "':memory:'"
			if onDisk {
				pureAux = "'" + filepath.Join(filepath.Dir(purePath), "aux.pure") + "'"
				mattnAux = "'" + filepath.Join(filepath.Dir(mattnPath), "aux.mattn") + "'"
			}
			replay := func(p, m *sql.DB, script []string) {
				for _, s := range script {
					ps, ms := strings.ReplaceAll(s, "{aux}", pureAux), strings.ReplaceAll(s, "{aux}", mattnAux)
					if rest, ok := strings.CutPrefix(ps, "! "); ok {
						_, pErr := p.Exec(rest)
						_, mErr := m.Exec(strings.TrimPrefix(ms, "! "))
						if pErr == nil || mErr == nil || pErr.Error() != mErr.Error() {
							t.Errorf("%s\n  pure:  %v\n  mattn: %v", rest, pErr, mErr)
						}
						continue
					}
					replayBoth(t, p, m, ps, ms)
				}
			}
			replay(pureDB, mattnDB, tempIndexListScript)
			if !onDisk {
				return
			}
			pureDB.Close()
			mattnDB.Close()
			p, err := sql.Open(driver.DriverName, purePath)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			m, err := sql.Open("sqlite3", mattnPath)
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			p.SetMaxOpenConns(1)
			m.SetMaxOpenConns(1)
			replay(p, m, []string{
				`ATTACH {aux} AS m2`,
				`PRAGMA m2.index_list(q)`,
				`PRAGMA index_list(q)`,
				`CREATE TEMP TABLE q(w)`,
				`PRAGMA m2.index_list(q)`,
				`PRAGMA index_list(q)`,
				`PRAGMA main.index_list(q)`,
			})
		})
	}
}
