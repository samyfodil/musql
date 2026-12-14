package engine

import (
	"bytes"
	"errors"
	"math"
	"math/bits"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/samyfodil/musql/internal/jit"
)

// Running a compiled loop body over the columnar blocks.
//
// One mapped kernel per lowered program, cached for the process like the fixed
// ones: a program is a few hundred bytes and the same statement recompiles to
// the identical IR every time.

var segProgCache sync.Map // segProgKey -> *jit.Code

// segProgKey is a lowered body and whether it was emitted fused
// (WithoutFusion): the same body emits differently either way.
type segProgKey struct {
	low   *segLowered
	fused bool
}

// segProgKernel returns the machine code for this lowered body, emitting it on
// first use. nil when the platform or the program declines.
func segProgKernel(low *segLowered) *jit.Code {
	key := segProgKey{low, jit.Fusing()}
	if c, ok := segProgCache.Load(key); ok {
		if c == nil {
			return nil
		}
		return c.(*jit.Code)
	}
	code, err := jit.EmitProgramFlagged(low.insns, len(low.cols), low.fusable)
	if err != nil {
		segProgCache.Store(key, (*jit.Code)(nil))
		return nil
	}
	k, err := jit.Map(code)
	if err != nil {
		segProgCache.Store(key, (*jit.Code)(nil))
		return nil
	}
	actual, _ := segProgCache.LoadOrStore(key, k)
	if got := actual.(*jit.Code); got != k {
		k.Close()
		return got
	}
	return k
}

// segVecCache holds each program's vector loop (jit.EmitProgramVec), nil
// for one it has none of.
var segVecCache sync.Map // *segLowered -> *jit.Code

// segProgVecKernel is low's vector loop, mapped on first use; nil where the
// machine or the program has none, or with fusion off, whose emission is the
// reference the fused one is held to.
func segProgVecKernel(low *segLowered) *jit.Code {
	if !jit.HasVector() || !jit.Fusing() {
		return nil
	}
	if c, ok := segVecCache.Load(low); ok {
		return c.(*jit.Code)
	}
	var k *jit.Code
	if code, err := jit.EmitProgramVec(low.insns, len(low.cols)); err == nil {
		if k, err = jit.Map(code); err != nil {
			k = nil
		}
	}
	actual, loaded := segVecCache.LoadOrStore(low, k)
	if loaded && k != nil {
		k.Close()
	}
	return actual.(*jit.Code)
}

// segRunProgramAll answers every aggregate the statement computes from the
// segments, or reports false to decline -- in which case the loop the
// recogniser left in the program runs.
//
// One pass computes them all where it can (segProgPlan.one): integer counts,
// sums and extremes, each accumulating in registers of its own. Otherwise each
// aggregate is its own pass over the same blocks.
func (m *vdbe) segRunProgramAll(p *ReadOnlyPager, tbl *resolvedTable, plan *segProgPlan) ([]Value, bool, error) {
	rootPage, ipkCol := tbl.root, tbl.ipkIndex
	if plan == nil || plan.src == nil {
		return nil, false, nil
	}
	kinds, ok := m.segKindsOf(p, tbl, plan.src)
	if !ok {
		return nil, false, nil
	}
	lows, one := plan.forKinds(kinds)
	if len(lows) == 0 {
		return nil, false, nil
	}
	for i, low := range lows {
		if low != nil && (lowReadsVirtual(tbl.cols, low) || lowReadsVirtual(tbl.cols, low.textVar)) {
			return nil, false, nil
		}
		if c := low.textAccSlot(); c >= 0 && (i >= len(plan.src.aggs) || !segArgBinary(plan.src.aggs[i].expr, tbl.cols, low.cols[c])) {
			return nil, false, nil
		}
	}
	out := make([]Value, len(lows))
	if one != nil {
		// The one pass latches only a sum() whose every other aggregate
		// raises no error (sumSlot): the overflow is the statement's.
		served, err := m.segRun(p, tbl, rootPage, one, ipkCol, plan.order, out)
		if err != nil {
			segOnePassLatched.Add(1)
			return nil, false, err
		}
		if served {
			segOnePassRuns.Add(1)
			segProgAnswers.Add(1)
			return out, true, nil
		}
	}
	// A sum's overflow is the statement's error only once every other
	// aggregate is answered: one the loop would have to run might raise its
	// own error at an earlier row.
	var latched error
	for i, low := range lows {
		served, err := m.segRun(p, tbl, rootPage, low, ipkCol, plan.order, out[i:i+1])
		if err != nil {
			latched = err
			continue
		}
		if !served {
			return nil, false, nil
		}
	}
	if latched == nil {
		segProgAnswers.Add(1)
	}
	return out, latched == nil, latched
}

// segKindsOf is which of the columns src loads hold REALs in every segment of
// the table now, which of its parameters are bound to REALs, and, for a
// min(), max() or count(), which hold TEXT in every segment: nil when none do. A
// column that is REAL in some segments and INTEGER in others declines,
// since one program reads it one way.
func (m *vdbe) segKindsOf(p *ReadOnlyPager, tbl *resolvedTable, src *segProgSource) (*segKinds, bool) {
	var kinds *segKinds
	newKinds := func() {
		if kinds == nil {
			kinds = &segKinds{realCol: map[int]bool{}, realParam: map[int]bool{}, textCol: map[int]bool{}, nullCol: map[int]bool{}, keyCol: map[int]bool{}}
		}
	}
	// A min() or max() reads TEXT cells natively only by memcmp, which is the
	// BINARY collation's order over UTF-8 alone. A count() reads none: a clean
	// TEXT column has a value in every row.
	texts := m.encoding() == UTF8 && slices.ContainsFunc(src.aggs, func(a *aggItem) bool {
		return a.kind == aggMin || a.kind == aggMax || a.kind == aggCount && !a.distinct
	})
	if p != nil && p.segs != nil {
		segs := p.segs.byRoot[tbl.root]
		for _, c := range src.cols {
			if c == tbl.ipkIndex && c >= 0 {
				continue
			}
			if src.countOnly[c] && segCountsByNull(segs, c, m.encoding() == UTF8) {
				newKinds()
				kinds.nullCol[c] = true
				continue
			}
			isReal, isInt, isText, missing := false, false, false, false
			for _, s := range segs {
				if c >= len(s.cols) {
					missing = true
					continue
				}
				switch s.cols[c].phys {
				case PhysFloat64:
					isReal = true
				case PhysInt64:
					isInt = true
				case PhysText:
					isText = true
				}
			}
			if isReal && isInt {
				return nil, false
			}
			if isReal {
				newKinds()
				kinds.realCol[c] = true
			}
			if texts && isText && !isReal && !isInt && !missing {
				newKinds()
				kinds.textCol[c] = true
			}
		}
	}
	if m.encoding() == UTF8 && p != nil && p.segs != nil {
		segs := p.segs.byRoot[tbl.root]
		for _, c := range src.keyCols {
			clean := len(segs) > 0
			for _, s := range segs {
				clean = clean && c < len(s.cols) && s.cols[c].phys == PhysText && s.cols[c].nullOff == 0 && !s.hasException(c)
			}
			if clean {
				newKinds()
				kinds.keyCol[c] = true
			}
		}
	}
	for _, idx := range src.params {
		if idx >= 1 && idx <= len(m.params) && m.params[idx-1].Typ == Float {
			if f := m.params[idx-1].F; f != f {
				return nil, false // a NaN, which a REAL register holds as NULL
			}
			newKinds()
			kinds.realParam[idx] = true
		}
	}
	return kinds, true
}

// segCountsByNull reports whether a count() of column c reads its NULL
// indicator: every segment stores the column, a short row's missing cell
// (its DEFAULT) is not among its NULLs, and its blocks are not all INTEGERs,
// or all TEXT a program reads, with no NULL -- those count their rows.
func segCountsByNull(segs []*segment, c int, utf8 bool) bool {
	ints, texts := true, utf8
	for _, s := range segs {
		if c >= len(s.cols) {
			return false
		}
		col := s.cols[c]
		if col.nullOff != 0 && !s.fullWidth {
			return false
		}
		clean := col.nullOff == 0 && !s.hasException(c)
		ints = ints && clean && col.phys == PhysInt64
		texts = texts && clean && col.phys == PhysText
	}
	return !ints && !texts
}

// lowReadsVirtual reports whether low reads a VIRTUAL generated column. Its
// stored cell is not its value: a row written before the column was added has
// none, and a rewrite keeps none. Only the VDBE computes it.
func lowReadsVirtual(cols []columnInfo, low *segLowered) bool {
	return low != nil && readsVirtual(cols, low.cols)
}

// readsVirtual reports whether any of read is a VIRTUAL generated column.
func readsVirtual(cols []columnInfo, read []int) bool {
	for _, c := range read {
		if c >= 0 && c < len(cols) && cols[c].IsGenerated() && !cols[c].GeneratedStored {
			return true
		}
	}
	return false
}

// segProgRegs is low's register file with the statement's bound parameters
// in place, or false when one is not a value the program can hold.
func (m *vdbe) segProgRegs(low *segLowered) ([]int64, bool) {
	nRegs := low.nRegs
	if low.textVar != nil {
		nRegs = max(nRegs, low.textVar.nRegs)
	}
	regs := make([]int64, nRegs+2)
	// Bound parameters go into the registers the body reads them from. A
	// non-integer bound declines: every value in a compiled program is an
	// int64, and coercing here is exactly where SQLite's cross-class ordering
	// would be got wrong.
	for i, reg := range low.consts {
		idx := low.cvIndex[i]
		if idx < 1 || idx > len(m.params) || reg >= len(regs) {
			return nil, false
		}
		v := m.params[idx-1]
		if low.real[reg] {
			if v.Typ != Float {
				return nil, false
			}
			regs[reg] = int64(math.Float64bits(v.F))
			continue
		}
		if v.Typ != Int {
			return nil, false
		}
		regs[reg] = v.I
	}
	// An INTEGER a REAL comparison reads as a double must be one exactly.
	for _, idx := range low.exactParams {
		if idx < 1 || idx > len(m.params) {
			return nil, false
		}
		if v := m.params[idx-1]; v.Typ != Int || v.I > 1<<53 || v.I < -(1<<53) {
			return nil, false
		}
	}
	// A TEXT bound a key compares exactly (segTextKeyMax).
	for _, b := range low.textBounds {
		if b.param < 1 || b.param > len(m.params) || b.reg >= len(regs) {
			return nil, false
		}
		v := m.params[b.param-1]
		if v.Typ != Text || len(v.S) > segTextKeyMax {
			return nil, false
		}
		regs[b.reg] = segTextKey(v.S)
	}
	return regs, low.seedSorted(regs, m.params)
}

// segRun answers low's aggregate into out[0], or each of a program's that
// computes several into out, over the table's segments. Its error is the
// "integer overflow" C's sum() raises, latched in row order.
func (m *vdbe) segRun(p *ReadOnlyPager, tbl *resolvedTable, rootPage uint32, low *segLowered, ipkCol int, order *autoIndexKey, out []Value) (bool, error) {
	if p == nil || p.segs == nil || low == nil {
		return false, nil
	}
	segs, ok := p.segs.byRoot[rootPage]
	if !ok {
		return false, nil
	}
	// A row-major delta beside the segments makes a raw block read wrong
	// (segCleanFor). It is merged instead (segDeltaSplit): the kernel runs over
	// the runs of segment rows the delta does not name, and once more over the
	// delta's own live rows laid out as blocks. Every aggregate here is an
	// integer one, so the split cannot move an answer -- but for where a sum
	// overflows, which is row order's (carriesSums).
	seeded := low.carriesSums()
	if (seeded || !tbl.withoutRowid && (low.fAcc || low.distinctReal())) && !segsInRowidOrder(segs) {
		return false, nil
	}
	var split *segDeltaSplit
	pick := m.segPick
	if pick != nil && pick.o != nil {
		// The rows a seek lists stand for the table, run as a delta's are.
		if split, ok = pick.blocksFor(low, ipkCol); !ok {
			return false, nil
		}
		segs = nil
	} else if !p.segCleanFor(rootPage) {
		// A REAL sum is rounded in row order, which the split does not keep:
		// it runs the delta's rows after every segment's.
		if low.fAcc || low.distinctReal() {
			return false, nil
		}
		if split, ok = p.segs.deltaSplitFor(rootPage, segs, low, ipkCol); !ok {
			return false, nil
		}
		// The delta's rows run after every segment's, which is their row
		// order only when each comes after every segment row.
		if seeded && split.n > 0 && split.first <= segsLastRowid(segs) {
			return false, nil
		}
	}
	kern := segProgKernel(low)
	if kern == nil {
		return false, nil
	}
	regs, ok := m.segProgRegs(low)
	if !ok {
		return false, nil
	}
	// C reads a WITHOUT ROWID table in PRIMARY KEY order, and a table it
	// scans by an index in the index's (order): the order a sum overflows
	// and rounds in. The segments hold the rows as written. They run as they
	// lie where that is C's order, or where no order changes a sum
	// (sumsBounded), and gathered into C's order otherwise (keyOrd).
	var keyOrd *segPKOrder
	if (order != nil || tbl.withoutRowid) && (seeded || low.fAcc || low.distinctReal()) {
		if low.sumsBounded(segs, split, regs) {
			segOrderFreeRuns.Add(1)
		} else if pick != nil && pick.o != nil && order == nil {
			// The seek's rows are laid out in the key's order already.
		} else if split != nil || pick != nil {
			return false, nil
		} else if o, ok := p.segKeyOrder(tbl, order, segs, low); !ok {
			return false, nil
		} else if o != nil && !o.sorted {
			keyOrd = o
		}
	}
	low.seedExtremes(regs)

	// Each segment runs on its own copy of the register file (on its own
	// goroutine under WithWorkers); the results are then combined in segment
	// order, exactly as a single pass combines them.
	type segResult = segRunResult
	nSlots := len(segs)
	if split != nil {
		nSlots++ // the delta's own rows, after every segment
	}
	results := make([]segResult, nSlots)
	// A DISTINCT aggregate's values go into one set when the runs take turns,
	// and into a set per run, joined at the end, when they run at once. REALs
	// are taken in row order, the runs taking turns.
	if low.distinctReal() {
		rd := &segRealDistinct{}
		for i := range results {
			results[i].real = rd
		}
	} else if low.distinct {
		var shared *int64Set
		if segWorkers <= 1 || len(low.blocks) > 0 {
			shared = &int64Set{}
		}
		for i := range results {
			results[i].set = shared
			if shared == nil {
				results[i].set = &int64Set{}
			}
		}
	}
	// A REAL accumulator is carried from each run to the next, in row order.
	var facc [2]float64
	switch low.agg {
	case aggMin:
		facc[0] = math.Inf(1)
	case aggMax:
		facc[0] = math.Inf(-1)
	}
	// Service blocks share one window across the statement, in row order, as
	// the interpreter shares its registers: their segments run one at a time.
	var svc *segSvcRunner
	each := segEach
	if len(low.blocks) > 0 || low.fAcc || low.distinctReal() || seeded {
		if len(low.blocks) > 0 {
			svc = newSegSvcRunner(m, tbl)
		}
		each = func(n int, work func(int) bool) bool {
			for i := range n {
				if !work(i) {
					return false
				}
			}
			return true
		}
	}
	// A carried sum's runs fold into one result, each starting from its
	// total; latched is set when one stops at C's overflow.
	latched := false
	var restKern *jit.Code // while a latch waits on the rows after it (sumLatched)
	// approx is set once an avg()'s or total()'s sum has gone on in floating
	// point (sumApprox): facc holds it, arows the rows it counted.
	approx, arows := false, int64(0)
	var gathered [][][]int64 // each segment's blocks, for keyOrd
	ok = each(nSlots, func(si int) bool {
		res := &results[si]
		if seeded || keyOrd != nil {
			res = &results[0]
		}
		if si == len(segs) {
			if approx {
				n, okA := low.approxRun(regs, split.blocks, nil, 0, split.n, &facc)
				arows += n
				return okA
			}
			if restKern != nil {
				latched = !segRunFlags(restKern, regs, split.blocks, 0, split.n)
				return latched
			}
			ok, latchedHere := split.runDelta(kern, low, regs, res, seeded)
			latched = latchedHere
			return ok && !latched
		}
		s := segs[si]
		// The text variant over a segment whose text columns are clean TEXT;
		// the service-only body otherwise, whose own TEXT slots (a min() or
		// max() argument) must be clean too.
		low, kern := low, kern
		var heaps [jit.MaxProgCols][]byte
		viaText := false
		if tv := low.textVar; tv != nil && restKern == nil && (!tv.textLike || tv.textFold == !m.likeCaseSensitive()) {
			if tk := segProgKernel(tv); tk != nil {
				clean := true
				for i, isText := range tv.textCol {
					if !isText {
						continue
					}
					_, heap, okT := segVecColumn(s, tv.cols[i])
					if !okT {
						clean = false
						break
					}
					heaps[i] = heap
				}
				if clean {
					low, kern, viaText = tv, tk, true
				}
			}
		}
		if !viaText {
			heaps = [jit.MaxProgCols][]byte{}
			for i, isText := range low.textCol {
				if !isText {
					continue
				}
				_, heap, okT := segVecColumn(s, low.cols[i])
				if !okT {
					return false
				}
				heaps[i] = heap
			}
		}
		blocks := make([][]int64, len(low.cols))
		isRowid := make([]bool, len(low.cols))
		for i, c := range low.cols {
			if i < len(low.realCol) && low.realCol[i] {
				f, okF := s.realNullNaN(c)
				if !okF || len(f) < s.nRows {
					return false
				}
				blocks[i] = unsafe.Slice((*int64)(unsafe.Pointer(unsafe.SliceData(f))), len(f))
				continue
			}
			if i < len(low.keyCol) && low.keyCol[i] {
				k, okK := s.textKeys(c)
				if !okK {
					return false
				}
				blocks[i] = k
				continue
			}
			if i < len(low.textCol) && low.textCol[i] {
				// A text slot holds the column's cells; its heap goes in
				// ProgArgs.Heap.
				cells, _, _ := segVecColumn(s, c)
				blocks[i] = unsafe.Slice((*int64)(unsafe.Pointer(unsafe.SliceData(cells))), len(cells))
				continue
			}
			b, r, okCol := segProgColumns(s, low.cols[i:i+1], low.nullCol[i:i+1], ipkCol)
			if !okCol {
				return false
			}
			blocks[i], isRowid[i] = b[0], r[0]
		}
		// A rowid-alias column has no block of its own -- the values live in
		// the segment's rowid block -- and the program reads a flat int64
		// array, so one is materialized here. It is the only allocation on
		// this path and only for a query that names the INTEGER PRIMARY KEY.
		for i := range blocks {
			if !isRowid[i] {
				continue
			}
			buf := make([]int64, s.nRows)
			for r := 0; r < s.nRows; r++ {
				buf[r] = int64(s.Rowid(r))
			}
			blocks[i] = buf
		}
		if s.nRows == 0 {
			res.empty = res.empty || !seeded
			return true
		}
		nRows := s.nRows
		if keyOrd != nil {
			for _, b := range blocks {
				if len(b) < s.nRows {
					return false
				}
			}
			gathered = append(gathered, blocks)
			if len(gathered) < len(keyOrd.segs) {
				return true
			}
			blocks, nRows = keyOrd.gather(gathered), keyOrd.n
			defer segGatherRelease(blocks)
			segKeyOrderRuns.Add(1)
		}
		var skip []int // positions of the rows the delta names, ascending
		if split != nil {
			skip = split.skipIn(s)
		}
		// min()/max() of a whole column, with no predicate: the zone map
		// already holds the segment's extreme, so no row is read -- unless the
		// delta replaced a row, whose value the zone map may still hold.
		if len(skip) == 0 && !low.distinct && low.multi == nil {
			if extreme, ok := segZoneExtreme(s, low); ok {
				res.out, res.rows = extreme, int64(s.nRows)
				return true
			}
		}
		for _, b := range blocks {
			if len(b) < nRows {
				return false
			}
		}
		// The segment's rows in runs between the skipped ones, each its own
		// kernel call on its own copy of the registers, combined as segments
		// are (segCombine).
		start := 0
		for k := 0; k <= len(skip); k++ {
			end := nRows
			if k < len(skip) {
				end = skip[k]
			}
			if restKern != nil {
				if segRunFlags(restKern, regs, blocks, start, end) {
					latched = false
					return false
				}
				start = end + 1
				continue
			}
			if approx {
				n, okA := low.approxRun(regs, blocks, &heaps, start, end, &facc)
				if !okA {
					return false
				}
				arows += n
				start = end + 1
				continue
			}
			// Whole groups of four rows through the vector loop, where it
			// takes the program; the rows it cannot vouch for, and the rest,
			// through the scalar one.
			if vk := segProgVecKernel(low); vk != nil && end-start >= 4 {
				m := (end - start) &^ 3
				local := slices.Clone(regs)
				var out, ovf int64
				if seeded {
					out = low.seedRun(res, local)
				}
				args := &jit.ProgArgs{N: int64(m), Regs: &local[0], Out: &out, Overflow: &ovf}
				for i, b := range blocks {
					args.Col[i] = &b[start]
				}
				vk.Call2(args)
				if ovf == 0 {
					if !low.takeRun(res, out, false, local, int64(m), seeded) {
						return false
					}
					start += m
				}
			}
			if end > start {
				local := slices.Clone(regs)
				var out, ovf int64
				if seeded {
					out = low.seedRun(res, local)
				}
				seed := low.runSeed(out, local)
				args := &jit.ProgArgs{N: int64(end - start), Regs: &local[0], Out: &out, Overflow: &ovf}
				// Only a program with a REAL accumulator carries one, and its
				// segments run one at a time.
				if low.fAcc {
					args.FAcc = facc
				}
				for i, b := range blocks {
					args.Col[i] = &b[start]
					if h := heaps[i]; len(h) > 0 {
						args.Heap[i], args.HeapLen[i] = &h[0], int64(len(h))
					}
				}
				var vals []int64
				if low.distinct {
					vals = make([]int64, end-start)
					args.Sel = &vals[0]
				}
				if !segCallKernel(kern, args, svc, low.blocks, s, local) {
					return false
				}
				if low.fAcc {
					facc = args.FAcc
				}
				if low.distinct {
					res.ovf = res.ovf || ovf != 0
					res.addDistinct(vals[:out])
					start = end + 1
					continue
				}
				if c := low.textAccSlot(); c >= 0 {
					if !res.takeText(low.agg, out, local[low.rowsReg], heaps[c]) {
						return false
					}
					start = end + 1
					continue
				}
				if seeded && ovf != 0 && low.approxes() {
					fa, n, okA := low.sumApprox(kern, args, regs, seed)
					if !okA {
						return false
					}
					approx, facc, arows = true, fa, res.rows+n
					start = end + 1
					continue
				}
				if !low.takeRun(res, out, ovf != 0, local, int64(end-start), seeded) {
					return false
				}
				if seeded && ovf != 0 {
					var rest *segLowered
					if latched, rest = low.sumLatched(kern, args, regs, seed); !latched || rest == nil {
						return false
					}
					restKern = segProgKernel(rest)
				}
			}
			start = end + 1
		}
		if len(skip) == nRows {
			res.empty = res.empty || !seeded
		}
		return true
	})
	if latched {
		return false, errSumOverflow
	}
	if !ok {
		return false, nil
	}
	if approx {
		out[0] = segFloatAnswer(low.agg, arows, facc)
		return true, nil
	}
	return segAnswers(low, results, facc, out), nil
}

// segAnswers folds the runs' results into out: low's aggregate, or each of
// the aggregates a program computing several does.
func segAnswers(low *segLowered, results []segRunResult, facc [2]float64, out []Value) bool {
	if low.multi == nil {
		v, ok := segProgAnswer(low, results, facc)
		out[0] = v
		return ok
	}
	per := make([]segRunResult, len(results))
	for j, sl := range low.multi {
		for i, res := range results {
			per[i] = segRunResult{empty: true}
			if !res.empty && res.multi != nil {
				per[i] = res.multi[j]
			}
		}
		v, ok := segProgAnswer(&segLowered{agg: sl.agg}, per, facc)
		if !ok {
			return false
		}
		out[j] = v
	}
	return true
}

// takeRun folds one kernel run's answer, over n rows, into res: its
// accumulator and row count, or each aggregate's, out of the registers, for a
// program that computes several.
func (l *segLowered) takeRun(res *segRunResult, out int64, ovf bool, local []int64, n int64, seeded bool) bool {
	if l.multi == nil {
		part := segRunResult{out: out, ovf: ovf}
		if l.agg != aggCountStar && l.agg != aggCount {
			part.rows = local[l.rowsReg]
		}
		return segCombine(l.agg, res, part, seeded)
	}
	if res.multi == nil {
		res.multi = make([]segRunResult, len(l.multi))
	}
	for j, sl := range l.multi {
		part := segRunResult{out: n, rows: n, ovf: ovf}
		if sl.acc >= 0 {
			part.out = local[sl.acc]
		}
		if sl.rows >= 0 {
			part.rows = local[sl.rows]
		}
		if !segCombine(sl.agg, &res.multi[j], part, seeded) {
			return false
		}
	}
	return true
}

// seedExtremes starts each extreme a program computing several holds from
// the value that never wins, as POpAccMin and POpAccMax start the
// accumulator.
func (l *segLowered) seedExtremes(regs []int64) {
	for _, sl := range l.multi {
		switch sl.agg {
		case aggMin:
			regs[sl.acc] = math.MaxInt64
		case aggMax:
			regs[sl.acc] = math.MinInt64
		}
	}
}

// seedRun starts a run from res's sums, carried in row order: the returned
// Out for low's own, each summing slot's register for a program computing
// several.
func (l *segLowered) seedRun(res *segRunResult, local []int64) int64 {
	if l.multi == nil {
		return res.out
	}
	if res.multi != nil {
		for j, sl := range l.multi {
			if aggSums(sl.agg) && sl.acc >= 0 {
				local[sl.acc] = res.multi[j].out
			}
		}
	}
	return 0
}

// aggSums reports whether agg adds its values, which C does as sum() does
// (sumStep), latching "integer overflow" at the first running sum past
// int64.
func aggSums(agg aggKind) bool {
	return agg == aggSum || agg == aggAvg || agg == aggTotal
}

// carriesSums reports whether low adds integers, and so runs its rows in row
// order, each run starting from the last's sums (POpAccSum starts from Out):
// whether a running sum leaves int64 depends on the order, and C's is row
// order.
func (l *segLowered) carriesSums() bool {
	if l.distinct {
		return false
	}
	if l.multi == nil {
		return aggSums(l.agg)
	}
	return slices.ContainsFunc(l.multi, func(sl segAccSlot) bool { return aggSums(sl.agg) })
}

// sumSlot is the slot of the one sum() a program computing several carries,
// when every other slot is a count, a min() or a max(): steps that raise no
// error in C and leave the sum as it is. -1 for any other program.
func (l *segLowered) sumSlot() int {
	at := -1
	for j, sl := range l.multi {
		switch sl.agg {
		case aggSum:
			if at >= 0 || sl.acc < 0 {
				return -1
			}
			at = j
		case aggCountStar, aggCount, aggMin, aggMax:
		default:
			return -1
		}
	}
	return at
}

// runSeed is the sum a carried run starts from: out, or the sum() slot's
// register a program computing several seeds (seedRun).
func (l *segLowered) runSeed(out int64, local []int64) int64 {
	if j := l.sumSlot(); l.multi != nil && j >= 0 {
		return local[l.multi[j].acc]
	}
	return out
}

// sumLatched reports whether args, a carried run of low from a sum of seed
// that raised the overflow flag, stopped where C's sum() latches "integer
// overflow": low is one sum() whose other steps raise no error in C, alone or
// beside counts, min()s and max()s (sumSlot), and the flag is its add's. Only the add reads the running sum, so the flagged row
// run alone from a sum of zero repeats every other step exactly, and flags
// again only when one of those did.
//
// sumStep drops the latch at a later REAL value, which here is a later step
// raising the flag. A body of loads, compares and branches raises none, and
// rest is nil. Otherwise rest is low with its add made a count: the run's
// later rows raised nothing through it, and the statement's rows after the
// run must not either.
func (l *segLowered) sumLatched(kern *jit.Code, args *jit.ProgArgs, regs []int64, seed int64) (latched bool, rest *segLowered) {
	if l.distinct || l.fAcc || len(l.blocks) > 0 || l.multi == nil && l.agg != aggSum || l.multi != nil && l.sumSlot() < 0 {
		return false, nil
	}
	acc := -1 // the register the sum is carried in, -1 for Out
	if l.multi != nil {
		acc = l.multi[l.sumSlot()].acc
	}
	steps := true
	for _, in := range l.insns {
		switch in.Op {
		case jit.POpLoadCol, jit.POpLoadReg, jit.POpCmp, jit.POpAnd, jit.POpOr, jit.POpNot,
			jit.POpSkipIfZero, jit.POpSetConst, jit.POpJump, jit.POpJumpIfZero, jit.POpJumpIfNotZero,
			jit.POpCmpSkip, jit.POpCmpJump, jit.POpAccSum, jit.POpAccCount, jit.POpRAccSum, jit.POpRAccCount, jit.POpRAccMin, jit.POpRAccMax:
		case jit.POpAdd, jit.POpSub, jit.POpMul, jit.POpRem, jit.POpRemK, jit.POpShl, jit.POpShr:
			steps = false
		default:
			return false, nil
		}
	}
	if steps {
		return true, nil
	}
	rest = l.latchRest()
	restKern := segProgKernel(rest)
	if restKern == nil {
		return false, nil
	}
	// run runs kern over rows from..to from sum, from the registers in local.
	run := func(kern *jit.Code, from, to, sum int64, local []int64) bool {
		var ovf int64
		if acc >= 0 {
			local[acc] = sum
		}
		a := *args
		a.N, a.Regs, a.Out, a.Overflow, a.PC = to-from, &local[0], &sum, &ovf, 0
		for i, c := range a.Col {
			if c != nil {
				a.Col[i] = (*int64)(unsafe.Add(unsafe.Pointer(c), from*8))
			}
		}
		kern.Call2(&a)
		return ovf != 0 || a.PC != 0
	}
	// The flagged row: the first k whose rows 0..k flag.
	k := int64(sort.Search(int(args.N), func(i int) bool { return run(kern, 0, int64(i)+1, seed, slices.Clone(regs)) }))
	if k >= args.N {
		return false, nil
	}
	local := slices.Clone(regs)
	if run(kern, 0, k, seed, local) || run(kern, k, k+1, 0, local) || run(restKern, k+1, args.N, 0, local) {
		return false, nil
	}
	return true, rest
}

// approxes reports whether low is one avg() or total() a run can carry into
// floating point where its integer sum leaves int64 (sumApprox).
func (l *segLowered) approxes() bool {
	return !l.distinct && !l.fAcc && len(l.blocks) == 0 && l.multi == nil && (l.agg == aggAvg || l.agg == aggTotal)
}

// segRunRows runs kern over rows from..to of args's columns from sum, the
// registers in local and, when facc is set, its float sum, which it leaves
// there; it answers the sum and whether the run flagged.
func segRunRows(kern *jit.Code, args *jit.ProgArgs, from, to, sum int64, local []int64, facc *[2]float64) (int64, bool) {
	var ovf int64
	a := *args
	a.N, a.Regs, a.Out, a.Overflow, a.PC = to-from, &local[0], &sum, &ovf, 0
	if facc != nil {
		a.FAcc = *facc
	}
	for i, c := range a.Col {
		if c != nil {
			a.Col[i] = (*int64)(unsafe.Add(unsafe.Pointer(c), from*8))
		}
	}
	kern.Call2(&a)
	if facc != nil {
		*facc = a.FAcc
	}
	return sum, ovf != 0 || a.PC != 0
}

// sumApprox carries args, a run of low (approxes) from a sum of seed that
// raised the overflow flag, on as C's sumStep does at the add that leaves
// int64: the sum so far into floating point (kahanBabuskaNeumaierInit), that
// row's value added by kahanBabuskaNeumaierStepInt64, and every row after it
// by approxRest. It answers the float sum and the rows the run counted; false
// when the flag was not the add's, or the rest of the run flags.
func (l *segLowered) sumApprox(kern *jit.Code, args *jit.ProgArgs, regs []int64, seed int64) (facc [2]float64, rows int64, ok bool) {
	restKern := segProgKernel(l.approxRest())
	if restKern == nil {
		return facc, 0, false
	}
	// The flagged row: the first k whose rows 0..k flag.
	k := int64(sort.Search(int(args.N), func(i int) bool {
		_, f := segRunRows(kern, args, 0, int64(i)+1, seed, slices.Clone(regs), nil)
		return f
	}))
	if k >= args.N {
		return facc, 0, false
	}
	local := slices.Clone(regs)
	sum, f := segRunRows(kern, args, 0, k, seed, local, nil)
	if f {
		return facc, 0, false
	}
	// Alone, from zero, the row flags only through a step other than the add:
	// its sum is then the value the add took.
	v, f := segRunRows(kern, args, k, k+1, 0, local, nil)
	if f {
		return facc, 0, false
	}
	if x := sum + v; (v > 0) == (x > sum) {
		return facc, 0, false
	}
	var it aggItem
	it.kbnInit(sum)
	it.kbnStepInt64(v)
	facc = [2]float64{it.rSum, it.rErr}
	if _, f := segRunRows(restKern, args, k+1, args.N, 0, local, &facc); f {
		return facc, 0, false
	}
	segSumApprox.Add(1)
	return facc, local[l.rowsReg], true
}

// segApproxRest holds each avg()'s and total()'s program with its add made a
// float one (sumApprox).
var segApproxRest sync.Map // *segLowered -> *segLowered

// approxRest is low with each POpAccSum made a POpFAccSumInt: the program the
// rows after an avg()'s or total()'s integer sum left int64 run as.
func (l *segLowered) approxRest() *segLowered {
	if r, ok := segApproxRest.Load(l); ok {
		return r.(*segLowered)
	}
	r := *l
	r.insns = slices.Clone(l.insns)
	for i, in := range r.insns {
		if in.Op == jit.POpAccSum {
			r.insns[i] = jit.ProgInsn{Op: jit.POpFAccSumInt, A: in.A, B: in.B}
		}
	}
	actual, _ := segApproxRest.LoadOrStore(l, &r)
	return actual.(*segLowered)
}

// approxRun runs low's approxRest over rows from..to of blocks, adding to
// facc; it answers the rows counted, and false when the run flags.
func (l *segLowered) approxRun(regs []int64, blocks [][]int64, heaps *[jit.MaxProgCols][]byte, from, to int, facc *[2]float64) (int64, bool) {
	if to <= from {
		return 0, true
	}
	kern := segProgKernel(l.approxRest())
	if kern == nil || !l.approxes() {
		return 0, false
	}
	local := slices.Clone(regs)
	args := &jit.ProgArgs{}
	for i, b := range blocks {
		args.Col[i] = &b[0]
		if heaps != nil {
			if h := heaps[i]; len(h) > 0 {
				args.Heap[i], args.HeapLen[i] = &h[0], int64(len(h))
			}
		}
	}
	if _, f := segRunRows(kern, args, int64(from), int64(to), 0, local, facc); f {
		return 0, false
	}
	return local[l.rowsReg], true
}

// segLatchRest holds each sum's program with its add made a count
// (sumLatched).
var segLatchRest sync.Map // *segLowered -> *segLowered

func (l *segLowered) latchRest() *segLowered {
	if r, ok := segLatchRest.Load(l); ok {
		return r.(*segLowered)
	}
	r := *l
	r.insns = slices.Clone(l.insns)
	for i := range r.insns {
		switch r.insns[i].Op {
		case jit.POpAccSum:
			r.insns[i] = jit.ProgInsn{Op: jit.POpAccCount}
		case jit.POpRAccSum:
			r.insns[i] = jit.ProgInsn{Op: jit.POpRAccCount, A: r.insns[i].A}
		}
	}
	actual, _ := segLatchRest.LoadOrStore(l, &r)
	return actual.(*segLowered)
}

// segRunFlags reports whether kern raises the flag over rows from..to of
// cols, from a copy of regs.
func segRunFlags(kern *jit.Code, regs []int64, cols [][]int64, from, to int) bool {
	if to <= from {
		return false
	}
	local := slices.Clone(regs)
	var out, ovf int64
	args := &jit.ProgArgs{N: int64(to - from), Regs: &local[0], Out: &out, Overflow: &ovf}
	for i, b := range cols {
		args.Col[i] = &b[from]
	}
	kern.Call2(args)
	return ovf != 0 || args.PC != 0
}

// segKeyOrder is segs' rows in the order C reads tbl's: order's, the key of
// the OpAutoIndexOrder ahead of the scan, and a WITHOUT ROWID table's
// PRIMARY KEY within it. nil where that is the order the segments hold them
// in, and false where it is not known, or low cannot be run over rows
// gathered out of the segments: its service blocks read a segment's own rows,
// and a text slot's cells one segment's heap.
func (p *ReadOnlyPager) segKeyOrder(tbl *resolvedTable, order *autoIndexKey, segs []*segment, low *segLowered) (*segPKOrder, bool) {
	key := tbl.pkOrderKey()
	if order == nil || order.scanOrder {
		if key == nil {
			return nil, !tbl.withoutRowid
		}
	} else {
		n := len(order.cols)
		if order.multiOr != nil || order.exprs != nil || len(order.colls) != n || len(order.desc) != n {
			return nil, false
		}
		// The rowid closes a rowid table's key: rows equal on the rest keep
		// the segments' order, which is the rowid's.
		if n > 0 && order.cols[n-1] == xnRowid && !order.desc[n-1] && !tbl.withoutRowid {
			n--
		}
		for _, c := range order.cols[:n] {
			if c < 0 || c >= len(tbl.cols) {
				return nil, false
			}
		}
		pk := key
		if pk == nil && tbl.withoutRowid {
			return nil, false
		}
		key = &autoIndexKey{cols: slices.Clone(order.cols[:n]), colls: slices.Clone(order.colls[:n]), desc: slices.Clone(order.desc[:n])}
		if pk != nil {
			key.cols, key.colls, key.desc = append(key.cols, pk.cols...), append(key.colls, pk.colls...), append(key.desc, pk.desc...)
		}
	}
	if hasGeneratedCols(tbl.cols) {
		return nil, false
	}
	var with []*segment
	for _, s := range segs {
		if s == nil || len(s.cols) != len(tbl.cols) {
			return nil, false
		}
		if s.nRows > 0 {
			with = append(with, s)
		}
	}
	if len(with) == 0 || len(key.cols) == 0 {
		return nil, true
	}
	o := segPKOrderOf(with, key, segColPlansFor(tbl), p.encoding())
	if o == nil {
		return nil, false
	}
	if !o.sorted && (len(low.blocks) > 0 || len(with) > 1 && (low.textVar != nil || slices.Contains(low.textCol, true))) {
		return nil, false
	}
	return o, true
}

// segKeyOrderRuns counts the runs segRun gathered into a key's order, for
// tests.
var segKeyOrderRuns atomic.Int64

// segOrderFreeRuns counts the runs segRun left as the segments hold them
// because no order changes their sums (sumsBounded), for tests.
var segOrderFreeRuns atomic.Int64

// segGatherPool holds the blocks gather filled, for the next to reuse.
var segGatherPool sync.Pool // *[]int64

// gather is the rows' blocks in the key's order: blocks holds each
// segment's, a block per column slot. release hands them back.
func (o *segPKOrder) gather(blocks [][][]int64) [][]int64 {
	out := make([][]int64, len(blocks[0]))
	for c := range out {
		var col []int64
		if b, _ := segGatherPool.Get().(*[]int64); b != nil && cap(*b) >= len(o.ord) {
			col = (*b)[:len(o.ord)]
		} else {
			col = make([]int64, len(o.ord))
		}
		if len(blocks) == 1 {
			from := blocks[0][c]
			for i, e := range o.ord {
				col[i] = from[uint32(e)]
			}
		} else {
			for i, e := range o.ord {
				col[i] = blocks[e>>32][c][uint32(e)]
			}
		}
		out[c] = col
	}
	return out
}

func segGatherRelease(blocks [][]int64) {
	for i := range blocks {
		segGatherPool.Put(&blocks[i])
	}
}

// sumsBounded reports whether no order of the rows changes one of low's
// sums, so that any order adds them to C's answer. An integer sum's argument,
// at the magnitude it can reach by the segments' zone maps, the delta's rows
// and the parameters in regs, times the rows there are, is within int64:
// every running sum, in any order, lies between the sum of the negative
// values and that of the positive ones. A REAL sum's is a whole number, and
// that product within 2^53: every running sum is one a double holds exactly,
// and the compensation C keeps beside it (kahanBabuskaNeumaierStep) stays 0.
func (l *segLowered) sumsBounded(segs []*segment, split *segDeltaSplit, regs []int64) bool {
	const unknown = math.MaxUint64
	if l.distinct {
		return false
	}
	rows := uint64(0)
	for _, s := range segs {
		rows += uint64(s.nRows)
	}
	if split != nil {
		rows += uint64(split.n)
	}
	// colMag is the greatest magnitude in column slot c, of whole numbers.
	colMag := func(c int) uint64 {
		if c < 0 || c >= len(l.cols) || l.nullCol[c] || c < len(l.textCol) && l.textCol[c] {
			return unknown
		}
		if c < len(l.realCol) && l.realCol[c] {
			if split != nil {
				return unknown
			}
			var mag uint64
			for _, s := range segs {
				m, ok := s.realWholeMag(l.cols[c])
				if !ok {
					return unknown
				}
				mag = max(mag, m)
			}
			return mag
		}
		var mag uint64
		for _, s := range segs {
			if s.nRows == 0 {
				continue
			}
			z, ok := s.intZones(l.cols[c])
			if !ok {
				return unknown
			}
			mag = max(mag, segMagnitude(z.min), segMagnitude(z.max))
		}
		if split != nil {
			for _, v := range split.blocks[c][:split.n] {
				mag = max(mag, segMagnitude(v))
			}
		}
		return mag
	}
	// constMag is the magnitude of the constant v in register r.
	constMag := func(r int, v int64) uint64 {
		if l.real[r] {
			return segWholeMag(math.Float64frombits(uint64(v)))
		}
		return segMagnitude(v)
	}
	var buf [32]uint64
	mags := buf[:0] // the greatest magnitude each register can hold
	if len(regs) > len(buf) {
		mags = make([]uint64, 0, len(regs))
	}
	for range regs {
		mags = append(mags, unknown)
	}
	for _, reg := range l.consts {
		if reg < len(mags) {
			mags[reg] = constMag(reg, regs[reg])
		}
	}
	reg := func(r int) uint64 {
		if r < 0 || r >= len(mags) {
			return unknown
		}
		return mags[r]
	}
	set := func(r int, mag uint64) bool {
		if r < 0 || r >= len(mags) {
			return false
		}
		mags[r] = mag
		return true
	}
	// A jump carries its registers to its target, further down, where a
	// register holds the greater of what either way in left there.
	var joins map[int][]uint64
	jump := func(at, to int) bool {
		if to == jit.ProgNextRow {
			return true
		}
		if to <= at {
			return false
		}
		if have := joins[to]; have != nil {
			for r, mag := range mags {
				have[r] = max(have[r], mag)
			}
			return true
		}
		if joins == nil {
			joins = map[int][]uint64{}
		}
		joins[to] = slices.Clone(mags)
		return true
	}
	for i, in := range l.insns {
		for r, mag := range joins[i] {
			mags[r] = max(mags[r], mag)
		}
		ok, arg, limit := true, -1, uint64(math.MaxInt64)
		switch in.Op {
		case jit.POpLoadCol:
			ok = set(in.A, colMag(in.B))
		case jit.POpLoadReg, jit.POpAbs, jit.POpFAbs:
			ok = set(in.A, reg(in.B))
		case jit.POpSetConst:
			ok = set(in.A, constMag(in.A, int64(in.B)))
		case jit.POpCmp, jit.POpAnd, jit.POpOr, jit.POpNot, jit.POpFCmp, jit.POpFIsNull:
			ok = set(in.A, 1)
		case jit.POpRem, jit.POpRemK:
			if in.BCol {
				ok = set(in.A, colMag(in.B))
			} else {
				ok = set(in.A, reg(in.B))
			}
		case jit.POpAdd, jit.POpSub, jit.POpMul, jit.POpFAdd, jit.POpFSub, jit.POpFMul:
			b, c := reg(in.B), reg(in.C)
			if in.BCol {
				b = colMag(in.B)
			}
			if in.CCol {
				c = colMag(in.C)
			} else if in.CImm {
				c = segMagnitude(in.Imm)
			}
			real := in.Op == jit.POpFAdd || in.Op == jit.POpFSub || in.Op == jit.POpFMul
			hi, mag := bits.Mul64(b, c)
			if in.Op != jit.POpMul && in.Op != jit.POpFMul {
				mag, hi = bits.Add64(b, c, 0)
			}
			// A double holds a whole number up to 2^53, and the step
			// between two of them, exactly.
			if hi != 0 || b == unknown || c == unknown || real && (mag > 1<<53 || in.CImm) {
				mag = unknown
			}
			ok = set(in.A, mag)
		case jit.POpI2F, jit.POpF2I:
			mag := reg(in.B)
			if mag > 1<<53 {
				mag = unknown
			}
			ok = set(in.A, mag)
		case jit.POpJump, jit.POpCmpJump, jit.POpJumpIfZero, jit.POpJumpIfNotZero:
			ok = jump(i, in.A)
		case jit.POpSkipIfZero, jit.POpCmpSkip, jit.POpAccCount, jit.POpFAccCount:
		case jit.POpRAccCount, jit.POpRAccMin, jit.POpRAccMax:
			ok = set(in.A, unknown)
		case jit.POpAccMin, jit.POpAccMax:
			ok = set(in.B, unknown)
		case jit.POpAccSum:
			arg, ok = in.A, set(in.B, unknown)
		case jit.POpFAccSum, jit.POpFAccSumInt:
			arg, limit, ok = in.A, 1<<53, set(in.B, unknown)
		case jit.POpRAccSum:
			arg = in.B
		default:
			return false
		}
		if !ok {
			return false
		}
		if arg < 0 {
			continue
		}
		if hi, total := bits.Mul64(rows, reg(arg)); hi != 0 || total > limit || reg(arg) == unknown {
			return false
		}
		if in.Op == jit.POpRAccSum && !set(in.A, unknown) {
			return false
		}
	}
	return true
}

// segWholeMag is |f| for a whole number a double holds exactly, and
// MaxUint64 for any other value.
func segWholeMag(f float64) uint64 {
	if f != math.Trunc(f) || math.Abs(f) > 1<<53 {
		return math.MaxUint64
	}
	return uint64(math.Abs(f))
}

// segMagnitude is |v|.
func segMagnitude(v int64) uint64 {
	if v < 0 {
		return -uint64(v)
	}
	return uint64(v)
}

// errSumOverflow is sum()'s error once its running sum has left int64
// (sumFinalize).
var errSumOverflow = errors.New("engine: integer overflow")

// segsInRowidOrder reports whether segs, in order, hold ascending rowids, so
// running them one after another is a scan's row order.
func segsInRowidOrder(segs []*segment) bool {
	var last uint64
	seen := false
	for _, s := range segs {
		if s.nRows == 0 {
			continue
		}
		if seen && s.Rowid(0) <= last {
			return false
		}
		last, seen = s.Rowid(s.nRows-1), true
	}
	return true
}

// segsLastRowid is the highest rowid in segs, which segsInRowidOrder has
// found ascending; MinInt64 when they hold no row.
func segsLastRowid(segs []*segment) int64 {
	for i := len(segs) - 1; i >= 0; i-- {
		if s := segs[i]; s.nRows > 0 {
			return int64(s.Rowid(s.nRows - 1))
		}
	}
	return math.MinInt64
}

// segProgAnswer folds the runs' results, in row order, into the aggregate's
// value.
func segProgAnswer(low *segLowered, results []segRunResult, facc [2]float64) (Value, bool) {
	if low.distinct && len(results) > 0 && results[0].real != nil {
		return results[0].real.answer(low.agg, results)
	}
	if low.distinct {
		return segDistinctAnswer(low.agg, results)
	}
	if low.textAccSlot() >= 0 {
		return segTextAnswer(low.agg, results), true
	}
	var total int64
	matched := int64(0)
	for _, res := range results {
		if res.empty {
			continue
		}
		if res.ovf {
			// sum() overflowed int64. SQLite switches to floating point there
			// and this cannot, so the whole statement goes back to the loop.
			return Value{}, false
		}
		out := res.out
		switch low.agg {
		case aggCountStar, aggCount:
			total += out
			matched += out
		case aggMin, aggMax:
			// Combine ACROSS segments: each call answered over its own rows and
			// started from its own seed, so a segment that matched nothing must
			// not vote.
			if res.rows == 0 {
				continue
			}
			if matched == 0 || (low.agg == aggMin && out < total) ||
				(low.agg == aggMax && out > total) {
				total = out
			}
			matched += res.rows
		default:
			sum := total + out
			if (out > 0 && sum < total) || (out < 0 && sum > total) {
				return Value{}, false
			}
			total = sum
			matched += res.rows
		}
	}
	if low.fAcc {
		return segFloatAnswer(low.agg, matched, facc), true
	}
	// func.c's finalizers, for the all-integer non-NULL case this path is the
	// only one that reaches: sumFinalize (2003) returns the int64 or NULL at
	// cnt==0, avgFinalize (2020) returns (double)iSum/(double)cnt or NULL at
	// cnt==0, totalFinalize (2034) returns (double)iSum and 0.0 at no rows at
	// all -- which is the one that does NOT go NULL.
	switch low.agg {
	case aggMin, aggMax:
		// minmaxFinalize (func.c:2107) returns NULL for no rows, like sum.
		if matched == 0 {
			return Value{Typ: Null}, true
		}
		return Value{Typ: Int, I: total}, true
	case aggSum:
		if matched == 0 {
			return Value{Typ: Null}, true
		}
		return Value{Typ: Int, I: total}, true
	case aggAvg:
		if matched == 0 {
			return Value{Typ: Null}, true
		}
		return Value{Typ: Float, F: float64(total) / float64(matched)}, true
	case aggTotal:
		return Value{Typ: Float, F: float64(total)}, true
	}
	return Value{Typ: Int, I: total}, true
}

// segZoneExtremeHits counts segments answered from a zone map, for tests.
var segZoneExtremeHits atomic.Int64

// segTextExtremeRuns counts TEXT min() and max() a program answered, for
// tests.
var segTextExtremeRuns atomic.Int64

// segOnePassRuns counts statements whose aggregates one program answered, for
// tests.
var segOnePassRuns atomic.Int64

// segProgAnswers counts statements segRunProgramAll answered, for tests.
var segProgAnswers atomic.Int64

// segSumApprox counts avg()s and total()s whose run carried the sum into
// floating point (sumApprox), for tests.
var segSumApprox atomic.Int64

// segOnePassLatched counts statements whose one program raised a sum()'s
// overflow, for tests.
var segOnePassLatched atomic.Int64

// segZoneExtreme answers a predicate-free min(col) or max(col) over one segment
// from its zone map. The body must hold nothing but loads of its one column and
// copies between registers, with no bound parameters, so every register it
// writes -- the accumulated one included -- holds that column's value.
func segZoneExtreme(s *segment, low *segLowered) (int64, bool) {
	if !low.zone {
		return 0, false
	}
	z, ok := s.intZones(low.cols[0])
	if !ok {
		return 0, false
	}
	segZoneExtremeHits.Add(1)
	if low.agg == aggMin {
		return z.min, true
	}
	return z.max, true
}

// zoneShaped reports whether low is the program segZoneExtreme answers from
// a segment's zone map.
func zoneShaped(low *segLowered) bool {
	n := len(low.insns)
	if (low.agg != aggMin && low.agg != aggMax) || low.multi != nil || len(low.cols) != 1 || low.nullCol[0] ||
		len(low.consts) != 0 || len(low.sorted) != 0 || n < 2 {
		return false
	}
	holds := map[int]bool{} // registers holding the column's value
	for _, in := range low.insns[:n-1] {
		switch {
		case in.Op == jit.POpLoadCol && in.B == 0:
			holds[in.A] = true
		case in.Op == jit.POpLoadReg && holds[in.B]:
			holds[in.A] = true
		default:
			return false
		}
	}
	acc := low.insns[n-1]
	return (acc.Op == jit.POpAccMin || acc.Op == jit.POpAccMax) && holds[acc.A]
}

// segRunResult is one kernel run's answer: a segment's, a run of a segment's
// rows, or the delta's rows. rows is the count matched, for the aggregates
// whose out is not itself a count; set holds a DISTINCT aggregate's values.
type segRunResult struct {
	out, rows int64
	ovf       bool
	empty     bool
	set       *int64Set
	real      *segRealDistinct
	multi     []segRunResult // each aggregate's, for a program that computes several
	text      []byte         // a TEXT min() or max(): the bytes kept, in the segment's heap
}

// takeText folds a TEXT min() or max() run, which kept cell over rows rows,
// into r; false when the cell is not in heap.
func (r *segRunResult) takeText(agg aggKind, cell, rows int64, heap []byte) bool {
	if rows == 0 {
		return true
	}
	o, n := uint64(uint32(cell)), uint64(cell)>>32
	if o+n > uint64(len(heap)) {
		return false
	}
	b := heap[o : o+n]
	if c := bytes.Compare(b, r.text); r.rows == 0 || agg == aggMin && c < 0 || agg == aggMax && c > 0 {
		r.text = b
	}
	r.rows += rows
	return true
}

// segTextAnswer is a TEXT min() or max() over the runs' results, in row
// order: the first of the bytes that sort first (last), or NULL for no rows.
func segTextAnswer(agg aggKind, results []segRunResult) Value {
	segTextExtremeRuns.Add(1)
	var best []byte
	rows := int64(0)
	for _, res := range results {
		if res.rows == 0 {
			continue
		}
		if c := bytes.Compare(res.text, best); rows == 0 || agg == aggMin && c < 0 || agg == aggMax && c > 0 {
			best = res.text
		}
		rows += res.rows
	}
	if rows == 0 {
		return Value{Typ: Null}
	}
	return Value{Typ: Text, S: append([]byte{}, best...)}
}

// segArgBinary reports whether arg, a min() or max() argument that reads
// table column c, compares by the BINARY collation: an explicit COLLATE
// BINARY, or the bare column declared with no other collation, through any
// unary + (sqlite3ExprCollSeq).
func segArgBinary(arg Expr, cols []columnInfo, c int) bool {
	switch x := arg.(type) {
	case CollateExpr:
		return strings.EqualFold(x.Name, "BINARY")
	case UnaryExpr:
		return x.Op == "+" && segArgBinary(x.X, cols, c)
	case ColumnExpr:
		return c >= 0 && c < len(cols) && strings.EqualFold(effectiveCollation(cols[c].Collation), "BINARY")
	}
	return false
}

// addDistinct takes the values a DISTINCT aggregate's run handed back.
func (r *segRunResult) addDistinct(vals []int64) {
	if r.real != nil {
		r.real.add(vals)
		return
	}
	r.set.addAll(vals)
}

// distinctReal reports whether low hands back REALs for a DISTINCT
// aggregate, which segRealDistinct takes in row order.
func (l *segLowered) distinctReal() bool { return l.distinct && l.real[l.sumReg] }

// segRealDistinct is a DISTINCT aggregate over REALs: the values the runs
// hand back, taken in row order, each the first time it is seen (-0.0 and
// 0.0 are one value, a NULL none), and summed as sumStep sums them.
type segRealDistinct struct {
	seen int64Set
	it   aggItem
}

func (d *segRealDistinct) add(vals []int64) {
	for i, b := range vals {
		f := math.Float64frombits(uint64(b))
		if f != f || i > 0 && b == vals[i-1] {
			continue
		}
		key := b
		if f == 0 {
			key = 0
		}
		if d.seen.insert(key) {
			d.it.cnt++
			d.it.kbnStep(f)
		}
	}
}

// answer is the aggregate over the values taken, or false when a run
// overflowed.
func (d *segRealDistinct) answer(agg aggKind, results []segRunResult) (Value, bool) {
	for _, r := range results {
		if r.ovf {
			return Value{}, false
		}
	}
	if agg == aggCount {
		return Value{Typ: Int, I: d.it.cnt}, true
	}
	return segFloatAnswer(agg, d.it.cnt, [2]float64{d.it.rSum, d.it.rErr}), true
}

// segDistinctAnswer finishes a DISTINCT count, sum, total or avg from the
// values each run handed back: their union, in which a value counts once.
// The sum is exact in any order only while the values' magnitudes sum within
// an int64: C adds them in first-occurrence order and raises "integer
// overflow" if any partial sum overflows (sumFinalize), so past that the
// statement goes back to the loop, which adds them as C does.
func segDistinctAnswer(agg aggKind, results []segRunResult) (Value, bool) {
	var all *int64Set
	for i := range results {
		r := &results[i]
		if r.ovf {
			return Value{}, false
		}
		switch {
		case r.set == nil || r.set == all:
		case all == nil:
			all = r.set
		default:
			all.union(r.set)
		}
	}
	if all == nil {
		all = &int64Set{}
	}
	var sum, mag int64
	ok := all.each(func(v int64) bool {
		if v == math.MinInt64 {
			return false
		}
		a := v
		if a < 0 {
			a = -a
		}
		if mag > math.MaxInt64-a {
			return false
		}
		mag += a
		sum += v
		return true
	})
	if !ok {
		return Value{}, false
	}
	n := all.len()
	switch agg {
	case aggCount:
		return Value{Typ: Int, I: int64(n)}, true
	case aggSum:
		if n == 0 {
			return Value{Typ: Null}, true
		}
		return Value{Typ: Int, I: sum}, true
	case aggAvg:
		if n == 0 {
			return Value{Typ: Null}, true
		}
		return Value{Typ: Float, F: float64(sum) / float64(n)}, true
	case aggTotal:
		return Value{Typ: Float, F: float64(sum)}, true
	}
	return Value{}, false
}

// segCombine folds part into acc as segRun's final loop folds segments:
// counts and sums add (a sum that overflows declines), min and max keep the
// extreme of the runs that matched anything. A seeded sum's part already
// holds acc's total and replaces it.
func segCombine(agg aggKind, acc *segRunResult, part segRunResult, seeded bool) bool {
	if part.ovf {
		acc.ovf = true
		return true
	}
	switch agg {
	case aggCountStar, aggCount:
		acc.out += part.out
	case aggMin, aggMax:
		if part.rows == 0 {
			return true
		}
		if acc.rows == 0 || (agg == aggMin && part.out < acc.out) || (agg == aggMax && part.out > acc.out) {
			acc.out = part.out
		}
		acc.rows += part.rows
	default:
		if seeded {
			acc.out = part.out
			acc.rows += part.rows
			return true
		}
		sum := acc.out + part.out
		if (part.out > 0 && sum < acc.out) || (part.out < 0 && sum > acc.out) {
			acc.ovf = true
			return true
		}
		acc.out = sum
		acc.rows += part.rows
	}
	return true
}

// segDeltaSplitMax bounds the delta rows a split merges: past it a statement
// takes the row loop, as before, rather than many tiny kernel runs.
const segDeltaSplitMax = 4096

// segDeltaSplit is a table's delta, arranged for segRun: the rowids it names
// (superseded or removed), whose segment rows the kernel skips, and its live
// rows as int64 blocks in the lowered program's slot order.
type segDeltaSplit struct {
	named  map[int64]bool
	blocks [][]int64
	n      int
	first  int64 // the lowest live rowid, when n > 0
}

// deltaSplitFor arranges root's delta for low, or declines: a program with
// text slots or service blocks, a delta past segDeltaSplitMax, or a live row
// whose value for a slot is not what a clean int64 block would hold there.
func (src *segSource) deltaSplitFor(rootPage uint32, segs []*segment, low *segLowered, ipkCol int) (*segDeltaSplit, bool) {
	if src.delta == nil {
		return nil, false
	}
	ti, known := src.tableOf[rootPage]
	if !known || low.textVar != nil || len(low.blocks) > 0 {
		return nil, false
	}
	if slices.Contains(low.textCol, true) || slices.Contains(low.keyCol, true) {
		return nil, false
	}
	live, dead := src.delta.live[ti], src.delta.dead[ti]
	if len(live)+len(dead) > segDeltaSplitMax {
		return nil, false
	}
	sp := &segDeltaSplit{named: make(map[int64]bool, len(live)+len(dead)), blocks: make([][]int64, len(low.cols))}
	for rid := range dead {
		sp.named[rid] = true
	}
	rids := make([]int64, 0, len(live))
	for rid := range live {
		sp.named[rid] = true
		rids = append(rids, rid)
	}
	slices.Sort(rids) // ascending, as a scan meets them
	for i := range sp.blocks {
		sp.blocks[i] = make([]int64, len(rids))
	}
	for r, rid := range rids {
		vals := live[rid]
		for i, c := range low.cols {
			asNull := i < len(low.nullCol) && low.nullCol[i]
			isIPK := c == ipkCol && ipkCol >= 0
			switch {
			case asNull && isIPK:
				sp.blocks[i][r] = 0 // the rowid is never NULL
			case asNull:
				if c >= len(vals) {
					return nil, false
				}
				if vals[c].Typ == Null {
					sp.blocks[i][r] = 1
				}
			case isIPK:
				sp.blocks[i][r] = rid
			default:
				if c >= len(vals) || vals[c].Typ != Int {
					return nil, false
				}
				sp.blocks[i][r] = vals[c].I
			}
		}
	}
	sp.n = len(rids)
	if sp.n > 0 {
		sp.first = rids[0]
	}
	return sp, true
}

// skipIn returns the positions in s of the rows the delta names, ascending.
// A segment's rowids are sorted, so each is a binary search.
func (sp *segDeltaSplit) skipIn(s *segment) []int {
	if len(sp.named) == 0 || s.nRows == 0 {
		return nil
	}
	lo, hi := int64(s.Rowid(0)), int64(s.Rowid(s.nRows-1))
	var out []int
	for rid := range sp.named {
		if rid < lo || rid > hi {
			continue
		}
		i := sort.Search(s.nRows, func(i int) bool { return int64(s.Rowid(i)) >= rid })
		if i < s.nRows && int64(s.Rowid(i)) == rid {
			out = append(out, i)
		}
	}
	slices.Sort(out)
	return out
}

// runDelta runs the kernel over the delta's live rows, a seeded run from
// res's sums, and reports whether it stopped where C's sum() latches its
// overflow (sumLatched).
func (sp *segDeltaSplit) runDelta(kern *jit.Code, low *segLowered, regs []int64, res *segRunResult, seeded bool) (ok, latched bool) {
	if sp.n == 0 {
		res.empty = res.empty || !seeded
		return true, false
	}
	local := slices.Clone(regs)
	var out, ovf int64
	if seeded {
		out = low.seedRun(res, local)
	}
	seed := low.runSeed(out, local)
	args := &jit.ProgArgs{N: int64(sp.n), Regs: &local[0], Out: &out, Overflow: &ovf}
	for i, b := range sp.blocks {
		args.Col[i] = &b[0]
	}
	var vals []int64
	if low.distinct {
		vals = make([]int64, sp.n)
		args.Sel = &vals[0]
	}
	if !segCallKernel(kern, args, nil, nil, nil, local) {
		return false, false
	}
	if low.distinct {
		res.addDistinct(vals[:out])
		res.out, res.ovf = out, ovf != 0
		return true, false
	}
	ok = low.takeRun(res, out, ovf != 0, local, int64(sp.n), seeded)
	if !seeded || ovf == 0 {
		return ok, false
	}
	latched, _ = low.sumLatched(kern, args, regs, seed)
	return ok, latched
}
