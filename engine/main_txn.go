package engine

import (
	"slices"
	"strings"
)

// StartsNoMainTransaction reports that sqlText, which ended with failed, has C
// start no transaction on main: it codes no OP_Transaction there
// (sqlite3CodeVerifySchema, build.c) and no error makes it check the cookies
// (schemaIsValid, prepare.c). It follows the text and this catalog.
func (db *DB) StartsNoMainTransaction(sqlText string, failed error) bool {
	ddlHitTemp := db.ddlHitTemp
	db.ddlHitTemp = false
	toks, err := lex(strings.TrimSpace(sqlText))
	if err != nil || len(toks) == 0 {
		return false
	}
	if failed != nil {
		msg := failed.Error()
		// Parse.checkSchema, which these errors set.
		for _, s := range []string{"no such column: ", "ambiguous column name: ", " has no column named "} {
			if strings.Contains(msg, s) {
				return false
			}
		}
		if verb, ok := db.leadingVerb(strings.TrimSpace(sqlText)); ok {
			if checked, known := mainCookieCheckedOnError(verb, strings.TrimSpace(sqlText), msg); known {
				return !checked
			}
		}
	}
	if IsExplainStatement(sqlText) {
		return true
	}
	if stmt, err := ParsePragma(sqlText); err == nil {
		if isTempSchemaQualifier(stmt.Schema) {
			return true
		}
		if stmt.HasValue && (stmt.Name == "auto_vacuum" || stmt.Name == "journal_mode") {
			return false
		}
		return mainReadTxnPragmaNo[stmt.Name] || unknownPragmaIsNoop(stmt.Name)
	}
	switch {
	case toks[0].isKw("BEGIN"):
		return len(toks) < 2 || !toks[1].isKw("IMMEDIATE") && !toks[1].isKw("EXCLUSIVE")
	case toks[0].isKw("COMMIT"), toks[0].isKw("END"), toks[0].isKw("ROLLBACK"), toks[0].isKw("SAVEPOINT"),
		toks[0].isKw("RELEASE"), toks[0].isKw("ATTACH"), toks[0].isKw("DETACH"):
		return true
	case toks[0].isKw("CREATE"):
		return db.createsOnlyTemp(sqlText)
	case toks[0].isKw("VACUUM"):
		return len(toks) > 1 && isTempSchemaQualifier(toks[1].text)
	case toks[0].isKw("DROP"), toks[0].isKw("ALTER"):
		return ddlHitTemp
	case toks[0].isKw("ANALYZE"), toks[0].isKw("REINDEX"):
		var schema, name string
		if len(toks) > 3 && toks[2].text == "." {
			schema, name = toks[1].text, toks[3].text
		} else if len(toks) > 1 && toks[1].kind != tkEOF && toks[1].text != ";" {
			name = toks[1].text
		}
		switch {
		case schema != "":
			return isTempSchemaQualifier(schema)
		case name != "":
			return isTempSchemaQualifier(name) || db.tempHas("TABLE", name) || db.tempHas("INDEX", name)
		}
		// A bare REINDEX writes only the databases that have an index.
		return toks[0].isKw("REINDEX") && !slices.ContainsFunc(db.indexes, func(ix *indexMeta) bool { return !ix.isTemp })
	}
	refs, understood, err := ReferencedTables(sqlText)
	if !understood || err != nil {
		return false
	}
	seen := map[string]bool{}
	verb, _ := db.leadingVerb(strings.TrimSpace(sqlText))
	if len(refs) == 0 {
		return true
	}
	target, read := refs[0], refs
	// An INSERT into a view does not read it.
	if (verb == "INSERT" || verb == "REPLACE") && db.findViewMetaIn(scopeTemp, target.Table) != nil &&
		(target.Schema == "" || isTempSchemaQualifier(target.Schema)) {
		read = refs[1:]
	}
	return db.refsOnlyTemp(read, seen) && db.triggersOnlyTemp(verb, target.Table, seen)
}

// noteDDLTarget records, before a DROP or ALTER TABLE runs, whether the object
// it names is in the temp database.
func (db *DB) noteDDLTarget(sqlText string) {
	toks, err := lex(sqlText)
	if err != nil {
		return
	}
	i := ddlNameAt(toks)
	if i == 0 {
		return
	}
	if i+2 < len(toks) && toks[i+1].text == "." {
		db.ddlHitTemp = isTempSchemaQualifier(toks[i].text)
		return
	}
	db.ddlHitTemp = db.tempHas(toks[1].upper(), toks[i].text)
}

// ddlNameAt is where a CREATE, DROP or ALTER names its object, or 0. Unlike
// ddlTargetToken it takes "temp." for a qualifier, not the TEMP keyword.
func ddlNameAt(toks []token) int {
	for i := 1; i < len(toks) && toks[i].kind == tkIdent; i++ {
		if toks[i].quoted || !ddlLeadingKeywords[toks[i].upper()] || i+1 < len(toks) && toks[i+1].text == "." {
			return i
		}
	}
	return 0
}

func (db *DB) tempHas(kind, name string) bool {
	switch kind {
	case "INDEX":
		return slices.ContainsFunc(db.indexes, func(ix *indexMeta) bool { return ix.isTemp && equalFoldName(ix.name, name) })
	case "TRIGGER":
		return slices.ContainsFunc(db.triggers, func(tr *triggerMeta) bool { return tr.isTemp && equalFoldName(tr.name, name) })
	}
	return db.findTableMetaIn(scopeTemp, name) != nil || db.findViewMetaIn(scopeTemp, name) != nil ||
		db.findVtabMetaIn(scopeTemp, name) != nil
}

// createsOnlyTemp is StartsNoMainTransaction for a CREATE. A view's or
// trigger's body is not read when it is created; a CREATE TABLE ... AS runs its
// SELECT.
func (db *DB) createsOnlyTemp(sqlText string) bool {
	toks, err := lex(sqlText)
	if err != nil {
		return false
	}
	i := ddlNameAt(toks)
	if i == 0 {
		return false
	}
	temp := toks[1].isKw("TEMP") || toks[1].isKw("TEMPORARY")
	if i+2 < len(toks) && toks[i+1].text == "." {
		if !isTempSchemaQualifier(toks[i].text) {
			return false
		}
		temp, i = true, i+2
	}
	has := func(kw string) bool {
		return slices.ContainsFunc(toks[:i], func(t token) bool { return t.isKw(kw) })
	}
	if !temp {
		// An index or trigger goes where its table is.
		if !has("INDEX") && !has("TRIGGER") {
			return false
		}
		on := slices.IndexFunc(toks, func(t token) bool { return t.isKw("ON") })
		if on < 0 || on+3 >= len(toks) {
			return false
		}
		if toks[on+2].text == "." {
			return isTempSchemaQualifier(toks[on+1].text)
		}
		return db.tempHas("TABLE", toks[on+1].text)
	}
	if !has("TABLE") || has("VIRTUAL") {
		return true
	}
	depth := 0
	for j := i + 1; j+1 < len(toks); j++ {
		switch {
		case toks[j].text == "(":
			depth++
		case toks[j].text == ")":
			depth--
		case depth == 0 && toks[j].isKw("AS"):
			refs, understood, err := ReferencedTables(sqlText[toks[j+1].Start:])
			return understood && err == nil && db.refsOnlyTemp(refs, map[string]bool{})
		}
	}
	return true
}

// refsOnlyTemp reports that every table refs names, through temp's views, is in
// temp. seen guards the walk.
func (db *DB) refsOnlyTemp(refs []TableRef, seen map[string]bool) bool {
	for _, r := range refs {
		if r.Schema != "" && !isTempSchemaQualifier(r.Schema) {
			return false
		}
		if v := db.findViewMetaIn(scopeTemp, r.Table); v != nil {
			if key := "v." + r33sFoldIdent(v.name); !seen[key] {
				seen[key] = true
				var body []TableRef
				collectSelectRefs(v.selectStmt, map[string]bool{}, &body)
				if !db.refsOnlyTemp(body, seen) {
					return false
				}
			}
			continue
		}
		if r.Schema == "" && db.findTableMetaIn(scopeTemp, r.Table) == nil && db.findVtabMetaIn(scopeTemp, r.Table) == nil &&
			!equalFoldName(r.Table, "sqlite_temp_master") && !equalFoldName(r.Table, "sqlite_temp_schema") {
			return false
		}
	}
	return true
}

// triggersOnlyTemp reports that the triggers a verb on temp's table fires,
// which are part of its program, stay in temp.
func (db *DB) triggersOnlyTemp(verb, table string, seen map[string]bool) bool {
	var event triggerEventKind
	switch verb {
	case "INSERT", "REPLACE":
		event = triggerInsert
	case "UPDATE":
		event = triggerUpdate
	case "DELETE":
		event = triggerDelete
	default:
		return true
	}
	for _, tr := range db.triggers {
		key := "t." + r33sFoldIdent(tr.name)
		if !tr.isTemp || !tr.tableIsTemp || tr.event != event || !equalFoldName(tr.table, table) || seen[key] {
			continue
		}
		seen[key] = true
		var when []TableRef
		collectExprSubqueryRefs(tr.when, &when)
		if !db.refsOnlyTemp(when, seen) {
			return false
		}
		for _, st := range tr.body {
			var refs []TableRef
			var verb, target string
			switch {
			case st.insert != nil:
				verb, target = "INSERT", st.insert.table
				refs = append(refs, TableRef{Schema: st.insert.schema, Table: target})
				collectSelectRefs(st.insert.selectStmt, map[string]bool{}, &refs)
				for _, row := range st.insert.rows {
					for _, e := range row {
						collectExprSubqueryRefs(e, &refs)
					}
				}
			case st.update != nil:
				verb, target = "UPDATE", st.update.table
				refs = append(refs, TableRef{Schema: st.update.schema, Table: target})
				for i := range st.update.from {
					collectFromItemRefs(&st.update.from[i], map[string]bool{}, &refs)
				}
				for _, a := range st.update.sets {
					collectExprSubqueryRefs(a.expr, &refs)
				}
				collectExprSubqueryRefs(st.update.where, &refs)
			case st.delete != nil:
				verb, target = "DELETE", st.delete.table
				refs = append(refs, TableRef{Schema: st.delete.schema, Table: target})
				collectExprSubqueryRefs(st.delete.where, &refs)
			case st.sel != nil:
				collectSelectRefs(st.sel, map[string]bool{}, &refs)
			}
			if !db.refsOnlyTemp(refs, seen) || verb != "" && !db.triggersOnlyTemp(verb, target, seen) {
				return false
			}
		}
	}
	return true
}
