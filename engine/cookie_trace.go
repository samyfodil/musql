package engine

import (
	"cmp"
	"errors"
	"slices"
	"strings"
)

// CookieTrace follows, while a schema cookie is stale, the databases whose
// cookies one statement checks. C codes an OP_Transaction with the check for
// each database whose table, view or virtual table the statement opens
// (sqlite3WhereBegin and sqlite3FindInIndex call sqlite3CodeVerifySchema) or
// writes (sqlite3BeginWriteOperation), and runs them all before the first row
// is read. So each program applies the checks of what it opens as it starts,
// and a statement that never starts one checked nothing.
//
// A DDL statement, ANALYZE, REINDEX and a PRAGMA run no program this sees:
// their implementations call verify where C's entry points call
// sqlite3CodeVerifySchema and sqlite3BeginWriteOperation. Those checks apply
// once the statement runs (run), or when it ends without an error.
type CookieTrace struct {
	on       bool
	state    *PragmaConnState
	tempOpen bool
	began    bool
	noted    map[*Program]bool
	// pending is the CTE bodies a started program names that were not
	// compiled yet: a body is compiled when it first runs (resolveCTERows).
	pending map[*cteBinding]bool
	// pragmas counts the pragma_* tables the programs scan, and sources every
	// table, view, subquery and CTE they read or write. A pragma table's xFilter
	// prepares and runs its PRAGMA (pragmaVtabFilter), which verifies what that
	// pragma does; pragmaRan says it ran, and pragmaMaybe that what it verifies
	// may not be checked.
	pragmas, sources       int
	pragmaRan, pragmaMaybe bool
	// foldFailed says a program the compile ran for a value failed: C fails as
	// its own program runs, after its checks.
	foldFailed bool
	// ddl says a DDL statement is being carried out (inDDL).
	ddl bool
	cat CookieCatalog
	// verified is what verify recorded before the statement ran, Sure and
	// Maybe.
	verified CookieVerdict
	// opened is every database the statement checks, and openedAll that it may
	// check any.
	opened    []string
	openedAll bool
}

// CookieCatalog is the connection's attached databases.
type CookieCatalog interface {
	// AttachedNames lists them in attach order.
	AttachedNames() []string
}

// CookieVerdict is which databases' cookies a statement verified: Sure ones,
// and Maybe ones C may have optimized the code naming away. All is a
// statement that may have verified any, Every one that verified every one
// (schemaIsValid). Names are lower case.
type CookieVerdict struct {
	Sure, Maybe []string
	All, Every  bool
}

// checkSchemaError is an error C raises with Parse.checkSchema set: a name
// that did not resolve, or a name CREATE finds taken, which a stale schema may
// explain. sqlite3Prepare then checks every cookie (schemaIsValid, prepare.c).
type checkSchemaError struct{ err error }

func (e *checkSchemaError) Error() string { return e.err.Error() }
func (e *checkSchemaError) Unwrap() error { return e.err }

func checkSchema(err error) error { return &checkSchemaError{err} }

// prepareError is an error C raises preparing the statement that this engine
// raises as it runs: C checked nothing.
type prepareError struct{ err error }

func (e *prepareError) Error() string { return e.err.Error() }
func (e *prepareError) Unwrap() error { return e.err }

// keepCheckSchema is restated, an error that replaces err, marked as err is.
func keepCheckSchema(err, restated error) error {
	var cs *checkSchemaError
	if errors.As(err, &cs) {
		return checkSchema(restated)
	}
	return restated
}

// Start follows the next statement, applying its checks to st.
func (t *CookieTrace) Start(st *PragmaConnState, cat CookieCatalog, tempOpen bool) {
	t.on, t.state, t.tempOpen, t.began, t.ddl = true, st, tempOpen, false, false
	t.cat = cat
	t.pragmas, t.sources, t.pragmaRan, t.pragmaMaybe, t.foldFailed = 0, 0, false, false, false
	t.verified = CookieVerdict{Sure: t.verified.Sure[:0], Maybe: t.verified.Maybe[:0]}
	t.opened, t.openedAll = t.opened[:0], false
	clear(t.noted)
	clear(t.pending)
}

// On reports whether a statement is being followed.
func (t *CookieTrace) On() bool { return t != nil && t.on }

// Stop ends the statement, which ended with err, and applies what it checked
// that no program applied as it started. It reports every database the
// statement checked; prepared is false when it failed to prepare, checking
// nothing.
func (t *CookieTrace) Stop(err error) (v CookieVerdict, prepared bool) {
	t.on = false
	prepared = true
	var cs *checkSchemaError
	var pe *prepareError
	switch {
	case err == nil:
		v.Sure, v.Maybe = t.verified.Sure, t.verified.Maybe
	case errors.As(err, &cs):
		v.Every = true
	case errors.As(err, &pe):
		prepared = false
	case errors.Is(err, errVDBEUnsupported):
		// Declined: C may have run it.
		v.All = true
	case t.began:
	case t.foldFailed:
		v.All = true
	case len(t.verified.Sure)+len(t.verified.Maybe) > 0:
		// A prepare error past a check C may have coded before it.
		v.Maybe = slices.Concat(t.verified.Sure, t.verified.Maybe)
	default:
		prepared = false
	}
	if prepared && (len(t.pending) > 0 || t.pragmas > 1 || t.pragmas == 1 && !t.pragmaRan) {
		// A CTE body or a pragma table that never ran, whose checks are unknown.
		v.All = true
	}
	t.state.CheckCookies(v, t.tempOpen)
	v.Sure = slices.Concat(v.Sure, t.opened)
	v.All = v.All || t.openedAll
	return v, prepared
}

func (t *CookieTrace) running() bool { return t != nil && t.on }

// attached is every attached database's name.
func (t *CookieTrace) attached() []string {
	if !t.running() || t.cat == nil {
		return nil
	}
	return t.cat.AttachedNames()
}

// verify is sqlite3CodeVerifySchema for databases names, by a statement
// that runs on p (nil for a write session's DDL).
func (t *CookieTrace) verify(p *ReadOnlyPager, names ...string) {
	if t.running() {
		t.note(p, !t.pragmaMaybe, names)
	}
}

// verifyMaybe is verify for databases C may not check.
func (t *CookieTrace) verifyMaybe(p *ReadOnlyPager, names ...string) { t.note(p, false, names) }

func (t *CookieTrace) note(p *ReadOnlyPager, sure bool, names []string) {
	if !t.running() {
		return
	}
	for i, n := range names {
		names[i] = cookieDatabase(n)
	}
	var v CookieVerdict
	list := &v.Sure
	if !t.began {
		v = t.verified
		defer func() { t.verified = v }()
	}
	if !sure {
		list = &v.Maybe
	}
	for _, n := range names {
		if !slices.Contains(*list, n) {
			*list = append(*list, n)
		}
	}
	if t.began {
		t.check(p, v)
	}
}

// verifyNamed is sqlite3CodeVerifyNamedSchema: database schema, or every
// one. Temp is named even when closed, where it has no stale cookie.
func (t *CookieTrace) verifyNamed(p *ReadOnlyPager, schema string) {
	if !t.running() {
		return
	}
	if schema != "" {
		t.verify(p, schema)
		return
	}
	t.verify(p, "main", "temp")
	t.verify(p, t.attached()...)
}

// pragmaVerify is pragma.c's checks for the pragmas whose qualifier alone
// says what they verify, run in a session or on a pager whose own database is
// main. The pragmas that resolve an object verify where they find it.
func (t *CookieTrace) pragmaVerify(p *ReadOnlyPager, stmt *PragmaStmt, main string) {
	if !t.running() {
		return
	}
	schema := cookieQualifier(stmt.Schema, main)
	switch stmt.Name {
	case "page_count", "max_page_count", "incremental_vacuum":
		t.verify(p, cmp.Or(schema, main))
	case "table_info", "table_xinfo":
		if stmt.HasValue {
			t.verifyNamed(p, schema)
		}
	case "table_list", "integrity_check", "quick_check":
		t.verifyNamed(p, schema)
	case "optimize":
		// Every database but temp.
		switch {
		case schema == "":
			t.verify(p, main)
			t.verify(p, t.attached()...)
		case !isTempSchemaQualifier(schema):
			t.verify(p, schema)
		}
	}
}

// run marks where a statement that runs no program starts to run: what it
// verified is checked from here, and a later error is one C raises as it runs.
func (t *CookieTrace) run() {
	if !t.running() || t.began {
		return
	}
	t.began = true
	t.check(nil, t.verified)
	t.verified = CookieVerdict{Sure: t.verified.Sure[:0], Maybe: t.verified.Maybe[:0]}
}

func (db *DB) SetCookieTrace(t *CookieTrace) { db.cookieTrace = t }

// trace is the trace following this statement, or nil.
func (db *DB) trace() *CookieTrace {
	if db == nil || !db.cookieTrace.running() {
		return nil
	}
	return db.cookieTrace
}

func (p *ReadOnlyPager) trace() *CookieTrace {
	if p == nil || !p.cookieTrace.running() {
		return nil
	}
	return p.cookieTrace
}

// cookieName is the database this session writes.
func (db *DB) cookieName() string {
	if db.localSchema == "" {
		return "main"
	}
	return r33sFoldIdent(db.localSchema)
}

// cookieOf is the database of an object of this session, temp's or its own.
func (db *DB) cookieOf(temp bool) string {
	if temp {
		return "temp"
	}
	return db.cookieName()
}

// cookieQualifier is the database a qualifier names in a session or pager
// whose own database is main, "" for none: the driver rewrites an attached
// database's qualifier to main.
func cookieQualifier(schema, main string) string {
	switch {
	case schema == "":
		return ""
	case isTempSchemaQualifier(schema):
		return "temp"
	case equalFoldName(schema, "main"):
		return main
	}
	return schema
}

// cookieScope is the database a DDL qualifier's scope names, "" for none.
func (db *DB) cookieScope(scope schemaScope) string {
	switch scope {
	case scopeTemp:
		return "temp"
	case scopeMain:
		return db.cookieName()
	}
	return ""
}

// cookieName is the database this pager reads.
func (p *ReadOnlyPager) cookieName() string {
	if p.localSchema == "" {
		return "main"
	}
	return r33sFoldIdent(p.localSchema)
}

// cookieOfRow is the database of r, an object of this pager's schema.
func (p *ReadOnlyPager) cookieOfRow(r *SchemaRow) string {
	if r.Temp {
		return "temp"
	}
	return p.cookieName()
}

func (p *ReadOnlyPager) SetCookieTrace(t *CookieTrace) { p.cookieTrace = t }

// started applies the checks of prog, which starts on pager p. write is the
// database a write program's targets are in, "" for a read.
func (t *CookieTrace) started(prog *Program, p *ReadOnlyPager, write string) {
	if t.noted[prog] || t.ddl {
		return
	}
	t.run()
	w := cookieWalk{t: t, write: write}
	w.prog(p, prog)
	t.check(p, CookieVerdict{Sure: w.names, All: w.unsure})
}

// inDDL marks a DDL statement being carried out: it verifies where C's
// program would, and the programs it runs on the way are its own.
func (t *CookieTrace) inDDL(on bool) (restore func()) {
	if !t.running() {
		return func() {}
	}
	was := t.ddl
	t.ddl = on
	return func() { t.ddl = was }
}

func (t *CookieTrace) check(p *ReadOnlyPager, v CookieVerdict) {
	for _, d := range slices.Concat(v.Sure, v.Maybe) {
		if !slices.Contains(t.opened, d) {
			t.opened = append(t.opened, d)
		}
	}
	t.openedAll = t.openedAll || v.All
	if t.state == nil {
		return
	}
	t.state.CheckCookies(v, t.tempOpen)
	if p != nil && p.pragmaState != nil && p.pragmaState != t.state {
		p.pragmaState.takeCacheSizes(t.state)
	}
}

// ranPragma follows the PRAGMA a pragma table's scan runs. Its xFilter runs
// when C's loop reaches it, which only a scan of that table alone is sure to
// do: elsewhere what the PRAGMA verifies may not be checked.
func (t *CookieTrace) ranPragma() (done func()) {
	t.pragmaRan = true
	was := t.pragmaMaybe
	t.pragmaMaybe = t.pragmas != 1 || t.sources != 1
	return func() { t.pragmaMaybe = was }
}

// besideBoolKeyword reports an AND or OR beside a bare TRUE or FALSE, which C
// resolves to a constant and simplifies (sqlite3ExprSimplifiedAndOr) and this
// compile codes as a column reference that may fall back to one.
func besideBoolKeyword(x BinaryExpr) bool {
	for _, e := range [2]Expr{x.L, x.R} {
		if ce, ok := e.(ColumnExpr); ok && ce.FallbackLiteral != nil && ce.Qualifier == "" {
			return true
		}
	}
	return false
}

// keptFoldUnsure marks a program whose WHERE keeps a subquery C's parse drops
// (keptFold): the checks of that subquery are not C's.
func keptFoldUnsure(prog **Program, kept bool) {
	if kept && *prog != nil {
		(*prog).cookieMaybe = true
	}
}

// markCookieMaybe marks the subqueries compiled since instruction from, which
// C may not code at all: their tables leave the cookie checks unsure.
func (c *compiler) markCookieMaybe(from int) { subqueriesMaybe(c.insns[min(from, len(c.insns)):]) }

// keptFoldWrite is keptFoldUnsure for a write, whose target C writes either
// way: only its subqueries are unsure.
func keptFoldWrite(prog **Program, kept bool) {
	if kept && *prog != nil {
		subqueriesMaybe((*prog).Insns)
	}
}

func subqueriesMaybe(insns []Instruction) {
	for _, in := range insns {
		var sub *Program
		switch p4 := in.P4.(type) {
		case *Program:
			sub = p4
		case *inSubPlan:
			sub = p4.prog
		case *rowSubPlan:
			sub = p4.prog
		case *inlinedBody:
			sub = p4.sub
		}
		if sub != nil {
			sub.cookieMaybe = true
		}
	}
}

// execFold runs a program the compile evaluates for a value it codes in, a
// LIMIT or OFFSET: what it reads counts, but it is not the statement's own.
func (p *ReadOnlyPager) execFold(prog *Program, args []Value) ([][]Value, error) {
	if p == nil || p.cookieTrace == nil || !p.cookieTrace.on {
		return prog.exec(p, args)
	}
	t := p.cookieTrace
	began := t.began
	rows, err := prog.exec(p, args)
	t.began = began
	t.foldFailed = t.foldFailed || err != nil
	return rows, err
}

// ranCTE notes that b's body ran, which a program of its own started.
func (t *CookieTrace) ranCTE(b *cteBinding) { delete(t.pending, b) }

// cookieWalk collects the databases a program and every program it runs open.
// Like programReadsTable it fails closed: a payload it does not know may open
// any table, which makes it unsure.
type cookieWalk struct {
	t       *CookieTrace
	write   string
	names   []string
	unsure  bool
	derived map[*derivedSource]bool
	depth   int
}

func (w *cookieWalk) add(name string) {
	if !slices.Contains(w.names, name) {
		w.names = append(w.names, name)
	}
}

// open adds the database dbIdx names to a program running on q (dbIndexOf).
func (w *cookieWalk) open(q *ReadOnlyPager, dbIdx int) {
	w.t.sources++
	switch {
	case q == nil:
		w.unsure = true
	case dbIdx == 0 && q.localSchema == "":
		w.add("main")
	case dbIdx == 0:
		w.add(r33sFoldIdent(q.localSchema))
	case dbIdx-1 < len(q.attachedReaders):
		w.add(r33sFoldIdent(q.attachedReaders[dbIdx-1].name))
	default:
		w.unsure = true
	}
}

// target adds the database a write to tbl goes to.
func (w *cookieWalk) target(temp bool) {
	w.t.sources++
	switch {
	case temp:
		w.add("temp")
	case w.write != "":
		w.add(w.write)
	default:
		w.unsure = true
	}
}

func (w *cookieWalk) prog(q *ReadOnlyPager, prog *Program) {
	if prog == nil || w.t.noted[prog] {
		return
	}
	if w.t.noted == nil {
		w.t.noted = map[*Program]bool{}
	}
	w.t.noted[prog] = true
	if w.depth++; w.depth > 1 {
		// A subquery may decide whether a scan beside it runs.
		w.t.sources++
	}
	defer func() { w.depth-- }()
	if prog.cookieMaybe {
		w.unsure = true
		return
	}
	for _, v := range prog.verifies {
		w.prog(q, v)
	}
	if prog.Compound != nil {
		for _, arm := range prog.Compound.arms {
			w.prog(q, arm)
		}
		w.prog(q, prog.Compound.bounds)
	}
	for i := range prog.Insns {
		in := &prog.Insns[i]
		switch p4 := in.P4.(type) {
		case nil, string, int64, float64, int, uint32, []byte, []int, []string, affinity, *ScalarFunction,
			*recQueueSpec, *sorterKeyInfo, *indexSeekHint, *autoIndexKey, *sortedSeekHint, *indexUnionHint,
			*inListPlan, *matchCompileInfo, *multiOrOrder, *distinctBestPlan, *groupBatchPlan, *groupCut, groupCap,
			recView, recBorrow, *recUnpack, *recResult, *windowAppendShape, *hashAggDrain, *txnPlan, *ddlPlan,
			// The segment peepholes keep the loop they guard, and its opens.
			*segFilterPlan, *segRowFilter:
		case *resolvedTable:
			if in.Op == OpOpenRead {
				w.open(q, in.P3)
			}
		case *tableMeta:
			w.target(p4 != nil && p4.isTemp)
		case *typeCheckPlan:
			w.target(p4.tbl != nil && p4.tbl.isTemp)
		case *insertPlan:
			w.target(p4.tbl != nil && p4.tbl.isTemp)
			w.fire(q, p4.replaceDelBefore)
			w.fire(q, p4.replaceDelAfter)
		case *updatePlan:
			w.target(p4.tbl != nil && p4.tbl.isTemp)
			w.fire(q, p4.replaceDelBefore)
			w.fire(q, p4.replaceDelAfter)
			w.fire(q, p4.upsertBefore)
			w.fire(q, p4.upsertAfter)
		case *upsertPlan:
			w.target(p4.tbl != nil && p4.tbl.isTemp)
		case *vtabInsertPlan:
			w.target(p4.vm != nil && p4.vm.isTemp)
		case *vtabWritePlan:
			w.target(p4.vm != nil && p4.vm.isTemp)
		case *triggerFirePlan:
			w.fire(q, p4)
		case *Program:
			w.prog(q, p4)
		case *inSubPlan:
			w.prog(q, p4.prog)
		case *rowSubPlan:
			w.prog(q, p4.prog)
		case *inlinedBody:
			w.prog(q, p4.sub)
		case *aggPlan:
			w.agg(q, p4)
		case *aggResultInfo:
			w.agg(q, p4.plan)
		case *derivedSource:
			if !w.derived[p4] {
				if w.derived == nil {
					w.derived = map[*derivedSource]bool{}
				}
				w.derived[p4] = true
				w.source(q, p4)
			}
		default:
			w.unsure = true
		}
	}
}

// fire walks the trigger programs a write codes (sqlite3CodeRowTrigger).
func (w *cookieWalk) fire(q *ReadOnlyPager, plan *triggerFirePlan) {
	if plan == nil {
		return
	}
	for _, ct := range plan.triggers {
		// An INSTEAD OF trigger's view is written where it is.
		if ct.tr != nil {
			w.target(ct.tr.tableIsTemp)
		}
		w.prog(q, ct.when)
		for _, body := range ct.body {
			w.prog(q, body)
		}
	}
}

// agg walks the programs an aggregate's items compile to (aggPlanReadsTable).
func (w *cookieWalk) agg(q *ReadOnlyPager, plan *aggPlan) {
	if plan == nil {
		return
	}
	items := append([]*itemPlan{plan.havingPlan}, plan.outPlans...)
	for _, o := range plan.orderPlans {
		items = append(items, o.item)
	}
	for _, it := range items {
		if it != nil && it.prog != nil {
			w.prog(q, it.prog.prog)
		}
	}
}

func (w *cookieWalk) source(q *ReadOnlyPager, ds *derivedSource) {
	switch {
	case ds == nil:
		w.unsure = true
	case ds.recSelf != nil:
	case ds.catalogScope == scopeTemp:
		w.t.sources++
		w.add("temp")
	case ds.catalogScope != scopeAny:
		w.open(q, ds.dbIdx)
	case ds.vtabWrite != nil:
		w.target(ds.vtabWrite.isTemp)
	case ds.schemaWrite:
		w.target(false)
	case ds.vtab != nil:
		// An eponymous table is main's whatever the qualifier
		// (sqlite3VtabEponymousTableInit); a declared one its own database's.
		if o := q.forDB(ds.dbIdx); o != nil {
			if _, _, declared, err := o.createdVtabDef(ds.vtab.Table); err == nil && !declared {
				w.t.sources++
				w.add("main")
				if strings.HasPrefix(strings.ToLower(ds.vtab.Table), "pragma_") {
					w.t.pragmas++
				}
				return
			}
		}
		w.open(q, ds.dbIdx)
	case ds.cte != nil:
		w.cte(q, ds.cte)
	case ds.prog != nil:
		// A view C did not flatten is a FROM item of the view's database.
		if ds.view {
			w.open(q, ds.dbIdx)
		} else {
			w.t.sources++
		}
		run := ds.pager
		if run == nil {
			run = q.forDB(ds.dbIdx)
		}
		if run == nil {
			w.unsure = true
			return
		}
		w.prog(run, ds.prog)
	default:
		w.unsure = true
	}
	if ds != nil && ds.firingCTE != nil {
		w.cte(q, ds.firingCTE)
	}
}

func (w *cookieWalk) cte(q *ReadOnlyPager, ref *cteRef) {
	w.t.sources++
	w.prog(q, ref.queue)
	w.prog(q, ref.flatBody)
	if ref.queue != nil || ref.recSelf != nil {
		return
	}
	if body := ref.binding.body.Load(); body != nil {
		w.prog(q, body)
		return
	}
	if w.t.pending == nil {
		w.t.pending = map[*cteBinding]bool{}
	}
	w.t.pending[ref.binding] = true
}
