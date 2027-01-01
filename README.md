# sqlite

A pure Go engine for SQLite 3.54.1 database files. No cgo, no dependencies
outside the Go standard library, and the same database file works with the
C SQLite library.

The project exists because some users need an embedded database whose files
are SQLite files, with a Go implementation that also runs on z/OS.

## Goals, in priority order

1. **Binary compatibility with SQLite 3.54.1 database files.** A file written
   here must open in the C library, and a file written by the C library must
   read here. The file format is the contract.
2. **Performance.** Target the range of a CGO SQLite build, not a naive
   portable implementation. The pure Go design avoids the cgo call boundary.
3. **Functional compatibility with SQLite 3.54.1.** Match SQL semantics and
   observable behavior, with differences documented rather than accidental.
4. **`database/sql` driver support.** Register a usable driver with the usual
   `Exec`, `Query`, `Prepare`, transaction and context interfaces.

## Release status

Version **0.1.2** is the current release. It fixes lost file locks when one
handle closes, rollback journals that the C library could not roll back, hot
journal replay, and a journal left behind after a WAL tail trim, and it removes
two fsyncs from each WAL commit. Version 0.1.1 fixed WAL tail recovery and
corrupt interior cell bounds. Version 0.1.0 was the first release. The engine opens and writes
SQLite 3.54.1 files, runs the common SQL surface, and passes the package and
race suites, vet, gofmt and the Windows build. The package suite also passes on
z/OS against SQLite 3.48. Compatibility tests compare results with the SQLite
shell when it is available.

- [CHANGELOG.md](CHANGELOG.md): release contents.
- [DESIGN.md](DESIGN.md): format, transaction, cache and performance decisions.
- [docs/DRIVER.md](docs/DRIVER.md): a complete `database/sql` example.
- [docs/GAPS.md](docs/GAPS.md): remaining differences from C SQLite.
- [docs/BENCHMARKS.md](docs/BENCHMARKS.md): measured performance and methodology.
- [docs/explain-bytecode.md](docs/explain-bytecode.md): EXPLAIN fidelity and coverage.
- [docs/shm-plan.md](docs/shm-plan.md): WAL index and locking design.

## Working today

- SQLite header, page and b-tree reading and writing, page sizes 512 to 65536,
  UTF-8, table and index trees of any depth, overflow chains and the SQLite
  freelist. SQL text and blob literals both parse.
- Rollback journal, write-ahead log, crash recovery, WAL checkpointing and
  cross-process read/write locks on Unix, z/OS and Windows. WAL uses the
  SQLite-format `-shm` region and C byte-range locks, with the whole-file lock
  retained as a fallback.
- Column type affinity is applied on storage and comparisons, as SQLite does.
- Rowid tables, WITHOUT ROWID tables, STRICT tables, generated columns,
  AUTOINCREMENT and composite or non-INTEGER primary keys.
- Secondary indexes: plain, UNIQUE, descending, NOCASE, expression and partial.
  Column COLLATE declarations and COLLATE expressions use BINARY, NOCASE and
  RTRIM. Attached databases support cross-database SELECT, INSERT/UPDATE/
  DELETE, DDL, indexes, views and triggers, one statement at a time.
- Constraints: NOT NULL, CHECK, UNIQUE and FOREIGN KEY with CASCADE, SET NULL,
  SET DEFAULT and deferred checking.
- BEFORE, AFTER and INSTEAD OF triggers, recursive triggers, views, RAISE and
  SELECT trigger bodies.
- DML: INSERT VALUES/SELECT/DEFAULT VALUES, INSERT OR IGNORE/REPLACE,
  REPLACE INTO, ON CONFLICT DO NOTHING/UPDATE, UPDATE, UPDATE FROM,
  UPDATE OR modes, DELETE and RETURNING. SQL `BEGIN`, `COMMIT`, `END`,
  `ROLLBACK`, `SAVEPOINT`, `RELEASE` and `ROLLBACK TO` keep one connection-level
  transaction across calls.
- DDL: CREATE TABLE/INDEX/TRIGGER/VIEW, CREATE TABLE AS SELECT,
  IF NOT EXISTS, DROP TABLE/INDEX/TRIGGER/VIEW, ALTER TABLE ADD/RENAME/DROP
  COLUMN, RENAME TO, ANALYZE and REINDEX.
- Queries: WHERE, ORDER BY with NULLS FIRST/LAST, LIMIT/OFFSET, DISTINCT,
  GROUP BY, HAVING, result aliases in GROUP BY/ORDER BY, implicit table aliases
  without AS, aggregates including group_concat/string_agg, DISTINCT
  aggregates, aggregate FILTER and aggregate ORDER BY, inner/comma/LEFT/RIGHT/
  FULL/NATURAL joins and JOIN ... USING, derived tables, non-recursive and
  recursive WITH CTEs, UNION/UNION ALL/INTERSECT/EXCEPT, scalar/IN/EXISTS
  subqueries (correlated too), CASE, CAST, LIKE/GLOB/BETWEEN and window
  functions with ranking, aggregates, LAG/LEAD, value functions, explicit ROWS
  frames, RANGE peer frames, integer RANGE offset frames, GROUPS frames,
  EXCLUDE modes, named windows, inline named-window overrides and windows over
  joins and grouped results.
- Scalar functions include coalesce, ifnull, nullif, iif, substr, instr,
  replace, trim family, hex, quote, typeof, char, unicode, round, sign,
  ceil/floor/trunc, trigonometric and hyperbolic functions, exp, logarithms,
  mod, pow/power, pi, degrees, radians, sqrt, decimal functions,
  octet_length, concat, concat_ws, unhex, SQLite printf/format conversion,
  zeroblob, randomblob, JSON arrows, `if`, json_array_length, exact SQLite real
  text formatting, random, JSON basics and date/time with strftime verbs,
  localtime/utc, timediff, subsecond output and the auto modifier.
- PRAGMAs: header values, page counts, encoding, journal_mode,
  recursive_triggers, database_list, table_info/table_xinfo, table_list,
  index_list/index_info/index_xinfo, foreign_key_list, max_page_count,
  foreign_key_check, integrity_check, quick_check, wal_checkpoint, optimize,
  incremental_vacuum, legacy_alter_table, indexes and triggers on STRICT
  tables, ANALYZE statistics in index choice, comma-join order, automatic join
  indexes, multi-index OR plans, skip-scan, covering index scans,
  `automatic_index`, the read-only `sqlite_dbpage` module, `dbstat` and the
  common connection settings.
- Virtual tables: `generate_series`, `json_each`, `json_tree`, `zipfile` with
  transactional writes, a functional `rtree`/`rtree_i32`, and `fts3`/`fts4`/
  `fts5` with MATCH, `bm25`, `highlight`, `snippet` and the hidden `rank`
  column. The fts5 unicode61 tokenizer matches the C case folding and
  diacritic tables and accepts `remove_diacritics`, `tokenchars` and
  `separators`; the ascii, `porter` and `trigram` tokenizers are implemented.
  External content and contentless tables work with the
  `rebuild`/`delete`/`delete-all` commands. A table created here with `fts5`
  owns the five shadow tables the C library expects, in the C block layout, so
  the C library opens it, searches it and reports `PRAGMA integrity_check` =
  ok. An r-tree written here uses the C node format and passes `rtreecheck`.
- A `database/sql` driver registered as `sqlite`, covering Exec, Query,
  Prepare, Begin/BeginTx, Ping, context methods, connector, metadata,
  RowsNextResultSet, session reset, validation, named-value checks and
  `:memory:`.
- `?`, `?NNN` and named (`:name`, `@name`, `$name`) parameters, with cached
  plans and a parsed schema cache.
- `fsdir` and `tables_used` expose a directory listing and the tables a
  statement uses, like the shell extensions.
- Differential tests compare the engine with the C shell, including a corpus
  of about 270 statements, randomized SQL, file-format workloads, alternating
  writes, WAL checkpoints and full text churn.
- `make fuzz` runs the record, page header, database header and SQL parser
  fuzz targets.

## Not yet

The remaining gaps are tracked in [docs/GAPS.md](docs/GAPS.md). `fts3` and
`fts4` creation is refused because their shadow layout differs from fts5. Some
PRAGMA settings have no meaning in a pure Go engine, and a few SQL and planner
edge cases remain. `docs/FTS-FORMAT.md` records the fts5 layout and what it took
to match it.

## Running the differential tests

The differential tests compare this engine with the C shell named by `SQLITE3`.
The default search path starts with the official source tree in
`<development-workspace>/sqlite`, then
falls back to older local builds and `PATH`. The full text comparisons skip
unless the shell was built with FTS5:

```sh
# build the official shell with FTS5
make -C "$HOME/sqlite" sqlite3
SQLITE3=$HOME/sqlite/sqlite3 TMPDIR=/tmp go test ./...
```

The current `<development-workspace>/sqlite` tree reports SQLite 3.56.0. Its build enables
`ENABLE_PREUPDATE_HOOK`, changes the 3.56 IN-list probe, and includes BINARY
collation markers in rowid compound keys. `TestExplainPlainScanMatchesC` reads
the oracle compile options and version and sets the EXPLAIN compatibility fields
on its database, so the same test also runs against the 3.54 and 3.48 shells.
A test that cannot compare because the oracle lacks FTS5 calls `t.Skip`, so the
suite still passes with the stock shell; it just covers less. `oracleAtLeast`
and `oracleHasFunction` gate the statements a newer C library accepts, which
matters on z/OS, where the reference is 3.48.

## Compatibility notes

- z/OS database files are retagged binary on creation; a text-tagged file is
  rejected at open so automatic conversion cannot corrupt pages.
- `PRAGMA max_page_count` caps the header page count; an over-limit commit
  returns `ErrFull`.
- File pages use 64-bit offsets. A sparse file larger than 2 GiB opens and
  reads correctly, and `page_count` follows the header rather than the file
  length.
- Reads hold a shared lock for the public operation, not for a SQLite-style
  read transaction.
- WAL has an automatic checkpoint policy and an explicit `DB.Checkpoint`,
  `sqlite DB checkpoint` or `PRAGMA wal_checkpoint`. Writable handles publish
  the SQLite-format `-shm` region and use C read marks and byte-range locks. A
  `<db>-wal.idx` sidecar remains the fallback when the shared region is missing
  or stale. The log itself is shared with the C library, and a log left by a
  killed C writer reads here. While a write transaction is open here, a C
  client is refused with `database is locked`.
- Rollback journals are shared too: a transaction holds its undo pages in
  memory and writes the journal file at commit, in SQLite's format, so a C
  build rolls back a crashed commit correctly. A file with no write permission
  opens for reads and refuses writes with a read-only error.
- A full text table is readable by a C build that includes the matching
  module. An fts5 table created here uses the C shadow layout and passes
  `PRAGMA integrity_check` in the C library. A C build without FTS5 support
  cannot open it.
- Views and INSTEAD OF INSERT/UPDATE/DELETE triggers work; view DML without a
  trigger and view queries inside an explicit transaction are not supported.
- An r-tree table is portable because its `%_node` tree is the C format, and a
  zipfile table stores its archive as an ordinary ZIP file. `DB.Dump` replays
  the rows of a full text table and of an r-tree, so a dump restores both here.

## Using the database/sql driver

Import the package for its driver and open the database by name:

```go
import (
	"database/sql"

	_ "github.com/ccw-1/sqlite"
)

db, err := sql.Open("sqlite", "contacts.db")
if err != nil {
	log.Fatal(err)
}
defer db.Close()
```

The driver supports Exec, Query, QueryRow, Prepare, Begin/BeginTx, context
methods, named parameters, column metadata, `LastInsertId`, `RowsAffected` and
`:memory:`. See [docs/DRIVER.md](docs/DRIVER.md) for a complete program.

## Build and test

```sh
make test
make build
./build/sqlite -version
```

The compatibility tests use the official shell in
`<development-workspace>/sqlite` when it is available. Set `SQLITE3=<sqlite-oracle>` or put `sqlite3` on `PATH`. The
`<development-workspace>/sqlite` source tree builds one with `make sqlite3`. The database file format
target remains SQLite 3.54.1, which 3.56 reads and writes compatibly.

On a host whose `/tmp` has a small quota, run
`TMPDIR="$HOME/tmp" make test`.

## z/OS

The package builds with the z/OS Go toolchain and uses only the portable
standard library. A database is binary data, so a z/OS file must be tagged
binary or left untagged. Do not let auto-conversion turn page images into
EBCDIC. SQLite text stays UTF-8 on every platform, including z/OS.

The write path uses `ReadAt`, `WriteAt`, `Sync` and `Truncate`, never memory
mapped pages or cgo. The page cache and journal are ordinary Go memory.

## Performance

The design targets CGO class throughput with pure Go:

- a page cache that returns immutable page slices, so a scan does not allocate
  a page buffer per page;
- a parsed page cache inside a write transaction, so an insert does not reparse
  its path from disk;
- a per-table next-rowid cache, so a batch insert does not walk the right edge
  of the tree for every row;
- a rollback journal assembled once per transaction instead of one write per
  dirty page;
- a `database/sql` driver that reuses one engine per absolute path and keeps
  transactions on the connection that started them;
- no cgo call boundary and no SQLite API marshalling.

Measured on this workstation with `go test -bench .`:

| Benchmark | Result |
|---|---|
| Insert, 1000 rows in one transaction | about 2.9 ms |
| Scan, 20000 rows | about 4.8 ms |

The numbers are a baseline, not a claim against every CGO build.
`scripts/benchcmp.sh` compares this engine with C SQLite on the same workloads;
[docs/BENCHMARKS.md](docs/BENCHMARKS.md) records the methodology and results.

## License

MIT. See [LICENSE](LICENSE).
