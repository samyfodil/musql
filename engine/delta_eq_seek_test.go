package engine

import (
	"fmt"
	"math"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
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
// row, over a table whose log holds thousands of rows, reads buckets rather
// than testing the whole log on each seek. Before: 24k seeks x a ~3k-row log
// took ~3 s (a "sales JOIN sale_lines" app, 17 s at 12k sales).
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
	st := deltaStateOf(db)
	for _, q := range []string{`SELECT count(*) FROM l JOIN s ON s.id = l.sid`, `SELECT count(*) FROM s JOIN l ON l.sid = s.id`} {
		clear(st.eqCache)
		_, rows, err := db.QueryArgs(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if rows[0][0].I != 26000 {
			t.Fatalf("%s = %v, want 26000", q, rows[0][0])
		}
		built := 0
		for _, e := range st.eqCache {
			if e.idx != nil {
				built++
			}
		}
		if built == 0 {
			t.Errorf("%s: no seek over the log built its buckets", q)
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
	live[1000] = []Value{{Typ: Int, I: 1000}, {Typ: Float, F: math.NaN()}}
	rows := newDeltaRows(nil)
	for rid, v := range live {
		rows.putVals(rid, v)
	}
	st := &segDeltaState{live: map[int]*deltaRows{0: rows}}
	x := buildDeltaEqIndex(rows, 1)
	probes := append(vals, Value{Typ: Float, F: math.Inf(1)}, Value{Typ: Int, I: 7}, Value{Typ: Float, F: math.NaN()})
	for _, p := range probes {
		var want []int64
		for rid, v := range live {
			if 1 >= len(v) || !certainlyUnequal(v[1], p) {
				want = append(want, rid)
			}
		}
		slices.Sort(want)
		// A NaN no bucket can key is a candidate for every probe: a superset,
		// which the seek's own recheck drops.
		exact := func(got []int64) []int64 {
			got = slices.DeleteFunc(got, func(rid int64) bool { return rid == 1000 && !slices.Contains(want, 1000) })
			slices.Sort(got)
			return got
		}
		for range 4 {
			if got := exact(st.eqCandidates(0, 1, p, nil)); !slices.Equal(got, want) {
				t.Fatalf("probe %v: got %d rows %v, want %d rows %v", p, len(got), got, len(want), want)
			}
		}
		if p.Typ == Float && math.IsNaN(p.F) {
			continue // eqCandidates walks a NaN probe
		}
		if got := exact(x.candidates(rows, 1, p, nil)); !slices.Equal(got, want) {
			t.Fatalf("index, probe %v: got %d rows %v, want %d rows %v", p, len(got), got, len(want), want)
		}
	}
}

// TestDeltaEqIndexFollowsWrites: an index built over the log answers as the
// walk does after puts, rewrites and kills, without being built again for each.
func TestDeltaEqIndexFollowsWrites(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	val := func() Value {
		switch rng.IntN(5) {
		case 0:
			return Value{Typ: Int, I: int64(rng.IntN(6))}
		case 1:
			return Value{Typ: Float, F: float64(rng.IntN(6))}
		case 2:
			return Value{Typ: Blob, S: []byte{byte('a' + rng.IntN(3))}}
		case 3:
			return Value{Typ: Null}
		}
		return Value{Typ: Text, S: []byte([]string{"a", "A ", "3", "b", "c"}[rng.IntN(5)])}
	}
	rows := newDeltaRows(nil)
	st := &segDeltaState{live: map[int]*deltaRows{0: rows}, dead: map[int]map[int64]bool{}}
	live := map[int64][]Value{}
	put := func(rid int64) {
		live[rid] = []Value{{Typ: Int, I: rid}, val()}
		if rng.IntN(20) == 0 {
			live[rid] = live[rid][:1]
		}
		rows.putVals(rid, live[rid])
	}
	for rid := range int64(300) {
		put(rid)
	}
	builds, last := 0, (*deltaEqIndex)(nil)
	for i := range 6000 {
		if rid := rng.Int64N(500); rng.IntN(4) == 0 {
			st.kill(0, rid)
			delete(live, rid)
		} else {
			put(rid)
		}
		p := val()
		var want []int64
		for rid, v := range live {
			if 1 >= len(v) || !certainlyUnequal(v[1], p) {
				want = append(want, rid)
			}
		}
		got := st.eqCandidates(0, 1, p, []int64{-7})
		if got[0] != -7 {
			t.Fatal("what out held is gone")
		}
		got = got[1:]
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("write %d, probe %v: got %d rows, want %d", i, p, len(got), len(want))
		}
		if x := st.eqCache[[2]int{0, 1}].idx; x != last {
			builds, last = builds+1, x
		}
	}
	if builds == 0 || builds > 40 {
		t.Fatalf("%d builds for 6,000 writes", builds)
	}
}
