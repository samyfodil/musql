package engine

import (
	"slices"
	"sync"

	"github.com/samyfodil/musql/internal/jit"
)

// The general recogniser compiles whatever the loop body contains. This lowers
// the body to the program JIT's IR and runs machine code compiled for it.
// Tried after the vector recogniser, so fixed-shape kernels are preserved.

// segProgPlan is what OpSegProgram carries: one lowered program per aggregate
// the statement computes, in output-column order.
type segProgPlan struct {
	// lows is the programs over INTEGER columns and parameters, nil when the
	// loop lowers only where some are REAL; one computes all their aggregates
	// in one pass, nil when it cannot.
	lows []*segLowered
	one  *segLowered
	src  *segProgSource
	// variants are the programs for each combination of REAL columns and
	// parameters a run has met: segKinds.key() -> segLowSet, empty when the
	// loop does not lower for it.
	variants sync.Map
	// order is the key of the OpAutoIndexOrder ahead of the loop, the order
	// C reads the rows in; nil when the loop reads them in the table's own.
	order *autoIndexKey
}

// segOrderUnknown stands for an order of the rows that no key names.
var segOrderUnknown = &autoIndexKey{multiOr: &multiOrOrder{}}

// segScanOrder is the order C reads the rows of a scan in, where it is not
// the table's own: the key of the OpAutoIndexOrder among prologue, the
// instructions between the scan's open and its rewind, or segOrderUnknown
// for an aggregate the compiler could not prove the order of (orderStrict).
func segScanOrder(prologue []Instruction, plan *aggPlan) *autoIndexKey {
	for _, it := range aggPlanTemplates(plan) {
		if it.orderStrict {
			return segOrderUnknown
		}
	}
	for _, in := range prologue {
		if in.Op != OpAutoIndexOrder {
			continue
		}
		if key, ok := in.P4.(*autoIndexKey); ok && key != nil {
			return key
		}
		return segOrderUnknown
	}
	return nil
}

// segLowSet is a loop's programs for one combination of kinds.
type segLowSet struct {
	lows []*segLowered
	one  *segLowered
}

// segProgSource is the loop a plan lowers, kept for the lowerings a run over
// REAL columns asks for.
type segProgSource struct {
	body                []Instruction
	base, cursor, aggAt int
	aggs                []*aggItem
	cols                []int        // the table columns the body loads
	params              []int        // the parameters it reads
	countOnly           map[int]bool // the columns it loads only for a count()
	keyCols             []int        // the columns it compares with a bound parameter (segTextKeyCols)
	// series is the generate_series cursors the loop reads, outer first, when
	// it reads them and not a table (segment_series.go): their INTEGER columns
	// come in blocks, so a body reading nothing still has rows to count.
	series []int
	// seriesSrc is each one's source, for a cursor that materializes it
	// rather than streaming it.
	seriesSrc []*derivedSource
}

// forKinds is the plan's programs for kinds, lowered on first use.
func (p *segProgPlan) forKinds(kinds *segKinds) ([]*segLowered, *segLowered) {
	if kinds == nil {
		return p.lows, p.one
	}
	key := kinds.key()
	if v, ok := p.variants.Load(key); ok {
		set := v.(segLowSet)
		return set.lows, set.one
	}
	lows, one, _ := p.src.lower(kinds)
	v, _ := p.variants.LoadOrStore(key, segLowSet{lows, one})
	set := v.(segLowSet)
	return set.lows, set.one
}

// segProgPlanFor is the plan for a loop whose body feeds the AggStep at
// aggAt, or nil when its aggregates are not ones a program computes or the
// body lowers for no kinds of column.
func segProgPlanFor(body []Instruction, base, cursor, aggAt int, plan *aggPlan, nAgg int, series []int) *segProgPlan {
	aggs := segPlanAggs(plan, nAgg, max(1, len(series)))
	if aggs == nil {
		return nil
	}
	// A FILTER is per aggregate, and the lowered body is shared: its jump
	// past the filtered aggregate's argument reads, compiled, as a row filter
	// for every aggregate in the step. "SELECT sum(abs(y)) FILTER (WHERE 0),
	// count(*) FROM t" counted no rows (C: 1). The loop answers instead.
	for _, a := range aggs {
		if a.filter != nil {
			return nil
		}
	}
	// The MAGNET is admissible only when every site is one of THESE
	// aggregates' own min()/max() census. A site means some column anchors to a
	// particular row, and this program has nothing to anchor: the tail above is
	// AggResult straight into ResultRow, so the statement's whole answer IS the
	// aggregates. "SELECT k, max(v) FROM t" -- where k really does come from the
	// max row -- fails segPlanAggs' bare-column check before reaching here.
	if !segPlanNoMagnet(plan) {
		sites := plan.magnet.sites
		minMax := 0
		for _, a := range aggs {
			if a.kind == aggMin || a.kind == aggMax {
				minMax++
			}
		}
		if len(sites) != minMax {
			return nil
		}
		for _, st := range sites {
			if st == nil || st.filter != nil || (st.kind != aggMin && st.kind != aggMax) {
				return nil
			}
		}
	}
	src := &segProgSource{body: body, base: base, cursor: cursor, aggAt: aggAt, aggs: aggs, series: series}
	seen := map[int]bool{}
	for _, in := range body {
		switch {
		case in.Op == OpColumn && in.P1 == cursor && !seen[in.P2]:
			seen[in.P2] = true
			src.cols = append(src.cols, in.P2)
		case in.Op == OpVariable:
			src.params = append(src.params, in.P1)
		}
	}
	src.countOnly = segCountOnly(body, cursor, aggs)
	src.keyCols = segTextKeyCols(body, cursor)
	lows, one, ok := src.lower(nil)
	if !ok && series != nil {
		return nil
	}
	if !ok {
		// Lowering may need REAL columns: a REAL literal compared with one.
		// Which columns are REAL is for the segments to say when it runs.
		all := &segKinds{realCol: map[int]bool{}}
		for _, c := range src.cols {
			all.realCol[c] = true
		}
		if _, _, okReal := src.lower(all); !okReal {
			return nil
		}
		lows, one = nil, nil
	}
	return &segProgPlan{lows: lows, one: one, src: src}
}

// segCountOnly is the columns of cursor that body loads only into the
// argument of a count(), directly or through copies: whether each row holds
// a NULL is all the answer reads of them.
func segCountOnly(body []Instruction, cursor int, aggs []*aggItem) map[int]bool {
	var rb segRegsBuf
	writes := map[int]int{}
	for _, in := range body {
		_, w, _, ok := segInsnRegsInto(in, &rb)
		if !ok {
			return nil
		}
		for _, r := range w {
			writes[r]++
		}
	}
	held := map[int]int{} // register -> the column it holds
	other := map[int]bool{}
	for _, in := range body {
		if in.Op == OpColumn && in.P1 == cursor {
			if writes[in.P3] == 1 {
				held[in.P3] = in.P2
			} else {
				other[in.P2] = true
			}
			continue
		}
		if c, ok := held[in.P1]; ok && in.Op == OpSCopy && writes[in.P2] == 1 {
			held[in.P2] = c
			continue
		}
		r, _, _, _ := segInsnRegsInto(in, &rb)
		for _, x := range r {
			if c, ok := held[x]; ok {
				other[c] = true
			}
		}
	}
	var out map[int]bool
	for _, a := range aggs {
		if a.expr == nil || a.rowRegs[aggExprArg] == 0 {
			continue
		}
		c, ok := held[a.rowRegs[aggExprArg]-1]
		switch {
		case !ok:
		case a.kind != aggCount || a.distinct:
			other[c] = true
		case out == nil:
			out = map[int]bool{c: true}
		default:
			out[c] = true
		}
	}
	for c := range other {
		delete(out, c)
	}
	return out
}

// lower builds one program per aggregate for kinds, and one for them all.
func (src *segProgSource) lower(kinds *segKinds) ([]*segLowered, *segLowered, bool) {
	// ONE lowered body, shared. The aggregates differ only in the accumulate at
	// the end, so the predicate and the column reads are compiled once and each
	// aggregate gets a copy with its own terminal op; one more copy ends in
	// every aggregate's accumulate, each into registers of its own, for a
	// single pass (segRunProgramAll).
	base, okLow := segLowerBody(src.body, src.base, src.cursor, src.aggAt, kinds)
	if !okLow || (len(base.cols) == 0 && len(base.blocks) == 0 && src.series == nil) {
		return nil, nil, false
	}
	// Each aggregate's argument is read by the accumulate appended below,
	// outside the body: a service block that computes it must write it back.
	for _, a := range src.aggs {
		if a.expr != nil && a.rowRegs[aggExprArg] != 0 {
			base.readNatively(a.rowRegs[aggExprArg] - 1)
			if base.textVar != nil {
				base.textVar.readNatively(a.rowRegs[aggExprArg] - 1)
			}
		}
	}
	texts := base.textArgs(kinds)
	var tvTexts map[int]int
	if base.textVar != nil {
		tvTexts = base.textVar.textArgs(kinds)
	}
	lows := make([]*segLowered, 0, len(src.aggs))
	var one *segLowered
	oneAt := base.nRegs
	// A body that never leaves a row early sees every row of a run, which is
	// then each aggregate's row count: nothing counts them.
	counted := jit.SkipsRows(base.insns) || base.textVar != nil && jit.SkipsRows(base.textVar.insns)
	if len(src.aggs) > 1 && len(texts) == 0 {
		one = base.clone()
		if base.textVar != nil {
			oneAt = max(oneAt, base.textVar.nRegs)
		}
	}
	for j, a := range src.aggs {
		if a.distinctRuns {
			return nil, nil, false
		}
		argReg := 0
		switch a.kind {
		case aggCountStar:
			if a.expr != nil {
				return nil, nil, false
			}
		case aggSum, aggTotal, aggAvg, aggCount, aggMin, aggMax:
			if a.expr == nil || a.rowRegs[aggExprArg] == 0 {
				return nil, nil, false
			}
			argReg = a.rowRegs[aggExprArg] - 1
		default:
			return nil, nil, false
		}
		low := base.clone()
		low.agg = a.kind
		rowsReg := low.nRegs
		low.nRegs++
		low.sumReg, low.rowsReg = argReg, rowsReg
		// A REAL argument, which may be NULL (a NaN), accumulates in FAcc.
		isReal := a.kind != aggCountStar && low.real[argReg]
		// A TEXT cell is a min() or max() argument, or counted; nothing
		// else reads one.
		textSlot, isText := texts[argReg]
		isText = isText && a.kind != aggCountStar
		if isText && a.kind != aggMin && a.kind != aggMax && (a.kind != aggCount || a.distinct) {
			return nil, nil, false
		}
		// A count() of a NULL indicator steps on the rows it reads 0 for.
		indicator := a.kind == aggCount && !a.distinct && !isReal && !isText && low.holdsIndicator(argReg, 4)
		if one != nil && (isReal || indicator || a.distinct && a.kind != aggMin && a.kind != aggMax) {
			one = nil
		}
		if one != nil {
			// Every aggregate sees the rows the one counter at oneAt counts,
			// or all of them, and a count is that number.
			rows := -1
			if counted {
				rows = oneAt
			}
			sl := segAccSlot{agg: a.kind, acc: oneAt + 1 + j, rows: rows}
			acc := jit.ProgInsn{Op: jit.POpRAccSum, A: sl.acc, B: argReg}
			switch a.kind {
			case aggCountStar, aggCount:
				sl.acc = rows
			case aggMin:
				acc.Op = jit.POpRAccMin
			case aggMax:
				acc.Op = jit.POpRAccMax
			}
			if sl.acc != rows {
				one.add(acc)
				if one.textVar != nil {
					one.textVar.add(acc)
				}
			}
			one.multi = append(one.multi, sl)
		}
		switch {
		case a.distinct && a.kind != aggMin && a.kind != aggMax:
			// The distinct values are found in Go from the arguments the
			// program hands back (segDistinctAnswer, segRealDistinct). A
			// DISTINCT min or max is the plain one.
			low.nRegs--
			low.distinct = true
			low.add(jit.ProgInsn{Op: jit.POpEmitVal, A: argReg})
		case indicator:
			low.nRegs--
			low.textVar = nil
			low.add(jit.ProgInsn{Op: jit.POpJumpIfNotZero, A: jit.ProgNextRow, B: argReg}, jit.ProgInsn{Op: jit.POpAccCount})
		case a.kind == aggCountStar || (a.kind == aggCount && !isReal):
			// count(x) is the row count: segCleanInt64Column refuses a column
			// with a NULL bitmap or an exception, so every value the program
			// sees is non-NULL and countStep (func.c:1970) steps on every one.
			low.nRegs--
			low.add(jit.ProgInsn{Op: jit.POpAccCount})
		case a.kind == aggCount:
			low.nRegs--
			low.add(jit.ProgInsn{Op: jit.POpFAccCount, A: argReg})
		case isText && a.kind == aggMin:
			low.add(jit.ProgInsn{Op: jit.POpTextAccMin, A: argReg, B: rowsReg, C: textSlot})
		case isText:
			low.add(jit.ProgInsn{Op: jit.POpTextAccMax, A: argReg, B: rowsReg, C: textSlot})
		case a.kind == aggMin && isReal:
			low.add(jit.ProgInsn{Op: jit.POpFAccMin, A: argReg, B: rowsReg})
		case a.kind == aggMax && isReal:
			low.add(jit.ProgInsn{Op: jit.POpFAccMax, A: argReg, B: rowsReg})
		case isReal:
			low.add(jit.ProgInsn{Op: jit.POpFAccSum, A: argReg, B: rowsReg})
		case a.kind == aggMin:
			low.add(jit.ProgInsn{Op: jit.POpAccMin, A: argReg, B: rowsReg})
		case a.kind == aggMax:
			low.add(jit.ProgInsn{Op: jit.POpAccMax, A: argReg, B: rowsReg})
		default:
			low.add(jit.ProgInsn{Op: jit.POpAccSum, A: argReg, B: rowsReg})
		}
		low.fAcc = isReal && a.kind != aggCount && !low.distinct
		if tvSlot, ok := tvTexts[argReg]; isText && !ok {
			low.textVar = nil
		} else if isText {
			textSlot = tvSlot
		}
		if tv := low.textVar; tv != nil {
			// The same accumulate, on the same registers, in the text variant;
			// its own row counter sits past its own registers, and a TEXT
			// cell its own slot.
			acc := low.insns[len(low.insns)-1]
			if isText {
				acc.C = textSlot
			}
			if a.kind != aggCountStar && a.kind != aggCount && !low.distinct {
				acc.B = tv.nRegs
				tv.nRegs++
				tv.sumReg, tv.rowsReg = low.sumReg, acc.B
			}
			tv.agg, tv.fAcc, tv.distinct = low.agg, low.fAcc, low.distinct
			tv.add(acc)
		}
		low.zone = zoneShaped(low)
		lows = append(lows, low)
	}
	// Where every aggregate is an extreme a zone map answers without reading
	// a row, a pass each reads none.
	if one != nil && !slices.ContainsFunc(lows, func(l *segLowered) bool { return !l.zone }) {
		one = nil
	}
	if one != nil {
		one.nRegs = oneAt + 1 + len(src.aggs)
		count := jit.ProgInsn{Op: jit.POpRAccCount, A: oneAt}
		if counted {
			one.add(count)
		}
		if tv := one.textVar; tv != nil {
			if counted {
				tv.add(count)
			}
			tv.nRegs, tv.multi = one.nRegs, one.multi
		}
	}
	return lows, one, true
}

// textArgs makes a TEXT slot of each column kinds says holds TEXT cells whose
// loads no step of l reads or overwrites, so only an accumulate appended after
// the body can read them, and returns each such load's register with its
// slot. A register holding a cell is not a value: one any step reads keeps
// its column an INTEGER slot, which a TEXT segment declines.
func (l *segLowered) textArgs(kinds *segKinds) map[int]int {
	var out map[int]int
	for k, c := range l.cols {
		if !kinds.text(c) || l.nullCol[k] || k < len(l.realCol) && l.realCol[k] {
			continue
		}
		// The registers holding a cell: the loads, and copies of them.
		loads := map[int]bool{}
		moves := func(in jit.ProgInsn) bool {
			return in.Op == jit.POpLoadCol && in.B == k || in.Op == jit.POpLoadReg && loads[in.B]
		}
		for grown := true; grown; {
			grown = false
			for _, in := range l.insns {
				if moves(in) && !loads[in.A] {
					loads[in.A], grown = true, true
				}
			}
		}
		clean := len(loads) > 0
		for _, in := range l.insns {
			if !clean {
				break
			}
			if moves(in) {
				continue
			}
			uses, defs, all := jit.StepRegs(in)
			if in.Op == jit.POpService {
				if in.A < 0 || in.A >= len(l.blocks) {
					clean = false
					break
				}
				uses, defs, all = l.blocks[in.A].load, l.blocks[in.A].writeBack, false
			}
			clean = !all && !(in.BCol && in.B == k) && !(in.CCol && in.C == k)
			for _, r := range append(slices.Clip(uses), defs...) {
				clean = clean && !loads[r]
			}
		}
		if !clean {
			continue
		}
		for len(l.textCol) < len(l.cols) {
			l.textCol = append(l.textCol, false)
		}
		l.textCol[k] = true
		if out == nil {
			out = map[int]int{}
		}
		for r := range loads {
			out[r] = k
		}
	}
	return out
}

// holdsIndicator reports whether every step of l that writes r loads a NULL
// indicator into it, or copies one, through at most depth copies.
func (l *segLowered) holdsIndicator(r, depth int) bool {
	if depth < 0 {
		return false
	}
	seen := false
	for _, in := range l.insns {
		_, defs, all := jit.StepRegs(in)
		if in.Op == jit.POpService {
			if in.A < 0 || in.A >= len(l.blocks) {
				return false
			}
			defs, all = l.blocks[in.A].writeBack, false
		}
		if all {
			return false
		}
		if !slices.Contains(defs, r) {
			continue
		}
		switch {
		case in.Op == jit.POpLoadCol && in.B < len(l.nullCol) && l.nullCol[in.B]:
		case in.Op == jit.POpLoadReg && in.B != r && l.holdsIndicator(in.B, depth-1):
		default:
			return false
		}
		seen = true
	}
	return seen
}

// textAccSlot is the slot whose TEXT cells l's min() or max() keeps, -1 for
// a program with none.
func (l *segLowered) textAccSlot() int {
	if l == nil {
		return -1
	}
	if n := len(l.insns); n > 0 && (l.insns[n-1].Op == jit.POpTextAccMin || l.insns[n-1].Op == jit.POpTextAccMax) {
		return l.insns[n-1].C
	}
	return -1
}

// segPlanAggs returns the aggregates the plan's n output columns compute,
// each column's in order, or nil when there are none.
//
// The per-item checks are segPlanSoleAgg's, applied to every item instead of
// insisting there be one: no bare group column and no hoist (both read the
// group's ANCHOR ROW, which these opcodes never touch), no separator.
// DISTINCT is allowed: segProgPeephole hands its values back to Go. The
// plan-wide checks -- scopes sources, no HAVING, no ORDER BY, no anchor --
// still have to hold once.
func segPlanAggs(plan *aggPlan, n, scopes int) []*aggItem {
	if plan == nil || len(plan.scopes) != scopes || len(plan.outPlans) != n ||
		plan.havingPlan != nil || len(plan.orderPlans) != 0 || plan.anchorCheck != nil {
		return nil
	}
	out := make([]*aggItem, 0, n)
	for _, item := range plan.outPlans {
		if item == nil || item.usesGroupBare || len(item.hoisted) != 0 {
			return nil
		}
		for _, a := range item.aggTemplates {
			if a == nil || a.sepExpr != nil {
				return nil
			}
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// segProgPeephole rewrites prog when its scan loop lowers to the program JIT.
//
//	Init; AggReset; OpenRead c (or generate_series); <prologue>; Rewind c -> close
//	top:   <any body segment_lower.go lowers>; AggStep
//	       Next c -> top
//	close: Close c; AggResult ... (one per output); ResultRow dst n; Halt
//
// Unlike the fixed-shape recognisers it moves nothing: the Rewind becomes a
// Goto to an appended block holding the OpSegProgram guard, the Rewind
// itself and a Goto back (see the comment at the rewrite).
func segProgPeephole(prog *Program) bool {
	if !jitEnabled || !jit.Available || prog == nil {
		return false
	}
	in := prog.Insns
	if len(in) < 9 || in[0].Op != OpInit || in[1].Op != OpAggReset {
		return false
	}
	isSeries := segSeriesOpen(in[2])
	if in[2].Op != OpOpenRead && !isSeries {
		return false
	}
	rewindAt := segAggRewindAt(in, 3)
	if rewindAt >= len(in) || in[rewindAt].Op != OpRewind {
		return false
	}
	end := len(in)
	if in[end-1].Op != OpHalt || in[end-2].Op != OpResultRow {
		return false
	}
	// N consecutive AggResult, one per output column. ResultRow must read exactly that range.
	nAgg := 0
	for i := end - 3; i >= 0 && in[i].Op == OpAggResult; i-- {
		nAgg++
	}
	if nAgg == 0 || in[end-2].P2 != nAgg {
		return false
	}
	guard, results, ok := segGuardResults(prog, in[end-2-nAgg:end-2])
	if !ok {
		return false
	}
	// Halt, ResultRow, then nAgg AggResults, then Close.
	closeAt := end - 3 - nAgg
	if closeAt < 0 || in[closeAt].Op != OpClose {
		return false
	}
	dstBase := in[closeAt+1].P1
	if in[end-2].P1 != dstBase {
		return false
	}
	for i := 0; i < nAgg; i++ {
		if in[closeAt+1+i].P1 != dstBase+i {
			return false
		}
	}
	if in[rewindAt].P2 != closeAt {
		return false
	}
	nextAt := closeAt - 1
	if in[nextAt].Op != OpNext || in[nextAt].P2 != rewindAt+1 || in[nextAt].P1 != in[rewindAt].P1 {
		return false
	}
	aggAt := nextAt - 1
	if in[aggAt].Op != OpAggStep || in[aggAt].P3 != 0 {
		return false
	}
	plan, ok := in[aggAt].P4.(*aggPlan)
	if !ok {
		return false
	}
	cursor := in[rewindAt].P1
	var series []int
	if isSeries {
		if in[2].P1 != cursor {
			return false
		}
		series = []int{cursor}
	}
	pplan := segProgPlanFor(in[rewindAt+1:aggAt], rewindAt+1, cursor, aggAt, plan, nAgg, series)
	if pplan == nil {
		return false
	}
	pplan.order = segScanOrder(in[3:rewindAt], plan)
	if guard < 0 {
		guard = dstBase
	} else {
		prog.NReg += len(pplan.src.aggs)
	}
	// DISPLACE the Rewind; do not insert the guard.
	//
	// The other recognisers splice their guard in at a fixed index and shift
	// every jump target by one, which is safe only because their matchers accept
	// a fixed opcode list -- they know exactly which P2 fields are addresses.
	// This matcher accepts ANY body that lowers, so an opcode carrying a jump the
	// shift list had not been told about silently survives pointing one short.
	// That is not hypothetical: teaching the lowering about OpNotNull admitted
	// "k IN (1,2)", whose IN chain is built from them, and the unshifted targets
	// corrupted the FALLBACK loop -- so every pager without segments, which is
	// every ordinary connection, answered 0 for "count(*) WHERE k IN (1,2)"
	// where C SQLite answers 8. A silently empty filter is the worst answer this
	// engine can give, and it passed two corpus sweeps.
	//
	// So nothing moves. The Rewind -- the one instruction the matcher has proved
	// is a single slot nothing else jumps to -- becomes a Goto to a block
	// appended past the Halt, which runs the guard, then the displaced Rewind,
	// then a Goto back to the body. Every existing address stays exactly what it
	// was, including the ones this recogniser never learned to recognise.
	guardAt := len(in)
	out := make([]Instruction, len(in), len(in)+6+len(results))
	copy(out, in)
	out[rewindAt] = Instruction{Op: OpGoto, P2: guardAt}
	out = append(out,
		// guardAt: serve -> the emit tail; decline -> fall through.
		Instruction{Op: OpSegProgram, P1: guard, P2: cursor, P3: guardAt + 3,
			P4: pplan},
		in[rewindAt], // its P2 (the empty-table exit) still holds
		Instruction{Op: OpGoto, P2: rewindAt + 1}, // where the Rewind used to fall through
		// guardAt+3: the served tail. AggResult is repeated only for an item
		// that is more than its aggregate, reading the value the guard left
		// (segServedResults): the original would overwrite dst with
		// accumulators the loop never filled.
		in[closeAt],
	)
	out = append(out, results...)
	out = append(out,
		Instruction{Op: OpResultRow, P1: dstBase, P2: nAgg},
		Instruction{Op: OpHalt},
	)
	prog.Insns = out
	return true
}
