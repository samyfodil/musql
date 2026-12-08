package compat

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	_ "github.com/samyfodil/musql/driver"
	"github.com/samyfodil/musql/engine"
)

// TestSegJoinAggregateMatchesC holds the columnar join aggregate
// (engine/segment_join.go) to C SQLite's answers on tables it can serve --
// INTEGER keys with no NULLs, the rows all in segments after VACUUM -- and
// checks that it served them, so a decline cannot pass for a match. The keys
// include rows naming a parent that does not exist, negative and far-apart
// rowids, and a sum whose terms may overflow, which the kernel replays.
func TestSegJoinAggregateMatchesC(t *testing.T) {
	setup := []string{
		`CREATE TABLE artists(id INTEGER PRIMARY KEY, name TEXT NOT NULL)`,
		`CREATE TABLE albums(id INTEGER PRIMARY KEY, artist_id INTEGER NOT NULL, year INTEGER NOT NULL, title TEXT)`,
		`CREATE TABLE tracks(id INTEGER PRIMARY KEY, album_id INTEGER NOT NULL, seconds INTEGER NOT NULL, plays INTEGER NOT NULL, rating REAL NOT NULL)`,
		`CREATE INDEX tracks_album ON tracks(album_id)`,
		`CREATE TABLE big(id INTEGER PRIMARY KEY, album_id INTEGER NOT NULL, v INTEGER NOT NULL)`,
		`INSERT INTO artists VALUES (-5,'neg'),(1,'a'),(2,'b'),(3,'c'),(1000000000000,'far')`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 80)
			INSERT INTO albums SELECT i, CASE i % 5 WHEN 0 THEN -5 WHEN 4 THEN 1000000000000 WHEN 3 THEN 77 ELSE i % 3 + 1 END, 1960 + i % 30, 'Album ' || (i % 7) FROM n`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 4000)
			INSERT INTO tracks SELECT i, CASE WHEN i % 50 = 0 THEN 500 + i ELSE 1 + i % 80 END, 100 + i % 250, (i * 7919) % 100000 - 30000, (i % 7) / 2.0 FROM n`,
		`INSERT INTO big VALUES (1, 1, 9223372036854775000), (2, 1, 900), (3, 2, -9223372036854775000), (4, 2, -900)`,
		`CREATE TABLE wide(id INTEGER PRIMARY KEY, album_id INTEGER NOT NULL, v INTEGER NOT NULL, r REAL NOT NULL)`,
		`INSERT INTO wide VALUES (1, 1, 2305843009213693952, 1e16), (2, 1, 2305843009213693952, 1.0), (3, 1, -2305843009213693952, -1e16),
			(4, 2, 3, 0.1), (5, 2, 5, 0.2), (6, 3, 7, 0.3), (7, 2, 1, 0.7), (8, 1, 2, 3.5), (9, 4, 4, 2)`,
		`CREATE TABLE tags(id INTEGER PRIMARY KEY, album_id INTEGER NOT NULL, tag, ci TEXT COLLATE NOCASE)`,
		`INSERT INTO tags VALUES (1, 1, 'rock', 'Rock'), (2, 2, 'Rock', 'rock'), (3, 3, 1, 'x'), (4, 4, '1', 'X'), (5, 5, NULL, NULL),
			(6, 6, 1.0, 'y'), (7, 7, x'01', 'Y'), (8, 8, NULL, 'z'), (9, 9, 'rock', 'ROCK'), (10, 10, 2.5, 'q')`,
		`CREATE TABLE w2(id INTEGER PRIMARY KEY, album_id INTEGER NOT NULL, r REAL NOT NULL)`,
		`INSERT INTO w2 VALUES (1, 7, 1e16), (2, 1, 1.0), (3, 7, -1e16), (4, 1, 0.1)`,
	}
	queries := []struct {
		q     string
		serve bool
	}{
		{`SELECT count(*) FROM albums al JOIN tracks t ON t.album_id = al.id`, true},
		{`SELECT count(*) FROM tracks t JOIN albums al ON al.id = t.album_id`, true},
		{`SELECT count(*), sum(t.seconds), min(t.plays), max(t.plays), count(t.seconds) FROM albums al JOIN tracks t ON t.album_id = al.id`, true},
		{`SELECT sum(t.plays) + 1, count(*) * 2 FROM tracks t JOIN albums al ON al.id = t.album_id`, true},
		{`SELECT count(*), sum(al.year) FROM artists ar JOIN albums al ON al.artist_id = ar.id JOIN tracks t ON t.album_id = al.id`, true},
		{`SELECT count(*), max(ar.id) FROM tracks t JOIN albums al ON al.id = t.album_id JOIN artists ar ON ar.id = al.artist_id`, true},
		{`SELECT count(*) FROM albums al JOIN artists ar ON ar.id = al.artist_id`, true},
		{`SELECT count(*), sum(t.seconds) FROM albums al JOIN tracks t ON t.album_id = al.id WHERE al.id > 1000`, true},
		{`SELECT sum(t.rating) FROM albums al JOIN tracks t ON t.album_id = al.id`, true},
		{`SELECT sum(b.v) FROM albums al JOIN big b ON b.album_id = al.id`, true},
		{`SELECT count(*), sum(b.v) FROM big b JOIN albums al ON al.id = b.album_id WHERE b.id < 0`, true},
		// Each table's own WHERE terms filter its rows.
		{`SELECT count(*), sum(t.seconds) FROM albums al JOIN tracks t ON t.album_id = al.id WHERE t.plays > 5000 AND al.year < 1977 AND t.seconds BETWEEN 120 AND 300`, true},
		{`SELECT count(*), sum(t.seconds) FROM albums al JOIN tracks t ON t.album_id = al.id WHERE t.plays > 5000 AND al.year < 1977 AND t.seconds >= 120`, true},
		{`SELECT count(*), sum(t.seconds) FROM albums al JOIN tracks t ON t.album_id = al.id WHERE al.year <> 1971`, true},
		{`SELECT al.id, count(*), max(t.plays) FROM albums al JOIN tracks t ON t.album_id = al.id WHERE t.plays >= ? GROUP BY al.id`, true},
		{`SELECT ar.name, count(*) FROM artists ar JOIN albums al ON al.artist_id = ar.id JOIN tracks t ON t.album_id = al.id WHERE ar.name > 'a' AND t.rating < 2.5 AND al.year = '1975' GROUP BY ar.name`, true},
		// The loop seeks tracks by its index here, which reads fewer rows than
		// the kernel's scan, so the kernel leaves it, and the g.ci query below, to the loop.
		{`SELECT count(*) FROM albums al JOIN tracks t ON t.album_id = al.id WHERE t.rating = 1 AND t.id % 3 = 0`, false},
		{`SELECT count(*) FROM tags g JOIN tracks t ON t.album_id = g.id WHERE g.tag > 0 AND g.tag < 'S'`, true},
		{`SELECT count(*) FROM tags g JOIN tracks t ON t.album_id = g.id WHERE g.ci = 'rock'`, false},
		// GROUP BY: streamed when the groups arrive in scan order, sorted
		// otherwise; bare columns read the group's first joined row.
		{`SELECT al.id, count(*), sum(t.seconds), min(t.plays), max(t.plays) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT al.id, al.year, t.id, t.seconds, count(*) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT al.id, ar.name, count(*), sum(t.plays) FROM albums al JOIN artists ar ON ar.id = al.artist_id JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT ar.name, sum(t.plays), t.id, al.id FROM artists ar JOIN albums al ON al.artist_id = ar.id JOIN tracks t ON t.album_id = al.id GROUP BY ar.id`, true},
		{`SELECT al.year, count(*), sum(t.seconds), t.id FROM tracks t JOIN albums al ON al.id = t.album_id GROUP BY al.year`, true},
		{`SELECT t.album_id, count(*) FROM tracks t JOIN albums al ON al.id = t.album_id GROUP BY t.album_id`, true},
		{`SELECT al.id, count(*) AS n FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id HAVING n > 49 AND sum(t.plays) > 0`, true},
		{`SELECT al.id, sum(t.plays) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id LIMIT 4 OFFSET 3`, true},
		{`SELECT al.year, sum(t.plays) AS s FROM tracks t JOIN albums al ON al.id = t.album_id GROUP BY al.year ORDER BY s DESC`, true},
		{`SELECT al.id, count(*) + max(t.seconds), (SELECT name FROM artists WHERE id = al.artist_id) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT ar.name, count(*) FROM artists ar JOIN albums al ON al.artist_id = ar.id JOIN tracks t ON t.album_id = al.id GROUP BY ar.name`, true},
		// Keys that are not integers group by their value, BINARY only.
		{`SELECT g.tag, count(*), sum(t.seconds) FROM tags g JOIN tracks t ON t.album_id = g.id GROUP BY g.tag`, true},
		{`SELECT g.tag COLLATE NOCASE, count(*) FROM tags g JOIN tracks t ON t.album_id = g.id GROUP BY g.tag COLLATE NOCASE`, true},
		{`SELECT g.ci, count(*) FROM tags g JOIN tracks t ON t.album_id = g.id GROUP BY g.ci`, true},
		{`SELECT g.tag, count(*) FROM tracks t JOIN tags g ON g.id = t.album_id GROUP BY g.tag ORDER BY 2 DESC, 1`, true},
		{`SELECT al.id, max(t.plays), t.id FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT al.id, sum(t.rating) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT al.id, group_concat(t.id) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		// LEFT JOIN: an outer row nothing matches still counts, with NULLs,
		// terms in the ON clause deciding what matches.
		{`SELECT count(*), count(t.id), sum(t.seconds), max(t.plays), avg(t.seconds) FROM albums al LEFT JOIN tracks t ON t.album_id = al.id`, true},
		{`SELECT al.id, count(t.id), sum(t.seconds), min(t.plays) FROM albums al LEFT JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT al.id, count(*), count(t.id), total(t.rating) FROM albums al LEFT JOIN tracks t ON t.album_id = al.id AND t.plays > 60000 GROUP BY al.id`, true},
		{`SELECT al.year, count(t.id), count(*) FROM albums al LEFT JOIN tracks t ON t.album_id = al.id AND t.seconds > 340 GROUP BY al.year`, true},
		{`SELECT count(*), count(al.id), sum(al.year) FROM tracks t LEFT JOIN albums al ON al.id = t.album_id`, true},
		{`SELECT al.id, count(*), count(al.year) FROM tracks t LEFT JOIN albums al ON al.id = t.album_id AND al.year > 1975 GROUP BY al.id`, true},
		{`SELECT t.album_id, count(al.id), max(al.year) FROM tracks t LEFT JOIN albums al ON al.id = t.album_id GROUP BY t.album_id`, true},
		{`SELECT al.year, count(*), count(DISTINCT t.album_id) FROM albums al LEFT JOIN tracks t ON t.album_id = al.id AND t.id < 100 GROUP BY al.year`, true},
		{`SELECT ar.id, count(al.id) FROM artists ar LEFT JOIN albums al ON al.artist_id = ar.id GROUP BY ar.id`, true},
		// ORDER BY ... LIMIT: only rows that can be kept reach the sorter.
		{`SELECT al.id, t.id, t.plays FROM albums al JOIN tracks t ON t.album_id = al.id ORDER BY t.plays DESC LIMIT 10`, true},
		{`SELECT t.id, t.seconds FROM albums al JOIN tracks t ON t.album_id = al.id ORDER BY t.seconds LIMIT 7 OFFSET 30`, true},
		// Albums first: the rows tied on the key reach the sorter album by
		// album, not in the tracks' own order, and the sorter keeps the
		// earliest.
		{`SELECT al.id, t.id, t.seconds FROM albums al CROSS JOIN tracks t ON t.album_id = al.id ORDER BY t.seconds LIMIT 12 OFFSET 40`, true},
		{`SELECT al.id, t.id FROM albums al CROSS JOIN tracks t ON t.album_id = al.id ORDER BY t.seconds % 3 DESC LIMIT 20`, true},
		{`SELECT t.id, al.year FROM tracks t JOIN albums al ON al.id = t.album_id ORDER BY al.year DESC LIMIT 25`, true},
		{`SELECT t.id, al.year FROM tracks t JOIN albums al ON al.id = t.album_id ORDER BY al.year, t.seconds DESC LIMIT 12`, true},
		{`SELECT t.id, g.tag FROM tracks t JOIN tags g ON g.id = t.album_id ORDER BY g.tag LIMIT 9`, true},
		{`SELECT t.id, t.rating FROM albums al JOIN tracks t ON t.album_id = al.id ORDER BY t.rating DESC LIMIT 15`, true},
		{`SELECT t.id FROM albums al JOIN tracks t ON t.album_id = al.id WHERE t.plays > 1000 ORDER BY t.id DESC LIMIT 3`, true},
		{`SELECT t.id, t.seconds + al.year FROM albums al JOIN tracks t ON t.album_id = al.id ORDER BY t.seconds LIMIT 100000`, true},
		{`SELECT al.id, al.year FROM tracks t JOIN albums al ON al.id = t.album_id ORDER BY al.year LIMIT 1`, true},
		{`SELECT t.id FROM albums al LEFT JOIN tracks t ON t.album_id = al.id ORDER BY t.plays LIMIT 5`, true},
		// DISTINCT over INTEGER arguments.
		{`SELECT count(DISTINCT t.album_id), count(*), sum(DISTINCT t.seconds % 7) FROM tracks t JOIN albums al ON al.id = t.album_id`, true},
		// Terms that are expressions: a LIKE, a function, a column as a truth.
		{`SELECT al.id, count(*) FROM albums al JOIN tracks t ON t.album_id = al.id WHERE t.id LIKE '1%' AND abs(t.plays) > 10000 GROUP BY al.id`, true},
		{`SELECT count(*), sum(t.seconds) FROM albums al JOIN tracks t ON t.album_id = al.id WHERE t.rating AND al.year % 3 = 1`, true},
		{`SELECT g.tag, count(*) FROM tracks t JOIN tags g ON g.id = t.album_id WHERE g.tag LIKE 'r%' GROUP BY g.tag`, true},
		{`SELECT count(*) FROM tracks t JOIN tags g ON g.id = t.album_id WHERE g.ci GLOB '[rR]*' OR g.tag IS NULL`, true},
		// Equalities between ordinary columns: a self-join, a join on values.
		{`SELECT count(*), sum(t2.seconds) FROM tracks t1 JOIN tracks t2 ON t2.album_id = t1.album_id WHERE t1.id < 200`, true},
		{`SELECT t1.album_id, count(*) FROM tracks t1 JOIN tracks t2 ON t2.album_id = t1.album_id WHERE t1.id < 300 AND t2.id < 300 GROUP BY t1.album_id`, true},
		{`SELECT al.year, count(*) FROM albums al JOIN tracks t ON t.seconds = al.year - 1700 GROUP BY al.year`, true},
		{`SELECT count(*), count(t.id) FROM albums al LEFT JOIN tracks t ON t.seconds = al.year - 1700`, true},
		// FILTER and an aggregate's own ORDER BY replay through the step.
		{`SELECT al.id, count(*) FILTER (WHERE t.plays > 0), sum(t.seconds) FILTER (WHERE t.rating > 1) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT group_concat(t.id, ',' ORDER BY t.seconds DESC, t.id) FROM albums al JOIN tracks t ON t.album_id = al.id WHERE t.id < 60`, true},
		// CASE and IFNULL: jumps that meet again inside the expression.
		{`SELECT al.id, sum(CASE WHEN t.seconds > 300 THEN 1 ELSE 0 END), count(*) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT sum(CASE t.seconds % 3 WHEN 0 THEN t.plays WHEN 1 THEN -t.plays END), total(ifnull(t.rating, -1)) FROM albums al JOIN tracks t ON t.album_id = al.id`, true},
		{`SELECT CASE WHEN al.year > 1980 THEN 'new' ELSE 'old' END AS era, count(*) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY era`, true},
		{`SELECT count(*) FROM albums al JOIN tracks t ON t.album_id = al.id WHERE CASE WHEN t.seconds > 200 THEN t.plays > 0 ELSE t.plays < 0 END`, true},
		{`SELECT count(*) FROM albums al JOIN tracks t ON t.album_id = al.id WHERE t.seconds > 340 OR t.plays < -29000`, true},
		// Expressions over one table's columns, computed once per row of it.
		{`SELECT al.id, sum(t.seconds * t.plays), max(t.seconds - 100), count(t.seconds / 7) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT al.year / 10, count(*), sum(t.seconds) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.year / 10`, true},
		{`SELECT al.year % 4, total(t.rating * 2), avg(t.seconds + 0.5) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY 1`, true},
		{`SELECT count(1), sum(1), sum(length(g.tag)), count(abs(t.plays)) FROM tracks t JOIN tags g ON g.id = t.album_id`, true},
		{`SELECT upper(g.tag), count(*) FROM tracks t JOIN tags g ON g.id = t.album_id GROUP BY upper(g.tag)`, true},
		{`SELECT sum(t.seconds * al.year) FROM albums al JOIN tracks t ON t.album_id = al.id`, true},
		{`SELECT sum(t.plays * t.plays * t.plays) FROM albums al JOIN tracks t ON t.album_id = al.id`, true},
		{`SELECT al.id, sum(random() % 2 * 0) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT al.id, count(coalesce(t.id, 0)) FROM albums al LEFT JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT count(DISTINCT t.album_id), count(*), sum(DISTINCT al.year) FROM tracks t JOIN albums al ON al.id = t.album_id`, true},
		{`SELECT al.artist_id, count(DISTINCT t.seconds), avg(DISTINCT t.plays), total(DISTINCT al.year), count(t.seconds) FROM tracks t JOIN albums al ON al.id = t.album_id GROUP BY al.artist_id`, true},
		{`SELECT al.id, count(DISTINCT t.seconds), sum(t.seconds) FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`, true},
		{`SELECT count(DISTINCT t.rating) FROM tracks t JOIN albums al ON al.id = t.album_id`, true},
		{`SELECT ar.name, group_concat(al.year, '/'), json_group_array(al.id), min(al.title) FROM artists ar JOIN albums al ON al.artist_id = ar.id GROUP BY ar.id`, true},
		{`SELECT ar.id, group_concat(t.id ORDER BY t.plays) FROM artists ar JOIN albums al ON al.artist_id = ar.id JOIN tracks t ON t.album_id = al.id GROUP BY ar.id`, true},
		{`SELECT count(DISTINCT w.v), sum(DISTINCT w.album_id) FROM wide w JOIN albums al ON al.id = w.album_id`, true},
		{`SELECT b.album_id, sum(b.v) FROM big b JOIN albums al ON al.id = b.album_id GROUP BY b.album_id`, true},
		// Sums the order-strict check has to judge from the values' window.
		{`SELECT w.album_id, sum(w.v), count(*) FROM wide w JOIN albums al ON al.id = w.album_id GROUP BY w.album_id`, true},
		{`SELECT al.id, sum(w.v), al.year FROM albums al JOIN wide w ON w.album_id = al.id GROUP BY al.id HAVING sum(w.v) <> 0`, true},
		// REAL sums depend on the order the values are added in.
		{`SELECT al.id, sum(w.r), total(w.r), avg(w.r), count(w.r) FROM albums al JOIN wide w ON w.album_id = al.id GROUP BY al.id`, true},
		{`SELECT sum(w.r), avg(w.r), avg(w.v) FROM wide w JOIN albums al ON al.id = w.album_id`, true},
		{`SELECT ar.id, round(avg(t.rating), 2), sum(t.seconds) / 60 FROM artists ar JOIN albums al ON al.artist_id = ar.id JOIN tracks t ON t.album_id = al.id GROUP BY ar.id`, true},
		{`SELECT al.artist_id, sum(w.r) FROM wide w JOIN albums al ON al.id = w.album_id GROUP BY al.artist_id`, true},
		{`SELECT * FROM (SELECT al.id AS a, count(*) AS n, round(avg(t.rating), 2) AS r FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id) WHERE n > 40`, true},
		// Albums 1 and 7 share an artist, and album 7's rows come first in the
		// table but second in the loop: a REAL sum cannot be replayed in order.
		{`SELECT ar.id, sum(x.r), count(*) FROM artists ar CROSS JOIN albums al ON al.artist_id = ar.id CROSS JOIN w2 x ON x.album_id = al.id GROUP BY ar.id`, true},
		{`SELECT ar.id, sum(x.r), count(*) FROM artists ar JOIN albums al ON al.artist_id = ar.id JOIN w2 x ON x.album_id = al.id GROUP BY ar.id`, true},
	}

	dir := t.TempDir()
	open := func(driver, name string) *sql.DB {
		db, err := sql.Open(driver, filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		for _, s := range setup {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s %s: %v", driver, s, err)
			}
		}
		return db
	}
	c, m := open("sqlite3", "c.db"), open("sqlite", "m.musq")
	if _, err := m.Exec("VACUUM"); err != nil {
		t.Fatal(err)
	}
	read := func(db *sql.DB, q string) (string, error) {
		var out []any
		var args []any
		if strings.Contains(q, "?") {
			args = append(args, 40000)
		}
		rows, err := db.Query(q, args...)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return "", err
			}
			out = append(out, vals)
		}
		return fmt.Sprint(out), rows.Err()
	}
	for _, tc := range queries {
		want, werr := read(c, tc.q)
		engine.SegJoinHitsForTest()
		got, gerr := read(m, tc.q)
		hits := engine.SegJoinHitsForTest()
		if (werr == nil) != (gerr == nil) || werr == nil && want != got {
			t.Errorf("%s:\n  C     %s %v\n  musql %s %v", tc.q, want, werr, got, gerr)
		}
		if served := hits > 0; engine.JITEnabled() && served != tc.serve {
			t.Errorf("%s: served by the join kernel %v, want %v", tc.q, served, tc.serve)
		}
	}
}

// TestSegJoinFollowsWrites interleaves writes with join aggregates on one
// connection, whose rows the join kernel reads from the write session's store
// and the log as much as from segments, and keeps between statements while the
// rows stay the same: every answer must be C SQLite's after every kind of
// write -- appends, which extend what it kept, and everything else, which must
// not be mistaken for one.
func TestSegJoinFollowsWrites(t *testing.T) {
	setup := []string{
		`CREATE TABLE albums(id INTEGER PRIMARY KEY, artist_id INTEGER NOT NULL, year INTEGER NOT NULL)`,
		`CREATE TABLE tracks(id INTEGER PRIMARY KEY, album_id INTEGER NOT NULL, seconds INTEGER NOT NULL, rating REAL NOT NULL)`,
		`CREATE INDEX tracks_album ON tracks(album_id)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 30)
			INSERT INTO albums SELECT i, 1 + i % 4, 1970 + i % 9 FROM n`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 900)
			INSERT INTO tracks SELECT i, 1 + i % 31, 60 + i % 200, (i % 9) / 4.0 FROM n`,
	}
	queries := []string{
		`SELECT count(*), sum(t.seconds), avg(t.rating) FROM albums al JOIN tracks t ON t.album_id = al.id`,
		`SELECT al.id, count(*), sum(t.seconds), max(t.seconds), t.id FROM albums al JOIN tracks t ON t.album_id = al.id GROUP BY al.id`,
		`SELECT al.year, sum(t.seconds), total(t.rating) FROM tracks t JOIN albums al ON al.id = t.album_id GROUP BY al.year`,
	}
	writes := []string{
		`INSERT INTO tracks(album_id, seconds, rating) VALUES (3, 1000, 0.5)`,
		`INSERT INTO tracks(album_id, seconds, rating) VALUES (3, 7, 0.25), (31, 9, 1.0), (4, 11, 2.5)`,
		`UPDATE tracks SET seconds = seconds + 1 WHERE id % 50 = 0`,
		`INSERT INTO tracks(album_id, seconds, rating) VALUES (5, 3, 0.75)`,
		`DELETE FROM tracks WHERE id % 97 = 0`,
		`INSERT INTO tracks(id, album_id, seconds, rating) VALUES (-4, 2, 5, 0.5)`,
		`INSERT INTO tracks(album_id, seconds, rating) VALUES (2, 8, 1.5)`,
		`INSERT INTO albums(id, artist_id, year) VALUES (32, 1, 1999)`,
		`INSERT INTO tracks(album_id, seconds, rating) VALUES (32, 40, 3.0)`,
		`UPDATE albums SET year = 2001 WHERE id = 7`,
		`BEGIN`,
		`INSERT INTO tracks(album_id, seconds, rating) VALUES (6, 17, 0.5)`,
		// A change that is not an append, then one that is, before the next
		// read: what was kept may not just be extended.
		`UPDATE tracks SET seconds = seconds * 2 WHERE album_id = 6; INSERT INTO tracks(album_id, seconds, rating) VALUES (6, 19, 0.5)`,
		`DELETE FROM tracks WHERE id = 5; INSERT INTO tracks(album_id, seconds, rating) VALUES (6, 23, 0.5)`,
		`INSERT INTO tracks(album_id, seconds, rating) VALUES (7, 123, 0.5)`,
		`INSERT INTO tracks(album_id, seconds, rating) VALUES (8, 321, 0.5)`,
		`ROLLBACK`,
		`INSERT INTO tracks(album_id, seconds, rating) VALUES (9, 1, 0.125)`,
		`DELETE FROM tracks WHERE album_id = 1`,
		`INSERT INTO tracks(album_id, seconds, rating) VALUES (1, 2, 0.5)`,
		`VACUUM`,
		`INSERT INTO tracks(album_id, seconds, rating) VALUES (10, 3, 0.5)`,
		`DELETE FROM albums WHERE id = 10`,
	}
	dir := t.TempDir()
	open := func(driver, name string) *sql.DB {
		db, err := sql.Open(driver, filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		for _, s := range setup {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s %s: %v", driver, s, err)
			}
		}
		return db
	}
	c, m := open("sqlite3", "c.db"), open("sqlite", "m.musq")
	read := func(db *sql.DB, q string) (string, error) {
		var out []any
		rows, err := db.Query(q)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return "", err
			}
			out = append(out, vals)
		}
		return fmt.Sprint(out), rows.Err()
	}
	engine.SegJoinHitsForTest()
	check := func(after string) {
		for _, q := range queries {
			want, werr := read(c, q)
			got, gerr := read(m, q)
			if (werr == nil) != (gerr == nil) || want != got {
				t.Errorf("after %s, %s:\n  C     %s %v\n  musql %s %v", after, q, want, werr, got, gerr)
			}
		}
	}
	check("setup")
	for _, w := range writes {
		for _, db := range []*sql.DB{c, m} {
			if _, err := db.Exec(w); err != nil {
				t.Fatalf("%s: %v", w, err)
			}
		}
		check(w)
	}
	if engine.SegJoinHitsForTest() == 0 && engine.JITEnabled() {
		t.Error("the join kernel answered nothing")
	}
}
