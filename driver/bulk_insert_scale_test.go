package driver

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// bulkSchema is a store catalog (items/variants/barcodes/prices)
// with its parents, FKs and secondary indexes. Flags strip features so a slow
// run can be attributed to one of them.
func bulkSchema(fks, indexes bool) []string {
	fk := func(s string) string {
		if fks {
			return s
		}
		return ""
	}
	q := []string{
		`CREATE TABLE stores(id TEXT PRIMARY KEY, name TEXT NOT NULL)`,
		`CREATE TABLE units(id TEXT PRIMARY KEY, store_id TEXT NOT NULL ` + fk(`REFERENCES stores(id)`) + `)`,
		`CREATE TABLE taxes(id TEXT PRIMARY KEY, store_id TEXT NOT NULL ` + fk(`REFERENCES stores(id)`) + `)`,
		`CREATE TABLE price_lists(id TEXT PRIMARY KEY, store_id TEXT NOT NULL ` + fk(`REFERENCES stores(id)`) + `)`,
		`CREATE TABLE items(id TEXT PRIMARY KEY, store_id TEXT NOT NULL ` + fk(`REFERENCES stores(id)`) + `,
		  category_id TEXT, kind TEXT NOT NULL CHECK (kind IN ('good','service','plan','bundle','ingredient')),
		  name TEXT NOT NULL, name_ar TEXT NOT NULL DEFAULT '', brand TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '',
		  search_key TEXT NOT NULL, unit_id TEXT NOT NULL ` + fk(`REFERENCES units(id)`) + `, tax_id TEXT NOT NULL ` + fk(`REFERENCES taxes(id)`) + `,
		  track_stock INTEGER NOT NULL DEFAULT 1, scale_plu INTEGER, sort INTEGER NOT NULL DEFAULT 0,
		  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, deleted_at INTEGER)`,
		`CREATE TABLE variants(id TEXT PRIMARY KEY, item_id TEXT NOT NULL ` + fk(`REFERENCES items(id)`) + `, sku TEXT NOT NULL,
		  name TEXT NOT NULL DEFAULT '', options_json TEXT NOT NULL DEFAULT '{}', cost_cents INTEGER NOT NULL DEFAULT 0,
		  is_default INTEGER NOT NULL DEFAULT 0, active INTEGER NOT NULL DEFAULT 1, sort INTEGER NOT NULL DEFAULT 0,
		  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, deleted_at INTEGER)`,
		`CREATE TABLE barcodes(store_id TEXT NOT NULL ` + fk(`REFERENCES stores(id)`) + `, code TEXT NOT NULL,
		  variant_id TEXT NOT NULL ` + fk(`REFERENCES variants(id)`) + `, pack_id TEXT, created_at INTEGER NOT NULL, PRIMARY KEY(store_id, code))`,
		`CREATE TABLE prices(variant_id TEXT NOT NULL ` + fk(`REFERENCES variants(id)`) + `, price_list_id TEXT NOT NULL ` + fk(`REFERENCES price_lists(id)`) + `,
		  min_qty_milli INTEGER NOT NULL DEFAULT 0, price_cents INTEGER NOT NULL CHECK (price_cents >= 0), updated_at INTEGER NOT NULL,
		  PRIMARY KEY(variant_id, price_list_id, min_qty_milli))`,
	}
	if indexes {
		q = append(q,
			`CREATE INDEX items_category ON items(store_id, category_id, sort)`,
			`CREATE INDEX items_search ON items(store_id, search_key)`,
			`CREATE UNIQUE INDEX items_plu ON items(store_id, scale_plu) WHERE scale_plu IS NOT NULL AND deleted_at IS NULL`,
			`CREATE INDEX variants_item ON variants(item_id, sort)`,
			`CREATE INDEX variants_sku ON variants(sku)`,
			`CREATE INDEX barcodes_variant ON barcodes(variant_id)`)
	}
	return q
}

// bulkInsert seeds n items (4n rows) in one transaction, 200 rows per
// statement, and returns the elapsed time.
func bulkInsert(tb testing.TB, n int, fks, indexes bool) time.Duration {
	db, err := sql.Open("musql", "file:"+filepath.Join(tb.TempDir(), "b.musq")+"?_pragma=foreign_keys("+map[bool]string{true: "1", false: "0"}[fks]+")")
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, s := range bulkSchema(fks, indexes) {
		if _, err := db.Exec(s); err != nil {
			tb.Fatal(err)
		}
	}
	for _, s := range []string{`INSERT INTO stores VALUES('st1','s')`, `INSERT INTO units VALUES('u1','st1')`,
		`INSERT INTO taxes VALUES('t1','st1')`, `INSERT INTO price_lists VALUES('pl1','st1')`} {
		if _, err := db.Exec(s); err != nil {
			tb.Fatal(err)
		}
	}
	start := time.Now()
	tx, err := db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	const batch = 200
	for lo := 1; lo <= n; lo += batch {
		var it, va, bc, pr []string
		for i := lo; i < lo+batch && i <= n; i++ {
			it = append(it, fmt.Sprintf(`('i%06d','st1','good','Cafe Safcaf %d','','','','cafe safcaf %d s%06d','u1','t1',0,0)`, i, i, i, i))
			va = append(va, fmt.Sprintf(`('v%06d','i%06d','s%06d','','{}',0,1,1,0,0,0)`, i, i, i))
			bc = append(bc, fmt.Sprintf(`('st1','6130%08d','v%06d',NULL,0)`, i, i))
			pr = append(pr, fmt.Sprintf(`('v%06d','pl1',0,%d,0)`, i, 100+i%900))
		}
		for _, s := range []string{
			`INSERT INTO items(id,store_id,kind,name,name_ar,brand,description,search_key,unit_id,tax_id,created_at,updated_at) VALUES ` + strings.Join(it, ","),
			`INSERT INTO variants(id,item_id,sku,name,options_json,cost_cents,is_default,active,sort,created_at,updated_at) VALUES ` + strings.Join(va, ","),
			`INSERT INTO barcodes(store_id,code,variant_id,pack_id,created_at) VALUES ` + strings.Join(bc, ","),
			`INSERT INTO prices(variant_id,price_list_id,min_qty_milli,price_cents,updated_at) VALUES ` + strings.Join(pr, ","),
		} {
			if _, err := tx.Exec(s); err != nil {
				tb.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return time.Since(start)
}

// TestBulkInsertScale compares a bulk insert with foreign keys against the
// same insert without them (MUSQL_BULK_N overrides the size). A child scan per
// inserted parent row made the FK variants about 40x slower at 20k items; a
// linear insert stays within a small factor. The best of two runs is taken so
// a loaded machine does not decide the verdict.
func TestBulkInsertScale(t *testing.T) {
	n := 20000
	if v, _ := strconv.Atoi(os.Getenv("MUSQL_BULK_N")); v > 0 {
		n = v
	}
	best := func(fks, indexes bool) time.Duration {
		return min(bulkInsert(t, n, fks, indexes), bulkInsert(t, n, fks, indexes))
	}
	for _, c := range []struct {
		name    string
		indexes bool
	}{{"no indexes", false}, {"indexes", true}} {
		without, with := best(false, c.indexes), best(true, c.indexes)
		ratio := float64(with) / float64(without)
		t.Logf("%-10s n=%d  no FKs %v  FKs %v  ratio %.2f", c.name, n, without, with, ratio)
		if ratio > 8 {
			t.Errorf("%s: FKs made a %d-item bulk insert %.1fx slower", c.name, n, ratio)
		}
	}
}
