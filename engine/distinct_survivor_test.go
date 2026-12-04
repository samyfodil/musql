package engine_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestDistinctKeepsFirstRowOfCLoop pins which of several rows that compare
// equal a DISTINCT returns: the one C SQLite's loop meets first. Answers are
// C SQLite 3.53.3's.
func TestDistinctKeepsFirstRowOfCLoop(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "d.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, c TEXT COLLATE NOCASE, d INT)`,
		`INSERT INTO t VALUES (1,'b',3),(2,'A',1),(3,'a',2),(4,'B',5),(5,'c',4),(6,'C',6),(7,'a',7)`,
		`CREATE INDEX tc ON t(c)`,
		`CREATE TABLE m(id INTEGER PRIMARY KEY, a TEXT COLLATE NOCASE, b TEXT COLLATE NOCASE)`,
		`INSERT INTO m VALUES (1,'x','p'),(2,'X','P'),(3,'x','P'),(4,'y','q'),(5,'Y','Q'),(6,'X','p')`,
		`CREATE INDEX mab ON m(a, b)`,
		`CREATE TABLE w(k INT PRIMARY KEY, c TEXT COLLATE NOCASE) WITHOUT ROWID`,
		`INSERT INTO w VALUES (1,'b'),(2,'A'),(3,'a'),(4,'B'),(5,'c'),(6,'C'),(7,'a')`,
		`CREATE INDEX wc ON w(c)`,
		`CREATE TABLE r(id INTEGER PRIMARY KEY, c TEXT COLLATE NOCASE, e)`,
		`INSERT INTO r VALUES (1,'b',1),(2,'A',1.0),(3,'a','1'),(4,'B',2.0),(5,'c',2),(6,'C',NULL),(7,'a',1)`,
		`CREATE INDEX rc ON r(c DESC)`,
		`CREATE INDEX re ON r(e)`,
		`CREATE TABLE u(k INTEGER PRIMARY KEY, c TEXT COLLATE NOCASE)`,
		`INSERT INTO u VALUES (1,'A'),(2,'b'),(3,'B'),(4,'x'),(5,'a'),(6,'C')`,
		`CREATE TABLE x(id INTEGER PRIMARY KEY, c TEXT COLLATE NOCASE, d INT, f TEXT COLLATE NOCASE)`,
		`INSERT INTO x VALUES (1,'b',3,'x'),(2,'A',NULL,'X'),(3,'a',2,'y'),(4,'B',3,'Y'),(5,'c',4,'x'),(6,'C',4,'X'),(7,'a',NULL,'z'),(8,'B',3,'x'),(9,'c',1,'Y'),(10,'A',2,'y')`,
		`CREATE INDEX xcd ON x(c, d)`,
		`CREATE INDEX xfd ON x(f DESC, d DESC)`,
		`CREATE TABLE w2(a INT, b TEXT COLLATE NOCASE, c TEXT COLLATE NOCASE, PRIMARY KEY(a, b)) WITHOUT ROWID`,
		`INSERT INTO w2 VALUES (1,'p','b'),(1,'Q','A'),(2,'p','a'),(2,'q','B'),(3,'P','c'),(3,'r','C'),(4,'s','a'),(0,'z','C'),(5,'a','b')`,
		`CREATE INDEX w2c ON w2(c)`,
		`CREATE TABLE wb(c TEXT COLLATE NOCASE, a INT, PRIMARY KEY(c COLLATE BINARY, a)) WITHOUT ROWID`,
		`INSERT INTO wb VALUES ('b',1),('A',2),('a',3),('B',4),('c',5),('C',6),('a',7),('A',8)`,
		`CREATE INDEX wbc ON wb(c)`,
		`CREATE TABLE j(id INTEGER PRIMARY KEY, c TEXT COLLATE NOCASE, d INT, e, f TEXT COLLATE NOCASE)`,
		`INSERT INTO j VALUES (1,'b',3,1,'x'),(2,'A',1,1.0,'X'),(3,'a',2,'1','y'),(4,'B',5,2.0,'Y'),(5,'c',4,2,'x'),(6,'C',6,NULL,'X'),(7,'a',7,1,'z'),(8,NULL,8,1.0,NULL),(9,NULL,9,2,'Z')`,
		`CREATE INDEX jc ON j(c)`,
		`CREATE INDEX je ON j(e)`,
		`CREATE INDEX jcf ON j(c DESC, f)`,
		`CREATE INDEX jfd ON j(f, d DESC)`,
		`CREATE TABLE xe(id INTEGER PRIMARY KEY, c TEXT COLLATE NOCASE, d INT, e, f TEXT COLLATE NOCASE, g TEXT)`,
		`INSERT INTO xe VALUES (1,'b',3,1,'x','Q'),(2,'A',1,1.0,'X','p'),(3,'a',2,'1','y','B'),(4,'B',5,2.0,'Y','a'),(5,'c',4,2,'x','A'),(6,'C',6,NULL,'X','z'),(7,'a',7,1,'z','m'),(8,NULL,8,1.0,NULL,'k'),(9,NULL,9,2,'Z','M'),(10,'b',1,1,'X','P'),(11,'B',1,1,'x','a')`,
		`CREATE INDEX xefg ON xe(f, lower(g))`,
		`CREATE INDEX xecd ON xe(c, d+1 DESC, upper(g))`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, tc := range []struct{ q, want string }{
		{`SELECT DISTINCT c FROM t ORDER BY c DESC`, "C B a"},
		{`SELECT DISTINCT c FROM t ORDER BY c DESC LIMIT 2`, "C B"},
		{`SELECT DISTINCT c FROM t ORDER BY c DESC LIMIT 2 OFFSET 1`, "B a"},
		{`SELECT DISTINCT c FROM t ORDER BY c`, "A b c"},
		{`SELECT c FROM t GROUP BY c ORDER BY c DESC`, "C B a"},
		{`SELECT DISTINCT c FROM t WHERE d>1 ORDER BY c DESC`, "C B a"},
		{`SELECT DISTINCT c FROM t WHERE c>'a' ORDER BY c DESC`, "C B"},
		{`SELECT DISTINCT c FROM t WHERE id<7 ORDER BY c DESC`, "C B a"},
		{`SELECT DISTINCT c AS x FROM t ORDER BY 1 DESC`, "C B a"},
		{`SELECT * FROM (SELECT DISTINCT c FROM t ORDER BY c DESC)`, "C B a"},
		{`SELECT DISTINCT a, b FROM m ORDER BY a DESC, b DESC`, "Y|Q X|p"},
		{`SELECT DISTINCT a, b FROM m ORDER BY a, b`, "x|p y|q"},
		{`SELECT DISTINCT a, b FROM m ORDER BY a DESC, b`, "y|q x|p"},
		{`SELECT DISTINCT b, a FROM m ORDER BY b DESC, a DESC`, "q|y p|x"},
		{`SELECT DISTINCT a, b FROM m WHERE id>1 ORDER BY a DESC, b DESC`, "Y|Q X|p"},
		{`SELECT DISTINCT c FROM w ORDER BY c DESC`, "C B a"},
		{`SELECT DISTINCT c FROM w ORDER BY c`, "A b c"},
		{`SELECT DISTINCT c FROM w WHERE k>2 ORDER BY c DESC LIMIT 2`, "C B"},
		{`SELECT DISTINCT c FROM r ORDER BY c`, "a B C"},
		{`SELECT DISTINCT c FROM r ORDER BY c DESC`, "c b A"},
		{`SELECT DISTINCT c FROM r WHERE id>2 ORDER BY c LIMIT 2`, "a B"},
		{`SELECT DISTINCT typeof(e), e FROM r ORDER BY typeof(e), e`, "integer|1 integer|2 null|NULL real|1.0 real|2.0 text|1"},
		{`SELECT DISTINCT e FROM r ORDER BY e DESC`, "1 2 1 NULL"},
		{`SELECT DISTINCT e FROM r ORDER BY e`, "NULL 1 2.0 1"},
		{`SELECT DISTINCT u.c FROM t JOIN u ON t.c=u.c ORDER BY u.c DESC`, "C b A"},
		{`SELECT DISTINCT t.c FROM t JOIN u ON t.c=u.c ORDER BY t.c DESC`, "C B a"},
		{`SELECT DISTINCT c FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.c=t.c) ORDER BY c DESC`, "C B a"},
		// The index holds a column past the DISTINCT's: the group's first row
		// is the first by it.
		{`SELECT DISTINCT c FROM x ORDER BY c`, "A b c"},
		{`SELECT DISTINCT c FROM x ORDER BY c DESC`, "C B A"},
		{`SELECT DISTINCT c FROM x WHERE d IS NOT NULL ORDER BY c DESC`, "C B A"},
		{`SELECT DISTINCT c FROM x WHERE id > 3 ORDER BY c LIMIT 2`, "a B"},
		{`SELECT DISTINCT f FROM x ORDER BY f`, "X Y z"},
		{`SELECT DISTINCT f FROM x ORDER BY f DESC`, "z Y x"},
		{`SELECT DISTINCT c, f FROM x ORDER BY c DESC, f DESC`, "c|Y c|x B|Y b|x a|z a|y A|X"},
		{`SELECT DISTINCT c FROM w2 ORDER BY c DESC`, "C b a"},
		{`SELECT DISTINCT c FROM w2 ORDER BY c`, "A b C"},
		{`SELECT DISTINCT b FROM w2 ORDER BY b DESC`, "z s r Q p a"},
		{`SELECT DISTINCT c, b FROM w2 ORDER BY c DESC, b DESC`, "C|z C|r c|P B|q b|p b|a a|s A|Q a|p"},
		{`SELECT DISTINCT c FROM wb ORDER BY c DESC`, "c b a"},
		{`SELECT DISTINCT c FROM wb ORDER BY c`, "A B C"},
		// A join: the first row of C's nested loops, whichever loops run here.
		{`SELECT DISTINCT a.c FROM j a, j b WHERE a.id=b.id ORDER BY a.c DESC`, "C B a NULL"},
		{`SELECT DISTINCT a.c FROM j a JOIN j b ON a.c=b.c ORDER BY a.c DESC`, "C B a"},
		{`SELECT DISTINCT b.c FROM j a JOIN j b ON a.c=b.c ORDER BY b.c DESC`, "C B a"},
		{`SELECT DISTINCT a.c, b.f FROM j a JOIN j b ON a.id=b.id+1 ORDER BY a.c DESC, b.f DESC`, "c|Y C|x B|y a|X NULL|z NULL|NULL"},
		{`SELECT DISTINCT a.f FROM j a LEFT JOIN j b ON a.c=b.f ORDER BY a.f DESC`, "z y X NULL"},
		{`SELECT DISTINCT u.c FROM j LEFT JOIN u ON u.k=j.d ORDER BY u.c DESC`, "x C B A NULL"},
		{`SELECT DISTINCT w.c FROM w JOIN u ON u.c=w.c ORDER BY w.c DESC`, "C B a"},
		{`SELECT DISTINCT u.c FROM w JOIN u ON u.c=w.c ORDER BY u.c`, "A b C"},
		{`SELECT DISTINCT c FROM j WHERE EXISTS (SELECT 1 FROM u WHERE u.k=j.d) ORDER BY c DESC`, "C B a"},
		// The index orders a group by an expression.
		{`SELECT DISTINCT f FROM xe ORDER BY f`, "NULL x Y z"},
		{`SELECT DISTINCT f FROM xe ORDER BY f DESC`, "Z y X NULL"},
		{`SELECT DISTINCT c FROM xe ORDER BY c`, "NULL a B C"},
		{`SELECT DISTINCT c FROM xe ORDER BY c DESC`, "c b A NULL"},
		{`SELECT DISTINCT c FROM xe WHERE d>1 ORDER BY c DESC`, "c b a NULL"},
	} {
		rows, err := db.Query(tc.q)
		if err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		cols, _ := rows.Columns()
		var got []string
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatalf("%s: %v", tc.q, err)
			}
			parts := make([]string, len(vals))
			for i, v := range vals {
				switch x := v.(type) {
				case nil:
					parts[i] = "NULL"
				case []byte:
					parts[i] = string(x)
				case float64:
					parts[i] = fmt.Sprintf("%.1f", x)
				default:
					parts[i] = fmt.Sprint(x)
				}
			}
			got = append(got, strings.Join(parts, "|"))
		}
		if err := rows.Err(); err != nil {
			t.Errorf("%s: %v", tc.q, err)
		}
		rows.Close()
		if g := strings.Join(got, " "); g != tc.want {
			t.Errorf("%s\n got  %s\n want %s", tc.q, g, tc.want)
		}
	}
}
