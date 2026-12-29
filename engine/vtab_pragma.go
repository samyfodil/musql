// This file implements SQLite's eponymous "pragma_<name>(...)" table-valued
// functions:
//
//	SELECT * FROM pragma_table_info('t1')
//	SELECT name FROM pragma_table_info WHERE arg='t1'
//	SELECT * FROM pragma_index_xinfo('i1') ORDER BY seqno
//
// Each is a vtab module whose schema is the pragma's own result columns plus
// two hidden inputs, "arg" and "schema", in that order, so a call's first
// argument binds arg and its second schema. Rows come from queryPragmaStmt,
// the same entry point the bare PRAGMA uses, so the two forms agree by
// construction.
//
//   - "SELECT *" shows only the pragma's columns. arg echoes the argument;
//     schema is NULL when not supplied (not 'main').
//   - No argument, a NULL, or a missing table is zero rows, not an error, with
//     the column names still reported.
//   - An explicit schema works; an unattached one errors (queryPragmaStmt's
//     qualifier check).
//   - A parameterless pragma is still a TVF (pragma_user_version) and rejects
//     an argument.
//   - pragma_integrity_check/quick_check take a table name: the argument is
//     quoted into the pragma, so "pragma_integrity_check(1)" is "no such table:
//     1" (the bare pragma's 1 is a max-error count); NULL or none checks
//     everything.
//
// Every pragma C registers one for (Result0 or Result1, mkpragmatab.tcl) is
// wrapped, with the hidden columns its flags give it. function_list and
// module_list answer through their own code (pragma_function_list.go,
// pragma_module_list.go). max_page_count, compile_options and optimize decline
// (pragmaVtabDecline).
//
// table_list and foreign_key_check are wrapped (pragma_table_list.go,
// pragma_fkcheck.go) with two differences:
//
//   - table_list declares only "arg" (its first column is already "schema"),
//     so a second argument is an arity error, matching "too many arguments on
//     pragma_table_list() - max 1".
//   - with no argument, both list everything rather than return zero rows
//     (pragmaVtabAbsentArgListsAll). Their unordered row order is C's hash
//     iteration and not reproduced, so gates use ORDER BY (fkey5.test 13.12);
//     foreign_key_check's content does not depend on order
//     (fkCheckWholeDatabaseRows), except a "foreign key mismatch" whose text
//     would, which declines.
package engine

import (
	"fmt"
	"slices"
)

// pragmaVtabShape is what pragmaVtabConnect (pragma.c) declares for one pragma:
// its result columns (the pragma's own name when mkpragmatab.tcl gives no
// "COLS:"), then "arg HIDDEN" for Result1 and "schema HIDDEN" for
// SchemaOpt|SchemaReq. A call's arguments bind to the hidden ones in order.
//
// With schema and no arg, the echoed schema column is always NULL:
// pragmaVtabFilter stores arguments from azArg[1] up without Result1, while
// pragmaVtabColumn reads azArg[0], never written. And C sets omit=1 in
// pragmaVtabBestIndex, so "WHERE schema='temp'" is not re-tested against that
// NULL. A constraint this engine could not omit (OmittedConjunct: only a lone
// literal) declines.
type pragmaVtabShape struct {
	cols        []string
	arg, schema bool
}

func (s pragmaVtabShape) schemaOnly() bool { return s.schema && !s.arg }

// pragmaVtabShapes restates what queryPragmaStmt returns because Connect must
// declare a schema before any pager exists to ask; pragmaVtabRows asserts the
// two agree.
var pragmaVtabShapes = map[string]pragmaVtabShape{
	"table_info":        {cols: []string{"cid", "name", "type", "notnull", "dflt_value", "pk"}, arg: true, schema: true},
	"table_xinfo":       {cols: []string{"cid", "name", "type", "notnull", "dflt_value", "pk", "hidden"}, arg: true, schema: true},
	"index_list":        {cols: []string{"seq", "name", "unique", "origin", "partial"}, arg: true, schema: true},
	"index_info":        {cols: []string{"seqno", "cid", "name"}, arg: true, schema: true},
	"index_xinfo":       {cols: []string{"seqno", "cid", "name", "desc", "coll", "key"}, arg: true, schema: true},
	"foreign_key_list":  {cols: []string{"id", "seq", "table", "from", "to", "on_update", "on_delete", "match"}, arg: true, schema: true},
	"foreign_key_check": {cols: []string{"table", "rowid", "parent", "fkid"}, arg: true, schema: true},
	"integrity_check":   {arg: true, schema: true},
	"quick_check":       {arg: true, schema: true},
	"table_list":        {cols: []string{"schema", "name", "type", "ncol", "wr", "strict"}, arg: true},
	"optimize":          {arg: true},

	"auto_vacuum":        {schema: true},
	"cache_size":         {schema: true},
	"cache_spill":        {schema: true},
	"journal_mode":       {schema: true},
	"journal_size_limit": {schema: true},
	"locking_mode":       {schema: true},
	"max_page_count":     {schema: true},
	"page_count":         {schema: true},
	"page_size":          {schema: true},
	"synchronous":        {schema: true},

	"analysis_limit":            {},
	"application_id":            {},
	"automatic_index":           {},
	"busy_timeout":              {cols: []string{"timeout"}},
	"cell_size_check":           {},
	"checkpoint_fullfsync":      {},
	"collation_list":            {cols: []string{"seq", "name"}},
	"compile_options":           {},
	"count_changes":             {},
	"data_version":              {},
	"database_list":             {cols: []string{"seq", "name", "file"}},
	"defer_foreign_keys":        {},
	"empty_result_callbacks":    {},
	"encoding":                  {},
	"foreign_keys":              {},
	"freelist_count":            {},
	"full_column_names":         {},
	"fullfsync":                 {},
	"hard_heap_limit":           {},
	"ignore_check_constraints":  {},
	"legacy_alter_table":        {},
	"query_only":                {},
	"read_uncommitted":          {},
	"recursive_triggers":        {},
	"reverse_unordered_selects": {},
	"schema_version":            {},
	"secure_delete":             {},
	"short_column_names":        {},
	"soft_heap_limit":           {},
	"temp_store":                {},
	"threads":                   {},
	"trusted_schema":            {},
	"user_version":              {},
	"writable_schema":           {},
}

func pragmaVtabShapeOf(name string) pragmaVtabShape {
	s := pragmaVtabShapes[name]
	if s.cols == nil {
		s.cols = []string{name}
	}
	return s
}

// pragmaVtabAbsentArgListsAll is the exception to "a missing arg answers zero
// rows" (pragmaVtabRows below): "SELECT * FROM pragma_table_list" with no
// argument lists every table, as these do for theirs.
var pragmaVtabAbsentArgListsAll = map[string]bool{
	"table_list":        true,
	"foreign_key_check": true,
	"integrity_check":   true,
	"quick_check":       true,
}

// pragmaVtabDecline is the table form of the pragmas this engine does not
// answer from a read.
func pragmaVtabDecline(name string) error {
	switch name {
	case "max_page_count":
		return PragmaHasNoMeaningHere(name)
	case "compile_options":
		return fmt.Errorf("%w: pragma_compile_options lists the options C SQLite was built with", errVDBEUnsupported)
	case "optimize":
		return fmt.Errorf("%w: pragma_optimize writes (ANALYZE), which a table-valued read cannot; run PRAGMA optimize", errVDBEUnsupported)
	}
	return nil
}

func init() {
	for name := range pragmaVtabShapes {
		RegisterVtabModule("pragma_"+name, pragmaVtabModule{pragma: name})
	}
}

// Hidden-column positions, relative to the end of the declared schema.
const (
	pragmaVtabHasArg    = 1 << 0
	pragmaVtabHasSchema = 1 << 1
	// pragmaVtabSchemaReapplied: a schema-only pragma's constraint is still in
	// the WHERE.
	pragmaVtabSchemaReapplied = 1 << 2
)

// pragmaVtabModule is the VtabModule for one wrapped pragma.
type pragmaVtabModule struct{ pragma string }

func (m pragmaVtabModule) Connect(args []string) ([]VtabColumn, VirtualTable, error) {
	if len(args) != 0 {
		// Eponymous only: "CREATE VIRTUAL TABLE ... USING pragma_table_info(...)"
		// is not a thing, and neither is a module argument.
		return nil, nil, fmt.Errorf("engine: pragma_%s takes no module arguments", m.pragma)
	}
	shape := pragmaVtabShapeOf(m.pragma)
	cols := make([]VtabColumn, 0, len(shape.cols)+2)
	for _, c := range shape.cols {
		cols = append(cols, VtabColumn{Name: c})
	}
	// NUMERIC, as C's "arg HIDDEN" and "schema HIDDEN" make them (see
	// jsonEachModule.Connect).
	if shape.arg {
		cols = append(cols, VtabColumn{Name: "arg", Hidden: true, NumericAffinity: true})
	}
	if shape.schema {
		cols = append(cols, VtabColumn{Name: "schema", Hidden: true, NumericAffinity: true})
	}
	return cols, pragmaVtabTable{pragma: m.pragma, shape: shape}, nil
}

// pragmaVtabTable is the connected instance. It carries no state beyond the
// pragma's identity: the rows are produced by pragmaVtabRows against the pager,
// which the cursor path never sees.
type pragmaVtabTable struct {
	pragma string
	shape  pragmaVtabShape
}

// OmittedConjunct claims a schema-only pragma's "schema = <literal>" (see
// pragmaVtabShape).
func (m pragmaVtabModule) OmittedConjunct(conj []Expr, scopeName string) int {
	if !pragmaVtabShapes[m.pragma].schemaOnly() {
		return -1
	}
	cols := []columnInfo{{Name: m.pragma}, {Name: "schema"}}
	found := -1
	for i, e := range conj {
		if ci, op, rhs, ok := matchVtabConstraint(e, cols, scopeName); ok && ci == 1 && op == VtabEQ {
			if found >= 0 || !vtabOmitLiteralRHS(rhs) {
				return -1
			}
			found = i
		}
	}
	return found
}

// BestIndex consumes an equality on arg and/or schema, assigning argv slots in
// that fixed order so Filter/pragmaVtabRows can read them positionally. This is
// also what makes the CALL form work: a table-valued call's arguments arrive as
// equality constraints on the hidden columns in declaration order.
func (t pragmaVtabTable) BestIndex(info *VtabIndexInfo) error {
	type target struct {
		col int
		bit int
	}
	// Declaration order, which is what a table-valued call's arguments bind to
	// positionally: arg (unless schemaOnly), then schema (unless singleArg).
	var targets []target
	next, schemaOnly := len(t.shape.cols), t.shape.schemaOnly()
	if t.shape.arg {
		targets = append(targets, target{next, pragmaVtabHasArg})
		next++
	}
	if t.shape.schema {
		targets = append(targets, target{next, pragmaVtabHasSchema})
	}
	argv := 0
	idxNum := 0
	for _, target := range targets {
		// pragmaVtabBestIndex takes nothing when the first hidden column is
		// unconstrained, so "WHERE schema='x'" alone filters the NULL column.
		if target.bit == pragmaVtabHasSchema && !schemaOnly && idxNum&pragmaVtabHasArg == 0 {
			break
		}
		for i, c := range info.Constraints {
			// A schema-only pragma takes the omitted constraint if there is one.
			if c.Usable && c.Op == VtabEQ && c.Column == target.col && info.Usage[i].ArgvIndex == 0 &&
				(!schemaOnly || c.Omitted || !slices.ContainsFunc(info.Constraints, func(o VtabConstraint) bool {
					return o.Usable && o.Op == VtabEQ && o.Column == target.col && o.Omitted
				})) {
				argv++
				info.Usage[i].ArgvIndex = argv
				info.Usage[i].Omit = false // the engine re-applies WHERE; never omit
				idxNum |= target.bit
				if schemaOnly && !c.Omitted {
					idxNum |= pragmaVtabSchemaReapplied
				}
				break
			}
		}
	}
	// An unusable equality on a hidden input rejects the whole plan, without
	// asking whether a usable one already supplied it -- stricter than
	// json_each's and generate_series':
	//
	//	pragma.c:2902  if( pConstraint->iColumn < pTab->iHidden ) continue;
	//	pragma.c:2903  if( pConstraint->op!=SQLITE_INDEX_CONSTRAINT_EQ ) continue;
	//	pragma.c:2904  if( pConstraint->usable==0 ) return SQLITE_CONSTRAINT;
	//
	// Constraints on the pragma's own columns are left to the WHERE. See
	// buildVtabConstraints for why an unresolvable right side is offered
	// unusable.
	for _, c := range info.Constraints {
		if !c.Usable && c.Op == VtabEQ && c.Column >= len(t.shape.cols) {
			return fmt.Errorf("%w: pragma_%s(): its argument depends on another row source, which this engine materializes a virtual table before",
				errVDBEUnsupported, t.pragma)
		}
	}
	info.IdxNum = idxNum
	return nil
}

// Open exists to satisfy VirtualTable. It is never reached: materializeVtab
// routes a pragmaVtabModule through pragmaVtabRows instead, because the rows
// need the pager and a VtabCursor never sees one.
func (t pragmaVtabTable) Open() (VtabCursor, error) {
	return nil, fmt.Errorf("engine: pragma_%s rows come from the pager, not a cursor", t.pragma)
}

// pragmaVtabRows runs the wrapped pragma and returns its rows widened with the
// echoed hidden arg/schema columns, plus 1-based rowids. idxNum/argv are
// BestIndex's own encoding (arg first, then schema).
//
// A missing arg for a pragma that needs one yields ZERO ROWS, never an error --
// the oracle's behavior, and the reason this cannot just refuse the shape.
func (t pragmaVtabTable) pragmaVtabRows(p *ReadOnlyPager, idxNum int, argv []Value) ([][]Value, []int64, error) {
	var argV, schemaV Value
	i := 0
	if idxNum&pragmaVtabHasArg != 0 {
		argV = argv[i]
		i++
	}
	if idxNum&pragmaVtabHasSchema != 0 {
		schemaV = argv[i]
	}
	if idxNum&pragmaVtabSchemaReapplied != 0 {
		return nil, nil, fmt.Errorf("%w: pragma_%s with a schema constraint other than a literal or a call argument", errVDBEUnsupported, t.pragma)
	}
	stmt := &PragmaStmt{Name: t.pragma}
	if argV.Typ != Null {
		stmt.HasValue = true
		stmt.ValueIsString = true
		stmt.ValueText = valueToText(argV)
	}
	if schemaV.Typ != Null {
		stmt.Schema = valueToText(schemaV)
	}
	if p != nil && p.cookieTrace != nil && p.cookieTrace.on {
		p.cookieTrace.ranPragma(p, stmt)
	}
	// No argument (absent, or an explicit NULL) for an arg-taking pragma: zero
	// rows, except the whole-database listings.
	if t.shape.arg && argV.Typ == Null && !pragmaVtabAbsentArgListsAll[t.pragma] && t.pragma != "optimize" {
		return nil, nil, nil
	}
	if err := pragmaVtabDecline(t.pragma); err != nil {
		return nil, nil, err
	}
	// An OBJECT-scoped pragma resolves its object across every attached
	// database, main first -- C SQLite's own pragma resolution. That rule
	// lives in queryPragmaStmt (pragma.go), which both this wrapper and the bare
	// "PRAGMA index_list(...)" spelling go through, so the two cannot drift; it
	// was first needed here when cross-database writes landed (attach_write.go)
	// and the mined corpus caught it immediately (pragma4.test:
	// pragma_index_info('i2') answered ZERO rows for an index living in aux,
	// where C SQLite answers its row).
	cols, rows, err := p.queryPragmaStmt(stmt)
	if err != nil {
		// pragmaVtabFilter prepares "PRAGMA %Q.name", so C's error quotes it.
		if t.shape.schemaOnly() && err.Error() == "engine: unknown database "+stmt.Schema {
			err = fmt.Errorf("engine: unknown database '%s'", stmt.Schema)
		}
		return nil, nil, err
	}
	// The declared schema and the pragma's actual shape must agree; a mismatch
	// means pragmaVtabShapes has drifted from the implementation, which would
	// otherwise surface as silently mislabelled columns.
	own := t.shape.cols
	if len(cols) != len(own) {
		return nil, nil, fmt.Errorf("engine: pragma_%s declares %d columns but PRAGMA %s returned %d",
			t.pragma, len(own), t.pragma, len(cols))
	}
	for i, c := range cols {
		if c != own[i] {
			return nil, nil, fmt.Errorf("engine: pragma_%s declares column %d as %q but PRAGMA %s returned %q",
				t.pragma, i, own[i], t.pragma, c)
		}
	}
	out := make([][]Value, len(rows))
	rowids := make([]int64, len(rows))
	for r, row := range rows {
		full := make([]Value, 0, len(own)+2)
		full = append(full, row...)
		if t.shape.arg {
			full = append(full, argV)
		}
		if t.shape.schemaOnly() {
			full = append(full, Value{}) // see pragmaVtabShape
		} else if t.shape.schema {
			full = append(full, schemaV)
		}
		out[r] = full
		rowids[r] = int64(r + 1)
	}
	return out, rowids, nil
}
