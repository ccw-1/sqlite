# Gaps against C SQLite 3.54.1

Measured against the C library on this host and refreshed after the review
fixes of 2026-12-13. The file
format is the compatibility contract: ordinary databases round-trip through the C
library, and the log and journal files interoperate (see below). Each claim here
was checked against the engine or against the C library; the lists were compared
name by name.

## SQL statements and expressions

The common SQL statement surface is implemented, including transactions,
savepoints, ATTACH/DETACH, VACUUM, views, triggers, joins, CTEs, window
functions, UPSERT, RETURNING and JSON table-valued functions.

- A `WITHOUT ROWID` table reads inside an explicit transaction (its rows live in
  the primary key b-tree, which the transaction walks like any other scan).
- A delete on a `WITHOUT ROWID` table that would empty an index leaf is left to
  the rebuild at commit (the leaf is never written empty), and an update of such
  a row replaces the payload in place, whether the row lives in a leaf or in an
  interior page. A `WITHOUT ROWID` table stores each row once, in either place,
  so scans and rebuilds read both.
- ATTACH accepts `file:` URIs with `mode=ro|rw|rwc`, `immutable=1` and the
  ignored `cache`/`vfs` parameters; a read-only attachment refuses writes with
  the C library's message. ATTACH writes use an intent file and whole-file
  backups. A main commit
  failure after an attached commit is reconciled at the next open rather than
  immediately.
- `ALTER TABLE DROP COLUMN` handles an inline single-column foreign key.
  Composite foreign keys and table-level CHECKs keep their ownership refusals.
- `PRAGMA writable_schema` accepts ON/OFF/RESET and raw INSERT, UPDATE and
  DELETE on `sqlite_master`. General schema-corruption recovery is not
  automated.
- `EXPLAIN` emits this engine's instruction stream, not SQLite VDBE bytecode. `EXPLAIN QUERY
  PLAN`, however, matches the C library's text: the comparison a rowid bound came from
  (`rowid>?`, `rowid>? AND rowid<?`), the covering-index and column terms, and both shapes of
  OR plan (one search when every branch uses the same index, `MULTI-INDEX OR` with numbered
  branches otherwise). `TestQueryPlanParity` compares a battery of query shapes with the C
  library and lists the ones where the plans still differ, each with the reason:
  `count(*)` counts the cells of the table's b-tree a page at a time (22 us for 20 000 rows)
  where the C library scans a covering index, which is why its plan text says `SCAN` rather than
  `SCAN ... USING COVERING INDEX`. The no-statistics battery now also covers an IN prefix with a
  later range or equality, range ORDER BY without a sorter, same-index range OR, and range-aware
  join order. The IN-plus-range fix also repairs a correctness bug: a later range bound is no
  longer used as the leading seek key. Populated `sqlite_stat1` statistics now drive equality,
  IN, range, ORDER BY, and two-table nested-loop cost choices. Join equality and IN constants
  propagate across an inner-join equality, so the other relation can use a rowid equality or
  IN probe. Three-table rowid equality chains start at the source, indexed literal or sink
  relation, matching the C library. EXPLAIN QUERY PLAN renders a rowid IN list as rowid=? as
  the C library does. A `WITHOUT ROWID` table seeks its primary key and serves `ORDER BY` over
  the key, forwards or
  backwards, without a sorter, as the C library does.
- A full text table created here with `fts5` is a C-readable file (see Modules), and a plain table
  the C library created is writable here: its text is in `%_content`, so the index is rebuilt from
  the documents on a write and C validates the result. A contentless or external content table the
  C library created is read-only here, because a rebuild would have no text to work from (see
  Modules);
  one created with `fts3`/`fts4` is not.
- Row values work in comparisons, in an `IN` list, against a subquery
  (`(a,b) IN (SELECT x,y FROM t)`, correlated too), in `UPDATE ... SET (a,b)`
  and in a `WHERE` clause. A literal pair of different widths reports SQLite's
  `row value misused`, and a subquery of the wrong width names both counts
  (`sub-select returns 1 columns - expected 2`).
- `UPDATE ... FROM (subquery)` materialises the subquery as a table and runs the statement
  against it, so an alias that names an existing table or view is materialised under a
  generated name (`__derived_from_N`) and the statement's uses of the alias are renamed to it.
  The C library shadows the outer name, and both now run the same statement. An alias is
  optional, as in SQLite.
- A derived table holds a SELECT (simple or compound), a VALUES list or a `WITH` clause
  (`SELECT * FROM (WITH c AS (SELECT ...) SELECT * FROM c)`). The derived body runs as its
  own statement, so the CTEs of that body are its own; an outer CTE is still in scope
  because the enclosing statement is expanded before it runs.
- `?`, `?NNN` and named (`:name`, `@name`, `$name`) parameters are bound without rewriting
  the SQL for SELECT, UPDATE, DELETE, INSERT ... VALUES and anything with RETURNING. A
  compound SELECT substitutes literals into the text instead, because its arms run as
  separate statements and each parses with them. A named placeholder substitutes too, so a
  name that is not supplied reads as NULL rather than failing the argument count. Statements
  with subqueries still substitute as well, since the subquery is executed and inlined.

## Functions

Core scalar, aggregate, window, date/time, math, JSON, JSONB and JSON5
functions are present. The following C shell or extension functions are absent:

- Implemented: `base64`, `base85`, `is_base85`, `regexp`, `regexpi`, `sha1`,
  `sha1b`, `sha3`, `sha1_query`, `sha3_agg` (default 256-bit), `sha3_query`,
  `decimal_exp`, `decimal_pow2`, `ieee754`, `ieee754_*`, `strtod`, `subtype`,
  `soundex`, `stmtrand`.
- `stmtrand()` matches the C library's observable behaviour: a random integer per call, and
  two calls in one statement differ there as well. Its seeding is the Go generator's rather
  than the C library's.
- `sqlite_offset(X)` returns the file offset of the row's record payload, as
  the C library does (the C opcode ignores the column number), NULL when the
  argument is not a column or the row is not in a table b-tree (a WITHOUT
  ROWID table), and it matches the C library byte for byte on a file C wrote.
  `sqlite_log(X, MSG)` returns NULL and refuses any other arity with the C library's
  "wrong number of arguments to function sqlite_log()".
- The r-tree diagnostic helpers are implemented and agree with the C library: `rtreecheck()`,
  `rtreenode(ndim, blob)` and `rtreedepth(blob)`. The last two take a **node blob**, not a table
  name, which is why `rtreenode('rt', 1)` returns nothing and `rtreedepth('rt')` raises
  `Invalid argument to rtreedepth()` in the C library too.
- `offsets()`, `matchinfo()` and the `optimize()` function belong to **fts3 and fts4** in this
  SQLite: its fts5 registers `bm25`, `highlight` and `snippet` only. Called on a full text table
  they now answer the C library's `unable to use function <name> in the requested context`, and
  they are fts3 features, not gaps, since fts3 and fts4 tables cannot be created here.

`json_array_insert` and `jsonb_array_insert` insert and shift, `json_insert` leaves
an existing element alone, and `json_set`/`json_replace` replace, as the C library
does. `median`, `percentile`, `percentile_cont` and `percentile_disc` (extensions
compiled into the C shell build) are implemented, including their window form,
but an interpolated result can differ from the C library's by one unit in the
last place on a host whose compiler rounds the inline product differently.

`PRAGMA function_list` has 167 rows where the C build has 237; the difference is
functions this engine does not have (the C shell's `.testctrl` helpers, the r-tree
and full text diagnostics, the `dbpage` helpers and the `sqlar`/`fileio`
extensions), not arity variants of the ones it does. `PRAGMA collation_list`
matches the C CLI build, which also registers the `decimal` and `uint`
extensions. User-defined scalar functions, aggregates and collations can be
registered; collations are process-wide rather than connection-scoped.
Historical timezone rules outside the host's current zone data are not
modelled.

## PRAGMAs

C SQLite 3.54.1 lists 66 pragma names and this engine accepts and lists all 66
(`incremental_vacuum` was the last one missing from `PRAGMA pragma_list`).
`optimize`, `cell_size_check`, `soft_heap_limit`, `hard_heap_limit`,
`temp_store_directory`, `mmap_size`, `busy_timeout`, `locking_mode`,
`journal_size_limit`, `data_version` and the journal modes have engine
behavior.

The following compatibility settings round-trip but have no effect because the
Go engine has no corresponding concept:

- `cache_spill`: dirty pages stay in the write transaction until commit.
- `checkpoint_fullfsync`, `fullfsync`: the sync path has no partial variant.
- `empty_result_callbacks`: the legacy callback API is not exposed.
- `read_uncommitted`: there is no shared cache; a transaction owns its pages.
- `threads`: the Go runtime schedules work and the engine has no helper threads.

## Modules

The C build lists 16 modules: `fsdir`, `generate_series`, `bytecode`, `dbstat`,
`tables_used`, `sqlite_stmt`, `sqlite_dbpage`, `rtree_i32`, `fts4aux`, `fts3`,
`fts4`, `completion`, `rtree`, `fts3tokenize`, `fts5` and `fts5vocab`. This engine
lists 19: all of those plus `json_each`, `json_tree` and `zipfile`. `fts5vocab`
answers its three modes (`row`, `col`, `instance`) from the index and matches the
C library row for row; `json_each` and `json_tree` can be created as virtual
tables here, which C refuses (`no such module`) because it exposes them as
eponymous-only tables, and `zipfile` is a shell extension in C. A vocabulary
table and the other read-only modules refuse writes with `table X may not be
modified`, as the C library does.

**Full text tables use the C fts5 layout.** A table this engine creates with
`USING fts5` owns the same five shadow tables the C library expects
(`%_content`, `%_data`, `%_idx`, `%_docsize`, `%_config`), and the C library
opens, searches and `integrity_check`s such a file; a fts5 table the C library
wrote is read here through that index, and writes to it maintain the index.
`TestFormatCompatibility` and `TestFormatRandomWorkload` check both directions,
including a contentless table and an external content table. The layout and the
encoding are documented in [FTS-FORMAT.md](FTS-FORMAT.md).

Details worth knowing:

- The index is written one segment per inserting transaction. A table may hold 32
  segments; a full rebuild sizes its batches to leave half of that budget free, so
  the append path can run again afterwards. Past the budget two small segments are
  merged into a fresh one, and on `optimize` the index is rebuilt.
- A delete or an update rewrites the postings instead of rebuilding: it decodes the
  existing segments, drops the document from every doclist it appears in, and writes
  the result as one new set of segments. That costs one pass over the index rather
  than one pass over the table plus a fresh index (per delete-and-reinsert on a
  3000-document table, 15.85 MB and 131 969 allocations against 26.49 MB and
  311 363, and 205 ms to about 60 ms for the delete alone). It falls back to the
  rebuild when the index is not in a shape it can rewrite safely: more than one
  segment level, delete markers already present, positions the decoder could not
  recover, or a document that two segments both hold.
- A contentless table (`content=''`) stores its documents' lengths in
  `%_docsize`; documents are read from there and `MATCH` answers from the term
  bags, so the text itself is not recoverable, exactly as in the C library.
- An external content table (`content='tbl'`) reads its text from `tbl` and keeps
  only the index; `rebuild`, `optimize`, `integrity-check` and `delete-all` are
  accepted and the usual trigger program maintains it.
- `content_rowid` may name any column, as the C library allows (it checks neither the type
  nor that the column exists at CREATE): the document ids come from that column and reading
  takes them from there, falling back to the rowid when the name does not resolve.
  **Writing** such a table is refused, because a rebuild takes the document id from the
  content row it scans.
- `tokenize=` accepts `unicode61` (with `remove_diacritics`, `tokenchars` and
  `separators`), `ascii`, `porter` and `trigram`. `detail=`, `columnsize=` and
  `prefix=` are accepted and ignored, because the index always keeps full detail
  and answers a prefix query from the term list.
- `contentless_delete=1` works: a contentless table accepts DELETE and UPDATE, `%_docsize`
  carries the `origin` column the option adds, and the structure record is the V2 form with
  per-segment origin ranges. This engine rewrites the postings on a delete rather than
  keeping a tombstone hash, which costs one pass over the index and needs no text; a
  tombstone the C library writes is honoured (the write counter advances on every rewrite,
  so its origins order correctly). The `vocab=` option is not a gap: this SQLite has no such
  fts5 option at all (its parser knows `prefix`, `tokenize`, `content`, `contentless_delete`,
  `columnsize` and `detail`) and refuses it with `unrecognized option`, as this engine does.
  A `fts5vocab` table is implemented (see above).
- **`fts3` and `fts4` tables cannot be created.** Their shadow tables are the C library's
  `%_segdir`, `%_segments` and `%_stat`, a different layout from the fts5 one, and the C
  library's fts4 module refuses a file whose shadow tables are the fts5 ones with `SQL logic
  error` as soon as it reads the schema. Writing such a table here produced a file the C
  library could not open at all, so creation is refused with a message that points at `fts5`.
  A table the C library created still reads its rows (they come from the content table) and a
  match answers with a reason instead of a missing-table error.
- `rtree` uses the C node format, and `rtreecheck()` checks it here the way the C
  library does: from the root, each cell's coordinates, each node against its
  parent's box, and the leaves against `%_rowid` in both directions. `zipfile`
  writes an ordinary ZIP archive, created on the first write. A dump replays the
  rows of a full text table and of an r-tree, so both survive a dump and reload
  here.
- `PRAGMA compile_options` and `sqlite_compileoption_used` name every feature the
  engine has (`ENABLE_FTS3`, `ENABLE_FTS4`, `ENABLE_FTS5`, `ENABLE_RTREE`,
  `ENABLE_SOUNDEX`, `ENABLE_PERCENTILE`, `ENABLE_MATH_FUNCTIONS`, `ENABLE_JSON1`,
  the two vtab options and `ENABLE_ZIPFILE`), because a client probes them before
  creating such a table. `PRAGMA function_list` names every function with its arity
  as C encodes it; `load_extension` answers `not authorized`.

Implemented here:

- `generate_series`, `json_each` and `json_tree` as table functions and virtual
  tables. `generate_series` has a one-million row cap.
- `sqlite_dbpage`, read-only.
- `dbstat`.
- `zipfile`, read and write, including transactional rollback.

`rtree` and `rtree_i32` are functional through a Go-managed linear shadow table;
they now use SQLite's rtree node format: a table created here passes the C
library's `rtreecheck` and C can insert into and query it, and tables created
by C are read and written. Writes modify the tree in place with splits, and a
delete removes empty nodes and collapses a short root, but a leaf that drops
below one third of the maximum cell count is left sparse instead of being
reinserted as C does; the C library's `rtreecheck` and `integrity_check` accept
such a tree (`TestRTreeSparseLeavesAreAccepted`), so it is a space trade off
rather than a compatibility difference. There is no spatial pruning: a query materialises the
whole table and the WHERE clause filters it. `fts3`, `fts4` and
`fts5` support column tables, DML, MATCH queries with AND, OR, NOT, phrases and
prefixes, the `bm25`, `highlight` and `snippet` auxiliary functions and the
hidden `rank` column. They use a Go-specific shadow table, not SQLite's FTS
block formats, so the C library cannot read them as native tables. The
unicode61 tokenizer matches the C case folding and diacritic tables and accepts
`remove_diacritics 0|1|2`, `tokenchars` and `separators`; the `ascii`
tokenizer is implemented. External content (`content='tbl'` with
`content_rowid`) and contentless (`content=''`) tables work, including the
`rebuild`, `delete`, `delete-all`, `optimize` and `integrity-check` command
inserts, and a contentless table refuses DELETE/UPDATE and `rebuild` as the C
library does. The `porter` tokenizer (1980 Porter, matching the C vocabulary
for a 20,000 word list) and the `trigram` tokenizer work, including
`case_sensitive` and `remove_diacritics` for trigram and the wrapped
`ascii`/`unicode61` options for porter. `detail=`, `columnsize=` and `prefix=`
are accepted but do not change behaviour.

Documented differences for full text tables: an external content table whose `content_rowid`
names a column other than the rowid reads here but cannot be rebuilt (a rebuild takes the
document id from the scanned row); an indexed row whose content row is missing is
listed by a plain scan with NULL content columns (the C library skips it or
reports a missing row) while MATCH still finds it; and a direct UPDATE on an
external content table filters on the indexed text rather than the live content
row. `fts4aux` and `fts3tokenize` are implemented. `stmtrand()` behaves like the C
library's (`SELECT stmtrand() = stmtrand()` is false there too). `fsdir` and `tables_used` are
implemented with two differences: `tables_used` rowids are sequential where C
reports VDBE numbers, and `fsdir` lists directory entries in name order where
C uses the file system order. `bytecode(SQL)` returns this engine's own EXPLAIN instruction stream (not VDBE
bytecode) and `sqlite_stmt` lists the statements the connection has parsed,
with the C extension's column shape; both are shell extensions rather than part
of the amalgamation. `completion(PREFIX)` is the shell's
completion helper: eponymous only, one `candidate` column, and its candidate
set is this engine's SQL keywords plus schema names (the shell's own list is
not copied). With that, every module the C shell reports is available here.

## Planner and performance

- Operator dispatch is not the read-path bottleneck: precomputed operator codes and an int/int fast
  path measured **no change** on `BenchmarkJoinRowid`. The struct size is not either:
  decoding into a pointer-free 24-byte value costs 34 ns against 63 ns for the 48-byte `Value`, but
  that whole gap was the composite literal zeroing 48 bytes per column, and writing the fields in
  place costs **38 ns**. Scans improved 12 to 28% and the `benchcmp` scan ratio is now
  **1.3 to 1.5x**. A pointer-free `Value` is not worth its migration.
- A raw scan also handles a bounded ORDER BY when the table has no indexes and
  LIMIT+OFFSET fits 4096. It decodes only the filter and sort-key columns and copies
  only the retained rows. Raw scans and filtered counts stay inside a rowid range
  proved by the WHERE clause, and a single-term rowid ORDER BY stays on the direct
  table scan that can stop at LIMIT. A raw scan uses an indexed table only when
  the planner would not choose an index for the statement, because an index range
  returns index order rather than rowid order. Filtered counts can always read an
  indexed table because a count has no row order. Larger limits and uncompilable
  keys keep the materialising path. Compiled raw filters cover column/literal
  comparisons, BETWEEN, null and boolean tests, LIKE/GLOB with optional ESCAPE,
  IN/NOT IN including NULL lists, null-safe comparisons, column-to-column
  comparisons and column-bounded BETWEEN. The filtered count benchmark drops
  from 1.94 ms to 1.35 ms, and the rowid-range scan drops from 36.9 us to
  33.6 us. The IN count drops from 3.39 ms to 1.40 ms, and the column-bound
  BETWEEN count drops from 2.75 ms to 1.95 ms. Other predicates keep the
  general expression path.
- An `UPDATE` keeps the values of up to 20 000 matched rows; past that it keeps only
  the rowids and reads each row again when it is written, re-evaluating the WHERE clause
  there, so memory is bounded by the limit plus eight bytes per remaining row.
- The write path walks the columns of a row once, not five times: `Table` precomputes
  the affinity, generated flag, NOT NULL columns and strict type of every column. An
  UPDATE or DELETE plan binds its placeholders by looping over a list collected when
  the plan is cloned, and a point UPDATE decodes its row straight into a transaction
  scratch. The commit path (journal write, page stores, sync) and the expression
  interpreter are what is left on the write and read sides.
- An indexed-column `UPDATE` moves the one entry; once 64 entries of one index have
  moved in a transaction, the index is rebuilt once at commit instead. A single-row
  autocommit update is no longer linear in the table size.
- A full text table's index is maintained incrementally. A rebuild sizes its batches so
  the append path still has room, and the segment budget is 32.
  - **Appending.** `ftsAppendSegment` writes one segment per inserting transaction.
  - **Merging.** Past the budget the engine merges the two segments with the fewest pages
    into a fresh segment: it decodes their pages (`decodeFTS5Segment`, positions included so
    phrase queries keep working), unions the term lists, repacks with `fts5PackSegmentInfo`
    and writes as many pages as that needs, with its own `%_idx` rows, then deletes the old
    segments' pages and index rows and rewrites the structure. A segment that has already
    absorbed others merges like any other, because the merged index is a new segment rather
    than an edit in place. 2000 one-document transactions cause 1 rebuild and 1969 merges;
    before this they caused 66 rebuilds. The merge collapses a marker and a posting for one
    document to the newer entry, so a re-inserted document stays live and a newer marker
    stays deleted. The index reader tracks liveness in doclist order and deduplicates rowids
    and position entries by document. The merge still refuses positions the decoder could
    not recover and two live copies of a document, and the caller then rebuilds.
  - **Deleting and updating.** Both rewrite the postings rather than rebuilding: the
    segments are decoded, the document is dropped from every doclist, and the result is
    written as one new set of segments. That is 15.85 MB and 131 969 allocations per
    delete-and-reinsert on a 3000-document table against 26.49 MB and 311 363 for a rebuild,
    and about 60 ms instead of 205 ms for the delete alone. The rewrite also leaves out
    every document without a size row, which keeps a contentless_delete tombstone written
    by the C library from coming back. When size rows exist, the rewrite drops doclist
    markers and keeps the live postings, and duplicate live entries collapse to the newest
    one. A normal content table with doclist markers falls back to a rebuild from its
    content rows; a contentless table keeps the marker-aware rewrite. A transaction that
    drops and re-inserts the same document id rebuilds instead, because the postings
    rewrite would adjust the averages record from a size row that already describes the
    new document.
  - **Reading.** A query answers from the postings and keeps the documents that have a
    `%_docsize` row: the delete flag in a doclist is merge metadata, not a verdict, and the
    C library's own reader emits flagged entries. A `columnsize=0` table has no size rows
    and falls back to the last occurrence in the structure, oldest segment first.
  - **`contentless_delete=1`.** A contentless table with the option accepts
    DELETE and UPDATE. The file has the C library's shape: `%_docsize` with the `origin`
    column, and the V2 structure record (cookie, then `FF 00 00 01`, then the counts, then
    per segment id/first/last plus lower origin, upper origin, tombstone page count,
    tombstone entry count and entry count). Origins are the commit's write counter plus one,
    and the counter advances on every rewrite. This engine does not write a tombstone hash
    (the C library's is at `fts5_dri(segid + 1<<16, 0, 0, ipg)` = `(segid+65536) << 37 |
    ipg`, a 1-byte key size, a rowid-0 flag, 2 unused bytes, a 4-byte big-endian entry count
    and the slots): a delete removes the document from the doclists and drops its size row,
    which costs one pass over the index and needs no text, and a tombstone the C library
    wrote is honoured because queries answer from the size rows.
  - **A contentless table the C library created is written.** An insert
    tokenises the statement's values and writes a segment, so no content table is created
    and only the index and the size rows change; a delete or an update rewrites the postings
    and names the rows by rowid, because there is no text to match (an update must set every
    column). At the segment budget a merge runs and the append is retried: a rebuild would
    have nothing to read and would empty the index, which is why the flush refuses that
    fallback for such a table.
- **A WAL reader and writer can run at the same time; the whole-file lock remains the fallback.**
  Every writable WAL handle publishes the SQLite-format `-shm` region. A reader
  holds a read mark there instead of the file lock, and a writer holds C's shared byte range
  (`0x40000002`, 510 bytes) plus the `-shm` write byte. A C reader therefore no longer blocks this
  engine's WAL writer, and a reader does not wait for a writer. The whole-file lock still covers
  rollback-journal databases, a missing or stale region, a full read-mark table, and a failed mark
  acquisition. A C writer still excludes this engine's writer through the write byte, and a C reader
  that holds a mark stops a checkpoint. `-shm` users on one path share a single descriptor and hold
  the deadman-switch byte 128, otherwise the C library treats itself as first and truncates a live
  region.
- **A lazy `Rows` needs the generation-tagged page store, which is started.**
  `page_store.go` gives a reader a pinned generation of immutable page images
  (a commit adds a link with the pages it changed, a reader sees that link and its
  ancestors, an unheld link is folded into its newer neighbour), and its folding
  rules are tested. It is not wired into the pager: `db.cache` still holds one map
  that a commit replaces and a refresh clears, which is why the generic `Rows` API
  materialises its result and why `QueryStream` (and the driver's `stream=1`) exist
  as separate paths that hold the read lock until the rows close. The wiring order
  is in `DESIGN.md`. The commit half is wired: a commit records the images it
  overwrites in the current generation and publishes the ones it wrote, and
  `db.pageViewGen(pgno, gen)` answers from a pinned generation before the cache, the log
  and the file (`TestPageGenSnapshotAcrossCommit`, both journal modes). What remains is a
  read context: the cursors reach pages through `db.pageView` with nothing to take a
  generation from, so `readCtx{gens, gen}` has to be threaded from `Query`/`Exec` into
  `TableCursor` and the index walkers, pinned per statement and released by
  `Rows.Close`. A `DB` field cannot hold it because readers share one handle. After that,
  the cache-clearing refresh becomes a new root, the parsed page cache is stamped with
  the generation id, and `Rows` can stream.
- A prepared SELECT still clones the parsed AST once per execution: about 470 ns and
  eight allocations, a fifth of the allocations of a point lookup. Measured against the profiles,
  that is 5% of a point lookup and nothing on a scan, so the rewrite it would need (threading an
  evaluation context through every node type) is not where the remaining time is: per-row decode and
  the per-row call structure are (see "Where the remaining gap actually is" in
  [BENCHMARKS.md](BENCHMARKS.md)). This is a design
  consequence rather than an oversight. Execution writes into the tree (the bound
  parameters' binding object and the resolver's column indexes), `qexpr.eval(rowid,
  vals)` carries no evaluation context, and one prepared statement may run on several
  connections at once, so each execution needs its own tree. Removing the clone means
  threading a context through the evaluation signature of every node type, or making
  every annotation immutable and the parameters indirected through that context. Both
  are rewrites of the expression layer, not a plan cache. The rest of the review's P3
  is done: the ANALYZE statistics are cached per file change counter, the built-in
  collations no longer allocate in a key comparison, and the cursor's page stack starts
  with room for four frames, so a prepared point lookup measures 6.9 us and 38
  allocations, from 8.3 us and 43.

- Column affinity is applied when values are stored and when comparisons,
  IN, BETWEEN, IS and GROUP BY expressions are evaluated. Index and rowid seeks
  convert their constants to the column affinity.
- Rowid bounds (equality, range, IN, BETWEEN and the aliases) become a b-tree
  seek for SELECT, UPDATE and DELETE. Secondary-index bounds still serve only
  SELECT; UPDATE and DELETE use the rowid range or a full scan.
- `ANALYZE` statistics guide single-table index choice and inner-join order.
  Inner relations before the first outer join are reordered, and single-table
  equality filters reduce the estimate through matching index averages. Outer
  join subtrees keep FROM order, and there is no full cost model.
- Multi-index OR plans, skip-scan, automatic in-memory join indexes and
  covering index scans, including WITHOUT ROWID indexes, are supported.
  Grouped and DISTINCT queries read a covering index when it holds every
  column they use, a select list holding only `min(col)` or `max(col)` reads
  one index edge, and `BETWEEN` on an indexed column becomes two range
  bounds, and an `IN` list on an index column is one seek per value.
- A join equality in `WHERE` (not only in `ON`) drives an inner probe, an inner
  join on the rowid seeks the table b-tree with a cursor reused across outer rows
  (a seek that moves forward walks the leaf it already holds), and an `ON` clause
  the probe enforces is not evaluated again per row.
- Ordering: an index supplies `ORDER BY` in either direction (a descending order
  walks the index backwards), the rowid order comes from the table scan in either
  direction, and a bounded rowid range runs backwards too, so
  `WHERE a>5 ORDER BY a DESC` needs no sorter. An equality that pins an `ORDER BY`
  column, and the rowid once the equality prefix covers the whole index key, also
  need no sorter, which matches the C library's plan, a descending rowid after an
  equality prefix reads the index backwards, and `ORDER BY b DESC` with `b IN
  (...)` visits the list values from the largest with each prefix read backwards.
  The rowid alias counts as covered by any index, since an entry ends with it.
- `INDEXED BY` and `NOT INDEXED` apply to driving and inner join relations. A table
  hint is validated before the raw and aggregate paths, so count(*), GROUP BY and
  DISTINCT reject an unknown index instead of silently accepting it.
- `EXPLAIN QUERY PLAN` names the rowid seek, the covering index and the
  presence or absence of a sorter; `EXPLAIN` emits this engine's own
  instruction stream.

## Storage, WAL and API

- `PRAGMA integrity_check` walks every b-tree with one shared page map (so a page two
  trees share is reported), rejects an empty interior page, and now validates the
  **freelist**: a trunk beyond the file, a page listed twice, a page that is both free and
  reachable from a tree, and a header count that does not match the chain. `TestIntegrityFreelist`
  corrupts a header and a trunk on disk and requires the messages.
- A record decoded from a cached page shares that page's bytes; callers must
  not modify a value in place. The public `Rows` API documents the same rule.
- The `database/sql` driver keeps one engine per absolute path; a read statement takes
  the engine shared and a write or a transaction takes it exclusively for its lifetime,
  so a program with several connections reads in parallel and never sees uncommitted
  rows (`TestDriverParallelReads`). The `DB` API has no such sharing rule beyond the
  path read lock; several handles on one file are the way to read in parallel there.
- The writer is one connection at a time. Begin takes the path and file locks
  before refreshing the header and reading the schema. `locking_mode=exclusive`
  holds those locks across operations, and `busy_timeout` retries acquisition.
  A query on the writer connection reads its uncommitted rows. Readers refresh
  the WAL before each query and share a file lock for an operation, not a
  SQLite read transaction.
- `VACUUM` keeps the page size, the reserved byte count, the journal mode,
  `user_version`, `application_id`, the TEMP tables and views, every ATTACHed database
  (including one attached as `:memory:`, whose private file is kept) and the
  `database_list` order. `VACUUM INTO` keeps the header fields only, because the copy
  is a new database; TEMP objects and attachments belong to the connection, not the
  file.
- `DB.Snapshot` returns a read-only handle with its own consistent view: a writer
  may commit while it is used, a checkpoint and a `VACUUM` wait for it, and a file or
  log rewritten under it reports `ErrSnapshotLost`. It needs a write-ahead log and
  cannot write.
- A `QueryStream` in WAL mode reads a snapshot on a private read-only handle, so a
  writer on the same connection proceeds; a checkpoint or a `VACUUM` waits while
  the stream is open. Without WAL the stream holds the read lock. The wait is
  registered per process: a checkpoint run by **another process** (the C library, or
  a second handle in another process) is not blocked by it. Such a checkpoint cannot
  corrupt the stream's rows: the snapshot records the size and modification time of
  the main file and of the log, and reports `ErrSnapshotLost` if either is rewritten
  under it, so a stream either finishes with its own rows or fails, never mixing two
  states. `TestWALAlternateWritersAndCheckpoints` covers alternating writers and
  checkpoints, and the two `TestSnapshot*` tests cover the loss.
- WAL uses a process-wide parsed index cache, a `<db>-wal.idx` sidecar that
  lets any process resume the page map from the last parsed frame, and
  `DB.CheckpointPages` for incremental page copying. A writable WAL handle also
  publishes and advances a SQLite-format `-shm` region by default, so a C SQLite
  writer or reader and this engine share one index. `OpenReadOnly` never writes the
  region. The sidecar remains as the fallback when no region exists.
- `mmap_size` maps read-only pages on Unix. Windows and z/OS use the normal
  read path. `Options.Reserved` creates pages with reserved bytes.
  `DB.OpenBlob` provides incremental blob I/O.
- `DB.BackupTo` provides a semantic SQL backup. `DB.NewPageBackup` provides a
  raw page-image backup with incremental `Step` ranges.

## Windows and z/OS notes

Both platforms build. Windows uses `LockFileEx`; z/OS uses `system.filetag` to
keep the database binary. z/OS database files must be binary-tagged before
opening.

## Deliberate differences

- `sqlite_master`, `sqlite_temp_master`, `pragma_*`, `json_each`, `json_tree`,
  `generate_series`, `dbstat` and `sqlite_dbpage` expose rowid; other
  materialised relations do not.
- `PRAGMA compile_options` reports the fourteen features this Go engine
  implements, not the C build's fifty-three flags.
- A numeric literal beyond the double range is an infinity (or zero below it), an
  integer literal too large for int64 becomes a real, and `-9223372036854775808`
  is the smallest integer, as in the C library.
- `printf`/`format` implement the C library's verbs, flags and its floating
  point digit model (sixteen significant digits, rounded away from zero). Notable
  remaining differences: an unknown conversion prints nothing, `%c` takes the
  first byte of the argument's text rather than a code point, and the `!`
  alternate-form flag prints at most 18 significant digits of a real, so
  `printf('%!.20g', 0.1)` gives `0.100000000000000006` where the C library gives
  `0.1000000000000000056`. `%.20g` without the flag agrees (both print `0.1`).
- JSON paths support `$`, quoted keys, array indices and `[#-N]`.
  `json_each`/`json_tree` ids use JSONB byte offsets. Strict JSON and JSON5
  text keep string and number spelling in JSONB.
- `ANALYZE` sampling for composite indexes can differ by one average value
  from C at some `analysis_limit` settings.
- `zipfile` CREATE accepts a path that does not exist yet, as the C module
  does, and the archive is created by the first write. Zipfile DML inside a
  transaction is restored by ROLLBACK and ROLLBACK TO; autocommit writes remain
  immediate.
- `PRAGMA cache_size` resizes the page cache, `secure_delete` controls page
  zeroing, and `memory`, `truncate` and `persist` journal modes follow their
  SQLite file behavior.
- The row chosen for a bare column in an aggregate or grouped query is the
  first row of the group here, and SQLite leaves it arbitrary when no min/max
  decides it. A query without ORDER BY can be answered from a covering index,
  so its row order may differ as well.
- Error messages are not guaranteed to match C SQLite text or code.

## Verification

The incremental blob API is covered on values that spill over one page: a 10 000 byte blob in
1 KiB pages, reads and writes across the page boundary, the C library reading back exactly the
bytes a handle wrote, a text column opened as a blob, and the refusals (a WITHOUT ROWID table,
a missing row, column or table, and a column that is not a blob).

**Fixed: a reader could undo a commit.** `openDatabase` called `recoverJournal`
before taking any lock, so a process that opened the file while a writer was between writing its
rollback journal and removing it replayed that journal and wrote the writer's original pages back
over a transaction that had already committed. `TestMultiProcessWriters` caught it (about one run
in six lost a row) and the writer's own trace showed the shape: its page 1 carried change counter 3
and the file immediately read 2. `recoverJournalWithLock` now follows the C library's rule: look for
the journal, take the **exclusive** lock (waiting up to five seconds for an active writer, because a
reader that cannot get it must not read a half-written database), and replay through the very
descriptor whose lock it holds, since closing another descriptor for the file would drop the lock.
A reader therefore waits for the writer to finish, and a writer that dies leaves the journal for the
next opener.

Concurrency has its own check: `TestMultiProcessWriters` starts two writer **processes** on one
file (retrying with `busy_timeout` while the other holds the lock) with a reader polling
beside them, then requires every row from both writers, `PRAGMA integrity_check` = ok and the
same answer from the C library, in both journal modes. `TestSchemaChangeUnderStatement` covers
the other classic hazard: a prepared statement whose table is altered, has its index dropped
or is dropped and re-created must keep answering, or fail with `no such table`, and work again
afterwards.

Durability has its own check: `TestCrashMidCommit` starts a child process that inserts rows in
autocommit, kills it with SIGKILL at a random moment, and requires the reopened file to pass
`PRAGMA integrity_check`, to hold a contiguous prefix of the rows whose values match their ids
(no torn commit, none skipped), to accept another write that then survives a reopen, and to
be read the same way by the C library. It runs in both journal modes and takes
`CRASH_ROUNDS` (60 rounds pass in 6 s). The child signals its third commit through a marker
file and the parent waits for it, because a fixed delay is not portable: on pok56 40 ms was
not enough for a single commit.

A dump of a database with the object types this engine supports (a rowid table with
AUTOINCREMENT, a blob, NULLs and a CHECK, a WITHOUT ROWID table, plain, unique partial and
expression indexes, a view, a trigger with a WHEN clause, a foreign key, VIRTUAL and STORED
generated columns and an fts5 table) reloads into a fresh database that both engines read
identically, and the C library loads the same dump into its own file with the same answers
(`TestDumpRoundTrip`).

The full text storage has its own two checks: `FuzzFTSMerge` packs arbitrary terms,
requires the packer and the decoder to agree and merges the halves (over two million
executions clean), and `TestFTSChurnDifferential` runs ninety mixed inserts, deletes and
updates and compares the engine with the C library every ten steps on row counts, single
terms, an AND, a phrase and `PRAGMA integrity_check`.

The suites are a differential corpus against the C library (several thousand
statements), `EXPLAIN QUERY PLAN` and pragma audits, a randomized SELECT sweep, a
random file-format workload, a write differential in which the two engines take
turns writing one file (including a `WITHOUT ROWID` table, upserts, `INSERT OR
REPLACE` and a full `DELETE` that reuses rowids) and each must read the other's
rows, index order, triggers and integrity, and a write-ahead log test in which both
engines alternate writes and checkpoints. The seed counts are raised with
`RANDOM_SEEDS`, `FORMAT_SEEDS`, `WRITE_ROUNDS` and `WAL_ROUNDS`. A fifth harness,
`TestInteropWriteDifferential` (`INTEROP_SEEDS`, `INTEROP_ROUNDS`), has the C library create a
schema of full text, r-tree, `WITHOUT ROWID` and indexed tables, then the two engines take turns
writing to it while each round is read back through both; it is what found the full text marker,
delete-marker and r-tree subquery bugs.

Sweeps at the raised counts ran clean. Before the review: 2 000 seeds of the SELECT
generator (120 000 statements), 150 seeds of the file-format workload, 4 000 rounds of
the write differential (10 000 statements and 20 000 probes, half of them written by
the C library) and 1 500 rounds of the alternating checkpoint test. After the review
fixes (2026-12-13): 400 SELECT seeds (24 000 statements, 53 s), 2 000 write-differential
rounds (101 s), 800 alternate WAL and checkpoint rounds (43 s) and 100 file-format seeds
(323 s), all agreeing with SQLite 3.54.1. Repeated after the performance pass, which rewrote parts of the write path and the aggregate step: 400 SELECT seeds,
2 000 write-differential rounds, 800 checkpoint rounds and 80 file-format seeds, again all
agreeing. After the full text writer changes (a merge writes a fresh
segment, the packer keeps a term's doclist on one page, a delete rewrites the postings, and a
`WITH` clause is accepted in a derived table): 80 SELECT seeds, 40 file-format seeds, 600
write-differential rounds, 300 alternating checkpoint rounds and the full text churn, merge
and delete-path tests, all agreeing with SQLite 3.54.1.
