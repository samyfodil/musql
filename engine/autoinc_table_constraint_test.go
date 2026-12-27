package engine

import (
	"strings"
	"testing"
)

// TestAutoincTableConstraintBoundary verifies that AUTOINCREMENT with DESC or
// COLLATE orderings correctly declines.
func TestAutoincTableConstraintBoundary(t *testing.T) {
	db, err := Create(t.TempDir() + "/x.musq")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range []string{
		"CREATE TABLE bad3(x INTEGER, PRIMARY KEY(x DESC AUTOINCREMENT))",
		"CREATE TABLE bad7(x INTEGER, PRIMARY KEY(x COLLATE BINARY AUTOINCREMENT))",
	} {
		if err := db.Exec(s); err == nil || !strings.Contains(err.Error(), "not supported by this write path") {
			t.Errorf("%q: want the unpinned-semantics decline, got %v", s, err)
		}
	}
	// A quoted "autoincrement" is no keyword: naming no column it is a string
	// (the double-quoted-string rule), which a key constraint refuses.
	if err := db.Exec(`CREATE TABLE q(x INTEGER, PRIMARY KEY(x, "autoincrement"))`); err == nil ||
		!strings.Contains(err.Error(), "expressions prohibited") {
		t.Errorf("quoted autoincrement: want the expressions-prohibited error, got %v", err)
	}
}
