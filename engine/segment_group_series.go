package engine

// GROUP BY over generate_series. The series is written into INTEGER segments
// of seriesBlockRows rows, one column for each the plan reads, and the bulk
// walk answers over them as it does over a table's (segGroupBulk). Only the
// bulk shape is taken: anything it declines runs the loop.

// segGroupSeriesWindow is how many rows of the series are written out at a
// time, eight bytes a row per column read. A longer series is walked a window
// at a time, its groups carried from one window to the next (segGroupCarry).
// A test narrows it, to carry many groups across many windows.
var segGroupSeriesWindow uint64 = 1 << 22

// segHashAggSeries is segHashAggTable for a plan over the series cur streams.
func (m *vdbe) segHashAggSeries(cur *vdbeCursor, plan *segGroupPlan) bool {
	if plan.bare || len(plan.preds) > 0 || len(plan.lists) > 0 || plan.agg == nil {
		return false
	}
	if saved := m.hashAgg; saved != nil && saved.groups() > 0 {
		return false
	}
	sr, ok := cur.seriesScan()
	if !ok {
		return false
	}
	n, ok := sr.rows()
	if !ok {
		return false
	}
	width := 0
	read := append(append([]int(nil), plan.keyCols...), plan.argCols...)
	if plan.keyProg != nil {
		read = append(read, plan.keyProg.cols...)
	}
	for _, c := range read {
		if c >= seriesCols {
			return false
		}
		width = max(width, c+1)
	}
	if width == 0 {
		return false
	}
	rows := seriesRows{srs: []*seriesCursor{sr}, n: n}
	var carry *segGroupCarry
	if n > segGroupSeriesWindow {
		carry = &segGroupCarry{}
	}
	saved := m.hashAgg
	m.hashAgg = nil
	row := growValues(&m.aggRowBuf, plan.agg.nCols)
	rowids := growValues(&m.aggRowidBuf, len(plan.agg.scopes))
	keyVals := make([]Value, len(plan.keyRegs))
	for r0 := uint64(0); r0 < n; r0 += segGroupSeriesWindow {
		segs, ok := seriesSegments(rows, r0, min(n, r0+segGroupSeriesWindow), width)
		if !ok {
			break
		}
		if carry != nil {
			carry.last = r0+segGroupSeriesWindow >= n
		}
		switch m.segGroupBulk(segs, plan, -1, row, rowids, keyVals, segWhere{}, make([][]int, len(segs)), nil, make([]segColPlan, width), nil, false, carry) {
		case bulkAnswered:
			return true
		case bulkCarried:
			continue
		}
		break
	}
	m.hashAgg = saved
	return false
}

// seriesSegments writes the first width columns of rows from up to to into
// segments of seriesBlockRows rows, each row's rowid its place from 1.
func seriesSegments(rows seriesRows, from, to uint64, width int) ([]*segment, bool) {
	cols := make([]columnInfo, width)
	for c := range cols {
		cols[c] = columnInfo{DeclType: "INTEGER", Aff: affInteger}
	}
	real := make([]bool, width)
	vals := make([]int64, min(to-from, seriesBlockRows))
	var segs []*segment
	for r0 := from; r0 < to; r0 += seriesBlockRows {
		n := min(to-r0, seriesBlockRows)
		cells := make([][]uint64, width)
		for c := range cells {
			rows.fill(vals[:n], r0, c)
			cells[c] = make([]uint64, n)
			for i, v := range vals[:n] {
				cells[c][i] = uint64(v)
			}
		}
		raw, err := buildSegmentCells(cols, r0+1, cells, real, false)
		if err != nil {
			return nil, false
		}
		s, err := openSegment(raw)
		if err != nil {
			return nil, false
		}
		segs = append(segs, s)
	}
	return segs, true
}
