package engine

import (
	"slices"
	"strings"
)

// Generated-column values a build before #671 computed with the old
// precedence, and how a file holding them is read.
//
// Until #671 the parser put "||" below "+ -" and "* / %", and "->" and "->>"
// above "||" where C SQLite gives the three one tier, tighter than
// arithmetic. "a * b || c" was "(a*b) || c" where C reads "a * (b || c)", and
// "a || b -> c" was "a || (b -> c)" where C reads "(a || b) -> c". Arithmetic
// beside "->" alone parses the same either way.
//
// A schema is stored as its text, so every expression is re-parsed with C's
// precedence on open. What is not re-parsed is a value computed from one and
// written into the file: a generated column's slot in a segment and in the
// delta. A STORED column's slot is its value, which the columnar paths, the
// column indexes inside a segment and a table's orders read as they are (a row
// read recomputes it, so the two disagreed); a VIRTUAL one's slot holds the
// value the row was written with. Nothing else in this format holds a computed
// value: an expression index or a partial index keeps no entries in the file,
// only its text, and a DEFAULT is row data once written.
//
// So a file of a version before concatFixVersion is read as the file it
// should have been: every generated column whose expression parses
// differently, or reads one that does, is recomputed in each segment and
// delta row of its table as the file is opened (SegmentFile.fixLegacyConcat,
// fixLegacyConcatDelta), and that table's orders are dropped. Every reader,
// a rewrite and a compaction included, sees only the recomputed values, so the
// next rewrite writes them, in concatFixVersion or later; a write session
// asks for that rewrite on its first commit (Session.legacyConcat). A file
// with no such column costs the version check, and one whose tables hold no
// "||" costs a substring search per table.
//
// Where the new parse raises, a STORED column keeps its slot, as
// computeGeneratedOnRead keeps a STORED column's record value and C reads a
// STORED column without computing it: there is no value C would have written,
// since C would have refused the row. A VIRTUAL one's slot takes the error, as
// a row this build loads holds it (valueGenErr), which a segment keeps in its
// exception list: every read of the column raises, as C's computing it does,
// and no column index or fast path is built over the stale value.

// concatFixVersion is the first segment file version only builds that
// recompute these values write. Version 10 came after #671, but a version-10
// build compacting or rewriting an older file carried that file's values
// into it, so version 10 files are recomputed too.
const concatFixVersion = 11

// legacyConcatParseDiffers reports whether expr can parse differently under
// the precedence before #671. It looks at each parenthesized group's own
// tokens, those outside any nested parentheses: the parses can differ only
// where one group holds a "||" together with an arithmetic operator, or a
// "||" followed by "->" or "->>". It may answer true where the two parses
// agree -- a unary minus beside "||", two arguments of one call -- which only
// costs a recomputation, never false where they differ.
func legacyConcatParseDiffers(expr string) bool {
	if !strings.Contains(expr, "||") {
		return false
	}
	toks, err := lex(expr)
	if err != nil {
		return false // an expression that does not lex computes nothing
	}
	type group struct{ concat, arith, arrow bool }
	stack := []group{{}}
	for _, t := range toks {
		if t.kind != tkPunct {
			continue
		}
		switch t.text {
		case "(":
			stack = append(stack, group{})
			continue
		case ")":
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		g := &stack[len(stack)-1]
		switch t.text {
		case "||":
			g.concat = true
		case "+", "-", "*", "/", "%":
			g.arith = true
		case "->", "->>":
			g.arrow = g.arrow || g.concat
		}
		if g.concat && (g.arith || g.arrow) {
			return true
		}
	}
	return false
}

// legacyConcatTable is one table of an old file whose generated columns are
// recomputed (legacyConcatTableOf).
type legacyConcatTable struct {
	name  string
	cols  []columnInfo // from the table's CREATE text, generated bodies compiled
	names []columnInfo // the columns' names alone, what compaction builds a segment against
	ipk   int
	fix   []int // the generated columns recomputed
}

// legacyConcatTableOf is t's recomputation, or nil when no generated column of
// t parses differently or reads one that does.
func legacyConcatTableOf(t SegmentFileTable) *legacyConcatTable {
	if !strings.Contains(t.SQL, "||") {
		return nil
	}
	cols, _, _, err := parseCreateTableColumnsAndAutoIndexes(t.SQL, sqlTextTableIsWithoutRowid(t.SQL))
	if err != nil || len(cols) != len(t.Cols) || !hasGeneratedCols(cols) {
		return nil
	}
	affected := make([]bool, len(cols))
	for i := range cols {
		affected[i] = cols[i].IsGenerated() && legacyConcatParseDiffers(cols[i].GeneratedExpr)
	}
	// A generated column reading an affected one was computed from its old
	// value, whatever its own text.
	for changed := true; changed; {
		changed = false
		for i := range cols {
			if affected[i] || !cols[i].IsGenerated() {
				continue
			}
			for _, j := range cols[i].genDeps {
				if j >= 0 && j < len(affected) && affected[j] {
					affected[i], changed = true, true
					break
				}
			}
		}
	}
	lt := &legacyConcatTable{name: t.Name, cols: cols, ipk: t.IPK}
	for i, a := range affected {
		if a {
			lt.fix = append(lt.fix, i)
		}
	}
	if lt.fix == nil {
		return nil
	}
	lt.names = make([]columnInfo, len(t.Cols))
	for i, n := range t.Cols {
		lt.names[i].Name = n
	}
	return lt
}

// fixRow is row with every column of lt.fix recomputed from the rest of it,
// and whether any changed; row itself is never written.
func (lt *legacyConcatTable) fixRow(rowid int64, row []Value) ([]Value, bool) {
	var full []Value
	if len(row) < len(lt.cols) {
		full = padStoredRow(lt.cols, row)
	} else {
		full = slices.Clone(row[:len(lt.cols)])
	}
	if lt.ipk >= 0 && lt.ipk < len(full) && full[lt.ipk].Typ == Null {
		full[lt.ipk] = Value{Typ: Int, I: rowid}
	}
	computeGeneratedOnRead(lt.name, lt.cols, full)
	var out []Value
	for _, c := range lt.fix {
		if c >= len(row) || full[c].Typ == valueGenErr && lt.cols[c].GeneratedStored || valuesIdentical(full[c], row[c]) {
			continue
		}
		if out == nil {
			out = slices.Clone(row)
		}
		out[c] = full[c]
	}
	return out, out != nil
}

// fixSegment is raw rebuilt with its rows' recomputed values, and whether any
// changed; raw itself when none did or it does not open (its reader then
// reports that).
func (lt *legacyConcatTable) fixSegment(raw []byte) ([]byte, bool, error) {
	s, err := openSegment(raw)
	if err != nil {
		return raw, false, nil
	}
	rowids := make([]uint64, s.nRows)
	rows := make([][]Value, s.nRows)
	changed := false
	for i := range s.nRows {
		rowids[i] = s.Rowid(i)
		rows[i] = s.rowAt(i)
		if fixed, ok := lt.fixRow(int64(rowids[i]), rows[i]); ok {
			rows[i], changed = fixed, true
		}
	}
	if !changed {
		return raw, false, nil
	}
	out, err := buildSegmentInto(nil, lt.names, rowids, rows)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// fixLegacyConcat recomputes, in a file before concatFixVersion, the
// generated columns of every table legacyConcatTableOf names, in place of the
// mapped segments, and drops those tables' orders.
func (f *SegmentFile) fixLegacyConcat() error {
	for ti := range f.tables {
		t := &f.tables[ti]
		lt := legacyConcatTableOf(*t)
		if lt == nil {
			continue
		}
		if f.legacyConcat == nil {
			f.legacyConcat = map[int]*legacyConcatTable{}
		}
		f.legacyConcat[ti] = lt
		for k, raw := range t.segs {
			fixed, changed, err := lt.fixSegment(raw)
			if err != nil {
				return err
			}
			if changed {
				t.segs[k] = fixed
				// An order is a table's rows sorted by values that may be the
				// old ones; without it a walk merges the segments.
				t.orders = nil
			}
		}
	}
	return nil
}

// fixLegacyConcatDelta is fixLegacyConcat for the rows and segments a replay
// of f's delta holds.
func (f *SegmentFile) fixLegacyConcatDelta(st *segDeltaState) error {
	if f == nil || len(f.legacyConcat) == 0 || st == nil || st.countersOnly {
		return nil
	}
	for ti, lt := range f.legacyConcat {
		live := st.live[ti]
		for _, rowid := range live.rowids() {
			if fixed, ok := lt.fixRow(rowid, live.row(rowid)); ok {
				live.putVals(rowid, fixed) // an error is kept as NULL, which a columnar read computes again (virtualNullHolds)
			}
		}
		for k, sg := range st.segs[ti] {
			fixed, changed, err := lt.fixSegment(sg.buf)
			if err != nil {
				return err
			}
			if !changed {
				continue
			}
			ns, err := openSegment(fixed)
			if err != nil {
				return err
			}
			st.segs[ti][k] = ns
		}
	}
	return nil
}
