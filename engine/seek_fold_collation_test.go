package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// An equality on a NOCASE or RTRIM column seeks its index: a join on one read
// the whole inner table per outer row. Answers are C SQLite 3.53.3's.
func TestSeekUnderNocaseAndRtrim(t *testing.T) {
	setup := []string{
		"CREATE TABLE ti(id INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, r TEXT COLLATE RTRIM)",
		"CREATE TABLE sm(k INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, r TEXT COLLATE RTRIM)",
		"WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i<3000) INSERT INTO ti " +
			"SELECT i, CASE WHEN (i/100)%2 THEN 'n' ELSE 'N' END||(i%100), 'r'||(i%100)||substr('   ',1,i%3) FROM s",
		"UPDATE ti SET r=NULL WHERE id%500=0",
		"INSERT INTO sm VALUES(1,'N5','r5'),(2,'n5','r5  '),(3,'n7','R7'),(4,NULL,NULL),(5,'zz','r99 '),(6,'N35',''),(7,'n5 ','r7')",
		"CREATE INDEX ti_n ON ti(n)",
		"CREATE INDEX ti_r ON ti(r)",
	}
	const survivors = "SELECT DISTINCT ti.n FROM sm JOIN ti ON ti.n=sm.n ORDER BY sm.n DESC"
	cases := []struct{ q, want string }{
		{"SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n ORDER BY sm.n DESC", "n7 N5 N35"},
		{survivors, "N7 N5 N35"},
		{"SELECT sm.k, count(*), min(ti.id), max(ti.id), sum(ti.id) FROM sm JOIN ti ON ti.n=sm.n GROUP BY sm.k",
			"1|30|5|2905|43650 2|30|5|2905|43650 3|30|7|2907|43710 6|30|35|2935|44550"},
		{"SELECT sm.k, count(*), min(ti.id), max(ti.id), sum(ti.id) FROM sm JOIN ti ON ti.r=sm.r GROUP BY sm.k",
			"1|30|5|2905|43650 2|30|5|2905|43650 5|30|99|2999|46470 7|30|7|2907|43710"},
		{"SELECT sm.k, ti.id, ti.n FROM sm JOIN ti ON ti.n=sm.n WHERE ti.id<200",
			"1|5|N5 1|105|n5 2|5|N5 2|105|n5 3|7|N7 3|107|n7 6|35|N35 6|135|n35"},
		{"SELECT count(*), min(id), max(id) FROM ti WHERE n='N35'", "30|35|2935"},
		{"SELECT count(*), min(id), max(id) FROM ti WHERE r='r7    '", "30|7|2907"},
		{"SELECT count(*) FROM ti WHERE n='n35 '", "0"},
		{"SELECT count(*) FROM ti WHERE r='R7'", "0"},
	}
	text := func(rows [][]Value) string {
		var out []string
		for _, r := range rows {
			var f []string
			for _, v := range r {
				if v.Typ == Int {
					f = append(f, fmt.Sprint(v.I))
				} else {
					f = append(f, string(v.S))
				}
			}
			out = append(out, strings.Join(f, "|"))
		}
		return strings.Join(out, " ")
	}

	path := filepath.Join(t.TempDir(), "f.musq")
	buildDB(t, path, setup...)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	rc := &RowCounter{}
	p.SetRowCounter(rc)
	for _, c := range cases {
		rc.Read = 0
		_, rows, err := p.Query(c.q)
		if err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		if got := text(rows); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, got, c.want)
		}
		// The widest reads sm's 7 rows and 30 of ti's 3000 for each of 4.
		if rc.Read > 300 {
			t.Errorf("%s: read %d rows", c.q, rc.Read)
		}
	}

	// A session's own rows, indexed by the row store.
	n, err := Create(filepath.Join(t.TempDir(), "live.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer n.Discard()
	run := func(q, want string) {
		t.Helper()
		_, rows, err := n.Query(q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := text(rows); got != want {
			t.Errorf("live: %s\n got %s\nwant %s", q, got, want)
		}
	}
	for _, s := range setup {
		if err := n.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	for _, c := range cases {
		run(c.q, c.want)
	}
	for _, s := range []string{
		"INSERT INTO ti VALUES(9001,'N35 ','R7'),(9002,'n35','r7 ')",
		"UPDATE ti SET n='n35' WHERE id=1",
		"DELETE FROM ti WHERE id=5",
	} {
		if err := n.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	run("SELECT count(*), min(id), max(id) FROM ti WHERE n='N35'", "32|1|9002")
	run("SELECT count(*), min(id), max(id) FROM ti WHERE r='r7    '", "31|7|9002")
	run(survivors, "N7 n5 n35")
}

func TestFoldCompareAgreesWithCollation(t *testing.T) {
	texts := []string{"", "a", "A", "a ", "a  ", "ab", "AB", "aB\x00c", "Ab\x00d", "ab\x00", "é", "É", "a]", "A]"}
	for _, a := range texts {
		for _, b := range texts {
			for fold, equal := range map[string]bool{
				"NOCASE": nocaseCompare([]byte(a), []byte(b)) == 0,
				"RTRIM":  strings.TrimRight(a, " ") == strings.TrimRight(b, " "),
			} {
				if got := foldCompare(fold, []byte(a), []byte(b)) == 0; got != equal {
					t.Errorf("%s: foldCompare(%q, %q) equal=%v, the collation says %v", fold, a, b, got, equal)
				}
				if got := foldKey(fold, []byte(a)) == foldKey(fold, []byte(b)); got != equal {
					t.Errorf("%s: foldKey(%q) == foldKey(%q) is %v, the collation says %v", fold, a, b, got, equal)
				}
			}
		}
	}
}
