package engine

import "fmt"

// keyTerm is one term of a table's PRIMARY KEY(...) or UNIQUE(...) list, parsed
// as the expression C's grammar makes it.
type keyTerm struct {
	expr  Expr
	desc  bool
	nulls string // "FIRST" or "LAST" when the term writes NULLS
}

func parseKeyTerms(createSQL string, rest []token) ([]keyTerm, error) {
	open := 0
	for open < len(rest) && !(rest[open].kind == tkPunct && rest[open].text == "(") {
		open++
	}
	end := -1
	if open < len(rest) {
		end = matchParen(rest, open)
	}
	if end < 0 {
		return nil, fmt.Errorf("engine: near \",\": syntax error")
	}
	var terms []keyTerm
	segments := splitTopLevelCommas(rest[open+1 : end])
	for i, seg := range segments {
		if len(seg) == 0 {
			after := ")"
			if i < len(segments)-1 {
				after = ","
			}
			return nil, fmt.Errorf("engine: near %q: syntax error", after)
		}
		var t keyTerm
		if n := len(seg); n > 2 && seg[n-2].isKw("NULLS") {
			t.nulls = seg[n-1].upper()
			seg = seg[:n-2]
		}
		if n := len(seg); n > 1 && isSortOrderKeyword(seg[n-1], true) {
			t.desc = seg[n-1].isKw("DESC")
			seg = seg[:n-1]
		}
		toks := append(append([]token(nil), seg...), token{kind: tkEOF})
		for i := 1; i < len(toks); i++ {
			// "COLLATE 'nocase'": the name is an nm, which a string satisfies.
			if toks[i].kind == tkString && toks[i-1].isKw("COLLATE") {
				toks[i], _ = asCreateTableIdent(toks[i])
			}
		}
		p := newParser(createSQL, toks)
		p.allowUnknownCollation = true // looked up per term, after the column check
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if p.peek().kind != tkEOF {
			return nil, fmt.Errorf("engine: near %q: syntax error", p.tokenDesc(p.peek()))
		}
		t.expr = e
		terms = append(terms, t)
	}
	return terms, nil
}

func skipCollate(e Expr) Expr {
	for {
		c, ok := e.(CollateExpr)
		if !ok {
			return e
		}
		e = c.X
	}
}

// name is the column a term names, if it is one: a column, or a string literal
// that sqlite3StringToId (build.c) turns into one. It reaches through a single
// COLLATE there; sqlite3AddPrimaryKey applies it beneath all of them.
func (t keyTerm) name(pk bool) (string, bool) {
	x := t.expr
	if c, ok := x.(CollateExpr); ok {
		x = c.X
	}
	if pk {
		x = skipCollate(x)
	}
	if l, ok := x.(LiteralExpr); ok && l.Val.Typ == Text && l.aff == affNone && !l.materialized {
		return string(l.Val.S), true
	}
	c, ok := skipCollate(t.expr).(ColumnExpr)
	if !ok || c.Qualifier != "" {
		return "", false
	}
	return c.Name, true
}

// keyConstraintColumns is the column list a key constraint indexes. A list
// with a term that names no column is refused at CREATE (checkKeyTerms); one in
// an already stored schema keeps the names found by scanning its tokens, so the
// file still opens.
func keyConstraintColumns(createSQL string, rest []token, pk bool) (names []string, desc []bool, colls []string, plain bool) {
	terms, err := parseKeyTerms(createSQL, rest)
	if err == nil {
		for _, t := range terms {
			name, ok := t.name(pk)
			if !ok {
				break
			}
			coll := ""
			if c, ok := t.expr.(CollateExpr); ok {
				coll = c.Name
			}
			names, desc, colls = append(names, name), append(desc, t.desc), append(colls, coll)
		}
		if len(names) == len(terms) {
			return names, desc, colls, true
		}
	}
	names, desc, colls = extractParenIdentListFull(rest)
	return names, desc, colls, false
}

func checkExplicitNulls(terms []keyTerm) error {
	for _, t := range terms {
		if t.nulls != "" {
			return fmt.Errorf("engine: unsupported use of NULLS %s", t.nulls)
		}
	}
	return nil
}

// checkKeyTerms is sqlite3CreateIndex's per-term loop (build.c) for the index
// of a table being created: resolve the term against the table, require a
// plain column, then look its collation up.
func checkKeyTerms(terms []keyTerm, tblName string, cols []columnInfo, pk bool) error {
	if err := checkExplicitNulls(terms); err != nil {
		return err
	}
	for _, t := range terms {
		name, ok := t.name(pk)
		if !ok || indexOfColumn(&tableMeta{cols: cols}, name) < 0 {
			// A string converted to a name has lost its quotes; a "..." one
			// still falls back to a string.
			if c, isCol := skipCollate(t.expr).(ColumnExpr); ok && (!isCol || c.FallbackLiteral == nil) {
				return checkSchema(resolvef(errNoSuchColumn, "engine: no such column: %s", name))
			}
			if err := resolveKeyTerm(t.expr, tblName, cols); err != nil {
				return err
			}
			return fmt.Errorf("engine: expressions prohibited in PRIMARY KEY and UNIQUE constraints")
		}
		if c, ok := t.expr.(CollateExpr); ok && !knownCollations[asciiFold(c.Name, false)] {
			return fmt.Errorf("engine: no such collation sequence: %s", c.Name)
		}
	}
	return nil
}

// resolveKeyTerm reports what resolve.c does under NC_IdxExpr. resolveExprStep
// aborts the walk at the first node it falls through with an error pending; a
// function and a resolved column return before that, so an error after one of
// theirs replaces it.
func resolveKeyTerm(e Expr, tblName string, cols []columnInfo) (last error) {
	stopped := false
	var walk func(Expr)
	walk = func(e Expr) {
		if e == nil || stopped {
			return
		}
		switch x := e.(type) {
		case ParamExpr:
			last = fmt.Errorf("engine: parameters prohibited in index expressions")
		case SubqueryExpr, ExistsExpr:
			last = fmt.Errorf("engine: subqueries prohibited in index expressions")
		case InExpr:
			if x.Sub != nil {
				last = fmt.Errorf("engine: subqueries prohibited in index expressions")
			}
		case BinaryExpr:
			if foldsParamsAway(x) {
				return
			}
		case ColumnExpr:
			found := indexOfColumn(&tableMeta{cols: cols}, x.Name) >= 0
			name := x.Name
			if x.Qualifier != "" {
				last = fmt.Errorf(`engine: the "." operator prohibited in index expressions`)
				found = found && equalFoldName(x.Qualifier, tblName)
				name = x.Qualifier + "." + x.Name
				if x.Schema != "" {
					name = x.Schema + "." + name
				}
			} else if x.FallbackLiteral != nil {
				return
			}
			if found {
				return
			}
			last, stopped = checkSchema(resolvef(errNoSuchColumn, "engine: no such column: %s", name)), true
		case FuncExpr:
			fn := r33sFoldIdent(x.Name)
			switch {
			case x.Over != nil && (isAggregateFuncName(fn) || isWindowFunctionName(fn)):
				last = fmt.Errorf("engine: misuse of window function %s()", x.callName())
			case isAggregateCall(x):
				last = fmt.Errorf("engine: misuse of aggregate function %s()", x.callName())
			case x.CurrentTimeKw || isConnStateFunc(fn) || supportedFuncs[fn] && !indexExprFuncAllowed(x.Name):
				last = fmt.Errorf("engine: non-deterministic functions prohibited in index expressions")
			default:
				call := x
				// The arguments are walked below; likelihood() reads its
				// second one here.
				if fn != "likelihood" {
					call.Args = make([]Expr, len(x.Args))
					for i := range call.Args {
						call.Args[i] = LiteralExpr{}
					}
				}
				if err := checkExprSupported(call); err != nil {
					last = err
				}
			}
		}
		if _, fn := e.(FuncExpr); !fn && last != nil {
			stopped = true
			return
		}
		walkExprOperands(e, walk)
	}
	walk(e)
	return last
}
