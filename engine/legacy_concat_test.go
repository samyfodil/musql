package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyConcatParseDiffers(t *testing.T) {
	for _, c := range []struct {
		expr string
		want bool
	}{
		{"a * b || c", true},
		{"a || b * c", true},
		{"a + b || c", true},
		{"a || b - c", true},
		{"a % 2 || 'x'", true},
		{"a || b -> '$.k'", true},
		{"a || b ->> 1", true},
		{"a -> b || c -> d", true},
		{"CAST(a AS TEXT) || b * c", true},
		{"f(x, a * b || c)", true},
		{"a || -b", true}, // both parses agree; reported all the same, which only costs a recomputation
		{"(a * b) || c", false},
		{"a * (b || c)", false},
		{"a -> '$.k' || b", false},
		{"a + b -> '$.k'", false},
		{"a * b ->> 1", false},
		{"f(a * b) || c", false},
		{"a || b || c", false},
		{"a || b = c + d", true}, // the two parses agree, as above
		{"'x || y' + 1", false},
		{"\"a||b\" * 2", false},
		{"a | b + c", false},
		{"a * b", false},
	} {
		if got := legacyConcatParseDiffers(c.expr); got != c.want {
			t.Errorf("legacyConcatParseDiffers(%q) = %v, want %v", c.expr, got, c.want)
		}
	}
}

func TestLegacyConcatTableOf(t *testing.T) {
	tbl := func(sql string, cols ...string) SegmentFileTable {
		return SegmentFileTable{Name: "g", SQL: sql, Cols: cols, IPK: -1}
	}
	if lt := legacyConcatTableOf(tbl("CREATE TABLE g(a, b, c AS (a || b) STORED, d AS (a * b) STORED)", "a", "b", "c", "d")); lt != nil {
		t.Errorf("no generated column parses differently, yet columns %v are recomputed", lt.fix)
	}
	if lt := legacyConcatTableOf(tbl("CREATE TABLE g(a, b DEFAULT (1 * 2 || 3))", "a", "b")); lt != nil {
		t.Errorf("a DEFAULT is row data, yet columns %v are recomputed", lt.fix)
	}
	// d reads c, which parses differently; e reads d; f reads neither.
	lt := legacyConcatTableOf(tbl("CREATE TABLE g(a, b, c AS (a * b || 'x') VIRTUAL, d AS (c || 'y') STORED, e AS (upper(d)) STORED, f AS (a + b) STORED)",
		"a", "b", "c", "d", "e", "f"))
	if lt == nil || len(lt.fix) != 3 || lt.fix[0] != 2 || lt.fix[1] != 3 || lt.fix[2] != 4 {
		t.Fatalf("recomputed columns %v, want [2 3 4]", lt)
	}
	row := []Value{{Typ: Int, I: 2}, {Typ: Int, I: 3}, {Typ: Text, S: []byte("6x")}, {Typ: Text, S: []byte("6xy")}, {Typ: Text, S: []byte("6XY")}, {Typ: Int, I: 5}}
	fixed, ok := lt.fixRow(1, row)
	if !ok || fixed[2].Typ != Int || fixed[2].I != 6 || fixed[3].Typ != Text || string(fixed[3].S) != "6y" || string(fixed[4].S) != "6Y" || fixed[5].I != 5 {
		t.Errorf("fixRow = %v, %v", fixed, ok)
	}
	if string(row[2].S) != "6x" {
		t.Errorf("fixRow wrote the row it was given")
	}
	if _, ok := lt.fixRow(1, fixed); ok {
		t.Errorf("a recomputed row recomputes again")
	}

	// The new parse raises where the old one did not: the slot keeps its value.
	lt = legacyConcatTableOf(tbl("CREATE TABLE g(w, j, s AS (w || j -> 1) STORED)", "w", "j", "s"))
	if lt == nil {
		t.Fatal("s parses differently, yet nothing is recomputed")
	}
	row = []Value{{Typ: Text, S: []byte("x")}, {Typ: Text, S: []byte("[1,2]")}, {Typ: Text, S: []byte("x2")}}
	if fixed, ok := lt.fixRow(1, row); ok {
		t.Errorf("a STORED value the new parse cannot compute was replaced: %v", fixed)
	}
	// A VIRTUAL one takes the error, which every read of it raises.
	lt = legacyConcatTableOf(tbl("CREATE TABLE g(w, j, x AS (w || j -> 1) VIRTUAL)", "w", "j", "x"))
	if lt == nil {
		t.Fatal("x parses differently, yet nothing is recomputed")
	}
	if fixed, ok := lt.fixRow(1, row); !ok || fixed[2].Typ != valueGenErr {
		t.Errorf("a VIRTUAL value the new parse cannot compute kept its slot: %v, %v", fixed, ok)
	}
}

func copyLegacyConcatV10Fixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.musq")
	for _, suffix := range []string{"", segDeltaSuffix} {
		data, err := os.ReadFile(filepath.Join("..", "driver", "testdata", "legacy-concat-v10", "fixture.musq"+suffix))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// A version-10 file is recomputed too: a build writing version 10 carried an
// older file's values into it (driver/testdata/legacy-concat-v10). The first
// commit compacts it, and the segment it copies as its bytes is the
// recomputed one: the file it leaves is version 11 and holds only values the
// new parse computes.
func TestLegacyConcatRepairWritesRecomputedSegments(t *testing.T) {
	path := copyLegacyConcatV10Fixture(t)
	f, err := OpenSegmentFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if f.version != 10 || len(f.legacyConcat) != 1 {
		t.Fatalf("version %d, tables recomputed %v; want 10 and one", f.version, f.legacyConcat)
	}
	f.Close()

	s, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	SegsCarriedForTest()
	// Below every rowid the file holds, so the segment of rows 1 to 10002 is
	// untouched and copied.
	if err := s.Exec("INSERT INTO g(id,a,b,c,w,j) VALUES (-10,1,1,'1','','[1,1]')"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Commit(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if n := SegsCarriedForTest(); n == 0 {
		t.Errorf("the compaction copied no segment as its bytes")
	}

	f, err = OpenSegmentFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.version != segFileVersion || f.legacyConcat != nil {
		t.Fatalf("after the first commit: version %d, tables recomputed %v", f.version, f.legacyConcat)
	}
	rows := 0
	for _, tb := range f.Tables() {
		lt := legacyConcatTableOf(tb)
		if lt == nil {
			t.Fatalf("table %s: no column to check", tb.Name)
		}
		segs, err := tb.openSegments()
		if err != nil {
			t.Fatal(err)
		}
		for _, sg := range segs {
			for i := range sg.nRows {
				rows++
				if fixed, changed := lt.fixRow(int64(sg.Rowid(i)), sg.rowAt(i)); changed {
					t.Errorf("rowid %d holds %v, the new parse computes %v", sg.Rowid(i), sg.rowAt(i), fixed)
				}
			}
		}
	}
	// The fixture's 303 and the one committed, all in the segments.
	if rows != 304 {
		t.Errorf("%d rows in the segments, want 304", rows)
	}
}

// A file before concatFixVersion with no such column is opened as it is, and
// so is one of concatFixVersion with one (the v11 fixture's table gen).
func TestLegacyConcatLeavesOtherFilesAlone(t *testing.T) {
	for _, v := range []string{"v7", "v9", "v10", "v11"} {
		f, err := OpenSegmentFile(filepath.Join("..", "driver", "testdata", "format", v, "fixture.musq"))
		if err != nil {
			t.Fatal(err)
		}
		if f.legacyConcat != nil {
			t.Errorf("%s: tables %v recomputed", v, f.legacyConcat)
		}
		f.Close()
	}
}

// The first commit's compaction is the repair, and it may not happen: it is
// skipped (here) or fails, and the commit stands. The file is then still of
// its old version, so every opener recomputes it again, and the commit's own
// rows were written with the new parse: reads answer as they do once a later
// commit's compaction has repaired the file.
func TestLegacyConcatRepairDeferred(t *testing.T) {
	path := copyLegacyConcatV10Fixture(t)
	queries := []string{
		"SELECT count(*) FROM g WHERE s = 62",
		"SELECT count(*) FROM g WHERE si = 62",
		"SELECT sum(si), max(si), sum(length(sv)), count(DISTINCT sw) FROM g",
		"SELECT si, count(*) FROM g GROUP BY si ORDER BY 2 DESC, 1 LIMIT 3",
		"SELECT id, s, si, v, sv, sw FROM g WHERE id IN (-10, -6, -5, 1, 5, 10001) ORDER BY id",
	}
	answers := func() string {
		t.Helper()
		r, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		var out string
		for _, q := range queries {
			_, rows, err := r.Query(q, nil)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			out += fmt.Sprintf("%s\n%v\n", q, rows)
		}
		return out
	}
	commit := func(sql string) {
		t.Helper()
		s, err := OpenWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Exec(sql); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	version := func() uint32 {
		t.Helper()
		v, _, _, err := segHead(path)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	compactionOffForTest = true
	commit("INSERT INTO g(id,a,b,c,w,j) VALUES (-10,2,3,'1','','[1,1]')")
	compactionOffForTest = false
	if v := version(); v != 10 {
		t.Fatalf("a commit that did not compact left version %d", v)
	}
	before := answers()
	commit("UPDATE g SET w = w WHERE id = -10")
	if v := version(); v != segFileVersion {
		t.Fatalf("the next commit left version %d", v)
	}
	if after := answers(); after != before {
		t.Errorf("before the repair:\n%s\nafter it:\n%s", before, after)
	}
}
