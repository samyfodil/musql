package compat

import (
	"database/sql"
	"fmt"
	"math"
	"testing"

	"github.com/samyfodil/musql/driver"
)

// TestDeltaEqSeekDriver: equality seeks and joins over a table whose recent
// rows sit in the delta log, where musql answers from per-value buckets once
// enough seeks have walked the log, against C SQLite. Every probe runs three
// times so the walk, the build and the bucket read are each compared, and a
// second connection commits between rounds so a bucket built before its
// commit is never read after it.
func TestDeltaEqSeekDriver(t *testing.T) {
	pureDB, mattnDB, purePath, mattnPath := openPair(t, "deltaeq")
	pureDB.SetMaxOpenConns(1)
	mattnDB.SetMaxOpenConns(1)
	for _, s := range []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, k, n INTEGER, s TEXT COLLATE NOCASE)`,
		`CREATE INDEX tk ON t(k)`,
		`CREATE INDEX tn ON t(n)`,
		`CREATE INDEX ts ON t(s)`,
		`WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM c WHERE i < 499)
		 INSERT INTO t SELECT i, 'v' || (i % 50), i % 7, 'S' || (i % 9) FROM c`,
		`VACUUM`,
	} {
		execBoth(t, pureDB, mattnDB, "setup", s)
	}
	vals := []string{`5`, `5.0`, `5.5`, `'5'`, `' 5'`, `'abc'`, `'ABC'`, `'abc  '`, `'K'`, `'k'`, `X'616263'`, `NULL`,
		`'v3'`, `'V3'`, `-0.0`, `0`, `9e999`, `-9e999`, `'inf'`, `9223372036854775807`, `9223372036854775807.0`, `'s3'`}
	for i := range 400 {
		v := vals[i%len(vals)]
		execBoth(t, pureDB, mattnDB, "delta", fmt.Sprintf(`INSERT INTO t VALUES(%d, %s, %d, %s)`, 1000+i, v, i%5, v))
	}
	execBoth(t, pureDB, mattnDB, "delta", `UPDATE t SET k = 'abc', s = 'ABC' WHERE id % 31 = 0`)
	execBoth(t, pureDB, mattnDB, "delta", `DELETE FROM t WHERE id % 29 = 0`)

	pure2, err := sql.Open(driver.DriverName, purePath)
	if err != nil {
		t.Fatal(err)
	}
	defer pure2.Close()
	mattn2, err := sql.Open("sqlite3", mattnPath)
	if err != nil {
		t.Fatal(err)
	}
	defer mattn2.Close()

	probes := []any{int64(5), 5.0, 5.5, "5", " 5", "abc", "ABC ", "Abc", "k", "v3", "V3", []byte("abc"), nil, int64(0), 0.0,
		math.Inf(1), math.Inf(-1), "inf", int64(math.MaxInt64), float64(math.MaxInt64), int64(3), "s3", "S3"}
	queries := []string{
		`SELECT id FROM t WHERE k = ? ORDER BY id`,
		`SELECT id FROM t WHERE k = ? COLLATE NOCASE ORDER BY id`,
		`SELECT id FROM t WHERE n = ? ORDER BY id`,
		`SELECT id FROM t WHERE s = ? ORDER BY id`,
		`SELECT id FROM t WHERE +k = ? ORDER BY id`,
		`SELECT count(*), sum(b.id) FROM t a JOIN t b ON b.k = a.k WHERE a.k = ?`,
	}
	for round := range 3 {
		for _, q := range queries {
			for _, p := range probes {
				for rep := range 3 {
					queryBoth(t, pureDB, mattnDB, fmt.Sprintf("round %d rep %d %v", round, rep, p), q, p)
				}
			}
		}
		for _, q := range []string{
			`SELECT count(*), sum(a.id + b.id) FROM t a JOIN t b ON b.k = a.k`,
			`SELECT count(*), sum(a.id + b.id) FROM t a JOIN t b ON b.s = a.s`,
			`SELECT count(*), sum(a.id + b.id) FROM t a JOIN t b ON b.n = a.k`,
		} {
			queryBoth(t, pureDB, mattnDB, fmt.Sprintf("round %d join", round), q)
		}
		v := vals[round*7%len(vals)]
		for _, s := range []string{
			fmt.Sprintf(`INSERT INTO t VALUES(%d, %s, 3, %s)`, 5000+round, v, v),
			fmt.Sprintf(`UPDATE t SET k = 5, s = 'v3' WHERE id = %d`, 1001+round),
			fmt.Sprintf(`DELETE FROM t WHERE id = %d`, 1003+round*11),
		} {
			execBoth(t, pure2, mattn2, fmt.Sprintf("round %d writer", round), s)
		}
	}
}
