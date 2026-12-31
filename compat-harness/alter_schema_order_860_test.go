package compat

import (
	"fmt"
	"strings"
	"testing"
)

// ALTER TABLE reports the first object in schema order that fails to re-parse,
// whatever the failure, main's before temp's (#860).
func TestAlterSchemaOrder860(t *testing.T) {
	objects := map[string]string{
		"starView":    "CREATE VIEW vstar AS SELECT j.* FROM x JOIN (u JOIN t ON u.a=t.v) AS j",
		"tableView":   "CREATE VIEW vtab AS SELECT * FROM gone",
		"colView":     "CREATE VIEW vcol AS SELECT q FROM s",
		"tableTrig":   "CREATE TRIGGER rtab AFTER INSERT ON t BEGIN INSERT INTO gone VALUES(1); END",
		"colTrig":     "CREATE TRIGGER rcol AFTER INSERT ON t BEGIN SELECT q FROM s; END",
		"tempView":    "CREATE TEMP VIEW wtab AS SELECT * FROM gone",
		"tempTrig":    "CREATE TEMP TRIGGER wcol AFTER INSERT ON t BEGIN SELECT q FROM s; END",
		"afterView":   "CREATE VIEW vafter AS SELECT c FROM va",
		"afterTrig":   "CREATE TRIGGER rafter INSTEAD OF INSERT ON va BEGIN SELECT new.c; END",
		"afterTemp":   "CREATE TEMP VIEW wafter AS SELECT c FROM va",
		"healthyView": "CREATE VIEW vok AS SELECT * FROM t",
	}
	alters := []string{
		"ALTER TABLE a RENAME TO a2",
		"ALTER TABLE a RENAME COLUMN c TO z",
		"ALTER TABLE a DROP COLUMN c",
		"ALTER TABLE a ADD COLUMN n",
	}
	// Column errors come before the schema re-check.
	missingColumn := []string{
		"ALTER TABLE a DROP COLUMN nope",
		"ALTER TABLE a RENAME COLUMN nope TO z",
	}
	names := []string{"starView", "tableView", "colView", "tableTrig", "colTrig",
		"tempView", "tempTrig", "afterView", "afterTrig", "afterTemp", "healthyView"}
	for _, legacy := range []int{0, 1} {
		for _, first := range names {
			for _, second := range names {
				if first == second {
					continue
				}
				run := alters
				if first == "tableView" {
					run = append(missingColumn, alters...)
				}
				for _, alter := range run {
					pureDB, mattnDB, _, _ := openPair(t, "order860")
					pureDB.SetMaxOpenConns(1)
					mattnDB.SetMaxOpenConns(1)
					for _, q := range []string{
						"PRAGMA synchronous=OFF",
						"CREATE TABLE a(c,d)", "CREATE VIEW va AS SELECT * FROM a",
						"CREATE TABLE t(v,w)", "CREATE TABLE u(a)", "CREATE TABLE x(b)",
						"CREATE TABLE gone(g)", "CREATE TABLE s(p,q)",
						objects[first], objects[second],
						"DROP TABLE gone", "DROP TABLE s", "CREATE TABLE s(p)",
						fmt.Sprintf("PRAGMA legacy_alter_table=%d", legacy),
						alter,
						"SELECT group_concat(sql) FROM sqlite_schema",
					} {
						var p, m string
						_, perr := pureDB.Exec(q)
						_, merr := mattnDB.Exec(q)
						if perr != nil {
							p = perr.Error()
						}
						if merr != nil {
							m = merr.Error()
						}
						// Under legacy C checks nothing after the rewrite; musql still
						// refuses a column change that leaves an object broken.
						if legacy == 1 && q == alter && m == "" && p != "" &&
							(strings.HasPrefix(first, "after") || strings.HasPrefix(second, "after")) {
							break
						}
						if p != m {
							t.Errorf("legacy=%d %s then %s: %s:\n musql %q\n     C %q", legacy, first, second, q, p, m)
						}
					}
					pureDB.Close()
					mattnDB.Close()
				}
			}
		}
	}
}

// A view whose miss only the compile finds: over a broken view, or in a
// subquery, ahead of the broken view recreated after it.
func TestAlterViewOverBrokenView860(t *testing.T) {
	for _, outer := range []string{
		"VIEW v2 AS SELECT * FROM v1",
		"VIEW v2 AS SELECT (SELECT g FROM gone) FROM t",
		"TEMP VIEW v2 AS SELECT (SELECT g FROM gone) FROM t",
	} {
		pureDB, mattnDB, _, _ := openPair(t, "over860")
		pureDB.SetMaxOpenConns(1)
		mattnDB.SetMaxOpenConns(1)
		for _, q := range []string{
			"CREATE TABLE t(v,w)", "CREATE TABLE x(b)", "CREATE TABLE gone(g)",
			"CREATE VIEW v1 AS SELECT * FROM gone", "CREATE " + outer,
			"DROP VIEW v1", "CREATE VIEW v1 AS SELECT * FROM gone", "DROP TABLE gone",
			"ALTER TABLE x RENAME TO x2",
		} {
			_, perr := pureDB.Exec(q)
			_, merr := mattnDB.Exec(q)
			if fmt.Sprint(perr) != fmt.Sprint(merr) {
				t.Errorf("%s / %s:\n musql %v\n     C %v", outer, q, perr, merr)
			}
		}
	}
}
