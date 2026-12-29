package engine

import (
	"bytes"
	"math"
	"slices"
)

// GROUP BY answered by feeding existing hash aggregation from columnar blocks.
// Replaces only the row source: writes group keys and aggregate arguments into
// registers, then calls hashAggStepRow. Every aggregate keeps working.

// segGroupPlan is what OpSegHashAgg carries: which columns feed which
// registers, and where the key tuple lives.
type segGroupPlan struct {
	// intOrderFree says the scan's index order matters only to a sum, total
	// or avg, so the walk may take rowid order where segIntSumsOrderFree
	// proves no order of its arguments overflows.
	intOrderFree bool
	// pkOrder, when not zero, says the answer reads the order of each
	// group's rows -- a bare column, group_concat -- and that it is a
	// WITHOUT ROWID table's PRIMARY KEY order (1) or its reverse (-1): the
	// walk keeps it (segGroupPKOrder), or declines. With intOrderFree, only
	// sums read it beside a bare column, and need it only where an order
	// could overflow one. pkIntKeys says it holds only for INTEGER keys.
	pkOrder   int
	pkIntKeys bool
	keyCols   []int // table column for each GROUP BY key, -1 for keyProg's
	keyRegs   []int // register the scan body writes that key into
	// keyProg computes the one key when it is an expression, a block a
	// segment (segGroupKeys). keyReal is that key a REAL, handed back as its
	// bits.
	keyProg *segLowered
	keyReal bool
	// series is a loop over generate_series rather than a table: its rows
	// are written into segments for the walk (segHashAggSeries).
	series bool
	// bare is a plan whose outputs read the group's bare columns: each group
	// is stepped with its whole last row, which only the bulk path does.
	bare bool
	// magnet says the bare columns' row is the first holding the extreme of
	// the plan's one min() or max() (aggPlanBareMagnet), not the group's first.
	magnet  bool
	argCols []int // table column for each lowered aggregate argument
	argRegs []int // register the scan body writes that argument into
	agg     *aggPlan
	seg     int // the AggStep segment selector (OpHashAggStep's P2)
	// preds and lists are the WHERE: only rows passing every comparison and IN
	// list reach the aggregate.
	preds []segPlanPred
	lists []segPlanList
}

// segHashAggTable drives the whole grouped scan from segments, or declines to
// let the ordinary loop run. A decline is all or nothing: the walk uses its own
// hash table so any refusal can fall back cleanly.
func (m *vdbe) segHashAggTable(p *ReadOnlyPager, tbl *resolvedTable, plan *segGroupPlan) bool {
	saved := m.hashAgg
	if saved != nil && saved.groups() > 0 {
		return false // not the fresh table this walk may throw away
	}
	// The WHERE's bounds resolve now, when the parameters are bound. A bound no
	// predicate kernel models (a NULL) declines the whole walk, as it does for
	// the filtered count.
	var w segWhere
	if len(plan.preds) > 0 {
		var ok bool
		if w.preds, ok = m.segPlanPreds(&segFilterPlan{preds: plan.preds}, tbl.cols); !ok {
			return false
		}
		// The rowid alias is stored as NULL and substituted on read, so neither
		// a block nor a log row can be compared on it here.
		for _, pr := range w.preds {
			if pr.Col == segTableIPK(m, plan) {
				return false
			}
		}
	}
	if len(plan.lists) > 0 {
		var ok bool
		if w.lists, ok = m.segBindLists(plan.lists, segTableIPK(m, plan)); !ok {
			return false
		}
	}
	m.hashAgg = nil
	if !m.segHashAggWalk(p, tbl, plan, w) {
		m.hashAgg = saved
		return false
	}
	return true
}

func (m *vdbe) segHashAggWalk(p *ReadOnlyPager, tbl *resolvedTable, plan *segGroupPlan, w segWhere) bool {
	if p == nil || p.segs == nil || plan == nil || plan.agg == nil {
		return false
	}
	rootPage := tbl.root
	segs, ok := p.segs.byRoot[rootPage]
	if !ok {
		return false
	}
	// Logs are merged: positions the log invalidated are skipped as blocks are walked.
	skips, deltaLive, mergeable := p.segs.segDeltaSkips(rootPage, segs)
	if !mergeable {
		return false
	}
	// sumsFree: no order of the rows changes a sum, which is all of the
	// scan's order the aggregates read.
	sumsFree := plan.intOrderFree && segIntSumsOrderFree(segs, plan.argCols, deltaLive)
	if plan.intOrderFree && !sumsFree && plan.pkOrder == 0 {
		return false
	}
	// The row every step will be handed: correctly shaped, never read. See the
	// file comment for why that is safe, and aggPlanReadsOnlyLoweredCols for
	// the condition the recogniser checked.
	row := growValues(&m.aggRowBuf, plan.agg.nCols)
	rowids := growValues(&m.aggRowidBuf, len(plan.agg.scopes))
	// Reused across rows. hashAggStepRow copies the key into the bucket the
	// first time it sees one (append([]Value(nil), keyVals...)) and otherwise
	// only hashes it, so nothing downstream retains this slice.
	keyVals := make([]Value, len(plan.keyRegs))
	var pk *segGroupPK
	if plan.pkOrder != 0 {
		pk = &segGroupPK{p: p, tbl: tbl, segs: segs, rev: plan.pkOrder < 0}
	}
	switch m.segGroupBulk(segs, plan, segTableIPK(m, plan), row, rowids, keyVals, w, skips, deltaLive, segColPlansFor(tbl), pk, !hasGeneratedCols(tbl.cols), nil) {
	case bulkAnswered:
		return true
	case bulkFailed:
		return false
	}
	if plan.keyProg != nil || plan.bare {
		return false // the row walk reads neither a computed key nor a whole row
	}
	// The walk steps the segments' rows and then the log's, which is C's
	// rowid order only where each comes after the last.
	inOrder := !tbl.withoutRowid && segRowsInRowidOrder(segs, deltaLive)
	if !tbl.withoutRowid && !inOrder && !segGroupOrderFree(segs, plan, deltaLive) {
		return false
	}
	if deltaLive.len() > 0 && !inOrder && !segGroupKeysAlike(tbl, segs, plan, deltaLive) {
		return false
	}
	if pk != nil && !sumsFree {
		return deltaLive.len() == 0 && !segAnySkips(skips) && m.segHashAggWalkPK(segs, plan, w, pk, row, rowids, keyVals)
	}
	for si, s := range segs {
		skip, sk := skips[si], 0
		// TYPED READERS, not int64 blocks. segOrderColumns refuses anything that
		// is not a clean fixed-width int64 block, which is why a GROUP BY over a
		// TEXT, REAL or BLOB key declined to the VDBE's row loop entirely and
		// measured 1.2x-1.9x SLOWER than C SQLite where an INTEGER key measured
		// 0.30x. A reader produces exactly the Value segment.Value would, and
		// everything after this is the shared code the loop uses, so the two
		// cannot disagree. See segment_colreader.go.
		keyCols, okKeys := segColReaders(s, plan.keyCols, segTableIPK(m, plan))
		if !okKeys {
			return false
		}
		argCols, okArgs := segColReaders(s, plan.argCols, segTableIPK(m, plan))
		if !okArgs {
			return false
		}
		// The WHERE is evaluated a batch at a time into live, by the same
		// segApplyPred the filtered count uses, so the two cannot disagree on
		// which rows match. A column it cannot filter exactly (a NULL, an
		// exception, a short row's default) declines the whole walk.
		if !w.empty() && !w.filterable(s) {
			return false
		}
		var flags [segFilterBatch]uint8
		batchLo := -1
		for r := 0; r < s.nRows; r++ {
			// The log's own copy of this row supersedes or removes the block's,
			// and both sides are position-ordered, so one pointer walks the skip
			// list alongside the scan.
			for sk < len(skip) && skip[sk] < r {
				sk++
			}
			if sk < len(skip) && skip[sk] == r {
				sk++
				continue
			}
			if !w.empty() {
				if lo := r - r%segFilterBatch; lo != batchLo {
					batchLo = lo
					live := flags[:min(lo+segFilterBatch, s.nRows)-lo]
					for i := range live {
						live[i] = 1
					}
					if !w.apply(s, lo, live) {
						return false
					}
				}
				if flags[r-batchLo] == 0 {
					continue
				}
			}
			for i := range plan.keyRegs {
				val, okv := keyCols[i].value(s, r)
				if !okv {
					return false
				}
				m.regs[plan.keyRegs[i]] = val
				// ...and into the ROW at that column's position. The register
				// alone is not enough: a GROUP BY key in the select list is
				// finalized from the gathered row, not from the bucket's key
				// tuple, so leaving the row empty returned NULL for the key of
				// every group -- caught by the differential check, which is the
				// only reason this comment is not a bug.
				if c := plan.keyCols[i]; c >= 0 && c < len(row) {
					row[c] = val
				}
			}
			for i := range plan.argRegs {
				val, okv := argCols[i].value(s, r)
				if !okv {
					return false
				}
				m.regs[plan.argRegs[i]] = val
				if c := plan.argCols[i]; c >= 0 && c < len(row) {
					row[c] = val
				}
			}
			for i, reg := range plan.keyRegs {
				keyVals[i] = m.regs[reg]
			}
			if err := m.hashAggStepRow(plan.agg, keyVals, plan.seg, row, rowids); err != nil {
				return false
			}
		}
	}
	// ...AND THE LOG'S OWN LIVE ROWS, in rowid order so the grouped answer does
	// not depend on a map's iteration order. They are row-major, so their values
	// come out of the row rather than a block -- and a value the lowered plan
	// cannot represent as an int64 declines the WHOLE statement rather than
	// contributing a wrong one, which is the same bargain every block read here
	// already makes.
	if deltaLive.len() > 0 {
		rids := deltaLive.rowids()
		var buf []Value
		for _, rid := range rids {
			buf = deltaLive.decode(deltaLive.at[rid], buf, allColumns)
			vals := buf
			if !w.empty() {
				matched, served := w.matchRow(vals)
				if !served {
					return false
				}
				if !matched {
					continue
				}
			}
			if !segGroupStepRow(m, plan, row, rowids, keyVals, rid, vals) {
				return false
			}
		}
	}
	return true
}

// segGroupStepRow feeds ONE row-major row through the same aggregate step the
// block walk uses. It reports false to decline the whole statement, never to skip
// a row: a row the lowered plan cannot represent is a row the answer needs.
func segGroupStepRow(m *vdbe, plan *segGroupPlan, row, rowids, keyVals []Value, rid int64, vals []Value) bool {
	col := func(c int, isRowid bool) (Value, bool) {
		if isRowid || c < 0 {
			return Value{Typ: Int, I: rid}, true
		}
		if c >= len(vals) {
			// Short row: the value is the column DEFAULT, which this does not
			// know.
			return Value{}, false
		}
		if vals[c].Typ != Int {
			return Value{}, false
		}
		return vals[c], true
	}
	ipk := segTableIPK(m, plan)
	for i, c := range plan.keyCols {
		v, ok := col(c, c == ipk)
		if !ok {
			return false
		}
		m.regs[plan.keyRegs[i]] = v
		if c >= 0 && c < len(row) {
			row[c] = v
		}
	}
	for i, c := range plan.argCols {
		v, ok := col(c, c == ipk)
		if !ok {
			return false
		}
		m.regs[plan.argRegs[i]] = v
		if c >= 0 && c < len(row) {
			row[c] = v
		}
	}
	for i, reg := range plan.keyRegs {
		keyVals[i] = m.regs[reg]
	}
	return m.hashAggStepRow(plan.agg, keyVals, plan.seg, row, rowids) == nil
}

// segTableIPK is the rowid-alias column of the cursor this plan scans, or -1.
// A column declared INTEGER PRIMARY KEY is stored as NULL and substituted on
// read, so its values come from the segment's rowid block (see
// segOrderLimitTable's note).
func segTableIPK(m *vdbe, plan *segGroupPlan) int {
	if len(plan.agg.cursors) == 0 {
		return -1
	}
	cur := m.cursors[plan.agg.cursors[0]]
	if cur == nil || cur.tbl == nil {
		return -1
	}
	return cur.tbl.ipkIndex
}

func segAnySkips(skips [][]int) bool {
	for _, s := range skips {
		if len(s) > 0 {
			return true
		}
	}
	return false
}

// segIntSumsOrderFree reports whether every argument column holds integers
// only, small enough that no running sum of all of them, in any order, leaves
// int64: an integer sum is exact then, and the order its rows arrive in
// cannot change it. The zone maps bound each column, and the log's live rows
// are read; a row the log removed or replaced only makes the bound looser.
func segIntSumsOrderFree(segs []*segment, cols []int, live *deltaRows) bool {
	n := int64(live.len())
	var bound int64
	for _, s := range segs {
		n += int64(s.nRows)
		for _, c := range cols {
			if c < 0 {
				return false
			}
			z, ok := s.intZones(c)
			if !ok || z.min == math.MinInt64 {
				return false
			}
			bound = max(bound, -z.min, z.max)
		}
	}
	var mask columnMask
	for _, c := range cols {
		mask = mask.with(c)
	}
	if !live.each(mask, func(_ int64, vals []Value) bool {
		for _, c := range cols {
			if c < 0 || c >= len(vals) || vals[c].Typ != Int || vals[c].I == math.MinInt64 {
				return false
			}
			bound = max(bound, -vals[c].I, vals[c].I)
		}
		return true
	}) {
		return false
	}
	return n == 0 || bound < math.MaxInt64/n
}

// segGroupKeysAlike reports whether a group's key reads the same whichever of
// its rows comes first, which is the row it is output from: no log row's key
// equals a key that is not identical to it, as 5 does 5.0 and, under NOCASE,
// 'a' does 'A'.
func segGroupKeysAlike(tbl *resolvedTable, segs []*segment, plan *segGroupPlan, live *deltaRows) bool {
	if plan.keyProg != nil {
		return false
	}
	var mask columnMask
	ints := make([]bool, len(plan.keyCols))
	for i, c := range plan.keyCols {
		if c < 0 || c >= len(tbl.cols) {
			return false
		}
		mask = mask.with(c)
		ints[i] = !slices.ContainsFunc(segs, func(s *segment) bool {
			_, ok := s.intZones(c)
			return s.nRows > 0 && !ok
		})
	}
	return live.each(mask, func(_ int64, vals []Value) bool {
		for i, c := range plan.keyCols {
			if c >= len(vals) {
				return false
			}
			switch vals[c].Typ {
			case Null, Blob:
			case Int:
				if !ints[i] {
					return false
				}
			case Text:
				if !equalFoldName(effectiveCollation(tbl.cols[c].Collation), "BINARY") {
					return false
				}
			default:
				return false
			}
		}
		return true
	})
}

// segRowsInRowidOrder reports whether segs' rows and then the log's live
// ones, by rowid, are a rowid table's rows in rowid order.
func segRowsInRowidOrder(segs []*segment, deltaLive *deltaRows) bool {
	if !segsInRowidOrder(segs) {
		return false
	}
	last := segsLastRowid(segs)
	for rid := range deltaLive.keys() {
		if rid <= last {
			return false
		}
	}
	return true
}

// segGroupOrderFree reports whether no order of the rows changes one of
// plan's aggregates: each is a count, or a sum, minimum or maximum of
// integers -- two that compare equal are identical -- whose magnitudes add
// up within int64 in any order (segIntSumsOrderFree), the log's rows among
// them.
func segGroupOrderFree(segs []*segment, plan *segGroupPlan, deltaLive *deltaRows) bool {
	for _, it := range aggPlanTemplates(plan.agg) {
		switch it.kind {
		case aggCount, aggCountStar, aggSum, aggTotal, aggAvg, aggMin, aggMax:
		default:
			return false
		}
	}
	n := int64(deltaLive.len())
	var bound int64
	for _, s := range segs {
		n += int64(s.nRows)
		for _, c := range plan.argCols {
			if c < 0 {
				return false
			}
			z, ok := s.intZones(c)
			if !ok || z.min == math.MinInt64 {
				return false
			}
			bound = max(bound, -z.min, z.max)
		}
	}
	if !deltaLive.each(allColumns, func(_ int64, vals []Value) bool {
		for _, c := range plan.argCols {
			if c >= len(vals) || vals[c].Typ != Int || vals[c].I == math.MinInt64 {
				return false
			}
			bound = max(bound, -vals[c].I, vals[c].I)
		}
		return true
	}) {
		return false
	}
	return n == 0 || bound < math.MaxInt64/n
}

// segGroupPK is the PRIMARY KEY order of the WITHOUT ROWID table a grouped
// walk reads, found when the walk first needs it: order is nil where the
// segments are not the whole table (segPKSegments), and at is each of segs'
// place among the order's segments, -1 for one with no rows.
type segGroupPK struct {
	p    *ReadOnlyPager
	tbl  *resolvedTable
	segs []*segment
	rev  bool

	asked bool
	order *segPKOrder
	at    []int
}

func (g *segGroupPK) get() *segPKOrder {
	if g.asked {
		return g.order
	}
	g.asked = true
	key := g.tbl.pkOrderKey()
	if pkListsOffForTest || key == nil || hasGeneratedCols(g.tbl.cols) {
		return nil
	}
	rows, ok := g.p.segs.pkSegments(g.tbl)
	if !ok {
		return nil
	}
	at := make([]int, len(g.segs))
	n := 0
	for i, s := range g.segs {
		at[i] = -1
		if s.nRows == 0 {
			continue
		}
		if n >= len(rows) || !rows[n].sameBytes(s) {
			return nil
		}
		at[i] = n
		n++
	}
	if n != len(rows) {
		return nil
	}
	if g.order = segPKOrderOf(rows, key, segColPlansFor(g.tbl), g.p.encoding()); g.order != nil {
		g.at = at
	}
	return g.order
}

// sameBytes reports whether s and o hold the same bytes: a write session and
// the file it reads open each segment once each, over one mapping, or over
// two copies where the platform reads the file instead (mmapfile).
func (s *segment) sameBytes(o *segment) bool {
	return s == o || len(s.buf) > 0 && len(s.buf) == len(o.buf) &&
		(&s.buf[0] == &o.buf[0] || bytes.Equal(s.buf, o.buf))
}

// ranks is each row of segs' place in the order the walk reads, by segment:
// lower comes first.
func (g *segGroupPK) ranks() ([][]int32, bool) {
	o := g.get()
	if o == nil {
		return nil, false
	}
	rk := o.ranks()
	out := make([][]int32, len(g.segs))
	for i, k := range g.at {
		if k >= 0 {
			out[i] = rk[k]
		}
	}
	return out, true
}

// segHashAggWalkPK is segHashAggWalk's row walk in the PRIMARY KEY order of a
// WITHOUT ROWID table, or its reverse, over segments that are the whole
// table: the order C's scan steps an aggregate's rows in.
func (m *vdbe) segHashAggWalkPK(segs []*segment, plan *segGroupPlan, w segWhere, pk *segGroupPK, row, rowids, keyVals []Value) bool {
	o := pk.get()
	if o == nil {
		return false
	}
	ipk := segTableIPK(m, plan)
	keyCols, argCols := make([][]segColReader, len(o.segs)), make([][]segColReader, len(o.segs))
	pass := make([][]uint8, len(o.segs))
	for si, s := range o.segs {
		var ok bool
		if keyCols[si], ok = segColReaders(s, plan.keyCols, ipk); !ok {
			return false
		}
		if plan.pkIntKeys && slices.ContainsFunc(keyCols[si], func(r segColReader) bool { return r.kind != segColInt }) {
			return false
		}
		if argCols[si], ok = segColReaders(s, plan.argCols, ipk); !ok {
			return false
		}
		if w.empty() {
			continue
		}
		if !w.filterable(s) {
			return false
		}
		live := make([]uint8, s.nRows)
		for i := range live {
			live[i] = 1
		}
		for lo := 0; lo < s.nRows; lo += segFilterBatch {
			if !w.apply(s, lo, live[lo:min(lo+segFilterBatch, s.nRows)]) {
				return false
			}
		}
		pass[si] = live
	}
	for i := range o.ord {
		if i&0xffff == 0xffff && m.interrupted() {
			return false
		}
		e := o.ord[i]
		if pk.rev {
			e = o.ord[len(o.ord)-1-i]
		}
		si, r := int(e>>32), int(uint32(e))
		if pass[si] != nil && pass[si][r] == 0 {
			continue
		}
		s := o.segs[si]
		for k := range plan.keyRegs {
			val, ok := keyCols[si][k].value(s, r)
			if !ok {
				return false
			}
			m.regs[plan.keyRegs[k]] = val
			if c := plan.keyCols[k]; c >= 0 && c < len(row) {
				row[c] = val
			}
			keyVals[k] = val
		}
		for k := range plan.argRegs {
			val, ok := argCols[si][k].value(s, r)
			if !ok {
				return false
			}
			m.regs[plan.argRegs[k]] = val
			if c := plan.argCols[k]; c >= 0 && c < len(row) {
				row[c] = val
			}
		}
		if err := m.hashAggStepRow(plan.agg, keyVals, plan.seg, row, rowids); err != nil {
			return false
		}
	}
	return true
}
