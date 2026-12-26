package engine

import (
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
		t.Errorf("a value the new parse cannot compute was replaced: %v", fixed)
	}
}

// A file before concatFixVersion with no such column is opened as it is.
func TestLegacyConcatLeavesOtherFilesAlone(t *testing.T) {
	for _, v := range []string{"v7", "v9"} {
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
