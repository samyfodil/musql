package compat

import "testing"

// A DISTINCT that reads no column of its innermost loops leaves them at their
// first row (issue #562). The rows, and which of a group's duplicates is kept,
// are C's.
func TestDistinctFirstMatch(t *testing.T) {
	fixture := []string{
		"CREATE TABLE sm(k INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, g INT)",
		"CREATE TABLE ti(id INTEGER PRIMARY KEY, n TEXT COLLATE NOCASE, v INT)",
		"CREATE TABLE th(id INTEGER PRIMARY KEY, g INT, w)",
		"INSERT INTO sm VALUES (1,'b',1),(2,'A',2),(3,'a',1),(4,'B',2),(5,'c',3),(6,'C',1),(7,'d',2)",
		"INSERT INTO ti VALUES (1,'A',10),(2,'a',20),(3,'B',30),(4,'b',-9223372036854775808),(5,'c',5),(6,'e',6),(7,'a',7)",
		"INSERT INTO th VALUES (1,1,'x'),(2,1,'y'),(3,2,'z'),(4,4,'q')",
	}
	indexes := []string{
		"CREATE INDEX ti_n ON ti(n)",
		"CREATE INDEX th_g ON th(g)",
	}
	cases := []struct{ name, sql string }{
		{"ordered", "SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n ORDER BY sm.n DESC"},
		{"plain", "SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n"},
		{"from-order", "SELECT DISTINCT sm.n FROM ti JOIN sm ON ti.n=sm.n"},
		{"two-columns", "SELECT DISTINCT sm.n, sm.g FROM sm JOIN ti ON ti.n=sm.n ORDER BY sm.g, sm.n"},
		{"limit", "SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n LIMIT 2"},
		{"limit-offset", "SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n LIMIT 2 OFFSET 1"},
		{"ordered-limit", "SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n ORDER BY sm.n LIMIT 2 OFFSET 1"},
		{"two-inner", "SELECT DISTINCT sm.g FROM sm JOIN ti ON ti.n=sm.n JOIN th ON th.g=sm.g"},
		{"two-inner-ordered", "SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n JOIN th ON th.g=sm.g ORDER BY sm.n"},
		{"middle-unread", "SELECT DISTINCT sm.g, th.w FROM sm JOIN ti ON ti.n=sm.n JOIN th ON th.g=sm.g"},
		{"inner-where", "SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n WHERE ti.v>6"},
		{"inner-where-both", "SELECT DISTINCT sm.n FROM sm, ti WHERE ti.n=sm.n AND ti.v+sm.g>8"},
		{"inner-raises", "SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n AND abs(ti.v)>6"},
		{"inner-ordered-by", "SELECT DISTINCT sm.k FROM sm JOIN ti ON ti.n=sm.n ORDER BY ti.v, sm.k"},
		{"left-outside", "SELECT DISTINCT th.w FROM th LEFT JOIN sm ON sm.g=th.g JOIN ti ON ti.n=sm.n"},
		{"left-inside", "SELECT DISTINCT sm.n FROM sm LEFT JOIN ti ON ti.n=sm.n"},
		{"function", "SELECT DISTINCT lower(sm.n) FROM sm JOIN ti ON ti.n=sm.n ORDER BY 1"},
		{"binary", "SELECT DISTINCT sm.n COLLATE BINARY FROM sm JOIN ti ON ti.n=sm.n ORDER BY 1"},
		{"constant", "SELECT DISTINCT 1 FROM sm JOIN ti ON ti.n=sm.n"},
		{"counted", "SELECT count(*) FROM (SELECT DISTINCT sm.n FROM sm JOIN ti ON ti.n=sm.n ORDER BY sm.n DESC)"},
		{"rowid", "SELECT DISTINCT sm.k FROM sm JOIN ti ON ti.n=sm.n JOIN th ON th.g=sm.g"},
	}
	for _, c := range cases {
		differ(t, c.name, append(append([]string(nil), fixture...), c.sql))
		differ(t, c.name+"-indexed", append(append(append([]string(nil), fixture...), indexes...), c.sql))
	}
}
