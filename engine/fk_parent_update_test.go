package engine

// An UPDATE that assigns no parent-key column must not scan the child table
// (C SQLite: fkParentIsModified), and one that does must keep every action.

import (
	"fmt"
	"testing"
	"time"
)

func fkParentUpdateDB(t testing.TB, action string, kids int) *Session {
	t.Helper()
	db, err := Create(t.TempDir() + "/x.musq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Discard() })
	for _, s := range []string{
		`PRAGMA foreign_keys=ON`,
		`CREATE TABLE product(id INTEGER PRIMARY KEY, stock INT)`,
		`CREATE TABLE line(id INTEGER PRIMARY KEY, product_id INT REFERENCES product(id) ` + action + `)`,
		`CREATE INDEX line_p ON line(product_id)`,
		`INSERT INTO product VALUES(1,100),(2,100)`,
	} {
		if err := db.Exec(s); err != nil {
			t.Fatalf("setup %q: %v", s, err)
		}
	}
	if kids > 0 {
		if err := db.Exec(fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d) INSERT INTO line SELECT i, 1 FROM n`, kids)); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func fkUpdates(t testing.TB, db *Session, n int) time.Duration {
	start := time.Now()
	for i := 0; i < n; i++ {
		if err := db.Exec(`UPDATE product SET stock=stock-1 WHERE id=1`); err != nil {
			t.Fatal(err)
		}
	}
	return time.Since(start)
}

func TestFkParentNonKeyUpdateDoesNotScanChildren(t *testing.T) {
	allocs := func(kids int) float64 {
		db := fkParentUpdateDB(t, "", kids)
		defer db.Discard()
		if err := db.Exec(`BEGIN`); err != nil {
			t.Fatal(err)
		}
		return testing.AllocsPerRun(50, func() { fkUpdates(t, db, 1) })
	}
	small, big := allocs(100), allocs(30000)
	if big > small+100 {
		t.Fatalf("a non-key parent update allocates %.0f times with 100 children, %.0f with 30000: it scans the child table", small, big)
	}
}

func TestFkParentUpdateActions(t *testing.T) {
	for _, tc := range []struct {
		action  string
		wantErr bool
		want    string // child product_id after changing the key 1 -> 9
	}{
		{"", true, ""},
		{"ON UPDATE RESTRICT", true, ""},
		{"ON UPDATE CASCADE", false, "9"},
		{"ON UPDATE SET NULL", false, "NULL"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			db := fkParentUpdateDB(t, tc.action, 3)
			defer db.Discard()
			if err := db.Exec(`UPDATE product SET stock=5 WHERE id=1`); err != nil {
				t.Fatalf("non-key update with children: %v", err)
			}
			err := db.Exec(`UPDATE product SET id=9 WHERE id=1`)
			if (err != nil) != tc.wantErr {
				t.Fatalf("key update err = %v, wantErr %v", err, tc.wantErr)
			}
			_, rows, qerr := db.Query(`SELECT group_concat(coalesce(product_id,'NULL')) FROM line`, nil)
			if qerr != nil {
				t.Fatal(qerr)
			}
			got := string(rows[0][0].S)
			want := "1,1,1"
			if !tc.wantErr {
				want = tc.want + "," + tc.want + "," + tc.want
			}
			if got != want {
				t.Fatalf("children = %q, want %q", got, want)
			}
		})
	}
}

func BenchmarkFkParentNonKeyUpdate(b *testing.B) {
	for _, kids := range []int{100, 10000} {
		b.Run(fmt.Sprint("children=", kids), func(b *testing.B) {
			db := fkParentUpdateDB(b, "", kids)
			defer db.Discard()
			b.ResetTimer()
			fkUpdates(b, db, b.N)
		})
	}
}
