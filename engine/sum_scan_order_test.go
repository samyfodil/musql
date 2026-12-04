package engine

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
)

// sumOrderAnswer is q's answer as sumOrderAnswers spells C's.
func sumOrderAnswer(query func(string) ([][]Value, error), q string) string {
	rows, err := query(q)
	if err != nil {
		return "Error: " + strings.TrimPrefix(err.Error(), "engine: ")
	}
	return wrRender(rows)
}

// sumOrderOpen is a query over the database at path: the file's, with writes
// committed to its log, or a session's that has made them.
func sumOrderOpen(t *testing.T, path string, session bool, writes []string) func(string) ([][]Value, error) {
	t.Helper()
	if !session {
		execDB(t, path, writes...)
		p, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.Close() })
		return func(q string) ([][]Value, error) { _, rows, err := p.Query(q); return rows, err }
	}
	n, err := OpenWrite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Discard() })
	for _, s := range writes {
		if err := n.Exec(s); err != nil {
			t.Fatalf("%q: %v", s, err)
		}
	}
	return func(q string) ([][]Value, error) { _, rows, err := n.Query(q, nil); return rows, err }
}

// TestSumScanOrder: #551. sum(), total() and avg() add their rows in the
// order C reads them, which is where an integer sum overflows and how a REAL
// one rounds: a WITHOUT ROWID table's PRIMARY KEY order, the order of the
// index C scans, rowid order across the segments and the log. The columnar
// paths, which read the rows as the segments hold them, answer as C does:
// with the writes in the log and in a session, with the JIT and without.
func TestSumScanOrder(t *testing.T) {
	saved := vmJITEnabled
	defer func() { vmJITEnabled = saved }()
	for _, mode := range []string{"log", "session"} {
		for _, jit := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/jit=%v", mode, jit), func(t *testing.T) {
				vmJITEnabled = jit && saved
				path := filepath.Join(t.TempDir(), "s.musq")
				buildDB(t, path, sumOrderSetup...)
				query := sumOrderOpen(t, path, mode == "session", sumOrderWrites)
				segKeyOrderRuns.Store(0)
				for _, tc := range sumOrderAnswers {
					for range 2 {
						if got := sumOrderAnswer(query, tc.q); got != tc.want {
							t.Errorf("%s\n got: %q\nwant: %q", tc.q, got, tc.want)
							break
						}
					}
				}
				if jitEnabled && segKeyOrderRuns.Load() == 0 {
					t.Error("no run was gathered into its key's order")
				}
			})
		}
	}
}

// TestSumScanOrderStored: the rows are gathered into C's order only where
// the order can change a sum. Integer sums under a WHERE's branches, and
// sums of REALs that are whole numbers adding up within 2^53, run as the
// segments hold them; a row more of magnitude, a fraction, or a product past
// 2^53 gathers.
func TestSumScanOrderStored(t *testing.T) {
	if !jitEnabled || !vmJITEnabled {
		t.Skip("the columnar aggregates need the JIT")
	}
	path := filepath.Join(t.TempDir(), "s.musq")
	buildDB(t, path, sumOrderSetup...)
	query := sumOrderOpen(t, path, false, nil)
	for _, tc := range []struct {
		q      string
		stored bool
	}{
		{`SELECT sum(r) FROM wm`, true},
		{`SELECT avg(r) FROM wm WHERE g = 1 OR k = 2`, true},
		{`SELECT total(r), avg(a) FROM (SELECT * FROM wm WHERE g = 1 OR n IS NULL)`, true},
		{`SELECT sum(n) FROM wm`, true},
		{`SELECT sum(abs(r)) FROM wm`, true},
		{`SELECT sum(CASE WHEN g = 1 THEN r ELSE n END) FROM wm`, true},
		{`SELECT total(a) FROM wt WHERE g = 1`, true},
		{`SELECT sum(k), count(*) FROM (SELECT * FROM wv WHERE g = 1)`, true},
		{`SELECT sum(k) FROM wv WHERE g = 1 OR k = 2`, true},
		{`SELECT sum(r) FROM tn`, true},
		{`SELECT sum(r) FROM wo`, false},
		{`SELECT sum(r) FROM wo WHERE g = 1 OR k = 2`, false},
		{`SELECT sum(q) FROM wm`, false},
		{`SELECT sum(r * 3) FROM wm`, false},
		{`SELECT sum(r * r) FROM wm`, false},
		{`SELECT sum(CASE WHEN g = 1 THEN r ELSE q END) FROM wm`, false},
		{`SELECT sum(CASE WHEN k = 1 THEN a WHEN k = 3 THEN -5 ELSE 1 END) FROM wv`, false},
		{`SELECT sum(a) FROM wv WHERE g = 1 OR k = 2`, false},
		{`SELECT sum(r + a) FROM tx WHERE r > 0`, false},
	} {
		free, gathered := segOrderFreeRuns.Load(), segKeyOrderRuns.Load()
		if _, err := query(tc.q); err != nil && !errors.Is(err, errSumOverflow) {
			t.Fatalf("%s: %v", tc.q, err)
		}
		free, gathered = segOrderFreeRuns.Load()-free, segKeyOrderRuns.Load()-gathered
		if tc.stored && (free == 0 || gathered != 0) || !tc.stored && (free != 0 || gathered == 0) {
			t.Errorf("%s: %d runs as stored, %d gathered", tc.q, free, gathered)
		}
	}
}

// TestSumScanOrderRows holds the same over tables of a few hundred rows, a
// few of them near int64's ends or a double's, to the answers of the row
// loop: under WHERE clauses, with several aggregates in a statement, with
// indexes C would scan, and with rows inserted, updated and deleted in the
// log or the session.
func TestSumScanOrderRows(t *testing.T) {
	rnd := rand.New(rand.NewPCG(551, 1))
	row := func(k int) string {
		a := int64(rnd.IntN(200) - 100)
		if rnd.IntN(7) == 0 {
			a = []int64{1<<62 - 1, -1 << 62, 3e18, -3e18, 1<<63 - 1}[rnd.IntN(5)]
		}
		r := (rnd.Float64()*2 - 1) * []float64{1e-5, 1, 1e9, 1e17}[rnd.IntN(4)]
		if rnd.IntN(9) == 0 {
			r = []float64{1e308, -1e308, 0.1, 1e16 + 2}[rnd.IntN(4)]
		}
		return fmt.Sprintf("(%d,%d,%d,%d,%v,'%s')", k, rnd.IntN(4), a, rnd.IntN(100), r, []string{"a", "ab", "b", "x", "A", "zz"}[rnd.IntN(6)])
	}
	var setup, writes []string
	table := func(name, ddl string, late int, indexes ...string) {
		setup = append(setup, ddl)
		setup = append(setup, indexes...)
		ks := rnd.Perm(300)
		for at := 0; at < len(ks)-late; at += 50 {
			var rows []string
			for _, k := range ks[at:min(at+50, len(ks)-late)] {
				rows = append(rows, row(k+1))
			}
			setup = append(setup, "INSERT INTO "+name+" VALUES "+strings.Join(rows, ","))
		}
		if late == 0 {
			return
		}
		var rows []string
		for _, k := range ks[len(ks)-late:] {
			rows = append(rows, row(k+1))
		}
		writes = append(writes, "INSERT INTO "+name+" VALUES "+strings.Join(rows, ","),
			"UPDATE "+name+" SET a = a + 1, r = r * 2 WHERE k % 17 = 3",
			"DELETE FROM "+name+" WHERE k % 29 = 5")
	}
	const without = `(k INT PRIMARY KEY, g INT, a INT, b INT, r REAL, t TEXT) WITHOUT ROWID`
	const rowid = `(k INTEGER PRIMARY KEY, g INT, a INT, b INT, r REAL, t TEXT)`
	table("wq", `CREATE TABLE wq`+without, 0)
	table("wd", `CREATE TABLE wd(k INT, g INT, a INT, b INT, r REAL, t TEXT, PRIMARY KEY(g DESC, k)) WITHOUT ROWID`, 0)
	table("wx", `CREATE TABLE wx`+without, 0, `CREATE INDEX wx_ga ON wx(g,a)`, `CREATE INDEX wx_r ON wx(r)`)
	table("wl", `CREATE TABLE wl`+without, 20)
	table("rq", `CREATE TABLE rq`+rowid, 0, `CREATE INDEX rq_ga ON rq(g,a)`, `CREATE INDEX rq_r ON rq(r)`, `CREATE INDEX rq_b ON rq(b)`)
	table("rl", `CREATE TABLE rl`+rowid, 20, `CREATE INDEX rl_gb ON rl(g,b)`)
	table("rp", `CREATE TABLE rp`+rowid, 20)
	var queries []string
	for _, tbl := range []string{"wq", "wd", "wx", "wl", "rq", "rl", "rp"} {
		for _, e := range []string{"sum(a)", "total(a)", "avg(a)", "sum(b)", "sum(r)", "total(r)", "avg(r)", "sum(a+b)", "sum(r*2)",
			"sum(a), count(*)", "sum(b), min(a), max(b)", "sum(a), sum(b)", "avg(a), count(b)", "sum(DISTINCT a)", "sum(DISTINCT r)",
			"min(r), max(r)", "sum(r), count(*)", "sum(a*2)", "avg(r), avg(b)"} {
			for _, tail := range []string{"", " WHERE g = 1", " WHERE g > 0", " WHERE b > 50", " WHERE a < 1000", " WHERE a > -1000 AND a < 1000",
				" WHERE t = 'a'", " WHERE t LIKE 'a%'", " WHERE r > 0", " WHERE k > 100", " WHERE length(t) = 2", " GROUP BY g", " WHERE b > 20 GROUP BY g"} {
				queries = append(queries, "SELECT "+e+" FROM "+tbl+tail)
			}
		}
	}
	saved := vmJITEnabled
	defer func() { vmJITEnabled = saved }()
	for _, mode := range []string{"log", "session"} {
		for _, jit := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/jit=%v", mode, jit), func(t *testing.T) {
				vmJITEnabled = jit && saved
				dir := t.TempDir()
				path, refPath := filepath.Join(dir, "s.musq"), filepath.Join(dir, "ref.musq")
				buildDB(t, path, setup...)
				buildDB(t, refPath, setup...)
				query := sumOrderOpen(t, path, mode == "session", writes)
				ref := sumOrderOpen(t, refPath, mode == "session", writes)
				segKeyOrderRuns.Store(0)
				answered := 0
				for _, q := range queries {
					segPeepholesOffForTest, pkListsOffForTest = true, true
					rows, err := ref(q)
					segPeepholesOffForTest, pkListsOffForTest = false, false
					if errors.Is(err, errVDBEUnsupported) {
						continue
					}
					want := "Error: integer overflow"
					if err == nil {
						want = wrRender(rows)
					} else if !errors.Is(err, errSumOverflow) {
						t.Fatalf("%s: %v", q, err)
					}
					answered++
					if got := sumOrderAnswer(query, q); got != want {
						t.Errorf("%s\n got: %q\nwant: %q", q, got, want)
					}
				}
				if answered < len(queries)*9/10 {
					t.Errorf("the row loop answered %d of %d", answered, len(queries))
				}
				if jitEnabled && segKeyOrderRuns.Load() == 0 {
					t.Error("no run was gathered into its key's order")
				}
			})
		}
	}
}
