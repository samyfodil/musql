package engine

import (
	"fmt"
	"iter"
	"os"
	"path/filepath"
)

// Building a database from rows supplied by a converter.
// The engine derives table schema from CREATE TABLE text,
// so converters only need to provide catalog entries and row data.
//
// The engine knows nothing about where the rows came from. A converter that
// wants the engine to judge them afterwards opens the result like any other
// database (IntegrityCheck, OpenReader).

// Meta is a database's values that are not rows or schema text: the ones the
// PRAGMAs of the same names read.
type Meta struct {
	SchemaVersion uint32
	UserVersion   uint32
	ApplicationID uint32
	// Encoding is the text encoding every Text value is in; 0 when the database
	// has declared none (an empty one).
	Encoding TextEncoding
	// PageSize is 0 for the default.
	PageSize uint32
	// AutoVacuum is 0 (none), 1 (full) or 2 (incremental).
	AutoVacuum int
	// WAL is "journal_mode=wal".
	WAL bool
	// ChangeCounter and PageCount seed the file's change counter and page
	// count (what a delta names its base by, and what PRAGMA data_version and
	// page_count start from). 0 means 1.
	ChangeCounter, PageCount uint32
}

// TableShape is what a table's CREATE TABLE text says about its rows.
type TableShape struct {
	// Columns is every declared column, in declared order.
	Columns []string
	// Virtual marks each VIRTUAL generated column: it holds no value in a
	// stored row, which skips it.
	Virtual []bool
	// IPK is the INTEGER PRIMARY KEY column, or -1. Its value is the rowid,
	// and a stored row holds NULL in its place.
	IPK int
	// WithoutRowid is a WITHOUT ROWID table; PrimaryKey is its key, in key
	// order.
	WithoutRowid bool
	PrimaryKey   []KeyColumn
}

// KeyColumn is one column of an ordering key.
type KeyColumn struct {
	Column    int // declared column index; -1 for an expression
	Collation string
	Desc      bool
}

// TableShapeOf parses a CREATE TABLE statement into its shape.
func TableShapeOf(createSQL string) (TableShape, error) {
	sh, _, err := tableShapeOf(createSQL)
	return sh, err
}

func tableShapeOf(createSQL string) (TableShape, []columnInfo, error) {
	withoutRowid, _, err := parseTableTailClauses(createSQL)
	if err != nil {
		return TableShape{}, nil, err
	}
	cols, _, specs, err := parseCreateTableColumnsAndAutoIndexes(createSQL, withoutRowid)
	if err != nil {
		return TableShape{}, nil, err
	}
	sh := TableShape{IPK: -1, WithoutRowid: withoutRowid}
	for i, c := range cols {
		sh.Columns = append(sh.Columns, c.Name)
		sh.Virtual = append(sh.Virtual, c.IsGenerated() && !c.GeneratedStored)
		if c.IsRowidAlias && sh.IPK < 0 {
			sh.IPK = i
		}
	}
	if withoutRowid {
		_, bySpec, err := buildAutoIndexes("", cols, specs)
		if err != nil {
			return TableShape{}, nil, err
		}
		pk, err := finalizeWithoutRowidPK("", true, cols, specs, bySpec)
		if err != nil {
			return TableShape{}, nil, err
		}
		for i, ci := range pk.colIdx {
			sh.PrimaryKey = append(sh.PrimaryKey, KeyColumn{Column: ci, Collation: pk.colCollation[i], Desc: pk.colDesc[i]})
		}
	}
	return sh, cols, nil
}

// Builder writes a new database file, a table at a time. Nothing exists at
// path until Finish.
type Builder struct {
	path   string
	w      *segFileWriter
	tables []ConvertedTable
	cat    ConvertedCatalog
	rank   uint32
	meta   Meta
	open   *BuildTable
}

// NewBuilder starts a database that Finish writes to path.
func NewBuilder(path string) (*Builder, error) {
	w, err := newSegFileWriter(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	return &Builder{path: path, w: w}, nil
}

// SetMeta records the database's Meta.
func (b *Builder) SetMeta(m Meta) { b.meta = m }

func (b *Builder) nextRank() uint32 { b.rank++; return b.rank }

// Table starts a table with storage, whose rows Add then supplies in rowid
// order. Catalog entries -- Table and Object both -- are listed in the order
// they are added; catalogRowid is the entry's rowid in sqlite_master.
func (b *Builder) Table(name, createSQL string, catalogRowid int64) (*BuildTable, error) {
	if err := b.closeTable(); err != nil {
		return nil, err
	}
	sh, tcols, err := tableShapeOf(createSQL)
	if err != nil {
		return nil, fmt.Errorf("engine: table %s: %w", name, err)
	}
	ti := len(b.tables)
	b.tables = append(b.tables, ConvertedTable{Name: name, SQL: createSQL, Cols: sh.Columns, IPK: sh.IPK, Rank: b.nextRank(), Rowid: catalogRowid})
	cols := make([]columnInfo, len(sh.Columns))
	for i, n := range sh.Columns {
		cols[i].Name = n
	}
	t := &BuildTable{shape: sh, cut: &segCutter{cols: cols, what: name, emit: func(raw []byte) error { return b.w.addSegment(ti, raw) }}}
	if hasVirtualCols(tcols) {
		t.name, t.cols = name, tcols
		for _, v := range sh.Virtual {
			if !v {
				t.nStored++
			}
		}
	}
	b.open = t
	return t, nil
}

// Object adds a catalog entry without storage of its own: an index (whose
// entries the engine builds from its table's rows), a view, a trigger, a
// virtual table.
func (b *Builder) Object(typ, name, tblName, sql string, catalogRowid int64) {
	b.cat.Objects = append(b.cat.Objects, ConvertedObject{Type: typ, Name: name, TblName: tblName, SQL: sql, Rank: b.nextRank(), Rowid: catalogRowid})
}

// Sequence records an AUTOINCREMENT counter.
func (b *Builder) Sequence(table string, seq int64) {
	b.cat.Sequences = append(b.cat.Sequences, ConvertedSequence{Table: table, Seq: seq})
}

func (b *Builder) closeTable() error {
	if b.open == nil {
		return nil
	}
	t := b.open
	b.open = nil
	return t.cut.flush()
}

// Finish writes the file.
func (b *Builder) Finish() error {
	if err := b.closeTable(); err != nil {
		return err
	}
	m := b.meta
	b.cat.SchemaVersion, b.cat.UserVersion, b.cat.ApplicationID = m.SchemaVersion, m.UserVersion, m.ApplicationID
	b.cat.Encoding, b.cat.PageSize = uint32(m.Encoding), m.PageSize
	b.cat.AutoVacuumPlus1 = uint32(m.AutoVacuum) + 1
	if m.WAL {
		b.cat.JournalWAL = 1
	}
	ctr, pages := max(m.ChangeCounter, 1), max(m.PageCount, 1)
	// Every change to the pair is announced in the lock file's change word
	// (segment_change.go), so a reader's freshness check can skip the stamps.
	endChange, cerr := segChangeBegin(b.path)
	if cerr != nil {
		return cerr
	}
	defer endChange()
	return b.w.finish(b.path, b.tables, b.cat, ctr, pages)
}

// Discard drops whatever Finish has not written; it is safe after Finish.
func (b *Builder) Discard() { b.w.discard() }

// BuildTable is one table of a Builder.
type BuildTable struct {
	shape TableShape
	cut   *segCutter
	n     uint64

	// cols is set for a table with a VIRTUAL generated column, whose rows Add
	// writes at full width (fullRow); nStored is how many columns a stored
	// row holds.
	name    string
	cols    []columnInfo
	nStored int
	calc    []Value
}

// Shape is the table's shape, as its CREATE TABLE text gives it.
func (t *BuildTable) Shape() TableShape { return t.shape }

// Add appends one STORED row: one value per declared column in declared order,
// a VIRTUAL generated column skipped, NULL in the INTEGER PRIMARY KEY's place.
// A row written before an ALTER TABLE ADD COLUMN may be short; its missing
// columns read as their defaults. Rows come in ascending rowid order; a
// WITHOUT ROWID table's rowid is ignored, its identity being its key.
func (t *BuildTable) Add(rowid int64, row []Value) error {
	if t.shape.WithoutRowid {
		t.n++
		rowid = int64(t.n)
	}
	if t.cols != nil {
		row = t.fullRow(rowid, row)
	}
	return t.cut.add(uint64(rowid), row)
}

// fullRow widens a stored row to a cell per declared column, as an INSERT
// writes one: each VIRTUAL cell is the column's value, or NULL where its
// expression raises. The columnar paths read the cells (segment_virtual.go),
// where a read of the row computes them.
func (t *BuildTable) fullRow(rowid int64, stored []Value) []Value {
	row := expandStoredRow(t.cols, stored[:min(len(stored), t.nStored)])
	t.calc = append(t.calc[:0], row...)
	normalizeRowInto(t.calc, t.cols, t.shape.IPK, uint64(rowid))
	computeGeneratedOnRead(t.name, t.cols, t.calc)
	for c, virtual := range t.shape.Virtual {
		if !virtual {
			continue
		}
		if v := t.calc[c]; v.Typ != valueGenErr {
			row[c] = v
		} else {
			row[c] = Value{Typ: Null}
		}
	}
	return row
}

// IntegrityCheckOptions tunes IntegrityCheck.
type IntegrityCheckOptions struct {
	// MaxErrors is PRAGMA integrity_check(N)'s N; 0 means C's default, 100.
	MaxErrors int
	// StoredIndexEntries, when set, supplies an index's entries as another copy
	// of this database stores them, in index order -- ok false for an index it
	// holds none of. The check then holds them against the rows, as C's holds
	// its index b-trees ("row %d missing from index %s", "wrong # of entries in
	// index %s"). Without it an index is derived from the rows and always agrees.
	//
	// It may be asked for an index more than once; each sequence is read at
	// most once, and an entry is not kept past its yield. err reports a copy
	// that could not be read, which leaves the index derived from the rows.
	StoredIndexEntries func(index string) (entries iter.Seq[[]Value], err func() error, ok bool)
}

// IntegrityCheck runs PRAGMA integrity_check over the database at path and
// returns its findings, nil for "ok".
func IntegrityCheck(path string, opts IntegrityCheckOptions) ([]string, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	rp, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer rp.Close()
	rp.storedIndexEntries = opts.StoredIndexEntries
	q := `PRAGMA integrity_check`
	if opts.MaxErrors > 0 {
		q = fmt.Sprintf(`PRAGMA integrity_check(%d)`, opts.MaxErrors)
	}
	_, rows, err := rp.Query(q)
	if err != nil {
		return nil, err
	}
	if len(rows) == 1 && len(rows[0]) == 1 && string(rows[0][0].S) == "ok" {
		return nil, nil
	}
	var found []string
	for _, r := range rows {
		if len(r) > 0 {
			found = append(found, string(r[0].S))
		}
	}
	return found, nil
}
