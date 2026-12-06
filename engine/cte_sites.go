package engine

// cteSingleSite reports that the reference to b being planned is the first of
// b's references C codes: b's statement names it in one place only, in its own
// FROM clauses or in the body of one other CTE that is not AS NOT
// MATERIALIZED. C expands a CTE body once for every reference to it
// (CteUse.nUse, select.c:5767), so that place has as many copies as its
// enclosing CTE has references, all alike; the first one coded materializes
// b, and the others are never coded, as their enclosing CTE is coded once and
// reused. Recompiling a body here counts b's references again (nUse), which
// this does not read.
func cteSingleSite(b *cteBinding) bool {
	if b == nil || b.owner == nil || b.recursive != nil || b.multiSelfRef {
		return false
	}
	main := *b.owner
	main.CTEs = nil
	n, ok := cteRefsIn(&main, b.name)
	if !ok {
		return false
	}
	var encl *cteBinding
	for _, d := range b.owner.CTEs {
		if r33sFoldIdent(d.Name) == r33sFoldIdent(b.name) {
			continue
		}
		k, ok := cteRefsIn(d.Select, b.name)
		if !ok {
			return false
		}
		if k > 0 {
			n += k
			encl = b.frame[r33sFoldIdent(d.Name)]
		}
	}
	if n != 1 {
		return false
	}
	return encl == nil || encl.m10d != cteM10dNo
}

// cteUsedOnce reports that b is not AS MATERIALIZED and its statement
// references it once (CteUse.nUse < 2, select.c:8018), in the statement's own
// clauses: a reference in another CTE's body is expanded once for each
// reference to that CTE.
func cteUsedOnce(b *cteBinding) bool {
	if b == nil || b.owner == nil || b.m10d == cteM10dYes || b.recursive != nil || b.multiSelfRef {
		return false
	}
	main := *b.owner
	main.CTEs = nil
	if n, ok := cteRefsIn(&main, b.name); !ok || n != 1 {
		return false
	}
	for _, d := range b.owner.CTEs {
		if r33sFoldIdent(d.Name) == r33sFoldIdent(b.name) {
			continue
		}
		if k, ok := cteRefsIn(d.Select, b.name); !ok || k != 0 {
			return false
		}
	}
	return true
}

// cteRefsIn counts the FROM items of s and every select inside it that name
// the CTE name; false when a WITH inside s defines that name again.
func cteRefsIn(s *SelectStmt, name string) (int, bool) {
	key := r33sFoldIdent(name)
	n, ok := 0, true
	var from func([]FromItem)
	from = func(items []FromItem) {
		for _, it := range items {
			if it.Subquery == nil && !it.TableFunc && it.Schema == "" && r33sFoldIdent(it.Table) == key {
				n++
			}
			from(it.NestedGroupSpan)
		}
	}
	nfWalkSelects(s, func(sel *SelectStmt) {
		for _, d := range sel.CTEs {
			if r33sFoldIdent(d.Name) == key {
				ok = false
			}
		}
		from(sel.From)
	})
	return n, ok
}

// cteCodedOnce reports that b is a co-routine of an enclosing statement: not
// AS MATERIALIZED, and read once (cteReadOnce).
func cteCodedOnce(b *cteBinding) bool {
	if b == nil || b.owner == nil || b.m10d == cteM10dYes || b.multiSelfRef {
		return false
	}
	return cteReadOnce(b.owner, b.name, 0)
}

// cteReadOnce reports that owner names its CTE name in one place, a FROM
// clause that runs once: owner's own, or that of another of its CTEs' bodies
// which is read once in turn. A reference inside a subquery does not count,
// since an outer row may run it again and C's flattener may copy it, counting
// it twice (sqlite3SrcListDup); nor does one in a compound, whose recursive
// arm runs once for every row.
func cteReadOnce(owner *SelectStmt, name string, depth int) bool {
	if depth > len(owner.CTEs) {
		return false
	}
	key := r33sFoldIdent(name)
	main := *owner
	main.CTEs = nil
	n, ok := cteRefsIn(&main, name)
	if !ok {
		return false
	}
	site := &main
	var encl *CTEDef
	for i := range owner.CTEs {
		d := &owner.CTEs[i]
		if r33sFoldIdent(d.Name) == key {
			continue
		}
		k, ok := cteRefsIn(d.Select, name)
		if !ok {
			return false
		}
		if k > 0 {
			n += k
			site, encl = d.Select, d
		}
	}
	if n != 1 || len(site.Compound) > 0 {
		return false
	}
	direct := false
	for _, it := range site.From {
		if it.Subquery == nil && !it.TableFunc && it.Schema == "" && r33sFoldIdent(it.Table) == key {
			direct = true
		}
	}
	return direct && (encl == nil || cteReadOnce(owner, encl.Name, depth+1))
}

// cteDeclaredUses counts the references to owner's CTE name that C's expansion
// of the statement resolves (resolveFromTermToCte, select.c:5767): those in
// owner's own clauses, and those in another of its CTEs' bodies once for every
// reference to that CTE, each of which gets a copy of the body. 0 when the
// count is not followed: a WITH nested in the statement whose bodies name it.
func cteDeclaredUses(owner *SelectStmt, name string, depth int) int {
	if owner == nil || depth > len(owner.CTEs) {
		return 0
	}
	key := r33sFoldIdent(name)
	main := *owner
	main.CTEs = nil
	n, ok := cteRefsIn(&main, name)
	nested := func(s *SelectStmt) {
		nfWalkSelects(s, func(sel *SelectStmt) {
			for _, d := range sel.CTEs {
				if k, dok := cteRefsIn(d.Select, name); !dok || k != 0 {
					ok = false
				}
			}
		})
	}
	nested(&main)
	for _, d := range owner.CTEs {
		if r33sFoldIdent(d.Name) == key {
			continue
		}
		k, dok := cteRefsIn(d.Select, name)
		if !dok {
			return 0
		}
		nested(d.Select)
		if k > 0 {
			n += k * cteDeclaredUses(owner, d.Name, depth+1)
		}
	}
	if !ok {
		return 0
	}
	return n
}
