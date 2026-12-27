package engine

import "slices"

// Recognizer for "ORDER BY <int columns> LIMIT n [OFFSET m]" over columnar
// tables (a literal OFFSET; the sorter's bound is then m+n), a key also being
// integer arithmetic over the columns (segKeyExpr).
// Introduces a guard and leaves the original program as a fallback for
// runtime declines (non-int64 columns, NULLs, exceptions).

// segOrderPeephole rewrites prog when it is an ORDER BY ... LIMIT over a table
// whose key and output columns are all plain integers. Reports whether it did.
//
//	Init; SorterOpen s (bounded); OpenRead c; <prologue>; Rewind c -> close
//	top:   Column c.x -> r; [SCopy r -> r'] ...  keys, then outputs
//	       [Integer; Add|Subtract|Multiply|Divide|Remainder] ...  in a key
//	       [SorterCheck s]; MakeRecord base n -> rec; SorterInsert s rec
//	       Next c -> top
//	close: Close c; <drain: limit, [offset], SorterSort s ... ResultRow ...>; Halt
//
// It puts OpSegOrderLimit after the OpenRead, shifting the jumps after it by
// one, and appends the loop that hands out the rows it kept (OpSegEmitRow).
func segOrderPeephole(prog *Program) bool {
	if !jitEnabled || prog == nil {
		return false
	}
	in := prog.Insns
	if len(in) < 14 || in[0].Op != OpInit || in[1].Op != OpSorterOpen || in[2].Op != OpOpenRead {
		return false
	}
	ki, ok := in[1].P4.(*sorterKeyInfo)
	if !ok || ki == nil || ki.nKey <= 0 || ki.bound <= 0 {
		// bound <= 0 is unbounded: nothing to optimize.
		return false
	}
	// NULLS placement must be DEFAULT (no special code needed).
	// COLLATION is passed to the driver; both paths use the same comparator.
	for i := 0; i < ki.nKey; i++ {
		if i < len(ki.nulls) && ki.nulls[i] != NullsDefault {
			return false
		}
	}
	sorterNum := in[1].P1

	rewindAt := 3
	for rewindAt < len(in) && segIsScanPrologue(in[rewindAt].Op) {
		// OpAutoIndexOrder uses index order for tie-breaking, not rowid order.
		if in[rewindAt].Op == OpAutoIndexOrder {
			return false
		}
		rewindAt++
	}
	if rewindAt >= len(in) || in[rewindAt].Op != OpRewind {
		return false
	}
	cursor := in[rewindAt].P1
	if in[2].P1 != cursor {
		return false
	}

	// Scan body: Column and SCopy, and integer arithmetic over them for a
	// key, building each register's value as a key expression.
	tbl, _ := in[2].P4.(*resolvedTable)
	regKey := map[int]*segKeyExpr{}
	pc := rewindAt + 1
	checked := false
	for pc < len(in) {
		switch ins := in[pc]; ins.Op {
		case OpSorterCheck:
			// Sorter size guard: skipped because this path builds only top-k
			// records. The output columns may follow it (deferLoad).
			if checked || ins.P1 != sorterNum {
				return false
			}
			checked = true
		case OpColumn:
			if ins.P1 != cursor {
				return false
			}
			regKey[ins.P3] = segKeyColumn(ins.P2)
		case OpSCopy:
			src, okSrc := regKey[ins.P1]
			if !okSrc {
				return false
			}
			regKey[ins.P2] = src
		case OpInteger:
			regKey[ins.P2] = segKeyLiteral(int64(ins.P1))
		case OpInt64:
			v, okV := ins.P4.(int64)
			if !okV {
				return false
			}
			regKey[ins.P2] = segKeyLiteral(v)
		case OpAdd, OpSubtract, OpMultiply, OpDivide, OpRemainder:
			l, okL := regKey[ins.P2]
			r, okR := regKey[ins.P1]
			if !okL || !okR || !segKeyOperandsInt(l, r, tbl) {
				return false
			}
			e := segKeyArithOf(ins.Op, l, r)
			if e == nil {
				return false
			}
			regKey[ins.P3] = e
		default:
			goto bodyDone
		}
		pc++
	}
bodyDone:
	if pc+2 >= len(in) || in[pc].Op != OpMakeRecord || in[pc+1].Op != OpSorterInsert ||
		in[pc+2].Op != OpNext {
		return false
	}
	recBase, nRec, keep := in[pc].P1, in[pc].P2, in[pc].P5&p5KeepReal
	if in[pc+1].P1 != sorterNum || in[pc+2].P1 != cursor || in[pc+2].P2 != rewindAt+1 {
		return false
	}
	if nRec <= ki.nKey {
		return false
	}
	cols := make([]int, nRec)
	keyExpr := make([]*segKeyExpr, ki.nKey)
	hasExpr := false
	for i := 0; i < nRec; i++ {
		e, okc := regKey[recBase+i]
		if !okc {
			return false
		}
		if c, isCol := e.column(); isCol {
			cols[i] = c
			continue
		}
		if i >= ki.nKey || tbl == nil || tbl.withoutRowid {
			return false
		}
		cp := &segKeyExpr{terms: slices.Clone(e.terms)}
		cp.finish()
		cols[i], keyExpr[i], hasExpr = -1, cp, true
	}

	offset, outBase, nOut, ok := segSorterDrain(in, pc+3, sorterNum, ki.bound)
	var reloadCols []int
	if !ok {
		offset, outBase, reloadCols, ok = segSorterReloadDrain(in, pc+3, sorterNum, ki.bound, tbl)
		if !ok {
			return false
		}
		nOut = len(reloadCols)
	}
	// Output column i is record field nKey + i (payload starts after keys),
	// or what the drain reads again (reloadCols).
	if reloadCols == nil && ki.nKey+nOut > nRec {
		return false
	}
	plan := &segOrderPlan{limit: ki.bound, offset: offset, nOut: nOut}
	for i := 0; i < ki.nKey; i++ {
		plan.keyCols = append(plan.keyCols, cols[i])
		desc := false
		if i < len(ki.desc) {
			desc = ki.desc[i]
		}
		plan.keyDesc = append(plan.keyDesc, desc)
		coll := ""
		if i < len(ki.coll) {
			coll = ki.coll[i]
		}
		plan.keyColl = append(plan.keyColl, coll)
	}
	for i := 0; i < nOut; i++ {
		if reloadCols != nil {
			plan.outCols = append(plan.outCols, reloadCols[i])
			continue
		}
		plan.outCols = append(plan.outCols, cols[ki.nKey+i])
	}
	if hasExpr {
		plan.keyExpr = keyExpr
	}
	// Rows the key ties come out in scan order, which for a WITHOUT ROWID
	// table is its PRIMARY KEY's and not the segments'.
	if t, _ := in[2].P4.(*resolvedTable); t != nil && t.withoutRowid && !t.keyHoldsPK(plan.keyCols, plan.keyColl) {
		if t.pkOrderKey() == nil || hasGeneratedCols(t.cols) {
			return false
		}
		plan.tieTbl = t
	}

	// Rewrite: insert guard at index 3, shift subsequent addresses, append emit loop.
	out := make([]Instruction, 0, len(in)+5)
	out = append(out, in[0], in[1], in[2])
	emitAt := len(in) + 1
	out = append(out, Instruction{Op: OpSegOrderLimit, P1: outBase, P2: cursor, P3: emitAt, P4: plan})
	for _, ins := range in[3:] {
		switch ins.Op {
		case OpRewind, OpNext, OpIfNot, OpSorterSort, OpSorterNext, OpIf, OpGoto, OpSorterCheck, OpNe:
			ins.P2++
		}
		out = append(out, ins)
	}
	out = append(out,
		Instruction{Op: OpSegEmitRow, P1: outBase, P2: emitAt + 3, P3: nOut, P5: keep},
		Instruction{Op: OpResultRow, P1: outBase, P2: nOut},
		Instruction{Op: OpGoto, P2: emitAt},
		Instruction{Op: OpHalt})
	prog.Insns = out
	return true
}

// segSorterDrain matches the sorter's drain from the OpClose that ends the
// fill loop at closeAt to the program's final OpHalt -- exactly, because a
// drain the recognizer misread would emit wrong rows. It reports the OFFSET,
// the first output register and the number of output columns.
// segSorterReloadDrain is segSorterDrain for a drain that reads each sorted
// row again by its rowid (reloadSortedRow): the output is what it reads
// through its cursor over tbl, each a column read as it is.
//
//	close: Close c; [Integer offset]; Integer limit; Integer 1
//	       OpenRead d (p5Reload); RowidReadBound d; SorterSort s -> end
//	       [offset skip]; If limit -> rows; Goto end
//	rows:  SorterData s -> rec; RecordColumn rec 0 -> key
//	       SeekRowidHint d key; Rewind d -> after
//	top:   Rowid d -> got; Ne got key -> next
//	       Column d.x -> r; SCopy r -> out+i ...; ResultRow out n; Goto after
//	next:  Next d -> top
//	after: Subtract; SorterNext s -> rows; end: Halt
func segSorterReloadDrain(in []Instruction, closeAt, sorterNum, bound int, tbl *resolvedTable) (offset, outBase int, outCols []int, ok bool) {
	at := closeAt
	if tbl == nil || at >= len(in) || in[at].Op != OpClose {
		return 0, 0, nil, false
	}
	at++
	if at+2 >= len(in) || in[at].Op != OpInteger || in[at+1].Op != OpInteger {
		return 0, 0, nil, false
	}
	if in[at+2].Op == OpInteger {
		offset = int(in[at].P1)
		if offset < 0 || offset+int(in[at+1].P1) != bound {
			return 0, 0, nil, false
		}
		at++
	}
	at += 2
	if at+2 >= len(in) || in[at].Op != OpOpenRead || in[at].P5&p5Reload == 0 || in[at].P4 != any(tbl) ||
		in[at+1].Op != OpRowidReadBound || in[at+2].Op != OpSorterSort || in[at+2].P1 != sorterNum {
		return 0, 0, nil, false
	}
	cur := in[at].P1
	sortAt := at + 2
	if offset > 0 {
		if sortAt+4 >= len(in) || in[sortAt+1].Op != OpIf || in[sortAt+1].P2 != sortAt+3 ||
			in[sortAt+2].Op != OpGoto || in[sortAt+2].P2 != sortAt+5 || in[sortAt+3].Op != OpSubtract || in[sortAt+4].Op != OpGoto {
			return 0, 0, nil, false
		}
		sortAt += 4
	}
	at = sortAt + 1
	if at+8 >= len(in) || in[at].Op != OpIf || in[at+1].Op != OpGoto || in[at+2].Op != OpSorterData || in[at+2].P1 != sorterNum {
		return 0, 0, nil, false
	}
	rec, key := in[at+2].P2, in[at+3].P3
	if in[at+3].Op != OpRecordColumn || in[at+3].P1 != rec || in[at+3].P2 != 0 ||
		in[at+4].Op != OpSeekRowidHint || in[at+4].P1 != cur || in[at+4].P2 != key ||
		in[at+5].Op != OpRewind || in[at+5].P1 != cur ||
		in[at+6].Op != OpRowid || in[at+6].P1 != cur ||
		in[at+7].Op != OpNe || in[at+7].P1 != in[at+6].P2 || in[at+7].P3 != key {
		return 0, 0, nil, false
	}
	top := at + 6
	at += 8
	outBase = -1
	for at+1 < len(in) && in[at].Op == OpColumn {
		c, sc := in[at], in[at+1]
		if c.P1 != cur || sc.Op != OpSCopy || sc.P1 != c.P3 {
			return 0, 0, nil, false
		}
		if outBase < 0 {
			outBase = sc.P2
		} else if sc.P2 != outBase+len(outCols) {
			return 0, 0, nil, false
		}
		outCols = append(outCols, c.P2)
		at += 2
	}
	if len(outCols) == 0 || at+5 != len(in)-1 {
		return 0, 0, nil, false
	}
	after := at + 3
	if in[at].Op != OpResultRow || in[at].P1 != outBase || in[at].P2 != len(outCols) ||
		in[at+1].Op != OpGoto || in[at+1].P2 != after ||
		in[at+2].Op != OpNext || in[at+2].P1 != cur || in[at+2].P2 != top ||
		in[at+3].Op != OpSubtract || in[at+4].Op != OpSorterNext || in[at+4].P1 != sorterNum ||
		in[at+5].Op != OpHalt || in[top-1].P2 != after || in[top+1].P2 != at+2 {
		return 0, 0, nil, false
	}
	return offset, outBase, outCols, true
}

func segSorterDrain(in []Instruction, closeAt, sorterNum, bound int) (offset, outBase, nOut int, ok bool) {
	at := closeAt
	if at >= len(in) || in[at].Op != OpClose {
		return 0, 0, 0, false
	}
	at++
	// "Integer limit; Integer 1", or with an OFFSET "Integer offset; Integer
	// limit; Integer 1", whose drain then skips the offset's rows first:
	// "If offset -> skip; Goto rows; skip: Subtract; Goto next".
	if at+2 >= len(in) || in[at].Op != OpInteger || in[at+1].Op != OpInteger {
		return 0, 0, 0, false
	}
	if in[at+2].Op == OpInteger {
		offset = int(in[at].P1)
		if offset < 0 || offset+int(in[at+1].P1) != bound {
			return 0, 0, 0, false
		}
		at++
	}
	at += 2
	if at >= len(in) || in[at].Op != OpSorterSort || in[at].P1 != sorterNum {
		return 0, 0, 0, false
	}
	sortAt := at
	if offset > 0 {
		if sortAt+4 >= len(in) || in[sortAt+1].Op != OpIf || in[sortAt+1].P2 != sortAt+3 ||
			in[sortAt+2].Op != OpGoto || in[sortAt+2].P2 != sortAt+5 || in[sortAt+3].Op != OpSubtract || in[sortAt+4].Op != OpGoto {
			return 0, 0, 0, false
		}
		sortAt += 4
	}
	if sortAt+3 >= len(in) || in[sortAt+1].Op != OpIf || in[sortAt+2].Op != OpGoto ||
		in[sortAt+3].Op != OpSorterData || in[sortAt+3].P1 != sorterNum {
		return 0, 0, 0, false
	}
	recReg := in[sortAt+3].P2
	at = sortAt + 4
	outBase = -1
	for at < len(in) && in[at].Op == OpRecordColumn {
		if in[at].P1 != recReg || in[at].P2 != nOut {
			return 0, 0, 0, false
		}
		if outBase < 0 {
			outBase = in[at].P3
		} else if in[at].P3 != outBase+nOut {
			return 0, 0, 0, false
		}
		nOut++
		at++
	}
	if nOut == 0 || at+3 >= len(in) {
		return 0, 0, 0, false
	}
	if in[at].Op != OpResultRow || in[at].P1 != outBase || in[at].P2 != nOut {
		return 0, 0, 0, false
	}
	if in[at+1].Op != OpSubtract || in[at+2].Op != OpSorterNext || in[at+2].P1 != sorterNum ||
		in[at+3].Op != OpHalt || at+3 != len(in)-1 {
		return 0, 0, 0, false
	}
	return offset, outBase, nOut, true
}
