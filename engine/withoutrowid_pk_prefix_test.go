package engine

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestWithoutRowidPKPrefix: #535. A WITHOUT ROWID table sought by a prefix of
// its PRIMARY KEY is read from the run of the key's order the prefix names,
// its rows and the aggregates over them, and every answer is C's, the order
// of the rows included.
func TestWithoutRowidPKPrefix(t *testing.T) {
	wrCheckShapes(t, wrPKPrefixSetup, wrPKPrefixWrites, wrPKPrefixShapes, func(t *testing.T, written bool) {
		if written {
			return
		}
		if segPKSeeksServed.Load() == 0 {
			t.Error("no seek was positioned on the PRIMARY KEY order")
		}
		if columnarOn() && segPKPicksServed.Load() == 0 {
			t.Error("no columnar program read the rows a PRIMARY KEY seek lists")
		}
	})
}

// TestWithoutRowidPKPrefixServed: a table sought once is not sorted whole for
// it, one sought often is, once, and from then its seeks and the aggregates
// over them read the key's order. A rowid table's take neither path.
func TestWithoutRowidPKPrefixServed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.musq")
	buildDB(t, path, wrPKPrefixSetup...)
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	served := func(name string, counter interface{ Load() int64 }, q string, want bool, args ...Value) string {
		t.Helper()
		before := counter.Load()
		_, rows, err := p.QueryArgs(q, args)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if got := counter.Load() > before; got != want {
			t.Errorf("%s: %s served %v, want %v", q, name, got, want)
		}
		return wrRender(rows)
	}
	segPKOrdersBuilt.Store(0)
	// Fifteen rows a seek, of 3006: the column's index answers until the
	// seeks have listed a sixteenth of the table.
	for range 12 {
		served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT k FROM wp WHERE p = 7`, false)
	}
	if n := segPKOrdersBuilt.Load(); n != 0 {
		t.Errorf("the PRIMARY KEY order was sorted %d times for twelve narrow seeks", n)
	}
	served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT k FROM wp WHERE p = 7`, true)
	served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT k FROM wp WHERE p = 9 AND k = 2`, true)
	served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT k FROM wp WHERE p > 197 AND a > 5`, true)
	served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT k FROM wp WHERE p IN (7, 9)`, false)
	served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT k FROM wp WHERE k = 14`, false)
	if columnarOn() {
		served("columnar read of a seek's rows", &segPKPicksServed, `SELECT sum(a), count(*) FROM wp WHERE p = 9`, true)
		served("columnar read of a seek's rows", &segPKPicksServed, `SELECT sum(a) FROM wp WHERE p = 7 AND k > 1000`, true)
		served("columnar read of a seek's rows", &segPKPicksServed, `SELECT sum(a) FROM wp WHERE p > 100 AND p < 200`, false)
		served("columnar read of a seek's rows", &segPKPicksServed, `SELECT sum(a) FROM wp WHERE a > 100 AND a < 5000`, false)
		served("columnar read of a seek's rows", &segPKPicksServed, `SELECT sum(a) FROM rp WHERE p = 9`, false)
		// The rows are summed in the key's order, where C's sum() overflows
		// for one partition and not for the other.
		if got := served("columnar read of a seek's rows", &segPKPicksServed, `SELECT sum(a), count(*) FROM wp WHERE p = 300`, true); got != "9223372036854775803|3" {
			t.Errorf("sum(a) of partition 300: got %q", got)
		}
		if _, _, err := p.Query(`SELECT sum(a), count(*) FROM wp WHERE p = 301`); err == nil || !strings.Contains(err.Error(), "integer overflow") {
			t.Errorf("sum(a) of partition 301: got %v, want integer overflow", err)
		}
	}
	served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT k FROM rp WHERE p = 7`, false)
	if n := segPKOrdersBuilt.Load(); n != 1 {
		t.Errorf("the PRIMARY KEY order was sorted %d times, want once", n)
	}
	if !columnarOn() {
		return
	}
	// A table no row seek sorted is sorted for its aggregates, after more of
	// them. Until then a sum whose order matters is the loop's, whose seek
	// counts as well, and the table is never gathered for it.
	p2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	p = p2
	gathered := segKeyOrderRuns.Load()
	for range 6 {
		served("columnar read of a seek's rows", &segPKPicksServed, `SELECT sum(a), count(*) FROM wp WHERE p = 9`, false)
	}
	if n := segPKOrdersBuilt.Load(); n != 1 {
		t.Errorf("the PRIMARY KEY order was sorted %d times for six narrow sums", n-1)
	}
	served("columnar read of a seek's rows", &segPKPicksServed, `SELECT sum(a), count(*) FROM wp WHERE p = 9`, false)
	if n := segKeyOrderRuns.Load() - gathered; n != 0 {
		t.Errorf("%d narrow sums gathered the table", n)
	}
	served("columnar read of a seek's rows", &segPKPicksServed, `SELECT sum(a), count(*) FROM wp WHERE p = 9`, true)
	// A bound key, and one after it that selects other rows.
	for _, key := range []int64{9, 11, 999} {
		want := served("columnar read of a seek's rows", &segPKPicksServed, "SELECT sum(a), max(k) FROM wp WHERE p = "+strconv.FormatInt(key, 10), true)
		if got := served("columnar read of a seek's rows", &segPKPicksServed, `SELECT sum(a), max(k) FROM wp WHERE p = ?1`, true, Value{Typ: Int, I: key}); got != want {
			t.Errorf("p = ?1 bound to %d: got %q, want %q", key, got, want)
		}
		want = served("columnar read of a seek's rows", &segPKPicksServed, "SELECT sum(a) FROM wp WHERE k > 100 AND p = "+strconv.FormatInt(key, 10), true)
		if got := served("columnar read of a seek's rows", &segPKPicksServed, `SELECT sum(a) FROM wp WHERE k > 100 AND p = ?1`, true, Value{Typ: Int, I: key}); got != want {
			t.Errorf("p = ?1 bound to %d: got %q, want %q", key, got, want)
		}
		want = served("PRIMARY KEY seek", &segPKSeeksServed, "SELECT k, a FROM wp WHERE p = "+strconv.FormatInt(key, 10), true)
		if got := served("PRIMARY KEY seek", &segPKSeeksServed, `SELECT k, a FROM wp WHERE p = ?1`, true, Value{Typ: Int, I: key}); got != want {
			t.Errorf("p = ?1 bound to %d: got %q, want %q", key, got, want)
		}
	}
	if n := segPKOrdersBuilt.Load(); n != 2 {
		t.Errorf("the PRIMARY KEY order was sorted %d times, want once a pager", n)
	}
}
