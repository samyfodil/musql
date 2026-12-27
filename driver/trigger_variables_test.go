package driver

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestTriggerCannotUseVariables(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t(a)`); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`SELECT ?`, `SELECT ?2`, `SELECT :a`, `SELECT @a`, `DELETE FROM t WHERE a=$a`} {
		_, err := db.Exec(`CREATE TRIGGER tr AFTER INSERT ON t BEGIN ` + body + `; END`)
		if err == nil || !strings.HasSuffix(err.Error(), "trigger cannot use variables") {
			t.Errorf("%s: %v", body, err)
		}
	}
}
