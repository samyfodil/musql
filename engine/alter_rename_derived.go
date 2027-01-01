package engine

import "slices"

// derivedRename attributes each reference to a renamed column in a trigger or
// view body that reads a derived table -- a FROM subquery or a CTE -- which may
// expose a column of that name. renameColumnFunc (alter.c) edits exactly the
// references that resolve to the renamed table's column (renameColumnExprCb).
// One that resolves to the derived table's own column is left alone, even when
// the derived table took that name from the renamed column:
//
//	INSERT INTO log WITH c AS (SELECT v FROM u) SELECT v FROM c
//
// becomes "WITH c AS (SELECT w FROM u) SELECT v FROM c", which then fails to
// re-resolve (renameTestSchema): "error in trigger tr after rename: no such
// column: v". With "SELECT v AS v" or "c(v)" the CTE keeps the name and the
// rename goes through. The text rewrite cannot tell the two "v"s apart, so each
// reference is resolved here against the parsed body, scope by scope, as
// lookupName (resolve.c) does.
type derivedRename struct {
	// need: a FROM item somewhere in the body is a derived table that may
	// expose the name, so a reference can bind to it, or joins on the name.
	need bool
	// ok: every reference was attributed. False for anything not modelled.
	ok bool
	// refs spans every reference to the name; skip, those that do not name
	// the renamed column.
	refs, skip []byteSpan
}

// drItem is a FROM item as a reference sees it.
type drItem struct {
	name    string // what a qualifier matches: the alias, else the table name
	table   string // a base table; "" for a derived table
	has     bool   // it has a column of the name
	unknown bool   // its columns cannot be known here
	// using: it joins the items before it on the name, by USING or NATURAL
	// (lookupName's isUsing); right and full say how.
	using, right, full bool
	// hidden: a member of a parenthesized join C nests into an SF_NestedFrom
	// subquery. While renaming, that subquery names its columns without their
	// tables (selectExpander), so no reference reaches a member by a bare name
	// or the member's own name; group is the subquery's alias.
	hidden bool
	group  string
	// nested: hidden, as the SELECT's FROM tree (SelectStmt.cFrom) places
	// it, so a bare name or its own name never reaches it; exposes: its
	// group's own list joins on the name by USING, which the subquery
	// exposes bare (selectExpander's "..name" entry).
	nested, exposes bool
	// innerUsing: it joins on the name inside its group, which groupLists
	// checks.
	innerUsing bool
}

// drScope is a name context: one SELECT's FROM items, or a DML step's.
type drScope struct {
	items []drItem
	sel   *SelectStmt // whose result aliases a name can bind to; nil for a DML step
	// ueList: the clause being resolved sees sel's result aliases (NC_UEList),
	// as every clause but the result list does.
	ueList bool
	outer  *drScope
}

type drWith struct {
	ctes  []CTEDef
	outer *drWith
}

func (w *drWith) find(name string) (*CTEDef, *drWith) {
	for ; w != nil; w = w.outer {
		for i := range w.ctes {
			if equalFoldName(w.ctes[i].Name, name) {
				return &w.ctes[i], w
			}
		}
	}
	return nil, nil
}

type drWalk struct {
	tbl, old  string
	trigTable string // "" for a view
	hasCol    func(table, col string) bool
	view      func(name string) *viewMeta
	// inView counts the stored views being expanded: their parse is not this
	// one, so their references have no span here.
	inView  int
	spans   []byteSpan
	aliases []byteSpan   // parser.aliasSpans: names the rewrite never edits
	ends    map[int]bool // where each attributed reference ends
	res     derivedRename
	// standIn holds the items of each stand-in's span (FromItem.NestedGroupSpan).
	standIn map[*FromItem][]drItem
	// frozen counts the clauses being walked that C's rename walk never
	// reaches: a reference there is never renamed.
	frozen int
	// cte is the CTE body being resolved on its own (renameWalkWith), nil
	// outside one.
	cte *drCTE
	// text is the object's SQL; quoted, that the reference being resolved
	// is written in double quotes.
	text   string
	quoted bool
	// newName is the renamed column's new name. A walk probing another name
	// (probe) sees the renamed table's columns as they stood before the
	// rename, renamed among them.
	newName, renamed string
	// probe, on such a walk, records whether each reference to its name
	// resolves; miss, that the one being resolved found nothing.
	probe map[int]drOutcome
	miss  bool
	// bodies holds each CTE body's resolution on its own (drBody). trouble
	// holds, by its first CTE, each WITH clause with a body where C's walk
	// stops or may stop; loose, that one stopped where no body says. cteRefs
	// are the references in CTE bodies, settled once every clause is known
	// (settleCTERefs).
	bodies  map[*CTEDef]*drBody
	trouble map[*CTEDef]bool
	loose   bool
	cteRefs []drCTERef
	// qual, for a table rename, is the renamed table's name: the walk places
	// the references it qualifies in CTE bodies (renameTableCTESkips).
	// unplaced: such a reference, or a FROM item naming the table in a body
	// whose expansion may fail, is one this walk cannot place.
	qual     string
	unplaced bool
}

// drCTE is one CTE body resolved by renameWalkWith: unused, when no FROM item
// in the object names it; expanded, when the object's own resolution
// expands it, so it resolves. stopped and unsure: a body before it in its
// WITH clause stops C's walk, or may.
type drCTE struct {
	unused, expanded bool
	body             *drBody
	clause           *CTEDef
	stopped, unsure  bool
}

// triggerDerivedRename is renameDerivedAttribution for a trigger.
func triggerDerivedRename(tr *triggerMeta, tblName, oldName, newName string, hasCol func(table, col string) bool, views func(string) *viewMeta) derivedRename {
	return renameDerivedAttribution(tr.sql, false, tblName, oldName, newName, hasCol, views)
}

// renameDerivedAttribution resolves every reference to tblName's column oldName,
// renamed newName, in a stored trigger or view. hasCol answers for every other
// table; tblName has the column by construction, before or after the rename
// lands. views finds a view by name, as the schema stood before the rename.
func renameDerivedAttribution(sqlText string, view bool, tblName, oldName, newName string, hasCol func(table, col string) bool, views func(string) *viewMeta) derivedRename {
	d := &drWalk{tbl: tblName, old: oldName, newName: newName, hasCol: hasCol, view: views, ends: map[int]bool{}, text: sqlText}
	d.res.ok = true
	if !d.object(sqlText, view) {
		return derivedRename{}
	}
	d.settleCTERefs()
	d.complete(sqlText)
	return d.res
}

// object parses a stored view or trigger and walks it; false when it does
// not parse.
func (d *drWalk) object(sqlText string, view bool) bool {
	if view {
		st, err := parseCreateViewSpans(sqlText, &d.spans, &d.aliases)
		if err != nil || st.selectStmt == nil {
			return false
		}
		d.selectStmt(st.selectStmt, nil, nil)
		return true
	}
	st, err := parseCreateTriggerSpans(sqlText, &d.spans, &d.aliases)
	if err != nil {
		return false
	}
	d.trigTable = st.table
	// "UPDATE OF" names the trigger's own table's columns (alter.c:1662).
	if !equalFoldName(st.table, d.tbl) && containsFoldName(st.updateCols, d.old) {
		d.res.ok = false
	}
	d.expr(st.when, nil, nil)
	for _, bs := range st.body {
		d.step(bs)
	}
	return true
}

// resultAliases reports whether s's own result list names a column name with
// an alias.
func resultAliases(s *SelectStmt, name string) bool {
	for _, c := range s.Columns {
		if c.HasAlias && equalFoldName(c.Alias, name) {
			return true
		}
	}
	return false
}

func containsFoldName(names []string, name string) bool {
	for _, n := range names {
		if equalFoldName(n, name) {
			return true
		}
	}
	return false
}

// step resolves one trigger step the way renameResolveTrigger (alter.c) does:
// a step's SELECT on its own, an UPDATE's or DELETE's expressions against its
// target and FROM items. The column names a step writes are the target's,
// renamed only when the target is the renamed table (alter.c:1652); the text
// rewrite renames them all, so another target naming the column is left to
// the caller's decline.
func (d *drWalk) step(bs triggerBodyStmt) {
	switch {
	case bs.insert != nil:
		st := bs.insert
		if len(st.ownCTEs) > 0 {
			d.res.ok = false
		}
		if !equalFoldName(st.table, d.tbl) && (containsFoldName(st.cols, d.old) || upsertNamesColumn(st.upsert, d.old)) {
			d.res.ok = false
		}
		w := d.with(st.ctes, nil, drExpanded(st.ctes, func(name string) bool {
			return len(st.rows) > 0 || st.upsert != nil || drCTEUsed(st.selectStmt, name)
		}))
		for _, row := range st.rows {
			for _, e := range row {
				d.expr(e, nil, w)
			}
		}
		d.selectStmt(st.selectStmt, nil, w)
	case bs.update != nil:
		st := bs.update
		if !equalFoldName(st.table, d.tbl) {
			for _, a := range st.sets {
				if equalFoldName(a.col, d.old) {
					d.res.ok = false
				}
			}
		}
		w := d.with(st.ctes, nil, nil)
		sc := &drScope{items: []drItem{d.tableItem(st.table, st.alias, 0)}}
		sc.items = append(sc.items, d.fromItems(st.from, nil, w)...)
		if pendingUsing(sc.items) {
			d.res.ok = false
		}
		// renameWalkTrigger walks the step's FROM subqueries but not its ON
		// clauses, which renameResolveTrigger resolves on a copy: nothing
		// there is renamed. A group's own ONs are its subquery's, resolved
		// inside no enclosing names.
		for i, it := range st.from {
			if sc.items[i+1].hidden {
				if g, first := groupScope(st.from, sc.items[1:], i, nil); !first {
					if g != nil {
						d.expr(it.On, g, w)
					}
					continue
				}
			}
			d.frozen++
			d.expr(it.On, sc, w)
			d.frozen--
		}
		for _, a := range st.sets {
			d.expr(a.expr, sc, w)
		}
		d.expr(st.where, sc, w)
	case bs.delete != nil:
		st := bs.delete
		w := d.with(st.ctes, nil, nil)
		d.expr(st.where, &drScope{items: []drItem{d.tableItem(st.table, st.alias, 0)}}, w)
	case bs.sel != nil:
		d.selectStmt(bs.sel, nil, nil)
	}
}

func upsertNamesColumn(u *upsertClause, name string) bool {
	for ; u != nil; u = u.next {
		if containsFoldName(u.targetCols, name) {
			return true
		}
		for _, a := range u.sets {
			if equalFoldName(a.col, name) {
				return true
			}
		}
	}
	return false
}

// with pushes a WITH clause and resolves each CTE body as renameWalkWith
// (alter.c) does: on its own, outside any enclosing query, one after the
// other, so a body that fails to resolve stops the resolution of every body
// after it (drBody). used reports whether the object's own resolution expands
// a CTE; nil when that is not known.
func (d *drWalk) with(ctes []CTEDef, outer *drWith, used func(name string) bool) *drWith {
	if len(ctes) == 0 {
		return outer
	}
	w := &drWith{ctes: ctes, outer: outer}
	if d.probe != nil {
		for i := range ctes {
			d.selectStmt(ctes[i].Select, nil, w)
		}
		return w
	}
	var stopped, unsure bool
	for i := range ctes {
		expanded := used != nil && used(ctes[i].Name) && (d.cte == nil || d.cte.expanded)
		b := d.bodyStatus(&ctes[i], w)
		prev := d.cte
		d.cte = &drCTE{unused: used != nil && !expanded, expanded: expanded, body: b, clause: &ctes[0], stopped: stopped, unsure: unsure}
		if d.qual != "" && b.early && !expanded {
			var names []string
			collectSelectTables(ctes[i].Select, &names)
			d.unplaced = d.unplaced || containsFoldName(names, d.qual)
		}
		d.selectStmt(ctes[i].Select, nil, w)
		d.cte = prev
		may := b.blind || !expanded && b.unsure >= 0
		stopped = stopped || b.stops
		unsure = unsure || may
		if b.stops || may {
			if d.trouble == nil {
				d.trouble = map[*CTEDef]bool{}
			}
			d.trouble[&ctes[0]] = true
		}
	}
	return w
}

// drCTEUsed reports whether a FROM item anywhere in s names the CTE name.
func drCTEUsed(s *SelectStmt, name string) bool {
	if s == nil {
		return false
	}
	own, other := nfCTEUses(s, name)
	return own+other > 0
}

func (d *drWalk) selectStmt(s *SelectStmt, outer *drScope, w *drWith) {
	if s == nil {
		return
	}
	if len(s.CTEs) > 0 {
		outside := *s
		outside.CTEs = nil
		w = d.with(s.CTEs, w, drExpanded(s.CTEs, func(name string) bool { return drCTEUsed(&outside, name) }))
	}
	compound := len(s.Compound) > 0
	sc := d.core(s, outer, w, !compound)
	if compound {
		arms, scopes := []*SelectStmt{s}, []*drScope{sc}
		for _, arm := range s.Compound {
			arms, scopes = append(arms, arm.Stmt), append(scopes, d.core(arm.Stmt, outer, w, false))
		}
		for _, o := range s.OrderBy {
			t := skipCollateAndLikely(o.Expr)
			c, ok := t.(ColumnExpr)
			if ok && equalFoldName(c.Name, d.old) {
				d.attribute(c, func() (bool, bool) { return d.compoundTerm(c, arms, scopes, w) })
				continue
			}
			refs, ok := d.termRefs(t)
			if !ok || len(refs) == 0 {
				d.expr(o.Expr, nil, w)
				continue
			}
			d.compoundExprTerm(t, refs, arms, scopes, w)
		}
	}
	d.expr(s.LimitParam, nil, w)
	d.expr(s.OffsetParam, nil, w)
}

// core resolves one SELECT in resolveSelectStep's order: its FROM subqueries
// against the enclosing query, the result list against its FROM items, then
// every other clause seeing the result aliases too.
func (d *drWalk) core(s *SelectStmt, outer *drScope, w *drWith, ownOrder bool) *drScope {
	if s == nil {
		return &drScope{}
	}
	sc := &drScope{sel: s, outer: outer, items: d.fromItems(s.From, outer, w)}
	on := d.groupLists(s, sc.items, outer)
	if on == nil && pendingUsing(sc.items) {
		d.res.ok = false
	}
	for _, c := range s.Columns {
		if !c.Star {
			d.expr(c.Expr, sc, w)
		} else if c.StarQualifier != "" {
			d.qualified(c.StarQualifier, c.authRef)
		}
	}
	sc.ueList = true
	for i, it := range s.From {
		if on != nil {
			g := on[&s.From[i]]
			if g == nil {
				g = sc
			}
			d.expr(it.On, g, w)
			if !sc.items[i].hidden {
				for _, a := range it.TableFuncArgs {
					d.expr(a, g, w)
				}
			}
			d.spanOns(it.NestedGroupSpan, on, w)
			continue
		}
		if sc.items[i].hidden {
			// A group's first member carries how the group joins what precedes
			// it; any other member's ON is the nested subquery's own. One
			// nested deeper is not modelled, and complete fails it.
			if g, first := groupScope(s.From, sc.items, i, outer); first {
				d.expr(it.On, sc, w)
			} else if g != nil {
				d.expr(it.On, g, w)
			}
			continue
		}
		d.expr(it.On, sc, w)
		for _, a := range it.TableFuncArgs {
			d.expr(a, sc, w)
		}
	}
	d.expr(s.Where, sc, w)
	for _, g := range s.GroupBy {
		d.expr(g, sc, w)
	}
	d.expr(s.Having, sc, w)
	for _, nw := range s.Windows {
		d.window(nw.Spec, sc, w)
	}
	if !ownOrder {
		return sc
	}
	for _, o := range s.OrderBy {
		// An ORDER BY term that names a result column binds to it first
		// (resolveOrderGroupBy's resolveAsName, under a COLLATE only: a
		// likely() is not peeled until it is resolved).
		inner, _ := skipCollateOnly(o.Expr)
		if c, ok := inner.(ColumnExpr); ok && c.Qualifier == "" && c.Schema == "" && equalFoldName(c.Name, d.old) {
			if named, ok := d.resultNamed(s, w); named || !ok {
				d.attribute(c, func() (bool, bool) { return false, ok })
				continue
			}
		}
		d.expr(o.Expr, sc, w)
	}
	return sc
}

// compoundTerm is resolveCompoundOrderBy (resolve.c) for an ORDER BY term
// naming the column: each arm from the left, the term matches an alias or a
// "*"-expanded name of its result list (resolveAsName), which renames nothing,
// or resolves against the arm's own FROM items alone to the column one of its
// result expressions reads (resolveOrderByTermToExprList), and is bound there.
func (d *drWalk) compoundTerm(c ColumnExpr, arms []*SelectStmt, scopes []*drScope, w *drWith) (rename, ok bool) {
	if c.Schema != "" || d.trigTable != "" && (equalFoldName(c.Qualifier, "new") || equalFoldName(c.Qualifier, "old")) {
		return false, false
	}
	for i, arm := range arms {
		if c.Qualifier == "" {
			named, ok := d.resultNamed(arm, w)
			if !ok {
				return false, false
			}
			if named {
				return false, true
			}
		}
		sc := &drScope{items: scopes[i].items}
		it, _, ok := d.lookup(c, sc)
		if !ok {
			return false, false
		}
		if it == nil {
			// A double-quoted name nothing here holds is a string.
			if c.Qualifier != "" || c.FallbackLiteral == nil {
				continue
			}
			if c.FallbackLiteral.Typ != Text {
				return false, false
			}
			switch d.armCompare(arm, LiteralExpr{Val: *c.FallbackLiteral}, d.armItems(arm, scopes[i].items, w)) {
			case triYes:
				d.quotedString()
				return false, false
			case triUnknown:
				return false, false
			}
			continue
		}
		for _, rc := range arm.Columns {
			if rc.Star {
				continue
			}
			e, _ := skipCollateOnly(rc.Expr)
			ce, isCol := e.(ColumnExpr)
			switch {
			case !isCol:
			case isRowidAliasName(ce.Name):
				return false, false // the same column as an INTEGER PRIMARY KEY, perhaps
			case equalFoldName(ce.Name, d.old):
				x, _, ok := d.lookup(ce, sc)
				if !ok {
					return false, false
				}
				if x == it {
					return d.bind(*it)
				}
			}
		}
	}
	return false, false
}

// compoundExprTerm is resolveOrderByTermToExprList (resolve.c) for a
// compound's ORDER BY term that is an expression: each arm from the left, the
// term is resolved against the arm's own FROM items and its result aliases,
// and bound there when sqlite3ExprCompare finds it equal to one of the arm's
// result expressions. An arm that leaves a name unresolved does not match.
// refs are the term's references to the name.
func (d *drWalk) compoundExprTerm(t Expr, refs []ColumnExpr, arms []*SelectStmt, scopes []*drScope, w *drWith) {
	var bound map[int32]*drItem
	found, ok := false, true
	for i := 0; i < len(arms) && !found && ok; i++ {
		bound, found, ok = d.armMatch(t, arms[i], d.armItems(arms[i], scopes[i].items, w))
	}
	for _, r := range refs {
		d.attribute(r, func() (bool, bool) {
			if !found || !ok {
				return false, false
			}
			if it := bound[r.authRef]; it != nil {
				return d.bind(*it)
			}
			d.quotedString()
			return false, false
		})
	}
}

// quotedString declines a reference that is the string a double-quoted name
// spells in the arm the term matches. C's renameFixQuotes rewrites it in
// single quotes, but the quotefix pass here resolves a compound's ORDER BY
// against every arm's names at once, which keep it double-quoted.
func (d *drWalk) quotedString() {
	d.res.need = true
}

// drArmItems gives an arm's FROM items as a reference to a name sees them,
// and the walk that resolves that name.
type drArmItems func(name string) (*drWalk, []drItem)

// armItems is drArmItems for arm, whose items for the name are items. Another
// name's are built by a walk of its own.
func (d *drWalk) armItems(arm *SelectStmt, items []drItem, w *drWith) drArmItems {
	type named struct {
		o     *drWalk
		items []drItem
	}
	var other []named
	return func(name string) (*drWalk, []drItem) {
		if equalFoldName(name, d.old) {
			return d, items
		}
		for _, n := range other {
			if equalFoldName(n.o.old, name) {
				return n.o, n.items
			}
		}
		o := &drWalk{old: name, trigTable: d.trigTable, hasCol: d.hasCol, view: d.view, ends: map[int]bool{}}
		n := named{o, o.fromItems(arm.From, nil, w)}
		other = append(other, n)
		return n.o, n.items
	}
}

// armMatch resolves t's references in one arm and compares t with its result
// list, binding each reference to the name by its authRef: to its FROM item,
// or to nil where it is a string. ok is false when that cannot be told.
func (d *drWalk) armMatch(t Expr, arm *SelectStmt, items drArmItems) (bound map[int32]*drItem, found, ok bool) {
	bound = map[int32]*drItem{}
	unresolved := false
	ok = sameTermColumns(t, func(r ColumnExpr) bool {
		o, its := items(r.Name)
		it, alias, ok := o.lookup(r, &drScope{items: its, sel: arm, ueList: true})
		switch {
		case !ok || alias || it != nil && !o.plainColumn(r, it, its):
			return false
		case it != nil:
		case r.Qualifier != "" || r.FallbackLiteral == nil:
			unresolved = true
		case r.FallbackLiteral.Typ != Text:
			return false
		}
		if equalFoldName(r.Name, d.old) {
			bound[r.authRef] = it
		}
		return true
	})
	if unresolved {
		return bound, false, true
	}
	if !ok {
		return nil, false, false
	}
	switch d.armCompare(arm, t, items) {
	case triYes:
		return bound, true, true
	case triUnknown:
		return nil, false, false
	}
	return bound, false, true
}

// armCompare is sqlite3ExprCompare of the resolved term t with each of arm's
// result expressions: triYes when one is equal, whichever is the first.
func (d *drWalk) armCompare(arm *SelectStmt, t Expr, items drArmItems) tri {
	res := triNo
	for _, rc := range arm.Columns {
		if rc.Star {
			continue
		}
		e := rc.Expr
		for {
			c, ok := e.(CollateExpr)
			if !ok {
				break
			}
			e = c.X
		}
		switch d.sameTerm(e, t, arm, items) {
		case triYes:
			return triYes
		case triUnknown:
			res = triUnknown
		}
	}
	return res
}

// plainColumn reports whether c, resolved to it, is a TK_COLUMN of one FROM
// item, which sqlite3ExprCompare compares by its cursor and column: not a
// coalesce of a FULL JOIN's USING column, nor a nested FROM's.
func (d *drWalk) plainColumn(c ColumnExpr, it *drItem, items []drItem) bool {
	in := false
	for i := range items {
		x := &items[i]
		in = in || x == it
		if c.Qualifier == "" && x.has && x.using && (x.right || x.full) {
			return false
		}
	}
	return in && !it.hidden
}

// termRefs collects the references to the name in an ORDER BY term, reporting
// false for any node sameTerm does not compare or a reference that cannot be
// attributed.
func (d *drWalk) termRefs(e Expr) ([]ColumnExpr, bool) {
	var refs []ColumnExpr
	ok := sameTermColumns(e, func(x ColumnExpr) bool {
		if d.trigTable != "" && (equalFoldName(x.Qualifier, "new") || equalFoldName(x.Qualifier, "old")) {
			return false
		}
		if !equalFoldName(x.Name, d.old) {
			return true
		}
		if isRowidAliasName(x.Name) || x.authRef <= 0 || x.FallbackLiteral != nil && x.FallbackLiteral.Typ != Text {
			return false
		}
		refs = append(refs, x)
		return true
	})
	return refs, ok
}

// sameTerm is sqlite3ExprCompare (expr.c) of a result expression a of arm with
// the resolved ORDER BY term b. It answers triNo only where C's comparison
// certainly differs.
func (d *drWalk) sameTerm(a, b Expr, arm *SelectStmt, items drArmItems) tri {
	return exprCompareTri(a, b, func(x, y Expr) tri {
		// What each reference resolves to in the arm: the result's in its
		// FROM items alone, the term's with the result aliases too.
		var at, bt *drItem
		var ac, bc ColumnExpr
		var aCol, bCol bool
		if ac, aCol = x.(ColumnExpr); aCol {
			o, its := items(ac.Name)
			it, _, ok := o.lookup(ac, &drScope{items: its})
			if !ok || it != nil && !o.plainColumn(ac, it, its) {
				return triUnknown
			}
			at = it
		}
		if bc, bCol = y.(ColumnExpr); bCol {
			o, its := items(bc.Name)
			it, _, ok := o.lookup(bc, &drScope{items: its, sel: arm, ueList: true})
			if !ok {
				return triUnknown
			}
			bt = it
		}
		switch {
		case !bCol:
			// Unresolved here, the result's name may be a string.
			if at != nil {
				return triNo
			}
			return triUnknown
		case bt == nil:
			// The term's name is the string it spells.
			if bc.FallbackLiteral == nil {
				return triUnknown
			}
			s := LiteralExpr{Val: *bc.FallbackLiteral}
			if !aCol {
				return exprCompareTri(x, s, nil)
			}
			if at != nil {
				return triNo
			}
			return triUnknown
		case !aCol:
			return triNo
		case !equalFoldName(ac.Name, bc.Name):
			if isRowidAliasName(ac.Name) || isRowidAliasName(bc.Name) {
				return triUnknown // an INTEGER PRIMARY KEY is the rowid
			}
			return triNo
		case at == nil:
			return triUnknown
		}
		return triOf(at == bt)
	})
}

// resultNamed is resolveAsName (resolve.c): whether s's result list names a
// column the name, by an alias or a "*" expanding to it.
func (d *drWalk) resultNamed(s *SelectStmt, w *drWith) (named, ok bool) {
	for _, c := range s.Columns {
		if !c.Star {
			if c.HasAlias && equalFoldName(c.Alias, d.old) {
				return true, true
			}
			continue
		}
		for _, it := range s.From {
			if !starOver(c, it) {
				continue
			}
			src := d.itemOutputs(it, w, 1)
			if src.unknown {
				return false, false
			}
			if src.has {
				return true, true
			}
		}
	}
	return false, true
}

func starOver(c SelectColumn, it FromItem) bool {
	return c.StarQualifier == "" || equalFoldName(c.StarQualifier, it.Alias) || it.Alias == "" && equalFoldName(c.StarQualifier, it.Table)
}

func (d *drWalk) fromItems(from []FromItem, outer *drScope, w *drWith) []drItem {
	var items []drItem
	for i := range from {
		it := &from[i]
		name := it.Alias
		if name == "" && it.Subquery == nil {
			name = it.Table
		}
		var item drItem
		derived := false
		switch {
		case it.NestedGroupSpan != nil:
			// An aliased group inside a group, a subquery of its members'
			// columns (groupLists).
			span := d.fromItems(it.NestedGroupSpan, outer, w)
			if d.standIn == nil {
				d.standIn = map[*FromItem][]drItem{}
			}
			d.standIn[it] = span
			item, derived = drItem{has: anyHas(span), unknown: anyUnknown(span)}, true
		case it.Subquery != nil:
			d.selectStmt(it.Subquery, outer, w)
			item, derived = d.outputs(it.Subquery, w, 0), true
		case it.TableFunc || len(it.TableFuncArgs) > 0:
			item = drItem{unknown: true}
		default:
			if cte, cw := w.find(it.Table); cte != nil && it.Schema == "" {
				item, derived = d.cteOutputs(cte, cw, 0), true
				break
			}
			item = d.tableItem(it.Table, it.Alias, 0)
		}
		item.name = name
		item.hidden, item.group = it.GroupRebuildID != 0, it.GroupAlias
		if (derived || item.hidden) && (item.has || item.unknown) {
			d.res.need = true
		}
		using := containsFoldName(it.Using, d.old)
		if len(items) > 0 && (using || it.Natural && item.has && anyHas(items)) {
			d.res.need = true
			item.using = true
			item.right, item.full = it.Join == JoinRight || it.Join == JoinFull, it.Join == JoinFull
		}
		// C never renames a USING list (renameColumnExprCb edits column
		// references only), so the re-check after the rename finds the name
		// on both sides or fails (sqlite3ProcessJoin). Which item a reference
		// binds to must be known. Inside a group, groupLists checks it
		// against the group's own list.
		item.innerUsing = item.using && item.hidden && from[len(items)-1].GroupRebuildID == it.GroupRebuildID
		if using && !item.innerUsing && !usingKnown(items, item) {
			d.res.ok = false
		}
		items = append(items, item)
	}
	return items
}

// groupLists places each FROM item of s as C's parser nests it: for each, the
// name context of the nested FROM list whose join it carries (absent for s's
// own list), each list seeing its own items and s's enclosing names, with a
// group inside it seen through its alias and USING columns only. An aliased
// group inside a group is a stand-in (FromItem.NestedGroupSpan) whose span
// holds its members. It marks items nested, and the attribution fails on a
// USING of the name inside a group that cannot be checked. nil when s has no
// group or its tree is not the FROM items'.
func (d *drWalk) groupLists(s *SelectStmt, items []drItem, outer *drScope) map[*FromItem]*drScope {
	if !cFromHasNested(s.cFrom) || len(items) != len(s.From) {
		return nil
	}
	// Each leaf by cID: its FromItem, its item, and the index in s.From of
	// the item holding it.
	type leafInfo struct {
		from *FromItem
		item drItem
		top  int
	}
	leafOf := map[int]leafInfo{}
	type standIn struct {
		from *FromItem
		cids []int
	}
	var standIns []standIn
	var collect func(from []FromItem, its []drItem, top int) ([]int, bool)
	collect = func(from []FromItem, its []drItem, top int) ([]int, bool) {
		var cids []int
		for j := range from {
			t := top
			if t < 0 {
				t = j
			}
			if span := from[j].NestedGroupSpan; span != nil {
				sub, ok := d.standIn[&from[j]]
				if !ok || len(sub) != len(span) {
					return nil, false
				}
				c, ok := collect(span, sub, t)
				if !ok {
					return nil, false
				}
				standIns = append(standIns, standIn{&from[j], c})
				cids = append(cids, c...)
				continue
			}
			if from[j].cID == 0 {
				return nil, false
			}
			leafOf[from[j].cID] = leafInfo{&from[j], its[j], t}
			cids = append(cids, from[j].cID)
		}
		return cids, true
	}
	if _, ok := collect(s.From, items, -1); !ok {
		return nil
	}
	var leaves func(n cSrcNode, out []int) []int
	leaves = func(n cSrcNode, out []int) []int {
		if n.leaf != 0 {
			return append(out, n.leaf)
		}
		for _, c := range n.sub {
			out = leaves(c, out)
		}
		return out
	}
	// carrier is the FromItem holding how a node joins the nodes before it:
	// a leaf's own, an aliased group's stand-in, else its first leaf's.
	carrier := func(n cSrcNode, cids []int) *FromItem {
		if n.leaf == 0 {
			for _, si := range standIns {
				if slices.Equal(si.cids, cids) {
					return si.from
				}
			}
		}
		return leafOf[cids[0]].from
	}
	on := map[*FromItem]*drScope{}
	ok := true
	// joins reports whether the node carried by it, of members, joins the
	// nodes before it in its list (prev) on the name.
	joins := func(it *FromItem, members, prev []drItem) bool {
		if containsFoldName(it.Using, d.old) {
			return true
		}
		if !it.Natural || !anyHas(members) && !anyUnknown(members) || !anyHas(prev) && !anyUnknown(prev) {
			return false
		}
		if anyUnknown(members) || anyUnknown(prev) {
			ok = false
		}
		return true
	}
	// list returns the items of a nested list as its own subquery sees them,
	// and whether the list joins on the name by USING.
	var list func(nodes []cSrcNode) ([]drItem, bool)
	list = func(nodes []cSrcNode) ([]drItem, bool) {
		var out []drItem
		exposes := false
		sc := &drScope{outer: outer}
		for k, n := range nodes {
			ls := leaves(n, nil)
			for _, c := range ls {
				if _, known := leafOf[c]; !known {
					ok = false
				}
			}
			if len(ls) == 0 || !ok {
				ok = false
				return nil, false
			}
			var members []drItem
			var inner bool
			if n.leaf == 0 {
				sub, joined := list(n.sub)
				if !ok {
					return nil, false
				}
				// The group's own scope keeps its members as they are.
				members, inner = append([]drItem(nil), sub...), joined
				for m := range members {
					members[m].hidden, members[m].nested, members[m].exposes = true, true, false
					members[m].group = ""
					if n.hasAlias {
						members[m].group = n.alias
					}
				}
				members[0].exposes = inner
			} else {
				members = []drItem{leafOf[n.leaf].item}
				members[0].hidden, members[0].nested, members[0].exposes, members[0].group = false, false, false, ""
			}
			members[0].using, members[0].right, members[0].full = false, false, false
			if k > 0 {
				it := carrier(n, ls)
				on[it] = sc
				if joins(it, members, out) {
					members[0].using = true
					members[0].right, members[0].full = it.Join == JoinRight || it.Join == JoinFull, it.Join == JoinFull
					exposes = true
					if !usingKnown(out, members[0]) {
						ok = false
					}
				}
			}
			out = append(out, members...)
		}
		sc.items = out
		return out, exposes
	}
	for _, n := range s.cFrom {
		if n.leaf != 0 {
			continue
		}
		members, exposes := list(n.sub)
		if !ok {
			break
		}
		ls := leaves(n, nil)
		if len(ls) != len(members) {
			ok = false
			break
		}
		for m, c := range ls {
			i := leafOf[c].top
			if !items[i].hidden {
				ok = false
				break
			}
			items[i].nested = true
			if m == 0 {
				items[i].exposes = exposes
			}
		}
	}
	if !ok {
		d.res.ok = false
		for i := range items {
			items[i].nested, items[i].exposes = false, false
		}
		return nil
	}
	for i := range items {
		if items[i].hidden && !items[i].nested {
			d.res.ok = false
			return nil
		}
	}
	return on
}

// spanOns resolves the ONs of a stand-in's members, each in the list
// groupLists placed it in.
func (d *drWalk) spanOns(span []FromItem, on map[*FromItem]*drScope, w *drWith) {
	for j := range span {
		it := &span[j]
		if g := on[it]; g != nil {
			d.expr(it.On, g, w)
		} else if it.On != nil || len(it.TableFuncArgs) > 0 {
			d.res.ok = false
		}
		d.spanOns(it.NestedGroupSpan, on, w)
	}
}

func anyUnknown(items []drItem) bool {
	for _, it := range items {
		if it.unknown {
			return true
		}
	}
	return false
}

// pendingUsing reports an item fromItems left to groupLists: a USING or
// NATURAL join on the name inside a group.
func pendingUsing(items []drItem) bool {
	for _, it := range items {
		if it.innerUsing {
			return true
		}
	}
	return false
}

// groupScope is the name context of the nested subquery from[i] is a member
// of, one layer deep: its members, seen by their own names, inside the FROM's
// enclosing names. first reports that from[i] starts the group.
func groupScope(from []FromItem, items []drItem, i int, outer *drScope) (sc *drScope, first bool) {
	id := from[i].GroupRebuildID
	lo, hi := i, i
	for lo > 0 && from[lo-1].GroupRebuildID == id {
		lo--
	}
	for hi+1 < len(from) && from[hi+1].GroupRebuildID == id {
		hi++
	}
	if i == lo {
		return nil, true
	}
	members := append([]drItem(nil), items[lo:hi+1]...)
	for k := lo; k <= hi; k++ {
		if from[k].NestFromWrapDepth != 1 || from[k].NestedGroupSpan != nil {
			return nil, false
		}
		members[k-lo].hidden, members[k-lo].group = false, ""
	}
	members[0].using, members[0].right, members[0].full = false, false, false
	return &drScope{items: members, outer: outer}, false
}

func anyHas(items []drItem) bool {
	for _, it := range items {
		if it.has {
			return true
		}
	}
	return false
}

// usingKnown reports whether it and every item before it expose columns this
// walk can see.
func usingKnown(items []drItem, it drItem) bool {
	if it.unknown || it.hidden {
		return false
	}
	for _, l := range items {
		if l.unknown || l.hidden && l.has {
			return false
		}
	}
	return true
}

// tableItem is a FROM item naming a table, a view, or another object whose
// columns hasCol cannot enumerate.
func (d *drWalk) tableItem(table, alias string, depth int) drItem {
	it := drItem{name: table, table: table}
	if alias != "" {
		it.name = alias
	}
	switch {
	case equalFoldName(table, d.tbl) && d.probe == nil:
		it.has = true
	case equalFoldName(table, d.tbl):
		it.has = equalFoldName(d.old, d.renamed) || !equalFoldName(d.old, d.newName) && d.hasCol(table, d.old)
	case d.hasCol(table, "\x00"):
		it.table, it.unknown = "", true
		if d.view == nil {
			break
		}
		if vm := d.view(table); vm != nil && vm.colNames != nil {
			it.has = containsFoldName(vm.colNames, d.old)
			it.unknown = false
		} else if vm != nil {
			// A view's columns are named as a derived table's
			// (sqlite3ViewGetColumnNames); a reference to one is the view's,
			// never the renamed table's.
			d.inView++
			v := d.outputs(vm.selectStmt, nil, depth+1)
			d.inView--
			it.has, it.unknown = v.has, v.unknown
		}
	default:
		it.has = d.hasCol(table, d.old)
	}
	return it
}

// outputs is a derived table's columns as they bear on the name, as
// sqlite3ColumnsFromExprList names its leftmost arm's result columns: an
// alias, else the referenced column's name as written, else the expression's
// text; and a "*" its sources' columns.
func (d *drWalk) outputs(s *SelectStmt, w *drWith, depth int) drItem {
	if s == nil || depth > 16 || s.ValuesArms > 0 || s.valuesUnnamed {
		return drItem{unknown: true}
	}
	w = &drWith{ctes: s.CTEs, outer: w}
	var out drItem
	for _, c := range s.Columns {
		switch {
		case c.Star && cFromHasNested(s.cFrom):
			// A star's columns over a group are not modelled; a named
			// column is the name whatever FROM holds it.
			out.unknown = true
		case c.Star:
			for _, it := range s.From {
				if !starOver(c, it) {
					continue
				}
				src := d.itemOutputs(it, w, depth+1)
				out.has = out.has || src.has
				out.unknown = out.unknown || src.unknown
			}
		case c.HasAlias:
			if equalFoldName(c.Alias, d.old) {
				out.has = true
			}
		default:
			if ce, ok := skipCollateAndLikely(c.Expr).(ColumnExpr); ok && equalFoldName(ce.Name, d.old) {
				out.has = true
			}
		}
	}
	if out.has {
		out.unknown = false
	}
	return out
}

func (d *drWalk) itemOutputs(it FromItem, w *drWith, depth int) drItem {
	switch {
	case it.Subquery != nil:
		return d.outputs(it.Subquery, w, depth)
	case it.TableFunc || len(it.TableFuncArgs) > 0:
		return drItem{unknown: true}
	}
	if cte, cw := w.find(it.Table); cte != nil && it.Schema == "" {
		return d.cteOutputs(cte, cw, depth)
	}
	ti := d.tableItem(it.Table, "", depth)
	ti.table = ""
	return ti
}

func (d *drWalk) cteOutputs(cte *CTEDef, w *drWith, depth int) drItem {
	if cte.ColNames != nil {
		return drItem{has: containsFoldName(cte.ColNames, d.old)}
	}
	return d.outputs(cte.Select, w, depth)
}

func (d *drWalk) window(spec *WindowSpec, sc *drScope, w *drWith) {
	if spec == nil {
		return
	}
	for _, e := range spec.PartitionBy {
		d.expr(e, sc, w)
	}
	for _, o := range spec.OrderBy {
		d.expr(o.Expr, sc, w)
	}
}

func (d *drWalk) expr(e Expr, sc *drScope, w *drWith) {
	switch x := e.(type) {
	case nil:
		return
	case ColumnExpr:
		if equalFoldName(x.Name, d.old) {
			d.attribute(x, func() (bool, bool) { return d.resolve(x, sc) })
		} else if x.Qualifier != "" {
			d.qualified(x.Qualifier, x.authRef)
		}
		return
	case SubqueryExpr:
		d.selectStmt(x.Stmt, sc, w)
		return
	case ExistsExpr:
		d.selectStmt(x.Stmt, sc, w)
		return
	case InExpr:
		d.selectStmt(x.Sub, sc, w)
	case MatchExpr:
		d.expr(x.X, sc, w)
		d.expr(x.Pattern, sc, w)
	case FuncExpr:
		d.window(x.Over, sc, w)
	}
	walkExprOperands(e, func(o Expr) { d.expr(o, sc, w) })
}

// attribute records the reference c, renamed when resolve says it names the
// renamed column.
func (d *drWalk) attribute(c ColumnExpr, resolve func() (rename, ok bool)) {
	if c.authRef <= 0 || int(c.authRef) > len(d.spans) {
		d.res.ok = false
		return
	}
	sp := d.spans[c.authRef-1]
	if d.ends[sp.end] {
		return
	}
	d.ends[sp.end] = true
	d.quoted = sp.start < len(d.text) && d.text[sp.start] == '"'
	if d.probe != nil {
		d.miss = false
		_, ok := resolve()
		switch {
		case d.miss:
			d.probe[sp.end] = drFails
		case ok:
			d.probe[sp.end] = drResolves
		}
		return
	}
	d.res.refs = append(d.res.refs, sp)
	if d.frozen > 0 {
		// The text rewrite would edit it.
		d.res.need = true
		d.res.skip = append(d.res.skip, sp)
		return
	}
	if c := d.cte; c != nil && c.body != nil {
		d.cteRefs = append(d.cteRefs, c.ref(sp, resolve))
		return
	}
	rename, ok := resolve()
	switch {
	case !ok:
		d.res.ok = false
	case !rename:
		d.res.skip = append(d.res.skip, sp)
	}
}

// resolve is lookupName (resolve.c) for a reference to the name: whether it
// names the renamed table's column, and whether that could be told.
func (d *drWalk) resolve(c ColumnExpr, sc *drScope) (rename, ok bool) {
	if c.Schema != "" {
		return false, false
	}
	if q := c.Qualifier; q != "" && d.trigTable != "" && (equalFoldName(q, "new") || equalFoldName(q, "old")) {
		if sc != nil || d.probe != nil {
			for _, it := range sc.items {
				if equalFoldName(it.name, q) {
					return false, false
				}
			}
		}
		return equalFoldName(d.trigTable, d.tbl), true
	}
	it, alias, ok := d.lookup(c, sc)
	switch {
	case ok && it == nil && !alias && d.probe != nil:
		switch {
		case c.FallbackLiteral != nil:
			return false, true // a string, or TRUE or FALSE
		case isRowidAliasName(c.Name):
			return false, false
		}
		d.miss = true
		return false, true
	case ok && it == nil && !alias && d.cte != nil && d.cte.unused && !d.quoted:
		// No such column, where the body's resolution (drBody) did not say
		// it stops. A double-quoted name would be a string that
		// renameFixQuotes rewrites.
		d.loose = true
		return false, true
	case !ok || it == nil && !alias:
		return false, false
	case alias:
		return false, true // the result alias (resolveAlias)
	}
	return d.bind(*it)
}

// lookup is lookupName's search of the FROM items in reach for a reference to
// the name: the item it binds to, or alias for a result alias, or neither when
// nothing in reach has it; ok is false when that cannot be told.
func (d *drWalk) lookup(c ColumnExpr, sc *drScope) (it *drItem, alias, ok bool) {
	if q := c.Qualifier; q != "" {
		for s := sc; s != nil; s = s.outer {
			for i := range s.items {
				x := &s.items[i]
				if x.hidden {
					if equalFoldName(x.name, q) && !x.nested {
						return nil, false, false
					}
					if x.group != "" && equalFoldName(x.group, q) {
						if g, ok := groupColumn(s.items, x.group); !ok || g != nil {
							return g, false, ok
						}
					}
					continue
				}
				if !equalFoldName(x.name, q) {
					continue
				}
				if x.unknown {
					return nil, false, false
				}
				if x.has {
					return x, false, true
				}
			}
		}
		return nil, false, true
	}
	for s := sc; s != nil; s = s.outer {
		var hit *drItem
		for i := range s.items {
			x := &s.items[i]
			if x.exposes {
				// The group's own column, joined on the name inside it.
				if hit != nil || x.using {
					return nil, false, false
				}
				hit = &drItem{name: x.group, has: true}
				continue
			}
			if x.unknown || x.hidden && x.has && !x.nested {
				return nil, false, false
			}
			if !x.has || x.hidden {
				continue
			}
			switch {
			case hit == nil:
				hit = x
			case !x.using:
				return nil, false, false // ambiguous
			case x.full:
				// A coalesce of both sides (extendFJMatch).
				if equalFoldName(hit.table, d.tbl) || equalFoldName(x.table, d.tbl) {
					return nil, false, false
				}
			case x.right:
				hit = x // a RIGHT JOIN takes the right-most
			}
		}
		if hit != nil {
			return hit, false, true
		}
		if s.ueList && s.sel != nil && resultAliases(s.sel, d.old) {
			return nil, true, true
		}
	}
	return nil, false, true
}

// groupColumn is a reference qualified by a nested FROM's alias: the
// subquery's own column, never a member's, or nil when it has none.
func groupColumn(items []drItem, group string) (*drItem, bool) {
	has := false
	for _, it := range items {
		if it.hidden && equalFoldName(it.group, group) {
			if it.unknown {
				return nil, false
			}
			has = has || it.has
		}
	}
	if !has {
		return nil, true
	}
	return &drItem{name: group, has: true}, true
}

// bind is a reference's attribution to the FROM item it resolves to. One bound
// to a derived table that loses the column fails the re-resolution after the
// rewrite (renameTestSchema).
func (d *drWalk) bind(it drItem) (rename, ok bool) {
	return equalFoldName(it.table, d.tbl), true
}

// complete fails the attribution when a reference it did not reach could still
// be rewritten: a name inside any recorded expression span that it did not
// attribute and that is not an alias.
func (d *drWalk) complete(sqlText string) {
	toks, err := lex(sqlText)
	if err != nil {
		d.res.ok = false
		return
	}
	for i, t := range toks {
		if t.kind != tkIdent || !equalFoldName(t.text, d.old) || spansContain(d.aliases, t.Start) {
			continue
		}
		if i+1 < len(toks) && toks[i+1].kind == tkPunct && toks[i+1].text == "." {
			continue
		}
		if !d.ends[t.End] && spansContain(d.spans, t.Start) {
			d.res.ok = false
		}
	}
}
