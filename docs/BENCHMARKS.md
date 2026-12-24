# Benchmarks

Run the benchmark suite from the repository root:

```sh
go test -run '^$' -bench . -benchtime=1s -count=3
```

The same command runs unchanged on z/OS with the Go 1.27 toolchain. Record the
`GOOS`, `GOARCH`, CPU and database page size beside the numbers, because a
small page size and a slow filesystem change the insert cost much more than the
scan cost.

This host varies by up to 2x between runs, and some z/OS workloads vary 2-3x.
Compare two binaries in the same run, or compare allocation counts with
`-benchmem`. Treat the absolute values as regression references, not as targets
for a different host.

## Local baseline

Linux/amd64, AMD Ryzen 7 5800H, 200 ms per benchmark, one run:

```text
BenchmarkInsertBatch-16    3    27433070 ns/op    489408 B/op   3315 allocs  (1000 inserts per transaction)
BenchmarkScan-16           3     3160870 ns/op   3256904 B/op  20274 allocs  (20000 rows)
BenchmarkJoinRowid-16      3    10481185 ns/op   6264253 B/op  60713 allocs  (20000 rowid join)
BenchmarkUpdateRowid-16    3    89353828 ns/op  38927794 B/op 522065 allocs  (20000 prepared updates)
BenchmarkInsertMany-16     5    70542585 ns/op  12547713 B/op 122443 allocs  (20000 prepared inserts)
```

`BenchmarkInsertBatch` commits once per 1000 rows, so its time includes one
journal write and fsync. `BenchmarkScan` walks a 20000 row table through the
public scan API.

## Review pass 2026-12-23

Same-run A/B comparison on Linux/amd64, AMD Ryzen 7 5800H, with
`TMPDIR=/dev/shm`, `-benchtime=2s -count=2`, before v0.1.0 `85a5c53` and
after the v0.1.1 changes:

| Benchmark | Before | After | Change |
|---|---:|---:|---|
| `RowidLookup` | 43.8 us, 268 KB, 66 allocs | 11.6 us, 10 KB, 65 allocs | 3.7x faster, 26x less memory |
| `JoinRowid` | 6.22 ms | 2.79 ms | 2.2x faster |
| `UpdateRowid` | 27.9 ms, 11.5 MB, 103711 allocs | 19.4 ms, 8.5 MB, 23715 allocs | 1.4x faster, 4.4x fewer allocs |
| `LookupAutocommit` | 11.3 us, 10.4 KB, 83 allocs | 9.2 us, 5.0 KB, 53 allocs | 1.23x faster, 2x less memory |
| `Scan` | 604 us | 610 us | unchanged |

The point lookup gain comes from keeping the first raw-scan value and byte chunks
small instead of allocating 4096 values and 64 KiB for one row. The rowid join
now returns immediately when `SeekRowid` lands on the requested cell already.
Point updates read straight into reusable transaction buffers and no longer
build per-statement scan and apply closures. Index seeks reuse their decode
buffers and read local payloads in place.

The comparison with C below predates this review pass for the lookup, update and
join rows. Rerun `scripts/benchcmp.sh` to refresh those ratios on the current
host.

## z/OS baseline

z/OS 03.01.00 on ZOSCAN56, Go 1.27.4 `zos/s390x`, 200 ms per benchmark, one
run, temporary databases under `<zos-workspace>/tmp`:

```text
BenchmarkInsertBatch-24   13   17985702 ns/op   (1000 inserts per operation)
BenchmarkScan-24          22    9594940 ns/op   (20000 rows per operation)
```

The z/OS run uses `go clean -testcache` before the suite. Record a new baseline
when the host, filesystem or page size changes. Do not over-claim z/OS wins:
s390x can elide composite-literal zeroing that amd64 performs.

## z/OS string instructions

Measured on the z/OS host with `go test -bench`, comparing the assembly helper
with the portable Go loop in the same binary:

```text
fold ASCII case      64 B    99.7 ns (642 MB/s)    Go 164.6 ns (389 MB/s)
                    256 B   188.7 ns (1357 MB/s)   Go 471.8 ns (543 MB/s)
                   1024 B   615.9 ns (1663 MB/s)   Go 1706 ns  (600 MB/s)
scan for a table    256 B    35 ns  (7371 MB/s)   Go 125 ns   (2043 MB/s)
                   4096 B   498 ns  (8230 MB/s)   Go 1876 ns  (2184 MB/s)
tokenize 2.4 KiB       --   20.1 us (117 MB/s)    rune loop 63.3 us (37 MB/s)
trim right, 1 KiB+200  84 ns                     Go loop 170 ns
trim left, 1 KiB+400   55 ns                     strings.TrimLeft 207 ns
```

Indexed inserts, 20 000 rows in one transaction:

```text
one index    232 ms   361 MB   1.86 M allocs  ->  74.6 ms   33 MB   641 k allocs
two indexes  440 ms   982 MB                 ->  82.5 ms   44 MB
unique index  --      --                      ->  6200 ms  was, now 57 ms
```

A plain scan keeps its records encoded and decodes one row at a time:

```text
20 000 rows   3.42 ms   6.67 MB   148 allocs   ->   2.56 ms   3.73 MB   59 allocs
```

The TRT table scan is not in the engine: it wins on a pure scan, but the only
candidate workload has runs too short to amortise the call. The tokenizer gained
its 3.1x from a 256-byte table and a byte fold, which need no assembly at all.
Both fall back to the Go loop for the tail under one block, so short values cost
only the call.

## Streaming and introspection

The native API uses `DB.QueryStream`, and the `database/sql` driver uses it
when the DSN says `stream=1`:

```text
Query        4.08 ms   6.67 MB   148 allocs
QueryStream  0.94 ms    4.3 KB    26 allocs
```

Introspection over a 5 000 row table:

```text
SELECT count(*) FROM a dbstat table   737 us -> 274 us, 689 KB -> 144 KB allocated
```

Queries that used to read everything, on a 20 000 row table:

```text
SELECT ... LIMIT 10                 3.30 ms -> 33 us
SELECT count(*)                     3.39 ms -> 30 us   (count(1) stays 3.39 ms)
```

Autocommit statements, where every statement takes the file lock and journals:

```text
UPDATE inside a transaction          2.9 us per row  (4.4x of C, same run pair)
UPDATE in autocommit                 65 us per statement, 117 allocations
```

## Raw scan fast paths

Raw scans decode only the columns a query needs. A one-column result is
materialized into value rows during the scan. Multi-column projections keep
record copying because materializing every value measured slower for wide rows.

Current reference measurements on a 20 000 row table:

| Path | Time | Bytes | Allocations |
|---|---:|---:|---:|
| one-column materialized scan | about 1.92 ms | 3.27 MB | 76 |
| one-column expression scan | about 2.42 ms | 3.27 MB | 80 |
| filtered one-column scan | about 3.2 to 3.6 ms | 3.27 MB | 96 |
| filtered count | about 1.31 ms | 9.2 KB | 69 |
| BETWEEN count | about 1.87 ms | 11 KB | 76 |
| ordered one-column scan | about 7.3 ms | 1.16 MB | 316 |
| rowid-order scan | about 0.038 ms | 74.6 KB | 170 |
| rowid-range scan | about 0.031 ms | 77.3 KB | 47 |
| rowid-range count | about 0.016 ms | 4.2 KB | 43 |

Raw scans use an index only when the planner would not. A table with an index
becomes eligible only when `chooseIndex` returns no plan, and an index range
that returns index order stays with the planner. Filtered counts can use an
indexed table because a count has no row order. Raw top-N ordering keeps equal
keys in scan order through a sequence number in each heap entry.

## Comparison with C SQLite

`scripts/benchcmp.sh [N] [WORKLOAD...]` builds a C program against the
amalgamation at `$SQLITE_SRC` and a Go program that runs the same SQL with the
same statement counts, then prints both times and the Go/C ratio. The C side
uses the C API and the Go side the native API, both with a statement prepared
once.

Reference run on Linux/amd64, AMD Ryzen 7 5800H, 20000 rows:

```text
workload         C ns        Go ns    ratio
insert        5335787     19165338     3.6x
scan          2440312      3446126     1.4x
scanstream     2465841       803531     0.3x
lookup      201497655    222005742     1.1x
update        9117214     23610805     2.6x
join          1070600      6173275     5.8x
group         3888896      7145774     1.8x
order         1212506      2262275     1.9x
```

The **0.9x** figure in earlier measurements belongs to `lookup`, the
point-query workload, not to `scan`. In this run `lookup` is 1.1x and `scan` is
1.4x; a second run on the same host measured `scan` at 2.2x. `scanstream` uses
the streaming API, so its ratio is not comparable to the materializing scan.
The absolute numbers move with the host's load, so compare a row with a row
from the same run, not across runs.

## Where the remaining gap is

The remaining gap is algorithmic rather than code generation. The C engine
walks a cursor and decodes one row at a time through a bytecode loop, while this
engine allocates a value slice per row and used to re-parse SQL per row. The
main improvements have been:

- decode table scans into a reused buffer and copy kept rows into a chunked
  arena;
- evaluate the NOCASE and RTRIM collations in place;
- remove a second record decode from every updated row;
- lay out pages in index order so appends write only the header, the new cell
  pointer and the new cell;
- hoist aggregate work out of the per-row step;
- compile raw projections, filters, filtered counts and bounded top-N ordering.

A prepared SELECT still clones the parsed AST once per execution: about 470 ns
and eight allocations. That is measurable on a point lookup but negligible on a
scan, so the remaining work focuses on per-row decode and call structure.

## Rejected experiments

These changes were measured and reverted because they did not improve the
result:

- compiled arithmetic raw filters, which increased count-filter time from about
  1.90 ms to 2.22 ms and allocations from roughly 65 to 82;
- a flat raw-row value slice, which increased memory;
- a two-byte record serial-type fast path, which was inside host noise;
- a varint fast path that measured no change;
- two write-path ideas that measured nothing.

The two-byte serial-type experiment was distinct from the retained one-byte
serial-type fast path, which calls `decodeVarint` only for multi-byte serial
types and improved every scan benchmark.
