package driver_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	_ "github.com/samyfodil/musql/driver"
)

// TestAttachMainFileUnderAlias: main's own file attached under a second name
// shares main's session, and a statement run through that name leaves main
// named as it was (#755). C SQLite 3.53.3 answers each step as listed.
func TestAttachMainFileUnderAlias(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "main.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, s := range []struct{ q, want string }{
		{"CREATE TABLE m(x)", ""},
		{"ATTACH '" + path + "' AS al", ""},
		{"PRAGMA al.journal_mode=delete", "delete"},
		{"PRAGMA main.journal_mode", "delete"},
		{"SELECT count(*) FROM main.m", "0"},
		{"INSERT INTO al.m VALUES(1)", ""},
		{"SELECT count(*) FROM m", "1"},
		{"SELECT count(*) FROM main.m", "1"},
		{"PRAGMA al.user_version=3", ""},
		{"PRAGMA main.user_version", "3"},
		{"INSERT INTO main.m VALUES(2)", ""},
		{"SELECT group_concat(x) FROM al.m", "1,2"},
		{"PRAGMA journal_mode", "delete"},
		{"SELECT name FROM pragma_database_list ORDER BY seq", "main"},
	} {
		if s.want == "" {
			if _, err := conn.ExecContext(t.Context(), s.q); err != nil {
				t.Errorf("%s: %v", s.q, err)
			}
			continue
		}
		var got any
		if err := conn.QueryRowContext(t.Context(), s.q).Scan(&got); err != nil {
			t.Errorf("%s: %v", s.q, err)
		} else if fmt.Sprint(got) != s.want {
			t.Errorf("%s = %v, want %s", s.q, got, s.want)
		}
	}
}
