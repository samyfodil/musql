package engine

import (
	"slices"
	"sync/atomic"
)

// When a VIRTUAL generated column's stored cells are its value.
//
// The columnar paths (OpSegOrderLimit, OpSegHashAgg, OpSegDistinct, the joins
// and the rest) answer a statement from a table's segment cells. A VIRTUAL
// column's cell is written with the row: an INSERT or UPDATE computes it, and
// fails where it raises, as C's does. Two kinds of cell are not its value:
//
//   - a NULL standing in for a value: ADD COLUMN filled the column's cells
//     with NULL in builds before it computed them, and a rewrite carries cells
//     as they are; and a row whose expression raises holds NULL, where a read
//     must raise;
//   - any cell of a row a segment holds short: a table with a VIRTUAL column
//     reads a short row by its stored slots (expandStoredRow), as a
//     conversion from C's format wrote it in builds before it computed the
//     cells, so the cells of the columns from the first VIRTUAL one on are
//     not in their places;
//   - the error of the column's new parse, which a delta row of a file an old
//     build wrote holds (legacy_concat.go).
//
// All are told apart by the segment, or the delta row, alone, so a statement
// reading such a column is answered by the columnar paths when every segment
// of the table is full width, every row of the delta beside them holds every
// column, and each NULL cell of each VIRTUAL column it reads is what the
// expression computes for that row. Otherwise it runs its loop, where the
// VDBE computes the column and raises its error. A column declared with its
// table, holding no NULL, costs a lookup per segment and a look at each delta
// row.

// segVirtualRead is a cursor opened over a table with a VIRTUAL generated
// column, and the columns a program reads through it.
type segVirtualRead struct {
	cursor int
	cols   columnMask
	// reload is the table of a drain's cursor that reads sorted rows again
	// (p5Reload), opened past the scan a columnar path replaces.
	reload *resolvedTable
}

// segVirtualReads lists insns' reads of tables with a VIRTUAL generated
// column, nil when there are none. What a program reads of a cursor is more
// than its OpColumns: an aggregate step gathers its whole row for a bare
// column, an ORDER BY or a window over the groups, and a sorter or seek reads
// its key columns (cursorColumnMasks).
func (m *vdbe) segVirtualReads(insns []Instruction) []segVirtualRead {
	var reads []segVirtualRead
	for _, ins := range insns {
		if ins.Op != OpOpenRead {
			continue
		}
		if t, _ := ins.P4.(*resolvedTable); t != nil && firstVirtualCol(t.cols) >= 0 {
			if mask := m.cursorMask(insns, ins.P1); mask != 0 {
				r := segVirtualRead{cursor: ins.P1, cols: mask}
				if ins.P5&p5Reload != 0 && ins.P3 == 0 {
					r.reload = t
				}
				reads = append(reads, r)
			}
		}
	}
	return reads
}

func firstVirtualCol(cols []columnInfo) int {
	for i := range cols {
		if cols[i].IsGenerated() && !cols[i].GeneratedStored {
			return i
		}
	}
	return -1
}

// segVirtualDeclined counts the columnar answers declined because a column's
// cells were not its values.
var segVirtualDeclined atomic.Int64

// segVirtualMemo is a run's segVirtualReads, found once.
type segVirtualMemo struct {
	scanned bool
	reads   []segVirtualRead
}

// segVirtualCellsHold reports whether the columnar paths may read the cells of
// every column insns reads of a table with a VIRTUAL generated column, as its
// cursors are open now.
func (m *vdbe) segVirtualCellsHold(insns []Instruction, memo *segVirtualMemo) bool {
	if !memo.scanned {
		memo.reads, memo.scanned = m.segVirtualReads(insns), true
	}
	for _, r := range memo.reads {
		var cur *vdbeCursor
		if r.cursor >= 0 && r.cursor < len(m.cursors) {
			cur = m.cursors[r.cursor]
		}
		var t *resolvedTable
		pager := m.pager
		switch {
		case r.reload != nil && m.pager != nil:
			// Not open before the drain, so whatever the cursor number holds
			// now is another program's.
			t = r.reload
		case r.reload == nil && cur != nil && cur.tbl != nil:
			// The table open now, which a cursor number used twice may not be r's.
			t, pager = cur.tbl, cur.pager
		default:
			segVirtualDeclined.Add(1)
			return false
		}
		first := firstVirtualCol(t.cols)
		if first < 0 {
			continue
		}
		var cols []int
		for c := first; c < len(t.cols); c++ {
			if r.cols.has(c) {
				cols = append(cols, c)
			}
		}
		if cols != nil && !pager.segVirtualCellsHold(t, cols) {
			segVirtualDeclined.Add(1)
			return false
		}
	}
	return true
}

// segVirtualCellsHold reports whether every segment of tbl, and every row the
// delta holds beside them, holds for each of cols the column's value.
func (p *ReadOnlyPager) segVirtualCellsHold(tbl *resolvedTable, cols []int) bool {
	if p == nil || p.segs == nil {
		return true // no segments: nothing reads a cell
	}
	for _, s := range p.segs.byRoot[tbl.root] {
		if !s.fullWidth || len(s.cols) != len(tbl.cols) {
			return false
		}
		for _, c := range cols {
			if col := &tbl.cols[c]; col.IsGenerated() && !col.GeneratedStored && !s.virtualCellsHold(tbl, c) {
				return false
			}
		}
	}
	return p.segs.deltaVirtualCellsHold(tbl, cols)
}

// deltaVirtualCellsHold is segVirtualCellsHold for the rows the delta puts.
// An INSERT or UPDATE wrote each as the row it computed, so this is a look at
// each row's cells; only a NULL is computed again.
func (src *segSource) deltaVirtualCellsHold(tbl *resolvedTable, cols []int) bool {
	if src.delta == nil {
		return true
	}
	ti, known := src.tableOf[tbl.root]
	if !known {
		return true
	}
	var mask columnMask
	for _, c := range cols {
		mask = mask.with(c)
	}
	live := src.delta.live[ti]
	return live.each(mask, func(rid int64, vals []Value) bool {
		if len(vals) != len(tbl.cols) {
			return false
		}
		for _, c := range cols {
			if col := &tbl.cols[c]; !col.IsGenerated() || col.GeneratedStored {
				continue
			}
			switch vals[c].Typ {
			case Int, Float, Text, Blob:
			case Null:
				if !virtualNullHolds(tbl, c, rid, live.row(rid)) {
					return false
				}
			default:
				return false
			}
		}
		return true
	})
}

// virtualCellsHold reports whether each NULL cell of s's VIRTUAL column c is
// the column's value for its row: computed again, it is NULL and does not
// raise. The answer is kept, since a segment never changes and a table whose
// column's definition changes is rewritten into new segments.
func (s *segment) virtualCellsHold(tbl *resolvedTable, c int) bool {
	if s.cols[c].nullOff == 0 && !s.hasException(c) && s.cols[c].phys.Width() != 0 {
		return true
	}
	s.virtMu.Lock()
	defer s.virtMu.Unlock()
	if ok, known := s.virtHold[c]; known {
		return ok
	}
	ok := true
	for i := 0; i < s.nRows && ok; i++ {
		switch s.Value(c, i).Typ {
		case Int, Float, Text, Blob:
		case Null:
			ok = virtualNullHolds(tbl, c, int64(s.Rowid(i)), s.rowAt(i))
		default:
			ok = false
		}
	}
	if s.virtHold == nil {
		s.virtHold = map[int]bool{}
	}
	s.virtHold[c] = ok
	return ok
}

// virtualNullHolds reports whether row's NULL cell for VIRTUAL column c is
// the column's value: computed again, it is NULL and does not raise. row is
// computed into.
func virtualNullHolds(tbl *resolvedTable, c int, rowid int64, row []Value) bool {
	if ipk := tbl.ipkIndex; ipk >= 0 && ipk < len(row) && row[ipk].Typ == Null {
		row[ipk] = Value{Typ: Int, I: rowid}
	}
	computeGeneratedOnRead(tbl.name, tbl.cols, row)
	return row[c].Typ == Null
}

// segMinMaxCarries reports whether a min() or max() of src may answer a
// VIRTUAL column's value carrying what its cell does not, which only the loop's
// read of the column computes: a REAL one's integral value is C's MEM_IntReal
// (OP_Affinity), which a sorter or an ephemeral table reads back as an
// INTEGER, and a function's value may hold a subtype, which json_array() and
// the rest read. Every column the body reads is taken as the argument's.
func segMinMaxCarries(cols []columnInfo, src *segProgSource) bool {
	if !slices.ContainsFunc(src.aggs, func(a *aggItem) bool { return a.kind == aggMin || a.kind == aggMax }) {
		return false
	}
	for _, c := range src.cols {
		if c >= 0 && c < len(cols) && cols[c].IsGenerated() && !cols[c].GeneratedStored && !virtualValuePlain(cols, c) {
			return true
		}
	}
	return false
}

// virtualValuePlain reports whether a read of VIRTUAL column c is its cell's
// value and nothing more: not REAL, its expression calls no function, and it
// reads no other VIRTUAL column.
func virtualValuePlain(cols []columnInfo, c int) bool {
	col := &cols[c]
	if col.Aff == affReal || col.genProg == nil {
		return false
	}
	for _, d := range col.genDeps {
		if d < 0 || d >= len(cols) || cols[d].IsGenerated() && !cols[d].GeneratedStored {
			return false
		}
	}
	e, err := cachedGeneratedExpr(col.GeneratedExpr)
	return err == nil && !exprCallsFunction(e)
}

// exprCallsFunction reports whether e calls a function anywhere, through a
// COLLATE too, or has a shape not named here.
func exprCallsFunction(e Expr) bool {
	switch x := e.(type) {
	case nil, LiteralExpr, ParamExpr, ColumnExpr:
		return false
	case InExpr:
		if x.Sub != nil {
			return true
		}
	case UnaryExpr, IsNullExpr, CollateExpr, CastExpr, BinaryExpr, BetweenExpr, RowExpr, CaseExpr:
	default:
		return true
	}
	calls := false
	walkExprOperands(e, func(o Expr) { calls = calls || exprCallsFunction(o) })
	return calls
}
