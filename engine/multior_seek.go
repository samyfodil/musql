package engine

import (
	"slices"
	"sync/atomic"
)

// A WHERE_MULTI_OR loop (where_plan_multior_r37a.go) runs one sub-scan per
// disjunct, each seeking its own index (wherecode.c's case-5 arm), and keeps
// a row the first time a sub-scan finds it. Here the union of those seeks is
// one rowid set, the rowid IN list's (OpSeekRowidSetHint with an
// indexUnionHint): the cursor reads only those rows, OpAutoIndexOrder puts
// them in the sub-scans' order, and the WHERE is tested on each as before.

// multiOrSeek is the union planMultiOrSeek found for a source: each sub-scan's
// key and the line EXPLAIN QUERY PLAN prints for it.
type multiOrSeek struct {
	keys  []multiOrSeekKey
	plans []wherePlanExplain
	name  string
}

// multiOrSeekKey is one sub-scan's seek: rowid values, or an index key.
type multiOrSeekKey struct {
	rowid []Expr
	idx   *indexSeekPlan
}

// indexUnionHint is OpSeekRowidSetHint's P4 for a multiOrSeek: its registers
// hold every key's values, one key after another.
type indexUnionHint struct {
	keys  []indexUnionKey
	plans []wherePlanExplain
	name  string
}

// indexUnionKey is one key of an indexUnionHint: rowids values when hint is
// nil, else an index key read as OpSeekIndexHint reads its own.
type indexUnionKey struct {
	rowids int
	hint   *indexSeekHint
}

// regs is how many registers the key's values take.
func (k indexUnionKey) regs() int {
	switch h := k.hint; {
	case h == nil:
		return k.rowids
	case h.rng != nil:
		return 2
	case h.in > 0:
		return h.in
	}
	return 1
}

// planMultiOrSeek is the union of seeks for a lone source whose winning loop
// is a WHERE_MULTI_OR one: for each disjunct, the key on the column its
// sub-scan's index leads on, sought from "<disjunct> AND <WHERE>". Every row the
// WHERE keeps satisfies some disjunct, so the union holds it. nil where a
// sub-scan seeks nothing this engine can seek the same way, or where a term
// tested on the rows can raise (a row the union skips would not raise). Only
// for a scan of rows (scanRows), as an index range seek is.
func planMultiOrSeek(c *compiler, srcs []joinSource, where Expr, scanRows bool) *multiOrSeek {
	if !scanRows || len(srcs) != 1 || where == nil || indexSeeksOffForTest {
		return nil
	}
	s := &srcs[0]
	k := s.idxOrderKey
	if k == nil || k.multiOr == nil || k.multiOr.passes != nil || s.tbl == nil || s.tbl.withoutRowid ||
		s.derived != nil || s.left || s.rightOuter || s.notIndexed {
		return nil
	}
	mo := k.multiOr
	if len(mo.exprs) == 0 || len(mo.subPlans) != len(mo.exprs) || len(mo.subAccess) != len(mo.exprs) {
		return nil
	}
	if !newSeekGuard(c, srcs, 0, splitTopLevelAnd(where)).raiseFree() {
		return nil
	}
	out := &multiOrSeek{name: s.planExplain.name}
	for i, d := range mo.exprs {
		acc, pl := mo.subAccess[i], mo.subPlans[i]
		if !acc.known || acc.auto || pl.verb != "SEARCH" {
			return nil
		}
		sub := BinaryExpr{Op: "AND", L: d, R: where}
		key, ok := multiOrSubKey(c, srcs, sub, acc)
		if !ok {
			return nil
		}
		out.keys = append(out.keys, key)
		out.plans = append(out.plans, pl)
	}
	return out
}

// multiOrSubKey is the seek of one sub-scan whose loop is acc.
func multiOrSubKey(c *compiler, srcs []joinSource, sub Expr, acc wherePlanAccess) (multiOrSeekKey, bool) {
	if !acc.index {
		if len(acc.eq) != 1 || acc.eq[0] != xnRowid {
			return multiOrSeekKey{}, false
		}
		if _, key, ok := detectRowidSeekKey(c, srcs, sub); ok {
			return multiOrSeekKey{rowid: []Expr{key}}, true
		}
		if _, keys, ok := detectRowidInKeys(c, srcs, sub); ok {
			return multiOrSeekKey{rowid: keys}, true
		}
		return multiOrSeekKey{}, false
	}
	var lead int
	var rng bool
	switch {
	case len(acc.eq) > 0:
		lead = acc.eq[0]
	case acc.hasRange:
		lead, rng = acc.rangeCol, true
	default:
		return multiOrSeekKey{}, false
	}
	_, first, ok := detectIndexSeekKey(c, srcs, sub, true)
	if !ok {
		return multiOrSeekKey{}, false
	}
	for _, p := range append([]*indexSeekPlan{first}, first.more...) {
		if p.leadingCol == lead && p.index != "" && (p.rng != nil) == rng && !p.is {
			one := *p
			one.more = nil
			return multiOrSeekKey{idx: &one}, true
		}
	}
	return multiOrSeekKey{}, false
}

// seekKeyExprs is the expressions an index seek key loads, one register each,
// and its range's shape when it is one.
func seekKeyExprs(k *indexSeekPlan) ([]Expr, *indexSeekRangeHint) {
	switch {
	case k.rng != nil:
		// The bounds in two registers, a missing one NULL.
		lo, hi := k.rng.lo, k.rng.hi
		rh := &indexSeekRangeHint{hasLo: lo != nil, hasHi: hi != nil, loIncl: k.rng.loIncl, hiIncl: k.rng.hiIncl, loAff: k.rng.loAff, hiAff: k.rng.hiAff}
		if lo == nil {
			lo = LiteralExpr{}
		}
		if hi == nil {
			hi = LiteralExpr{}
		}
		return []Expr{lo, hi}, rh
	case k.keySet != nil:
		return k.keySet, nil
	}
	return []Expr{k.keyExpr}, nil
}

// emitMultiOrSeek loads every key of ms and hands the union to cursor.
func (c *compiler) emitMultiOrSeek(cursor int, ms *multiOrSeek) error {
	h := &indexUnionHint{plans: ms.plans, name: ms.name}
	var exprs []Expr
	for _, k := range ms.keys {
		if k.idx == nil {
			h.keys = append(h.keys, indexUnionKey{rowids: len(k.rowid)})
			exprs = append(exprs, k.rowid...)
			continue
		}
		p := k.idx
		es, rh := seekKeyExprs(p)
		h.keys = append(h.keys, indexUnionKey{hint: &indexSeekHint{root: p.root, aff: p.aff, coll: p.coll, leadingCol: p.leadingCol, index: p.index, in: len(p.keySet), rng: rh}})
		exprs = append(exprs, es...)
	}
	base, err := c.compileExprBlock(exprs)
	if err != nil {
		return err
	}
	c.emit(Instruction{Op: OpSeekRowidSetHint, P1: cursor, P2: base, P3: len(exprs), P4: h})
	return nil
}

// keyFrom is the key h seeks, read from regs: its probe, an IN list's values
// or a range's bounds, each coerced as its comparison coerces it, and whether
// any of them is TEXT.
func (h *indexSeekHint) keyFrom(regs []Value) (probe Value, set []Value, rng *idxSeekRange, textKey bool) {
	probe = applyAffinityToValue(regs[0], h.aff)
	textKey = probe.Typ == Text
	if h.in > 0 {
		// A NULL equals nothing, so it is no probe.
		set = make([]Value, 0, h.in)
		textKey = false
		for _, v := range regs[:h.in] {
			if v = applyAffinityToValue(v, h.aff); v.Typ != Null {
				set = append(set, v)
				textKey = textKey || v.Typ == Text
			}
		}
	}
	if r := h.rng; r != nil {
		rng = &idxSeekRange{loIncl: r.loIncl, hiIncl: r.hiIncl}
		if r.hasLo {
			rng.lo = applyAffinityToValue(regs[0], r.loAff)
		}
		if r.hasHi {
			rng.hi = applyAffinityToValue(regs[1], r.hiAff)
		}
		probe, textKey = Value{}, false
	}
	return probe, set, rng, textKey
}

// execSeekIndexUnion configures cur to read the rows of h's union of seeks,
// as a rowid IN list. A key the segments cannot answer leaves the scan, as
// does a union a streaming scan reads faster than it fetches.
func (m *vdbe) execSeekIndexUnion(op *Instruction, h *indexUnionHint) {
	cur := m.cursors[op.P1]
	cur.seekSetConfigured = false
	if cur.rowStore != nil || cur.tbl == nil || cur.tbl.withoutRowid || cur.pager == nil {
		return
	}
	var rids []int64
	at := op.P2
	for _, k := range h.keys {
		regs := m.regs[at : at+k.regs()]
		at += k.regs()
		if k.hint == nil {
			for _, v := range regs {
				if key, ok := seekRowidKey(v); ok {
					rids = append(rids, key)
				}
			}
			continue
		}
		probe, set, rng, _ := k.hint.keyFrom(regs)
		key := idxSeekKey{col: k.hint.leadingCol, probe: probe, coll: k.hint.coll, strict: k.hint.aff == affNone, set: set, rng: rng}
		if rng == nil && set == nil && probe.Typ == Null {
			continue // equals no row
		}
		if !cur.idxSeekKeyServed(key) {
			return
		}
		got, ok := cur.pager.seekIndexKeyRowids(cur.tbl.root, key)
		if !ok {
			return
		}
		rids = append(rids, got...)
	}
	slices.Sort(rids)
	rids = slices.Compact(rids)
	if cur.streamable && cur.rowidsAreWide(len(rids)) {
		return
	}
	cur.seekSet, cur.seekSetConfigured = rids, true
	multiOrSeeksServed.Add(1)
}

// multiOrSeeksServed counts the unions execSeekIndexUnion configured, for
// tests.
var multiOrSeeksServed atomic.Int64
