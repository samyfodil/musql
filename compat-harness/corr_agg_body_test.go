package compat

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// TestCorrelatedAggregateBodyAsC: correlated scalar subqueries whose body is
// an aggregate, which run without rebuilding the enclosing row when no
// aggregate reads it, and whose count(*) steps native code gathers. A NOCASE
// column of the enclosing query decides a min()/max() only through its own
// collation, so the bodies that read one through CAST or unary "+" must still
// compare under it; the rest compare as BINARY or under the body's own
// column's collation. NULL keys, empty bodies, and an outer value no body row
// matches are included. So are bodies inlined into an enclosing query that
// aggregates too, several bodies in one query and one inside another, a
// HAVING or OFFSET that leaves a body without its row, a sum that overflows,
// and the query plans that print them.
func TestCorrelatedAggregateBodyAsC(t *testing.T) {
	stmts := []string{
		`CREATE TABLE b(id INTEGER PRIMARY KEY, label TEXT, w REAL, g INTEGER, s TEXT COLLATE NOCASE)`,
		`CREATE INDEX b_g ON b(g)`,
		`WITH RECURSIVE r(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM r WHERE i < 1999) INSERT INTO b SELECT i, 'l'||i, i/3.0, CASE WHEN i % 41 = 0 THEN NULL ELSE i % 50 END, CASE WHEN i % 2 THEN 'a' ELSE 'B' END || (i % 3) FROM r`,
		`CREATE TABLE t(id INTEGER PRIMARY KEY, k INTEGER, s TEXT COLLATE NOCASE)`,
		`WITH RECURSIVE r(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM r WHERE i < 299) INSERT INTO t SELECT i, CASE WHEN i % 37 = 0 THEN NULL ELSE i % 60 END, CASE WHEN i % 2 THEN 'x' ELSE 'X' END || (i % 4) FROM r`,
		`CREATE TABLE h(id INTEGER PRIMARY KEY, g INTEGER, v INTEGER)`,
		`CREATE INDEX h_g ON h(g)`,
		`INSERT INTO h VALUES (1, 1, 9223372036854775807), (2, 1, 1), (3, 2, 5), (4, 2, -9223372036854775807), (5, 2, -3)`,
	}
	for _, q := range []string{
		`SELECT sum((SELECT count(*) FROM b WHERE b.g = t.k)) FROM t`,
		`SELECT t.id, (SELECT count(*) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT sum(b.g) FROM b WHERE b.g = t.k), (SELECT total(b.w) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT avg(b.w) FROM b WHERE b.g = t.k), (SELECT count(b.g) FROM b WHERE b.g = t.k + 1) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT max(b.s) FROM b WHERE b.g = t.k), (SELECT min(b.s) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT max(b.label) FROM b WHERE b.g = t.k), (SELECT min(b.w) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT max(+t.s) FILTER (WHERE b.w > 1) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT min(CAST(t.s AS TEXT)) FILTER (WHERE b.s > 'a') FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT max(b.label || t.s) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT min(CAST(t.s AS TEXT) || b.label) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT max(coalesce(b.s, t.s)) FROM b WHERE b.g = t.k), (SELECT min(CASE WHEN b.w > 1 THEN t.s END) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT count(*) + t.k FROM b WHERE b.g = t.k), (SELECT count(*) FROM b WHERE b.g = t.k AND b.s = t.s) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT count(*) FILTER (WHERE b.w > t.k) FROM b WHERE b.g = t.k), (SELECT count(DISTINCT b.s) FROM b WHERE b.g = t.k) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT max(b.s) FROM b WHERE b.g = t.k AND b.s > t.s) FROM t WHERE t.k IS NOT NULL ORDER BY t.id`,
		`SELECT count(*) FROM t WHERE (SELECT count(*) FROM b WHERE b.g = t.k) > 30`,
		`SELECT max((SELECT count(*) FROM b WHERE b.g = t.k)), min((SELECT avg(b.w) FROM b WHERE b.g = t.k)), count(*) FROM t`,
		`SELECT t.k, count(*), sum((SELECT count(b.w) FROM b WHERE b.g = t.k)) FROM t GROUP BY t.k ORDER BY t.k`,
		`SELECT t.id, (SELECT count(*) FROM b WHERE b.g = t.k HAVING count(*) > 39) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT count(*) FROM b WHERE b.g = t.k LIMIT 1 OFFSET 1), (SELECT sum(b.g) FROM b WHERE b.g = t.k LIMIT 1) FROM t ORDER BY t.id`,
		`SELECT t.id, (SELECT avg(b.w) FROM b WHERE b.g = t.k AND b.w > (SELECT count(*) FROM b AS b2 WHERE b2.g = t.k)) FROM t ORDER BY t.id`,
		`SELECT t.id FROM t ORDER BY (SELECT sum(b.w) FROM b WHERE b.g = t.k) DESC, t.id LIMIT 25`,
		`SELECT t.id, (SELECT sum(h.v) FROM h WHERE h.g = t.k % 3), (SELECT total(h.v) FROM h WHERE h.g = t.k % 3) FROM t ORDER BY t.id`,
		`SELECT count(*) FROM t WHERE EXISTS (SELECT 1 FROM b WHERE b.g = t.k AND b.w > (SELECT avg(b2.w) FROM b AS b2 WHERE b2.g = t.k))`,
	} {
		differ(t, "corr-agg-body", append(append([]string{}, stmts...), q))
	}
	c, m := boundPair(t, stmts)
	ctx := context.Background()
	cc, err := c.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	mc, err := m.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	for _, q := range []string{
		`SELECT sum((SELECT count(*) FROM b WHERE b.g = t.k)) FROM t`,
		`SELECT t.id, (SELECT label FROM b WHERE b.g = t.k), (SELECT max(b.w) FROM b WHERE b.g = t.k), (SELECT total(b.w) FROM b WHERE b.g = t.k) FROM t`,
		`SELECT t.k, sum((SELECT count(b.w) FROM b WHERE b.g = t.k)) FROM t GROUP BY t.k`,
	} {
		// This engine prints no temp b-tree line for any statement.
		want := slices.DeleteFunc(planDetails(t, cc, q), func(d string) bool { return strings.HasPrefix(d, "USE TEMP B-TREE") })
		if got := planDetails(t, mc, q); !slices.Equal(want, got) {
			t.Errorf("EXPLAIN QUERY PLAN %s:\n  cgo:   %q\n  musql: %q", q, want, got)
		}
	}
}
