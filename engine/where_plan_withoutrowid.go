// The probe chain whereLoopAddBtree walks for a WITHOUT ROWID table.
//
// A WITHOUT ROWID table has no rowid for the fake sPk Index to stand for, so
// where.c does not build one at all: "else if( !HasRowid(pTab) ){ pProbe =
// pTab->pIndex; }" (where.c:4034-4035) starts the chain directly at the table's
// own real indexes, the last of which is the PRIMARY KEY index -- which for
// such a table IS the table ("The root page of the PRIMARY KEY is the table
// root page", build.c:2447-2448).
//
// convertToWithoutRowidTable (build.c:2354-2507) is what makes that PRIMARY KEY
// index reproducible without a sqlite_schema row of its own to read it from:
//
//   - every PRIMARY KEY column becomes NOT NULL (build.c:2362-2374) -- applied
//     here at the parse, see parseCreateTableColumnsAndAutoIndexes;
//   - isCovering = 1 and uniqNotNull = 1 unconditionally (build.c:2435-2436);
//   - nColumn is reset to nKeyCol and then EVERY remaining non-VIRTUAL table
//     column is appended, in table-declaration order, each under its own
//     declared collation (build.c:2437, 2485-2506) -- the same layout this
//     engine stores such a table's rows in;
//   - sqlite3EndTable then prices it (estimateIndexWidth, build.c:2784-2787).
package engine

import (
	"slices"
	"strings"
)

// wherePlanWithoutRowidIndexList assembles whereLoopAddBtree's probe chain for a
// WITHOUT ROWID table: its CREATE INDEX indexes, newest first, then the PRIMARY
// KEY index (sqlite3CreateIndex prepends, and the PRIMARY KEY is made with the
// table). The cost model runs on each exactly as it does on any other, through
// the same addBtree / addBtreeIndex this file does not duplicate.
//
// A CREATE INDEX index carries the PRIMARY KEY columns behind its own key
// instead of a rowid (wherePlanWithoutRowidSecondary). One this does not build
// -- over a VIRTUAL column, or partial where wherePlanIndexChain would decline
// one -- declines the table, and so does a UNIQUE constraint: its automatic
// index is named from a counter that the PRIMARY KEY index ITSELF advances
// while writing no sqlite_schema row
// (build.c:4097-4101's "for(pLoop=pTab->pIndex, n=1; ...)" against
// convertToWithoutRowidTable's schema-entry bypass, build.c:2439-2446), so the
// ordinal wherePlanIndexList verifies is off by one in a way that depends on
// WHERE the PRIMARY KEY sits among the constraints. Measured against the
// 3.53.3 oracle: "CREATE TABLE w1(a,b,c, UNIQUE(b), PRIMARY KEY(a)) WITHOUT
// ROWID" names it sqlite_autoindex_w1_1, while the same two constraints in the
// other order name it sqlite_autoindex_w2_2. Getting the chain wrong picks a
// different loop -- a different row ORDER -- than the oracle walks, which for
// this port's callers is a wrong answer rather than a slow one.
//
// INDEXED BY leaves the one index it names, a CREATE INDEX one: the PRIMARY
// KEY index has a name too (sqlite3FindIndex reaches it through the schema's
// idxHash) and no sqlite_schema row to look it up from here. NOT INDEXED
// truncates nothing: whereLoopAddBtree consults pSrc->fg.notIndexed only
// inside the branch that builds sPk.
//
// MEASURED, 1,600 randomized two-table shapes (a WITHOUT ROWID table of 1-3
// PRIMARY KEY columns with varied declared types, per-column and
// constraint-level collations and DESC flags, joined to an indexed rowid table,
// read by a statement whose answer reports arrival order -- an aggregate
// anchor, a group_concat or a per-group anchor): ZERO cell divergences from the
// 3.53.3 oracle. Seven of the 1,600 differed in the ORDER the GROUP BY groups
// were EMITTED in, never in a cell. That was not this file's: it was
// groupsArriveOutOfKeyOrder (vdbe_agg_codegen.go), which reproduced select.c's
// groupBySort==0 arm only for a SINGLE-table FROM clause and so re-sorted a
// multi-table plan's groups ascending -- equally reachable on ORDINARY rowid
// tables, where over v(a,b) with "CREATE INDEX iv ON v(a DESC)", "SELECT
// count(*), v.a FROM t, v GROUP BY v.a" emits 3,2,1 on the oracle. That arm now
// covers a join too (wherePlanOrder stamps groupsSorted on every level).
func wherePlanWithoutRowidIndexList(p *ReadOnlyPager, tbl *resolvedTable, tableName, indexedBy string, szTabRow logEst, stmt *SelectStmt, partialOK bool) ([]whereIndexInfo, logEst, bool) {
	if len(tbl.pkColIdx) == 0 {
		return nil, 0, false
	}
	rows, err := p.Schema()
	if err != nil {
		return nil, 0, false
	}
	tblSQL := ""
	var created, auto []*SchemaRow
	for i := range rows {
		if rows[i].Type == "index" && equalFoldName(rows[i].TblName, tableName) {
			if rows[i].SQL == "" {
				auto = append(auto, &rows[i])
			} else {
				created = append(created, &rows[i])
			}
		}
		if rows[i].Type == "table" && equalFoldName(rows[i].Name, tableName) {
			tblSQL = rows[i].SQL
		}
	}
	if tblSQL == "" {
		return nil, 0, false
	}
	_, _, specs, perr := parseCreateTableColumnsAndAutoIndexes(tblSQL, true)
	pkAt := slices.IndexFunc(specs, func(s autoIndexSpec) bool { return s.kind == "pk" })
	if perr != nil || pkAt < 0 || len(specs)-1 != len(auto) {
		// The PRIMARY KEY and one automatic index per UNIQUE constraint:
		// anything else means this parse and the catalog disagree about the
		// table's shape.
		return nil, 0, false
	}
	spec := specs[pkAt]
	if len(spec.cols) != len(tbl.pkColIdx) {
		return nil, 0, false
	}
	idx := whereIndexInfo{
		// "The root page of the PRIMARY KEY is the table root page"
		// (build.c:2447-2448).
		name: tableName, root: tbl.root,
		nKeyCol:     len(tbl.pkColIdx),
		onError:     true, // IsUniqueIndex: a PRIMARY KEY constraint
		uniqNotNull: true, // build.c:2436
		isCovering:  true, // build.c:2435
		primaryKey:  true,
	}
	inPK := make([]bool, len(tbl.cols))
	for k, ci := range tbl.pkColIdx {
		if ci < 0 || ci >= len(tbl.cols) || !equalFoldName(tbl.cols[ci].Name, spec.cols[k]) {
			// resolveTableIn maps the PRIMARY KEY spec's column NAMES to
			// indices and leaves 0 for a name it cannot find (query.go). A
			// disagreement here means the key this would build is not the one
			// the table stores, so decline rather than guess.
			return nil, 0, false
		}
		if inPK[ci] {
			// "Remove all redundant columns from the PRIMARY KEY"
			// (build.c:2417-2432) collapses a repeated column, which changes
			// nKeyCol. Not reproduced.
			return nil, 0, false
		}
		inPK[ci] = true
		coll := effectiveCollation(tbl.cols[ci].Collation)
		if k < len(spec.colls) && spec.colls[k] != "" {
			coll = strings.ToUpper(spec.colls[k])
		}
		idx.aiColumn = append(idx.aiColumn, ci)
		idx.azColl = append(idx.azColl, coll)
		idx.aSortOrder = append(idx.aSortOrder, k < len(spec.desc) && spec.desc[k])
		idx.exprs = append(idx.exprs, nil)
	}
	// "Add all table columns to the PRIMARY KEY index" (build.c:2485-2506):
	// every non-PRIMARY-KEY, non-VIRTUAL column, in declaration order, under
	// its own declared collation and ASCENDING (resizeIndexObject zeroes the
	// aSortOrder it grows, build.c:2190-2216).
	for ci := range tbl.cols {
		if inPK[ci] {
			continue
		}
		if tbl.cols[ci].IsGenerated() && !tbl.cols[ci].GeneratedStored {
			continue // COLFLAG_VIRTUAL
		}
		idx.aiColumn = append(idx.aiColumn, ci)
		idx.azColl = append(idx.azColl, effectiveCollation(tbl.cols[ci].Collation))
		idx.aSortOrder = append(idx.aSortOrder, false)
		idx.exprs = append(idx.exprs, nil)
	}
	whereDefaultRowEst(&idx)
	idx.szIdxRow = whereIndexSzRow(&idx, tbl.cols)
	whereRecomputeColumnsNotIndexed(&idx)
	constraints, ok := wherePlanWithoutRowidConstraints(tbl, tableName, specs, pkAt, auto, &idx)
	if !ok {
		return nil, 0, false
	}
	// pTab->pIndex is newest first: the CREATE INDEX indexes, then the
	// constraints' own.
	out := make([]whereIndexInfo, 0, len(created)+len(constraints))
	for i := len(created) - 1; i >= 0; i-- {
		sec, skip, ok := wherePlanWithoutRowidSecondary(p, tbl, tableName, created[i], &idx, stmt, partialOK)
		if !ok {
			return nil, 0, false
		}
		if !skip {
			out = append(out, sec)
		}
	}
	if indexedBy == "" {
		return append(out, constraints...), szTabRow, true
	}
	for i := range out {
		if equalFoldName(out[i].name, indexedBy) {
			return out[i : i+1], szTabRow, true
		}
	}
	return nil, 0, false
}

// wherePlanWithoutRowidConstraints is the table's constraint indexes, newest
// first: the PRIMARY KEY's (pk) and one per UNIQUE constraint, each made by
// sqlite3CreateIndex as the CREATE TABLE is parsed and prepended to
// pTab->pIndex. A single-column INTEGER PRIMARY KEY is the exception: it is
// made last, by convertToWithoutRowidTable (build.c:2388), so it heads the
// list. An automatic index is named sqlite_autoindex_<table>_<n>, n counting
// the indexes the table had when it was made; matching that name is what pairs
// each UNIQUE constraint with its sqlite_schema row. Declined: an ON CONFLICT
// REPLACE constraint (sqlite3CreateIndex moves those to the end), and two
// constraints over the same key (the second is merged into the first).
func wherePlanWithoutRowidConstraints(tbl *resolvedTable, tableName string, specs []autoIndexSpec, pkAt int, auto []*SchemaRow, pk *whereIndexInfo) ([]whereIndexInfo, bool) {
	if len(specs) == 1 {
		return []whereIndexInfo{*pk}, true
	}
	pkSpec := specs[pkAt]
	pkLast := len(pkSpec.cols) == 1 && !(len(pkSpec.desc) > 0 && pkSpec.desc[0]) &&
		strings.EqualFold(tbl.cols[pk.aiColumn[0]].DeclType, "INTEGER")
	built := make([]whereIndexInfo, 0, len(specs))
	keys := make([][]string, 0, len(specs))
	keyOf := func(idx *whereIndexInfo) []string {
		var k []string
		for i := 0; i < idx.nKeyCol; i++ {
			k = append(k, itoaSmall(idx.aiColumn[i])+" "+idx.azColl[i])
		}
		return k
	}
	if !pkLast {
		keys = append(keys, keyOf(pk))
	}
	for i, s := range specs {
		if s.onConflict == conflictReplace {
			return nil, false
		}
		if i == pkAt {
			if !pkLast {
				built = append(built, *pk)
			}
			continue
		}
		name := "sqlite_autoindex_" + tableName + "_" + itoaSmall(len(built)+1)
		at := slices.IndexFunc(auto, func(r *SchemaRow) bool { return equalFoldName(r.Name, name) })
		if at < 0 {
			return nil, false
		}
		idx, ok := wherePlanWithoutRowidKeyed(tbl, auto[at].Name, auto[at].RootPage, s.cols, s.colls, s.desc, nil, true, pk)
		if !ok || slices.ContainsFunc(idx.aiColumn[:idx.nKeyCol], func(ci int) bool { return slices.Contains(pk.aiColumn[:pk.nKeyCol], ci) }) {
			// A PRIMARY KEY column is NOT NULL only once the table is
			// converted (build.c:2363), after its UNIQUE indexes set
			// uniqNotNull, and the parse here cannot tell that from a
			// declared NOT NULL.
			return nil, false
		}
		k := keyOf(&idx)
		for _, prev := range keys {
			if slices.Equal(prev, k) {
				return nil, false
			}
		}
		keys = append(keys, k)
		built = append(built, idx)
	}
	if pkLast {
		for _, prev := range keys {
			if slices.Equal(prev, keyOf(pk)) {
				return nil, false
			}
		}
		built = append(built, *pk)
	}
	slices.Reverse(built)
	return built, true
}

// wherePlanWithoutRowidSecondary is the Index sqlite3CreateIndex builds for a
// CREATE INDEX over a WITHOUT ROWID table: its own key, then each PRIMARY KEY
// column the key does not already hold under the same collation (isDupColumn,
// build.c), in the PRIMARY KEY's order and direction. Only an index over
// stored columns is built. A partial index is treated as wherePlanIndexChain
// treats one on a rowid table: chained with its condition when partialOK and
// the condition is mirrored, skipped (skip) when provably irrelevant to stmt,
// and otherwise declined.
func wherePlanWithoutRowidSecondary(p *ReadOnlyPager, tbl *resolvedTable, tableName string, r *SchemaRow, pk *whereIndexInfo, stmt *SelectStmt, partialOK bool) (idx whereIndexInfo, skip, ok bool) {
	ix, err := p.indexStmtOf(r.SQL)
	if err != nil || len(ix.cols) == 0 {
		return whereIndexInfo{}, false, false
	}
	var partial *pcx
	if ix.where != nil {
		if stmt == nil {
			return whereIndexInfo{}, false, false
		}
		if partialOK {
			partial = wherePlanPartialWhere(tbl, tableName, ix.where)
		}
		if partial == nil {
			if len(stmt.From) > 1 || !indexProvablyIrrelevant(ix, stmt) {
				return whereIndexInfo{}, false, false
			}
			return whereIndexInfo{}, true, true
		}
	}
	idx, ok = wherePlanWithoutRowidKeyed(tbl, r.Name, r.RootPage, ix.cols, ix.collate, ix.desc, ix.exprs, ix.unique, pk)
	idx.partial = partial
	return idx, false, ok
}

// wherePlanWithoutRowidKeyed builds the Index of a WITHOUT ROWID table whose key
// is cols (an expression where cols[k] is "" and exprs[k] is set), followed by
// the PRIMARY KEY columns it does not already hold.
func wherePlanWithoutRowidKeyed(tbl *resolvedTable, name string, root uint32, cols, colls []string, desc []bool, exprs []Expr, unique bool, pk *whereIndexInfo) (whereIndexInfo, bool) {
	idx := whereIndexInfo{name: name, root: root, nKeyCol: len(cols), onError: unique, uniqNotNull: unique}
	for k, cn := range cols {
		if cn == "" && k < len(exprs) && exprs[k] != nil {
			if !idx.addExprColumn(tbl, tbl.name, exprs[k], k < len(desc) && desc[k]) {
				return whereIndexInfo{}, false
			}
			continue
		}
		ci := slices.IndexFunc(tbl.cols, func(c columnInfo) bool { return equalFoldName(c.Name, cn) })
		if cn == "" || ci < 0 || tbl.cols[ci].IsGenerated() && !tbl.cols[ci].GeneratedStored {
			return whereIndexInfo{}, false
		}
		if !tbl.cols[ci].NotNull && !slices.Contains(pk.aiColumn[:pk.nKeyCol], ci) {
			idx.uniqNotNull = false
		}
		coll := effectiveCollation(tbl.cols[ci].Collation)
		if k < len(colls) && colls[k] != "" {
			coll = strings.ToUpper(colls[k])
		}
		idx.aiColumn = append(idx.aiColumn, ci)
		idx.azColl = append(idx.azColl, coll)
		idx.aSortOrder = append(idx.aSortOrder, k < len(desc) && desc[k])
		idx.exprs = append(idx.exprs, nil)
	}
	for j := 0; j < pk.nKeyCol; j++ {
		dup := false
		for i := 0; i < idx.nKeyCol; i++ {
			dup = dup || idx.aiColumn[i] == pk.aiColumn[j] && strings.EqualFold(idx.azColl[i], pk.azColl[j])
		}
		if dup {
			continue
		}
		idx.aiColumn = append(idx.aiColumn, pk.aiColumn[j])
		idx.azColl = append(idx.azColl, pk.azColl[j])
		idx.aSortOrder = append(idx.aSortOrder, pk.aSortOrder[j])
		idx.exprs = append(idx.exprs, nil)
	}
	whereDefaultRowEst(&idx)
	idx.szIdxRow = whereIndexSzRow(&idx, tbl.cols)
	whereRecomputeColumnsNotIndexed(&idx)
	idx.isCovering = true
	for j := range tbl.cols {
		idx.isCovering = idx.isCovering && slices.Contains(idx.aiColumn, j)
	}
	idx.schemaCovering = idx.isCovering
	return idx, true
}
