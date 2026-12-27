package engine_test

import (
	"database/sql"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	_ "github.com/samyfodil/musql/driver"
)

// TestJSONEachAllocatesTheSameForEachItem: json is the whole input, and every
// row of a scan reports it. A copy for each row makes a list of n items cost
// n*n bytes: 1.5 GB for 15,000 of them.
func TestJSONEachAllocatesTheSameForEachItem(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "j.musq"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		"CREATE TABLE doc(n INTEGER PRIMARY KEY, j)",
		"CREATE TABLE fire(j)",
		"CREATE TABLE x(v)",
		"CREATE TABLE dst(v)",
		"INSERT INTO x VALUES (1), (123456)",
		"CREATE TRIGGER tr AFTER INSERT ON fire BEGIN INSERT INTO dst SELECT value FROM json_each(NEW.j); END",
	} {
		exec(q)
	}
	list := func(n int) string { return "[" + strings.Repeat("123456,", n-1) + "123456]" }
	sizes := [2]int{1000, 8000}
	for _, n := range sizes {
		exec("INSERT INTO doc VALUES (?, ?)", n, list(n))
	}
	for _, q := range []string{
		"SELECT sum(value) FROM json_each(?1)",
		"SELECT sum(value) FROM json_tree(?1)",
		"SELECT sum(value) FROM jsonb_each(?1)",
		"SELECT sum(value) FROM json_each(jsonb(?1))",
		"SELECT sum(atom) FROM jsonb_tree(jsonb(?1))",
		"SELECT sum(length(json) + length(root)) FROM json_each(?1)",
		"SELECT count(*) FROM x JOIN json_each(?1) e ON e.value = x.v",
		"SELECT sum(e.value) FROM doc, json_each(doc.j) e WHERE doc.n = ?2",
		"SELECT sum(e.value) FROM doc, json_tree(doc.j) e WHERE doc.n = ?2",
		"SELECT count(*) FROM x WHERE v IN (SELECT value FROM json_each(?1))",
		"INSERT INTO dst SELECT value FROM json_each(?1)",
		"INSERT INTO fire VALUES (?1)",
	} {
		var per [2]uint64
		for i, n := range sizes {
			args := []any{list(n), n}
			if !strings.Contains(q, "?2") {
				args = args[:1]
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			if strings.HasPrefix(q, "INSERT") {
				exec(q, args...)
			} else {
				var got any
				if err := db.QueryRow(q, args...).Scan(&got); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			runtime.ReadMemStats(&after)
			per[i] = (after.TotalAlloc - before.TotalAlloc) / uint64(n)
		}
		t.Logf("%5d %5d  %s", per[0], per[1], q)
		if per[1] > per[0]*3/2 {
			t.Errorf("%s: %d bytes for each of %d items, %d for each of %d", q, per[0], sizes[0], per[1], sizes[1])
		}
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM dst").Scan(&n); err != nil || n != 2*(sizes[0]+sizes[1]) {
		t.Errorf("dst holds %d rows, %v", n, err)
	}
}
