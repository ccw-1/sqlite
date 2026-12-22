# Changelog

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
