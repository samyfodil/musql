package engine

import (
	"fmt"
	"strings"
	"testing"
)

// orPlanRows runs query after setup and returns its rows, cells joined by "|"
// and rows by a space.
func orPlanRows(t *testing.T, setup []string, query string) (string, error) {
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

// TestCollationOrPlanBoundary pins C SQLite 3.53.3's answers for an OR of
// cross-table equalities over a declared collation in the shapes that used to
// be declined: whether the rows are the IN's (compared under tb.c's BINARY) or
// each term's (NOCASE, from ta) is read off C's plan (collationOrByPlan). A
// window query, whose plan is not asked, is still declined.
func TestCollationOrPlanBoundary(t *testing.T) {
	base := []string{
		"CREATE TABLE ta(a TEXT COLLATE NOCASE, b TEXT COLLATE NOCASE)",
		"INSERT INTO ta VALUES('AAA','BBB'),('aaa','ccc'),('x','Bbb')",
	}
	table := func(def string) []string {
		return append(base[:len(base):len(base)], "CREATE TABLE "+def,
			"INSERT INTO t(c) VALUES('aaa'),('bbb'),('AAA'),('BBB')")
	}
	tb := append(table("t(x,y,c TEXT)"), "CREATE INDEX t_c ON t(c)")
	cases := []struct {
		name  string
		setup []string
		q     string
		want  string
	}{
		{"partial-index", append(table("t(x,y,c TEXT)"), "CREATE INDEX t_c ON t(c) WHERE c IS NOT NULL"),
			"SELECT c FROM ta, t WHERE a=c OR b=c", "AAA BBB aaa"},
		{"stat1-present", append(tb[:len(tb):len(tb)], "ANALYZE"),
			"SELECT c FROM ta, t WHERE a=c OR b=c", "AAA BBB aaa"},
		{"and-context", tb, "SELECT c FROM ta, t WHERE (a=c OR b=c) AND c<>'zzz'", "AAA BBB aaa"},
		// Every disjunct the same pair: C takes the IN's column from the
		// first term's left, here ta.a, which no index leads with.
		{"both-sides-shared", tb, "SELECT c FROM ta, t WHERE a=c OR a=c", "AAA aaa AAA aaa"},
		{"both-sides-shared-commuted", tb, "SELECT c FROM ta, t WHERE c=a OR c=a", "AAA aaa"},
		{"three-tables", append(tb[:len(tb):len(tb)], "CREATE TABLE tz(z)", "INSERT INTO tz VALUES(1),(2)"),
			"SELECT c, z FROM ta, t, tz WHERE a=c OR b=c", "AAA|1 AAA|2 BBB|1 BBB|2 aaa|1 aaa|2"},
		{"automatic-index", table("t(x,y,c TEXT UNIQUE)"), "SELECT c FROM ta, t WHERE a=c OR b=c", "AAA BBB aaa"},
		{"without-rowid-pk-leading", table("t(c TEXT PRIMARY KEY, z TEXT) WITHOUT ROWID"),
			"SELECT c FROM ta, t WHERE a=c OR b=c", "AAA BBB aaa"},
		{"risky-where-plus-on", tb, "SELECT c FROM ta JOIN t ON (ta.a<>t.c) WHERE a=c OR b=c", "BBB"},
		{"risky-where-over-left-join", tb, "SELECT c FROM ta LEFT JOIN t WHERE a=c OR b=c", "AAA BBB aaa"},
		// INTEGER t.c against TEXT ta.a: no IN (ticket #2249), each term NOCASE.
		{"non-text-affinity", append(table("t(x,y,c INTEGER)"), "CREATE INDEX t_c ON t(c)"),
			"SELECT c FROM ta, t WHERE a=c OR b=c", "AAA BBB aaa bbb AAA aaa BBB bbb"},
		{"likely", tb, "SELECT c FROM ta, t WHERE likely(a=c OR b=c)", "AAA BBB aaa"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := orPlanRows(t, c.setup, c.q)
			if err != nil {
				t.Fatalf("%s: %v", c.q, err)
			}
			if got != c.want {
				t.Errorf("%s\n  got  %s\n  want %s", c.q, got, c.want)
			}
		})
	}
	t.Run("window", func(t *testing.T) {
		q := "SELECT c, row_number() OVER (ORDER BY c) FROM ta, t WHERE a=c OR b=c"
		_, err := orPlanRows(t, tb, q)
		if err == nil || !strings.Contains(err.Error(), "cross-table declared-collation equality combined with OR") {
			t.Errorf("%q: want the declared-collation OR decline, got %v", q, err)
		}
	})
}

// TestOrToInColumnList: an OR of equalities on one column is the IN C SQLite
// forms from it when the other sides are columns too (exprAnalyzeOrTerm), so
// the join seeks that column's index once per row of the other table.
func TestOrToInColumnList(t *testing.T) {
	setup := []string{
		"CREATE TABLE ti(id INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, x TEXT)",
		"CREATE TABLE sm(k INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE)",
		"INSERT INTO ti VALUES (1,'a','A'),(2,'b','t4'),(3,'A','a'),(4,'c','B'),(5,'b','T9')",
		"INSERT INTO sm VALUES (1,'a'),(2,'B'),(3,'c')",
		"CREATE INDEX smn ON sm(n)",
		"CREATE INDEX tix ON ti(x)",
	}
	cases := []struct{ q, want string }{
		{"SELECT sm.k, ti.id FROM sm, ti WHERE ti.x=sm.n OR ti.n=sm.n", "1|1 2|2 1|3 2|4 3|4 2|5"},
		{"SELECT sm.k, ti.id FROM sm JOIN ti ON ti.x=sm.n OR ti.n=sm.n", "1|1 2|2 1|3 2|4 3|4 2|5"},
		{"SELECT sm.k, ti.id FROM sm, ti WHERE sm.rowid=ti.id OR sm.rowid=3", "1|1 3|1 3|4 3|5 3|3 2|2 3|2"},
		{"SELECT sm.k, ti.id FROM sm, ti WHERE ti.x=sm.n OR sm.n='c'", "1|1 3|1 2|4 3|4 3|5 1|3 3|3 3|2"},
		{"SELECT sm.k, ti.id FROM sm, ti WHERE ti.x=sm.n OR ti.x='a'", "1|3 2|4 2|3 3|3"},
	}
	for _, c := range cases {
		got, err := orPlanRows(t, setup, c.q)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s\n  got  %s\n  want %s", c.q, got, c.want)
		}
	}
}

// TestMultiOrPropagatedConstant: "sm.n='a'" turns the OR into "ti.x='a' OR
// ti.n='a'" for the planner, which walks ti first through a WHERE_MULTI_OR
// loop. Its sub-scans compare with the constant, as sqlite3ExprCodeTarget
// codes an EP_FixedCol column: sm, the inner loop, has no row yet.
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
		got, err := orPlanRows(t, setup, q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
		} else if got != "1|3 1|1" {
			t.Errorf("%s\n  got  %s\n  want 1|3 1|1", q, got)
		}
	}
}
