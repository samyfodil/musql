package engine

import (
	"errors"
	"slices"
	"strconv"
	"strings"
)

// Which schema cookies a statement verifies. C codes one OP_Transaction with
// P5 set for each database in Parse.cookieMask (sqlite3FinishCoding), and a
// database joins the mask through sqlite3CodeVerifySchema or
// sqlite3BeginWriteOperation (build.c): sqlite3WhereBegin for every table,
// view or virtual table a loop opens, sqlite3FindInIndex for "x IN tbl", the
// count(*) shortcut, the write and DDL entry points, and pragma.c case by
// case. A mismatch there resets that database's schema and temp's
// (sqlite3ResetOneSchema) before the statement runs.

// CookieCatalog is the connection's attached databases, which names resolve
// to after temp and main.
type CookieCatalog interface {
	// AttachedNames lists them in attach order.
	AttachedNames() []string
	// HasObject reports whether attached database schema holds an object of
	// one of types ("table", "view", "index", "trigger") named name; an empty
	// name asks for any.
	HasObject(schema, name string, types ...string) bool
	// TempOpen reports whether the temp database is open.
	TempOpen() bool
}

// CookieVerdict is which databases' cookies a statement verifies when it
// prepares: Sure ones whenever it runs, Maybe ones unless C optimizes the
// code naming them away. All is a statement this cannot read, which may
// verify any. Names are lower case.
type CookieVerdict struct {
	Sure, Maybe []string
	All         bool
}

func (v *CookieVerdict) add(name string, sure bool) {
	name = r33sFoldIdent(name)
	if sure {
		if !containsName(v.Sure, name) {
			v.Sure = append(v.Sure, name)
		}
		return
	}
	if !containsName(v.Maybe, name) {
		v.Maybe = append(v.Maybe, name)
	}
}

func containsName(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// CookieErrCheck is what a statement that failed did to the schema cookies.
type CookieErrCheck uint8

const (
	// CookieErrRan failed at run time, after its OP_Transactions.
	CookieErrRan CookieErrCheck = iota
	// CookieErrPrepare failed to prepare, checking nothing.
	CookieErrPrepare
	// CookieErrAll failed to prepare with Parse.checkSchema set, so
	// schemaIsValid (prepare.c) checks every database's cookie.
	CookieErrAll
	// CookieErrUnknown cannot be told.
	CookieErrUnknown
	// CookieErrPerhapsRan is CookieErrRan or CookieErrPrepare.
	CookieErrPerhapsRan
)

type cookieNest uint8

const (
	nestTop    cookieNest = iota // the statement's own SELECT: every part is coded
	nestValue                    // scalar or IN subquery: its result is coded
	nestFrom                     // FROM subquery, view or CTE: unused result columns are not
	nestExists                   // EXISTS: its result columns are never coded (selectInnerLoop)
)

type cookieCTEScope struct {
	defs   []CTEDef
	walked []uint8 // 1: walked as maybe, 2: as sure
	active []bool
}

type cookieSimplify uint8

const (
	simplifyOn     cookieSimplify = iota
	simplifyOff                   // a LEFT JOIN's ON: EP_OuterON keeps its constants from simplifying
	simplifyUnsure                // HAVING, whose terms C may move into the WHERE
)

type cookieWalker struct {
	db       *DB
	cat      CookieCatalog
	v        CookieVerdict
	ctes     []*cookieCTEScope
	fixed    string // a non-temp view or trigger body resolves its names in its own database (sqlite3FixSrcList)
	depth    int
	post     bool // classifying after the statement ran, against the catalog it left
	simplify cookieSimplify
	firing   []*triggerMeta
	derived  bool // a FROM subquery or CTE was met, whose columns may be named anything
}

// CookiesVerified classifies sqlText, as if it prepares, against this
// catalog and cat's. after says the statement has already run.
func (db *DB) CookiesVerified(sqlText string, cat CookieCatalog, after bool) CookieVerdict {
	w := &cookieWalker{db: db, cat: cat, post: after}
	w.statement(strings.TrimSpace(sqlText))
	return w.v
}

func (w *cookieWalker) statement(text string) {
	verb, ok := LeadingStatementVerb(text)
	if !ok {
		w.v.All = true
		return
	}
	switch verb {
	case "SELECT", "VALUES", "WITH":
		stmt, err := ParseSelect(text)
		if err != nil {
			w.v.All = true
			return
		}
		w.sel(stmt, true, nestTop)
	case "INSERT", "REPLACE":
		stmt, err := parseInsertStmt(text)
		if err != nil {
			w.v.All = true
			return
		}
		w.insert(stmt, true)
	case "UPDATE":
		stmt, err := parseUpdateStmt(text)
		if err != nil {
			w.v.All = true
			return
		}
		w.update(stmt, true)
	case "DELETE":
		stmt, err := parseDeleteStmt(text)
		if err != nil {
			w.v.All = true
			return
		}
		w.delete(stmt, true)
	case "CREATE":
		w.create(text)
	case "DROP":
		w.drop(text)
	case "ALTER":
		toks, err := cookieLex(text)
		if err != nil || len(toks) < 3 || !cookieKw(toks[1], "TABLE") {
			w.v.All = true
			return
		}
		schema, name, _ := cookieTwoPart(toks, 2)
		if db, kind := w.resolve(schema, name); kind == "table" {
			w.v.add(db, true)
		} else {
			w.v.All = true
		}
	case "ANALYZE":
		w.analyze(text)
	case "REINDEX":
		w.reindex(text)
	case "PRAGMA":
		stmt, err := ParsePragma(text)
		if err != nil {
			w.v.All = true
			return
		}
		w.pragma(stmt, true)
	case "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE", "ATTACH", "DETACH", "VACUUM", "EXPLAIN":
		// No OP_Transaction with P5, or no program run (EXPLAIN).
	default:
		w.v.All = true
	}
}

// databases lists every open database: main, temp when open, the attached.
func (w *cookieWalker) databases(tempOpen bool) []string {
	out := []string{"main"}
	if tempOpen {
		out = append(out, "temp")
	}
	if w.cat != nil {
		out = append(out, w.cat.AttachedNames()...)
	}
	return out
}

// verifyNamed is sqlite3CodeVerifyNamedSchema: the database schema, or every
// open one. Temp is named even when closed, where it has no stale cookie.
func (w *cookieWalker) verifyNamed(schema string, sure bool) {
	if schema != "" {
		if db, ok := w.database(schema); ok {
			w.v.add(db, sure)
		}
		return
	}
	for _, d := range w.databases(true) {
		w.v.add(d, sure)
	}
}

// database maps a qualifier to the database it names.
func (w *cookieWalker) database(schema string) (string, bool) {
	switch {
	case equalFoldName(schema, "main"):
		return "main", true
	case isTempSchemaQualifier(schema):
		return "temp", true
	}
	if w.cat != nil {
		for _, a := range w.cat.AttachedNames() {
			if equalFoldName(a, schema) {
				return a, true
			}
		}
	}
	return "", false
}

// resolve finds what schema.name names among tables, views and virtual
// tables, searching temp, main, then the attached databases (sqlite3FindTable).
// kind is "table" (a table or virtual table), "view", "eponymous", or "".
func (w *cookieWalker) resolve(schema, name string) (db, kind string) {
	if schema == "" && w.fixed != "" {
		schema = w.fixed
	}
	if schema != "" {
		d, ok := w.database(schema)
		switch {
		case ok && (isMainSchemaCatalogName(name) || isTempSchemaCatalogName(name)):
			return d, "table"
		case ok:
			if k := w.kindIn(d, name); k != "" {
				return d, k
			}
		}
		// sqlite3LocateTable finds an eponymous table whatever the qualifier.
		if cookieEponymous(name) {
			return "main", "eponymous"
		}
		return "", ""
	}
	switch {
	case isTempSchemaCatalogName(name):
		return "temp", "table"
	case isMainSchemaCatalogName(name):
		return "main", "table"
	}
	for _, d := range []string{"temp", "main"} {
		if k := w.kindIn(d, name); k != "" {
			return d, k
		}
	}
	if w.cat != nil {
		for _, a := range w.cat.AttachedNames() {
			if k := w.kindIn(a, name); k != "" {
				return a, k
			}
		}
	}
	if cookieEponymous(name) {
		return "main", "eponymous"
	}
	return "", ""
}

func (w *cookieWalker) kindIn(d, name string) string {
	switch d {
	case "main", "temp":
		scope := scopeMain
		if d == "temp" {
			scope = scopeTemp
		}
		switch {
		case w.db == nil:
		case w.db.findTableMetaIn(scope, name) != nil, w.db.findVtabMetaIn(scope, name) != nil:
			return "table"
		case w.db.findViewMetaIn(scope, name) != nil:
			return "view"
		}
		return ""
	}
	if w.cat != nil {
		if w.cat.HasObject(d, name, "table") {
			return "table"
		}
		if w.cat.HasObject(d, name, "view") {
			return "view"
		}
	}
	return ""
}

// cookieEponymous reports a module whose eponymous table lives in main's
// schema (sqlite3VtabEponymousTableInit): json_each, json_tree, and the
// pragma virtual tables.
func cookieEponymous(name string) bool {
	n := r33sFoldIdent(name)
	return n == "json_each" || n == "json_tree" || strings.HasPrefix(n, "pragma_")
}

func (w *cookieWalker) pushCTEs(defs []CTEDef) bool {
	if len(defs) == 0 {
		return false
	}
	w.ctes = append(w.ctes, &cookieCTEScope{defs: defs, walked: make([]uint8, len(defs)), active: make([]bool, len(defs))})
	return true
}

func (w *cookieWalker) popCTEs(pushed bool) {
	if pushed {
		w.ctes = w.ctes[:len(w.ctes)-1]
	}
}

// cte walks the body of the CTE name names, if one is in scope: C codes a CTE
// only where it is used.
func (w *cookieWalker) cte(name string, sure bool) bool {
	for s := len(w.ctes) - 1; s >= 0; s-- {
		sc := w.ctes[s]
		for i := range sc.defs {
			if !equalFoldName(sc.defs[i].Name, name) {
				continue
			}
			level := uint8(1)
			if sure {
				level = 2
			}
			if sc.active[i] || sc.walked[i] >= level {
				return true
			}
			sc.walked[i], sc.active[i] = level, true
			saved := w.ctes
			w.ctes = w.ctes[:s+1]
			w.sel(sc.defs[i].Select, sure, nestValue)
			w.ctes = saved
			sc.active[i] = false
			return true
		}
	}
	return false
}

func (w *cookieWalker) deeper() bool {
	w.depth++
	if w.depth > 64 {
		w.v.All = true
		return false
	}
	return true
}

func (w *cookieWalker) sel(s *SelectStmt, sure bool, nest cookieNest) {
	if s == nil {
		return
	}
	if !w.deeper() {
		w.depth--
		return
	}
	saved := w.simplify
	w.simplify = simplifyOn
	defer func() { w.depth--; w.simplify = saved }()
	pushed := w.pushCTEs(s.CTEs)
	defer w.popCTEs(pushed)
	w.core(s, sure, nest, len(s.Compound) == 0)
	for _, arm := range s.Compound {
		w.core(arm.Stmt, sure, nest, false)
	}
	// An ORDER BY term C finds constant is not coded.
	for _, ot := range s.OrderBy {
		w.expr(ot.Expr, false)
	}
	w.expr(s.LimitParam, sure)
	w.expr(s.OffsetParam, sure)
}

func (w *cookieWalker) core(s *SelectStmt, sure bool, nest cookieNest, single bool) {
	if s == nil {
		return
	}
	star := false
	for _, c := range s.Columns {
		star = star || c.Star && c.StarQualifier == ""
	}
	for i := range s.From {
		it := &s.From[i]
		// A LEFT JOIN's table can be dropped when nothing reads it
		// (whereOmitNoopJoin).
		itSure := sure && (i == 0 || it.Join != JoinLeft || star)
		w.fromItem(it, itSure, s, single && len(s.From) == 1 && nest == nestTop, star)
		if it.Join == JoinLeft || it.Join == JoinRight || it.Join == JoinFull {
			saved := w.simplify
			w.simplify = simplifyOff
			w.cond(it.On, itSure)
			w.simplify = saved
		} else {
			w.cond(it.On, itSure)
		}
	}
	w.cond(s.Where, sure)
	for _, g := range s.GroupBy {
		w.expr(g, sure)
	}
	saved := w.simplify
	w.simplify = simplifyUnsure
	w.expr(s.Having, sure)
	w.simplify = saved
	resultSure := sure && (nest == nestTop || nest == nestValue)
	for _, c := range s.Columns {
		if nest != nestExists {
			w.expr(c.Expr, resultSure)
		}
	}
	for _, nw := range s.Windows {
		w.window(nw.Spec, resultSure)
	}
}

func (w *cookieWalker) fromItem(it *FromItem, sure bool, core *SelectStmt, alone, star bool) {
	for _, a := range it.TableFuncArgs {
		w.expr(a, sure)
	}
	nest := nestFrom
	if star {
		nest = nestValue
	}
	switch {
	case it.Subquery != nil:
		w.derived = true
		w.sel(it.Subquery, sure, nest)
		return
	case it.Table == "":
		return
	case it.Schema == "" && w.cte(it.Table, sure):
		w.derived = true
		return
	}
	db, kind := w.resolve(it.Schema, it.Table)
	switch kind {
	case "table":
		w.v.add(db, sure)
	case "view":
		w.view(db, it.Table, sure, nest)
	case "eponymous":
		w.v.add("main", sure)
		if n := r33sFoldIdent(it.Table); strings.HasPrefix(n, "pragma_") {
			w.pragmaTable(strings.TrimPrefix(n, "pragma_"), it.TableFuncArgs, sure && alone &&
				core.Where == nil && core.LimitParam == nil && core.Limit == nil)
		}
	default:
		w.v.All = true
	}
}

// pragmaTable is a pragma virtual table's xFilter, which prepares and runs
// "PRAGMA [schema.]name[=arg]" (pragmaVtabFilter) when the scan reaches it.
func (w *cookieWalker) pragmaTable(name string, args []Expr, sure bool) {
	stmt := &PragmaStmt{Name: name}
	for i, a := range args {
		text, ok := cookieLiteralText(a)
		if !ok || i > 1 {
			for _, d := range w.databases(true) {
				w.v.add(d, false)
			}
			return
		}
		if i == 0 {
			stmt.HasValue, stmt.ValueText = true, text
		} else {
			stmt.Schema = text
		}
	}
	w.pragma(stmt, sure)
}

func cookieLiteralText(e Expr) (string, bool) {
	lit, ok := e.(LiteralExpr)
	if !ok {
		return "", false
	}
	switch lit.Val.Typ {
	case Text:
		return string(lit.Val.S), true
	case Int:
		return strconv.FormatInt(lit.Val.I, 10), true
	}
	return "", false
}

// view is a view in database d. Flattened into its user it verifies the
// tables it reads, not itself; a body with a FROM-less core is never
// flattened (sqlite3FlattenSubquery), so it is coded as a view of d. A view
// outside temp reads only its own database's tables.
func (w *cookieWalker) view(d, name string, sure bool, nest cookieNest) {
	var vm *viewMeta
	switch {
	case w.db == nil:
	case d == "main":
		vm = w.db.findViewMetaIn(scopeMain, name)
	case d == "temp":
		vm = w.db.findViewMetaIn(scopeTemp, name)
	}
	if vm == nil || vm.selectStmt == nil {
		w.v.add(d, false)
		return
	}
	body := vm.selectStmt
	fromless := len(body.From) == 0
	for _, arm := range body.Compound {
		fromless = fromless || arm.Stmt != nil && len(arm.Stmt.From) == 0
	}
	w.v.add(d, sure && fromless)
	if !w.deeper() {
		w.depth--
		return
	}
	saved, savedCTEs := w.fixed, w.ctes
	if d != "temp" {
		w.fixed = d
	}
	w.ctes = nil
	w.sel(body, sure, nest)
	w.fixed, w.ctes = saved, savedCTEs
	w.depth--
}

func (w *cookieWalker) window(spec *WindowSpec, sure bool) {
	if spec == nil {
		return
	}
	for _, p := range spec.PartitionBy {
		w.expr(p, sure)
	}
	for _, ot := range spec.OrderBy {
		w.expr(ot.Expr, sure)
	}
	if spec.Frame != nil {
		w.expr(spec.Frame.Start.Offset, sure)
		w.expr(spec.Frame.End.Offset, sure)
	}
}

// cookieFolds is sqlite3ExprAnd replacing "0 AND x" by 0 as it parses.
func cookieFolds(x BinaryExpr) bool {
	return x.Op == "AND" && (isFalseOperand(x.L) || isFalseOperand(x.R)) && !exprHasFuncCall(x.L) && !exprHasFuncCall(x.R)
}

// cookieConst is 1 for an operand C finds always true (EP_IsTrue), 0 always
// false, 2 when that cannot be told, -1 otherwise.
func (w *cookieWalker) cookieConst(e Expr) int {
	switch x := e.(type) {
	case LiteralExpr:
		switch {
		case x.Val.Typ != Int:
		case x.Val.I == 0:
			return 0
		case x.Val.I > 0:
			return 1
		default:
			return 2
		}
	case ColumnExpr:
		if x.FallbackLiteral == nil {
			break
		}
		// TRUE and FALSE are the keywords unless a column takes the name.
		if !w.boolColumns() {
			if x.FallbackLiteral.I != 0 {
				return 1
			}
			return 0
		}
		return 2
	}
	return -1
}

// boolColumns reports whether some table may have a column named true or
// false.
func (w *cookieWalker) boolColumns() bool {
	if w.db == nil || w.cat != nil && len(w.cat.AttachedNames()) > 0 {
		return true
	}
	for _, t := range w.db.tables {
		for _, c := range t.cols {
			if equalFoldName(c.Name, "true") || equalFoldName(c.Name, "false") {
				return true
			}
		}
	}
	return w.derived || len(w.db.views) > 0
}

// simplified is sqlite3ExprSimplifiedAndOr: the operand of an AND or OR that
// C codes in its place, if any. unsure says that cannot be told.
func (w *cookieWalker) simplified(e Expr) (kept Expr, simplified, unsure bool) {
	x, ok := e.(BinaryExpr)
	if !ok || x.Op != "AND" && x.Op != "OR" {
		return e, false, false
	}
	l, _, lu := w.simplified(x.L)
	r, _, ru := w.simplified(x.R)
	lt, rt := w.cookieConst(l), w.cookieConst(r)
	if lu || ru || lt == 2 || rt == 2 {
		return e, false, true
	}
	and := x.Op == "AND"
	switch {
	case lt == 1 || rt == 0:
		if and {
			return r, true, false
		}
		return l, true, false
	case rt == 1 || lt == 0:
		if and {
			return l, true, false
		}
		return r, true, false
	}
	return e, false, false
}

// cond is a WHERE or ON clause, which sqlite3WhereSplit codes term by term.
func (w *cookieWalker) cond(e Expr, sure bool) {
	if x, ok := e.(BinaryExpr); ok && x.Op == "AND" {
		if !cookieFolds(x) {
			w.cond(x.L, sure)
			w.cond(x.R, sure)
		}
		return
	}
	w.expr(e, sure)
}

func (w *cookieWalker) expr(e Expr, sure bool) {
	switch x := e.(type) {
	case nil, LiteralExpr, ParamExpr, ColumnExpr:
	case BinaryExpr:
		if x.Op == "AND" || x.Op == "OR" {
			if cookieFolds(x) {
				return
			}
			if w.simplify != simplifyOff {
				kept, simplified, unsure := w.simplified(x)
				switch {
				case unsure, simplified && w.simplify == simplifyUnsure:
					sure = false
				case simplified:
					w.expr(kept, sure)
					return
				}
			}
		}
		w.expr(x.L, sure)
		w.expr(x.R, sure)
	case UnaryExpr:
		w.expr(x.X, sure)
	case IsNullExpr:
		w.expr(x.X, sure)
	case CollateExpr:
		w.expr(x.X, sure)
	case CastExpr:
		w.expr(x.X, sure)
	case InExpr:
		w.expr(x.X, sure)
		for _, it := range x.List {
			w.expr(it, sure)
		}
		w.sel(x.Sub, sure, nestValue)
	case BetweenExpr:
		w.expr(x.X, sure)
		w.expr(x.Lo, sure)
		w.expr(x.Hi, sure)
	case LikeExpr:
		w.expr(x.X, sure)
		w.expr(x.Pattern, sure)
		w.expr(x.Escape, sure)
	case GlobExpr:
		w.expr(x.X, sure)
		w.expr(x.Pattern, sure)
	case MatchExpr:
		w.expr(x.X, sure)
		w.expr(x.Pattern, sure)
	case FuncExpr:
		for _, a := range x.Args {
			w.expr(a, sure)
		}
		w.expr(x.Filter, sure)
		for _, ot := range x.OrderBy {
			w.expr(ot.Expr, sure)
		}
		w.window(x.Over, sure)
	case CaseExpr:
		w.expr(x.Base, sure)
		for _, wh := range x.Whens {
			w.expr(wh.When, sure)
			w.expr(wh.Then, sure)
		}
		w.expr(x.Else, sure)
	case RowExpr:
		for _, el := range x.Elems {
			w.expr(el, sure)
		}
	case SubqueryExpr:
		w.sel(x.Stmt, sure, nestValue)
	case ExistsExpr:
		w.sel(x.Stmt, sure, nestExists)
	case RaiseExpr:
		w.expr(x.Msg, sure)
	default:
		w.v.All = true
	}
}

func (w *cookieWalker) returning(cols []SelectColumn, sure bool) {
	for _, c := range cols {
		w.expr(c.Expr, sure)
	}
}

// target resolves a write's target: sqlite3BeginWriteOperation verifies its
// database, and the triggers it fires are coded at the top level.
func (w *cookieWalker) target(schema, name string, event triggerEventKind, cols []string, sure bool) {
	d, kind := w.resolve(schema, name)
	if kind != "table" && kind != "view" {
		w.v.All = true
		return
	}
	w.v.add(d, sure)
	w.triggers(d, name, event, cols, sure)
}

func (w *cookieWalker) triggers(d, table string, event triggerEventKind, cols []string, sure bool) {
	if w.db == nil {
		return
	}
	// An attachment's own triggers read only that database, which is
	// verified already; temp's may be on its tables too.
	for _, tr := range w.db.triggers {
		if tr.event != event || !equalFoldName(tr.table, table) {
			continue
		}
		switch d {
		case "temp":
			if !tr.tableIsTemp {
				continue
			}
		case "main":
			if tr.tableIsTemp || tr.tableAttachName != "" {
				continue
			}
		default:
			if !equalFoldName(tr.tableAttachName, d) {
				continue
			}
		}
		if event == triggerUpdate && len(tr.updateCols) > 0 && !cookieColumnsOverlap(tr.updateCols, cols) {
			continue
		}
		if slices.Contains(w.firing, tr) {
			continue
		}
		if !w.deeper() {
			w.depth--
			return
		}
		w.firing = append(w.firing, tr)
		saved, savedCTEs := w.fixed, w.ctes
		w.fixed, w.ctes = "", nil
		if !tr.isTemp {
			w.fixed = d
		}
		w.expr(tr.when, sure)
		for _, b := range tr.body {
			switch {
			case b.insert != nil:
				w.insert(b.insert, sure)
			case b.update != nil:
				w.update(b.update, sure)
			case b.delete != nil:
				w.delete(b.delete, sure)
			case b.sel != nil:
				w.sel(b.sel, sure, nestValue)
			}
		}
		w.firing = w.firing[:len(w.firing)-1]
		w.fixed, w.ctes = saved, savedCTEs
		w.depth--
	}
}

func cookieColumnsOverlap(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if equalFoldName(x, y) {
				return true
			}
		}
	}
	return false
}

func (w *cookieWalker) insert(s *insertStmt, sure bool) {
	pushed := w.pushCTEs(s.ctes)
	defer w.popCTEs(pushed)
	if s.leadingWith && s.selectStmt != nil {
		lead := w.pushCTEs(s.selectStmt.CTEs)
		defer w.popCTEs(lead)
	}
	w.target(s.schema, s.table, triggerInsert, nil, sure)
	for _, row := range s.rows {
		for _, e := range row {
			w.expr(e, sure)
		}
	}
	w.sel(s.selectStmt, sure, nestValue)
	for u := s.upsert; u != nil; u = u.next {
		w.expr(u.targetWhere, sure)
		cols := make([]string, len(u.sets))
		for i, a := range u.sets {
			cols[i] = a.col
			w.expr(a.expr, sure)
		}
		w.expr(u.where, sure)
		if !u.doNothing {
			d, _ := w.resolve(s.schema, s.table)
			w.triggers(d, s.table, triggerUpdate, cols, sure)
		}
	}
	if s.orAction == conflictReplace {
		// REPLACE fires the delete triggers only under recursive_triggers.
		if d, _ := w.resolve(s.schema, s.table); d != "" {
			w.maybeTriggers(d, s.table, triggerDelete)
		}
	}
	w.returning(s.returning, sure)
}

func (w *cookieWalker) maybeTriggers(d, table string, event triggerEventKind) {
	saved := w.v.Sure
	w.v.Sure = nil
	w.triggers(d, table, event, nil, false)
	for _, n := range w.v.Sure {
		w.v.add(n, false)
	}
	w.v.Sure = saved
}

func (w *cookieWalker) update(s *updateStmt, sure bool) {
	pushed := w.pushCTEs(s.ctes)
	defer w.popCTEs(pushed)
	cols := make([]string, len(s.sets))
	for i, a := range s.sets {
		cols[i] = a.col
	}
	w.target(s.schema, s.table, triggerUpdate, cols, sure)
	if s.orAction == conflictReplace {
		if d, _ := w.resolve(s.schema, s.table); d != "" {
			w.maybeTriggers(d, s.table, triggerDelete)
		}
	}
	for i := range s.from {
		w.fromItem(&s.from[i], sure, nil, false, false)
		w.cond(s.from[i].On, sure)
	}
	for _, a := range s.sets {
		w.expr(a.expr, sure)
	}
	w.cond(s.where, sure)
	w.returning(s.returning, sure)
	w.fkActions()
}

func (w *cookieWalker) delete(s *deleteStmt, sure bool) {
	pushed := w.pushCTEs(s.ctes)
	defer w.popCTEs(pushed)
	w.target(s.schema, s.table, triggerDelete, nil, sure)
	w.cond(s.where, sure)
	w.returning(s.returning, sure)
	w.fkActions()
}

// fkActions: an UPDATE or DELETE can cascade into other tables of its
// database, and fire a temp trigger there.
func (w *cookieWalker) fkActions() {
	if w.db == nil || !w.db.fkEnforce {
		return
	}
	for _, tr := range w.db.triggers {
		if tr.isTemp {
			w.v.add("temp", false)
			return
		}
	}
}

// cookieLex is lex without the end token and a closing semicolon.
func cookieLex(text string) ([]token, error) {
	toks, err := lex(text)
	for len(toks) > 0 && (toks[len(toks)-1].kind == tkEOF || toks[len(toks)-1].kind == tkPunct && toks[len(toks)-1].text == ";") {
		toks = toks[:len(toks)-1]
	}
	if err == nil && len(toks) == 0 {
		err = errors.New("empty statement")
	}
	return toks, err
}

func cookieKw(t token, kw string) bool { return t.kind == tkIdent && !t.quoted && t.isKw(kw) }

// cookieTwoPart reads "[schema.]name" at toks[i].
func cookieTwoPart(toks []token, i int) (schema, name string, next int) {
	if i >= len(toks) {
		return "", "", i
	}
	if i+2 < len(toks) && toks[i+1].kind == tkPunct && toks[i+1].text == "." {
		return toks[i].text, toks[i+2].text, i + 3
	}
	return "", toks[i].text, i + 1
}

func (w *cookieWalker) create(text string) {
	toks, err := cookieLex(text)
	if err != nil || len(toks) < 3 {
		w.v.All = true
		return
	}
	i, temp := 1, false
	if cookieKw(toks[i], "TEMP") || cookieKw(toks[i], "TEMPORARY") {
		i, temp = i+1, true
	}
	if cookieKw(toks[i], "UNIQUE") || cookieKw(toks[i], "VIRTUAL") {
		i++
	}
	if i >= len(toks) {
		w.v.All = true
		return
	}
	kind := strings.ToUpper(toks[i].text)
	i++
	ifNotExists := i+2 < len(toks) && cookieKw(toks[i], "IF")
	if ifNotExists {
		i += 3
	}
	schema, name, next := cookieTwoPart(toks, i)
	if name == "" {
		w.v.All = true
		return
	}
	d := "main"
	if schema != "" {
		var ok bool
		if d, ok = w.database(schema); !ok {
			w.v.All = true
			return
		}
	}
	if temp {
		d = "temp"
	}
	switch kind {
	case "TABLE":
		w.v.add(d, true)
		// CREATE TABLE ... AS SELECT codes its SELECT unless the table exists.
		if !ifNotExists || w.kindIn(d, name) == "" {
			for j := next; j < len(toks); j++ {
				if cookieKw(toks[j], "AS") && j+1 < len(toks) && (cookieKw(toks[j+1], "SELECT") || cookieKw(toks[j+1], "VALUES") || cookieKw(toks[j+1], "WITH")) {
					if sel, err := ParseSelect(cookieTail(text, toks[j+1])); err == nil {
						w.sel(sel, true, nestValue)
					} else {
						w.v.All = true
					}
					break
				}
				if toks[j].kind == tkPunct && toks[j].text == "(" {
					break
				}
			}
		}
	case "VIEW":
		w.v.add(d, true)
	case "INDEX", "TRIGGER":
		// The index or trigger goes to its table's database when that is temp
		// and the name is unqualified (sqlite3CreateIndex, sqlite3BeginTrigger).
		for j := next; j+1 < len(toks); j++ {
			if cookieKw(toks[j], "ON") {
				tschema, tname, _ := cookieTwoPart(toks, j+1)
				if schema == "" && !temp && tschema == "" && w.kindIn("temp", tname) != "" {
					d = "temp"
				}
				break
			}
		}
		w.v.add(d, true)
	default:
		w.v.All = true
	}
}

// cookieTail is text from tok on.
func cookieTail(text string, tok token) string {
	if tok.Start >= 0 && tok.Start <= len(text) {
		return text[tok.Start:]
	}
	return text
}

func (w *cookieWalker) drop(text string) {
	toks, err := cookieLex(text)
	if err != nil || len(toks) < 3 {
		w.v.All = true
		return
	}
	kind := strings.ToUpper(toks[1].text)
	i := 2
	ifExists := i+1 < len(toks) && cookieKw(toks[i], "IF")
	if ifExists {
		i += 2
	}
	schema, name, _ := cookieTwoPart(toks, i)
	if w.post {
		// The object is gone, and with it which database held it.
		only := w.cat == nil || len(w.cat.AttachedNames()) == 0 && !w.cat.TempOpen()
		w.verifyNamed(schema, schema != "" || only)
		return
	}
	var d string
	switch kind {
	case "TABLE", "VIEW":
		var k string
		d, k = w.resolve(schema, name)
		if k != "table" && k != "view" {
			d = ""
		}
	case "INDEX":
		d = w.findNamed(schema, name, "index")
	case "TRIGGER":
		d = w.findNamed(schema, name, "trigger")
	default:
		w.v.All = true
		return
	}
	switch {
	case d != "":
		w.v.add(d, true)
	case ifExists:
		w.verifyNamed(schema, true)
	}
}

// findNamed is the database holding an index or trigger named name.
func (w *cookieWalker) findNamed(schema, name, typ string) string {
	has := func(d string) bool {
		switch d {
		case "main", "temp":
			if w.db == nil {
				return false
			}
			scope := scopeMain
			if d == "temp" {
				scope = scopeTemp
			}
			if typ == "index" {
				return w.db.findIndexMetaIn(scope, name) != nil
			}
			return w.db.findTriggerMetaIn(scope, name) != nil
		}
		return w.cat != nil && w.cat.HasObject(d, name, typ)
	}
	if schema != "" {
		if d, ok := w.database(schema); ok && has(d) {
			return d
		}
		return ""
	}
	for _, d := range w.databases(true) {
		if has(d) {
			return d
		}
	}
	return ""
}

// analyze is sqlite3Analyze: every database but temp, one named database, or
// the database of one table or index.
func (w *cookieWalker) analyze(text string) {
	toks, err := cookieLex(text)
	if err != nil {
		w.v.All = true
		return
	}
	if len(toks) == 1 {
		for _, d := range w.databases(false) {
			w.v.add(d, true)
		}
		return
	}
	schema, name, _ := cookieTwoPart(toks, 1)
	if schema == "" {
		if d, ok := w.database(name); ok {
			w.v.add(d, true)
			return
		}
	}
	if d := w.findNamed(schema, name, "index"); d != "" {
		w.v.add(d, true)
		return
	}
	if d, k := w.resolve(schema, name); k == "table" {
		w.v.add(d, true)
		return
	}
	w.v.All = true
}

// reindex is sqlite3Reindex: a write on each database holding an index it
// rebuilds. An unqualified name is a collation first.
func (w *cookieWalker) reindex(text string) {
	toks, err := cookieLex(text)
	if err != nil {
		w.v.All = true
		return
	}
	// has reports whether d holds an index on table (any, for "") using
	// collation coll (any, for "").
	has := func(d, table, coll string) (yes, known bool) {
		if d != "main" && d != "temp" || w.db == nil {
			return false, false
		}
		for _, ix := range w.db.indexes {
			if ix.isTemp != (d == "temp") || table != "" && !equalFoldName(ix.table, table) {
				continue
			}
			if coll == "" || slices.ContainsFunc(ix.colCollation, func(c string) bool { return equalFoldName(c, coll) }) {
				return true, true
			}
		}
		return false, true
	}
	addIf := func(d, table, coll string) {
		switch yes, known := has(d, table, coll); {
		case !known:
			w.v.add(d, false)
		case yes:
			w.v.add(d, true)
		}
	}
	if len(toks) == 1 {
		for _, d := range w.databases(true) {
			addIf(d, "", "")
		}
		return
	}
	schema, name, _ := cookieTwoPart(toks, 1)
	if schema == "" && (equalFoldName(name, "binary") || equalFoldName(name, "nocase") || equalFoldName(name, "rtrim")) {
		for _, d := range w.databases(true) {
			addIf(d, "", name)
		}
		return
	}
	if d, k := w.resolve(schema, name); k == "table" {
		addIf(d, name, "")
		return
	}
	if d := w.findNamed(schema, name, "index"); d != "" {
		w.v.add(d, true)
		return
	}
	w.v.All = true
}

// pragma is pragma.c's sqlite3CodeVerifySchema and
// sqlite3CodeVerifyNamedSchema calls, per pragma.
func (w *cookieWalker) pragma(stmt *PragmaStmt, sure bool) {
	d := "main"
	if stmt.Schema != "" {
		var ok bool
		if d, ok = w.database(stmt.Schema); !ok {
			w.v.All = true
			return
		}
	}
	arg := strings.TrimSpace(stmt.ValueText)
	switch stmt.Name {
	case "page_count", "max_page_count", "incremental_vacuum":
		w.v.add(d, sure)
	case "table_info", "table_xinfo":
		if stmt.HasValue {
			w.verifyNamed(stmt.Schema, sure)
		}
	case "table_list":
		w.verifyNamed(stmt.Schema, sure)
	case "integrity_check", "quick_check":
		if stmt.Schema != "" {
			w.v.add(d, sure)
		} else {
			w.verifyNamed("", sure)
		}
	case "optimize":
		if stmt.Schema != "" {
			if d != "temp" {
				w.v.add(d, sure)
			}
		} else {
			for _, x := range w.databases(false) {
				w.v.add(x, sure)
			}
		}
	case "index_info", "index_xinfo":
		if !stmt.HasValue {
			return
		}
		if x := w.findNamed(stmt.Schema, arg, "index"); x != "" {
			w.v.add(x, sure)
		} else if x, k := w.resolve(stmt.Schema, arg); k == "table" && w.withoutRowid(x, arg) {
			w.v.add(x, sure)
		}
	case "index_list":
		if !stmt.HasValue {
			return
		}
		if x, k := w.resolve(stmt.Schema, arg); k == "table" || k == "view" {
			w.v.add(x, sure)
		}
	case "foreign_key_list":
		if !stmt.HasValue {
			return
		}
		if x, k := w.resolve(stmt.Schema, arg); k == "table" {
			w.foreignKeysOf(x, arg, sure)
		}
	case "foreign_key_check":
		if stmt.HasValue {
			if x, k := w.resolve(stmt.Schema, arg); k == "table" {
				w.foreignKeysOf(x, arg, sure)
			}
			return
		}
		w.foreignKeysOf(d, "", sure)
	}
}

func (w *cookieWalker) withoutRowid(d, name string) bool {
	if w.db == nil || d != "main" && d != "temp" {
		return false
	}
	scope := scopeMain
	if d == "temp" {
		scope = scopeTemp
	}
	t := w.db.findTableMetaIn(scope, name)
	return t != nil && t.withoutRowid
}

// foreignKeysOf adds d when table (any table of d, for "") declares a
// foreign key.
func (w *cookieWalker) foreignKeysOf(d, table string, sure bool) {
	if w.db == nil || d != "main" && d != "temp" {
		w.v.add(d, false)
		return
	}
	for _, t := range w.db.tables {
		if t.isTemp != (d == "temp") || table != "" && !equalFoldName(t.name, table) {
			continue
		}
		if len(w.db.fkOf(t)) > 0 {
			w.v.add(d, sure)
			return
		}
		if r35aContainsFold(t.sql, "references") {
			w.v.add(d, false)
		}
	}
}

// CookieCheckOfError classifies a statement that failed with err.
func CookieCheckOfError(sqlText string, err error) CookieErrCheck {
	verb, _ := LeadingStatementVerb(strings.TrimSpace(sqlText))
	declined := errors.Is(err, errVDBEUnsupported) || strings.Contains(err.Error(), "unsupported")
	if verb == "PRAGMA" {
		// No pragma sets checkSchema, and one this declines is one C runs.
		switch {
		case declined:
			return CookieErrRan
		case cookieMessageIn(err.Error(), cookiePrepareErrors):
			return CookieErrPrepare
		}
		return CookieErrPerhapsRan
	}
	if declined {
		return CookieErrUnknown
	}
	if _, ok := asRaiseError(err); ok {
		return CookieErrRan
	}
	var cf *conflictFailErr
	var st *strictTypeError
	if errors.As(err, &cf) || errors.As(err, &st) {
		return CookieErrRan
	}
	msg := err.Error()
	if cookieMessageIn(msg, cookieRunErrors) {
		return CookieErrRan
	}
	for _, s := range []string{"no such table: ", "no such view: ", "no such index: ", "no such trigger: ",
		"ambiguous column name: ", " has no column named "} {
		if strings.Contains(msg, s) {
			return CookieErrAll
		}
	}
	if strings.Contains(msg, "no such column: ") {
		if verb == "ALTER" {
			return CookieErrPrepare
		}
		return CookieErrAll
	}
	if verb == "CREATE" && cookieCreatesTable(sqlText) {
		// sqlite3StartTable's begin_table_error.
		for _, s := range []string{" already exists", "there is already an index named", "object name reserved for internal use"} {
			if strings.Contains(msg, s) {
				return CookieErrAll
			}
		}
	}
	for _, s := range cookiePrepareErrors {
		if strings.Contains(msg, s) {
			return CookieErrPrepare
		}
	}
	return CookieErrUnknown
}

func cookieMessageIn(msg string, list []string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return strings.Contains(msg, s) })
}

func cookieCreatesTable(text string) bool {
	toks, err := cookieLex(strings.TrimSpace(text))
	if err != nil {
		return false
	}
	for _, t := range toks[1:min(len(toks), 4)] {
		if cookieKw(t, "TABLE") || cookieKw(t, "VIEW") {
			return true
		}
	}
	return false
}

// cookieRunErrors are errors a statement raises while it runs.
var cookieRunErrors = []string{
	"constraint failed", "datatype mismatch", "integer overflow", "too big", "cannot store ",
	"malformed JSON", "JSON path", "JSON cannot", "bad JSON", "error in ",
	"too many levels of trigger recursion", "must be a non-negative integer", "must be a positive integer",
	"Cannot add a REFERENCES column", "Cannot add a NOT NULL column", "Cannot add a column with non-constant default",
	"cannot add a STORED column",
}

// cookiePrepareErrors are errors sqlite3_prepare reports without
// Parse.checkSchema.
var cookiePrepareErrors = []string{
	"syntax error", "incomplete input", "unrecognized token", "no such function: ",
	"wrong number of arguments to function ", "misuse of aggregate", "misuse of window function",
	" values were supplied", "values for ", "already exists", "there is already ", "duplicate column name",
	"no such collation sequence", "too many columns", "term out of range",
	"does not match any column", "do not have the same number of result columns", "row value misused",
	"sub-select returns", "unknown database", "no such database", "may not be", "cannot ", "Cannot ",
	"temporary table name must be unqualified", "not authorized", "is not a function",
	"only a single result allowed", "a GROUP BY clause is required", "aggregate functions are not allowed",
	"HAVING clause on a non-aggregate query", "DISTINCT aggregates must have exactly one argument",
	"no tables specified", "parser stack overflow", "ON clause references tables to its right",
	"a NATURAL join may not have", "too many terms in", "Expression tree is too large",
	"variable number must be between", "too many SQL variables", "unable to identify the object to be reindexed",
	"use DROP ", "AUTOINCREMENT is only allowed", "foreign key mismatch", "too many arguments on ", "has more than one primary key", "unknown table option",
}
