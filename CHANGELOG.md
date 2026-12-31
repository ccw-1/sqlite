# Changelog

## Unreleased

### Correctness

- Rollback journals this package writes now carry SQLite's per-record checksum with a
  random seed. The old form, with no checksum, could not be rolled back by the C library
  after a crash. The reader still accepts the old form.
- Hot journal replay stops at a record whose checksum fails and keeps the pages restored
  before it, instead of refusing to open the database. It also replays every journal
  segment, and no longer rejects a journal of more than 2^20 records.
- Closing one handle no longer drops the file locks another handle on the same path holds.
  POSIX record locks belong to the process, so the close of the descriptor now waits until
  no lock is held. Streams take their wal-index read mark through the path's one descriptor
  for the same reason.
- `OpenReadOnly` and `Snapshot` no longer open the file read-write first and drop that
  descriptor without closing it. When the garbage collector finalized the leaked
  descriptor, the process lost every lock it held on the file.
- A journal no longer outlives the commit that wrote it when the database is in WAL mode,
  which covers the tail trim after a checkpoint, and when the mode leaves WAL. The next
  open replayed such a journal over a newer page 1.
- The last handle on a path now closes the wal-index descriptor.
- `database/sql` no longer overwrites a zero-byte database file whose rows are in its
  write-ahead log.
- `PRAGMA cell_size_check=ON` reads interior pages' cell pointers after the 12-byte header.
- A directory fsync that fails now reports the error instead of being dropped. Only
  `EINVAL` and `ENOTSUP`, which mean the file system cannot sync a directory, are ignored.
- Reading a write-ahead log returns an I/O error instead of treating it as the end of the
  log, which silently dropped committed transactions.
- A `database/sql` statement, `Begin` or `BeginTx` that waits behind an open transaction on
  another pooled connection now gives up when its context is done.
- `PRAGMA soft_heap_limit` and `hard_heap_limit` set the runtime's process-wide memory
  limit. The limit now ends with the handle that set it, and the lowest limit of the open
  handles applies.

### Performance

- Publishing the wal-index no longer calls fsync twice per commit. The C library does not
  sync the region either, because recovery rebuilds it. A WAL commit on a handle that
  publishes the region took 50 ms on the test machine against 0.6 ms without the syncs.

## 0.1.1

### Correctness

- WAL recovery now stops at the last complete commit. Trailing valid frames from
  an uncommitted transaction are discarded by the next writer instead of being
  rolled into its commit. A corrupt tail frame no longer advances the checksum
  chain saved in the WAL sidecar. The sidecar version is 2.
- Malformed interior table and index cells now return corruption errors instead
  of panicking on a short child pointer read.

### Performance

- Rowid seeks reuse an exact cursor hit, which speeds ascending rowid joins.
- Point UPDATE statements read directly into reusable transaction buffers and
  avoid per-statement scan and apply closures. Nested UPDATE statements from
  triggers get separate match buffers.
- Index seeks decode records into a reusable buffer, read local payloads in
  place and preallocate the cursor frame stack.
- Raw scan point queries start with small value and byte chunks instead of
  allocating a full 4096-value block and a 64 KiB arena chunk for one row.

### Verification

- Added WAL tail recovery tests for trailing uncommitted frames and a bad tail
  checksum.
- The full package suite and race suite pass against the local SQLite oracle.
  `go vet`, `gofmt` and the Windows amd64 build check pass. The full package
  suite also passes on z/OS (pok56, Go 1.27.5) against SQLite 3.48.

## 0.1.0

First release of the pure Go SQLite engine.

### Compatibility

- Reads and writes SQLite 3.54.1 database files, including rollback journals
  and write-ahead logs.
- Interoperates with the C library in both directions, including C-created
  WAL files and rollback journals.
- Implements the C fts5 shadow-table layout, contentless delete, delete
  markers, and the C r-tree node format.
- Publishes the SQLite-format `-shm` region with C read marks and byte-range
  locks. The whole-file lock remains the fallback for rollback journals and
  unavailable or stale shared-memory state.

### SQL and driver

- Covers the common SQL surface: transactions, savepoints, joins, CTEs,
  compound selects, window functions, UPSERT, RETURNING, triggers, views,
  ATTACH, VACUUM, JSON functions and table-valued functions.
- Supports rowid, WITHOUT ROWID and STRICT tables, generated columns,
  expression and partial indexes, attached databases and cross-database DML.
- Registers the `sqlite` `database/sql` driver with Exec, Query, Prepare,
  transactions, context methods, metadata and named parameters.
- Provides `generate_series`, `json_each`, `json_tree`, `zipfile`, `rtree`,
  `fts5`, `dbstat` and `sqlite_dbpage` virtual tables.

### Query engine

- Uses a generation-tagged page store, a byte-budgeted page cache, parsed
  write-transaction pages, a next-rowid cache and a parsed-statement cache.
- Includes raw scan projections, filters, filtered counts, bounded top-N
  ordering and rowid-range scans.
- Uses cost-based index selection with `sqlite_stat1`, rowid chain and star
  join ordering, transient automatic join indexes and multi-index OR plans.

### Verification

- Differential corpus, randomized SQL, file-format, write-interop and WAL
  alternation tests against the C shell.
- EXPLAIN bytecode comparison covers 2654 statements on the 3.56 and 3.54
  oracles and 1597 statements on the 3.48 oracle.
- Fuzz targets cover SQL parsing, record decoding, page headers, database
  headers and FTS5 merges.
- Package, race, vet and gofmt checks pass on Linux. z/OS and Windows builds
  pass. The z/OS suite passes on pok56.

### Known limits

See [docs/GAPS.md](docs/GAPS.md) for the current differences from C SQLite.
