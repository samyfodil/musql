package engine

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"testing"
)

// TestPKMixMatchesSort: "WHERE <PRIMARY KEY prefix> ORDER BY <the rest>" over a
// WITHOUT ROWID table with rows in the log and in an open transaction answers
// as the same rows built whole and sorted do.
func TestPKMixMatchesSort(t *testing.T) {
	compactionOffForTest = true
	defer func() { compactionOffForTest = false }()
	path := filepath.Join(t.TempDir(), "m.musq")
	buildDB(t, path,
		`CREATE TABLE j(c INT, i INT, h TEXT, PRIMARY KEY(c, i)) WITHOUT ROWID`,
		`CREATE TABLE d(c INT, i INT, h TEXT, PRIMARY KEY(c, i DESC)) WITHOUT ROWID`,
		`CREATE TABLE n(c TEXT COLLATE NOCASE, i TEXT, k REAL, h, PRIMARY KEY(c, i, k)) WITHOUT ROWID`,
		`WITH RECURSIVE s(s) AS (SELECT 1 UNION ALL SELECT s+1 FROM s WHERE s < 3000)
			INSERT INTO j SELECT s%3, (s*7919)%3001, 'h'||s FROM s`,
		`INSERT INTO d SELECT * FROM j`,
		`INSERT INTO n SELECT CASE c WHEN 0 THEN 'ab' WHEN 1 THEN 'Cd' ELSE 'x' END, 'k'||(i%50), i, h FROM j`)
	execDB(t, path, `VACUUM`, `ALTER TABLE j ADD COLUMN z DEFAULT 'dz'`)
	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Discard()
	rng := rand.New(rand.NewPCG(9, 1))
	check := func(at string, q func(string) (string, error)) {
		t.Helper()
		c, dir, lim := rng.IntN(4), []string{"", " DESC"}[rng.IntN(2)], 1+rng.IntN(90)
		off := []int{0, 0, rng.IntN(60), rng.IntN(1400)}[rng.IntN(4)]
		tail := fmt.Sprintf("LIMIT %d OFFSET %d", lim, off)
		if rng.IntN(4) == 0 {
			tail = ""
		}
		name := []string{"ab", "AB", "cD", "X"}[c]
		for _, f := range [][2]string{
			{"j", fmt.Sprintf(`WHERE c = %d ORDER BY i%s %s`, c, dir, tail)},
			{"d", fmt.Sprintf(`WHERE c = %d ORDER BY i%s %s`, c, dir, tail)},
			{"j", fmt.Sprintf(`WHERE c = %d ORDER BY c, i%s %s`, c, dir, tail)},
			{"d", fmt.Sprintf(`WHERE c = %d AND i %% 3 = 1 ORDER BY i%s %s`, c, dir, tail)},
			{"n", fmt.Sprintf(`WHERE c = '%s' ORDER BY i%s, k%s %s`, name, dir, dir, tail)},
			{"n", fmt.Sprintf(`WHERE c = '%s' AND i = 'k7' ORDER BY k%s %s`, name, dir, tail)},
			{"n", fmt.Sprintf(`WHERE c = '%s' ORDER BY i%s, k %s`, name, dir, tail)},
		} {
			got, err := q(`SELECT * FROM ` + f[0] + ` ` + f[1])
			if err != nil {
				t.Fatalf("%s: %s: %v", at, f[1], err)
			}
			want, err := q(`SELECT * FROM (SELECT * FROM ` + f[0] + ` ORDER BY h LIMIT -1) ` + f[1])
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("%s: %s %s\n got %.700s\nwant %.700s", at, f[0], f[1], got, want)
			}
		}
		got, _ := q(fmt.Sprintf(`SELECT max(i), min(i) FROM j WHERE c = %d`, c))
		if want, _ := q(fmt.Sprintf(`SELECT max(i), min(i) FROM (SELECT * FROM j ORDER BY h LIMIT -1) WHERE c = %d`, c)); got != want {
			t.Fatalf("%s: max and min %s, want %s", at, got, want)
		}
	}
	session := func(q string) (string, error) {
		_, rows, err := s.Query(q, nil)
		return fmt.Sprint(typedRows(rows)), err
	}
	served := segPKMixesServed.Load()
	for i := range 250 {
		c, k := rng.IntN(4), rng.IntN(3100)
		if i%50 == 40 { // the last rows and the first, gone
			k = -1
		}
		tb := []string{"j", "d"}[rng.IntN(2)]
		q := []string{
			fmt.Sprintf(`INSERT OR REPLACE INTO %s(c, i, h) VALUES(%d, %d, 'new%d')`, tb, c, k, i),
			fmt.Sprintf(`DELETE FROM %s WHERE c = %d AND i = %d`, tb, c, k),
			fmt.Sprintf(`UPDATE %s SET h = 'u%d' WHERE c = %d AND i < %d`, tb, i, c, k/20),
			fmt.Sprintf(`UPDATE OR REPLACE %s SET i = i + 1 WHERE c = %d AND i > %d`, tb, c, 2950),
			fmt.Sprintf(`UPDATE OR REPLACE %s SET c = %d WHERE i = %d`, tb, c, k),
			fmt.Sprintf(`INSERT OR REPLACE INTO n VALUES('%s', 'k%d', %d, 'new')`, []string{"AB", "cd", "y", "aB"}[c], k%60, k),
			fmt.Sprintf(`DELETE FROM n WHERE c = 'ab' AND i = 'k%d'`, k%50),
		}[rng.IntN(7)]
		if k == -1 {
			q = fmt.Sprintf(`DELETE FROM %s WHERE c = %d AND i IN (SELECT max(i) FROM %s WHERE c = %d UNION SELECT min(i) FROM %s WHERE c = %d)`, tb, c, tb, c, tb, c)
		}
		if err := s.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if rng.IntN(3) > 0 { // else the write stays the session's own, uncommitted
			if _, err := s.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		check(fmt.Sprintf("write %d, %s", i, q), session)
	}
	if _, err := s.Commit(); err != nil {
		t.Fatal(err)
	}
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for range 20 {
		check("a reader's own view", func(q string) (string, error) {
			_, rows, err := p.Query(q)
			return fmt.Sprint(typedRows(rows)), err
		})
	}
	if n := segPKMixesServed.Load() - served; n < 500 {
		t.Fatalf("the merged walk answered %d queries", n)
	}
}
