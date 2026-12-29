package engine

import (
	"slices"
	"strings"
)

// CookieTrace follows, while a schema cookie is stale, the databases whose
// cookies one statement's programs check. C codes an OP_Transaction with the
// check for each database whose table, view or virtual table the statement
// opens (sqlite3WhereBegin and sqlite3FindInIndex call sqlite3CodeVerifySchema)
// or writes (sqlite3BeginWriteOperation), and runs them all before the first
// row is read. So each program applies the checks of what it opens as it
// starts, and a statement that never starts one checked nothing.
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
	// pragma does; pragmaRan says it ran.
	pragmas, sources int
	pragmaRan        bool
	db               *DB
	cat              CookieCatalog
	// opened is every database the started programs check, and openedAll
	// that one may check any.
	opened    []string
	openedAll bool
}

// Start follows the next statement, applying its checks to st. db and cat
// are what a pragma table's PRAGMA resolves against.
func (t *CookieTrace) Start(st *PragmaConnState, db *DB, cat CookieCatalog, tempOpen bool) {
	t.on, t.state, t.tempOpen, t.began = true, st, tempOpen, false
	t.db, t.cat = db, cat
	t.pragmas, t.sources, t.pragmaRan = 0, 0, false
	t.opened, t.openedAll = t.opened[:0], false
	clear(t.noted)
	clear(t.pending)
}

// Stop ends the statement. began reports whether a program of it started, and
// unsure whether it named a CTE whose body never ran or a pragma table that
// never ran, whose checks are unknown.
func (t *CookieTrace) Stop() (began, unsure bool) {
	t.on = false
	return t.began, len(t.pending) > 0 || t.pragmas > 1 || t.pragmas == 1 && !t.pragmaRan
}

// Opened reports, after Stop, the databases the statement's programs check:
// all is set when they may check any.
func (t *CookieTrace) Opened() (names []string, all bool) { return t.opened, t.openedAll }

func (db *DB) SetCookieTrace(t *CookieTrace) { db.cookieTrace = t }

// cookieName is the database this session writes.
func (db *DB) cookieName() string {
	if db.localSchema == "" {
		return "main"
	}
	return r33sFoldIdent(db.localSchema)
}

func (p *ReadOnlyPager) SetCookieTrace(t *CookieTrace) { p.cookieTrace = t }

// started applies the checks of prog, which starts on pager p. write is the
// database a write program's targets are in, "" for a read.
func (t *CookieTrace) started(prog *Program, p *ReadOnlyPager, write string) {
	if t.noted[prog] {
		return
	}
	t.began = true
	w := cookieWalk{t: t, write: write}
	w.prog(p, prog)
	t.check(p, CookieVerdict{Sure: w.names, All: w.unsure})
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
	t.state.CheckCookies(v, CookieErrRan, t.tempOpen)
	if p != nil && p.pragmaState != nil && p.pragmaState != t.state {
		p.pragmaState.takeCacheSizes(t.state)
	}
}

// ranPragma applies the checks of the PRAGMA a pragma table's scan ran. Its
// xFilter runs when C's loop reaches it, which only a scan of that table
// alone is sure to do.
func (t *CookieTrace) ranPragma(p *ReadOnlyPager, stmt *PragmaStmt) {
	t.pragmaRan = true
	w := &cookieWalker{db: t.db, cat: t.cat}
	w.pragma(stmt)
	v := w.v
	if t.pragmas != 1 || t.sources != 1 {
		v = CookieVerdict{Maybe: append(v.Maybe, v.Sure...), All: v.All}
	}
	t.check(p, v)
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

// markCookieMaybe marks the subqueries compiled since instruction from, which
// C may not code at all: their tables leave the cookie checks unsure.
func (c *compiler) markCookieMaybe(from int) {
	for _, in := range c.insns[min(from, len(c.insns)):] {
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
