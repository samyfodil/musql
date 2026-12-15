package engine

// Package engine optimizes LIKE and GLOB in WHERE clauses: a LIKE/GLOB with
// a literal prefix prefix gains virtual range terms for index seeks; non-wildcard
// length reduces output estimate. A parameterized pattern is planned with its
// bound value (whereLikeBound), or refused where that is unknown unless its
// optimization is inert (whereLikeParamInert).

// whereLikeShape describes a LIKE/GLOB term: like(pattern, x [, escape]).
type whereLikeShape struct {
	x, pattern, escape Expr
	glob, infix        bool
}

// whereLikeOf extracts a LIKE or GLOB term (operator or function call).
func whereLikeOf(e Expr) (whereLikeShape, bool) {
	switch x := e.(type) {
	case LikeExpr:
		if !x.Not {
			return whereLikeShape{x: x.X, pattern: x.Pattern, escape: x.Escape, infix: true}, true
		}
	case GlobExpr:
		if !x.Not {
			return whereLikeShape{x: x.X, pattern: x.Pattern, glob: true, infix: true}, true
		}
	case FuncExpr:
		if x.Star || x.Distinct || x.Over != nil || x.Filter != nil {
			return whereLikeShape{}, false
		}
		switch r33sFoldIdent(x.Name) {
		case "like":
			if len(x.Args) == 2 || len(x.Args) == 3 {
				s := whereLikeShape{pattern: x.Args[0], x: x.Args[1]}
				if len(x.Args) == 3 {
					s.escape = x.Args[2]
				}
				return s, true
			}
		case "glob":
			if len(x.Args) == 2 {
				return whereLikeShape{pattern: x.Args[0], x: x.Args[1], glob: true}, true
			}
		}
	}
	return whereLikeShape{}, false
}

// estLikePatternLength returns the longest non-wildcard byte run in pattern.
func estLikePatternLength(p Expr, like bool) int {
	sz := 0
	var walk func(Expr)
	walk = func(e Expr) {
		switch x := e.(type) {
		case LiteralExpr:
			if x.Val.Typ != Text {
				return
			}
			z := x.Val.S
			n := 0
			for i := 0; i < len(z); i++ {
				c := z[i]
				switch {
				case !like && c == '[':
					if i+1 < len(z) {
						i++
					}
					for i < len(z) && z[i] != ']' {
						i++
					}
				case like && (c == '%' || c == '_'), !like && (c == '*' || c == '?'):
				default:
					n++
				}
			}
			if n > sz {
				sz = n
			}
		case CollateExpr:
			walk(x.X)
		case UnaryExpr:
			walk(x.X)
		case BinaryExpr:
			walk(x.L)
			walk(x.R)
		case CastExpr:
			walk(x.X)
		case FuncExpr:
			for _, a := range x.Args {
				walk(a)
			}
		}
	}
	walk(p)
	return sz
}

// whereLikeRange is isLikeOrGlob (whereexpr.c:178) plus the bound-building
// half of exprAnalyze's LIKE block (whereexpr.c:1376-1453): the two virtual
// range terms, and isComplete -- the pattern is its prefix followed by one
// trailing % or *, which makes the pair the LIKE term's children. ok false when
// the optimization does not apply.
//
// lhsTextColumn is "pLeft is a TK_COLUMN with TEXT affinity, not of a virtual
// table": otherwise a prefix that reads as a number would make the range
// wrong, and the optimization is refused for one.
func whereLikeRange(s whereLikeShape, caseSensitiveLike, utf16le, lhsTextColumn bool) (lower, upper Expr, isComplete, ok bool) {
	// sqlite3IsLikeFunction (func.c:2398): the wildcards, the escape, and
	// whether the comparison ignores case.
	wc := [4]byte{'%', '_', 0, 0}
	noCase := !caseSensitiveLike
	if s.glob {
		wc = [4]byte{'*', '?', '[', 0}
		noCase = false
	}
	if s.escape != nil {
		lit, isLit := s.escape.(LiteralExpr)
		if !isLit || lit.Val.Typ != Text || len(lit.Val.S) != 1 ||
			lit.Val.S[0] == wc[0] || lit.Val.S[0] == wc[1] {
			return nil, nil, false, false
		}
		wc[3] = lit.Val.S[0]
	}
	pat, isLit := whereSkipCollate(s.pattern).(LiteralExpr)
	if !isLit || pat.Val.Typ != Text {
		return nil, nil, false, false
	}
	z := append([]byte(nil), pat.Val.S...)
	at := func(i int) byte {
		if i < len(z) {
			return z[i]
		}
		return 0
	}
	// The non-wildcard prefix, in bytes: escapes consumed, stopping at a
	// U+FFFD, malformed UTF-8, or -- in a UTF-16LE database -- any non-ASCII.
	cnt := 0
	var c byte
	for {
		c = at(cnt)
		if c == 0 || c == wc[0] || c == wc[1] || (wc[2] != 0 && c == wc[2]) {
			break
		}
		cnt++
		if wc[3] != 0 && c == wc[3] && at(cnt) > 0 && at(cnt) < 0x80 {
			cnt++
		} else if c >= 0x80 {
			r, n := utf8ReadSQLite(z[cnt-1:])
			if c == 0xff || r == 0xfffd || utf16le {
				cnt--
				break
			}
			cnt = cnt - 1 + n
		}
	}
	if !((cnt > 1 || (cnt > 0 && z[0] != wc[3])) && z[cnt-1] != 0xff) {
		return nil, nil, false, false
	}
	isComplete = c == wc[0] && at(cnt+1) == 0 && !utf16le
	var prefix []byte
	for i := 0; i < cnt; i++ {
		if wc[3] != 0 && z[i] == wc[3] {
			i++
		}
		prefix = append(prefix, z[i])
	}
	if !lhsTextColumn {
		isNum := false
		if _, rc := sqliteAtoF(prefix); rc > 0 {
			isNum = true
		} else if len(prefix) == 1 && prefix[0] == '-' {
			isNum = true
		} else {
			bumped := append([]byte(nil), prefix...)
			bumped[len(bumped)-1]++
			if _, rc := sqliteAtoF(bumped); rc > 0 {
				isNum = true
			}
		}
		if isNum {
			return nil, nil, false, false
		}
	}
	lo := append([]byte(nil), prefix...)
	hi := append([]byte(nil), prefix...)
	if noCase {
		// Upper-case below, lower-case above (upper sorts first in ASCII) so
		// the bounds also hold for a BLOB; sqlite3Toupper/Tolower are ASCII.
		for i := range lo {
			lo[i] = asciiUpperByte(lo[i])
			hi[i] = asciiLowerByte(hi[i])
		}
	}
	pc := len(hi) - 1
	if noCase {
		// Incrementing '@' would carry it into the letters, where case folding
		// breaks the inequality: run the full LIKE on every candidate instead.
		if hi[pc] == 'A'-1 {
			isComplete = false
		}
		hi[pc] = asciiLowerByte(hi[pc])
	}
	for hi[pc] == 0xbf && pc > 0 {
		hi[pc] = 0x80
		pc--
	}
	hi[pc]++
	coll := "BINARY"
	if noCase {
		coll = "NOCASE"
	}
	lower = BinaryExpr{Op: ">=", L: CollateExpr{X: s.x, Name: coll}, R: LiteralExpr{Val: Value{Typ: Text, S: lo}}}
	upper = BinaryExpr{Op: "<", L: CollateExpr{X: s.x, Name: coll}, R: LiteralExpr{Val: Value{Typ: Text, S: hi}}}
	return lower, upper, isComplete, true
}

func asciiUpperByte(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - 'a' + 'A'
	}
	return c
}

// utf8ReadSQLite is sqlite3Utf8Read (utf.c) over one character at z[0]: the
// code point and the bytes it took, U+FFFD for an overlong or surrogate one.
func utf8ReadSQLite(z []byte) (uint32, int) {
	if len(z) == 0 {
		return 0, 0
	}
	c := uint32(z[0])
	n := 1
	if c >= 0xc0 {
		c = uint32(sqliteUtf8Trans1[c-0xc0])
		for n < len(z) && z[n]&0xc0 == 0x80 {
			c = (c << 6) + uint32(0x3f&z[n])
			n++
		}
		if c < 0x80 || c&0xFFFFF800 == 0xD800 || c&0xFFFFFFFE == 0xFFFE {
			c = 0xFFFD
		}
	}
	return c, n
}

// sqliteUtf8Trans1 is utf.c's sqlite3Utf8Trans1: the value bits of a UTF-8
// lead byte from 0xc0 up.
var sqliteUtf8Trans1 = [64]byte{
	0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
	0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
	0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17,
	0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
	0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
	0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
	0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
	0x00, 0x01, 0x02, 0x03, 0x00, 0x01, 0x00, 0x00,
}

// whereLikeParamInert reports a LIKE or GLOB whose pattern is a bound
// parameter and whose optimization cannot change the plan, whatever value is
// bound. C plans it with the value bound at the time (isLikeOrGlob), and the
// two range terms that value may add constrain only the LHS: inert when no
// loop can use them (whereLoopAddBtreeIndex) and no partial index can be made
// usable by them (whereUsablePartialIndex). A column LHS is, when it is no
// rowid and no index of its table holds it; any other LHS has an operator
// only through an expression index (exprMightBeIndexed), so it is when no
// table it names has an expression or partial index. Without the range terms
// the port plans the LIKE as it does a pattern with no prefix.
func whereLikeParamInert(jts []joinedTable, scopes []tableScope, e Expr) bool {
	s, ok := whereLikeOf(e)
	if !ok || len(scopes) == 0 {
		return false
	}
	if _, isParam := whereSkipCollate(s.pattern).(ParamExpr); !isParam {
		return false
	}
	if !whereTermAnalyzable(s.x) || !whereTermAnalyzable(s.escape) {
		return false
	}
	p := scopes[0].planPager
	x := whereSkipCollate(s.x)
	if tab, col, isCol := wherePlanColumnRef(jts, scopes, x); isCol {
		return col >= 0 && tab < len(scopes) && scopes[tab].dbIdx == 0 && p.columnUnindexed(jts[tab].tbl, col)
	}
	if _, isCol := x.(ColumnExpr); isCol || containsSubquery(x) {
		return false
	}
	refs := map[int]bool{}
	collectTableRefs(x, scopes, refs)
	for tab := range refs {
		if tab >= len(scopes) || tab >= len(jts) || scopes[tab].dbIdx != 0 || !p.columnUnindexed(jts[tab].tbl, -1) {
			return false
		}
	}
	return len(refs) > 0
}

// whereLikeArgs is the compile's pager when the values bound to the
// statement are known to it, which they are for a read (QueryArgs) and not
// for a write.
func whereLikeArgs(scopes []tableScope) (*ReadOnlyPager, bool) {
	if len(scopes) == 0 || scopes[0].planPager == nil || !scopes[0].planPager.planArgsKnown {
		return nil, false
	}
	return scopes[0].planPager, true
}

// whereLikeParamBound reports a LIKE or GLOB whose pattern is a bound
// parameter the planner knows the value of, which it plans with
// (whereLikeBound).
func whereLikeParamBound(scopes []tableScope, e Expr) bool {
	s, ok := whereLikeOf(e)
	if !ok {
		return false
	}
	if _, isParam := whereSkipCollate(s.pattern).(ParamExpr); !isParam {
		return false
	}
	_, known := whereLikeArgs(scopes)
	return known && whereTermAnalyzable(s.x) && whereTermAnalyzable(s.escape)
}

// whereLikeBound is s with a bound pattern replaced by its value, which
// isLikeOrGlob reads the prefix from (sqlite3VdbeGetBoundValue): its text,
// and no prefix for any other type. The program then holds the value, so it
// is not kept (noteRunFold), as sqlite3VdbeSetVarmask makes C re-prepare the
// statement when the parameter is bound again. A pattern whose range terms
// are inert is left a parameter, and its plan kept.
func whereLikeBound(jts []joinedTable, scopes []tableScope, e Expr, s whereLikeShape) whereLikeShape {
	pe, isParam := whereSkipCollate(s.pattern).(ParamExpr)
	if !isParam || whereLikeParamInert(jts, scopes, e) {
		return s
	}
	p, known := whereLikeArgs(scopes)
	if !known {
		return s
	}
	p.noteRunFold()
	v := paramAt(p.planArgs, pe.Index)
	if pe.shapeLit != nil {
		v = *pe.shapeLit
	}
	if v.Typ != Text {
		v = Value{Typ: Null}
	}
	s.pattern = LiteralExpr{Val: v}
	return s
}

// whereLikePairMayCombine reports two disjuncts of an OR whose LIKE or GLOB
// conjuncts, one of them with a bound pattern, may test the same column: the
// range terms of the two could share a bound, which whereCombineDisjuncts
// (whereexpr.c:557) folds into a term of the outer clause. Never when the
// values are known: each LIKE is then planned with its own (whereLikeBound),
// and one left a parameter is inert, as is a term combined from it.
func whereLikePairMayCombine(jts []joinedTable, scopes []tableScope, a, b Expr) bool {
	if _, known := whereLikeArgs(scopes); known {
		return false
	}
	type like struct {
		x     Expr
		param bool
	}
	likes := func(e Expr) []like {
		var out []like
		for _, cj := range whereSplitAnd(e) {
			inner, _, _ := whereSkipCollateAndLikely(cj)
			if s, ok := whereLikeOf(inner); ok {
				_, isParam := whereSkipCollate(s.pattern).(ParamExpr)
				out = append(out, like{whereSkipCollate(s.x), isParam})
			}
		}
		return out
	}
	lb := likes(b)
	for _, x := range likes(a) {
		for _, y := range lb {
			if !x.param && !y.param {
				continue
			}
			xt, xc, xok := wherePlanColumnRef(jts, scopes, x.x)
			yt, yc, yok := wherePlanColumnRef(jts, scopes, y.x)
			if !xok || !yok || xt == yt && xc == yc {
				return true
			}
		}
	}
	return false
}

// columnUnindexed reports a column of catalog table tbl that no index of the
// table holds as a key or in a key expression, on a table with no partial
// index. col -1 asks for a table with no expression or partial index at all.
func (p *ReadOnlyPager) columnUnindexed(tbl *resolvedTable, col int) bool {
	if p == nil || tbl == nil || tbl.name == "" || col < -1 || col >= len(tbl.cols) {
		return false
	}
	rows, err := p.Schema()
	if err != nil {
		return false
	}
	name := ""
	if col >= 0 {
		name = tbl.cols[col].Name
	}
	mentions := func(e Expr) bool {
		if col < 0 {
			return true
		}
		hit := false
		wherePlanWalkColumns(e, func(c ColumnExpr) bool {
			hit = c.Name == "" || equalFoldName(c.Name, name)
			return !hit
		})
		return hit
	}
	found := false
	for i := range rows {
		r := &rows[i]
		switch {
		case r.Type == "table" && equalFoldName(r.Name, tbl.name):
			if found || r.RootPage != tbl.root || len(r.SQL) >= 14 && equalFoldName(r.SQL[:14], "CREATE VIRTUAL") {
				return false
			}
			specs, err := p.autoIndexSpecsOf(r.SQL)
			if err != nil {
				return false
			}
			for _, sp := range specs {
				for _, c := range sp.cols {
					if equalFoldName(c, name) {
						return false
					}
				}
			}
			found = true
		case r.Type == "index" && equalFoldName(r.TblName, tbl.name) && r.SQL != "":
			ix, err := p.indexStmtOf(r.SQL)
			if err != nil || ix.where != nil {
				return false
			}
			for k, c := range ix.cols {
				if k < len(ix.exprs) && ix.exprs[k] != nil {
					if mentions(ix.exprs[k]) {
						return false
					}
				} else if equalFoldName(c, name) {
					return false
				}
			}
		}
	}
	return found
}
