package driver_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// A COMMIT that main refuses -- another connection holds its lock, or
// committed to it while the transaction was open -- commits none of the
// databases, and the TEMP rows the transaction wrote do not come back. An
// attachment cannot refuse: the transaction holds its lock from its first write
// (TestAttachWriteLock).
func TestAttachTempCommitRefused(t *testing.T) {
	for _, tc := range []struct{ name string }{
		{"single-busy"},
		{"main-busy"},
		{"main-stale"},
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
			b := openOne(t, paths["main"])
			execAll(t, b, `PRAGMA busy_timeout = 50`)
			if strings.HasSuffix(tc.name, "busy") {
				execAll(t, b, `BEGIN IMMEDIATE`, `INSERT INTO t VALUES(99)`)
			} else {
				execAll(t, b, `INSERT INTO t VALUES(99)`)
			}
			if _, err := a.Exec(`COMMIT`); err == nil {
				t.Fatal("COMMIT succeeded")
			}
			if strings.HasSuffix(tc.name, "busy") {
				execAll(t, b, `COMMIT`)
			}
			execAll(t, a, `INSERT INTO t VALUES(7)`)
			want := map[string]string{`SELECT group_concat(x) FROM q`: "", `SELECT group_concat(x) FROM t`: "99,7"}
			if !single {
				want[`SELECT group_concat(a) FROM m2.z`] = ""
			}
			for q, w := range want {
				if got := concat(t, a, q); got != w {
					t.Errorf("%s = %q, want %q", q, got, w)
				}
			}
		})
	}
}
