package compat

// A column's declared type is the text as written (sqlite3AddColumn keeps the
// span of its type tokens), so "DECIMAL(10, 2)" reports its space, through a
// table, a view, PRAGMA table_info, after ALTER TABLE ADD COLUMN and after the
// schema is read back from the file.

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func declTypeTranscript(t *testing.T, driver, path string, setup []string) string {
	t.Helper()
	ctx := context.Background()
	var b strings.Builder
	session := func() (*sql.DB, *sql.Conn) {
		db, err := sql.Open(driver, path)
		if err != nil {
			t.Fatalf("%s open: %v", driver, err)
		}
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("%s conn: %v", driver, err)
		}
		// musql reports declared types only when asked; mattn always does.
		err = conn.Raw(func(dc any) error {
			if r, ok := dc.(interface{ ReportDeclTypes(bool) }); ok {
				r.ReportDeclTypes(true)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%s raw: %v", driver, err)
		}
		return db, conn
	}
	read := func(conn *sql.Conn) {
		for _, q := range []string{`SELECT * FROM t`, `SELECT * FROM v`, `SELECT * FROM w`,
			`SELECT type FROM pragma_table_info('t')`, `SELECT typeof(a), typeof(b), typeof(d), typeof(g) FROM t`} {
			rows, err := conn.QueryContext(ctx, q)
			if err != nil {
				fmt.Fprintf(&b, "%s: err\n", q)
				continue
			}
			cts, err := rows.ColumnTypes()
			if err != nil {
				t.Fatalf("%s: %s column types: %v", driver, q, err)
			}
			fmt.Fprintf(&b, "%s:", q)
			for _, ct := range cts {
				fmt.Fprintf(&b, " %q", ct.DatabaseTypeName())
			}
			for rows.Next() {
				cells := make([]any, len(cts))
				ptrs := make([]any, len(cts))
				for i := range cells {
					ptrs[i] = &cells[i]
				}
				if err := rows.Scan(ptrs...); err != nil {
					t.Fatalf("%s: scan: %v", driver, err)
				}
				fmt.Fprintf(&b, " |%v", cells)
			}
			rows.Close()
			b.WriteByte('\n')
		}
	}
	db, conn := session()
	for _, s := range setup {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			fmt.Fprintf(&b, "%s: err\n", s)
		}
	}
	read(conn)
	conn.Close()
	db.Close()
	db, conn = session()
	b.WriteString("reopened\n")
	read(conn)
	conn.Close()
	db.Close()
	return b.String()
}

func TestDeclTypeKeepsSpanMatchesOracle(t *testing.T) {
	cases := map[string][]string{
		"rowid": {
			"CREATE TABLE t(a DECIMAL(10, 2), b DECIMAL( 10 , 2 ), c VARCHAR (20), d int   unsigned, e \"weird  type\"," +
				" f DOUBLE\n\tPRECISION, g INT /* c */ EGER, h integer, i NUMERIC(5,  -2), j BIGINT(+3, -4)," +
				" k character varying ( 255 ), l [my  type], m 'sing  le' NOT NULL DEFAULT 1, n Text)",
			`ALTER TABLE t ADD COLUMN o DECIMAL(4, 1) DEFAULT 2`,
			`CREATE VIEW v AS SELECT a, b, c, d, o FROM t`,
			`CREATE VIEW w AS SELECT x.k, y.i FROM t x JOIN t y USING(a)`,
			`INSERT INTO t(a,b,d,g) VALUES('1.50', ' 7 ', '3', '4.0')`,
		},
		"without-rowid": {
			"CREATE TABLE t(a DECIMAL(10, 2) PRIMARY KEY, b DECIMAL( 10 , 2 ), c VARCHAR (20), d int   unsigned, g INT /* c */ EGER) WITHOUT ROWID",
			`ALTER TABLE t ADD COLUMN o DECIMAL(4, 1)`,
			`CREATE VIEW v AS SELECT a, b, c, d, o FROM t`,
			`CREATE VIEW w AS SELECT * FROM t`,
			`INSERT INTO t(a,b,d,g) VALUES('1.50', ' 7 ', '3', '4.0')`,
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			got := declTypeTranscript(t, "sqlite", filepath.Join(dir, "musql.db"), setup)
			want := declTypeTranscript(t, "sqlite3", filepath.Join(dir, "cgo.db"), setup)
			if got != want {
				t.Errorf("DIVERGES\ncgo:\n%s\nmusql:\n%s", want, got)
			}
		})
	}
}
