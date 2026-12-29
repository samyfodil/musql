package compat

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/samyfodil/musql/driver"
)

// pinnedCase is one query of TestGroupByPinnedTerm. ordered marks a query whose
// row order C fixes: an ORDER BY the pinned term satisfies, or the grouping it
// lets C skip the sorter for.
type pinnedCase struct {
	q       string
	args    []any
	ordered bool
}

// TestGroupByPinnedTerm: an ORDER BY, GROUP BY or DISTINCT term pinned by
// "X = expr", whose expr reads only outer loops, is satisfied in C
// (wherePathSatisfiesOrderBy), and sqlite3WhereFindTerm makes no affinity
// check finding that term. A comparison whose affinity converts the column
// admits several stored values, C skips the sorter, and what compares
// adjacent rows as stored -- the grouping, a DISTINCT, a partial sort's
// batches, a window's partitions -- starts anew at each change (#788).
func TestGroupByPinnedTerm(t *testing.T) {
	base := []string{
		`CREATE TABLE i(id INTEGER PRIMARY KEY, k INTEGER, t TEXT)`,
		`INSERT INTO i VALUES(1, 5, '5'), (2, 5, '5.0')`,
		`CREATE TABLE big(id INTEGER PRIMARY KEY, k TEXT, n INTEGER, b, c TEXT COLLATE NOCASE, d TEXT)`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<12)
		 INSERT INTO big SELECT x,
		   CASE x%4 WHEN 0 THEN '5' WHEN 1 THEN '05' WHEN 2 THEN '5.0' ELSE 'x' END,
		   x%3,
		   CASE x%4 WHEN 0 THEN 5 WHEN 1 THEN '5' WHEN 2 THEN 5.0 ELSE '05' END,
		   CASE x%2 WHEN 0 THEN 'x' ELSE 'X' END,
		   CASE x%2 WHEN 0 THEN 'x' ELSE 'X' END
		 FROM c`,
	}
	sub := `(SELECT k FROM i)`
	cases := []pinnedCase{
		{q: `SELECT k, count(*) FROM big WHERE k = ` + sub + ` GROUP BY k`, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k = ` + sub + ` GROUP BY k ORDER BY k`, ordered: true},
		{q: `SELECT k FROM big WHERE k = ` + sub + ` GROUP BY k`, ordered: true},
		{q: `SELECT count(*) FROM big WHERE k = ` + sub + ` GROUP BY k`, ordered: true},
		{q: `SELECT k, max(id), min(id) FROM big WHERE k = ` + sub + ` GROUP BY k`, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k = ` + sub + ` GROUP BY k LIMIT 3 OFFSET 1`, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE ` + sub + ` = k GROUP BY k`, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k IS ` + sub + ` GROUP BY k`, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k = ` + sub + ` GROUP BY +k`, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k = ` + sub + ` GROUP BY k HAVING count(*) > 0`, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k = 5 GROUP BY k`, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k = ? GROUP BY k`, args: []any{5}, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k = CAST(5 AS INTEGER) GROUP BY k`, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k = CAST(? AS INTEGER) GROUP BY k`, args: []any{5}, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k IS CAST(5 AS REAL) GROUP BY k`, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k IS NULL GROUP BY k`, ordered: true},
		// ORDER BY.
		{q: `SELECT k, id FROM big WHERE k = ` + sub + ` ORDER BY k`, ordered: true},
		{q: `SELECT k, id FROM big WHERE k = ` + sub + ` ORDER BY k DESC`, ordered: true},
		{q: `SELECT k, id FROM big WHERE k = ` + sub + ` ORDER BY k, id DESC`, ordered: true},
		{q: `SELECT k, n, id FROM big WHERE k = ` + sub + ` ORDER BY k, n`, ordered: true},
		{q: `SELECT k, n, id FROM big WHERE k = ` + sub + ` ORDER BY n, k`, ordered: true},
		{q: `SELECT id FROM big WHERE k = ` + sub + ` ORDER BY k DESC LIMIT 2`, ordered: true},
		{q: `SELECT k, n, id FROM big WHERE k = ` + sub + ` ORDER BY k, n LIMIT 4 OFFSET 1`, ordered: true},
		{q: `SELECT k, n, id FROM big WHERE k = ` + sub + ` ORDER BY k, n LIMIT ? OFFSET ?`, args: []any{4, 1}, ordered: true},
		{q: `SELECT k, n, id FROM big WHERE k = ` + sub + ` ORDER BY k, n DESC, id`, ordered: true},
		{q: `SELECT k, id FROM big WHERE k = ` + sub + ` ORDER BY k, id DESC LIMIT 3`, ordered: true},
		{q: `SELECT k, id FROM big WHERE k = CAST(5 AS INTEGER) ORDER BY k DESC`, ordered: true},
		{q: `SELECT k, id FROM big WHERE k = ? ORDER BY k DESC`, args: []any{5}, ordered: true},
		// DISTINCT.
		{q: `SELECT DISTINCT k FROM big WHERE k = ` + sub, ordered: true},
		{q: `SELECT DISTINCT k, n FROM big WHERE k = ` + sub, ordered: true},
		{q: `SELECT DISTINCT k FROM big WHERE k = ` + sub + ` ORDER BY k`, ordered: true},
		{q: `SELECT count(DISTINCT k) FROM big WHERE k = ` + sub, ordered: true},
		{q: `SELECT count(DISTINCT k), group_concat(DISTINCT k) FROM big WHERE k = ` + sub, ordered: true},
		{q: `SELECT DISTINCT k FROM big WHERE k = ` + sub + ` ORDER BY n`},
		{q: `SELECT DISTINCT k, n FROM big WHERE k = ` + sub + ` ORDER BY n DESC`},
		// Several terms, one pinned.
		{q: `SELECT k, id, count(*) FROM big WHERE k = ` + sub + ` GROUP BY k, id`, ordered: true},
		{q: `SELECT k, id, count(*) FROM big WHERE k = ` + sub + ` GROUP BY id, k`, ordered: true},
		// Correlated: the bound reads an outer query.
		{q: `SELECT o.id, (SELECT count(*) FROM big WHERE big.k = o.k GROUP BY big.k) FROM i o`, ordered: true},
		{q: `SELECT o.id, (SELECT group_concat(id) FROM big WHERE big.k = o.k GROUP BY big.k) FROM i o`, ordered: true},
		{q: `SELECT o.id FROM i o WHERE 1 IN (SELECT count(*) FROM big WHERE big.k = o.k GROUP BY big.k)`, ordered: true},
		{q: `SELECT o.id, (SELECT id FROM big WHERE big.k = o.k ORDER BY big.k DESC LIMIT 1) FROM i o`, ordered: true},
		{q: `SELECT o.id, (SELECT count(*) FROM (SELECT DISTINCT k FROM big WHERE big.k = o.k)) FROM i o`, ordered: true},
		// Joins: the bound reads an outer loop.
		{q: `SELECT big.k, count(*) FROM i JOIN big ON big.k = i.k WHERE i.id = 1 GROUP BY big.k`, ordered: true},
		{q: `SELECT big.k, count(*) FROM i JOIN big ON big.k = i.k GROUP BY big.k`, ordered: true},
		{q: `SELECT big.k, big.id FROM i JOIN big ON big.k = i.k WHERE i.id = 1 ORDER BY big.k DESC`, ordered: true},
		{q: `SELECT big.k, big.id FROM i JOIN big ON big.k = i.k WHERE i.id = 1 ORDER BY big.k DESC LIMIT 2`, ordered: true},
		{q: `SELECT big.k, big.n, big.id FROM i JOIN big ON big.k = i.k WHERE i.id = 1 ORDER BY big.k, big.n`, ordered: true},
		{q: `SELECT i.id, big.k, count(*) FROM i JOIN big ON big.k = i.k GROUP BY i.id, big.k`, ordered: true},
		{q: `SELECT i.id, big.k, big.id FROM i JOIN big ON big.k = i.k ORDER BY i.id, big.k`, ordered: true},
		{q: `SELECT i.id, big.k, count(*) FROM i LEFT JOIN big ON big.k = i.k GROUP BY i.id, big.k`, ordered: true},
		{q: `SELECT big.k, count(*) FROM i, big WHERE big.k = i.k AND i.id = 2 GROUP BY big.k`, ordered: true},
		{q: `SELECT DISTINCT i.id, big.k FROM i JOIN big ON big.k = i.k`, ordered: true},
		{q: `SELECT DISTINCT big.k FROM i JOIN big ON big.k = i.k WHERE i.id = 1 ORDER BY big.k`, ordered: true},
		{q: `SELECT DISTINCT big.k, big.n FROM i JOIN big ON big.k = i.k WHERE i.id = 1`, ordered: true},
		{q: `SELECT DISTINCT big.k FROM i JOIN big ON big.k = i.k WHERE i.id = 1 ORDER BY big.n`},
		{q: `SELECT DISTINCT big.k FROM i JOIN big ON big.k = i.k WHERE i.id = 1 ORDER BY big.k DESC`, ordered: true},
		{q: `SELECT DISTINCT i.id, big.k FROM i JOIN big ON big.k = i.k ORDER BY i.id, big.k`, ordered: true},
		{q: `SELECT DISTINCT big.k FROM i, big WHERE big.k = i.k AND i.id = 2 ORDER BY big.k`, ordered: true},
		// A column without affinity, and others.
		{q: `SELECT b, typeof(b), count(*) FROM big WHERE b = ` + sub + ` GROUP BY b`, ordered: true},
		{q: `SELECT b, typeof(b), count(*) FROM big WHERE b = (SELECT t FROM i) GROUP BY b`, ordered: true},
		{q: `SELECT b, typeof(b), count(*) FROM big WHERE b = 5 GROUP BY b`, ordered: true},
		{q: `SELECT b, typeof(b), count(*) FROM big WHERE b = CAST(5 AS TEXT) GROUP BY b`, ordered: true},
		{q: `SELECT b, typeof(b), id FROM big WHERE b = ` + sub + ` ORDER BY b DESC`, ordered: true},
		{q: `SELECT n, count(*) FROM big WHERE n = (SELECT CAST(1 AS TEXT)) GROUP BY n`, ordered: true},
		{q: `SELECT k, count(*) FROM big WHERE k = (SELECT t FROM i) GROUP BY k`, ordered: true},
		// Collation: the comparison's must be the term's.
		{q: `SELECT d, count(*) FROM big WHERE d = 'x' COLLATE nocase GROUP BY d`, ordered: true},
		{q: `SELECT d, count(*) FROM big WHERE d = 'x' COLLATE nocase GROUP BY d COLLATE nocase`, ordered: true},
		{q: `SELECT c, count(*) FROM big WHERE c = 'x' GROUP BY c`, ordered: true},
		{q: `SELECT c, count(*) FROM big WHERE c = 'x' GROUP BY c COLLATE binary`, ordered: true},
		{q: `SELECT d, id FROM big WHERE d = 'x' COLLATE nocase ORDER BY d DESC, id`, ordered: true},
		// A window's partition.
		{q: `SELECT k, id, count(*) OVER (PARTITION BY k) FROM big WHERE k = ` + sub, ordered: true},
		{q: `SELECT k, id, row_number() OVER (PARTITION BY k ORDER BY id DESC) FROM big WHERE k = ` + sub, ordered: true},
		{q: `SELECT k, id, sum(id) OVER (PARTITION BY k ORDER BY id) FROM big WHERE k = ` + sub, ordered: true},
		{q: `SELECT k, n, id, row_number() OVER (PARTITION BY k ORDER BY n) FROM big WHERE k = ` + sub, ordered: true},
		{q: `SELECT k, n, id, rank() OVER (PARTITION BY k ORDER BY n DESC) FROM big WHERE k = ` + sub, ordered: true},
		{q: `SELECT k, id, count(*) OVER (PARTITION BY k), sum(id) OVER (ORDER BY id) FROM big WHERE k = ` + sub, ordered: true},
		// A DISTINCT aggregate beside a GROUP BY.
		{q: `SELECT k, count(DISTINCT k) FROM big WHERE k = ` + sub + ` GROUP BY k`, ordered: true},
		{q: `SELECT k, count(DISTINCT n) FROM big WHERE k = ` + sub + ` GROUP BY k`, ordered: true},
		{q: `SELECT id, count(DISTINCT n) FROM big WHERE n = 1 GROUP BY id`, ordered: true},
		{q: `SELECT count(DISTINCT k) FROM big WHERE k = 5`, ordered: true},
	}
	// C sorts these where no index walks n, so the pinned term decides
	// nothing there; with one it does.
	cases = append(cases,
		pinnedCase{q: `SELECT k, n, count(*) FROM big WHERE k = ` + sub + ` GROUP BY k, n`, ordered: true},
		pinnedCase{q: `SELECT k, n, count(*) FROM big WHERE k = ` + sub + ` GROUP BY n, k`, ordered: true},
		pinnedCase{q: `SELECT n, count(DISTINCT k) FROM big WHERE k = ` + sub + ` GROUP BY n`, ordered: true},
	)
	indexed := cases
	run := func(t *testing.T, setup []string, cases []pinnedCase) {
		mq, c := openPinnedPair(t, setup)
		for _, tc := range cases {
			want, cerr := queryArgs(c, tc.q, tc.args...)
			got, merr := queryArgs(mq, tc.q, tc.args...)
			if os.Getenv("PINNED_PROBE") != "" {
				fmt.Printf("Q %s %v\n  C(%d,%v): %s\n  M(%d,%v): %s\n", tc.q, tc.args,
					len(want), cerr, pinnedShow(want), len(got), merr, pinnedShow(got))
				ce, _ := queryArgs(c, "EXPLAIN QUERY PLAN "+tc.q, tc.args...)
				me, _ := queryArgs(mq, "EXPLAIN QUERY PLAN "+tc.q, tc.args...)
				fmt.Printf("  CP: %s\n  MP: %s\n", pinnedShow(ce), pinnedShow(me))
			}
			if (cerr != nil) != (merr != nil) {
				t.Errorf("%s %v: C err %v, musql err %v", tc.q, tc.args, cerr, merr)
				continue
			}
			if !tc.ordered {
				want, got = sortedRows(want), sortedRows(got)
			}
			if !slices.EqualFunc(want, got, slices.Equal[[]string]) {
				t.Errorf("%s %v:\n  C:     %d rows %s\n  musql: %d rows %s", tc.q, tc.args,
					len(want), pinnedShow(want), len(got), pinnedShow(got))
			}
		}
	}
	withAndWithoutJIT(t, func(t *testing.T) {
		t.Run("plain", func(t *testing.T) { run(t, base, cases) })
		t.Run("indexed", func(t *testing.T) {
			run(t, append(slices.Clone(base),
				`CREATE INDEX big_k ON big(k)`, `CREATE INDEX big_nk ON big(n)`, `CREATE INDEX big_b ON big(b)`,
				`CREATE INDEX big_d ON big(d)`, `CREATE INDEX i_k ON i(k)`), indexed)
		})
		t.Run("issue", func(t *testing.T) {
			run(t, []string{
				`CREATE TABLE i(id INTEGER PRIMARY KEY, k INTEGER)`,
				`INSERT INTO i VALUES(1, 5)`,
				`CREATE TABLE big(id INTEGER PRIMARY KEY, k TEXT)`,
				`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<3000)
				 INSERT INTO big SELECT x, CASE x%4 WHEN 0 THEN '5' WHEN 1 THEN '05' WHEN 2 THEN '5.0' ELSE 'x' END FROM c`,
			}, []pinnedCase{
				{q: `SELECT k, count(*) FROM big WHERE k = (SELECT k FROM i) GROUP BY k ORDER BY k`, ordered: true},
				{q: `SELECT k, count(*) FROM big WHERE k = (SELECT k FROM i) GROUP BY k`, ordered: true},
				{q: `SELECT DISTINCT k FROM big WHERE k = (SELECT k FROM i)`, ordered: true},
			})
		})
	})
}

func openPinnedPair(t *testing.T, setup []string) (mq, c *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	open := func(drv, path string) *sql.DB {
		db, err := sql.Open(drv, path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		for _, s := range setup {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s: %s: %v", drv, s, err)
			}
		}
		return db
	}
	return open(driver.DriverName, filepath.Join(dir, "m.musq")), open("sqlite3", filepath.Join(dir, "c.db"))
}

func queryArgs(db *sql.DB, q string, args ...any) ([][]string, error) {
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out [][]string
	for rows.Next() {
		cells := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		r := make([]string, len(cols))
		for i, v := range cells {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			r[i] = fmt.Sprintf("%T:%v", v, v)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func sortedRows(rows [][]string) [][]string {
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b []string) int { return slices.Compare(a, b) })
	return rows
}

func pinnedShow(rows [][]string) string {
	var b strings.Builder
	for i, r := range rows {
		if i == 8 {
			fmt.Fprintf(&b, " ...")
			break
		}
		fmt.Fprintf(&b, " %s", strings.Join(r, "|"))
	}
	return b.String()
}
