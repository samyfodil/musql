package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samyfodil/musql/driver"
)

// attachTempTxnScript writes TEMP, main and an ATTACHed database in one
// transaction. C's transaction spans every database of the connection
// (db->aDb[], TEMP at aDb[1]): ROLLBACK, ROLLBACK TO and a statement's abort
// undo the writes made to each, and COMMIT keeps all of them.
var attachTempTxnScript = []string{
	`CREATE TABLE t(k INTEGER PRIMARY KEY, v)`,
	`ATTACH {aux} AS m2`,
	`CREATE TABLE m2.z(a NOT NULL)`,
	`CREATE TABLE m2.r(x)`,
	`INSERT INTO m2.r VALUES(100)`,
	`CREATE TEMP TABLE q(x)`,
	`INSERT INTO q VALUES(1)`,

	`BEGIN`,
	`INSERT INTO q VALUES(40)`,
	`INSERT INTO m2.z VALUES(1)`,
	`ROLLBACK`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,

	`BEGIN`,
	`INSERT INTO m2.z VALUES(2)`,
	`INSERT INTO t VALUES(1, 'a')`,
	`INSERT INTO q VALUES(41)`,
	`UPDATE q SET x = x + 1`,
	`SELECT x FROM q ORDER BY x`,
	`ROLLBACK`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,
	`SELECT * FROM t`,

	`BEGIN`,
	`INSERT INTO q VALUES(42)`,
	`INSERT INTO m2.z VALUES(3)`,
	`DELETE FROM q WHERE x = 1`,
	`COMMIT`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,

	`BEGIN`,
	`INSERT INTO q VALUES(50)`,
	`SAVEPOINT a`,
	`INSERT INTO m2.z VALUES(4)`,
	`INSERT INTO q VALUES(51)`,
	`SAVEPOINT b`,
	`DELETE FROM q`,
	`INSERT INTO m2.z VALUES(5)`,
	`ROLLBACK TO b`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,
	`ROLLBACK TO a`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,
	`INSERT INTO q VALUES(52)`,
	`INSERT INTO m2.z VALUES(6)`,
	`RELEASE a`,
	`COMMIT`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,

	`SAVEPOINT s`,
	`INSERT INTO q VALUES(60)`,
	`INSERT INTO m2.z VALUES(7)`,
	`ROLLBACK TO s`,
	`INSERT INTO m2.z VALUES(8)`,
	`RELEASE s`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,
	`SAVEPOINT s2`,
	`INSERT INTO q VALUES(61)`,
	`INSERT INTO m2.z VALUES(9)`,
	`ROLLBACK`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,

	`BEGIN`,
	`INSERT INTO q VALUES(70)`,
	`INSERT INTO m2.z VALUES(10), (NULL)`,
	`INSERT INTO q VALUES(71)`,
	`INSERT INTO m2.z SELECT x FROM q WHERE x >= 70`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,
	`ROLLBACK`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,

	`CREATE TEMP TABLE qu(x UNIQUE)`,
	`INSERT INTO qu VALUES(1)`,
	`BEGIN`,
	`INSERT INTO m2.z VALUES(20)`,
	`INSERT INTO qu VALUES(2), (1)`,
	`INSERT INTO qu VALUES(3)`,
	`SELECT x FROM qu ORDER BY x`,
	`COMMIT`,
	`SELECT x FROM qu ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,

	`BEGIN`,
	`INSERT INTO q VALUES(80)`,
	`INSERT INTO m2.z VALUES(11)`,
	`INSERT INTO t VALUES(5, 'x')`,
	`INSERT OR ROLLBACK INTO t VALUES(5, 'y')`,
	`COMMIT`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT a FROM m2.z ORDER BY a`,
	`SELECT * FROM t`,
	`BEGIN`,
	`INSERT INTO q VALUES(81)`,
	`INSERT INTO t VALUES(6, 'x')`,
	`INSERT OR ROLLBACK INTO qu VALUES(1)`,
	`COMMIT`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT * FROM t`,

	`BEGIN`,
	`CREATE TEMP TABLE r(x)`,
	`INSERT INTO r VALUES(7)`,
	`INSERT INTO m2.z SELECT x FROM r`,
	`SELECT x FROM r`,
	`SELECT a FROM m2.z ORDER BY a`,
	`ROLLBACK`,
	`SELECT x FROM r`,
	`SELECT a FROM m2.z ORDER BY a`,

	`CREATE TEMP TABLE log(e)`,
	`CREATE TEMP TRIGGER tt AFTER INSERT ON t BEGIN INSERT INTO log VALUES('t:' || new.k); END`,
	`BEGIN`,
	`INSERT INTO t VALUES(10, 'p')`,
	`INSERT INTO m2.z VALUES(12)`,
	`SAVEPOINT c`,
	`INSERT INTO t VALUES(11, 'p')`,
	`INSERT INTO m2.z VALUES(13)`,
	`ROLLBACK TO c`,
	`SELECT e FROM log ORDER BY rowid`,
	`SELECT a FROM m2.z ORDER BY a`,
	`ROLLBACK`,
	`SELECT e FROM log ORDER BY rowid`,
	`SELECT * FROM t ORDER BY k`,
	`SELECT a FROM m2.z ORDER BY a`,

	`CREATE TEMP TRIGGER boom BEFORE INSERT ON t WHEN new.v = 'boom' BEGIN SELECT RAISE(ROLLBACK, 'boom'); END`,
	`BEGIN`,
	`INSERT INTO q VALUES(90)`,
	`INSERT INTO m2.z VALUES(14)`,
	`INSERT INTO t VALUES(12, 'ok')`,
	`INSERT INTO t VALUES(13, 'boom')`,
	`COMMIT`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT e FROM log ORDER BY rowid`,
	`SELECT * FROM t ORDER BY k`,
	`SELECT a FROM m2.z ORDER BY a`,

	`PRAGMA foreign_keys = ON`,
	`CREATE TABLE m2.p(id PRIMARY KEY)`,
	`CREATE TABLE m2.c(pid REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED)`,
	`BEGIN`,
	`INSERT INTO q VALUES(95)`,
	`INSERT INTO m2.c VALUES(99)`,
	`COMMIT`,
	`SELECT x FROM q ORDER BY x`,
	`INSERT INTO m2.p VALUES(99)`,
	`COMMIT`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT pid FROM m2.c`,
	`BEGIN`,
	`INSERT INTO q VALUES(96)`,
	`INSERT INTO m2.c VALUES(98)`,
	`COMMIT`,
	`ROLLBACK`,
	`SELECT x FROM q ORDER BY x`,
	`SELECT pid FROM m2.c`,

	`BEGIN`,
	`INSERT INTO q VALUES(97)`,
	`INSERT INTO m2.z VALUES(15)`,
	`INSERT INTO t VALUES(20, 'kept')`,
	`COMMIT`,
}

// attachTempTxnReopen is read after the connection is closed and opened
// again: what COMMIT kept is on disk, what ROLLBACK undid is not, and TEMP is
// gone with the connection.
var attachTempTxnReopen = []string{
	`SELECT * FROM t ORDER BY k`,
	`SELECT name FROM temp.sqlite_master`,
	`ATTACH {aux} AS m2`,
	`SELECT a FROM m2.z ORDER BY a`,
	`SELECT pid FROM m2.c`,
}

// TestAttachTempTransaction replays attachTempTxnScript through the driver and
// C SQLite, with the attachment in memory and on disk, then reopens both.
func TestAttachTempTransaction(t *testing.T) {
	for _, onDisk := range []bool{false, true} {
		t.Run(fmt.Sprintf("disk=%v", onDisk), func(t *testing.T) {
			pureDB, mattnDB, purePath, mattnPath := openPair(t, "tt")
			pureDB.SetMaxOpenConns(1)
			mattnDB.SetMaxOpenConns(1)
			pureAux, mattnAux := "':memory:'", "':memory:'"
			if onDisk {
				pureAux = "'" + filepath.Join(filepath.Dir(purePath), "aux.pure") + "'"
				mattnAux = "'" + filepath.Join(filepath.Dir(mattnPath), "aux.mattn") + "'"
			}
			replay := func(p, m *sql.DB, script []string) {
				for _, s := range script {
					replayBoth(t, p, m, strings.ReplaceAll(s, "{aux}", pureAux), strings.ReplaceAll(s, "{aux}", mattnAux))
				}
			}
			replay(pureDB, mattnDB, attachTempTxnScript)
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
			replay(p, m, attachTempTxnReopen)
		})
	}
}

// TestAttachTempTransactionTx is the same through database/sql's Tx, with a
// statement left open over the TEMP table while the attachment is written.
func TestAttachTempTransactionTx(t *testing.T) {
	for _, onDisk := range []bool{false, true} {
		t.Run(fmt.Sprintf("disk=%v", onDisk), func(t *testing.T) {
			pureDB, mattnDB, purePath, mattnPath := openPair(t, "tx")
			pureDB.SetMaxOpenConns(1)
			mattnDB.SetMaxOpenConns(1)
			pureAux, mattnAux := "':memory:'", "':memory:'"
			if onDisk {
				pureAux = "'" + filepath.Join(filepath.Dir(purePath), "aux.pure") + "'"
				mattnAux = "'" + filepath.Join(filepath.Dir(mattnPath), "aux.mattn") + "'"
			}
			type side struct {
				db  *sql.DB
				aux string
			}
			for _, sd := range []side{{pureDB, pureAux}, {mattnDB, mattnAux}} {
				for _, s := range []string{
					`ATTACH ` + sd.aux + ` AS m2`,
					`CREATE TABLE m2.z(a)`,
					`CREATE TEMP TABLE q(x)`,
					`INSERT INTO q VALUES(1), (2), (3)`,
				} {
					if _, err := sd.db.Exec(s); err != nil {
						t.Fatalf("%s: %v", s, err)
					}
				}
			}
			run := func(db *sql.DB, commit bool) error {
				tx, err := db.Begin()
				if err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO q VALUES(4)`); err != nil {
					return err
				}
				rows, err := tx.Query(`SELECT x FROM q ORDER BY x`)
				if err != nil {
					return err
				}
				for rows.Next() {
					var x int
					if err := rows.Scan(&x); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO m2.z VALUES(?)`, x*10); err != nil {
						return err
					}
				}
				if err := rows.Close(); err != nil {
					return err
				}
				if _, err := tx.Exec(`DELETE FROM q WHERE x = 1`); err != nil {
					return err
				}
				if commit {
					return tx.Commit()
				}
				return tx.Rollback()
			}
			for _, commit := range []bool{false, true} {
				pErr, mErr := run(pureDB, commit), run(mattnDB, commit)
				if (pErr == nil) != (mErr == nil) {
					t.Fatalf("commit=%v\n  pure:  %v\n  mattn: %v", commit, pErr, mErr)
				}
				for _, q := range []string{`SELECT x FROM q ORDER BY x`, `SELECT a FROM m2.z ORDER BY a`} {
					replayBoth(t, pureDB, mattnDB, q, q)
				}
			}
		})
	}
}
