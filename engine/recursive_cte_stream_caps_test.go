package engine_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRecursiveCTEStreamedPastTheRowCap: a recursion streamed into consumers
// that keep few of its rows answers past cteRecursionRowCap, as C does (#70,
// #577), and one nothing ends runs until its statement is interrupted, as in
// C. What stays in memory is still capped: the bytes its holder keeps, and,
// under a consumer that gathers every row, the old row cap.
func TestRecursiveCTEStreamedPastTheRowCap(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "r.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, c := range recursiveStreamAnswers {
		rows, err := db.Query(c.q)
		if err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		var got []string
		for rows.Next() {
			var v any
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprint(v))
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		rows.Close()
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.q, s, c.want)
		}
	}
	for _, q := range []string{
		"WITH RECURSIVE c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c) SELECT x FROM c WHERE x < 0",
		"WITH RECURSIVE c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c",
		"WITH RECURSIVE c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c), r(m) AS (SELECT max(x) FROM c) SELECT m FROM r",
		"WITH RECURSIVE c(x, y) AS (VALUES(1, 1) UNION ALL SELECT x+1, y FROM c UNION ALL SELECT x+1, y+1 FROM c) SELECT count(*) FROM c",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		start := time.Now()
		rows, err := db.QueryContext(ctx, q)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		cancel()
		if err == nil || !strings.Contains(err.Error(), "interrupted") || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v, want interrupted by the deadline", q, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: stopped after %v", q, d)
		}
	}
	for _, c := range []struct{ q, want string }{
		{"WITH RECURSIVE c(x, y) AS (VALUES(1, zeroblob(100000)) UNION ALL SELECT x+1, y FROM c) SELECT x, y FROM c",
			"bytes of result rows"},
		{"WITH RECURSIVE c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c) SELECT group_concat(x) FROM c",
			"internal row limit (possible non-terminating recursion relying on an outer LIMIT"},
	} {
		rows, err := db.Query(c.q)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error containing %q", c.q, err, c.want)
		}
	}
}

// recursiveStreamAnswers are recursions of more rows than cteRecursionRowCap
// whose consumers keep few of them; compat-harness checks the same answers
// against C SQLite.
var recursiveStreamAnswers = []struct{ q, want string }{
	// More content than cteRecursionByteCap, read by aggregates that keep one
	// value: straight from the statement, and from another CTE's body (#578).
	{"WITH RECURSIVE c(x, y) AS (VALUES(1, zeroblob(100000)) UNION ALL SELECT x+1, y FROM c WHERE x < 6000) " +
		"SELECT max(x) + sum(length(y)) FROM c",
		"600006000"},
	{"WITH RECURSIVE c(x, y) AS (VALUES(1, zeroblob(100000)) UNION ALL SELECT x+1, y FROM c WHERE x < 6000), " +
		"k(n) AS (VALUES(6000)), r(m) AS (SELECT min(x) FROM c, k WHERE x * 2 > n) SELECT m FROM r",
		"3001"},
	{"WITH RECURSIVE c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c WHERE x < 400000) SELECT x FROM c WHERE x % 100000 = 0",
		"100000 200000 300000 400000"},
	{"SELECT * FROM (WITH RECURSIVE c(x) AS (VALUES(1) UNION SELECT x+1 FROM c WHERE x < 350000) SELECT x FROM c WHERE x = 350000)",
		"350000"},
	{"SELECT * FROM (WITH RECURSIVE d(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM d WHERE n < 1), " +
		"x(v, i) AS (SELECT 0, 0 UNION ALL SELECT v*2+n, i+1 FROM x, d WHERE i < 18) " +
		"SELECT v FROM x WHERE i = 18 AND v % 65536 = 0)",
		"0 65536 131072 196608"},
	// More rows than the streamed row cap there was (#577).
	{"WITH RECURSIVE c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c WHERE x < 3500000) SELECT count(*) FROM c WHERE x % 7 = 0",
		"500000"},
	// The recursion is the second arm of a streamed UNION ALL: the arm that
	// starts once the first is done keeps the chain's holder.
	{"SELECT * FROM (SELECT 0 AS x UNION ALL SELECT x FROM (WITH RECURSIVE c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c WHERE x < 400000) " +
		"SELECT x FROM c WHERE x % 100000 = 0))",
		"0 100000 200000 300000 400000"},
}
