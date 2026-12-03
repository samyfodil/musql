package engine

import (
	"fmt"
	"path/filepath"
	"testing"
)

// TestColumnarGroupConcatPinned: #535. A group_concat the block-at-a-time
// GROUP BY fills answers as C SQLite 3.53.2 does: INTEGER, REAL, TEXT, BLOB
// and NULL arguments, every separator, over a rowid table in rowid order and
// a WITHOUT ROWID table in its PRIMARY KEY's or an index's.
func TestColumnarGroupConcatPinned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "g.musq")
	buildDB(t, path,
		`CREATE TABLE g(id INTEGER PRIMARY KEY, p INT, k INT, r REAL, s TEXT, n)`,
		`INSERT INTO g VALUES (1,1,30,0.1,'a',NULL),(2,2,-7,1e21,'b',1.5),(3,1,9223372036854775807,-2.5,'',x'6162'),(4,2,0,3.0,'d d',7),(5,1,-9223372036854775808,1.0e-7,'é',NULL),(6,3,5,123456789.125,NULL,NULL),(7,2,12,0.30000000000000004,'z','t'),(8,1,4,2,'q',2.0)`,
		`CREATE TABLE w(k INT PRIMARY KEY, p INT, r REAL, s TEXT) WITHOUT ROWID`,
		`CREATE INDEX wp ON w(p)`,
		`INSERT INTO w SELECT k, p, r, s FROM g`,
		`CREATE TABLE c(p INT, k INT, r REAL, s TEXT, PRIMARY KEY (p, k DESC)) WITHOUT ROWID`,
		`INSERT INTO c SELECT p, k, r, s FROM g`)
	execDB(t, path, `VACUUM`)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	query := func(q string) ([][]Value, error) { _, rows, err := p.Query(q); return rows, err }
	for _, tc := range [][2]string{
		{`SELECT p, group_concat(k) FROM g GROUP BY p`, "1|30,9223372036854775807,-9223372036854775808,4\n2|-7,0,12\n3|5"},
		{`SELECT p, group_concat(r, '; ') FROM g GROUP BY p`, "1|0.1; -2.5; 1.0e-07; 2.0\n2|1.0e+21; 3.0; 0.30000000000000004\n3|123456789.125"},
		{`SELECT p, count(*), group_concat(s, '') FROM g GROUP BY p`, "1|4|aéq\n2|3|bd dz\n3|1|NULL"},
		{`SELECT p, group_concat(n, NULL) FROM g GROUP BY p`, "1|ab2.0\n2|1.57t\n3|NULL"},
		{`SELECT p, sum(p), group_concat(n, 0) FROM g WHERE k < 100 GROUP BY p`, "1|3|2.0\n2|6|1.5070t\n3|3|NULL"},
		{`SELECT p, group_concat(id, x'2d2d') FROM g GROUP BY p`, "1|1--3--5--8\n2|2--4--7\n3|6"},
		{`SELECT p, string_agg(s, ', ') FROM g WHERE k <> 30 GROUP BY p`, "1|, é, q\n2|b, d d, z\n3|NULL"},
		{`SELECT p + 1, group_concat(k, '|') FROM g GROUP BY p + 1`, "2|30|9223372036854775807|-9223372036854775808|4\n3|-7|0|12\n4|5"},
		{`SELECT p, s, group_concat(r) FROM g GROUP BY p`, "1|a|0.1,-2.5,1.0e-07,2.0\n2|b|1.0e+21,3.0,0.30000000000000004\n3|NULL|123456789.125"},
		{`SELECT p, group_concat(k) FROM w GROUP BY p`, "1|-9223372036854775808,4,30,9223372036854775807\n2|-7,0,12\n3|5"},
		{`SELECT p, group_concat(r, ' ') FROM w GROUP BY p`, "1|1.0e-07 2.0 0.1 -2.5\n2|1.0e+21 3.0 0.30000000000000004\n3|123456789.125"},
		{`SELECT p, min(k), group_concat(s, '+') FROM w WHERE k <> 0 GROUP BY p`, "1|-9223372036854775808|é+q+a+\n2|-7|b+z\n3|5|NULL"},
		{`SELECT p, group_concat(k) FROM c GROUP BY p`, "1|9223372036854775807,30,4,-9223372036854775808\n2|12,0,-7\n3|5"},
		{`SELECT p, group_concat(s, '.') FROM c GROUP BY p ORDER BY p DESC`, "3|NULL\n2|b.d d.z\n1|é.q.a."},
		{`SELECT p, k, group_concat(r, ',') FROM c WHERE r < 1000 GROUP BY p`, "1|9223372036854775807|-2.5,0.1,2.0,1.0e-07\n2|12|0.30000000000000004,3.0"},
	} {
		before := segGroupBulkHits.Load()
		if got := wrAnswer(query, tc[0]); got != tc[1] {
			t.Errorf("%s\n got: %q\nwant: %q", tc[0], got, tc[1])
		}
		if columnarOn() && segGroupBulkHits.Load() == before {
			t.Errorf("%s: the block-at-a-time GROUP BY did not answer", tc[0])
		}
	}
	// A bound separator is the literal's answer.
	_, want, err := p.Query(`SELECT p, group_concat(k, ' & ') FROM c GROUP BY p`)
	if err != nil {
		t.Fatal(err)
	}
	before := segGroupBulkHits.Load()
	_, got, err := p.QueryArgs(`SELECT p, group_concat(k, ?) FROM c GROUP BY p`, []Value{{Typ: Text, S: []byte(" & ")}})
	if err != nil || wrRender(got) != wrRender(want) {
		t.Errorf("a bound separator: %v\n got: %q\nwant: %q", err, wrRender(got), wrRender(want))
	}
	if columnarOn() && segGroupBulkHits.Load() == before {
		t.Error("a bound separator: the block-at-a-time GROUP BY did not answer")
	}
}

// TestColumnarGroupConcatMatchesTheLoop checks group_concat as the
// block-at-a-time GROUP BY fills it against the plain loop's answer, over
// the segments alone and with rows in the log, and that it ran or declined
// as expected: a separator that is a column, DISTINCT, an ORDER BY inside the
// call and an aggregate stepped after the group_concat are the loop's.
func TestColumnarGroupConcatMatchesTheLoop(t *testing.T) {
	fill := `SELECT (value*7919)%20011, value, value%50, 'x' || value, value/7.0, ` +
		`CASE value%5 WHEN 0 THEN NULL WHEN 1 THEN value-9000 WHEN 2 THEN value*1.5 WHEN 3 THEN 't' || value ELSE CAST('b' || value AS BLOB) END ` +
		`FROM generate_series(1,20000)`
	path := filepath.Join(t.TempDir(), "g.musq")
	buildDB(t, path,
		`CREATE TABLE wa(id INTEGER PRIMARY KEY, k INT, a INT, p INT, s TEXT, r REAL, n)`,
		`INSERT INTO wa(k,a,p,s,r,n) `+fill,
		`CREATE TABLE wb(k INT PRIMARY KEY, a INT, p INT, s TEXT, r REAL, n) WITHOUT ROWID`,
		`CREATE INDEX wbp ON wb(p)`,
		`INSERT INTO wb `+fill,
		`CREATE TABLE wc(p INT, k INT, a INT, s TEXT, r REAL, n, PRIMARY KEY (p, k DESC)) WITHOUT ROWID`,
		`INSERT INTO wc(k,a,p,s,r,n) `+fill)
	execDB(t, path, `VACUUM`)
	// Rows stored before the column was added read its DEFAULT.
	execDB(t, path, `ALTER TABLE wa ADD COLUMN d DEFAULT 'dflt'`, `ALTER TABLE wb ADD COLUMN d DEFAULT 2.5`, `ALTER TABLE wc ADD COLUMN d`)
	cases := []struct {
		q    string
		bulk bool
	}{
		{`SELECT p, group_concat(k) FROM %s GROUP BY p`, true},
		{`SELECT p, length(group_concat(k)) FROM %s GROUP BY p`, true},
		{`SELECT p, group_concat(k, '-') FROM %s GROUP BY p ORDER BY p DESC`, true},
		{`SELECT p, count(*), sum(a), min(a), max(k), group_concat(-k, '') FROM %s GROUP BY p`, false}, // a computed argument
		{`SELECT p, count(*), sum(a), min(a), max(k), group_concat(a, '') FROM %s GROUP BY p`, true},
		{`SELECT p, group_concat(s, NULL) FROM %s GROUP BY p`, true},
		{`SELECT p, group_concat(r, 7) FROM %s GROUP BY p`, true},
		{`SELECT p, group_concat(n, x'7c7c') FROM %s GROUP BY p`, true},
		{`SELECT p, group_concat(d, '/') FROM %s WHERE k < 900 GROUP BY p`, true},
		{`SELECT p, group_concat(n) FROM %s WHERE k < 100 GROUP BY p`, true},
		{`SELECT p, group_concat(k, '+') FROM %s WHERE a > 5000 AND k < 9000 GROUP BY p`, true},
		{`SELECT p, group_concat(k, '+') FROM %s WHERE a > 5000 AND k IN (1,2,3,500,900,10000) GROUP BY p`, false},
		{`SELECT p, a, s, group_concat(k) FROM %s GROUP BY p`, true},
		{`SELECT p, max(a), k, group_concat(s, ' ') FROM %s GROUP BY p`, true},
		{`SELECT p, string_agg(k, ', ') FROM %s GROUP BY p`, true},
		{`SELECT a %% 7, group_concat(k) FROM %s WHERE k < 300 GROUP BY a %% 7`, true},
		{`SELECT p, group_concat(k) FROM %s GROUP BY p HAVING count(*) > 10`, false},
		{`SELECT p, group_concat(k) FROM %s WHERE k < 2000 GROUP BY p HAVING length(group_concat(k)) > 180`, false},
		{`SELECT a, group_concat(s) FROM %s WHERE a < 300 GROUP BY a`, true},
		{`SELECT p, group_concat(k, a) FROM %s WHERE k < 50 GROUP BY p`, false},
		{`SELECT p, group_concat(DISTINCT a %% 3) FROM %s GROUP BY p`, false},
		{`SELECT p, group_concat(k ORDER BY a) FROM %s WHERE k < 50 GROUP BY p`, false},
		{`SELECT p, group_concat(k), count(*) FROM %s GROUP BY p`, false},
		{`SELECT p, group_concat(s), group_concat(r, '; ') FROM %s GROUP BY p`, false},
	}
	check := func(label string, delta bool) {
		p, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		ref, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer ref.Close()
		for _, table := range []string{"wa", "wb", "wc"} {
			for _, c := range cases {
				q := fmt.Sprintf(c.q, table)
				segPeepholesOffForTest = true
				_, want, werr := ref.Query(q)
				segPeepholesOffForTest = false
				before := segGroupBulkHits.Load()
				_, got, err := p.Query(q)
				ran := segGroupBulkHits.Load() > before
				if err != nil || werr != nil {
					t.Fatalf("%s %s: %v, plain %v", label, q, err, werr)
				}
				if fmt.Sprint(typedRows(got)) != fmt.Sprint(typedRows(want)) {
					t.Errorf("%s %s: fast and plain differ (%d and %d rows)", label, q, len(got), len(want))
				}
				if columnarOn() && ran != (c.bulk && !delta) {
					t.Errorf("%s %s: bulk ran=%v", label, q, ran)
				}
			}
			// A computed key is grouped in place where the scan is the table's.
			q := fmt.Sprintf(`SELECT p + 1, group_concat(k) FROM %s GROUP BY p + 1`, table)
			segPeepholesOffForTest = true
			_, want, werr := ref.Query(q)
			segPeepholesOffForTest = false
			_, got, err := p.Query(q)
			if err != nil || werr != nil || fmt.Sprint(typedRows(got)) != fmt.Sprint(typedRows(want)) {
				t.Errorf("%s %s: fast and plain differ (%v, %v)", label, q, err, werr)
			}
		}
	}
	check("segments", false)
	for _, table := range []string{"wa", "wb", "wc"} {
		execDB(t, path,
			fmt.Sprintf(`INSERT INTO %s(k,a,p,s,r,n) VALUES (-5, 30001, 7, 'new', 0.5, NULL), (30000, 30002, 7, NULL, -1e300, 'last')`, table),
			fmt.Sprintf(`UPDATE %s SET s = s || '!' WHERE a %% 10 = 0`, table),
			fmt.Sprintf(`DELETE FROM %s WHERE a %% 7 = 0`, table))
	}
	check("log", true)
}
