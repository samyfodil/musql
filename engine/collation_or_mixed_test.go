package engine

import (
	"fmt"
	"strings"
	"testing"
)

// TestCollationOrMixedTerms pins C SQLite 3.53.3's answers for an OR that
// holds a cross-table equality over a declared collation next to a term that
// keeps it from becoming an IN. Each term compares under its own collation.
func TestCollationOrMixedTerms(t *testing.T) {
	setup := []string{
		"CREATE TABLE ti(id INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, x TEXT)",
		"CREATE TABLE sm(k INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE)",
		"INSERT INTO ti VALUES (1,'a','A'),(2,'b','t4'),(3,'A','a'),(4,'c','B'),(5,'b','T9')",
		"INSERT INTO sm VALUES (1,'a'),(2,'B'),(3,'c')",
	}
	cases := []struct{ q, want string }{
		{"SELECT count(*) FROM sm JOIN ti ON ti.n=sm.n WHERE ti.x=sm.n OR ti.x>'T3'", "3"},
		{"SELECT sm.k, ti.id FROM sm JOIN ti ON ti.n=sm.n WHERE ti.x=sm.n OR ti.x>'T3' ORDER BY 1,2", "1|3 2|2 2|5"},
		{"SELECT sm.k, ti.id FROM sm, ti WHERE ti.x=sm.n OR ti.id>4 ORDER BY 1,2", "1|3 1|5 2|4 2|5 3|5"},
		// sm.n on the left makes the equality NOCASE.
		{"SELECT sm.k, ti.id FROM sm, ti WHERE sm.n=ti.x OR ti.id>4 ORDER BY 1,2", "1|1 1|3 1|5 2|4 2|5 3|5"},
		{"SELECT sm.k, ti.id FROM sm, ti WHERE ti.x=sm.n OR ti.id=4 ORDER BY 1,2", "1|3 1|4 2|4 3|4"},
		{"SELECT sm.k, ti.id FROM sm, ti WHERE ti.x=sm.n OR ti.rowid=4 ORDER BY 1,2", "1|3 1|4 2|4 3|4"},
		{"SELECT sm.k, ti.id FROM sm, ti WHERE ti.x=sm.n OR sm.k IN (2) ORDER BY 1,2", "1|3 2|1 2|2 2|3 2|4 2|5"},
		{"SELECT sm.k, ti.id FROM sm, ti WHERE ti.x=sm.n OR (ti.id>4 AND sm.k<3) ORDER BY 1,2", "1|3 1|5 2|4 2|5"},
		{"SELECT sm.k, ti.id FROM sm LEFT JOIN ti ON ti.n=sm.n WHERE sm.n=ti.x OR ti.x LIKE 't%' ORDER BY 1,2", "1|1 1|3 2|2 2|5"},
	}
	for _, indexed := range []bool{false, true} {
		for _, jitOn := range []bool{true, false} {
			t.Run(fmt.Sprintf("indexed=%v/jit=%v", indexed, jitOn), func(t *testing.T) {
				defer restoreEnvConfig()
				if !jitOn {
					Configure(WithoutJIT())
				}
				db, err := Create(t.TempDir() + "/x.musq")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				stmts := setup
				if indexed {
					stmts = append(stmts[:len(stmts):len(stmts)], "CREATE INDEX ti_x ON ti(x)", "CREATE INDEX sm_n ON sm(n)")
				}
				for _, s := range stmts {
					if err := db.Exec(s); err != nil {
						t.Fatalf("setup %q: %v", s, err)
					}
				}
				pg, err := db.SnapshotPager()
				if err != nil {
					t.Fatal(err)
				}
				defer pg.Close()
				for _, c := range cases {
					_, rows, err := pg.QueryArgs(c.q, nil)
					if err != nil {
						t.Errorf("%s: %v", c.q, err)
						continue
					}
					var out []string
					for _, r := range rows {
						var cells []string
						for _, v := range r {
							cells = append(cells, fmt.Sprint(v.I))
						}
						out = append(out, strings.Join(cells, "|"))
					}
					if got := strings.Join(out, " "); got != c.want {
						t.Errorf("%s\n  got  %s\n  want %s", c.q, got, c.want)
					}
				}
			})
		}
	}
}
