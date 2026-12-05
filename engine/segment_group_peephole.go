package engine

import (
	"slices"

	"github.com/samyfodil/musql/internal/jit"
)

// Recognizer for hash-drained GROUP BY over columnar tables. A separate matcher
// (like ORDER BY) due to its own skeleton. Replaces only the scan loop; the drain
// is unchanged, preserving group order and finalization.

// segGroupPeephole rewrites GROUP BY with all-integer keys and lowered
// arguments, optionally under a WHERE of the predicates segParsePredBlock reads.
//
//	Init; OpenRead c (or generate_series); <prologue: seek hints, ...>; Rewind c -> close
//	top:   [<predicate blocks and IN lists, each jumping to the Next>]
//	       <the key, Column c.x or computed> ...; MakeRecord -> key
//	       [Column c.x -> r; [ClearSubtype r]; SCopy r -> arg] ...   the aggregates' arguments
//	       [<literal> -> r; SCopy r -> sep] ...                      a group_concat's separator
//	       HashAggStep; Next c -> top
//	close: Close c; HashAggSort ... <the drain, unchanged>
//
// It puts OpSegHashAgg after the seek hints, shifting the jumps after it by
// one; on success it fills the hash buckets itself and jumps to the
// HashAggSort, past the loop and its Close.
func segGroupPeephole(prog *Program) bool {
	if !jitEnabled || prog == nil {
		return false
	}
	in := prog.Insns
	if len(in) < 10 || in[0].Op != OpInit {
		return false
	}
	// An ORDER BY's sorter is opened ahead of the scan.
	openAt := 1
	for openAt < len(in)-1 && in[openAt].Op == OpSorterOpen {
		openAt++
	}
	open := in[openAt]
	series := segSeriesOpen(open)
	if open.Op != OpOpenRead && !series {
		return false
	}
	rewindAt := openAt + 1
	for rewindAt < len(in) && segGroupPrologue(in[rewindAt].Op) {
		rewindAt++
	}
	if rewindAt >= len(in) || in[rewindAt].Op != OpRewind {
		return false
	}
	cursor := in[rewindAt].P1
	if open.P1 != cursor {
		return false
	}
	// The guard goes after the seek hints, so the cursor it weighs knows its
	// seek, and before an OpAutoIndexOrder, whose materializing the walk avoids.
	guardAt := openAt + 1
	for i := openAt + 1; i < rewindAt; i++ {
		switch in[i].Op {
		case OpSeekRowidHint, OpSeekRowidSetHint, OpSeekIndexHint, OpSeekRowidRangeHint, OpRowidReadBound:
			guardAt = i + 1
		}
	}

	// An optional WHERE first: the same predicate groups the filtered count
	// accepts, each skipping the row by jumping to the Next after the step.
	stepAt := rewindAt + 1
	for stepAt < len(in) && in[stepAt].Op != OpHashAggStep {
		stepAt++
	}
	if stepAt+1 >= len(in) {
		return false
	}
	var preds []segPlanPred
	var lists []segPlanList
	pc := rewindAt + 1
	for {
		more, npc, ok := segParsePredBlockOnce(in, pc, stepAt, cursor, stepAt+1)
		if !ok {
			return false
		}
		preds, pc = append(preds, more...), npc
		if pl, npc, ok := segParseInListGroup(in, pc, stepAt, cursor, stepAt+1); ok {
			lists, pc = append(lists, pl), npc
			continue
		}
		break
	}

	// Scan body: the key's computation up to its MakeRecord, Column/SCopy for
	// each argument, then the step. A key that is more than a column is
	// computed by a program over the body before the record (segGroupKeys).
	regCol := map[int]int{}
	// A literal the body loads past the key, and the copy of it an aggregate
	// reads: a group_concat's separator, checked below.
	litReg := map[int]bool{}
	var lits []Instruction
	bodyAt := pc
	keyAt := -1
	plainKey := true
	for ; pc < len(in) && in[pc].Op != OpHashAggStep; pc++ {
		switch op := in[pc]; {
		case op.Op == OpMakeRecord:
			if keyAt >= 0 {
				return false // one group-key record, not two
			}
			keyAt = pc
		case op.Op == OpColumn && op.P1 == cursor:
			if litReg[op.P3] {
				return false
			}
			regCol[op.P3] = op.P2
		case keyAt >= 0 && (segLoadsLiteral(op.Op) || op.Op == OpSCopy && litReg[op.P1]):
			if _, isCol := regCol[op.P2]; isCol || litReg[op.P2] {
				return false
			}
			litReg[op.P2] = true
			lits = append(lits, op)
		case op.Op == OpClearSubtype && keyAt >= 0:
			// A column's value carries no subtype to drop.
			if _, ok := regCol[op.P1]; !ok {
				return false
			}
		case op.Op == OpSCopy:
			if src, ok := regCol[op.P1]; ok {
				regCol[op.P2] = src
			} else if keyAt < 0 {
				plainKey = false
			} else {
				return false
			}
		case keyAt < 0:
			plainKey = false
		default:
			return false
		}
	}
	if keyAt < 0 || in[keyAt].P2 <= 0 || pc+1 >= len(in) {
		return false
	}
	keyBase, keyN := in[keyAt].P1, in[keyAt].P2
	step := in[pc]
	if step.Op != OpHashAggStep || in[pc+1].Op != OpNext ||
		in[pc+1].P1 != cursor || in[pc+1].P2 != rewindAt+1 {
		return false
	}
	agg, okAgg := step.P4.(*aggPlan)
	if !okAgg || agg == nil || len(agg.cursors) != 1 || agg.cursors[0] != cursor {
		return false
	}
	// The walk hands each step the cells it read, or with bare columns the
	// group's whole last row (segGroupBulk), which an order other than the
	// rowids' would move. ORDER BY excluded: OpHashAggSort emits only for the
	// group keys (no evaluation).
	// A WITHOUT ROWID table's rows arrive in PRIMARY KEY order, or an
	// OpAutoIndexOrder's, which the walk keeps where each group's rows then
	// run in the PRIMARY KEY's order or its reverse (segGroupPKOrder): pkDir.
	pkDir, pkInts := 0, false
	if segOpensKeyOrdered(open) {
		var groupCols []int
		for i := 0; plainKey && i < in[keyAt].P2; i++ {
			if c, ok := regCol[in[keyAt].P1+i]; ok {
				groupCols = append(groupCols, c)
			}
		}
		var order *autoIndexKey
		orders := 0
		for i := openAt + 1; i < rewindAt; i++ {
			if in[i].Op == OpAutoIndexOrder {
				order, _ = in[i].P4.(*autoIndexKey)
				orders++
			}
		}
		if orders == 0 || orders == 1 && order != nil {
			pkDir, pkInts = segGroupPKOrder(open.P4.(*resolvedTable), order, groupCols)
		}
	}
	// An ORDER BY term the sorter evaluates reads what a result column does;
	// a subquery in one can read any of the row.
	orderBare := false
	for _, o := range agg.orderPlans {
		if o.item == nil {
			continue
		}
		if len(o.item.hoisted) != 0 || exprHasAnchorSubquery(o.item.rewritten) {
			return false
		}
		orderBare = orderBare || o.item.usesGroupBare
	}
	bare, magnet := false, false
	if orderBare || !aggPlanReadsOnlyLoweredColsExceptOrder(agg) {
		magnet = aggPlanBareMagnet(agg)
		if series || !magnet && !aggPlanBareOnly(agg) {
			return false
		}
		if segOpensKeyOrdered(open) && pkDir == 0 {
			return false
		}
		for i := openAt + 1; i < rewindAt; i++ {
			switch in[i].Op {
			case OpSeekRowidHint, OpSeekRowidSetHint, OpSeekIndexHint, OpSeekRowidRangeHint, OpRowidReadBound:
				return false
			case OpAutoIndexOrder:
				if pkDir == 0 {
					return false
				}
			}
		}
		bare = true
	}
	// OpAutoIndexOrder uses index order, not ROWID order; order-sensitive
	// aggregates must decline where the walk cannot keep it -- but for a sum,
	// total or avg, which an order changes only by where an overflow falls,
	// the walk may prove at run time that no order overflows
	// (segIntSumsOrderFree), and then takes the segments' own order, the
	// cheaper to read, though it could keep the scan's.
	intOrderFree, ordered, others := false, bare, false
	for i := 1; i < rewindAt; i++ {
		if in[i].Op != OpAutoIndexOrder && !segOpensKeyOrdered(in[i]) {
			continue
		}
		for _, it := range aggPlanTemplates(agg) {
			if !it.orderSensitive() {
				continue
			}
			sum := (it.kind == aggSum || it.kind == aggTotal || it.kind == aggAvg) && !it.distinct && it.filter == nil && it.orderBy == nil
			switch {
			case sum:
				intOrderFree = true
			case pkDir == 0:
				return false
			default:
				others = true
			}
			ordered = ordered || pkDir != 0
		}
	}
	if others {
		intOrderFree = false
	}
	if !ordered {
		pkDir = 0
	}

	gplan := &segGroupPlan{agg: agg, seg: step.P2, preds: preds, lists: lists, bare: bare, magnet: magnet, series: series, intOrderFree: intOrderFree, pkOrder: pkDir, pkIntKeys: pkInts}
	argsAt := bodyAt
	if plainKey {
		for i := 0; i < keyN; i++ {
			c, okc := regCol[keyBase+i]
			if !okc {
				return false
			}
			gplan.keyCols = append(gplan.keyCols, c)
			gplan.keyRegs = append(gplan.keyRegs, keyBase+i)
		}
	} else {
		if keyN != 1 {
			return false
		}
		for _, x := range in[bodyAt:keyAt] {
			if _, _, jump, _ := segInsnRegs(x); jump {
				return false
			}
		}
		// Its service blocks (a math kernel's rare inputs, a call native code
		// does not make) run as an aggregate program's do (segGroupKeys).
		// The key is read past the body (POpEmitVal), so a service block that
		// computes it writes it back.
		low, okLow := segLowerBodyLive(in[bodyAt:keyAt], bodyAt, cursor, keyAt, nil, []int{keyBase})
		if !okLow {
			return false
		}
		low.add(jit.ProgInsn{Op: jit.POpEmitVal, A: keyBase})
		gplan.keyProg, gplan.keyCols, gplan.keyRegs = low, []int{-1}, []int{keyBase}
		gplan.keyReal = low.real[keyBase]
		argsAt = keyAt + 1
	}
	// The lowered argument registers are every OTHER register the body wrote
	// that is not part of the key record and not the scratch a Column landed
	// in first. Taking them from the SCopy destinations is what identifies
	// them: planAggArgRegs reserved those registers, and the body copies each
	// argument into its own.
	for i := argsAt; i < pc; i++ {
		if in[i].Op != OpSCopy {
			continue
		}
		dst := in[i].P2
		if dst >= keyBase && dst < keyBase+keyN {
			continue // part of the group key
		}
		if litReg[dst] {
			continue
		}
		c, okc := regCol[dst]
		if !okc {
			return false
		}
		gplan.argCols = append(gplan.argCols, c)
		gplan.argRegs = append(gplan.argRegs, dst)
	}

	// The drain must be the hash one, untouched, and must follow immediately.
	at := pc + 2
	if at >= len(in) || in[at].Op != OpClose {
		return false
	}
	at++
	// The walk resumes the loop's own path past the Close: an ORDER BY's
	// counters are set there before the drain.
	drainAt := at
	for at < len(in) && in[at].Op == OpInteger {
		at++
	}
	// A drain in the order the groups were made (P3) reads the scan's order,
	// which the walk does not keep.
	if at >= len(in) || in[at].Op != OpHashAggSort || in[at].P3 != 0 {
		return false
	}

	// A bound a once-block computes is computed before the walk: a copy of
	// each such block goes ahead of the guard, which then reads its register.
	// The loop's own copy, should the walk decline, finds its flag set.
	var once []Instruction
	for _, p := range preds {
		if p.Reg == 0 {
			continue
		}
		if !plainKey {
			return false
		}
		base := guardAt + len(once)
		for _, x := range in[p.once[0]:p.once[1]] {
			if x.Op == OpNotNull {
				x.P2 = base + p.once[1] - p.once[0]
			}
			once = append(once, x)
		}
	}
	// A literal is a group_concat's separator, or is copied to one, and is
	// loaded before the walk, which runs no body.
	for _, x := range lits {
		sep := slices.ContainsFunc(aggPlanTemplates(agg), func(it *aggItem) bool {
			return it.kind == aggGroupConcat && it.sepExpr != nil && it.rowRegs[aggExprSep]-1 == x.P2
		})
		copied := x.Op != OpSCopy && slices.ContainsFunc(lits, func(y Instruction) bool { return y.Op == OpSCopy && y.P1 == x.P2 })
		if !sep && !copied {
			return false
		}
	}
	once = append(once, lits...)
	shift := 1 + len(once)

	// Rewrite: the guard goes before the Rewind, and on success jumps straight
	// to the drain with the buckets already filled.
	out := make([]Instruction, 0, len(in)+shift)
	out = append(out, in[:guardAt]...)
	out = append(out, once...)
	out = append(out, Instruction{Op: OpSegHashAgg, P1: cursor, P2: drainAt + shift, P4: gplan})
	for _, ins := range in[guardAt:] {
		if segJoinJumpsP2(ins.Op) && ins.P2 >= guardAt {
			ins.P2 += shift
		}
		out = append(out, ins)
	}
	prog.Insns = out
	return true
}

// segLoadsLiteral reports an opcode that writes a constant, or a bound
// parameter, to its P2 and does nothing else.
func segLoadsLiteral(op OpCode) bool {
	switch op {
	case OpString8, OpInteger, OpInt64, OpReal, OpNull, OpBlob, OpVariable:
		return true
	}
	return false
}

// segGroupPrologue is segIsScanPrologue with every literal a seek key may load
// and the rowid IN list's hint: the walk weighs a seek rather than ignoring
// one, so its key's class does not matter.
func segGroupPrologue(op OpCode) bool {
	switch op {
	case OpString8, OpReal, OpBlob, OpNull, OpSeekRowidSetHint:
		return true
	}
	return segIsScanPrologue(op)
}

// segGroupPKOrder says how the rows of each group of a WITHOUT ROWID table's
// scan run when the scan is in order's order, or with none the PRIMARY KEY's:
// 1 in the PRIMARY KEY's order, -1 in its reverse, 0 in neither. Under an
// order, a column of groupCols, the GROUP BY's plain columns, is one value
// throughout a group, so it orders nothing there, and the columns left must
// run as the PRIMARY KEY's left do, every one the same way round. One value
// is only sure of INTEGERs, which no collation groups or orders apart: ints
// reports that the answer holds for keys that are.
func segGroupPKOrder(tbl *resolvedTable, order *autoIndexKey, groupCols []int) (dir int, ints bool) {
	pk := tbl.pkOrderKey()
	if pk == nil {
		return 0, false
	}
	if order == nil {
		return 1, false
	}
	if order.multiOr != nil || order.exprs != nil || len(order.colls) < len(order.cols) || len(order.desc) < len(order.cols) {
		return 0, false
	}
	type term struct {
		col  int
		desc bool
		coll string
	}
	var rest []term
	for k, c := range order.cols {
		if c < 0 || c >= len(tbl.cols) {
			return 0, false
		}
		coll := effectiveCollation(order.colls[k])
		if !slices.Contains(groupCols, c) {
			rest = append(rest, term{c, order.desc[k], coll})
		} else if !equalFoldName(coll, effectiveCollation(tbl.cols[c].Collation)) {
			return 0, false
		}
	}
	at := 0
	for k, c := range pk.cols {
		if slices.Contains(groupCols, c) {
			continue
		}
		if at >= len(rest) || rest[at].col != c || !equalFoldName(rest[at].coll, effectiveCollation(pk.colls[k])) {
			return 0, false
		}
		d := 1
		if rest[at].desc != pk.desc[k] {
			d = -1
		}
		if dir != 0 && d != dir {
			return 0, false
		}
		dir = d
		at++
	}
	if dir == 0 {
		dir = 1 // a group is one row
	}
	return dir, len(groupCols) > 0
}

// segOpensKeyOrdered reports an OpenRead of a WITHOUT ROWID table: its scan
// runs in PRIMARY KEY order, which the segments' rows, kept as written, do
// not. What reads them in place treats it as it does an OpAutoIndexOrder.
func segOpensKeyOrdered(open Instruction) bool {
	t, ok := open.P4.(*resolvedTable)
	return open.Op == OpOpenRead && ok && t != nil && t.withoutRowid
}
