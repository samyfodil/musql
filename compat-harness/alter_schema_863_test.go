package compat

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// ALTER TABLE re-checks TEMP triggers as it does main ones, and a view or
// trigger reading a schema table or a table-valued function still resolves
// (#863).
func TestAlterSchema863(t *testing.T) {
	var objects []string
	for _, temp := range []string{"", "TEMP "} {
		objects = append(objects,
			"CREATE "+temp+"TRIGGER tx AFTER INSERT ON x BEGIN SELECT 1 WHERE 1 IN (SELECT g FROM gone); END",
			"CREATE "+temp+"TRIGGER ty AFTER INSERT ON y BEGIN SELECT 1 WHERE 1 IN (SELECT g FROM gone); END",
			"CREATE "+temp+"TRIGGER tf AFTER INSERT ON y BEGIN INSERT INTO y SELECT g FROM gone; END",
			"CREATE "+temp+"TRIGGER tw AFTER INSERT ON x WHEN new.b IN (SELECT g FROM gone) BEGIN SELECT 1; END",
			"CREATE "+temp+"TRIGGER tc AFTER INSERT ON y BEGIN SELECT nope FROM y; END",
			"CREATE "+temp+"VIEW vi AS SELECT b FROM x WHERE b IN (SELECT g FROM gone)",
			"CREATE "+temp+"VIEW vf AS SELECT * FROM gone",
			"CREATE "+temp+"VIEW vs AS SELECT name FROM sqlite_schema",
			"CREATE "+temp+"VIEW vm AS SELECT name FROM sqlite_master WHERE name IN (SELECT name FROM sqlite_schema)",
			"CREATE "+temp+"VIEW vt AS SELECT name FROM sqlite_temp_schema",
			"CREATE "+temp+"VIEW vl AS SELECT name FROM pragma_table_list",
			"CREATE "+temp+"VIEW vp AS SELECT name FROM pragma_table_info('x') JOIN x",
			"CREATE "+temp+"VIEW vj AS SELECT value FROM json_each('[1,2]')",
			"CREATE "+temp+"TRIGGER ts AFTER INSERT ON x BEGIN SELECT name FROM sqlite_schema; END",
			"CREATE "+temp+"TRIGGER tl AFTER INSERT ON y BEGIN INSERT INTO y SELECT name FROM pragma_table_list; END",
			"CREATE "+temp+"TRIGGER tm AFTER INSERT ON y BEGIN SELECT 1 WHERE 1 IN (SELECT name FROM sqlite_master); END",
			"CREATE "+temp+"TRIGGER ti AFTER INSERT ON x BEGIN INSERT INTO gone VALUES(1); END",
			"CREATE "+temp+"TRIGGER tn AFTER INSERT ON x BEGIN SELECT nope FROM y; END",
			"CREATE "+temp+"TRIGGER tr AFTER INSERT ON y BEGIN SELECT b, c FROM x; END",
			"CREATE "+temp+"TRIGGER ta AFTER INSERT ON x BEGIN SELECT 1 WHERE 1 IN (SELECT g FROM at); END",
			"CREATE "+temp+"VIEW va AS SELECT g FROM at",
		)
	}
	alters := []string{
		"ALTER TABLE x RENAME TO x2",
		"ALTER TABLE x RENAME COLUMN b TO bb",
		"ALTER TABLE x DROP COLUMN c",
	}
	for _, tempX := range []string{"", "TEMP "} {
		for _, obj := range objects {
			for _, legacy := range []int{0, 1} {
				pureDB, mattnDB, _, _ := openPair(t, "schema863")
				pureDB.SetMaxOpenConns(1)
				mattnDB.SetMaxOpenConns(1)
				label := fmt.Sprintf("TABLE %sx / %s / legacy=%d", tempX, obj, legacy)
				both := func(q string) {
					_, perr := pureDB.Exec(q)
					_, merr := mattnDB.Exec(q)
					if fmt.Sprint(perr) != fmt.Sprint(merr) {
						t.Errorf("%s: %s:\n musql %v\n     C %v", label, q, perr, merr)
					}
				}
				for _, q := range []string{
					"PRAGMA synchronous=OFF", "ATTACH ':memory:' AS aux", "CREATE TABLE aux.at(g)",
					"CREATE " + tempX + "TABLE x(b,c)", "CREATE TABLE y(k)", "CREATE TABLE gone(g)",
					obj, "DROP TABLE gone",
					fmt.Sprintf("PRAGMA legacy_alter_table=%d", legacy),
				} {
					both(q)
				}
				for _, alter := range alters {
					both("BEGIN")
					_, perr := pureDB.Exec(alter)
					_, merr := mattnDB.Exec(alter)
					// Under legacy C checks nothing after the rewrite; musql still
					// refuses a column change that leaves an object broken (#860).
					if legacy == 1 && merr == nil && perr != nil && strings.Contains(perr.Error(), " after ") {
						both("ROLLBACK")
						continue
					}
					if fmt.Sprint(perr) != fmt.Sprint(merr) {
						t.Errorf("%s: %s:\n musql %v\n     C %v", label, alter, perr, merr)
					}
					for _, q := range []string{
						"SELECT group_concat(sql, char(10)) FROM sqlite_schema",
						"SELECT group_concat(sql, char(10)) FROM sqlite_temp_schema",
					} {
						p, m := schema863Text(pureDB, q), schema863Text(mattnDB, q)
						if p != m {
							t.Errorf("%s / %s: %s:\n musql %s\n     C %s", label, alter, q, p, m)
						}
					}
					both("ROLLBACK")
				}
				pureDB.Close()
				mattnDB.Close()
			}
		}
	}
}

// ALTER TABLE of an attached table re-checks TEMP triggers against every
// database of the connection: a missing table or column anywhere in the body
// refuses it, a body reading or writing main or the attachment does not (#863).
func TestAlterAttachedSchema863(t *testing.T) {
	bodies := []string{
		"WHEN 1 IN (SELECT g FROM gone) BEGIN SELECT 1; END",
		"BEGIN SELECT 1 WHERE 1 IN (SELECT g FROM gone); END",
		"BEGIN SELECT 1 WHERE 1 IN (SELECT g FROM main.gone); END",
		"BEGIN SELECT 1 FROM main.at; END",
		"BEGIN INSERT INTO y SELECT g FROM gone; END",
		"BEGIN INSERT INTO y SELECT 1 WHERE 1 IN (SELECT g FROM gone); END",
		"BEGIN INSERT INTO y VALUES((SELECT g FROM gone)); END",
		"BEGIN INSERT INTO gone VALUES(1); END",
		"BEGIN INSERT INTO at SELECT 1 WHERE 1 IN (SELECT g FROM gone); END",
		"BEGIN UPDATE y SET k = (SELECT g FROM gone); END",
		"BEGIN DELETE FROM y WHERE k IN (SELECT g FROM gone); END",
		"BEGIN DELETE FROM y WHERE nope; END",
		"BEGIN SELECT 1 WHERE 1 IN (SELECT nope FROM y); END",
		"BEGIN SELECT 1 WHERE 1 IN (SELECT b FROM s); END",
		"WHEN 1 IN (SELECT k FROM y) BEGIN SELECT 1; END",
		"BEGIN SELECT 1 WHERE 1 IN (SELECT g FROM at); END",
		"BEGIN SELECT 1 WHERE 1 IN (SELECT g FROM aux.at); END",
		"BEGIN INSERT INTO y SELECT b FROM aux.s WHERE a = new.rowid; END",
		"BEGIN UPDATE y SET k = (SELECT b FROM s WHERE a = new.rowid); END",
		"BEGIN UPDATE at SET g = (SELECT b FROM s) WHERE g IN (SELECT k FROM y); END",
		"BEGIN INSERT INTO at(g) VALUES((SELECT b FROM s)); END",
		"BEGIN INSERT INTO y VALUES(1) ON CONFLICT DO NOTHING; END",
		"BEGIN INSERT INTO y VALUES((SELECT g FROM gone)) ON CONFLICT DO NOTHING; END",
		"BEGIN INSERT INTO y VALUES(1) ON CONFLICT(k) DO NOTHING; END",
		"BEGIN INSERT INTO y VALUES(1) ON CONFLICT(nope) DO NOTHING; END",
	}
	alters := []string{
		"ALTER TABLE aux.s RENAME TO s2",
		"ALTER TABLE aux.s RENAME COLUMN b TO bb",
		"ALTER TABLE aux.s DROP COLUMN b",
	}
	for _, on := range []string{"d", "y"} {
		for _, body := range bodies {
			for _, alter := range alters {
				pureDB, mattnDB, _, _ := openPair(t, "attached863")
				pureDB.SetMaxOpenConns(1)
				mattnDB.SetMaxOpenConns(1)
				label := fmt.Sprintf("ON %s / %s", on, body)
				for _, q := range []string{
					"ATTACH ':memory:' AS aux", "CREATE TABLE aux.s(a,b)", "CREATE TABLE aux.at(g)",
					"CREATE TEMP TABLE d(x)", "CREATE TABLE y(k)", "CREATE TABLE gone(g)",
					"CREATE TEMP TRIGGER tt AFTER INSERT ON " + on + " " + body, "DROP TABLE gone", alter,
				} {
					_, perr := pureDB.Exec(q)
					_, merr := mattnDB.Exec(q)
					if fmt.Sprint(perr) != fmt.Sprint(merr) {
						t.Errorf("%s: %s:\n musql %v\n     C %v", label, q, perr, merr)
					}
				}
				for _, q := range []string{
					"SELECT group_concat(sql, char(10)) FROM aux.sqlite_schema",
					"SELECT group_concat(sql, char(10)) FROM sqlite_temp_schema",
				} {
					if p, m := schema863Text(pureDB, q), schema863Text(mattnDB, q); p != m {
						t.Errorf("%s / %s: %s:\n musql %s\n     C %s", label, alter, q, p, m)
					}
				}
				pureDB.Close()
				mattnDB.Close()
			}
		}
	}
}

// A trigger reading a table-valued function fires (#863).
func TestTriggerReadsTableFunction863(t *testing.T) {
	pureDB, mattnDB, _, _ := openPair(t, "tvf863")
	pureDB.SetMaxOpenConns(1)
	mattnDB.SetMaxOpenConns(1)
	for _, q := range []string{
		"CREATE TABLE y(k)", "CREATE TABLE z(k)",
		"CREATE TRIGGER tl AFTER INSERT ON y BEGIN INSERT INTO z SELECT name FROM pragma_table_list WHERE schema='main'; END",
		"CREATE TEMP TRIGGER tj AFTER INSERT ON y BEGIN INSERT INTO z SELECT value FROM json_each('[7,8]'); END",
		"INSERT INTO y VALUES(1)",
	} {
		_, perr := pureDB.Exec(q)
		_, merr := mattnDB.Exec(q)
		if fmt.Sprint(perr) != fmt.Sprint(merr) {
			t.Errorf("%s:\n musql %v\n     C %v", q, perr, merr)
		}
	}
	q := "SELECT group_concat(k, ',') FROM (SELECT k FROM z ORDER BY k)"
	if p, m := schema863Text(pureDB, q), schema863Text(mattnDB, q); p != m {
		t.Errorf("%s:\n musql %s\n     C %s", q, p, m)
	}
}

func schema863Text(db *sql.DB, q string) string {
	var s sql.NullString
	if err := db.QueryRow(q).Scan(&s); err != nil {
		return "error: " + err.Error()
	}
	return strings.TrimSpace(s.String)
}
