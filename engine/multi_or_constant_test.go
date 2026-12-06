package engine

import (
	"fmt"
	"strings"
	"testing"
)

func TestMultiOrPropagatedConstant(t *testing.T) {
	setup := []string{
		"CREATE TABLE ti(id INTEGER PRIMARY KEY, n TEXT, x TEXT)",
		"CREATE TABLE sm(k INTEGER PRIMARY KEY, n TEXT)",
		"INSERT INTO ti VALUES (1,'a','A'),(2,'b','t4'),(3,'A','a'),(4,'c','B'),(5,'b','T9')",
		"INSERT INTO sm VALUES (1,'a'),(2,'B'),(3,'c')",
		"CREATE INDEX ti_x ON ti(x)",
		"CREATE INDEX sm_n ON sm(n)",
		"CREATE INDEX ti_n ON ti(n)",
	}
	for _, q := range []string{
		"SELECT sm.k, ti.id FROM sm, ti WHERE (ti.x=sm.n OR ti.n=sm.n) AND sm.n='a'",
		"SELECT sm.k, ti.id FROM ti, sm WHERE (ti.x=sm.n OR ti.n=sm.n) AND sm.n='a'",
	} {
		got, err := multiOrRows(t, setup, q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
		} else if got != "1|3 1|1" {
			t.Errorf("%s\n  got  %s\n  want 1|3 1|1", q, got)
		}
	}
}

// multiOrRows runs query after setup and returns its rows, cells joined by "|"
// and rows by a space.
func multiOrRows(t *testing.T, setup []string, query string) (string, error) {
	t.Helper()
	db, err := Create(t.TempDir() + "/x.musq")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range setup {
		if err := db.Exec(s); err != nil {
			t.Fatalf("setup %q: %v", s, err)
		}
	}
	pg, err := db.SnapshotPager()
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	_, rows, err := pg.QueryArgs(query, nil)
	if err != nil {
		return "", err
	}
	var out []string
	for _, r := range rows {
		var cells []string
		for _, v := range r {
			switch v.Typ {
			case Null:
				cells = append(cells, "NULL")
			case Text:
				cells = append(cells, string(v.S))
			default:
				cells = append(cells, fmt.Sprint(v.I))
			}
		}
		out = append(out, strings.Join(cells, "|"))
	}
	return strings.Join(out, " "), nil
}
