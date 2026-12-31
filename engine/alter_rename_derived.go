package engine

import (
	"bytes"
	"math"
)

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
}

// triggerDerivedRename is renameDerivedAttribution for a trigger.
func triggerDerivedRename(tr *triggerMeta, tblName, oldName string, hasCol func(table, col string) bool, views func(string) *viewMeta) derivedRename {
	return renameDerivedAttribution(tr.sql, false, tblName, oldName, hasCol, views)
}

// renameDerivedAttribution resolves every reference to tblName's column oldName
// in a stored trigger or view. hasCol answers for every other table; tblName
// has the column by construction, before or after the rename lands. views
// finds a view by name, as the schema stood before the rename.
func renameDerivedAttribution(sqlText string, view bool, tblName, oldName string, hasCol func(table, col string) bool, views func(string) *viewMeta) derivedRename {
	d := &drWalk{tbl: tblName, old: oldName, hasCol: hasCol, view: views, ends: map[int]bool{}}
	d.res.ok = true
	if view {
		st, err := parseCreateViewSpans(sqlText, &d.spans, &d.aliases)
		if err != nil || st.selectStmt == nil {
			return derivedRename{}
		}
		d.selectStmt(st.selectStmt, nil, nil)
	} else {
		st, err := parseCreateTriggerSpans(sqlText, &d.spans, &d.aliases)
		if err != nil {
			return derivedRename{}
		}
		d.trigTable = st.table
		// "UPDATE OF" names the trigger's own table's columns (alter.c:1662).
		if !equalFoldName(st.table, tblName) && containsFoldName(st.updateCols, oldName) {
			d.res.ok = false
		}
		d.expr(st.when, nil, nil)
		for _, bs := range st.body {
			d.step(bs)
		}
	}
	d.complete(sqlText)
	return d.res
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
		w := d.with(st.ctes, nil)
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
		w := d.with(st.ctes, nil)
		sc := &drScope{items: []drItem{d.tableItem(st.table, st.alias, 0)}}
		sc.items = append(sc.items, d.fromItems(st.from, nil, w)...)
		if pendingUsing(sc.items) {
			d.res.ok = false
		}
		for i, it := range st.from {
			if !sc.items[i+1].hidden {
				d.expr(it.On, sc, w)
			}
		}
		for _, a := range st.sets {
			d.expr(a.expr, sc, w)
		}
		d.expr(st.where, sc, w)
	case bs.delete != nil:
		st := bs.delete
		w := d.with(st.ctes, nil)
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
// (alter.c) does: on its own, outside any enclosing query.
func (d *drWalk) with(ctes []CTEDef, outer *drWith) *drWith {
	if len(ctes) == 0 {
		return outer
	}
	w := &drWith{ctes: ctes, outer: outer}
	for i := range ctes {
		d.selectStmt(ctes[i].Select, nil, w)
	}
	return w
}

func (d *drWalk) selectStmt(s *SelectStmt, outer *drScope, w *drWith) {
	if s == nil {
		return
	}
	w = d.with(s.CTEs, w)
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
			if refs, ok := d.termRefs(t, nil); !ok || len(refs) == 0 {
				d.expr(o.Expr, nil, w)
				continue
			}
			d.compoundExprTerm(t, arms, scopes)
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
		}
	}
	sc.ueList = true
	for i, it := range s.From {
		if on != nil {
			g := on[i]
			if g == nil {
				g = sc
			}
			d.expr(it.On, g, w)
			if !sc.items[i].hidden {
				for _, a := range it.TableFuncArgs {
					d.expr(a, g, w)
				}
			}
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
func (d *drWalk) compoundExprTerm(t Expr, arms []*SelectStmt, scopes []*drScope) {
	refs, _ := d.termRefs(t, nil)
	bound := make(map[int32]*drItem, len(refs))
	found := false
	for i := 0; i < len(arms) && !found; i++ {
		bound, found = d.armMatch(t, refs, arms[i], scopes[i].items, bound)
		if bound == nil {
			break
		}
	}
	for _, r := range refs {
		d.attribute(r, func() (bool, bool) {
			if !found {
				return false, false
			}
			return d.bind(*bound[r.authRef])
		})
	}
}

// armMatch resolves refs in one arm and compares t with its result list. bound
// comes back nil when that cannot be told.
func (d *drWalk) armMatch(t Expr, refs []ColumnExpr, arm *SelectStmt, items []drItem, bound map[int32]*drItem) (map[int32]*drItem, bool) {
	sc := &drScope{items: items, sel: arm, ueList: true}
	for _, r := range refs {
		it, alias, ok := d.lookup(r, sc)
		if !ok || alias || it != nil && !d.plainColumn(r, it, items) {
			return nil, false
		}
		if it == nil {
			return bound, false
		}
		bound[r.authRef] = it
	}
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
		switch d.sameTerm(e, t, items, bound) {
		case triYes:
			return bound, true
		case triUnknown:
			res = triUnknown
		}
	}
	if res == triUnknown {
		return nil, false
	}
	return bound, false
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

// termRefs collects the references in an ORDER BY term, reporting false for
// any node sameTerm does not compare or a reference it cannot resolve.
func (d *drWalk) termRefs(e Expr, refs []ColumnExpr) ([]ColumnExpr, bool) {
	if !sameTermNode(e) {
		return nil, false
	}
	switch x := e.(type) {
	case ColumnExpr:
		if !equalFoldName(x.Name, d.old) || isRowidAliasName(x.Name) || x.FallbackLiteral != nil || x.authRef <= 0 ||
			d.trigTable != "" && (equalFoldName(x.Qualifier, "new") || equalFoldName(x.Qualifier, "old")) {
			return nil, false
		}
		return append(refs, x), true
	case UnaryExpr:
		return d.termRefs(x.X, refs)
	case BinaryExpr:
		refs, ok := d.termRefs(x.L, refs)
		if !ok {
			return nil, false
		}
		return d.termRefs(x.R, refs)
	case CollateExpr:
		return d.termRefs(x.X, refs)
	case FuncExpr:
		for _, a := range x.Args {
			var ok bool
			if refs, ok = d.termRefs(a, refs); !ok {
				return nil, false
			}
		}
	}
	return refs, true
}

// sameTermNode reports whether sameTerm compares e's node: one whose parse is
// C's own node, with no desugaring in between.
func sameTermNode(e Expr) bool {
	switch x := e.(type) {
	case LiteralExpr:
		v := x.Val
		if x.deferredErr != "" || x.aff != affNone || x.materialized || x.coll != "" || v.Subtype != 0 {
			return false
		}
		switch v.Typ {
		case Int:
			return x.tok != "" || v.I >= 0 && v.I <= math.MaxInt32
		case Float:
			return x.tok != ""
		case Text, Null:
			return true
		}
		return false
	case ColumnExpr:
		return x.Schema == ""
	case UnaryExpr:
		return x.Op == "-" || x.Op == "+" || x.Op == "~"
	case BinaryExpr:
		switch x.Op {
		case "+", "-", "*", "/", "%", "||", "&", "|", "<<", ">>":
			return x.row == nil
		}
		return false
	case CollateExpr:
		return true
	case FuncExpr:
		return x.Over == nil && x.Filter == nil && len(x.OrderBy) == 0 && !x.CurrentTimeKw
	}
	return false
}

// sameTerm is sqlite3ExprCompare (expr.c) of a result expression a with the
// resolved ORDER BY term b, whose references bound names. It answers triNo only
// where C's comparison certainly differs.
func (d *drWalk) sameTerm(a, b Expr, items []drItem, bound map[int32]*drItem) tri {
	if !sameTermNode(a) {
		return triUnknown
	}
	ca, aCol := a.(ColumnExpr)
	switch y := b.(type) {
	case ColumnExpr:
		switch {
		case !aCol:
			return triNo
		case !equalFoldName(ca.Name, d.old):
			if isRowidAliasName(ca.Name) {
				return triUnknown // an INTEGER PRIMARY KEY is the rowid
			}
			return triNo
		}
		it, _, ok := d.lookup(ca, &drScope{items: items})
		if !ok || it == nil || !d.plainColumn(ca, it, items) {
			return triUnknown
		}
		if it == bound[y.authRef] {
			return triYes
		}
		return triNo
	case LiteralExpr:
		x, ok := a.(LiteralExpr)
		switch {
		case aCol && ca.FallbackLiteral != nil:
			return triUnknown // a string, if it names no column
		case !ok:
			return triNo
		case x.Val.Typ != y.Val.Typ || (x.tok == "") != (y.tok == ""):
			return triNo
		case x.tok != "":
			return triOf(x.tok == y.tok)
		case x.Val.Typ == Int:
			return triOf(x.Val.I == y.Val.I)
		case x.Val.Typ == Text:
			return triOf(bytes.Equal(x.Val.S, y.Val.S))
		}
		return triYes
	case UnaryExpr:
		x, ok := a.(UnaryExpr)
		if !ok || x.Op != y.Op {
			return triNo
		}
		return d.sameTerm(x.X, y.X, items, bound)
	case BinaryExpr:
		x, ok := a.(BinaryExpr)
		if !ok || x.Op != y.Op {
			return triNo
		}
		return triAnd(d.sameTerm(x.L, y.L, items, bound), d.sameTerm(x.R, y.R, items, bound))
	case CollateExpr:
		x, ok := a.(CollateExpr)
		if !ok || !equalFoldName(x.Name, y.Name) {
			return triNo
		}
		return d.sameTerm(x.X, y.X, items, bound)
	case FuncExpr:
		x, ok := a.(FuncExpr)
		switch {
		case !ok || !equalFoldName(x.Name, y.Name) || x.Distinct != y.Distinct:
			return triNo
		case x.Star != y.Star:
			return triUnknown // count() and count(*) both have no arguments
		case len(x.Args) != len(y.Args):
			return triNo
		}
		res := triYes
		for i := range x.Args {
			res = triAnd(res, d.sameTerm(x.Args[i], y.Args[i], items, bound))
		}
		return res
	}
	return triUnknown
}

func triOf(b bool) tri {
	if b {
		return triYes
	}
	return triNo
}

func triAnd(a, b tri) tri {
	switch {
	case a == triNo || b == triNo:
		return triNo
	case a == triUnknown || b == triUnknown:
		return triUnknown
	}
	return triYes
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
	for _, it := range from {
		name := it.Alias
		if name == "" && it.Subquery == nil {
			name = it.Table
		}
		var item drItem
		derived := false
		switch {
		case it.NestedGroupSpan != nil:
			item = drItem{unknown: true}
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
// name context of the nested FROM list whose join it carries (nil for s's
// own list), each list seeing its own items and s's enclosing names, with a
// group inside it seen through its alias and USING columns only. It marks
// items nested, and the attribution fails on a USING of the name inside a
// group that cannot be checked. nil when s has no group or its tree is not
// the FROM items'.
func (d *drWalk) groupLists(s *SelectStmt, items []drItem, outer *drScope) []*drScope {
	if !cFromHasNested(s.cFrom) || len(items) != len(s.From) {
		return nil
	}
	idx := make(map[int]int, len(s.From))
	for i, it := range s.From {
		if it.cID == 0 || it.NestedGroupSpan != nil {
			return nil
		}
		idx[it.cID] = i
	}
	var leaves func(n cSrcNode, out []int) []int
	leaves = func(n cSrcNode, out []int) []int {
		if n.leaf != 0 {
			if i, ok := idx[n.leaf]; ok {
				return append(out, i)
			}
			return append(out, -1)
		}
		for _, c := range n.sub {
			out = leaves(c, out)
		}
		return out
	}
	on := make([]*drScope, len(items))
	ok := true
	// joins reports whether the node whose first item is i, of members,
	// joins the nodes before it in its list (prev) on the name.
	joins := func(i int, members, prev []drItem) bool {
		it := s.From[i]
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
			if len(ls) == 0 || ls[0] < 0 {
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
				members = []drItem{items[ls[0]]}
				members[0].hidden, members[0].nested, members[0].exposes, members[0].group = false, false, false, ""
			}
			members[0].using, members[0].right, members[0].full = false, false, false
			if k > 0 {
				i := ls[0]
				on[i] = sc
				if joins(i, members, out) {
					it := s.From[i]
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
		for m, i := range ls {
			if i < 0 || !items[i].hidden {
				ok = false
				break
			}
			items[i].nested, items[i].exposes = true, m == 0 && exposes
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
	case equalFoldName(table, d.tbl):
		it.has = true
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
	d.res.refs = append(d.res.refs, sp)
	rename, ok := resolve()
	if !ok {
		d.res.ok = false
	} else if !rename {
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
		if sc != nil {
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
