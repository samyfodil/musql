package driver

import (
	"database/sql/driver"
	"fmt"
	"io"
	"time"

	"github.com/samyfodil/musql/engine"
)

// sqliteTimestampFormat is the TEXT layout for binding time.Time arguments,
// matching mattn/go-sqlite3's default format for byte-for-byte round-trips.
const sqliteTimestampFormat = "2006-01-02 15:04:05.999999999-07:00"

// driverValueToEngine converts a driver.Value into engine.Value.
// bool binds as INTEGER 0/1, time.Time as TEXT with sqliteTimestampFormat. A
// nil []byte binds as NULL, as sqlite3_bind_blob binds a NULL pointer; an
// empty one as a zero-length BLOB. A NaN binds as NULL, as
// sqlite3_bind_double and sqlite3_result_double store one.
func driverValueToEngine(v driver.Value) (engine.Value, error) {
	switch x := v.(type) {
	case nil:
		return engine.Value{Typ: engine.Null}, nil
	case int64:
		return engine.Value{Typ: engine.Int, I: x}, nil
	case float64:
		if x != x {
			return engine.Value{Typ: engine.Null}, nil // sqlite3VdbeMemSetDouble
		}
		return engine.Value{Typ: engine.Float, F: x}, nil
	// The kinds Conn.CheckNamedValue lets through unconverted.
	case int:
		return engine.Value{Typ: engine.Int, I: int64(x)}, nil
	case int32:
		return engine.Value{Typ: engine.Int, I: int64(x)}, nil
	case int16:
		return engine.Value{Typ: engine.Int, I: int64(x)}, nil
	case int8:
		return engine.Value{Typ: engine.Int, I: int64(x)}, nil
	case float32:
		if x != x {
			return engine.Value{Typ: engine.Null}, nil
		}
		return engine.Value{Typ: engine.Float, F: float64(x)}, nil
	case bool:
		i := int64(0)
		if x {
			i = 1
		}
		return engine.Value{Typ: engine.Int, I: i}, nil
	case []byte:
		if x == nil {
			return engine.Value{Typ: engine.Null}, nil
		}
		return engine.Value{Typ: engine.Blob, S: append([]byte(nil), x...)}, nil
	case string:
		return engine.Value{Typ: engine.Text, S: []byte(x)}, nil
	case time.Time:
		var buf [64]byte
		b := x.AppendFormat(buf[:0], sqliteTimestampFormat)
		return engine.Value{Typ: engine.Text, S: append([]byte(nil), b...)}, nil
	default:
		return engine.Value{}, fmt.Errorf("driver: unsupported bind argument type %T", v)
	}
}

// engineValueToDriver converts engine.Value into driver.Value:
// Null->nil, Int->int64, Float->float64, Text->string, Blob->[]byte (fresh copy).
// Columns are not converted to time.Time; callers must parse timestamp strings.
func engineValueToDriver(v engine.Value) driver.Value {
	switch v.Typ {
	case engine.Null:
		return nil
	case engine.Int:
		return v.I
	case engine.Float:
		return v.F
	case engine.Text:
		return string(v.S)
	case engine.Blob:
		b := make([]byte, len(v.S))
		copy(b, v.S)
		return b
	default:
		return nil
	}
}

// Rows implements driver.Rows over a fully materialized query result.
type Rows struct {
	cols []string
	rows [][]engine.Value
	pos  int
	slab valueSlab

	// boostText is the current chunk package boost's strings are cut from.
	boostText []byte

	// timeCols and loc are set for connections whose DSN asks for time coercion.
	// timeCols[i] true means column i's DECLARED type should convert to time.Time.
	timeCols []bool
	loc      *time.Location

	// declTypes are the result columns' declared types, when the connection
	// asked for them (Conn.ReportDeclTypes); "" for a column with none.
	declTypes []string

	// locks, for an autocommit read, are the sessions it holds SHARED on
	// while its rows are open (Conn.holdReadLocks).
	locks *rowLocks
}

// rowLocks are a Rows' SHARED locks, held from the first Next that leaves
// rows to deliver until the last is read or Close; wait says they are not
// taken yet.
type rowLocks struct {
	main *engine.Session
	aux  []*engine.Session
	wait bool
}

// lock takes the SHARED locks the rows hold, keeping only those taken. One
// that cannot be had leaves the rows, a snapshot already, as they are.
func (l *rowLocks) lock() {
	l.wait = false
	if l.main != nil {
		if took, err := l.main.BeginStmtRead(); err != nil || !took {
			l.main = nil
		}
	}
	held := l.aux[:0]
	for _, nw := range l.aux {
		if took, err := nw.BeginStmtRead(); err == nil && took {
			held = append(held, nw)
		}
	}
	l.aux = held
}

// unlock gives back what lock took.
func (r *Rows) unlock() {
	l := r.locks
	if l == nil {
		return
	}
	r.locks = nil
	if l.wait {
		return
	}
	if l.main != nil {
		l.main.EndStmtRead()
	}
	for _, nw := range l.aux {
		nw.EndStmtRead()
	}
}

var _ driver.Rows = (*Rows)(nil)

// Columns implements driver.Rows.
func (r *Rows) Columns() []string { return r.cols }

// ColumnTypeDatabaseTypeName implements driver.RowsColumnTypeDatabaseTypeName:
// the column's declared type, "" when it has none or the connection did not ask
// for them (Conn.ReportDeclTypes).
func (r *Rows) ColumnTypeDatabaseTypeName(i int) string {
	if i < len(r.declTypes) {
		return r.declTypes[i]
	}
	return ""
}

// Close implements driver.Rows: the rows are materialized, so it gives back
// only the locks they hold.
func (r *Rows) Close() error {
	r.unlock()
	return nil
}

// Next implements driver.Rows: io.EOF once every row has been delivered.
func (r *Rows) Next(dest []driver.Value) error {
	if r.pos >= len(r.rows) {
		r.unlock()
		return io.EOF
	}
	if r.slab.left == 0 {
		r.slab.fill(r.rows[r.pos:])
	}
	r.slab.left--
	row := r.rows[r.pos]
	r.pos++
	if r.locks != nil && r.locks.wait {
		r.locks.lock()
	}
	for i, v := range row {
		if i < len(r.timeCols) && r.timeCols[i] {
			if tv, ok := declTypeTimeValue(v, r.loc); ok {
				dest[i] = tv
				continue
			}
		}
		dest[i] = r.slab.value(v)
	}
	return nil
}

// execResult implements driver.Result over the (rowsAffected, lastInsertID)
// pair engine.DB.ExecArgs returns (see that method's doc comment for exactly
// when lastInsertID changes vs. stays at its prior value).
type execResult struct {
	rowsAffected int64
	lastInsertID int64
}

var _ driver.Result = (*execResult)(nil)

// discardedResult stands in for a Result nobody reads; see Conn.resultDiscarded.
var discardedResult driver.Result = &execResult{}

func (r *execResult) LastInsertId() (int64, error) { return r.lastInsertID, nil }
func (r *execResult) RowsAffected() (int64, error) { return r.rowsAffected, nil }
