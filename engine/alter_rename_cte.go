package engine

// While renaming a column, C resolves each CTE body of a stored view or
// trigger on its own (renameWalkWith, alter.c), one after the other, and
// ignores the errors. Every one ends there: once a reference fails to resolve,
// sqlite3SelectPrep resolves nothing more (pParse->nErr), so neither that
// reference nor any C would have resolved after it, in that body or a later
// one, is renamed:
//
//	WITH cc AS (SELECT nosuch, x.b FROM x) SELECT 1
//
// keeps "x.b" through RENAME COLUMN b TO b2, and commits. A body an object
// never reads is resolved nowhere else, so nothing else reports it.

// drOutcome is what resolving one reference on its own found.
type drOutcome int8

const (
	drUnknown drOutcome = iota
	drResolves
	drFails
)

// drBody is one CTE body as sqlite3SelectPrep resolves it on its own. at
// places each reference in that resolution, by its span's end; fail is the
// place it certainly fails at, unsure the first it may fail at for a reason
// not modelled here, -1 for none. stops: the resolution fails somewhere in it.
// blind: it does, at a place this order may misplace. early: its expansion
// may fail.
type drBody struct {
	at                  map[int]int
	fail, unsure        int
	stops, blind, early bool
	busy                bool
}

// drCTERef is a reference to the name in a CTE body: after, that C's walk
// stopped before resolving it; else what resolving it found, and unsure, that
// the walk may have stopped before it.
type drCTERef struct {
	sp                        byteSpan
	clause                    *CTEDef
	after, rename, ok, unsure bool
}

// ref resolves a reference at sp in the body c.
func (c *drCTE) ref(sp byteSpan, resolve func() (rename, ok bool)) drCTERef {
	b := c.body
	r := drCTERef{sp: sp, clause: c.clause}
	idx, in := b.at[sp.end]
	if c.stopped || in && b.fail >= 0 && idx >= b.fail {
		r.after = true
		return r
	}
	r.rename, r.ok = resolve()
	r.unsure = c.unsure || b.blind || !in && b.stops ||
		!c.expanded && b.unsure >= 0 && (!in || b.unsure <= idx)
	return r
}

// settleCTERefs attributes the references in CTE bodies. A failure in another
// WITH clause may come before or after a body in C's walk, which is not
// modelled: a reference that would be renamed then declines.
func (d *drWalk) settleCTERefs() {
	for _, r := range d.cteRefs {
		switch {
		case r.after:
			d.res.need = true
			d.res.skip = append(d.res.skip, r.sp)
		case !r.ok:
			d.res.ok = false
		case !r.rename:
			d.res.skip = append(d.res.skip, r.sp)
		case r.unsure || d.loose || d.troubleBeyond(r.clause):
			d.res.need, d.res.ok = true, false
		}
	}
}

// renameTableCTESkips is, for ALTER TABLE tblName RENAME TO, the references
// qualified by its name in the CTE bodies of a stored view or trigger that
// C's rename walk stops before resolving (renameWalkWith): renameTableExprCb
// renames the qualifier of a column it resolved only. sqlite3SelectExpand
// binds every FROM item of such a body first, so those are renamed. ok is
// false where the stop cannot be placed, or the expansion itself may fail.
func renameTableCTESkips(sqlText string, view bool, tblName string, hasCol func(table, col string) bool, views func(string) *viewMeta) (skip []byteSpan, ok bool) {
	d := &drWalk{tbl: tblName, old: "\x00", qual: tblName, hasCol: hasCol, view: views, ends: map[int]bool{}, text: sqlText}
	if !d.object(sqlText, view) {
		return nil, false
	}
	if len(d.trouble) == 0 {
		return nil, true
	}
	if d.unplaced {
		return nil, false
	}
	for _, r := range d.cteRefs {
		switch {
		case r.after:
			skip = append(skip, r.sp)
		case r.unsure || d.troubleBeyond(r.clause):
			return nil, false
		}
	}
	return skip, true
}

// qualified places a reference qualified by q, at the span ref, when q names
// the table a table rename renames and the reference is in a CTE body.
func (d *drWalk) qualified(q string, ref int32) {
	c := d.cte
	if d.qual == "" || c == nil || c.body == nil || d.inView > 0 || d.frozen > 0 || !equalFoldName(q, d.qual) {
		return
	}
	if ref <= 0 || int(ref) > len(d.spans) {
		d.unplaced = true
		return
	}
	d.cteRefs = append(d.cteRefs, c.ref(d.spans[ref-1], func() (bool, bool) { return true, true }))
}

func (d *drWalk) troubleBeyond(clause *CTEDef) bool {
	for c := range d.trouble {
		if c != clause {
			return true
		}
	}
	return false
}

// drExpanded is which of ctes the object's own resolution expands: those
// reached says a FROM item outside their bodies names, and those the body of
// one it expands names.
func drExpanded(ctes []CTEDef, reached func(name string) bool) func(name string) bool {
	used := map[string]bool{}
	var visit func(i int)
	visit = func(i int) {
		n := r33sFoldIdent(ctes[i].Name)
		if used[n] {
			return
		}
		used[n] = true
		for j := range ctes {
			if drCTEUsed(ctes[i].Select, ctes[j].Name) {
				visit(j)
			}
		}
	}
	for i := range ctes {
		if reached(ctes[i].Name) {
			visit(i)
		}
	}
	return func(name string) bool { return used[r33sFoldIdent(name)] }
}

// bodyStatus resolves cte's body on its own: every name it reads, each by a
// walk of its own, placed in the order sqlite3SelectPrep resolves them.
func (d *drWalk) bodyStatus(cte *CTEDef, cw *drWith) *drBody {
	if b := d.bodies[cte]; b != nil {
		if b.busy {
			return &drBody{at: map[int]int{}, fail: -1, unsure: 0}
		}
		return b
	}
	if d.bodies == nil {
		d.bodies = map[*CTEDef]*drBody{}
	}
	b := &drBody{at: map[int]int{}, fail: -1, unsure: -1, busy: true}
	d.bodies[cte] = b
	o := &drOrder{d: d}
	o.expand(cte.Select, cw)
	o.sel(cte.Select, cw, true)
	out := map[int]drOutcome{}
	probed := map[string]bool{}
	for _, st := range o.steps {
		if st.end < 0 || st.star || probed[r33sFoldIdent(st.name)] {
			continue
		}
		probed[r33sFoldIdent(st.name)] = true
		p := &drWalk{tbl: d.tbl, old: st.name, newName: d.newName, renamed: d.old, trigTable: d.trigTable,
			hasCol: d.hasCol, view: d.view, ends: map[int]bool{}, spans: d.spans, aliases: d.aliases, text: d.text, probe: out}
		p.res.ok = true
		p.selectStmt(cte.Select, nil, cw)
	}
	maybe := func(i int) {
		if b.unsure < 0 {
			b.unsure = i
		}
	}
	if o.early {
		b.early = true
		maybe(0)
	}
	for i, st := range o.steps {
		failed := false
		switch {
		case st.unsure:
			maybe(i)
		case st.star:
			b.at[st.end] = i
		case st.cte != nil:
			c := d.bodyStatus(st.cte, st.cw)
			switch {
			case c.blind || c.unsure >= 0:
				maybe(0)
			case c.stops && st.top:
				failed = true
			case c.stops:
				maybe(i)
			}
		default:
			b.at[st.end] = i
			switch out[st.end] {
			case drFails:
				failed = true
			case drUnknown:
				maybe(i)
			}
		}
		if failed && !b.stops {
			b.stops, b.fail = true, i
		}
	}
	if b.stops && o.inexact {
		b.blind, b.fail = true, -1
	}
	b.busy = false
	return b
}

// drOrder lists what sqlite3SelectPrep meets resolving a body on its own, in
// its order: sqlite3SelectExpand of the whole body first (early, where it may
// fail), then resolveSelectStep and resolveExprStep (resolve.c).
type drOrder struct {
	d     *drWalk
	steps []drStep
	early bool
	// inexact: a place this order may not be C's.
	inexact bool
}

// drStep is a reference (end, its span's end, and name), a qualified "*"
// whose expansion resolves there, a CTE a FROM item names, resolved there as a
// copy (top: with nothing around it), or a place C may fail at.
type drStep struct {
	end    int
	name   string
	cte    *CTEDef
	cw     *drWith
	top    bool
	unsure bool
	star   bool
}

// expand is sqlite3SelectExpand's part: a FROM item it cannot find or join, or
// a "*" it cannot expand, fails the body before anything resolves. CTE bodies
// are expanded where a FROM item names them, as copies.
func (o *drOrder) expand(s *SelectStmt, w *drWith) {
	if s == nil {
		return
	}
	if len(s.CTEs) > 0 {
		w = &drWith{ctes: s.CTEs, outer: w}
	}
	sub := func(e Expr) {
		nfMapExpr(e, func(ce ColumnExpr) Expr { return ce }, func(x *SelectStmt) *SelectStmt {
			o.expand(x, w)
			return x
		})
	}
	arms := []*SelectStmt{s}
	for _, a := range s.Compound {
		arms = append(arms, a.Stmt)
	}
	for _, a := range arms {
		for _, c := range a.Columns {
			if c.Star && !drStarSources(c, a.From) {
				o.early = true
			}
			sub(c.Expr)
		}
		o.expandFrom(a.From, w, sub)
		sub(a.Where)
		for _, g := range a.GroupBy {
			sub(g)
		}
		sub(a.Having)
		for _, nw := range a.Windows {
			o.windowExprs(nw.Spec, sub)
		}
	}
	for _, t := range s.OrderBy {
		sub(t.Expr)
	}
	sub(s.LimitParam)
	sub(s.OffsetParam)
}

func (o *drOrder) expandFrom(from []FromItem, w *drWith, sub func(Expr)) {
	for i := range from {
		it := &from[i]
		switch {
		case it.NestedGroupSpan != nil:
			o.expandFrom(it.NestedGroupSpan, w, sub)
		case it.Subquery != nil:
			o.expand(it.Subquery, w)
		case it.TableFunc || len(it.TableFuncArgs) > 0 || it.Schema != "" || it.IndexedBy != "":
			o.early = true
		default:
			if cte, _ := w.find(it.Table); cte != nil {
				if cte.ColNames != nil && !drWidth(cte.Select, len(cte.ColNames)) {
					o.early = true
				}
				break
			}
			d := o.d
			if !equalFoldName(it.Table, d.tbl) && d.hasCol(it.Table, "\x00") && (d.view == nil || d.view(it.Table) == nil) {
				o.early = true
			}
		}
		if len(it.Using) > 0 {
			o.early = true
		}
		sub(it.On)
		for _, a := range it.TableFuncArgs {
			sub(a)
		}
	}
}

// drStarSources reports whether a FROM item certainly gives the "*" c
// columns: selectExpander fails one with none ("no tables specified", "no such
// table").
func drStarSources(c SelectColumn, from []FromItem) bool {
	for _, it := range from {
		switch {
		case c.StarQualifier == "":
			return true
		case it.GroupRebuildID == 0 && starOver(c, it):
			return true
		case it.GroupAlias != "" && equalFoldName(c.StarQualifier, it.GroupAlias):
			return true
		}
	}
	return false
}

// drWidth reports whether s certainly has n result columns.
func drWidth(s *SelectStmt, n int) bool {
	if s == nil || len(s.Columns) != n {
		return false
	}
	for _, c := range s.Columns {
		if c.Star {
			return false
		}
	}
	return true
}

func (o *drOrder) windowExprs(spec *WindowSpec, fn func(Expr)) {
	if spec == nil {
		return
	}
	for _, e := range spec.PartitionBy {
		fn(e)
	}
	for _, t := range spec.OrderBy {
		fn(t.Expr)
	}
}

// sel is resolveSelectStep: LIMIT and OFFSET, then each arm of a compound
// from the right, then a compound's ORDER BY.
func (o *drOrder) sel(s *SelectStmt, w *drWith, top bool) {
	if s == nil {
		return
	}
	if len(s.CTEs) > 0 {
		w = &drWith{ctes: s.CTEs, outer: w}
	}
	o.expr(s.LimitParam, w)
	o.expr(s.OffsetParam, w)
	if len(s.Compound) == 0 {
		o.core(s, w, top, true)
		return
	}
	arms := []*SelectStmt{s}
	for _, a := range s.Compound {
		arms = append(arms, a.Stmt)
	}
	for _, a := range arms[1:] {
		if a == nil || !drWidth(a, len(s.Columns)) || !drWidth(s, len(s.Columns)) {
			o.maybe()
			break
		}
	}
	for i := len(arms) - 1; i >= 0; i-- {
		o.core(arms[i], w, top, false)
	}
	if len(s.OrderBy) > 0 {
		o.maybe()
	}
}

func (o *drOrder) maybe() {
	o.steps = append(o.steps, drStep{end: -1, unsure: true})
}

// core is one SELECT: its FROM subqueries (a group C nests is one, its own
// joins' ONs inside it), the result list, HAVING, WHERE with the ONs
// sqlite3ProcessJoin added to it, table-valued function arguments, WINDOW
// definitions, ORDER BY, GROUP BY.
func (o *drOrder) core(p *SelectStmt, w *drWith, top, ownOrder bool) {
	if p == nil {
		return
	}
	from := p.From
	for i := 0; i < len(from); i++ {
		id := from[i].GroupRebuildID
		if id == 0 {
			o.source(&from[i], w, top)
			continue
		}
		j := i
		for j+1 < len(from) && from[j+1].GroupRebuildID == id {
			j++
		}
		for k := i; k <= j; k++ {
			if from[k].NestFromWrapDepth != 1 {
				o.inexact = true
			}
			o.source(&from[k], w, top)
		}
		for k := i + 1; k <= j; k++ {
			o.expr(from[k].On, w)
		}
		i = j
	}
	for _, c := range p.Columns {
		switch {
		case !c.Star:
			o.expr(c.Expr, w)
		case c.StarQualifier != "" && c.authRef > 0 && int(c.authRef) <= len(o.d.spans):
			o.steps = append(o.steps, drStep{end: o.d.spans[c.authRef-1].end, star: true})
		}
	}
	if p.Having != nil {
		if len(p.GroupBy) == 0 {
			// "HAVING clause on a non-aggregate query" unless the result
			// list aggregates.
			o.maybe()
		}
		o.expr(p.Having, w)
	}
	o.expr(p.Where, w)
	for i := range from {
		if from[i].GroupRebuildID == 0 || i == 0 || from[i-1].GroupRebuildID != from[i].GroupRebuildID {
			o.expr(from[i].On, w)
		}
	}
	for i := range from {
		for _, a := range from[i].TableFuncArgs {
			o.expr(a, w)
		}
	}
	for _, nw := range p.Windows {
		if nw.Spec == nil {
			continue
		}
		for _, t := range nw.Spec.OrderBy {
			o.expr(t.Expr, w)
		}
		for _, e := range nw.Spec.PartitionBy {
			o.expr(e, w)
		}
	}
	if ownOrder {
		for _, t := range p.OrderBy {
			o.expr(t.Expr, w)
		}
	}
	for _, g := range p.GroupBy {
		o.expr(g, w)
	}
}

// source is a FROM item's resolution: a subquery's, resolved inside the
// enclosing query's own outer names (top when there are none), or a CTE's
// copy. An aliased group inside a group is placed by its members, which may
// not be C's order.
func (o *drOrder) source(it *FromItem, w *drWith, top bool) {
	switch {
	case it.NestedGroupSpan != nil:
		o.inexact = true
		for k := range it.NestedGroupSpan {
			o.source(&it.NestedGroupSpan[k], w, top)
		}
		for k := range it.NestedGroupSpan {
			o.expr(it.NestedGroupSpan[k].On, w)
		}
	case it.Subquery != nil:
		o.sel(it.Subquery, w, top)
	case it.Schema == "" && !it.TableFunc:
		if cte, cw := w.find(it.Table); cte != nil {
			o.steps = append(o.steps, drStep{end: -1, cte: cte, cw: cw, top: top})
		}
	}
}

// expr is resolveExprStep's order: a subquery where it stands (an IN's before
// its left operand), LIKE, GLOB and MATCH as the functions they are (the
// pattern first), "x IS name" the name first, a function's arguments, then
// its ORDER BY, window and FILTER.
func (o *drOrder) expr(e Expr, w *drWith) {
	switch x := e.(type) {
	case nil:
		return
	case ColumnExpr:
		if x.authRef <= 0 || int(x.authRef) > len(o.d.spans) {
			o.inexact = true
			return
		}
		o.steps = append(o.steps, drStep{end: o.d.spans[x.authRef-1].end, name: x.Name})
		return
	case SubqueryExpr:
		o.sel(x.Stmt, w, false)
		return
	case ExistsExpr:
		o.sel(x.Stmt, w, false)
		return
	case InExpr:
		if x.Sub != nil {
			o.sel(x.Sub, w, false)
			o.expr(x.X, w)
			return
		}
	case LikeExpr:
		o.expr(x.Pattern, w)
		o.expr(x.X, w)
		o.expr(x.Escape, w)
		return
	case GlobExpr:
		o.expr(x.Pattern, w)
		o.expr(x.X, w)
		return
	case MatchExpr:
		o.expr(x.Pattern, w)
		o.expr(x.X, w)
		return
	case BinaryExpr:
		if r, ok := skipCollateAndLikely(x.R).(ColumnExpr); ok && r.Qualifier == "" && r.Schema == "" && (x.Op == "IS" || x.Op == "IS NOT") {
			o.expr(x.R, w)
			o.expr(x.L, w)
			return
		}
	case FuncExpr:
		for _, a := range x.Args {
			o.expr(a, w)
		}
		for _, t := range x.OrderBy {
			o.expr(t.Expr, w)
		}
		o.windowExprs(x.Over, func(e Expr) { o.expr(e, w) })
		o.expr(x.Filter, w)
		return
	}
	walkExprOperands(e, func(op Expr) { o.expr(op, w) })
}
