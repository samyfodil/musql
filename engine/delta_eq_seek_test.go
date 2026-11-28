package engine

import (
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

// TestDeltaEqSeekMatchesScan: an equality seek over a table whose log holds
// many rows (bucketed by deltaEqIndex) answers as with no seek, for probes of
// every type against log values of every type.
func TestDeltaEqSeekMatchesScan(t *testing.T) {
	compactionOffForTest = true
	defer func() { compactionOffForTest = false }()
	path := filepath.Join(t.TempDir(), "d.musq")
	stmts := []string{`CREATE TABLE t(id INTEGER PRIMARY KEY, k, n INTEGER)`, `CREATE INDEX tk ON t(k)`, `CREATE INDEX tn ON t(n)`}
	for i := 0; i < 500; i++ {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO t VALUES(%d, 'v%d', %d)`, i, i%50, i%7))
	}
	buildDB(t, path, stmts...)
	execDB(t, path, `VACUUM`)
	vals := []string{`5`, `5.0`, `5.5`, `'5'`, `'abc'`, `'ABC'`, `'abc  '`, `'Straße'`, `'STRASSE'`, `'K'`, `'k'`, `X'616263'`, `NULL`, `'v3'`, `'V3'`, `-0.0`, `0`}
	var w []string
	for i := 0; i < 400; i++ {
		w = append(w, fmt.Sprintf(`INSERT INTO t VALUES(%d, %s, %d)`, 1000+i, vals[i%len(vals)], i%5))
	}
	w = append(w, `UPDATE t SET k = 'abc' WHERE id % 31 = 0`, `DELETE FROM t WHERE id % 29 = 0`)
	execDB(t, path, w...)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	probes := []Value{{Typ: Int, I: 5}, {Typ: Float, F: 5}, {Typ: Float, F: 5.5}, {Typ: Text, S: []byte("5")},
		{Typ: Text, S: []byte("abc")}, {Typ: Text, S: []byte("ABC ")}, {Typ: Text, S: []byte("\u212a")}, {Typ: Text, S: []byte("v3")},
		{Typ: Blob, S: []byte("abc")}, {Typ: Null}, {Typ: Int, I: 0}, {Typ: Float, F: 0}, {Typ: Int, I: 3}}
	for _, q := range []string{`SELECT id FROM t WHERE k = ? ORDER BY id`, `SELECT id FROM t WHERE k = ? COLLATE NOCASE ORDER BY id`,
		`SELECT id FROM t WHERE n = ? ORDER BY id`, `SELECT count(*) FROM t a JOIN t b ON b.k = a.k WHERE a.k = ?`} {
		for _, p := range probes {
			indexSeeksOffForTest = true
			_, want, werr := db.QueryArgs(q+" -- ref", []Value{p})
			indexSeeksOffForTest = false
			_, got, gerr := db.QueryArgs(q, []Value{p})
			if werr != nil || gerr != nil {
				t.Fatalf("%s %v: %v / %v", q, p, gerr, werr)
			}
			if (len(got) > 0 || len(want) > 0) && !reflect.DeepEqual(got, want) {
				t.Fatalf("%s %v:\n got %v\nwant %v", q, p, got, want)
			}
		}
	}
}

// TestJoinOverLargeDeltaIsLinear: a join seeking a TEXT key once per outer
// row, over a table whose log holds thousands of rows, does not test the whole
// log on each seek. Before: 24k seeks x a ~3k-row log took ~3 s (a
// "sales JOIN sale_lines" app, 17 s at 12k sales).
func TestJoinOverLargeDeltaIsLinear(t *testing.T) {
	compactionOffForTest = true
	defer func() { compactionOffForTest = false }()
	path := filepath.Join(t.TempDir(), "j.musq")
	buildDB(t, path, `CREATE TABLE s(id TEXT PRIMARY KEY, d TEXT)`,
		`CREATE TABLE l(id TEXT PRIMARY KEY, sid TEXT, no INTEGER)`, `CREATE INDEX l_s ON l(sid, no)`,
		`WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM c WHERE i < 9999)
		 INSERT INTO s SELECT printf('S%07d', i), '2026-01-01' FROM c`,
		`INSERT INTO l SELECT id || '-1', id, 1 FROM s`, `INSERT INTO l SELECT id || '-2', id, 2 FROM s`)
	execDB(t, path, `VACUUM`)
	execDB(t, path, `WITH RECURSIVE c(i) AS (SELECT 10000 UNION ALL SELECT i+1 FROM c WHERE i < 12999)
		 INSERT INTO s SELECT printf('S%07d', i), '2026-02-01' FROM c`,
		`INSERT INTO l SELECT id || '-1', id, 1 FROM s WHERE d = '2026-02-01'`,
		`INSERT INTO l SELECT id || '-2', id, 2 FROM s WHERE d = '2026-02-01'`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{`SELECT count(*) FROM l JOIN s ON s.id = l.sid`, `SELECT count(*) FROM s JOIN l ON l.sid = s.id`} {
		t0 := time.Now()
		_, rows, err := db.QueryArgs(q, nil)
		el := time.Since(t0)
		if err != nil {
			t.Fatal(err)
		}
		if rows[0][0].I != 26000 {
			t.Fatalf("%s = %v, want 26000", q, rows[0][0])
		}
		t.Logf("%v %s", el, q)
		if el > 750*time.Millisecond {
			t.Errorf("%s took %v: a seek walks the whole log", q, el)
		}
	}
}

// TestDeltaEqCandidatesMatchWalk: the buckets return exactly the rows the plain
// walk keeps (certainlyUnequal), including a number probe against texts that are
// and are not numbers, and an infinity, which every text may spell.
func TestDeltaEqCandidatesMatchWalk(t *testing.T) {
	vals := []Value{{Typ: Int, I: 5}, {Typ: Float, F: 5}, {Typ: Float, F: 5.5}, {Typ: Text, S: []byte("5")},
		{Typ: Text, S: []byte(" 5.0")}, {Typ: Text, S: []byte("abc")}, {Typ: Text, S: []byte("ABC ")}, {Typ: Text, S: []byte("inf")},
		{Typ: Blob, S: []byte("abc")}, {Typ: Null}, {Typ: Int, I: 0}, {Typ: Float, F: math.Copysign(0, -1)}}
	live := map[int64][]Value{}
	for i := range 300 {
		if i%23 == 0 {
			live[int64(i)] = []Value{{Typ: Int, I: int64(i)}} // shorter than the column
			continue
		}
		live[int64(i)] = []Value{{Typ: Int, I: int64(i)}, vals[i%len(vals)]}
	}
	st := &segDeltaState{live: map[int]map[int64][]Value{0: live}}
	probes := append(vals, Value{Typ: Float, F: math.Inf(1)}, Value{Typ: Int, I: 7})
	for _, p := range probes {
		var want []int64
		for rid, v := range live {
			if 1 >= len(v) || !certainlyUnequal(v[1], p) {
				want = append(want, rid)
			}
		}
		got := st.eqCandidates(0, 1, p, nil)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("probe %v: got %d rows %v, want %d rows %v", p, len(got), got, len(want), want)
		}
	}
}
