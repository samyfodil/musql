# Benchmarks

Read workloads compared with C SQLite and Turso. Every workload is checked
against C SQLite on up to 40 bind values before timing, then timed for about
200 ms rather than a fixed iteration count. All engines read disk-backed files
with a warm cache.

How each engine is called:

- **musql**: its direct engine interface from Go, with the JIT.
- **C SQLite (native)**: a C program (`compat-harness/testdata/nativebench/cbench.c`)
  calling the SQLite C API directly, built from the same SQLite 3.53.3 source
  and options as the Go driver. No Go, cgo or `database/sql` in the path.
- **C SQLite via Go**: mattn/go-sqlite3 through `database/sql`, for reference.
  The difference between the two C columns is what the Go bridge costs.
- **Turso (native)**: a C program (`compat-harness/testdata/nativebench/tbench.c`)
  calling Turso's C API directly, each statement prepared once, like the C
  SQLite program. Both C programs read every column, and Turso's results are
  checked against C SQLite's.

The × columns compare musql with native C SQLite, and in the amd64 100,000-row
table with native Turso too. Turso is timed natively only there; the other
tables leave it out rather than show numbers measured through its Go driver.

## 100,000 rows

Each table has 100,000 rows. The benchmark creates one secondary index and runs
without `ANALYZE`. Both timing tables show the `EXPLAIN QUERY PLAN` output captured
on macOS with the native C SQLite 3.53.3 benchmark. The published Apple M4
run has no timing for the join that projects rows.

```sql
CREATE TABLE t (id INTEGER PRIMARY KEY, sec INTEGER, k INTEGER, v INTEGER, bid INTEGER, payload TEXT);
CREATE TABLE b (id INTEGER PRIMARY KEY, label TEXT);
CREATE INDEX idx_t_sec ON t(sec);
```

**Apple M4** (arm64, macOS)

| Query | musql | C native | C via Go | vs C native | C SQLite plan |
| --- | ---: | ---: | ---: | ---: | --- |
| Filtered count, one predicate | 25 µs | 2.77 ms | 2.19 ms | **111× faster** | `SCAN t` |
| Filtered count, two predicates | 25 µs | 2.61 ms | 2.61 ms | **104× faster** | `SCAN t` |
| Rowid lookup | <1 µs | 3.1 µs | 5 µs | **9× faster** | `SEARCH t USING INTEGER PRIMARY KEY (rowid=?)` |
| Secondary-index equality | <1 µs | 2.9 µs | 6 µs | **6× faster** | `SEARCH t USING COVERING INDEX idx_t_sec (sec=?)` |
| Indexed equi-join | 2 µs | 4.4 µs | 8 µs | **2.2× faster** | `SEARCH t USING INDEX idx_t_sec (sec=?)`<br>`SEARCH b USING INTEGER PRIMARY KEY (rowid=?)` |
| Sum over a filter | 25 µs | 2.44 ms | 2.43 ms | **98× faster** | `SCAN t` |
| Grouped aggregate | 169 µs | 14.0 ms | 13.8 ms | **83× faster** | `SCAN t`<br>`USE TEMP B-TREE FOR GROUP BY` |
| `ORDER BY v DESC LIMIT 20` | 100 µs | 2.58 ms | 2.56 ms | **26× faster** | `SCAN t`<br>`USE TEMP B-TREE FOR ORDER BY` |
| Whole-table count | <1 µs | 8.2 µs | 10 µs | **25× faster** | `SCAN t USING COVERING INDEX idx_t_sec` |

**Intel Xeon D-2123IT** (amd64, Linux)

| Query | musql | C native | C via Go | Turso native | vs C native | vs Turso | C SQLite plan |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| Filtered count, one predicate | 20 µs | 6.22 ms | 7.89 ms | 18.7 ms | **312× faster** | 938× faster | `SCAN t` |
| Filtered count, two predicates | 81 µs | 7.21 ms | 8.58 ms | 23.1 ms | **89× faster** | 286× faster | `SCAN t` |
| Rowid lookup | 1 µs | 11.2 µs | 22 µs | 2.7 µs | **9× faster** | 2.7× faster | `SEARCH t USING INTEGER PRIMARY KEY (rowid=?)` |
| Secondary-index equality | 2 µs | 10.4 µs | 25 µs | 4.2 µs | **5× faster** | 2.1× faster | `SEARCH t USING COVERING INDEX idx_t_sec (sec=?)` |
| Indexed equi-join | 7 µs | 15.7 µs | 33 µs | 8 µs | **2.2× faster** | 1.1× faster | `SEARCH t USING INDEX idx_t_sec (sec=?)`<br>`SEARCH b USING INTEGER PRIMARY KEY (rowid=?)` |
| Sum over a filter | 36 µs | 6.76 ms | 8.12 ms | 22.3 ms | **186× faster** | 615× faster | `SCAN t` |
| Grouped aggregate | 440 µs | 39.9 ms | 48.8 ms | 104 ms | **91× faster** | 236× faster | `SCAN t`<br>`USE TEMP B-TREE FOR GROUP BY` |
| `ORDER BY v DESC LIMIT 20` | 337 µs | 9.09 ms | 11.3 ms | 90.6 ms | **27× faster** | 269× faster | `SCAN t`<br>`USE TEMP B-TREE FOR ORDER BY` |
| Whole-table count | 1 µs | 23.4 µs | 32 µs | 119 µs | **17× faster** | 89× faster | `SCAN t USING COVERING INDEX idx_t_sec` |
| Join projecting rows | 3 µs | 14.8 µs | 33 µs | 8 µs | **4.9× faster** | 2.7× faster | `SEARCH t USING INDEX idx_t_sec (sec=?)`<br>`SEARCH b USING INTEGER PRIMARY KEY (rowid=?)` |

| Workload | SQL |
| --- | --- |
| Filtered count, one predicate | `SELECT count(*) FROM t WHERE v > ?` |
| Filtered count, two predicates | `SELECT count(*) FROM t WHERE v > ? AND k <> ?` |
| Rowid lookup | `SELECT sec FROM t WHERE id = ?` |
| Secondary-index equality | `SELECT count(*) FROM t WHERE sec = ?` |
| Indexed equi-join | `SELECT count(*) FROM t JOIN b ON t.bid = b.id WHERE t.sec = ?` |
| Sum over a filter | `SELECT sum(v) FROM t WHERE v > ?` |
| Grouped aggregate | `SELECT k, count(*), sum(v) FROM t GROUP BY k ORDER BY k` |
| `ORDER BY v DESC LIMIT 20` | `SELECT id, v FROM t ORDER BY v DESC, id DESC LIMIT 20` |
| Whole-table count | `SELECT count(*) FROM t` |
| Join projecting rows | `SELECT t.id, b.id FROM t JOIN b ON t.bid = b.id WHERE t.sec = ?` |

### Schema and plans

The tables are 100,000 rows each, with no ANALYZE (`seedBench` in
`compat-harness/bench_vs_c_test.go`):

```sql
CREATE TABLE t (id INTEGER PRIMARY KEY, sec INTEGER, k INTEGER, v INTEGER, bid INTEGER, payload TEXT);
CREATE TABLE b (id INTEGER PRIMARY KEY, label TEXT);
CREATE INDEX idx_t_sec ON t(sec);
```

`EXPLAIN QUERY PLAN` for each query, printed by the benchmark run itself, from
the C SQLite 3.53.3 build the benchmark uses (mattn/go-sqlite3,
`-tags sqlite_math_functions`) and from musql on the same file after `VACUUM`.
Plan lines are joined with `|`.

| Query | SQL | C SQLite plan | musql plan |
| --- | --- | --- | --- |
| Filtered count, one predicate | `SELECT count(*) FROM t WHERE v > ?` | `SCAN t` | `SCAN t` |
| Filtered count, two predicates | `SELECT count(*) FROM t WHERE v > ? AND k <> ?` | `SCAN t` | `SCAN t` |
| Rowid lookup | `SELECT sec FROM t WHERE id = ?` | `SEARCH t USING INTEGER PRIMARY KEY (rowid=?)` | same |
| Secondary-index equality | `SELECT count(*) FROM t WHERE sec = ?` | `SEARCH t USING COVERING INDEX idx_t_sec (sec=?)` | same |
| Indexed equi-join | `SELECT count(*) FROM t JOIN b ON t.bid = b.id WHERE t.sec = ?` | `SEARCH t USING INDEX idx_t_sec (sec=?)` \| `SEARCH b USING INTEGER PRIMARY KEY (rowid=?)` | `SEARCH b USING INTEGER PRIMARY KEY (rowid=?)` \| `SEARCH t USING INDEX idx_t_sec (sec=?)` |
| Sum over a filter | `SELECT sum(v) FROM t WHERE v > ?` | `SCAN t` | `SCAN t` |
| Grouped aggregate | `SELECT k, count(*), sum(v) FROM t GROUP BY k ORDER BY k` | `SCAN t` \| `USE TEMP B-TREE FOR GROUP BY` | `SCAN t` |
| `ORDER BY v DESC LIMIT 20` | `SELECT id, v FROM t ORDER BY v DESC, id DESC LIMIT 20` | `SCAN t` \| `USE TEMP B-TREE FOR ORDER BY` | `SCAN t` |
| Whole-table count | `SELECT count(*) FROM t` | `SCAN t USING COVERING INDEX idx_t_sec` | `SCAN t` |
| Join projecting rows | `SELECT t.id, b.id FROM t JOIN b ON t.bid = b.id WHERE t.sec = ?` | `SEARCH t USING INDEX idx_t_sec (sec=?)` \| `SEARCH b USING INTEGER PRIMARY KEY (rowid=?)` | same |

The largest multiples are the full scans: neither engine has an index on `v`
or `k`. musql's plan text differs from C SQLite's in four places: it lists no
temp b-tree for `GROUP BY` or `ORDER BY`, it reports a plain `SCAN t` for the
whole-table count where C SQLite scans the covering index, and for the indexed
equi-join with a count it names the two tables in the opposite order.

## 1,000,000 rows

The scan multiples hold or grow with ten times the rows.

**Apple M4** (arm64, macOS)

| Query | musql | C native | vs C native |
| --- | ---: | ---: | ---: |
| Filtered count, one predicate | 248 µs | 23.0 ms | **93× faster** |
| Filtered count, two predicates | 253 µs | 27.5 ms | **109× faster** |
| Rowid lookup | 1 µs | 3.5 µs | **3.5× faster** |
| Secondary-index equality | 3 µs | 3.5 µs | **1.2× faster** |
| Indexed equi-join | 4 µs | 5.5 µs | **1.4× faster** |
| Sum over a filter | 252 µs | 25.2 ms | **100× faster** |
| Grouped aggregate | 1.60 ms | 157 ms | **98× faster** |
| `ORDER BY v DESC LIMIT 20` | 209 µs | 27.1 ms | **130× faster** |
| Whole-table count | <1 µs | 1.36 ms | **4,200× faster** |

**Intel Xeon D-2123IT** (amd64, Linux)

| Query | musql | C native | vs C native |
| --- | ---: | ---: | ---: |
| Filtered count, one predicate | 438 µs | 60.0 ms | **137× faster** |
| Filtered count, two predicates | 1.17 ms | 68.8 ms | **59× faster** |
| Rowid lookup | 1 µs | 11.4 µs | **9× faster** |
| Secondary-index equality | 7 µs | 11.2 µs | **1.6× faster** |
| Indexed equi-join | 12 µs | 16.6 µs | **1.4× faster** |
| Sum over a filter | 507 µs | 64.5 ms | **127× faster** |
| Grouped aggregate | 3.98 ms | 396 ms | **99× faster** |
| `ORDER BY v DESC LIMIT 20` | 678 µs | 83.8 ms | **124× faster** |
| Whole-table count | 3 µs | 5.67 ms | **2,200× faster** |

## Every shape the benchmark times

**1,000,000 rows, Intel Xeon D-2123IT** (amd64, Linux), one thread

The tables above show the core shapes. The benchmark also times shapes that no
columnar filter models: `HAVING`, `OR`, `LIKE`, TEXT sorting, `DISTINCT`,
subqueries, compounds and pagination. Every one is JIT-compiled, and
`TestBenchColumnarVsC` fails if the JIT declines one. musql is faster than C
SQLite on all 26 shapes, and on the 4 single-row writes (7–8×, through
`database/sql` against mattn/go-sqlite3).

| Query | musql | C native | vs C native |
| --- | ---: | ---: | ---: |
| Filtered count, one predicate | 457 µs | 59.3 ms | **130× faster** |
| Filtered count, two predicates | 1.18 ms | 68.1 ms | **58× faster** |
| Rowid lookup | 2 µs | 11.2 µs | **5.6× faster** |
| Secondary-index equality | 7 µs | 11.1 µs | **1.6× faster** |
| Indexed equi-join | 12 µs | 16.6 µs | **1.4× faster** |
| Sum over a filter | 500 µs | 63.8 ms | **128× faster** |
| Grouped aggregate | 3.98 ms | 393 ms | **99× faster** |
| `ORDER BY v DESC LIMIT 20` | 676 µs | 83.2 ms | **123× faster** |
| Whole-table count | 9 µs | 5.53 ms | **614× faster** |
| `min`/`max` whole table | 25 µs | 86.2 ms | **3,448× faster** |
| Grouped `min`/`max` | 9.25 ms | 423 ms | **46× faster** |
| `GROUP BY ... HAVING` | 2.61 ms | 349 ms | **134× faster** |
| `OR` predicate | 5.07 ms | 67.0 ms | **13× faster** |
| `BETWEEN` range | 600 µs | 64.1 ms | **107× faster** |
| `IN` list | 11.0 ms | 109 ms | **9.9× faster** |
| `IS NULL` scan | 1.52 ms | 57.0 ms | **38× faster** |
| `LIKE` scan | 19.8 ms | 107 ms | **5.4× faster** |
| `ORDER BY` text `LIMIT 20` | 57.9 ms | 93.7 ms | **1.6× faster** |
| Grouped count, few groups | 9.77 ms | 132 ms | **14× faster** |
| `DISTINCT` | 3.37 ms | 99.1 ms | **29× faster** |
| Scalar subquery | 31.5 ms | 168 ms | **5.3× faster** |
| `IN` subquery | 11.5 ms | 86.8 ms | **7.5× faster** |
| Correlated `EXISTS` | 11.2 ms | 2.15 s | **192× faster** |
| `UNION ALL` compound | 875 µs | 130 ms | **149× faster** |
| `LIMIT 20 OFFSET 1000` | 6.55 ms | 92.3 ms | **14× faster** |
| Join projecting rows | 8 µs | 18.1 µs | **2.3× faster** |

## Vector search

Against libSQL through its Go driver, 384-dimension float32 vectors, top 10,
one thread unless noted, on a 4-core amd64 server
([benchmarks](../compat-harness/libsql/bench_test.go)):

| Workload | musql | libSQL |
| --- | ---: | ---: |
| `vector_top_k`, 100k clustered vectors | **4.1 ms, exact** | 27.5 ms, recall 10/10 |
| `vector_top_k`, 100k random vectors | **15.2 ms, exact** | 33.3 ms, recall 6/10 |
| Brute-force KNN, 100k rows, cosine | 209 ms (60 ms on 4 cores) | 264 ms |
| Brute-force KNN, 100k rows, L2 | 215 ms (61 ms on 4 cores) | 216 ms |
| Insert 2,000 vectors as text | **125–134 ms** | 173–185 ms |

libSQL's index answers from a DiskANN graph and can miss neighbours;
musql's default index returns the exact top 10 and is still faster here.

`vec1` against C SQLite with vec1 built for speed (AVX2/FMA), 100,000
clustered vectors of 384 dimensions, one thread, mean of 200 queries, on an
amd64 Xeon D ([benchmark](../compat-harness/vec1/bench_test.go)):

| Index | musql query | C SQLite query | recall@10 (musql / C) | musql train + build | C train + build |
| --- | ---: | ---: | ---: | ---: | ---: |
| flat | **25.0 ms** | 72.5 ms | 1.000 / 1.000 | 0.8 s | 0.9 s |
| ivf | **8.5 ms** | 19.3 ms | 1.000 / 1.000 | 2.8 s | 3.8 s |
| ivfpq | **1.30 ms** | 1.86 ms | 0.999 / 0.999 | 12.1 s | 16.5 s |
| ivfopq | **0.99 ms** | 1.30 ms | 0.990 / 0.993 | 60.1 s | 71.5 s |
| ivfbq | **0.98 ms** | 1.33 ms | 0.994 / 0.996 | 2.7 s | 3.5 s |

Inserting the 100,000 rows takes about the same time in both (0.59–0.63 s
for musql, 0.52–0.64 s for C).

## Against DuckDB

DuckDB is an analytical engine: columnar, vectorized, and multithreaded by
default. It is not SQLite-compatible, so it is a yardstick for musql's columnar
paths, not a replacement. The harness times it on the same data and bind values,
once on one thread and once with its default thread count, and checks its
answers against C SQLite by value.

musql runs single-threaded by default, as SQLite does. `engine.WithWorkers(n)`
lets its columnar kernels, GROUP BY and compiled predicates split a table's
segments (64k rows each) across n goroutines.

**1,000,000 rows, Intel Xeon D-2123IT** (amd64, 8 cores)

| Query | musql, 1 worker | musql, 4 workers | DuckDB, 1 thread | DuckDB, default | C native |
| --- | ---: | ---: | ---: | ---: | ---: |
| Filtered count, one predicate | 458 µs | **166 µs** | 3.36 ms | 2.00 ms | 61.9 ms |
| Filtered count, two predicates | 1.14 ms | **501 µs** | 4.89 ms | 2.52 ms | 71.3 ms |
| Sum over a filter | 652 µs | **232 µs** | 4.34 ms | 2.27 ms | 67.6 ms |
| Grouped aggregate | 4.57 ms | **3.13 ms** | 8.43 ms | 3.59 ms | 424 ms |
| `ORDER BY v DESC LIMIT 20` | 597 µs | **573 µs** | 6.06 ms | 3.08 ms | 87.2 ms |
| `BETWEEN` range | 779 µs | **278 µs** | 4.51 ms | 2.26 ms | 66.6 ms |
| `min`/`max` whole table | **28 µs** | 60 µs | 4.64 ms | 2.11 ms | 90.5 ms |
| Grouped `min`/`max` | 10.6 ms | 4.83 ms | 8.91 ms | **3.78 ms** | 448 ms |
| `OR` predicate | 7.43 ms | **2.56 ms** | 19.2 ms | 7.11 ms | 69.8 ms |
| `IN` list | 16.3 ms | **5.58 ms** | 24.0 ms | 7.45 ms | 114 ms |
| Rowid lookup | 15 µs | 15 µs | 353 µs | 510 µs | **14.4 µs** |

On one thread each, musql is ahead of DuckDB on every row except grouped
`min`/`max` (1.2× behind). With four workers it is ahead of DuckDB's default
multithreaded mode on every row but that one, where DuckDB leads by 1.3×.
Point lookups are DuckDB's weak spot and C SQLite's strength.

Run with `MUSQL_WORKERS=4` for the four-worker column.

## Reported queries (issues #69 to #74)

The queries users reported as slow in issues #69 to #74, as they wrote them,
after #89, and the sudoku's after #91 too. Each was measured on one Apple M4,
musql and C SQLite in the same hour: the sudoku rows again for #91. musql runs
through `database/sql`, best of three. C SQLite is the macOS `sqlite3` 3.51
shell with `.timer on`, best of three. "Before" is main just before #89.

`t` is the table the `create table` row makes, 10M rows. The sudoku queries are
the ones in #70 and #74, each with its digits from a recursive CTE, `VALUES` or
`generate_series`.

| issue | query | before | after | C SQLite |
| --- | --- | ---: | ---: | ---: |
| #73 | `select count(*) from generate_series(1,1000000)` | 40.2 ms | 0.6 ms | 7 ms |
| #73 | `select count(*) from generate_series(1,1000)a,generate_series(1,1000)b` | 22.2 ms | 0.7 ms | 6 ms |
| #73 | `select sum((a.value-1)*1000+b.value)from generate_series(1,1000)a,generate_series(1,1000)b` | 65.3 ms | 5.6 ms | 24 ms |
| #73 | `select sum(value)from generate_series(1,1000000)` | 53.2 ms | 1.8 ms | 11 ms |
| #69 | `select count(*) from generate_series(1,10000000)` | 400.5 ms | 3.6 ms | 59 ms |
| #69 | `select sum(value) s FROM generate_series(1, 10000000)` | 534.2 ms | 10.3 ms | 115 ms |
| #69 | `SELECT s id, 'sum' name from(select sum(value) s FROM generate_series(1, 10000000) )` | 534.0 ms | 10.1 ms | 114 ms |
| #69 | `create table t as select value%7 a,value%11 b,value i from generate_series(1,10000000)` | 2912 ms | 531 ms | 696 ms |
| #69 | `select a,sum(i) from t group by a` | 13.2 ms | 13.2 ms | 1413 ms |
| #69 | `select count(*) from t` | <0.1 ms | <0.1 ms | 21 ms |
| #69 | `select distinct a from t` | 12.3 ms | 12.2 ms | 244 ms |
| #69 | `select sum(i) s from t` | 2.6 ms | 2.7 ms | 181 ms |
| #69 | `select sum(log(i)) from t` | 46.4 ms | 45.6 ms | 260 ms |
| #71 | `select a,sum(i) from t group by a+1` | 1663 ms | 20.0 ms | 1667 ms |
| #71 | `select a+1,sum(i) from t group by a+1` | 1757 ms | 16.7 ms | 1679 ms |
| #71 | `select a+1,sum(i) from t group by a` | 12.4 ms | 12.7 ms | 1413 ms |
| #72 | `select sum(distinct round(value/1.5))from generate_series(1,10000)` | 1.7 ms | 0.1 ms | 0.7 ms [1] |
| #72 | the same over `generate_series(1,100000)` | 15.1 ms | 1.0 ms | 7 ms |
| #72 | the same over `generate_series(1,1000000)` | 162.3 ms | 12.2 ms | 68 ms |
| #74 | sudoku, digits from a recursive CTE | 88.8 ms | 12.0 ms | 36 ms |
| #74 | sudoku, digits from `VALUES` | 100.2 ms | 12.1 ms | 36 ms |
| #74 | sudoku, digits from `generate_series` | 92.1 ms | 12.0 ms | 43 ms |
| #70 | the harder sudoku | 7.33 s | 0.95 s | 3.09 s |

[1] The shell's 1 ms timer reads 0 for one run of this query. Its time is from
1,000 runs, less the shell's own cost per statement.

On the Xeon D the sudoku takes about 55 ms against C SQLite's 99 ms (mattn), and
the harder one 4.3 s against 7.9 s.

### Issue #95, and REAL columns with NULLs

The GROUP BY queries reported in #95, and filters and aggregates over a REAL
column holding NULLs, which until #102 kept every compiled program off the
column. Measured as above, on an M4 also running other jobs (load average
about 29), so every time here is higher than on a quiet machine, C SQLite's
too. "Before" is main just before #98 for #95, and just before #102 for the
rest.

`u` is `create table u as select value id, case when value % 10 = 0 then null
else (value % 300 - 150) * 0.25 end x, value % 17 * 1.5 y from
generate_series(1, 1000000)`: 1M rows, a NULL in every tenth `x`.

| issue | query | before | after | C SQLite |
| --- | --- | ---: | ---: | ---: |
| #95 | `select sum(value)from generate_series(1,1000000) group by round(log(value))` | 1055 ms | 112.7 ms | 263 ms |
| #95 | `select sum(value)from generate_series(1,1000000) group by cast(round(log(value)) as int)` | 931 ms | 50.9 ms | 172 ms |
| #95 | `select sum(value)from generate_series(1,1000000) group by value%7` | 514 ms | 29.2 ms | 192 ms |
| | `select count(*) from u where x > 3` | 69.0 ms | 0.6 ms | 26 ms |
| | `select sum(x), min(x), max(x) from u` | 407.9 ms | 2.3 ms | 68 ms |
| | `select count(*) from u where x < -10 or x > 10` | 246.2 ms | 1.5 ms | 42 ms |
| | `select sum(y) from u where x between -10 and 10` | 362.3 ms | 1.6 ms | 39 ms |

## Bulk load and point reads

`bench/pointread` measures what an application does with a key-value table,
through `database/sql` for both engines: one transaction inserting 10M rows
(`k INTEGER PRIMARY KEY, v TEXT`, values like `value-1234567`) through a
prepared statement, then 12 goroutines each reading 50,000 random keys with
`SELECT v FROM kv WHERE k = ?`, every value checked. C SQLite is mattn/go-sqlite3.
Disk is the database and its sidecar files, measured with the connection open.

**Apple M4** (arm64, macOS)

| Metric | musql | C SQLite | musql / C |
| --- | ---: | ---: | ---: |
| Load, 10M rows | 4.52 s | 4.99 s | 0.90 |
| Read avg | 10.5 µs | 28.9 µs | 0.36 |
| Read p50 | 3.5 µs | 17.2 µs | 0.21 |
| Read p99 | 101 µs | 273 µs | 0.37 |
| Read max | 5.9 ms | 32.1 ms | 0.18 |
| Disk | 190.9 MiB | 218.2 MiB | 0.87 |

**Intel Xeon D-2123IT** (amd64, Linux, a shared server)

| Metric | musql | C SQLite | musql / C |
| --- | ---: | ---: | ---: |
| Load, 10M rows | 19.2 s | 22.3 s | 0.86 |
| Read avg | 18.7 µs | 55.4 µs | 0.34 |
| Read p50 | 8.8 µs | 32.5 µs | 0.27 |
| Read p99 | 265 µs | 227 µs | 1.17 |
| Read max | 8.6 ms | 21.0 ms | 0.41 |
| Disk | 190.9 MiB | 218.2 MiB | 0.87 |

The x86 machine is shared and was at a load of 7-9 on its 8 cores; there
musql's p99 came out at 0.98x, 1.16x and 1.17x C's over three runs. That tail
is not the engine's read: twelve readers on eight cores contend on
`database/sql`'s own pool lock (`DB.conn` and `putConn`, 12% of the read
phase's CPU, much of it spinning), which a read 3.5x faster than C's takes
3.5x as often. With the GC off it is about even; the M4, idle, has it at 0.37x.

Before the work that brought these, musql took 2.2x C's time to load, lost on
p99 and max, and wrote 2.1x C's bytes. What changed:

- **Load.** A transaction's inserts into an empty table build segments
  directly (engine/insert_bulk_direct.go) instead of going through the row
  store, the change log and the spill file and being rebuilt at COMMIT.
- **Disk** (47 to 20 bytes a row). Segment file version 6 keeps consecutive
  rowids as one, drops the width block of full rows, stores a TEXT column as
  4-byte heap bounds instead of 8-byte cells, and keeps 3-byte row positions
  in the TEXT equality index instead of a value, a prefix sum and a position.
- **Reads and their tail.** Each statement's freshness check stamped two
  files, a stat and an fstat that twelve readers queued on in the kernel; it
  now reads a word the writers keep in the lock file. All connections share
  one mapping of the file, so a page faults once and not once per connection.
  A new connection's first read no longer maps the file twice, and a closing
  connection that had only read no longer takes the exclusive commit lock,
  which made every connection opening at that moment sleep a lock-poll
  interval.

`bench/pointread/run` runs a short version (1M rows) and fails if musql
loses on load, avg, p50, p99 or disk; CI runs it, and
`POINTREAD_FULL=1 bench/pointread/run` is the full size. It gates two ways of
reading, in both engines: every reader through one shared `*sql.DB` (the tables
above, and the upstream shape), and each reader with its own `*sql.Conn`.

The shared `*sql.DB` was ungated until the driver's read gate
(`driver/read_gate.go`). With more readers than cores it measured the pool, not
the engine: every `QueryRow` takes `database/sql`'s pool lock twice (`DB.conn`
and `putConn`), and `sync.Mutex.Unlock` does not hand the processor to the
waiter it wakes. The waiter sat runnable while the goroutine that released the
lock kept running, and a musql read never blocks or makes a system call, so it
kept running until it next parked on that lock; a trace put 60% of the reads
over 300 µs on such a wait. A C read is a cgo call, which gives its processor
away when it runs long, and that kept C's tail short. The gate lets at most
GOMAXPROCS pooled reads run at once and parks the rest on itself instead of
leaving them runnable, so a reader that finds the pool lock held spins instead
of parking and the waiting comes in rare, long turns. On .10 pinned to 4 cores
(`taskset -c 4-7`, `GOMAXPROCS=4`, the short run, 3 runs each):

| readers | mode | engine | reads/s | p50 | p99 | p99.9 |
| --- | --- | --- | ---: | ---: | ---: | ---: |
| 12 | shared `*sql.DB` | musql, no gate | 545-597k | 4.2-4.4 µs | 414-441 µs | 1.8-2.3 ms |
| 12 | shared `*sql.DB` | musql | 533-584k | 4.2-4.4 µs | 23-26 µs | 0.47-0.68 ms |
| 12 | shared `*sql.DB` | C | 181-187k | 17.2-17.5 µs | 44-53 µs | 13.3-14.5 ms |
| 12 | `*sql.Conn` per reader | musql | 677-700k | 3.2 µs | 22-25 µs | 2.6-2.8 ms |
| 12 | `*sql.Conn` per reader | C | 183-186k | 16.2-16.4 µs | 43-46 µs | 12.2-13.5 ms |

## Notes

- The Go bridge costs C SQLite microseconds per statement: point lookups take
  roughly twice as long through mattn and `database/sql` as natively. On scans
  it is lost in the noise.
- Without the JIT, scans run on the ordinary VDBE and musql loses to C SQLite
  by a large multiple.
- Point lookups and joins do not use the JIT.
- Microsecond-scale results vary between runs, more so on the amd64 machine.

## Reproducing

From the repository root (requires CGo and a C compiler):

```sh
cd compat-harness
BENCH_ROWS=100000 \
BENCH_SKIP='min/max,GROUP BY with HAVING,OR predicate,BETWEEN,IN list,IS NULL,LIKE,ORDER BY text,group_concat,DISTINCT,subquery,EXISTS,UNION,OFFSET,UPDATE,INSERT,DELETE' \
  go test -tags sqlite_math_functions -run '^TestBenchColumnarVsC$' -count=1 -v -timeout 2h .
```

The run logs each query's plan from both engines (`PLAN` lines, before any
timing). `BENCH_ROWS` sets the table size (default 100,000), and `MUSQL_WORKERS` the
number of musql workers (default 1). Without `BENCH_SKIP` the
harness measures every workload, which takes hours. `MUSQL_JIT=0` runs musql
without the JIT; that run reports FAIL because the harness asserts the JIT
served each JIT workload, but its timings are still valid.
