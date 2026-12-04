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

// TestDistinctSurvivorNeedsNoLoop pins a DISTINCT whose answer does not show
// which duplicate is kept, or whose loop is not planned as C's, and the
// survivor across a RIGHT or FULL join, whose unmatched rows C's loop meets
// last. Answers are C SQLite 3.53.3's.
func TestDistinctSurvivorNeedsNoLoop(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "d.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`CREATE TABLE t(id INTEGER PRIMARY KEY, c TEXT COLLATE NOCASE, d TEXT, e INT, f REAL, g, n NUMERIC, u TEXT NOT NULL UNIQUE)`,
		`CREATE INDEX tc ON t(c)`,
		`CREATE INDEX te ON t(e)`,
		`INSERT INTO t VALUES (1,'a','x',1,1.0,1,1,'k1'),(2,'A','X',1,0.0,1.0,'1','k2'),(3,'b','x',2,-0.0,'1',2.5,'K1'),(4,'B','y',NULL,2.5,NULL,NULL,'k4'),(5,NULL,NULL,2,NULL,x'31',3,'k5'),(6,'a','y',3,1.0,2,1,'k6'),(7,'C','x',3,3.0,2.0,'abc','k7'),(8,'c','X',1,3.0,0.0,0,'k8'),(9,'A','x',NULL,0.0,-0.0,0,'k9')`,
		`CREATE TABLE s(a INT, b INT, c TEXT, UNIQUE(a, b))`,
		`CREATE INDEX s_all ON s(a, coalesce(b,7), b IS NULL, ifnull(c,'none'))`,
		`INSERT INTO s VALUES (1,1,'x'),(1,2,'X'),(2,NULL,NULL),(2,NULL,'yy'),(3,1,'x'),(NULL,1,'x'),(7,3,NULL)`,
		`CREATE TABLE w(k INT PRIMARY KEY, a INT, b REAL GENERATED ALWAYS AS (a) VIRTUAL, p INT, q TEXT COLLATE NOCASE) WITHOUT ROWID`,
		`INSERT INTO w(k,a,p,q) VALUES (1,1,1,'m'),(2,2,1,'M'),(3,3,2,'n'),(4,NULL,2,'N'),(5,2.5,NULL,'m'),(6,4,3,NULL)`,
		`CREATE TABLE w2(x TEXT COLLATE NOCASE, y INT, z, PRIMARY KEY(x, y)) WITHOUT ROWID`,
		`INSERT INTO w2 VALUES ('a',1,1),('A',2,1.0),('b',1,'1'),('B',3,NULL),('c',1,2)`,
		`CREATE TABLE jl(id INTEGER PRIMARY KEY, x INT, c TEXT COLLATE NOCASE)`,
		`CREATE INDEX jlc ON jl(c)`,
		`CREATE INDEX jlx ON jl(x)`,
		`INSERT INTO jl VALUES (1,1,'a'),(2,1,'A'),(3,2,'B'),(4,2,'b'),(5,NULL,'c'),(6,9,'C'),(7,3,'A'),(8,3,'b')`,
		`CREATE TABLE jr(id INTEGER PRIMARY KEY, a INT, c TEXT COLLATE NOCASE)`,
		`CREATE INDEX jra ON jr(a)`,
		`CREATE INDEX jrc ON jr(c DESC)`,
		`INSERT INTO jr VALUES (1,2,'p'),(2,1,'P'),(3,1,'q'),(4,7,'Q'),(5,NULL,'p'),(6,8,'q'),(7,3,'P'),(8,7,'r'),(9,8,'R')`,
		`CREATE TABLE jw(k TEXT COLLATE NOCASE, j INT, x INT, PRIMARY KEY(k, j)) WITHOUT ROWID`,
		`INSERT INTO jw VALUES ('m',1,1),('M',2,2),('n',3,7),('N',4,NULL),('m',5,8)`,
		`CREATE TABLE h(id INTEGER PRIMARY KEY, a INTEGER, b NUMERIC, c)`,
		`INSERT INTO h VALUES (1,-9223372036854775808,-9223372036854775808.0,1),(2,-9223372036854775808.0,-9223372036854775808,2),(3,5,5,3),(4,-9223372036854775808,-9223372036854775808.0,0)`,
		`CREATE INDEX h_ac ON h(a, c DESC)`,
		`CREATE INDEX h_bc ON h(b, c DESC)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, tc := range []struct{ q, want string }{
		{`SELECT DISTINCT k, b FROM w ORDER BY 1 NULLS LAST`, `1|1.0 2|2.0 3|3.0 4|NULL 5|2.5 6|4.0`},
		{`SELECT DISTINCT u, c FROM t ORDER BY 1 DESC NULLS FIRST`, `k9|A k8|c k7|C k6|a k5|NULL k4|B k2|A k1|a K1|b`},
		{`SELECT DISTINCT x, y FROM w2 ORDER BY 1 NULLS LAST`, `a|1 A|2 b|1 B|3 c|1`},
		{`SELECT DISTINCT a.id, s.rowid, a.c FROM t a LEFT JOIN s ON s.a=a.e ORDER BY 1 NULLS LAST`, `1|1|a 1|2|a 2|1|A 2|2|A 3|3|b 3|4|b 4|NULL|B 5|3|NULL 5|4|NULL 6|5|a 7|5|C 8|1|c 8|2|c 9|NULL|A`},
		{`SELECT DISTINCT s.b IS NULL, ifnull(s.c,'none') FROM t a LEFT JOIN s INDEXED BY s_all ON s.a=a.e ORDER BY 1, 2`, `0|X 0|x 1|none 1|yy`},
		{`SELECT DISTINCT s.b IS NULL, ifnull(s.c,'none') FROM s INDEXED BY s_all RIGHT JOIN t a ON s.a=a.e ORDER BY 1, 2`, `0|X 0|x 1|none 1|yy`},
		{`SELECT DISTINCT CAST(c AS TEXT) FROM t ORDER BY 1 DESC`, `C b a NULL`},
		{`SELECT DISTINCT CAST(d AS TEXT), e IS NULL FROM t ORDER BY 1 NULLS LAST`, `X|0 x|0 x|1 y|1 y|0 NULL|0`},
		{`SELECT DISTINCT CASE WHEN e>1 THEN d ELSE 'k' END FROM t ORDER BY 1 NULLS LAST`, `k x y NULL`},
		{`SELECT DISTINCT coalesce(s.b,7), a.c FROM t a LEFT JOIN s INDEXED BY s_all ON s.a=a.e ORDER BY 1, 2`, `1|a 1|C 2|a 2|c 7|NULL 7|A 7|b`},
		{`SELECT DISTINCT a.c FROM s INDEXED BY s_all RIGHT JOIN t a ON s.a=a.e ORDER BY 1`, `NULL a b c`},
		{`SELECT DISTINCT a.c FROM s RIGHT JOIN t a ON s.a=a.e ORDER BY 1 DESC`, `c b a NULL`},
		{`SELECT DISTINCT s.c, a.c FROM s RIGHT JOIN t a ON s.a=a.e ORDER BY 1 DESC, 2`, `yy|NULL yy|b x|a x|c X|a X|c NULL|NULL NULL|A NULL|b`},
		{`SELECT DISTINCT a.c FROM t a FULL JOIN s ON s.a=a.e ORDER BY 1 DESC`, `c B A NULL`},
		{`SELECT DISTINCT a.c FROM t a FULL JOIN s ON s.a=a.e ORDER BY 1`, `NULL a b C`},
		{`SELECT DISTINCT s.c COLLATE NOCASE FROM t a FULL JOIN s ON s.a=a.e ORDER BY 1 DESC`, `yy x NULL`},
		{`SELECT DISTINCT a.d COLLATE NOCASE, s.c COLLATE NOCASE FROM s RIGHT JOIN t a ON s.a=a.e ORDER BY 1 DESC, 2 DESC`, `y|x y|NULL x|yy x|x x|NULL NULL|yy NULL|NULL`},
		{`SELECT DISTINCT a.d COLLATE NOCASE, s.c COLLATE NOCASE FROM t a FULL JOIN s ON s.a=a.e ORDER BY 1, 2`, `NULL|NULL NULL|x NULL|yy x|NULL x|x x|yy y|NULL y|x`},
		{`SELECT DISTINCT w2.x FROM t a FULL JOIN w2 ON w2.y=a.e ORDER BY 1 DESC`, `c b a NULL`},
		{`SELECT DISTINCT a.c, w2.x FROM w2 RIGHT JOIN t a ON w2.y=a.e ORDER BY 1 DESC, 2 DESC`, `c|c c|b c|a b|A B|NULL a|c a|b a|a A|NULL NULL|A`},
		{`SELECT DISTINCT jr.c FROM jl RIGHT JOIN jr ON jr.a=jl.x ORDER BY 1`, `P q r`},
		{`SELECT DISTINCT jr.c FROM jl RIGHT JOIN jr ON jr.a=jl.x ORDER BY 1 DESC`, `r q P`},
		{`SELECT DISTINCT jl.c FROM jl RIGHT JOIN jr ON jr.a=jl.x ORDER BY 1 DESC`, `b A NULL`},
		{`SELECT DISTINCT jl.c, jr.c FROM jl RIGHT JOIN jr ON jr.a=jl.x ORDER BY 1, 2`, `NULL|p NULL|Q NULL|r a|P a|q B|p`},
		{`SELECT DISTINCT jl.c, jr.c FROM jl RIGHT JOIN jr ON jr.a=jl.x ORDER BY 1 DESC, 2 DESC`, `B|p a|q a|P NULL|r NULL|Q NULL|p`},
		{`SELECT DISTINCT jr.c FROM jl FULL JOIN jr ON jr.a=jl.x ORDER BY 1 DESC`, `r q P NULL`},
		{`SELECT DISTINCT jl.c FROM jl FULL JOIN jr ON jr.a=jl.x ORDER BY 1 DESC`, `C b A NULL`},
		{`SELECT DISTINCT jl.c, jr.c FROM jl FULL JOIN jr ON jr.a=jl.x ORDER BY 1 DESC, 2 DESC`, `c|NULL B|p a|q a|P NULL|r NULL|Q NULL|p`},
		{`SELECT DISTINCT jr.c FROM jr RIGHT JOIN jl ON jr.a=jl.x ORDER BY 1 DESC`, `q p NULL`},
		{`SELECT DISTINCT jl.c FROM jr RIGHT JOIN jl ON jr.a=jl.x ORDER BY 1`, `a B c`},
		{`SELECT DISTINCT jl.c FROM jr RIGHT JOIN jl ON jr.a=jl.x ORDER BY 1 DESC`, `c B a`},
		{`SELECT DISTINCT jr.c FROM jl RIGHT JOIN jr INDEXED BY jrc ON jr.a=jl.x ORDER BY 1`, `P q r`},
		{`SELECT DISTINCT jr.c FROM jl RIGHT JOIN jr ON jr.id=jl.x ORDER BY 1 DESC`, `R q p`},
		{`SELECT DISTINCT jw.k FROM jw RIGHT JOIN jr ON jr.a=jw.x ORDER BY 1 DESC`, `n m NULL`},
		{`SELECT DISTINCT jr.c FROM jw RIGHT JOIN jr ON jr.a=jw.x ORDER BY 1`, `P q R`},
		{`SELECT DISTINCT jr.c, jw.k FROM jw FULL JOIN jr ON jr.a=jw.x ORDER BY 1 DESC, 2 DESC`, `r|n R|m Q|n q|m P|m p|NULL NULL|N`},
		{`SELECT DISTINCT jr.c FROM jl RIGHT JOIN jr ON jr.a=jl.x LEFT JOIN jw ON jw.x=jr.a ORDER BY 1 DESC`, `r q P`},
		{`SELECT DISTINCT jw.k, jr.c FROM jl RIGHT JOIN jr ON jr.a=jl.x LEFT JOIN jw ON jw.x=jr.a ORDER BY 1 DESC, 2 DESC`, `n|r n|Q m|R m|q m|P NULL|P`},
		// An INTEGER or NUMERIC column keeps the REAL -2^63 beside the
		// integer it equals.
		{`SELECT DISTINCT a FROM h ORDER BY a`, `-9223372036854775808.0 5`},
		{`SELECT DISTINCT a FROM h ORDER BY a DESC`, `5 -9223372036854775808`},
		{`SELECT DISTINCT b FROM h ORDER BY b`, `-9223372036854775808 5`},
		{`SELECT DISTINCT b FROM h ORDER BY b DESC`, `5 -9223372036854775808.0`},
		{`SELECT DISTINCT a, b FROM h ORDER BY 1, 2`, `-9223372036854775808.0|-9223372036854775808 5|5`},
		{`SELECT DISTINCT a FROM h WHERE c>0 ORDER BY a`, `-9223372036854775808.0 5`},
		{`SELECT DISTINCT a FROM h ORDER BY a LIMIT 1`, `-9223372036854775808.0`},
		{`SELECT DISTINCT x.a FROM h x JOIN h y ON y.id=x.id ORDER BY x.a DESC`, `5 -9223372036854775808`},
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
