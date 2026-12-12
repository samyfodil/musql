package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestRowidOrderLimitReadsTheEnd: ORDER BY the rowid with a LIMIT reads its
// rows from the end of the segments it starts at, where their rowids follow
// one another, and answers as the top-N over every row does (ORDER BY +k),
// across several segments (segmentRows), negative rowids and rows written over them.
func TestRowidOrderLimitReadsTheEnd(t *testing.T) {
	queries := []string{
		`SELECT k, b FROM r ORDER BY k DESC LIMIT 2`,
		`SELECT k, b FROM r ORDER BY k LIMIT 3`,
		`SELECT k FROM r ORDER BY k DESC LIMIT 4 OFFSET 3`,
		`SELECT k, a FROM r ORDER BY k LIMIT 5 OFFSET 65534`,
		`SELECT b, k FROM r ORDER BY k DESC LIMIT 80000`,
		`SELECT DISTINCT k, b FROM r ORDER BY k DESC LIMIT 6`,
	}
	for _, layout := range []string{"one", "appended", "negative", "written"} {
		t.Run(layout, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "o.musq")
			buildDB(t, path, `CREATE TABLE r (k INTEGER PRIMARY KEY, a INT, b REAL)`,
				`INSERT INTO r SELECT value, value % 101, (value % 50) * 0.5 FROM generate_series(1, 140000)`)
			execDB(t, path, `VACUUM`)
			switch layout {
			case "appended":
				execDB(t, path, `INSERT INTO r SELECT value, value % 7, value * 0.25 FROM generate_series(150000, 151000)`)
				execDB(t, path, `VACUUM`)
			case "negative":
				execDB(t, path, `INSERT INTO r SELECT -value, value % 7, value * 0.25 FROM generate_series(1, 700)`)
				execDB(t, path, `VACUUM`)
			case "written":
				execDB(t, path, `DELETE FROM r WHERE k IN (140000, 139998, 1)`, `UPDATE r SET b = -1 WHERE k = 139999`, `INSERT INTO r VALUES (150000, 1, 2)`)
			}
			db, err := OpenWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, q := range queries {
				ref := strings.Replace(q, "ORDER BY k", "ORDER BY +k", 1)
				_, want, werr := db.Query(ref, nil)
				_, got, gerr := db.Query(q, nil)
				if fmt.Sprint(got, gerr) != fmt.Sprint(want, werr) {
					t.Errorf("%s:\n got  %.300v %v\n want %.300v %v", q, got, gerr, want, werr)
				}
			}
		})
	}
}
