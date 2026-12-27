package driver_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	_ "github.com/samyfodil/musql/driver"
)

func TestAttachedPragma(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	for _, q := range []string{
		"ATTACH '" + filepath.Join(dir, "aux.db") + "' AS aux",
		"CREATE TABLE aux.t(x)",
		"PRAGMA aux.user_version=7",
		"PRAGMA aux.journal_mode=truncate",
	} {
		if _, err := conn.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for q, want := range map[string]string{
		"PRAGMA aux.schema_version": "1",
		"PRAGMA aux.user_version":   "7",
		"PRAGMA user_version":       "0",
		"PRAGMA aux.page_size":      "4096",
		"PRAGMA aux.auto_vacuum":    "0",
		"PRAGMA aux.journal_mode":   "truncate",
		"PRAGMA journal_mode":       "delete",
	} {
		var got any
		if err := conn.QueryRowContext(t.Context(), q).Scan(&got); err != nil {
			t.Errorf("%s: %v", q, err)
		} else if fmt.Sprint(got) != want {
			t.Errorf("%s = %v, want %s", q, got, want)
		}
	}
	// No pages to count: an error, never main's answer or a made-up one.
	for _, q := range []string{"PRAGMA aux.page_count", "PRAGMA aux.freelist_count"} {
		var got any
		if err := conn.QueryRowContext(t.Context(), q).Scan(&got); err == nil {
			t.Errorf("%s = %v, want an error", q, got)
		}
	}
}
