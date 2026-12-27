package engine

import (
	"reflect"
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
// key and the line EXPLAIN QUERY PLAN prints for it. whole marks a WHERE that
// is the OR of the disjuncts, each exactly its key, and terms (multiOrWhole).
type multiOrSeek struct {
	keys  []multiOrSeekKey
	plans []wherePlanExplain
	terms []multiOrTerm
	name  string
	whole bool
}

// multiOrSeekKey is one sub-scan's seek: rowid values, or an index key.
// exact marks a disjunct that is the key's own comparison (multiOrExact).
type multiOrSeekKey struct {
	rowid []Expr
	idx   *indexSeekPlan
	exact bool
}

// indexUnionHint is OpSeekRowidSetHint's P4 for a multiOrSeek: its registers
// hold every key's values, one key after another.
type indexUnionHint struct {
	keys  []indexUnionKey
	plans []wherePlanExplain
	terms []multiOrTerm
	name  string
	whole bool
}

// indexUnionKey is one key of an indexUnionHint: rowids values when hint is
// nil, else an index key read as OpSeekIndexHint reads its own.
type indexUnionKey struct {
	rowids int
	hint   *indexSeekHint
	exact  bool
}

// unionCheck tells a row a union's sub-scan found satisfies that sub-scan's
// disjunct, a comparison of column col with probe (one of set, or within rng)
// under coll, without running the disjunct; ok is false where it has to run.
type unionCheck struct {
	ok    bool
	col   int
	probe Value
	set   []Value
	rng   *idxSeekRange
	coll  string
}

// holds reports whether v satisfies k's comparison. A value of another class
// than the probe's is not decided here, and reports false, but for a TEXT or
// BLOB against a numeric range: it sorts after every number, and a stored one
// is no value the comparison's affinity converts, as it was not converted
// when stored.
func (k *unionCheck) holds(v Value, enc TextEncoding) bool {
	if r := k.rng; r != nil {
		if v.Typ != Int && v.Typ != Float {
			return (v.Typ == Text || v.Typ == Blob) && r.numeric() && r.hi.Typ == Null
		}
		if r.lo.Typ != Null {
			if c := compareValuesCollatedEnc(v, r.lo, k.coll, enc); c < 0 || c == 0 && !r.loIncl {
				return false
			}
		}
		if r.hi.Typ != Null {
			if c := compareValuesCollatedEnc(v, r.hi, k.coll, enc); c > 0 || c == 0 && !r.hiIncl {
				return false
			}
		}
		return true
	}
	if v.Typ == Null {
		return false
	}
	if k.set != nil {
		return slices.ContainsFunc(k.set, func(p Value) bool { return compareValuesCollatedEnc(v, p, k.coll, enc) == 0 })
	}
	return compareValuesCollatedEnc(v, k.probe, k.coll, enc) == 0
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
// tested on the rows can raise (a row the union skips would not raise). An
// aggregate takes it too, as C's MULTI-INDEX OR serves one: unlike a lone
// range, which the segment kernels answer faster, the union is weighed at run
// time (execSeekIndexUnion).
func planMultiOrSeek(c *compiler, srcs []joinSource, where Expr) *multiOrSeek {
	if len(srcs) != 1 || where == nil || indexSeeksOffForTest {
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
		key.exact = key.idx != nil && multiOrExact(c, *s, d, key.idx)
		out.keys = append(out.keys, key)
		out.plans = append(out.plans, pl)
	}
	out.whole, out.terms = multiOrWhole(c, *s, where, mo.exprs, out.keys)
	return out
}

// multiOrWhole reports whether where is the OR of exprs, each exactly its
// key's comparison, and conjuncts beside it that are each a comparison
// multiOrTermOf reads, returned: a row then satisfies where exactly when some
// key's comparison and every term holds of it (unionRows).
func multiOrWhole(c *compiler, s joinSource, where Expr, exprs []Expr, keys []multiOrSeekKey) (bool, []multiOrTerm) {
	for _, k := range keys {
		if !k.exact {
			return false, nil
		}
	}
	var terms []multiOrTerm
	or := false
	for _, cj := range splitTopLevelAnd(where) {
		if ors := splitTopLevelOr(cj); !or && len(ors) >= 2 && sameExprs(ors, exprs) {
			or = true
			continue
		}
		t, ok := multiOrTermOf(c, s, cj)
		if !ok {
			return false, nil
		}
		terms = append(terms, t)
	}
	return or, terms
}

// multiOrTerm is a conjunct of a WHERE beside its MULTI-INDEX OR: column col
// compared with keys (literals or parameters) by op, an equality, an IN list
// or one range bound, under the comparison's affinity and the column's own
// collation.
type multiOrTerm struct {
	col  int
	op   string
	keys []Expr
	aff  affinity
	coll string
}

// multiOrTermOf is e as a multiOrTerm, false where e is any other expression.
func multiOrTermOf(c *compiler, s joinSource, e Expr) (multiOrTerm, bool) {
	lit := func(x Expr) bool {
		switch x.(type) {
		case LiteralExpr, ParamExpr:
			return true
		}
		return false
	}
	col := func(x Expr) (int, bool) {
		i, ok := scopeColumnIndex(c, s, x)
		return i, ok && i != s.tbl.ipkIndex && i < len(s.tbl.cols) && !s.tbl.cols[i].IsGenerated()
	}
	if in, ok := e.(InExpr); ok {
		i, ok := col(in.X)
		if !ok || in.Not || in.Sub != nil || !isSeekInList(in) {
			return multiOrTerm{}, false
		}
		for _, k := range in.List {
			if !lit(k) {
				return multiOrTerm{}, false
			}
		}
		return multiOrTerm{col: i, op: "IN", keys: in.List, aff: c.inAffinity(in.X), coll: effectiveCollation(s.tbl.cols[i].Collation)}, true
	}
	b, ok := e.(BinaryExpr)
	if !ok {
		return multiOrTerm{}, false
	}
	op := b.Op
	if op == "==" {
		op = "="
	}
	flip := map[string]string{"=": "=", "<": ">", "<=": ">=", ">": "<", ">=": "<="}
	if _, known := flip[op]; !known {
		return multiOrTerm{}, false
	}
	colExpr, key := b.L, b.R
	if _, ok := col(colExpr); !ok || !lit(key) {
		colExpr, key, op = b.R, b.L, flip[op]
	}
	i, ok := col(colExpr)
	if !ok || !lit(key) {
		return multiOrTerm{}, false
	}
	return multiOrTerm{col: i, op: op, keys: []Expr{key}, aff: comparisonAffinity(c.affCtx(), colExpr, key), coll: effectiveCollation(s.tbl.cols[i].Collation)}, true
}

// check is t's comparison over its keys' values regs, as a unionCheck; false
// where no row satisfies it (a NULL key) or decides tells too little (a range
// bound that is not a number).
func (t multiOrTerm) check(regs []Value) (unionCheck, bool) {
	k := unionCheck{ok: true, col: t.col, coll: t.coll}
	v := applyAffinityToValue(regs[0], t.aff)
	switch t.op {
	case "IN":
		k.set = make([]Value, 0, len(regs))
		for _, r := range regs {
			if r = applyAffinityToValue(r, t.aff); r.Typ != Null {
				k.set = append(k.set, r)
			}
		}
		return k, true
	case "=":
		k.probe = v
		return k, v.Typ != Null
	case ">", ">=":
		k.rng = &idxSeekRange{lo: v, loIncl: t.op == ">="}
	default:
		k.rng = &idxSeekRange{hi: v, hiIncl: t.op == "<="}
	}
	return k, v.Typ != Null && k.rng.numeric()
}

// multiOrExact reports whether disjunct d is the one comparison between a
// column and literals or parameters that k seeks: an equality, an IN list, or
// a range with the one bound. A row then satisfies d exactly when its column
// compares so with k's key, the comparison's affinity applied to the key alone.
func multiOrExact(c *compiler, s joinSource, d Expr, k *indexSeekPlan) bool {
	if in, ok := d.(InExpr); ok {
		i, ok := scopeColumnIndex(c, s, in.X)
		return ok && i == k.leadingCol && !k.is && k.rng == nil && k.keySet != nil && !in.Not && in.Sub == nil &&
			isSeekInList(in) && sameExprs(in.List, k.keySet)
	}
	e, ok := d.(BinaryExpr)
	if !ok || k.is || k.keySet != nil || k.leadingCol < 0 {
		return false
	}
	lit := func(x Expr) bool {
		switch x.(type) {
		case LiteralExpr, ParamExpr:
			return true
		}
		return false
	}
	flip := map[string]string{"=": "=", "==": "=", "<": ">", "<=": ">=", ">": "<", ">=": "<="}
	for _, side := range []bool{false, true} {
		col, key, op := e.L, e.R, e.Op
		if side {
			col, key, op = e.R, e.L, flip[e.Op]
		}
		if i, ok := scopeColumnIndex(c, s, col); !ok || i != k.leadingCol || !lit(key) {
			continue
		}
		switch r := k.rng; {
		case op == "=" || op == "==":
			return r == nil && reflect.DeepEqual(key, k.keyExpr)
		case r == nil:
		case op == ">" || op == ">=":
			return r.hi == nil && r.loIncl == (op == ">=") && reflect.DeepEqual(key, r.lo)
		case op == "<" || op == "<=":
			return r.lo == nil && r.hiIncl == (op == "<=") && reflect.DeepEqual(key, r.hi)
		}
	}
	return false
}

// sameExprs reports whether a and b hold the same expressions, in any order.
func sameExprs(a, b []Expr) bool {
	in := func(e Expr, list []Expr) bool {
		return slices.ContainsFunc(list, func(x Expr) bool { return reflect.DeepEqual(e, x) })
	}
	for _, e := range a {
		if !in(e, b) {
			return false
		}
	}
	for _, e := range b {
		if !in(e, a) {
			return false
		}
	}
	return true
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
	_, first, ok := detectIndexSeekKey(c, srcs, sub, true, -1)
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
	h := &indexUnionHint{plans: ms.plans, terms: ms.terms, name: ms.name, whole: ms.whole}
	var exprs []Expr
	for _, k := range ms.keys {
		if k.idx == nil {
			h.keys = append(h.keys, indexUnionKey{rowids: len(k.rowid)})
			exprs = append(exprs, k.rowid...)
			continue
		}
		p := k.idx
		es, rh := seekKeyExprs(p)
		h.keys = append(h.keys, indexUnionKey{hint: &indexSeekHint{root: p.root, aff: p.aff, coll: p.coll, leadingCol: p.leadingCol, index: p.index, in: len(p.keySet), rng: rh}, exact: k.exact})
		exprs = append(exprs, es...)
	}
	for _, t := range ms.terms {
		exprs = append(exprs, t.keys...)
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
// as a rowid IN list. As the RowSet of wherecode.c's MULTI_OR arm keeps them,
// the rows are listed sub-scan by sub-scan, each under the first to find it,
// so multiOrOrderCursor need only check them and sort a sub-scan whose index
// order is not the rowid's. A key the segments cannot answer leaves the scan,
// as does a union a streaming scan reads faster than it fetches.
func (m *vdbe) execSeekIndexUnion(op *Instruction, h *indexUnionHint) {
	cur := m.cursors[op.P1]
	cur.seekSetConfigured, cur.seekGroups, cur.seekChecks, cur.seekTerms = false, nil, nil, nil
	if cur.rowStore != nil || cur.tbl == nil || cur.tbl.withoutRowid || cur.pager == nil {
		return
	}
	// Each sub-scan's rowids, ascending.
	lists := make([][]int64, len(h.keys))
	var checks []unionCheck
	at := op.P2
	for g, k := range h.keys {
		regs := m.regs[at : at+k.regs()]
		at += k.regs()
		var got []int64
		if k.hint == nil {
			for _, v := range regs {
				if key, ok := seekRowidKey(v); ok {
					got = append(got, key)
				}
			}
		} else {
			probe, set, rng, _ := k.hint.keyFrom(regs)
			key := idxSeekKey{col: k.hint.leadingCol, probe: probe, coll: k.hint.coll, strict: k.hint.aff == affNone, set: set, rng: rng}
			if rng == nil && set == nil && probe.Typ == Null {
				continue // equals no row
			}
			if !cur.idxSeekKeyServed(key) {
				return
			}
			var ok bool
			if got, ok = cur.pager.seekIndexKeyRowids(cur.tbl.root, key); !ok {
				return
			}
			// A NULL bound compares true with nothing: the disjunct runs.
			if k.exact && (rng == nil || (rng.lo.Typ != Null) == k.hint.rng.hasLo && (rng.hi.Typ != Null) == k.hint.rng.hasHi) {
				if checks == nil {
					checks = make([]unionCheck, len(h.keys))
				}
				checks[g] = unionCheck{ok: true, col: key.col, probe: probe, set: set, rng: rng, coll: key.coll}
			}
		}
		if !slices.IsSorted(got) {
			got = slices.Sorted(slices.Values(got)) // a copy: the list may be the index's own
		}
		lists[g] = got
	}
	var terms []unionCheck
	for _, t := range h.terms {
		k, ok := t.check(m.regs[at : at+len(t.keys)])
		at += len(t.keys)
		if !ok {
			terms = nil
			break
		}
		terms = append(terms, k)
	}
	n := 0
	for _, l := range lists {
		n += len(l)
	}
	rids, groups := make([]int64, 0, n), make([]int32, 0, n)
	// Each list is ascending, so one forward walk of every earlier list finds
	// the rowids an earlier sub-scan already has.
	next := make([]int, len(lists))
	for g, l := range lists {
		clear(next)
	rows:
		for i, rid := range l {
			if i > 0 && l[i-1] == rid {
				continue
			}
			for p, prev := range lists[:g] {
				for next[p] < len(prev) && prev[next[p]] < rid {
					next[p]++
				}
				if next[p] < len(prev) && prev[next[p]] == rid {
					continue rows
				}
			}
			rids = append(rids, rid)
			groups = append(groups, int32(g))
		}
	}
	if cur.streamable && cur.rowidsAreWide(len(rids)) {
		return
	}
	cur.seekSet, cur.seekGroups, cur.seekChecks, cur.seekTerms, cur.seekSetConfigured = rids, groups, checks, terms, true
	multiOrSeeksServed.Add(1)
}

// multiOrSeeksServed counts the unions execSeekIndexUnion configured, for
// tests.
var multiOrSeeksServed atomic.Int64
