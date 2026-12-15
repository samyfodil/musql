package driver_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// A COMMIT that one database refuses -- another connection holds its lock, or
// committed to it while the transaction was open -- commits none of them, and
// the TEMP rows the transaction wrote do not come back.
func TestAttachTempCommitRefused(t *testing.T) {
	for _, tc := range []struct{ name, other, table string }{
		{"single-busy", "main", "t"},
		{"main-busy", "main", "t"},
		{"aux-busy", "aux", "z"},
		{"main-stale", "main", "t"},
		{"aux-stale", "aux", "z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			paths := map[string]string{"main": filepath.Join(dir, "main.db"), "aux": filepath.Join(dir, "aux.db")}
			single := strings.HasPrefix(tc.name, "single")
			a := openOne(t, paths["main"])
			execAll(t, a, `PRAGMA busy_timeout = 50`, `CREATE TABLE t(x)`, `CREATE TEMP TABLE q(x)`)
			if !single {
				execAll(t, a, `ATTACH '`+paths["aux"]+`' AS m2`, `CREATE TABLE m2.z(a)`)
			}
			execAll(t, a, `BEGIN`, `INSERT INTO q VALUES(1)`, `INSERT INTO t VALUES(1)`)
			if !single {
				execAll(t, a, `INSERT INTO m2.z VALUES(1)`)
			}
			b := openOne(t, paths[tc.other])
			execAll(t, b, `PRAGMA busy_timeout = 50`)
			if strings.HasSuffix(tc.name, "busy") {
				execAll(t, b, `BEGIN IMMEDIATE`, `INSERT INTO `+tc.table+` VALUES(99)`)
			} else {
				execAll(t, b, `INSERT INTO `+tc.table+` VALUES(99)`)
			}
			if _, err := a.Exec(`COMMIT`); err == nil {
				t.Fatal("COMMIT succeeded")
			}
			if strings.HasSuffix(tc.name, "busy") {
				execAll(t, b, `COMMIT`)
			}
			execAll(t, a, `INSERT INTO t VALUES(7)`)
			want := map[string]string{`SELECT group_concat(x) FROM q`: "", `SELECT group_concat(x) FROM t`: "7"}
			if tc.other == "main" {
				want[`SELECT group_concat(x) FROM t`] = "99,7"
			}
			if !single {
				want[`SELECT group_concat(a) FROM m2.z`] = ""
				if tc.other == "aux" {
					want[`SELECT group_concat(a) FROM m2.z`] = "99"
				}
			}
			for q, w := range want {
				if got := concat(t, a, q); got != w {
					t.Errorf("%s = %q, want %q", q, got, w)
				}
			}
		})
	}
}
